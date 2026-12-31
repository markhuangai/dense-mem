package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

// The in-memory store below follows the OAuthASStore storage semantics in the
// shared contract. The PostgreSQL adapter is covered by real integration tests;
// these unit tests exercise the service policy around it.

const oauthTestBase = "https://memory.example.test/base"

type oauthTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *oauthTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *oauthTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type fakeOAuthASStore struct {
	mu       sync.Mutex
	clients  map[string]*domain.OAuthClient
	previews map[string]domain.OAuthKeyConsent
	requests map[string]*domain.OAuthAuthRequest
	codes    map[string]*domain.OAuthAuthorizationCode
	grants   map[uuid.UUID]*domain.OAuthGrant
	access   map[string]*domain.OAuthAccessToken
	refresh  map[string]*domain.OAuthRefreshToken
	touched  []domain.OAuthGrantActivity
	touchErr error
	cimdUps  int
	// redeemInsertErr fails the inserting redeem pass after validation, as a
	// provider disabled between the live check and the grant insert does.
	redeemInsertErr error
	// pruneRetained is reported as ClientsRetainedForHistory by Prune.
	pruneRetained int64
}

func newFakeOAuthASStore() *fakeOAuthASStore {
	return &fakeOAuthASStore{
		clients:  map[string]*domain.OAuthClient{},
		requests: map[string]*domain.OAuthAuthRequest{},
		codes:    map[string]*domain.OAuthAuthorizationCode{},
		grants:   map[uuid.UUID]*domain.OAuthGrant{},
		access:   map[string]*domain.OAuthAccessToken{},
		refresh:  map[string]*domain.OAuthRefreshToken{},
	}
}

func (s *fakeOAuthASStore) CreateDCRClient(_ context.Context, client *domain.OAuthClient, max int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, existing := range s.clients {
		if existing.RegistrationKind == domain.OAuthRegistrationDCR {
			count++
		}
	}
	if count >= max {
		return domain.ErrOAuthClientLimitReach
	}
	copy := *client
	s.clients[client.ClientID] = &copy
	return nil
}

func (s *fakeOAuthASStore) UpsertCIMDClient(_ context.Context, client *domain.OAuthClient) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cimdUps++
	if existing := s.clients[client.ClientID]; existing != nil && existing.RegistrationKind != domain.OAuthRegistrationCIMD {
		return nil
	}
	copy := *client
	s.clients[client.ClientID] = &copy
	return nil
}

func (s *fakeOAuthASStore) GetClient(_ context.Context, clientID string) (*domain.OAuthClient, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	client := s.clients[clientID]
	if client == nil {
		return nil, nil
	}
	copy := *client
	return &copy, nil
}

func (s *fakeOAuthASStore) CreateAuthRequest(_ context.Context, request *domain.OAuthAuthRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	copy := *request
	s.requests[request.RequestHash] = &copy
	return nil
}

func (s *fakeOAuthASStore) matchRequest(requestHash, bindingHash string, now time.Time) (*domain.OAuthAuthRequest, error) {
	request := s.requests[requestHash]
	switch {
	case request == nil:
		return nil, nil
	case request.BrowserBindingHash != bindingHash:
		return nil, domain.ErrOAuthBrowserMismatch
	case !request.ExpiresAt.After(now):
		return nil, domain.ErrOAuthRecordExpired
	}
	return request, nil
}

func (s *fakeOAuthASStore) GetAuthRequest(_ context.Context, requestHash, bindingHash string, now time.Time) (*domain.OAuthAuthRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	request, err := s.matchRequest(requestHash, bindingHash, now)
	if request == nil || err != nil {
		return nil, err
	}
	copy := *request
	return &copy, nil
}

func (s *fakeOAuthASStore) SetAuthRequestCSRF(_ context.Context, requestHash, bindingHash, csrfHash string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	request, err := s.matchRequest(requestHash, bindingHash, now)
	if err != nil {
		return err
	}
	if request == nil {
		return domain.ErrOAuthRecordNotFound
	}
	request.CSRFHash = csrfHash
	return nil
}

