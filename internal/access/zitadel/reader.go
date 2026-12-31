package zitadel

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/coreos/go-oidc/v3/oidc"
	a "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/application/v2"
	z "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/authorization/v2"
	f "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/filter/v2"
	obj "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/object/v2"
	o "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/org/v2"
	p "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/project/v2"
	u "github.com/zitadel/zitadel-go/v3/pkg/client/zitadel/user/v2"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/clientcredentials"

	"github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

const maximumBody = 1 << 20

type reader struct {
	logger     observability.LogProvider
	client     *http.Client
	credential func(string) (config.ZITADELServiceCredential, error)
}

func NewReader(client *http.Client, logger observability.LogProvider) *reader {
	return &reader{client: client, logger: logger, credential: config.ZITADELServiceCredentialFor}
}

func failure(reason string) error { return &contract.SSOLookupError{Reason: reason} }
func denied(reason string) error  { return &contract.SSOLookupError{Reason: reason, Denied: true} }

func (r *reader) ResolveGroups(ctx context.Context, provider domain.SSOProvider, subject string) ([]string, error) {
	groups, _, err := r.ResolveGroupSnapshot(ctx, provider, subject)
	return groups, err
}

// A disabled assignment may become active again. It denies its current
// grant but cannot prove the user left a team.
func (r *reader) ResolveGroupSnapshot(ctx context.Context, provider domain.SSOProvider, subject string) ([]string, bool, error) {
	complete := true
	groups, err := r.readGroups(ctx, provider, subject, &complete)
	return groups, complete && err == nil, err
}

