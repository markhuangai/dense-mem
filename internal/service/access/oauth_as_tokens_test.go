package access

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func aliasTarget(alias string) domain.OAuthResourceTarget {
	return domain.OAuthResourceTarget{Kind: domain.OAuthResourceAlias, Alias: alias}
}

func requireProtocolError(t *testing.T, err error, code, reason string) *OAuthProtocolError {
	t.Helper()
	var protocolErr *OAuthProtocolError
	require.ErrorAs(t, err, &protocolErr)
	require.Equal(t, code, protocolErr.Code)
	require.Equal(t, reason, protocolErr.ReasonCode)
	return protocolErr
}

type heldOAuthAuthorityConfig struct {
	read func(context.Context) (SSORuntimeConfig, error)
}

func (r heldOAuthAuthorityConfig) SSORuntimeConfig(ctx context.Context) (SSORuntimeConfig, error) {
	return r.read(ctx)
}

func TestRecallHopBuiltinOAuthAuthorityRetainsOnlyCausalInterruption(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newOAuthTestFixture(t)
		tokens := f.connect(f.aliasResource("team-a"), f.keyA)
		ctx := t.Context()
		target := aliasTarget("team-a")
		actor, grant, err := f.service.AuthenticateBuiltinOAuthBearer(ctx, tokens.AccessToken, target)
		require.NoError(t, err)
		require.Equal(t, f.teamA, actor.Team.ID)
		require.NotEqual(t, uuid.Nil, grant)

		// Exercise the actual SSO authority lookup inside reauthentication, with
		// a deterministic dependency held until the child context ends.
		original := f.sso.runtimeConfigSource
		held := func(cancelInstead bool, read func(context.Context) (SSORuntimeConfig, error)) error {
			var live context.Context
			var cancel context.CancelFunc
			if cancelInstead {
				live, cancel = context.WithCancel(ctx)
			} else {
				live, cancel = context.WithTimeout(ctx, time.Second)
			}
			defer cancel()
			defer func() { f.sso.runtimeConfigSource = original }()
			reads := 0
			f.sso.runtimeConfigSource = heldOAuthAuthorityConfig{read: func(ioCtx context.Context) (SSORuntimeConfig, error) {
				reads++
				require.NoError(t, ioCtx.Err(), "authority I/O must actually start")
				if cancelInstead {
					cancel()
				}
				<-ioCtx.Done()
				return read(ioCtx)
			}}
			result, grantID, err := f.service.AuthenticateBuiltinOAuthBearer(live, tokens.AccessToken, target)
			require.Nil(t, result)
			require.Equal(t, uuid.Nil, grantID)
			require.Equal(t, 1, reads)
			require.NoError(t, ctx.Err())
			return err
		}
		ioInterrupted := func(ioCtx context.Context) (SSORuntimeConfig, error) {
			return SSORuntimeConfig{}, fmt.Errorf("held config read: %w", ioCtx.Err())
		}
		for _, interrupted := range []error{context.DeadlineExceeded, context.Canceled} {
			err := held(interrupted == context.Canceled, ioInterrupted)
			require.ErrorIs(t, err, interrupted)
			require.ErrorIs(t, err, ErrOAuthProviderUnavailable)
			require.Equal(t, "authority_unavailable", OAuthErrorReasonCode(err))
			require.NotErrorIs(t, err, ErrOAuthTokenInvalid)
		}
		err = held(false, func(context.Context) (SSORuntimeConfig, error) {
			return SSORuntimeConfig{}, errors.New("independent runtime settings failure")
		})
		require.ErrorIs(t, err, ErrOAuthProviderUnavailable)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, "authority_unavailable", OAuthErrorReasonCode(err))

		err = held(false, func(context.Context) (SSORuntimeConfig, error) {
			return SSORuntimeConfig{PublicBaseURL: "invalid"}, nil
		})
		require.ErrorIs(t, err, ErrOAuthProviderUnavailable)
		require.NotErrorIs(t, err, context.DeadlineExceeded, "an opaque unavailable mode is not a context cause")
		require.Equal(t, "authority_unavailable", OAuthErrorReasonCode(err))

		// When the still-live outer request rechecks, an actual withdrawal must
		// be classified as revocation, including when it races the child deadline.
		require.NoError(t, f.service.RevokeToken(ctx, tokens.AccessToken, "access_token", f.clientID, "127.0.0.1"))
		err = held(false, func(ioCtx context.Context) (SSORuntimeConfig, error) {
			return original.SSORuntimeConfig(ioCtx)
		})
		require.ErrorIs(t, err, ErrOAuthTokenInvalid)
		require.NotErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, "grant_revoked", OAuthErrorReasonCode(err))
		_, _, err = f.service.AuthenticateBuiltinOAuthBearer(ctx, tokens.AccessToken, target)
		require.ErrorIs(t, err, ErrOAuthTokenInvalid)
		require.Equal(t, "grant_revoked", OAuthErrorReasonCode(err))
		f.requireNoSecretsLogged()
	})
}

func TestBuiltinOAuthConnectionsAreIndependentAndResourceBound(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	tokensA := f.connect(f.aliasResource("team-a"), f.keyA)
	tokensB := f.connect(f.aliasResource("team-b"), f.keyB)
	require.Equal(t, "Bearer", tokensA.TokenType)
	require.Equal(t, int64(3600), tokensA.ExpiresIn)
	require.Equal(t, "read write", tokensA.Scope)
	require.Equal(t, "read", tokensB.Scope)
	require.Regexp(t, `^dmoa_[A-Za-z0-9_-]{43}$`, tokensA.AccessToken)
	require.Regexp(t, `^dmor_[A-Za-z0-9_-]{43}$`, tokensA.RefreshToken)

	actorA, grantA, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensA.AccessToken, aliasTarget("team-a"))
	require.NoError(t, err)
	require.Equal(t, f.teamA, actorA.Team.ID)
	require.NotNil(t, actorA.Credential)
	require.Equal(t, f.credA, actorA.Credential.ID)
	require.Equal(t, 120, actorA.Credential.RateLimit)
	require.Equal(t, []string{CredentialScopeRead, CredentialScopeWrite}, actorA.Membership.Grants)
	require.Equal(t, domain.OAuthAuthSourceTeamKey, f.store.grant(grantA).Subject.AuthSource)

	actorB, grantB, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensB.AccessToken, aliasTarget("team-b"))
	require.NoError(t, err)
	require.Equal(t, f.teamB, actorB.Team.ID)
	require.Equal(t, []string{CredentialScopeRead}, actorB.Membership.Grants)
	require.NotEqual(t, grantA, grantB)

	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensA.AccessToken, aliasTarget("team-b"))
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensA.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensA.RefreshToken, aliasTarget("team-a"))
	require.ErrorIs(t, err, ErrOAuthTokenInvalid, "a refresh token is never a bearer credential")
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), "dmoa_"+tokensA.AccessToken[5:20], aliasTarget("team-a"))
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)

	f.requireLog(oauthStageBearer, "resource_mismatch")
	f.requireLog(oauthStageBearer, "token_malformed")
	approved := f.requireLog(oauthStageConsentOK, "")
	require.Equal(t, f.teamA.String(), approved["team_id"])
	f.requireNoSecretsLogged()
}