func (s *fakeOAuthASStore) takeRequest(requestHash, bindingHash, csrfHash string, now time.Time) (*domain.OAuthAuthRequest, error) {
	request := s.requests[requestHash]
	if request == nil || request.BrowserBindingHash != bindingHash || request.CSRFHash != csrfHash || !request.ExpiresAt.After(now) {
		return nil, domain.ErrOAuthRecordNotFound
	}
	delete(s.requests, requestHash)
	return request, nil
}

func (s *fakeOAuthASStore) DeleteAuthRequest(_ context.Context, requestHash, bindingHash, csrfHash string, now time.Time) (*domain.OAuthAuthRequest, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.takeRequest(requestHash, bindingHash, csrfHash, now)
}

func (s *fakeOAuthASStore) SaveKeyPreview(_ context.Context, hash, binding, csrf string, proof domain.OAuthKeyConsent, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	request, err := s.matchRequest(hash, binding, now)
	if err != nil {
		return err
	}
	if request == nil || request.CSRFHash != csrf {
		return domain.ErrOAuthRecordNotFound
	}
	if s.previews == nil {
		s.previews = make(map[string]domain.OAuthKeyConsent)
	}
	s.previews[hash] = proof
	return nil
}

func (s *fakeOAuthASStore) ConsumeAuthRequestForCode(_ context.Context, requestHash, bindingHash, csrfHash string, code *domain.OAuthAuthorizationCode, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if code.Subject.CredentialID != nil && (code.KeyPreview == nil || !reflect.DeepEqual(s.previews[requestHash], *code.KeyPreview)) {
		return domain.ErrOAuthRecordNotFound
	}
	request, err := s.takeRequest(requestHash, bindingHash, csrfHash, now)
	if err != nil {
		return err
	}
	if request.ClientID != code.ClientID || request.RedirectURI != code.RedirectURI ||
		request.CodeChallenge != code.CodeChallenge || request.Resource != code.Resource {
		s.requests[requestHash] = request
		return domain.ErrOAuthRecordNotFound
	}
	copy := *code
	s.codes[code.CodeHash] = &copy
	return nil
}

func (s *fakeOAuthASStore) revokeFamily(grant *domain.OAuthGrant, reason string, now time.Time) {
	if grant.RevokedAt == nil {
		grant.RevokedAt = &now
		grant.RevokedReason = reason
	}
	for _, token := range s.access {
		if token.GrantID == grant.ID && token.RevokedAt == nil {
			token.RevokedAt = &now
		}
	}
	for _, token := range s.refresh {
		if token.GrantID == grant.ID && token.RevokedAt == nil {
			token.RevokedAt = &now
		}
	}
}

func (s *fakeOAuthASStore) grantCopy(grant *domain.OAuthGrant) *domain.OAuthGrant {
	if grant == nil {
		return nil
	}
	copy := *grant
	copy.Scopes = append([]string(nil), grant.Scopes...)
	if client := s.clients[grant.ClientID]; client != nil {
		copy.ClientName = client.ClientName
	}
	return &copy
}

// requireCompleteOAuthTokenIssue mirrors the PostgreSQL store: an issue is
// checked only after validate succeeds, immediately before rows are written.
func requireCompleteOAuthTokenIssue(issue OAuthTokenIssue, requireGrantID bool) error {
	if (requireGrantID && issue.GrantID == uuid.Nil) ||
		issue.AccessToken.TokenHash == "" || issue.RefreshToken.TokenHash == "" ||
		issue.AccessToken.ExpiresAt.IsZero() || issue.RefreshToken.ExpiresAt.IsZero() || issue.GrantExpiresAt.IsZero() {
		return errors.New("oauth token issue is incomplete")
	}
	return nil
}