func (r *reader) readGroups(ctx context.Context, provider domain.SSOProvider, subject string, complete *bool) ([]string, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	lookup := provider.EntitlementLookup
	if lookup == nil || lookup.Mode != "zitadel_project_roles" || subject == "" {
		return nil, failure("lookup_configuration_invalid")
	}
	credential, err := r.credential(lookup.CredentialAlias)
	if err != nil || credential.Issuer != provider.IssuerURL || credential.ClientID == provider.ClientID {
		return nil, failure("service_credential_unavailable")
	}
	ctx = observability.WithAuthenticationSecrets(ctx, credential.ClientSecret)
	client, err := r.authorityClient(credential.Issuer)
	if err != nil {
		return nil, err
	}
	discoveryClient, discoveryStopped := contract.ObserveSSORenewalHTTP(ctx, client)
	discoveryCtx := context.WithValue(ctx, oauth2.HTTPClient, discoveryClient)
	discoveryStarted := time.Now()
	upstream, err := oidc.NewProvider(discoveryCtx, credential.Issuer)
	logIdentityExchange(ctx, r.logger, "oidc_discovery", discoveryStarted, err)
	if err != nil {
		if stopped := discoveryStopped(); stopped != nil {
			return nil, stopped
		}
		return nil, failure("discovery_unavailable")
	}
	conf := clientcredentials.Config{ClientID: credential.ClientID, ClientSecret: credential.ClientSecret, TokenURL: upstream.Endpoint().TokenURL, AuthStyle: oauth2.AuthStyleInHeader, Scopes: []string{"openid", "urn:zitadel:iam:org:project:id:zitadel:aud"}}
	tokenClient, tokenStopped := contract.ObserveSSORenewalHTTP(ctx, client)
	tokenStarted := time.Now()
	token, err := conf.Token(context.WithValue(ctx, oauth2.HTTPClient, tokenClient))
	logIdentityExchange(ctx, r.logger, "client_credentials", tokenStarted, err)
	if err != nil {
		if stopped := tokenStopped(); stopped != nil {
			return nil, stopped
		}
		return nil, serviceTokenFailure(err)
	}
	if token == nil || token.AccessToken == "" {
		return nil, failure("service_token_missing")
	}
	ctx = observability.WithAuthenticationSecrets(ctx, token.AccessToken)
	base := strings.TrimSuffix(credential.Issuer, "/")
	if logger, ok := r.logger.(observability.ContextLogProvider); ok {
		sum := sha256.Sum256([]byte(subject))
		logger.DebugContext(ctx, "sso_lookup_started", observability.String("provider_id", provider.ID.String()), observability.String("subject_hash", hex.EncodeToString(sum[:])), observability.String("project_id", lookup.ProjectID), observability.String("organization_id", lookup.OrganizationID))
	}
	user, err := call[u.GetUserByIDRequest, u.GetUserByIDResponse](ctx, r.logger, client, base, u.UserService_GetUserByID_FullMethodName, token.AccessToken, &u.GetUserByIDRequest{UserId: subject})
	if err != nil {
		return nil, err
	}
	person := user.GetUser()
	if person == nil || person.GetUserId() != subject || person.GetDetails().GetResourceOwner() != lookup.OrganizationID || person.GetHuman() == nil {
		return nil, failure("user_response_invalid")
	}
	switch person.GetState() {
	case u.UserState_USER_STATE_ACTIVE:
	case u.UserState_USER_STATE_INACTIVE, u.UserState_USER_STATE_LOCKED, u.UserState_USER_STATE_DELETED:
		return nil, denied("user_inactive")
	default:
		return nil, failure("user_state_unknown")
	}
	orgs, err := call[o.ListOrganizationsRequest, o.ListOrganizationsResponse](ctx, r.logger, client, base, o.OrganizationService_ListOrganizations_FullMethodName, token.AccessToken, &o.ListOrganizationsRequest{Query: &obj.ListQuery{Limit: 100, Asc: true}, Queries: []*o.SearchQuery{{Query: &o.SearchQuery_IdQuery{IdQuery: &o.OrganizationIDQuery{Id: lookup.OrganizationID}}}}})
	if err != nil {
		return nil, err
	}
	if orgs.GetDetails().GetTotalResult() != 1 || len(orgs.GetResult()) != 1 || orgs.GetResult()[0].GetId() != lookup.OrganizationID {
		return nil, failure("organization_response_invalid")
	}
	if orgs.Result[0].State != o.OrganizationState_ORGANIZATION_STATE_ACTIVE {
		if orgs.Result[0].State == o.OrganizationState_ORGANIZATION_STATE_INACTIVE {
			return nil, denied("organization_inactive")
		}
		return nil, failure("organization_state_unknown")
	}
	project, err := call[p.GetProjectRequest, p.GetProjectResponse](ctx, r.logger, client, base, p.ProjectService_GetProject_FullMethodName, token.AccessToken, &p.GetProjectRequest{ProjectId: lookup.ProjectID})
	if err != nil {
		return nil, err
	}
	pr := project.GetProject()
	if pr == nil || pr.GetProjectId() != lookup.ProjectID || pr.GetOrganizationId() != lookup.OrganizationID || pr.GrantedOrganizationId != nil || pr.GrantedOrganizationName != nil || pr.GetGrantedState() != p.GrantedProjectState_GRANTED_PROJECT_STATE_UNSPECIFIED {
		return nil, failure("project_response_invalid")
	}
	if pr.GetState() != p.ProjectState_PROJECT_STATE_ACTIVE {
		if pr.GetState() == p.ProjectState_PROJECT_STATE_INACTIVE {
			return nil, denied("project_inactive")
		}
		return nil, failure("project_state_unknown")
	}
	apps, err := call[a.ListApplicationsRequest, a.ListApplicationsResponse](ctx, r.logger, client, base, a.ApplicationService_ListApplications_FullMethodName, token.AccessToken, &a.ListApplicationsRequest{Pagination: &f.PaginationRequest{Limit: 100, Asc: true}, SortingColumn: a.ApplicationSorting_APPLICATION_SORT_BY_ID, Filters: []*a.ApplicationSearchFilter{{Filter: &a.ApplicationSearchFilter_ProjectIdFilter{ProjectIdFilter: &a.ProjectIDFilter{ProjectId: lookup.ProjectID}}}, {Filter: &a.ApplicationSearchFilter_ClientIdFilter{ClientIdFilter: &a.ClientIDFilter{ClientId: provider.ClientID}}}}})
	if err != nil {
		return nil, err
	}
	if apps.GetPagination().GetTotalResult() != 1 || len(apps.GetApplications()) != 1 {
		return nil, failure("application_response_invalid")
	}
	app := apps.Applications[0]
	if app.GetApplicationId() == "" || app.GetProjectId() != lookup.ProjectID || app.GetOidcConfiguration().GetClientId() != provider.ClientID {
		return nil, failure("application_response_invalid")
	}
	if app.GetState() != a.ApplicationState_APPLICATION_STATE_ACTIVE {
		if app.GetState() == a.ApplicationState_APPLICATION_STATE_INACTIVE {
			return nil, denied("application_inactive")
		}
		return nil, failure("application_state_unknown")
	}
	var offset, total uint64
	seen := map[string]bool{}
	roles := map[string]bool{}
	for page := 0; page < 10; page++ {
		response, err := call[z.ListAuthorizationsRequest, z.ListAuthorizationsResponse](ctx, r.logger, client, base, z.AuthorizationService_ListAuthorizations_FullMethodName, token.AccessToken, &z.ListAuthorizationsRequest{Pagination: &f.PaginationRequest{Offset: offset, Limit: 100, Asc: true}, SortingColumn: z.AuthorizationFieldName_AUTHORIZATION_FIELD_NAME_ID, Filters: []*z.AuthorizationsSearchFilter{{Filter: &z.AuthorizationsSearchFilter_InUserIds{InUserIds: &f.InIDsFilter{Ids: []string{subject}}}}, {Filter: &z.AuthorizationsSearchFilter_OrganizationId{OrganizationId: &f.IDFilter{Id: lookup.OrganizationID}}}, {Filter: &z.AuthorizationsSearchFilter_ProjectId{ProjectId: &f.IDFilter{Id: lookup.ProjectID}}}}})
		if err != nil {
			return nil, err
		}
		pagination := response.GetPagination()
		if pagination == nil || pagination.AppliedLimit == 0 || pagination.AppliedLimit > 100 || len(response.Authorizations) > int(pagination.AppliedLimit) {
			return nil, failure("authorizations_incomplete")
		}
		if page == 0 {
			total = pagination.TotalResult
		} else if total != pagination.TotalResult {
			return nil, failure("authorizations_changed")
		}
		for _, assignment := range response.Authorizations {
			if assignment.GetId() == "" || seen[assignment.GetId()] || assignment.GetUser().GetId() != subject || assignment.GetUser().GetOrganizationId() != lookup.OrganizationID || assignment.GetOrganization().GetId() != lookup.OrganizationID || assignment.GetProject().GetId() != lookup.ProjectID || assignment.GetProject().GetOrganizationId() != lookup.OrganizationID {
				return nil, failure("authorization_response_invalid")
			}
			seen[assignment.Id] = true
			if assignment.State == z.State_STATE_INACTIVE {
				*complete = false
				continue
			}
			if assignment.State != z.State_STATE_ACTIVE {
				return nil, failure("authorization_state_unknown")
			}
			for _, role := range assignment.Roles {
				key := role.GetKey()
				if key == "" || key != strings.TrimSpace(key) {
					return nil, failure("role_response_invalid")
				}
				roles[key] = true
			}
		}
		offset += uint64(len(response.Authorizations))
		if offset > total {
			return nil, failure("authorizations_incomplete")
		}
		if offset == total {
			result := make([]string, 0, len(roles))
			for role := range roles {
				result = append(result, role)
			}
			sort.Strings(result)
			return result, nil
		}
		if len(response.Authorizations) == 0 {
			return nil, failure("authorizations_incomplete")
		}
	}
	return nil, failure("authorizations_limit_exceeded")
}