func TestMCPConnectionCutoverKeySelectsTeamFromVerifiedCredential(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	pending := f.begin("")

	view, err := f.service.LoadConsent(t.Context(), pending.requestID, pending.binding)
	require.NoError(t, err)
	require.Equal(t, domain.OAuthResourceDefault, view.ResourceKind)
	require.Equal(t, "Claude", view.Client.ClientName)
	require.Equal(t, f.redirectURI, view.Client.RedirectURI, "the exact runtime loopback URI is bound")
	_, err = f.service.PreviewTeamKey(t.Context(), pending.requestID, pending.binding, pending.csrf, f.keyA, "")
	require.ErrorIs(t, err, ErrOAuthCSRFInvalid, "each consent load rotates the CSRF token")
	pending.csrf = view.CSRFToken
	f.secretsShown = append(f.secretsShown, view.CSRFToken)

	previewB, err := f.service.PreviewTeamKey(t.Context(), pending.requestID, pending.binding, pending.csrf, f.keyB, "")
	require.NoError(t, err)
	require.Equal(t, f.teamB, previewB.TeamID)
	_, err = f.service.PreviewTeamKey(t.Context(), pending.requestID, pending.binding, pending.csrf, "dm_live_not-a-real-key-0123456789abcdef", "")
	require.ErrorIs(t, err, ErrOAuthKeyInvalid)
	_, err = f.service.PreviewTeamKey(t.Context(), pending.requestID, pending.binding, pending.csrf, f.keyA+"x", "")
	require.ErrorIs(t, err, ErrOAuthKeyInvalid, "a matching prefix with the wrong secret fails Argon2id verification")

	preview, err := f.service.PreviewTeamKey(t.Context(), pending.requestID, pending.binding, pending.csrf, f.keyA, "")
	require.NoError(t, err)
	require.Equal(t, f.teamA, preview.TeamID)
	require.Equal(t, "Team A", preview.TeamName)
	require.Equal(t, []string{CredentialScopeRead, CredentialScopeWrite}, preview.Scopes)
	require.True(t, preview.PrivateMemory)
	require.Equal(t, "write", preview.TeamSharedAccess)

	redirectURL, err := f.approveKey(pending, f.keyA)
	require.NoError(t, err)
	parsed, err := url.Parse(redirectURL)
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:43123", parsed.Host)
	require.Equal(t, "client-state", parsed.Query().Get("state"))
	require.Equal(t, oauthTestBase, parsed.Query().Get("iss"))
	f.codeFrom(redirectURL)

	_, err = f.approveKey(pending, f.keyA)
	require.ErrorIs(t, err, ErrOAuthRequestInvalid, "a consumed request cannot mint a second code")
	_, err = f.service.LoadConsent(t.Context(), pending.requestID, pending.binding)
	require.ErrorIs(t, err, ErrOAuthRequestInvalid)

	f.requireLog(oauthStageConsentAuth, "csrf_invalid")
	f.requireLog(oauthStageConsentAuth, "key_invalid")
	f.requireNoSecretsLogged()
}

func TestConsentRequestIsBoundToBrowserAndExpires(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	pending := f.begin("")
	otherBinding, err := secureRandomToken(32)
	require.NoError(t, err)
	_, err = f.service.LoadConsent(t.Context(), pending.requestID, otherBinding)
	require.ErrorIs(t, err, ErrOAuthRequestInvalid)
	f.requireLog(oauthStageConsentAuth, "browser_mismatch")

	redirectURL, err := f.service.Deny(t.Context(), pending.requestID, pending.binding, pending.csrf)
	require.NoError(t, err)
	parsed, err := url.Parse(redirectURL)
	require.NoError(t, err)
	require.Equal(t, "access_denied", parsed.Query().Get("error"))
	require.Equal(t, "client-state", parsed.Query().Get("state"))
	require.Equal(t, oauthTestBase, parsed.Query().Get("iss"))
	require.Empty(t, parsed.Query().Get("code"))
	f.requireLog(oauthStageConsentDeny, "")

	expiring := f.begin("")
	f.clock.Advance(domain.OAuthAuthRequestTTL)
	_, err = f.approveKey(expiring, f.keyA)
	require.ErrorIs(t, err, ErrOAuthRequestInvalid)
	f.requireLog(oauthStageConsentAuth, "request_expired")
}