func (s *fakeOAuthASStore) RedeemAuthorizationCode(_ context.Context, codeHash string, now time.Time, validate func(domain.OAuthAuthorizationCode) error, issue OAuthTokenIssue) (*domain.OAuthGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	code := s.codes[codeHash]
	if code == nil {
		return nil, domain.ErrOAuthRecordNotFound
	}
	if code.UsedAt != nil {
		var grant *domain.OAuthGrant
		if code.IssuedGrantID != nil {
			grant = s.grants[*code.IssuedGrantID]
		}
		if grant != nil {
			s.revokeFamily(grant, domain.OAuthRevokedCodeReplay, now)
		}
		return s.grantCopy(grant), domain.ErrOAuthCodeReplayed
	}
	if !code.ExpiresAt.After(now) {
		return nil, domain.ErrOAuthRecordExpired
	}
	if err := validate(*code); err != nil {
		return nil, err
	}
	if err := requireCompleteOAuthTokenIssue(issue, true); err != nil {
		return nil, err
	}
	if s.redeemInsertErr != nil {
		return nil, s.redeemInsertErr
	}
	grant := &domain.OAuthGrant{
		ID:        issue.GrantID,
		ClientID:  code.ClientID,
		Subject:   code.Subject,
		Resource:  code.Resource,
		Scopes:    append([]string(nil), code.Scopes...),
		CreatedAt: now,
		ExpiresAt: issue.GrantExpiresAt,
	}
	s.grants[grant.ID] = grant
	accessToken, refreshToken := issue.AccessToken, issue.RefreshToken
	s.access[accessToken.TokenHash] = &accessToken
	s.refresh[refreshToken.TokenHash] = &refreshToken
	code.UsedAt = &now
	grantID := grant.ID
	code.IssuedGrantID = &grantID
	return s.grantCopy(grant), nil
}

func (s *fakeOAuthASStore) RotateRefreshToken(_ context.Context, tokenHash string, now time.Time, validate func(domain.OAuthGrant, domain.OAuthRefreshToken) error, issue OAuthTokenIssue) (*domain.OAuthGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.refresh[tokenHash]
	if token == nil {
		return nil, domain.ErrOAuthRecordNotFound
	}
	grant := s.grants[token.GrantID]
	if grant == nil {
		return nil, domain.ErrOAuthRecordNotFound
	}
	if token.UsedAt != nil {
		s.revokeFamily(grant, domain.OAuthRevokedRefreshReplay, now)
		return s.grantCopy(grant), domain.ErrOAuthRefreshReplayed
	}
	if token.RevokedAt != nil || grant.RevokedAt != nil {
		return s.grantCopy(grant), domain.ErrOAuthGrantRevoked
	}
	if !token.ExpiresAt.After(now) || !grant.ExpiresAt.After(now) {
		return nil, domain.ErrOAuthRecordExpired
	}
	if err := validate(*s.grantCopy(grant), *token); err != nil {
		return nil, err
	}
	if err := requireCompleteOAuthTokenIssue(issue, false); err != nil {
		return nil, err
	}
	token.UsedAt = &now
	newID := issue.RefreshToken.ID
	token.ReplacedByTokenID = &newID
	refreshToken := issue.RefreshToken
	parentID := token.ID
	refreshToken.ParentTokenID = &parentID
	s.refresh[refreshToken.TokenHash] = &refreshToken
	accessToken := issue.AccessToken
	s.access[accessToken.TokenHash] = &accessToken
	grant.ExpiresAt = issue.GrantExpiresAt
	if len(issue.Scopes) > 0 {
		grant.Scopes = append([]string(nil), issue.Scopes...)
	}
	return s.grantCopy(grant), nil
}

func (s *fakeOAuthASStore) GetAccessTokenGrant(_ context.Context, tokenHash string) (*domain.OAuthAccessToken, *domain.OAuthGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.access[tokenHash]
	if token == nil {
		return nil, nil, nil
	}
	copy := *token
	return &copy, s.grantCopy(s.grants[token.GrantID]), nil
}

func (s *fakeOAuthASStore) RevokeAccessToken(_ context.Context, tokenHash, clientID string, now time.Time) (*domain.OAuthGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.access[tokenHash]
	if token == nil || clientID == "" {
		return nil, nil
	}
	grant := s.grants[token.GrantID]
	if grant == nil || grant.ClientID != clientID {
		return nil, nil
	}
	token.RevokedAt = &now
	return s.grantCopy(grant), nil
}