func call[Req, Res any](ctx context.Context, logger observability.LogProvider, client *http.Client, base, method, token string, msg *Req) (*Res, error) {
	if log, ok := logger.(observability.ContextLogProvider); ok {
		log.TraceContext(ctx, "sso_lookup_step", observability.String("operation", method), observability.String("step", "request_started"))
	}
	observed, transportStopped := contract.ObserveSSORenewalHTTP(ctx, client)
	c := connect.NewClient[Req, Res](observed, base+method, connect.WithProtoJSON(), connect.WithReadMaxBytes(maximumBody), connect.WithSendMaxBytes(maximumBody))
	request := connect.NewRequest(msg)
	request.Header().Set("Authorization", "Bearer "+token)
	started := time.Now()
	response, err := c.CallUnary(ctx, request)
	logIdentityExchange(ctx, logger, method, started, err)
	if err == nil {
		if log, ok := logger.(observability.ContextLogProvider); ok {
			var pagination *f.PaginationResponse
			count := 0
			offset := uint64(0)
			switch result := any(response.Msg).(type) {
			case *z.ListAuthorizationsResponse:
				pagination = result.Pagination
				count = len(result.Authorizations)
			case *a.ListApplicationsResponse:
				pagination = result.Pagination
				count = len(result.Applications)
			}
			switch request := any(msg).(type) {
			case *z.ListAuthorizationsRequest:
				offset = request.GetPagination().GetOffset()
			case *a.ListApplicationsRequest:
				offset = request.GetPagination().GetOffset()
			}
			if pagination != nil {
				log.DebugContext(ctx, "sso_lookup_page", observability.String("operation", method), observability.Int("offset", int(offset)), observability.Int("total_count", int(pagination.TotalResult)), observability.Int("observed_count", count), observability.Int("page_limit", int(pagination.AppliedLimit)))
			}
		}
	}

	if err != nil {
		if stopped := transportStopped(); stopped != nil && !connect.IsWireError(err) {
			return nil, stopped
		}
		switch connect.CodeOf(err) {
		case connect.CodeDeadlineExceeded:
			return nil, failure("lookup_timeout")
		case connect.CodeUnauthenticated, connect.CodePermissionDenied:
			return nil, failure("service_permission_denied")
		case connect.CodeUnimplemented:
			return nil, failure("lookup_api_unsupported")
		case connect.CodeResourceExhausted:
			return nil, failure("lookup_rate_limited")
		default:
			return nil, failure("lookup_unavailable")
		}
	}
	return response.Msg, nil
}