func TestAuthorizeRedirectsErrorsOnlyAfterClientAndRedirectAreVerified(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	var authorizeErr *OAuthAuthorizeError

	unknown := f.authorizeInput("")
	unknown.ClientID = "dmc_AAAAAAAAAAAAAAAAAAAAAA"
	_, err := f.service.BeginAuthorization(t.Context(), unknown)
	require.ErrorAs(t, err, &authorizeErr)
	require.False(t, authorizeErr.Redirect)
	require.Equal(t, "client_unverified", authorizeErr.ReasonCode)

	unregistered := f.authorizeInput("")
	unregistered.RedirectURI = "https://attacker.example/cb"
	unregistered.CodeChallengeMethod = "plain"
	_, err = f.service.BeginAuthorization(t.Context(), unregistered)
	require.ErrorAs(t, err, &authorizeErr)
	require.False(t, authorizeErr.Redirect, "an unverified redirect URI never receives an error redirect")
	require.Equal(t, "invalid_redirect_uri", authorizeErr.ReasonCode)

	oversized := f.authorizeInput("")
	oversized.State = strings.Repeat("x", oauthMaxStateBytes+1)
	_, err = f.service.BeginAuthorization(t.Context(), oversized)
	require.ErrorAs(t, err, &authorizeErr)
	require.Equal(t, "state_invalid", authorizeErr.ReasonCode)
	require.Empty(t, authorizeErr.State, "oversized state must not be reflected")

	cases := []struct {
		name   string
		mutate func(*OAuthAuthorizeInput)
		code   string
		reason string
	}{
		{"plain pkce", func(in *OAuthAuthorizeInput) { in.CodeChallengeMethod = "plain" }, "invalid_request", "pkce_plain_rejected"},
		{"unsupported method", func(in *OAuthAuthorizeInput) { in.CodeChallengeMethod = "other" }, "invalid_request", "pkce_method_unsupported"},
		{"omitted pkce method", func(in *OAuthAuthorizeInput) { in.CodeChallengeMethod = "" }, "invalid_request", "pkce_plain_rejected"},
		{"missing challenge", func(in *OAuthAuthorizeInput) { in.CodeChallenge = "" }, "invalid_request", "pkce_required"},
		{"malformed challenge", func(in *OAuthAuthorizeInput) { in.CodeChallenge = "short" }, "invalid_request", "pkce_challenge_invalid"},
		{"token response", func(in *OAuthAuthorizeInput) { in.ResponseType = "token" }, "invalid_request", "unsupported_response_type"},
		{"two resources", func(in *OAuthAuthorizeInput) {
			in.Resources = []string{oauthTestBase + "/mcp", oauthTestBase + "/mcp/c/other"}
		}, "invalid_target", "invalid_target"},
		{"foreign resource", func(in *OAuthAuthorizeInput) { in.Resources = []string{"https://evil.example/mcp"} }, "invalid_target", "invalid_target"},
		{"unknown scope", func(in *OAuthAuthorizeInput) { in.Scope = "read admin" }, "invalid_scope", "invalid_scope"},
		{"retired feedback scope", func(in *OAuthAuthorizeInput) { in.Scope = "read feedback:read" }, "invalid_scope", "invalid_scope"},
		{"scope without read", func(in *OAuthAuthorizeInput) { in.Scope = "write" }, "invalid_scope", "invalid_scope"},
	}
	for _, tc := range cases {
		input := f.authorizeInput("")
		tc.mutate(&input)
		_, err := f.service.BeginAuthorization(t.Context(), input)
		require.ErrorAs(t, err, &authorizeErr, tc.name)
		require.True(t, authorizeErr.Redirect, tc.name)
		require.Equal(t, f.redirectURI, authorizeErr.RedirectURI, tc.name)
		require.Equal(t, "client-state", authorizeErr.State, tc.name)
		require.Equal(t, oauthTestBase, authorizeErr.Issuer, tc.name)
		require.Equal(t, tc.code, authorizeErr.Code, tc.name)
		require.Equal(t, tc.reason, authorizeErr.ReasonCode, tc.name)
		f.requireLog(oauthStageAuthorizeInit, tc.reason)
	}
	require.Empty(t, f.store.requests)

	duplicate := f.authorizeInput(oauthTestBase + "/mcp")
	duplicate.RedirectURI = "" // Use the client's single registered callback.
	duplicate.Resources = append(duplicate.Resources, oauthTestBase+"/mcp")
	start, err := f.service.BeginAuthorization(t.Context(), duplicate)
	require.NoError(t, err, "repeating one resource value is not ambiguous")
	require.Equal(t, "/base", start.BasePath)
	require.Equal(t, f.clock.Now().Add(domain.OAuthAuthRequestTTL), start.ExpiresAt)
}

func TestBeginAuthorizationUsesCanonicalBasePath(t *testing.T) {
	for _, tc := range []struct {
		name, base, want string
	}{
		{"root", "https://memory.example.test", ""},
		{"ascii segment", "https://memory.example.test/base", "/base"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOAuthTestFixture(t)
			f.sso.runtimeConfigSource = ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: tc.base}}
			f.registerClient()
			start, err := f.service.BeginAuthorization(t.Context(), f.authorizeInput(""))
			require.NoError(t, err)
			require.Equal(t, tc.want, start.BasePath)
		})
	}
}