func (s *fakeOAuthASStore) RevokeGrantByRefreshToken(_ context.Context, tokenHash, clientID, reason string, now time.Time) (*domain.OAuthGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.refresh[tokenHash]
	if token == nil || clientID == "" {
		return nil, nil
	}
	grant := s.grants[token.GrantID]
	if grant == nil || grant.ClientID != clientID {
		return nil, nil
	}
	s.revokeFamily(grant, reason, now)
	return s.grantCopy(grant), nil
}

func (s *fakeOAuthASStore) activeGrant(grant *domain.OAuthGrant, now time.Time) bool {
	return grant != nil && grant.RevokedAt == nil && grant.ExpiresAt.After(now)
}

func (s *fakeOAuthASStore) RevokeGrant(_ context.Context, grantID uuid.UUID, reason string, now time.Time) (*domain.OAuthGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	grant := s.grants[grantID]
	if !s.activeGrant(grant, now) {
		return nil, nil
	}
	s.revokeFamily(grant, reason, now)
	return s.grantCopy(grant), nil
}

func ownedOAuthGrant(grant *domain.OAuthGrant, filter domain.OAuthGrantOwnerFilter) bool {
	if grant.Subject.TeamID != filter.TeamID || grant.Subject.AuthSource != filter.AuthSource {
		return false
	}
	switch filter.AuthSource {
	case domain.OAuthAuthSourceTeamKey:
		return filter.CredentialID != nil && grant.Subject.CredentialID != nil && *grant.Subject.CredentialID == *filter.CredentialID
	case domain.OAuthAuthSourceSSO:
		return filter.IdentityID != nil && grant.Subject.IdentityID == *filter.IdentityID
	}
	return false
}

func (s *fakeOAuthASStore) RevokeOwnedGrant(_ context.Context, filter domain.OAuthGrantOwnerFilter, grantID uuid.UUID, reason string, now time.Time) (*domain.OAuthGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	grant := s.grants[grantID]
	if !s.activeGrant(grant, now) || !ownedOAuthGrant(grant, filter) {
		return nil, nil
	}
	s.revokeFamily(grant, reason, now)
	return s.grantCopy(grant), nil
}

func (s *fakeOAuthASStore) ListOwnedGrants(_ context.Context, filter domain.OAuthGrantOwnerFilter, now time.Time) ([]*domain.OAuthGrant, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []*domain.OAuthGrant
	for _, grant := range s.grants {
		if s.activeGrant(grant, now) && ownedOAuthGrant(grant, filter) {
			result = append(result, s.grantCopy(grant))
		}
	}
	return result, nil
}

func (s *fakeOAuthASStore) ListActiveGrants(_ context.Context, teamID *uuid.UUID, limit, offset int, now time.Time) ([]*domain.OAuthGrant, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result []*domain.OAuthGrant
	for _, grant := range s.grants {
		if s.activeGrant(grant, now) && (teamID == nil || grant.Subject.TeamID == *teamID) {
			result = append(result, s.grantCopy(grant))
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID.String() < result[j].ID.String() })
	total := int64(len(result))
	if offset > len(result) {
		offset = len(result)
	}
	result = result[offset:]
	if limit < len(result) {
		result = result[:limit]
	}
	return result, total, nil
}

func (s *fakeOAuthASStore) CountActiveGrants(_ context.Context, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var count int64
	for _, grant := range s.grants {
		if s.activeGrant(grant, now) {
			count++
		}
	}
	return count, nil
}

func (s *fakeOAuthASStore) TouchGrantsLastUsed(_ context.Context, updates []domain.OAuthGrantActivity) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.touchErr != nil {
		return s.touchErr
	}
	s.touched = append(s.touched, updates...)
	return nil
}

func (s *fakeOAuthASStore) Prune(_ context.Context, now time.Time) (domain.OAuthPruneResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var result domain.OAuthPruneResult
	for hash, request := range s.requests {
		if !request.ExpiresAt.After(now) {
			delete(s.requests, hash)
			result.AuthRequests++
		}
	}
	for hash, code := range s.codes {
		if code.ExpiresAt.Before(now) {
			delete(s.codes, hash)
			result.Codes++
		}
	}
	result.ClientsRetainedForHistory = s.pruneRetained
	return result, nil
}