func (r *reader) authorityClient(issuer string) (*http.Client, error) {
	origin, err := url.Parse(issuer)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.Fragment != "" {
		return nil, failure("issuer_invalid")
	}
	c := http.Client{}
	if r.client != nil {
		c = *r.client
	}
	transport := c.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	c.Transport = &boundedTransport{base: transport, origin: origin}
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("identity redirects are disabled") }
	return &c, nil
}

type boundedTransport struct {
	base   http.RoundTripper
	origin *url.URL
}

func (t *boundedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != t.origin.Scheme || req.URL.Host != t.origin.Host || req.URL.User != nil {
		return nil, failure("authority_mismatch")
	}
	response, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if response.ContentLength > maximumBody {
		response.Body.Close()
		return nil, failure("response_limit_exceeded")
	}
	response.Body = &boundedBody{ReadCloser: response.Body, remaining: maximumBody}
	return response, nil
}

type boundedBody struct {
	io.ReadCloser
	remaining int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var extra [1]byte
		n, err := b.ReadCloser.Read(extra[:])
		if n > 0 {
			return 0, failure("response_limit_exceeded")
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func serviceTokenFailure(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return failure("lookup_timeout")
	}
	var rejected *oauth2.RetrieveError
	if errors.As(err, &rejected) && rejected.Response != nil {
		switch rejected.Response.StatusCode {
		case 401, 403:
			return failure("service_authentication_failed")
		case 429:
			return failure("lookup_rate_limited")
		}
	}
	return failure("service_token_unavailable")
}

func logIdentityExchange(ctx context.Context, logger observability.LogProvider, operation string, started time.Time, err error) {
	log, ok := logger.(observability.ContextLogProvider)
	if !ok {
		return
	}
	code := "ok"
	if err != nil {
		code = connect.CodeOf(err).String()
	}
	attrs := []observability.LogAttr{observability.String("operation", operation), observability.String("dependency_code", code), observability.Int("elapsed_ms", int(time.Since(started).Milliseconds())), observability.Int("attempt", 1)}
	if deadline, ok := ctx.Deadline(); ok {
		attrs = append(attrs, observability.Int("remaining_timeout_ms", int(time.Until(deadline).Milliseconds())))
	}
	log.DebugContext(ctx, "sso_lookup_exchange", attrs...)
}