func TestTokenExchangeEnforcesPKCEResourceRedirectAndRevokesOnCodeReplay(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	redirectURL, err := f.approveKey(f.begin(f.aliasResource("team-a")), f.keyA)
	require.NoError(t, err)
	code := f.codeFrom(redirectURL)
	request := OAuthTokenRequest{GrantType: oauthGrantAuthorizationCode, Code: code, CodeVerifier: f.verifier, ClientID: f.clientID}

	for _, tc := range []struct {
		change       func(*OAuthTokenRequest)
		code, reason string
	}{
		{func(r *OAuthTokenRequest) { r.GrantType = "" }, "invalid_request", "grant_type_missing"},
		{func(r *OAuthTokenRequest) { r.ClientID = "" }, "invalid_request", "client_id_missing"},
		{func(r *OAuthTokenRequest) { r.Code = "short" }, "invalid_grant", "code_invalid"},
		{func(r *OAuthTokenRequest) { r.CodeVerifier = f.verifier[:len(f.verifier)-1] + "!" }, "invalid_request", "pkce_verifier_invalid"},
		{func(r *OAuthTokenRequest) { r.Resources = []string{"https://other.example/mcp"} }, "invalid_target", "invalid_target"},
	} {
		invalid := request
		tc.change(&invalid)
		got, err := f.service.ExchangeToken(t.Context(), invalid)
		require.Nil(t, got)
		requireProtocolError(t, err, tc.code, tc.reason)
	}
	wrongVerifier := request
	wrongVerifier.CodeVerifier = f.verifier[:len(f.verifier)-1] + "B"
	_, err = f.service.ExchangeToken(t.Context(), wrongVerifier)
	requireProtocolError(t, err, "invalid_grant", "pkce_mismatch")
	malformed := request
	malformed.CodeVerifier = "too-short"
	_, err = f.service.ExchangeToken(t.Context(), malformed)
	requireProtocolError(t, err, "invalid_request", "pkce_verifier_invalid")
	wrongResource := request
	wrongResource.Resources = []string{oauthTestBase + "/mcp/c/team-b"}
	_, err = f.service.ExchangeToken(t.Context(), wrongResource)
	requireProtocolError(t, err, "invalid_target", "resource_mismatch")
	wrongRedirect := request
	wrongRedirect.RedirectURI, wrongRedirect.RedirectURIPresent = "http://127.0.0.1:1/callback", true
	_, err = f.service.ExchangeToken(t.Context(), wrongRedirect)
	requireProtocolError(t, err, "invalid_grant", "redirect_mismatch")
	wrongClient := request
	wrongClient.ClientID = "dmc_BBBBBBBBBBBBBBBBBBBBBB"
	_, err = f.service.ExchangeToken(t.Context(), wrongClient)
	requireProtocolError(t, err, "invalid_grant", "client_mismatch")

	exact := request
	exact.RedirectURI, exact.RedirectURIPresent = f.redirectURI, true
	exact.Resources = []string{oauthTestBase + "/mcp/c/team-a"}
	tokens, err := f.service.ExchangeToken(t.Context(), exact)
	require.NoError(t, err, "failed validations roll back and leave the code redeemable")
	f.secretsShown = append(f.secretsShown, tokens.AccessToken, tokens.RefreshToken)
	_, grantID, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, aliasTarget("team-a"))
	require.NoError(t, err)

	_, err = f.service.ExchangeToken(t.Context(), request)
	requireProtocolError(t, err, "invalid_grant", domain.OAuthRevokedCodeReplay)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, aliasTarget("team-a"))
	require.ErrorIs(t, err, ErrOAuthTokenInvalid, "code replay revokes the issued grant family")
	_, err = f.refresh(tokens.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "grant_revoked")
	require.Equal(t, domain.OAuthRevokedCodeReplay, f.store.grant(grantID).RevokedReason)

	replay := f.requireLog(oauthStageTokenExchange, domain.OAuthRevokedCodeReplay)
	require.Equal(t, "WARN", replay["level"])
	require.Equal(t, true, replay["revoked_family"])
	require.Equal(t, grantID.String(), replay["grant_id"])
	entries := f.audit.all()
	require.Len(t, entries, 1)
	require.Equal(t, "oauth_grant", entries[0].EntityType)
	require.Equal(t, grantID.String(), entries[0].EntityID)
	require.Equal(t, domain.OAuthRevokedCodeReplay, entries[0].Metadata["revocation_reason"])
	f.requireLog(oauthStageTokenExchange, "pkce_mismatch")
	f.requireNoSecretsLogged()

	f.clock.Advance(domain.OAuthAuthorizationCodeTTL + time.Second)
	_, err = f.service.ExchangeToken(t.Context(), OAuthTokenRequest{GrantType: oauthGrantAuthorizationCode, Code: code[:42] + "Z", CodeVerifier: f.verifier, ClientID: f.clientID})
	requireProtocolError(t, err, "invalid_grant", "code_invalid")
	_, err = f.service.ExchangeToken(t.Context(), OAuthTokenRequest{GrantType: "password"})
	requireProtocolError(t, err, "unsupported_grant_type", "unsupported_grant_type")
}

func TestExpiredAuthorizationCodeCannotBeRedeemed(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	redirectURL, err := f.approveKey(f.begin(""), f.keyA)
	require.NoError(t, err)
	code := f.codeFrom(redirectURL)
	f.clock.Advance(domain.OAuthAuthorizationCodeTTL)
	_, err = f.exchange(code)
	requireProtocolError(t, err, "invalid_grant", "code_expired")
}

func TestRefreshRotationNarrowsScopesAndReplayRevokesTheFamily(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	tokens := f.connect("", f.keyA)
	_, grantID, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.NoError(t, err)

	for _, tc := range []struct {
		change       func(*OAuthTokenRequest)
		code, reason string
	}{
		{func(r *OAuthTokenRequest) { r.ClientID = "" }, "invalid_request", "client_id_missing"},
		{func(r *OAuthTokenRequest) { r.RefreshToken = "short" }, "invalid_grant", "refresh_invalid"},
		{func(r *OAuthTokenRequest) { r.Scope = "write" }, "invalid_scope", "invalid_scope"},
		{func(r *OAuthTokenRequest) { r.Resources = []string{"https://other.example/mcp"} }, "invalid_target", "invalid_target"},
	} {
		invalid := OAuthTokenRequest{GrantType: oauthGrantRefreshToken, RefreshToken: tokens.RefreshToken, ClientID: f.clientID}
		tc.change(&invalid)
		got, err := f.service.ExchangeToken(t.Context(), invalid)
		require.Nil(t, got)
		requireProtocolError(t, err, tc.code, tc.reason)
	}
	_, err = f.service.ExchangeToken(t.Context(), OAuthTokenRequest{GrantType: oauthGrantRefreshToken, RefreshToken: tokens.RefreshToken, ClientID: "dmc_BBBBBBBBBBBBBBBBBBBBBB"})
	requireProtocolError(t, err, "invalid_grant", "client_mismatch")
	_, err = f.service.ExchangeToken(t.Context(), OAuthTokenRequest{GrantType: oauthGrantRefreshToken, RefreshToken: tokens.RefreshToken, ClientID: f.clientID, Resources: []string{oauthTestBase + "/mcp/c/x"}})
	requireProtocolError(t, err, "invalid_target", "resource_mismatch")

	narrowed, err := f.service.ExchangeToken(t.Context(), OAuthTokenRequest{GrantType: oauthGrantRefreshToken, RefreshToken: tokens.RefreshToken, ClientID: f.clientID, Scope: "read"})
	require.NoError(t, err)
	f.secretsShown = append(f.secretsShown, narrowed.AccessToken, narrowed.RefreshToken)
	require.Equal(t, "read", narrowed.Scope)
	require.Equal(t, []string{CredentialScopeRead}, f.store.grant(grantID).Scopes)
	actor, sameGrant, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), narrowed.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.NoError(t, err)
	require.Equal(t, grantID, sameGrant)
	require.Equal(t, []string{CredentialScopeRead}, actor.Membership.Grants)
	_, err = f.service.ExchangeToken(t.Context(), OAuthTokenRequest{GrantType: oauthGrantRefreshToken, RefreshToken: narrowed.RefreshToken, ClientID: f.clientID, Scope: "read write"})
	requireProtocolError(t, err, "invalid_scope", "invalid_scope")

	_, err = f.refresh(tokens.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", domain.OAuthRevokedRefreshReplay)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), narrowed.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	_, err = f.refresh(narrowed.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "grant_revoked")
	require.Equal(t, domain.OAuthRevokedRefreshReplay, f.store.grant(grantID).RevokedReason)
	replay := f.requireLog(oauthStageTokenRefresh, domain.OAuthRevokedRefreshReplay)
	require.Equal(t, true, replay["revoked_family"])
	require.Len(t, f.audit.all(), 1)
	f.requireNoSecretsLogged()
}