func (s *fakeOAuthASStore) grant(id uuid.UUID) domain.OAuthGrant {
	s.mu.Lock()
	defer s.mu.Unlock()
	return *s.grantCopy(s.grants[id])
}

// fakeOAuthCredentials models the credential repository lookups used by the
// service: GetActiveByPrefix and GetActiveByID return only active credentials
// including their key hash, as the PostgreSQL adapter does.
type fakeOAuthCredentials struct {
	mu   sync.Mutex
	byID map[uuid.UUID]*domain.Credential
	now  func() time.Time
}

func (c *fakeOAuthCredentials) active(credential *domain.Credential) bool {
	return credential != nil && credential.RevokedAt == nil && (credential.ExpiresAt == nil || credential.ExpiresAt.After(c.now()))
}

func (c *fakeOAuthCredentials) GetActiveByPrefix(_ context.Context, prefix string) (*domain.Credential, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, credential := range c.byID {
		if credential.KeyPrefix == prefix && c.active(credential) {
			copy := *credential
			copy.Scopes = append([]string(nil), credential.Scopes...)
			return &copy, nil
		}
	}
	return nil, nil
}

func (c *fakeOAuthCredentials) GetByIDForTeam(_ context.Context, teamID, id uuid.UUID) (*domain.Credential, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	credential := c.byID[id]
	if credential == nil || credential.TeamID != teamID {
		return nil, nil
	}
	copy := *credential
	copy.KeyHash = ""
	return &copy, nil
}

func (c *fakeOAuthCredentials) GetActiveByID(_ context.Context, id uuid.UUID) (*domain.Credential, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	credential := c.byID[id]
	if !c.active(credential) {
		return nil, nil
	}
	copy := *credential
	copy.Scopes = append([]string(nil), credential.Scopes...)
	copy.EffectiveMemoryGrants = append([]string(nil), credential.EffectiveMemoryGrants...)
	return &copy, nil
}

// rotate replaces key material in place like RotateForTeam, without the
// lifecycle grant revocation, to prove the fingerprint check stands alone.
func (c *fakeOAuthCredentials) rotate(t *testing.T, id uuid.UUID) string {
	t.Helper()
	raw, err := crypto.GenerateRawKey()
	require.NoError(t, err)
	hash, err := crypto.HashKey(raw)
	require.NoError(t, err)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byID[id].KeyHash = hash
	c.byID[id].KeyPrefix = crypto.GetKeyPrefix(raw)
	return raw
}

func (c *fakeOAuthCredentials) revoke(id uuid.UUID, at time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.byID[id].RevokedAt = &at
}

type oauthAuditRecorder struct {
	AuditService
	mu      sync.Mutex
	entries []AuditLogEntry
}

func (r *oauthAuditRecorder) Append(_ context.Context, entry AuditLogEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, entry)
	return nil
}

func (r *oauthAuditRecorder) all() []AuditLogEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AuditLogEntry(nil), r.entries...)
}

type oauthTestFixture struct {
	t           *testing.T
	clock       *oauthTestClock
	store       *fakeOAuthASStore
	credentials *fakeOAuthCredentials
	ssoRepo     *ssoRepositoryStub
	sso         *SSOService
	audit       *oauthAuditRecorder
	logs        *bytes.Buffer
	service     *OAuthASService

	teamA, teamB uuid.UUID
	keyA, keyB   string
	credA, credB uuid.UUID

	providerID   uuid.UUID
	identity     *domain.SSOIdentity
	ssoA, ssoB   *domain.SSOTeamMembership
	ssoSession   string
	ssoCSRF      string
	redirectURI  string
	clientID     string
	verifier     string
	challenge    string
	secretsShown []string
}

func newOAuthTestFixture(t *testing.T) *oauthTestFixture {
	return newOAuthTestFixtureWithTransport(t, nil)
}

