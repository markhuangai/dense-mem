package access

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
)

// A valid session at the start of consent is insufficient. Identity and
// membership have to agree when approval is submitted.
type consentAuthority struct {
	OAuthASSSOAuthority
	actor                                      *domain.AuthenticatedActor
	session                                    *SSOSessionInfo
	membership                                 *domain.Membership
	authenticateErr, currentErr, membershipErr error
}

func (a consentAuthority) AuthenticateSession(context.Context, string, string, bool) (*domain.AuthenticatedActor, error) {
	return a.actor, a.authenticateErr
}
func (a consentAuthority) CurrentSession(context.Context, string) (*SSOSessionInfo, error) {
	return a.session, a.currentErr
}
func (a consentAuthority) ValidateMembership(context.Context, *domain.Membership) (*domain.Membership, error) {
	return a.membership, a.membershipErr
}

func TestOAuthConsentRechecksSessionAndMembership(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	ctx := t.Context()
	p := f.begin("")
	actor, err := f.sso.AuthenticateSession(ctx, f.ssoSession, f.ssoCSRF, true)
	require.NoError(t, err)
	info, err := f.sso.CurrentSession(ctx, f.ssoSession)
	require.NoError(t, err)
	unavailable := &ssoEntitlementFailureDecision{Outcome: "unavailable", Reason: "transient"}
	failure := errors.New("directory offline")
	approval := OAuthApproval{Method: OAuthApprovalSSO, TeamID: &f.teamA, SSOSessionToken: f.ssoSession, SSOCSRFToken: f.ssoCSRF}
	for _, tc := range []struct {
		name   string
		change func(*consentAuthority)
		want   error
	}{
		{"disappeared", func(a *consentAuthority) { a.actor = nil }, ErrOAuthSSOSessionRequired},
		{"session expired", func(a *consentAuthority) { a.authenticateErr = ErrSSOSessionInvalid }, ErrOAuthSSOSessionRequired},
		{"access revoked", func(a *consentAuthority) { a.authenticateErr = ErrSSOAccessDenied }, ErrOAuthConsentDenied},
		{"authentication failed", func(a *consentAuthority) { a.authenticateErr = failure }, failure},
		{"session missing", func(a *consentAuthority) { a.session = nil }, ErrOAuthSSOSessionRequired},
		{"session invalidated", func(a *consentAuthority) { a.currentErr = ErrSSOSessionInvalid }, ErrOAuthSSOSessionRequired},
		{"session unavailable", func(a *consentAuthority) { a.currentErr = unavailable }, ErrOAuthASUnavailable},
		{"provider disabled", func(a *consentAuthority) { a.currentErr = ErrSSOProviderDisabled }, ErrOAuthConsentDenied},
		{"lookup failed", func(a *consentAuthority) { a.currentErr = failure }, failure},
		{"identity disabled", func(a *consentAuthority) { a.session.Identity.Active = false }, ErrOAuthConsentDenied},
		{"identity changed", func(a *consentAuthority) { a.session.Identity.ID = uuid.New() }, ErrOAuthSSOSessionRequired},
		{"membership stale", func(a *consentAuthority) { a.membershipErr = ErrSSOEntitlementRefreshStale }, ErrOAuthConsentDenied},
		{"membership unavailable", func(a *consentAuthority) { a.membershipErr = unavailable }, ErrOAuthASUnavailable},
		{"membership failed", func(a *consentAuthority) { a.membershipErr = failure }, failure},
		{"membership removed", func(a *consentAuthority) { a.membership = nil }, ErrOAuthConsentDenied},
		{"wrong team", func(a *consentAuthority) { a.membership.TeamID = f.teamB }, ErrOAuthConsentDenied},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, member := *info, f.ssoA.Membership
			check := consentAuthority{OAuthASSSOAuthority: f.sso, actor: actor, session: &session, membership: &member}
			tc.change(&check)
			f.service.sso = check
			redirect, err := f.service.Approve(ctx, p.requestID, p.binding, p.csrf, approval, "")
			require.ErrorIs(t, err, tc.want)
			require.Empty(t, redirect)
			require.Empty(t, f.store.codes)
		})
	}
	f.service.sso = f.sso
	redirect, err := f.service.Approve(ctx, p.requestID, p.binding, p.csrf, approval, "")
	require.NoError(t, err)
	require.NotEmpty(t, f.codeFrom(redirect))
	require.Len(t, f.store.codes, 1)
	f.requireNoSecretsLogged()
}