func TestBearerExpiryKeyRotationAndRevocationFailClosed(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	target := aliasTarget("team-a")
	tokens := f.connect(f.aliasResource("team-a"), f.keyA)

	f.clock.Advance(domain.OAuthAccessTokenTTL)
	_, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthTokenExpired)
	require.NotErrorIs(t, err, ErrOAuthTokenInvalid)
	f.requireLog(oauthStageBearer, "token_expired")

	refreshed, err := f.refresh(tokens.RefreshToken)
	require.NoError(t, err)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), refreshed.AccessToken, target)
	require.NoError(t, err)

	newKey := f.credentials.rotate(t, f.credA)
	f.secretsShown = append(f.secretsShown, newKey)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), refreshed.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	f.requireLog(oauthStageBearer, "key_rotated")
	_, err = f.refresh(refreshed.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "key_rotated")
	f.requireLog(oauthStageTokenRefresh, "key_rotated")

	other := f.connect(f.aliasResource("team-a"), newKey)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), other.AccessToken, target)
	require.NoError(t, err, "a grant minted from the rotated key works")
	f.credentials.revoke(f.credA, f.clock.Now())
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), other.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	f.requireLog(oauthStageBearer, "underlying_auth_revoked")
	f.requireNoSecretsLogged()
}

func TestBearerScopesIntersectLiveCredentialScopes(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	tokens := f.connect("", f.keyA)
	f.credentials.byID[f.credA].Scopes = []string{CredentialScopeRead}
	actor, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.NoError(t, err)
	require.Equal(t, []string{CredentialScopeRead}, actor.Membership.Grants)
	require.Equal(t, []string{CredentialScopeRead}, actor.Credential.Scopes)
	require.Equal(t, []string{CredentialScopeRead}, actor.Credential.EffectiveMemoryGrants)
}

func TestSSOConsentPortalFailureReasons(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		runtime      ssoRuntimeConfigStub
	}{
		{"runtime source", "sso_runtime_config_unavailable", ssoRuntimeConfigStub{err: errors.New("runtime backend failed: portal-runtime-secret")}},
		{"base mismatch", "sso_portal_base_mismatch", ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: "https://memory.example.test/other"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOAuthTestFixture(t)
			f.registerClient()
			pending := f.begin(f.aliasResource("team-a"))
			f.service.sso = NewSSOService(f.ssoRepo, SSOConfig{UserPortalBasePath: "/lab", RuntimeConfig: tc.runtime})
			f.service.logger = observability.NewConsoleWithProtector(observability.LevelTrace, observability.NewCredentialProtector("portal-runtime-secret"), f.logs)
			f.logs.Reset()

			_, optionsErr := f.service.SSOConsentOptions(t.Context(), pending.requestID, pending.binding, pending.csrf, f.ssoSession)
			_, approvalErr := f.service.Approve(t.Context(), pending.requestID, pending.binding, pending.csrf, OAuthApproval{
				Method: OAuthApprovalSSO, SSOSessionToken: f.ssoSession, SSOCSRFToken: f.ssoCSRF, TeamID: &f.teamA,
			}, "")
			for _, err := range []error{optionsErr, approvalErr} {
				require.ErrorIs(t, err, ErrOAuthASUnavailable)
				require.Equal(t, ErrOAuthASUnavailable.Error(), err.Error())
				require.Equal(t, tc.reason, OAuthErrorReasonCode(err))
			}
			f.requireLog(oauthStageConsentAuth, tc.reason)
			if tc.runtime.err != nil {
				require.Contains(t, f.logs.String(), "runtime backend failed: [REDACTED]")
				require.NotContains(t, f.logs.String(), "sso_portal_base_mismatch")
			}
			require.NotContains(t, f.logs.String(), "portal-runtime-secret")
			f.requireNoSecretsLogged()
		})
	}
}

func TestSSOConsentPicksOneTeamWithoutSwitchingTheSession(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	pending := f.begin(f.aliasResource("team-b"))

	_, err := f.service.SSOConsentOptions(t.Context(), pending.requestID, pending.binding, pending.csrf, "")
	require.ErrorIs(t, err, ErrOAuthSSOSessionRequired)
	options, err := f.service.SSOConsentOptions(t.Context(), pending.requestID, pending.binding, pending.csrf, f.ssoSession)
	require.NoError(t, err)
	require.Equal(t, f.providerID, options.ProviderID)
	require.Equal(t, "SSO User", options.DisplayName)
	require.Len(t, options.Teams, 2)
	byTeam := map[uuid.UUID]OAuthSSOTeamOption{}
	for _, option := range options.Teams {
		byTeam[option.TeamID] = option
	}
	require.Equal(t, []string{CredentialScopeRead, CredentialScopeWrite}, byTeam[f.teamA].Scopes)
	require.Equal(t, []string{CredentialScopeRead}, byTeam[f.teamB].Scopes)

	approve := func(teamID uuid.UUID, csrf string) (string, error) {
		return f.service.Approve(t.Context(), pending.requestID, pending.binding, pending.csrf, OAuthApproval{
			Method: OAuthApprovalSSO, SSOSessionToken: f.ssoSession, SSOCSRFToken: csrf, TeamID: &teamID,
		}, "")
	}
	_, err = approve(f.teamB, "wrong-sso-csrf")
	require.ErrorIs(t, err, ErrOAuthCSRFInvalid)
	f.requireLog(oauthStageConsentAuth, "sso_csrf_invalid")
	_, err = approve(uuid.New(), f.ssoCSRF)
	require.ErrorIs(t, err, ErrOAuthConsentDenied)
	f.requireLog(oauthStageConsentAuth, "team_not_entitled")

	redirectURL, err := approve(f.teamB, f.ssoCSRF)
	require.NoError(t, err)
	tokens, err := f.exchange(f.codeFrom(redirectURL))
	require.NoError(t, err)
	require.Equal(t, "read", tokens.Scope)
	require.Empty(t, f.ssoRepo.updatedSessionHash, "consent never switches the portal session team")
	require.Equal(t, f.teamA, f.ssoRepo.sessions[HashSSOToken(f.ssoSession)].TeamID)

	actor, grantID, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, aliasTarget("team-b"))
	require.NoError(t, err)
	require.Equal(t, f.teamB, actor.Team.ID)
	require.Nil(t, actor.Credential)
	require.Equal(t, "human", actor.Identity.Kind)
	require.Equal(t, f.ssoB.Membership.ID, actor.Membership.ID)
	require.Equal(t, f.ssoB.Membership.OwnerID, actor.OwnerID)
	grant := f.store.grant(grantID)
	require.Equal(t, domain.OAuthAuthSourceSSO, grant.Subject.AuthSource)
	require.Equal(t, f.providerID, *grant.Subject.SSOProviderID)

	f.ssoRepo.identities[f.identity.ID].Active = false
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, aliasTarget("team-b"))
	require.ErrorIs(t, err, ErrOAuthAccessDenied)
	f.requireLog(oauthStageBearer, "sso_entitlement_lost")
	_, err = f.refresh(tokens.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "sso_entitlement_lost")

	f.ssoRepo.identities[f.identity.ID].Active = true
	f.ssoRepo.providers[f.providerID].Enabled = false
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, aliasTarget("team-b"))
	require.ErrorIs(t, err, ErrOAuthAccessDenied)
	f.requireNoSecretsLogged()
}