func newOAuthTestFixtureWithTransport(t *testing.T, transport http.RoundTripper) *oauthTestFixture {
	t.Helper()
	clock := &oauthTestClock{now: time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)}
	f := &oauthTestFixture{
		t:          t,
		clock:      clock,
		store:      newFakeOAuthASStore(),
		audit:      &oauthAuditRecorder{},
		logs:       &bytes.Buffer{},
		teamA:      uuid.New(),
		teamB:      uuid.New(),
		providerID: uuid.New(),
	}
	f.credentials = &fakeOAuthCredentials{byID: map[uuid.UUID]*domain.Credential{}, now: clock.Now}
	f.keyA, f.credA = f.addCredential(f.teamA, "Team A", []string{CredentialScopeRead, CredentialScopeWrite})
	f.keyB, f.credB = f.addCredential(f.teamB, "Team B", []string{CredentialScopeRead})

	f.identity = &domain.SSOIdentity{ID: uuid.New(), ProviderID: f.providerID, Subject: "sso-subject", Email: "user@example.test", DisplayName: "SSO User", Active: true}
	f.ssoA = newSSOOAuthMembership(f.providerID, f.identity.ID, f.identity.Subject, f.teamA)
	f.ssoA.Team.Name = "Team A"
	f.ssoB = newSSOOAuthMembership(f.providerID, f.identity.ID, f.identity.Subject, f.teamB)
	f.ssoB.Team.Name = "Team B"
	mappingA := newSSOOAuthMapping(f.providerID, f.teamA)
	mappingA.Scopes = []string{CredentialScopeRead, CredentialScopeWrite}
	mappingB := newSSOOAuthMapping(f.providerID, f.teamB)
	f.ssoSession, f.ssoCSRF = "sso-session-secret-value-0123456789", "sso-csrf-secret-value-0123456789"
	provider := &domain.SSOProvider{ID: f.providerID, Name: "Corp", Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://idp.example.test", ClientID: "corp", Enabled: true}
	f.ssoRepo = &ssoRepositoryStub{
		t:            t,
		providers:    map[uuid.UUID]*domain.SSOProvider{f.providerID: provider},
		providerList: []*domain.SSOProvider{provider},
		identities:   map[uuid.UUID]*domain.SSOIdentity{f.identity.ID: f.identity},
		teamProfiles: []*domain.SSOTeamMembership{f.ssoA, f.ssoB},
		ssoProfiles:  map[uuid.UUID]*domain.SSOTeamMembership{f.ssoA.Membership.OwnerID: f.ssoA, f.ssoB.Membership.OwnerID: f.ssoB},
		cache: &domain.SSOEntitlementCache{
			ProviderID: f.providerID, Subject: f.identity.Subject, Groups: []string{"memory-users"},
			Status: "active", CheckedAt: clock.Now(), ExpiresAt: clock.Now().Add(24 * time.Hour),
		},
		mappings: []*domain.SSOGroupMapping{mappingA, mappingB},
		sessions: map[string]*domain.SSOSession{
			HashSSOToken(f.ssoSession): {
				SessionHash: HashSSOToken(f.ssoSession), IdentityID: f.identity.ID, ProviderID: f.providerID,
				MembershipID: f.ssoA.Membership.ID, OwnerID: f.ssoA.Membership.OwnerID, TeamID: f.teamA,
				CSRFHash: HashSSOToken(f.ssoCSRF), ExpiresAt: clock.Now().Add(time.Hour), CreatedAt: clock.Now(),
			},
		},
	}
	f.sso = NewSSOService(f.ssoRepo, SSOConfig{
		RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: oauthTestBase}},
		Now:           clock.Now,
	})
	logger := observability.NewConsoleWithProtector(observability.LevelTrace, nil, f.logs)
	f.service = NewOAuthASService(OAuthASDeps{
		Store:                    f.store,
		Authority:                f.sso,
		SSO:                      f.sso,
		SSOStore:                 f.ssoRepo,
		Credentials:              f.credentials,
		CredentialVerifier:       crypto.NewArgon2Verifier(2),
		CredentialLookupPrefixes: crypto.GetLookupPrefixes,
		Audit:                    f.audit,
		Logger:                   logger,
		CIMDTransport:            transport,
		Now:                      clock.Now,
	})
	f.redirectURI = "http://127.0.0.1:43123/callback"
	f.verifier = strings.Repeat("v", 20) + "-._~" + strings.Repeat("A", 30)
	f.challenge = oauth2.S256ChallengeFromVerifier(f.verifier)
	f.secretsShown = []string{f.keyA, f.keyB, f.ssoSession, f.ssoCSRF, f.verifier}
	return f
}