type interruptedConsentStore struct {
	OAuthASStore
	err error
}

func (s interruptedConsentStore) SetAuthRequestCSRF(context.Context, string, string, string, time.Time) error {
	return s.err
}
func (s interruptedConsentStore) DeleteAuthRequest(context.Context, string, string, string, time.Time) (*domain.OAuthAuthRequest, error) {
	return nil, s.err
}
func (s interruptedConsentStore) ConsumeAuthRequestForCode(context.Context, string, string, string, *domain.OAuthAuthorizationCode, time.Time) error {
	return s.err
}
func TestOAuthPendingConsentStorageFailures(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	ctx := t.Context()
	p := f.begin("")
	offline := errors.New("storage unavailable")
	for _, tc := range []struct{ cause, want error }{
		{domain.ErrOAuthRecordExpired, ErrOAuthRequestInvalid},
		{domain.ErrOAuthBrowserMismatch, ErrOAuthRequestInvalid},
		{domain.ErrOAuthRecordNotFound, ErrOAuthRequestInvalid},
		{offline, offline},
	} {
		f.service.store = interruptedConsentStore{f.store, tc.cause}
		view, err := f.service.LoadConsent(ctx, p.requestID, p.binding)
		require.ErrorIs(t, err, tc.want)
		require.Nil(t, view)
		redirect, err := f.approveKey(p, f.keyA)
		require.ErrorIs(t, err, tc.want)
		require.Empty(t, redirect)
		redirect, err = f.service.Deny(ctx, p.requestID, p.binding, p.csrf)
		require.ErrorIs(t, err, tc.want)
		require.Empty(t, redirect)
		require.Empty(t, f.store.codes)
	}
	f.service.store = f.store
	redirect, err := f.service.Deny(ctx, p.requestID, p.binding, p.csrf)
	require.NoError(t, err)
	require.Contains(t, redirect, "error=access_denied")
	_, err = f.approveKey(p, f.keyA)
	require.ErrorIs(t, err, ErrOAuthRequestInvalid)
	f.requireNoSecretsLogged()
}
func TestOAuthOwnerBoundaryAndUnavailableStorage(t *testing.T) {
	f := newOAuthTestFixture(t)
	ctx := t.Context()
	s := f.service
	actor := OAuthAuditActor{}
	id := uuid.New()
	for _, filter := range []domain.OAuthGrantOwnerFilter{
		{AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &f.credA},
		{TeamID: f.teamA, AuthSource: "unknown"},
		{TeamID: f.teamA, AuthSource: domain.OAuthAuthSourceSSO, IdentityID: &f.identity.ID, CredentialID: &f.credA},
		{TeamID: f.teamA, AuthSource: domain.OAuthAuthSourceTeamKey, IdentityID: &f.identity.ID},
	} {
		_, err := s.ListOwnedGrants(ctx, filter)
		require.ErrorIs(t, err, errOAuthOwnerFilterInvalid)
		require.ErrorIs(t, s.RevokeOwnedGrant(ctx, filter, id, actor), ErrOAuthGrantNotFound)
	}
	require.ErrorIs(t, s.RevokeGrantAsOperator(ctx, uuid.Nil, actor), ErrOAuthGrantNotFound)
	s.store = nil
	owner := domain.OAuthGrantOwnerFilter{TeamID: f.teamA, AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &f.credA}
	_, err := s.ListOwnedGrants(ctx, owner)
	require.ErrorIs(t, err, ErrOAuthASUnavailable)
	_, _, err = s.ListGrants(ctx, nil, 10, 0)
	require.ErrorIs(t, err, ErrOAuthASUnavailable)
	require.ErrorIs(t, s.RevokeOwnedGrant(ctx, owner, id, actor), ErrOAuthASUnavailable)
	require.ErrorIs(t, s.RevokeGrantAsOperator(ctx, id, actor), ErrOAuthASUnavailable)
	_, err = s.Status(ctx)
	require.ErrorIs(t, err, ErrOAuthASUnavailable)
	_, err = s.Prune(ctx)
	require.ErrorIs(t, err, ErrOAuthASUnavailable)
}