func TestMCPConnectionCutoverRejectsPendingScopedConsent(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	retired := oauthTestBase + "/teams/" + f.teamA.String() + "/mcp"
	_, err := f.service.BeginAuthorization(t.Context(), f.authorizeInput(retired))
	var denied *OAuthAuthorizeError
	require.ErrorAs(t, err, &denied)
	require.Equal(t, "invalid_target", denied.Code)

	for _, old := range []struct {
		resource      string
		requestedTeam *uuid.UUID
	}{
		{retired, nil},
		{oauthTestBase + "/mcp", &f.teamA},
	} {
		pending := f.begin("")
		record := f.store.requests[HashSSOToken(pending.requestID)]
		record.Resource = old.resource
		record.RequestedTeamID = old.requestedTeam
		_, err = f.service.LoadConsent(t.Context(), pending.requestID, pending.binding)
		require.ErrorIs(t, err, ErrOAuthRequestInvalid)
		_, err = f.service.SSOConsentOptions(t.Context(), pending.requestID, pending.binding, pending.csrf, f.ssoSession)
		require.ErrorIs(t, err, ErrOAuthRequestInvalid)
		_, err = f.approveKey(pending, f.keyA)
		require.ErrorIs(t, err, ErrOAuthRequestInvalid)
	}
	require.Empty(t, f.store.codes)
}

func TestMCPConnectionCutoverLogsRetiredGrant(t *testing.T) {
	f := newOAuthTestFixture(t)
	tokens := f.connect("", f.keyA)
	const reason = "public_base_url_cutover"
	grant, err := f.store.RevokeGrantByRefreshToken(t.Context(), HashSSOToken(tokens.RefreshToken), f.clientID, reason, f.clock.Now())
	require.NoError(t, err)
	require.NotNil(t, grant)

	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	_, err = f.refresh(tokens.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "grant_revoked")
	for _, stage := range []string{oauthStageBearer, oauthStageTokenRefresh} {
		rejected := f.requireLog(stage, "grant_revoked")
		require.Equal(t, grant.ID.String(), rejected["grant_id"])
		require.Equal(t, f.teamA.String(), rejected["team_id"])
		require.Equal(t, reason, rejected["revocation_reason"])
	}
	f.requireNoSecretsLogged()
}

func TestMCPConnectionCutoverSeparateSSOGrantsAtOneResource(t *testing.T) {
	f := newOAuthTestFixture(t)
	base := oauthTestBase + "/teams/" + f.teamA.String()
	f.sso.runtimeConfigSource = ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: base}}
	target := domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}
	resource := OAuthCanonicalResource(base, target)
	a := f.connectSSO(resource, f.teamA)
	b := f.connectSSO(resource, f.teamB)
	actorA, grantA, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), a.AccessToken, target)
	require.NoError(t, err)
	actorB, grantB, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), b.AccessToken, target)
	require.NoError(t, err)
	require.Equal(t, actorA.Identity.ID, actorB.Identity.ID)
	require.Equal(t, f.teamA, actorA.Membership.TeamID)
	require.Equal(t, f.teamB, actorB.Membership.TeamID)
	require.Equal(t, f.ssoA.Membership.MemorySpaceID, actorA.Membership.MemorySpaceID)
	require.Equal(t, f.ssoB.Membership.MemorySpaceID, actorB.Membership.MemorySpaceID)
	require.NotEqual(t, actorA.Membership.MemorySpaceID, actorB.Membership.MemorySpaceID)
	require.NotEqual(t, grantA, grantB)
	require.Equal(t, f.store.grant(grantA).ClientID, f.store.grant(grantB).ClientID)
	require.NoError(t, f.service.RevokeToken(t.Context(), a.RefreshToken, "refresh_token", f.clientID, ""))
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), a.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	_, err = f.refresh(a.RefreshToken)
	require.Error(t, err)
	_, survivingID, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), b.AccessToken, target)
	require.NoError(t, err)
	require.Equal(t, grantB, survivingID)
	_, err = f.refresh(b.RefreshToken)
	require.NoError(t, err)
}