func (f *oauthTestFixture) addCredential(teamID uuid.UUID, teamName string, scopes []string) (string, uuid.UUID) {
	f.t.Helper()
	raw, err := crypto.GenerateRawKey()
	require.NoError(f.t, err)
	hash, err := crypto.HashKey(raw)
	require.NoError(f.t, err)
	credential := &domain.Credential{
		ID:                        uuid.New(),
		ActorIdentityID:           uuid.New(),
		MembershipID:              uuid.New(),
		OwnerID:                   uuid.New(),
		TeamID:                    teamID,
		TeamName:                  teamName,
		Name:                      teamName + " key",
		KeyHash:                   hash,
		KeyPrefix:                 crypto.GetKeyPrefix(raw),
		Scopes:                    append([]string(nil), scopes...),
		EffectiveMemoryGrants:     append([]string(nil), scopes...),
		Role:                      CredentialRoleMember,
		RateLimit:                 120,
		MemorySpaceID:             uuid.New(),
		MemorySpaceGeneration:     1,
		TeamSharedSpaceID:         uuid.New(),
		TeamSharedSpaceGeneration: 1,
	}
	f.credentials.byID[credential.ID] = credential
	return raw, credential.ID
}

// registerClient registers a DCR client for the fixture redirect URI.
func (f *oauthTestFixture) registerClient() string {
	f.t.Helper()
	body := `{"client_name":"Claude","redirect_uris":["http://127.0.0.1/callback"],"token_endpoint_auth_method":"client_secret_post"}`
	client, err := f.service.RegisterClient(f.t.Context(), []byte(body), "198.51.100.7")
	require.NoError(f.t, err)
	f.clientID = client.ClientID
	return client.ClientID
}

func (f *oauthTestFixture) authorizeInput(resource string) OAuthAuthorizeInput {
	input := OAuthAuthorizeInput{
		ClientID:            f.clientID,
		RedirectURI:         f.redirectURI,
		ResponseType:        "code",
		State:               "client-state",
		CodeChallenge:       f.challenge,
		CodeChallengeMethod: domain.OAuthCodeChallengeS256,
		ClientIP:            "198.51.100.7",
	}
	if resource != "" {
		input.Resources = []string{resource}
	}
	return input
}

type oauthPendingConsent struct {
	requestID string
	binding   string
	csrf      string
}

func (f *oauthTestFixture) begin(resource string) oauthPendingConsent {
	f.t.Helper()
	start, err := f.service.BeginAuthorization(f.t.Context(), f.authorizeInput(resource))
	require.NoError(f.t, err)
	view, err := f.service.LoadConsent(f.t.Context(), start.RequestID, start.BrowserBinding)
	require.NoError(f.t, err)
	f.secretsShown = append(f.secretsShown, start.RequestID, start.BrowserBinding, view.CSRFToken)
	return oauthPendingConsent{requestID: start.RequestID, binding: start.BrowserBinding, csrf: view.CSRFToken}
}

func (f *oauthTestFixture) approveKey(pending oauthPendingConsent, key string) (string, error) {
	preview, err := f.service.PreviewTeamKey(f.t.Context(), pending.requestID, pending.binding, pending.csrf, key, "198.51.100.7")
	if err != nil {
		return "", err
	}
	return f.service.Approve(f.t.Context(), pending.requestID, pending.binding, pending.csrf,
		OAuthApproval{Method: OAuthApprovalTeamKey, TeamKey: key, PreviewID: preview.PreviewID}, "198.51.100.7")
}

func (f *oauthTestFixture) codeFrom(redirectURL string) string {
	f.t.Helper()
	parsed, err := url.Parse(redirectURL)
	require.NoError(f.t, err)
	code := parsed.Query().Get("code")
	require.NotEmpty(f.t, code)
	f.secretsShown = append(f.secretsShown, code)
	return code
}

