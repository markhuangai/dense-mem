package access

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/stretchr/testify/require"
)

type transferTokenSessionStore struct {
	controlIdentityRepositoryStub
	tokenSessions map[string]struct {
		csrf    string
		expires time.Time
	}
}

func (r *transferTokenSessionStore) CreateControlTokenSession(_ context.Context, hash, csrf string, expires time.Time) error {
	if r.tokenSessions == nil {
		r.tokenSessions = map[string]struct {
			csrf    string
			expires time.Time
		}{}
	}
	r.tokenSessions[hash] = struct {
		csrf    string
		expires time.Time
	}{csrf, expires}
	return nil
}
func (r *transferTokenSessionStore) GetControlTokenSession(_ context.Context, hash string) (string, time.Time, error) {
	session := r.tokenSessions[hash]
	return session.csrf, session.expires, nil
}
func (r *transferTokenSessionStore) DeleteControlTokenSession(_ context.Context, hash string) error {
	delete(r.tokenSessions, hash)
	return nil
}

func TestTeamTransferTokenDelegationSurvivesSessionExpiryAndRejectsRotation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	repository := &transferTokenSessionStore{}
	service := NewControlIdentityService(repository, nil, ControlIdentityConfig{ControlToken: "synthetic-transfer-control-token", Now: func() time.Time { return now }})
	first, err := service.CreateTokenSession(ctx, "synthetic-transfer-control-token")
	require.NoError(t, err)
	actor, err := service.ControlTransferActor(ctx, first.SessionToken, first.CSRFToken)
	require.NoError(t, err)
	require.Equal(t, 64, len(actor.Reference))
	require.Equal(t, 64, len(actor.AuthorityVersion))
	require.Equal(t, uuid.Nil, actor.IdentityID)
	require.True(t, !strings.Contains(actor.Reference, first.SessionToken) && !strings.Contains(actor.Reference, first.CSRFToken), "delegation references must exclude authentication material")
	second, err := service.CreateTokenSession(ctx, "synthetic-transfer-control-token")
	require.NoError(t, err)
	another, err := service.ControlTransferActor(ctx, second.SessionToken, second.CSRFToken)
	require.NoError(t, err)
	require.True(t, actor.Reference != another.Reference, "independent token sessions must not share a private actor reference")
	_, err = service.ControlTransferActor(ctx, first.SessionToken, second.CSRFToken)
	require.ErrorIs(t, err, ErrControlCSRFInvalid)
	require.NoError(t, service.LogoutTokenSession(ctx, first.SessionToken, "synthetic-transfer-control-token"))
	_, err = service.ControlTransferActor(ctx, first.SessionToken, first.CSRFToken)
	require.ErrorIs(t, err, ErrControlSessionInvalid)
	require.NoError(t, service.CheckControlAuthority(ctx, *actor))
	now = second.ExpiresAt.Add(time.Nanosecond)
	_, err = service.ControlTransferActor(ctx, second.SessionToken, second.CSRFToken)
	require.ErrorIs(t, err, ErrControlSessionInvalid)
	require.NoError(t, service.CheckControlAuthority(ctx, *actor))
	rotated := NewControlIdentityService(repository, nil, ControlIdentityConfig{ControlToken: "rotated-synthetic-transfer-control-token", Now: func() time.Time { return now }})
	require.ErrorIs(t, rotated.CheckControlAuthority(ctx, *actor), ErrControlAccessDenied)
	forged := *actor
	forged.Reference = strings.Repeat("0", 64)
	require.ErrorIs(t, service.CheckControlAuthority(ctx, forged), ErrControlAccessDenied)
}

func TestTeamTransferSSODelegationRechecksCurrentAuthority(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	provider, identity := uuid.New(), uuid.New()
	repository := &controlIdentityRepositoryStub{session: &domain.ControlSession{SessionHash: HashSSOToken("synthetic-sso-cookie"), IdentityID: identity, ProviderID: provider, GroupIDs: []string{"admins"}, CSRFHash: HashSSOToken("synthetic-sso-csrf"), ExpiresAt: now.Add(time.Hour)}, groups: []*domain.ControlAdminGroup{{ProviderID: provider, GroupID: "admins", Enabled: true}}}
	sso := &controlIdentitySSORepositoryStub{identity: &domain.SSOIdentity{ID: identity, ProviderID: provider, Subject: "verified-subject", ExternalID: "verified-external", Active: true}, provider: &domain.SSOProvider{ID: provider, Enabled: true, Kind: domain.SSOProviderKindGenericOIDC, IssuerURL: "https://transfer-issuer.example.test", ClientID: "transfer-client", GroupsEndpoint: "https://transfer-groups.example.test/{subject}"}}
	groups := &controlIdentityGroupResolver{groups: []string{"admins"}}
	service := NewControlIdentityService(repository, sso, ControlIdentityConfig{GroupResolver: groups, Now: func() time.Time { return now }})
	actor, err := service.ControlTransferActor(t.Context(), "synthetic-sso-cookie", "synthetic-sso-csrf")
	require.NoError(t, err)
	require.NoError(t, service.CheckControlAuthority(t.Context(), *actor))
	require.Equal(t, identity, actor.IdentityID)
	groups.groups = []string{"ordinary-users"}
	require.ErrorIs(t, service.CheckControlAuthority(t.Context(), *actor), ErrControlAccessDenied)
	groups.groups = []string{"admins"}
	repository.groups[0].Enabled = false
	require.ErrorIs(t, service.CheckControlAuthority(t.Context(), *actor), ErrControlAccessDenied)
	repository.groups[0].Enabled = true
	sso.identity.Active = false
	require.ErrorIs(t, service.CheckControlAuthority(t.Context(), *actor), ErrControlAccessDenied)
	sso.identity.Active = true
	sso.provider.Enabled = false
	require.ErrorIs(t, service.CheckControlAuthority(t.Context(), *actor), ErrControlAccessDenied)
	sso.provider.Enabled = true
	sso.provider.ClientID = "changed-client-binding"
	require.ErrorIs(t, service.CheckControlAuthority(t.Context(), *actor), ErrControlAccessDenied)
	sso.provider.ClientID = "transfer-client"
	require.NoError(t, service.CheckControlAuthority(t.Context(), *actor))
}