func TestMCPConnectionCutoverBackgroundLookupKeepsEntitledTeam(t *testing.T) {
	f := newOAuthTestFixture(t)
	configureOAuthFixtureBackgroundLookup(t, f)
	f.ssoRepo.mappings[0].GroupID = "group-a"
	f.ssoRepo.mappings[1].GroupID = "group-b"
	f.ssoRepo.cache.Groups = []string{"group-a", "group-b"}
	resolver := &ssoGroupResolverStub{t: t, groups: []string{"group-b"}}
	f.sso.groupResolver = resolver
	a := f.connectSSO("", f.teamA)
	b := f.connectSSO("", f.teamB)
	target := domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}
	f.setEntitlementExpiry(f.clock.Now().Add(-time.Second))
	_, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), a.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthAccessDenied)
	_, err = f.refresh(a.RefreshToken)
	requireProtocolError(t, err, "invalid_grant", "sso_entitlement_lost")
	actor, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), b.AccessToken, target)
	require.NoError(t, err)
	require.Equal(t, f.teamB, actor.Team.ID)
	b, err = f.refresh(b.RefreshToken)
	require.NoError(t, err)
	require.Equal(t, 1, resolver.calls)

	resolver.err = errors.New("group provider unavailable")
	f.setEntitlementExpiry(f.clock.Now().Add(-time.Second))
	for _, grant := range []*OAuthTokenResponse{b, a} {
		_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), grant.AccessToken, target)
		require.ErrorIs(t, err, ErrOAuthProviderUnavailable)
		require.Equal(t, "sso_entitlement_refresh_failed", OAuthErrorReasonCode(err))
		_, err = f.refresh(grant.RefreshToken)
		protocolErr := requireProtocolError(t, err, "temporarily_unavailable", "sso_entitlement_refresh_failed")
		require.Equal(t, http.StatusServiceUnavailable, protocolErr.Status)
	}
	require.Equal(t, 2, resolver.calls)

	resolver.err = nil
	resolver.groups = nil
	f.setEntitlementExpiry(f.clock.Now().Add(-time.Second))
	for _, grant := range []*OAuthTokenResponse{b, a} {
		_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), grant.AccessToken, target)
		require.ErrorIs(t, err, ErrOAuthAccessDenied)
		require.Equal(t, "sso_entitlement_lost", OAuthErrorReasonCode(err))
		_, err = f.refresh(grant.RefreshToken)
		requireProtocolError(t, err, "invalid_grant", "sso_entitlement_lost")
	}
	require.Equal(t, 3, resolver.calls)
}

// An SSO-owned team key is revalidated against its owner's entitlement at
// consent and on every bearer use (offboarding cannot be bypassed via a key).
func TestSSOOwnedTeamKeyRequiresLiveOwnerEntitlement(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	owned := f.credentials.byID[f.credA]
	ownerID := f.identity.ID
	providerID := f.providerID
	owned.OwnerIdentityID = &ownerID
	owned.SSOProviderID = &providerID
	owned.SSOSubject = f.identity.Subject
	owned.SSOGroupID = "memory-users"
	stored := *owned
	f.ssoRepo.ownedCredentials = map[uuid.UUID]*domain.Credential{owned.ID: &stored}

	target := domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}
	tokens := f.connect("", f.keyA)
	actor, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
	require.NoError(t, err)
	require.Equal(t, []string{CredentialScopeRead, CredentialScopeWrite}, actor.Membership.Grants)

	f.ssoRepo.mappings = f.ssoRepo.mappings[1:]
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthAccessDenied)
	f.requireLog(oauthStageBearer, "sso_entitlement_lost")

	pending := f.begin("")
	_, err = f.service.PreviewTeamKey(t.Context(), pending.requestID, pending.binding, pending.csrf, f.keyA, "")
	require.ErrorIs(t, err, ErrOAuthConsentDenied)
	_, err = f.approveKey(pending, f.keyA)
	require.ErrorIs(t, err, ErrOAuthConsentDenied)
	f.requireLog(oauthStageConsentAuth, "sso_key_entitlement_denied")
	f.requireNoSecretsLogged()
}

func TestRevokeTokenFollowsRFC7009(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	target := domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault}
	tokens := f.connect("", f.keyA)

	require.NoError(t, f.service.RevokeToken(t.Context(), tokens.AccessToken, "access_token", "dmc_BBBBBBBBBBBBBBBBBBBBBB", ""))
	require.NoError(t, f.service.RevokeToken(t.Context(), tokens.AccessToken, "", "", ""))
	require.NoError(t, f.service.RevokeToken(t.Context(), "dmoa_"+tokens.AccessToken[6:]+"x", "", f.clientID, ""))
	require.NoError(t, f.service.RevokeToken(t.Context(), "unknown-token", "", f.clientID, ""))
	_, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
	require.NoError(t, err, "mismatched or unknown revocation does nothing")
	err = f.service.RevokeToken(t.Context(), "", "", f.clientID, "")
	requireProtocolError(t, err, "invalid_request", "token_missing")

	require.NoError(t, f.service.RevokeToken(t.Context(), tokens.AccessToken, "access_token", f.clientID, ""))
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	refreshed, err := f.refresh(tokens.RefreshToken)
	require.NoError(t, err, "revoking an access token leaves the grant usable")

	require.NoError(t, f.service.RevokeToken(t.Context(), refreshed.RefreshToken, "refresh_token", f.clientID, ""))
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), refreshed.AccessToken, target)
	require.ErrorIs(t, err, ErrOAuthTokenInvalid, "revoking a refresh token revokes the grant family")
	revoked := f.requireLog(oauthStageRevoke, "")
	require.Equal(t, domain.OAuthRevokedByClient, revoked["revocation_reason"])
	f.requireNoSecretsLogged()
}