func (f *oauthTestFixture) exchange(code string) (*OAuthTokenResponse, error) {
	response, err := f.service.ExchangeToken(f.t.Context(), OAuthTokenRequest{
		GrantType: oauthGrantAuthorizationCode, Code: code, CodeVerifier: f.verifier, ClientID: f.clientID, ClientIP: "198.51.100.7",
	})
	if response != nil {
		f.secretsShown = append(f.secretsShown, response.AccessToken, response.RefreshToken)
	}
	return response, err
}

// connect completes a team_key authorization for resource and returns tokens.
func (f *oauthTestFixture) connect(resource, key string) *OAuthTokenResponse {
	f.t.Helper()
	if f.clientID == "" {
		f.registerClient()
	}
	redirectURL, err := f.approveKey(f.begin(resource), key)
	require.NoError(f.t, err)
	tokens, err := f.exchange(f.codeFrom(redirectURL))
	require.NoError(f.t, err)
	return tokens
}

func (f *oauthTestFixture) refresh(refreshToken string) (*OAuthTokenResponse, error) {
	response, err := f.service.ExchangeToken(f.t.Context(), OAuthTokenRequest{
		GrantType: oauthGrantRefreshToken, RefreshToken: refreshToken, ClientID: f.clientID, ClientIP: "198.51.100.7",
	})
	if response != nil {
		f.secretsShown = append(f.secretsShown, response.AccessToken, response.RefreshToken)
	}
	return response, err
}

type oauthLogRecord map[string]any

func (f *oauthTestFixture) logRecords() []oauthLogRecord {
	f.t.Helper()
	var records []oauthLogRecord
	for _, line := range strings.Split(strings.TrimSpace(f.logs.String()), "\n") {
		if line == "" {
			continue
		}
		var record oauthLogRecord
		require.NoError(f.t, json.Unmarshal([]byte(line), &record), line)
		records = append(records, record)
	}
	return records
}

// requireLog asserts one record carries the stage and reason_code. An empty
// reason matches a record without reason_code (a success event).
func (f *oauthTestFixture) requireLog(stage, reason string) oauthLogRecord {
	f.t.Helper()
	for _, record := range f.logRecords() {
		got, present := record["reason_code"]
		if record["stage"] == stage && ((reason == "" && !present) || (present && got == reason)) {
			return record
		}
	}
	f.t.Fatalf("no log record with stage=%s reason_code=%s in:\n%s", stage, reason, f.logs.String())
	return nil
}

// requireNoSecretsLogged asserts no presented or minted secret reached logs.
func (f *oauthTestFixture) requireNoSecretsLogged() {
	f.t.Helper()
	output := f.logs.String()
	for _, secret := range f.secretsShown {
		if secret != "" {
			require.NotContains(f.t, output, secret)
		}
	}
	require.NotContains(f.t, output, "dmoa_")
	require.NotContains(f.t, output, "dmor_")
}

func (f *oauthTestFixture) aliasResource(alias string) string {
	return OAuthCanonicalResource(oauthTestBase, domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: alias})
}

func newSSOOAuthMembership(providerID, identityID uuid.UUID, subject string, teamID uuid.UUID) *domain.SSOTeamMembership {
	return &domain.SSOTeamMembership{
		Team: domain.Team{ID: teamID, Name: "OAuth Team"},
		Membership: domain.Membership{
			ID:              uuid.New(),
			MemorySpaceID:   uuid.New(),
			ActorIdentityID: identityID,
			TeamID:          teamID,
			OwnerID:         uuid.New(),
			Name:            "OAuth User",
			Grants:          []string{CredentialScopeRead, CredentialScopeWrite},
			Role:            CredentialRoleMember,
			Status:          "active",
			SSOProviderID:   &providerID,
			SSOSubject:      subject,
			SSOGroupID:      "memory-users",
		},
	}
}

func newSSOOAuthMapping(providerID, teamID uuid.UUID) *domain.SSOGroupMapping {
	return &domain.SSOGroupMapping{
		ID:         uuid.New(),
		ProviderID: providerID,
		TeamID:     teamID,
		GroupID:    "memory-users",
		Scopes:     []string{CredentialScopeRead},
		Role:       CredentialRoleMember,
		Enabled:    true,
	}
}