func TestPortalGrantOwnershipOperatorRevocationAndStatus(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	tokensA := f.connect(f.aliasResource("a"), f.keyA)
	tokensB := f.connect(f.aliasResource("b"), f.keyB)
	_, grantA, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensA.AccessToken, aliasTarget("a"))
	require.NoError(t, err)
	_, grantB, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensB.AccessToken, aliasTarget("b"))
	require.NoError(t, err)

	status, err := f.service.Status(t.Context())
	require.NoError(t, err)
	require.Equal(t, string(domain.OAuthAuthorityBuiltin), status.AuthorityMode)
	require.Equal(t, oauthTestBase, status.PublicBaseURL)
	require.Equal(t, int64(2), status.ActiveGrantCount)

	credA := f.credA
	ownerA := domain.OAuthGrantOwnerFilter{TeamID: f.teamA, AuthSource: domain.OAuthAuthSourceTeamKey, CredentialID: &credA}
	owned, err := f.service.ListOwnedGrants(t.Context(), ownerA)
	require.NoError(t, err)
	require.Len(t, owned, 1)
	require.Equal(t, grantA, owned[0].ID)
	require.Equal(t, "Claude", owned[0].ClientName)
	_, err = f.service.ListOwnedGrants(t.Context(), domain.OAuthGrantOwnerFilter{TeamID: f.teamA, AuthSource: domain.OAuthAuthSourceTeamKey})
	require.Error(t, err)

	actor := OAuthAuditActor{TeamID: f.teamA, CredentialID: &credA, Role: CredentialRoleMember, ClientIP: "203.0.113.9", CorrelationID: "corr-1"}
	require.ErrorIs(t, f.service.RevokeOwnedGrant(t.Context(), ownerA, grantB, actor), ErrOAuthGrantNotFound)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensB.AccessToken, aliasTarget("b"))
	require.NoError(t, err, "another owner's grant is untouched")
	require.NoError(t, f.service.RevokeOwnedGrant(t.Context(), ownerA, grantA, actor))
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokensA.AccessToken, aliasTarget("a"))
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
	require.ErrorIs(t, f.service.RevokeOwnedGrant(t.Context(), ownerA, grantA, actor), ErrOAuthGrantNotFound)

	grants, total, err := f.service.ListGrants(t.Context(), nil, 0, -1)
	require.NoError(t, err)
	require.Equal(t, int64(1), total)
	require.Equal(t, grantB, grants[0].ID)
	nilTeam := uuid.Nil
	grants, total, err = f.service.ListGrants(t.Context(), &nilTeam, 0, 0)
	require.NoError(t, err)
	require.Zero(t, total, "the nil UUID filters to no team rather than every team")
	require.Empty(t, grants)
	require.NoError(t, f.service.RevokeGrantAsOperator(t.Context(), grantB, OAuthAuditActor{ClientIP: "203.0.113.10"}))
	require.ErrorIs(t, f.service.RevokeGrantAsOperator(t.Context(), grantB, OAuthAuditActor{}), ErrOAuthGrantNotFound)

	entries := f.audit.all()
	require.Len(t, entries, 2)
	require.Equal(t, domain.OAuthRevokedByUser, entries[0].Metadata["revocation_reason"])
	require.Equal(t, CredentialRoleMember, entries[0].ActorRole)
	require.Equal(t, credA.String(), *entries[0].ActorKeyID)
	require.Equal(t, "corr-1", entries[0].CorrelationID)
	require.Equal(t, f.teamA.String(), *entries[0].ProfileID)
	require.Equal(t, domain.OAuthRevokedByOperator, entries[1].Metadata["revocation_reason"])
	require.Equal(t, "control", entries[1].ActorRole)
	f.requireLog(oauthStageRevoke, "")

	status, err = f.service.Status(t.Context())
	require.NoError(t, err)
	require.Zero(t, status.ActiveGrantCount)
	result, err := f.service.Prune(t.Context())
	require.NoError(t, err)
	require.Zero(t, result.AuthRequests)
}

func TestTokenExchangeRejectsSSOProviderDisabledDuringIssuance(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	pending := f.begin("")
	redirectURL, err := f.service.Approve(t.Context(), pending.requestID, pending.binding, pending.csrf, OAuthApproval{
		Method: OAuthApprovalSSO, SSOSessionToken: f.ssoSession, SSOCSRFToken: f.ssoCSRF, TeamID: &f.teamA,
	}, "")
	require.NoError(t, err)
	code := f.codeFrom(redirectURL)

	f.store.redeemInsertErr = domain.ErrOAuthSSOProviderDisabled
	_, err = f.exchange(code)
	protocolErr := requireProtocolError(t, err, "invalid_grant", "sso_provider_disabled")
	require.Equal(t, http.StatusBadRequest, protocolErr.Status, "a disabled provider is final, not a retryable outage")
	record := f.requireLog(oauthStageTokenExchange, "sso_provider_disabled")
	require.Equal(t, "WARN", record["level"])
	require.Equal(t, f.teamA.String(), record["team_id"])
	require.Equal(t, f.clientID, record["oauth_client_id"])
	require.Equal(t, ssoRedactedHash(f.providerID.String()), record["provider_id_hash"])
	f.store.mu.Lock()
	require.Nil(t, f.store.codes[HashSSOToken(code)].UsedAt, "the code is not consumed")
	f.store.mu.Unlock()

	f.store.redeemInsertErr = nil
	tokens, err := f.exchange(code)
	require.NoError(t, err)
	require.NotEmpty(t, tokens.AccessToken)
	f.requireNoSecretsLogged()
}

func TestPruneLogsClientsRetainedForHistory(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.store.pruneRetained = 3
	result, err := f.service.Prune(t.Context())
	require.NoError(t, err)
	require.Equal(t, int64(3), result.ClientsRetainedForHistory)
	record := f.requireLog(oauthStagePrune, "")
	require.Equal(t, "DEBUG", record["level"], "retained clients alone are not a deletion")
	require.EqualValues(t, 3, record["clients_retained_for_history"])
}

func TestBuiltinServiceRejectsRequestsOutsideBuiltinMode(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.registerClient()
	tokens := f.connect("", f.keyA)
	f.sso.runtimeConfigSource = ssoRuntimeConfigStub{cfg: SSORuntimeConfig{PublicBaseURL: oauthTestBase, RefreshError: errors.New("settings refresh failed")}}
	_, err := f.service.BeginAuthorization(t.Context(), f.authorizeInput(""))
	require.ErrorIs(t, err, ErrOAuthASUnavailable)
	_, _, err = f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.ErrorIs(t, err, ErrOAuthProviderUnavailable)
	f.requireLog(oauthStageBearer, "authority_unavailable")

	f.sso = NewSSOService(f.ssoRepo, SSOConfig{RuntimeConfig: ssoRuntimeConfigStub{cfg: SSORuntimeConfig{}}})
	dormant := NewOAuthASService(OAuthASDeps{Store: f.store, Authority: f.sso})
	_, err = dormant.ExchangeToken(t.Context(), OAuthTokenRequest{GrantType: oauthGrantRefreshToken})
	require.ErrorIs(t, err, ErrOAuthASInactive)
	_, _, err = dormant.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.ErrorIs(t, err, ErrOAuthTokenInvalid)
}

func TestKeyConsentAndBearerDoNotDependOnProviderList(t *testing.T) {
	f := newOAuthTestFixture(t)
	f.ssoRepo.listProvidersErr = errors.New("provider list unavailable")
	_, err := f.sso.ListOAuthSSOProviders(t.Context())
	require.Error(t, err)
	tokens := f.connect("", f.keyA)
	actor, _, err := f.service.AuthenticateBuiltinOAuthBearer(t.Context(), tokens.AccessToken, domain.OAuthResourceTarget{Kind: domain.OAuthResourceDefault})
	require.NoError(t, err)
	require.Equal(t, f.teamA, actor.Team.ID)
}
