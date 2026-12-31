package postgres

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
	"gorm.io/gorm"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

// Retention for the built-in OAuth authorization server (ADR 0024). Consumed
// refresh tokens and codes stay until their own expiry so replay can revoke
// the grant family; inactive grants stay for 30 days of diagnosis.
const (
	oauthInactiveGrantRetention    = 30 * 24 * time.Hour
	oauthUnusedDCRClientAge        = 24 * time.Hour
	oauthIdleDCRClientAge          = 90 * 24 * time.Hour
	oauthClientActivityGranularity = time.Hour
)

type oauthASRepository struct {
	db  *gorm.DB
	rls storagepostgres.RLSHelper
}

var _ accessservice.OAuthASStore = (*oauthASRepository)(nil)

// NewOAuthASRepository stores built-in OAuth clients, requests, codes, grants,
// and token hashes. Every oauth_* table is system-only under forced RLS.
func NewOAuthASRepository(db *gorm.DB, rls storagepostgres.RLSHelper) *oauthASRepository {
	return &oauthASRepository{db: db, rls: rls}
}

// oauthOutcome carries an intended domain outcome or caller validation error
// out of a transaction without wrapping it as a storage failure.
type oauthOutcome struct{ err error }

func (o oauthOutcome) Error() string { return o.err.Error() }
func (o oauthOutcome) Unwrap() error { return o.err }

func oauthStoreError(operation string, err error) error {
	var outcome oauthOutcome
	if errors.As(err, &outcome) {
		return outcome.err
	}
	return fmt.Errorf("failed to %s: %w", operation, err)
}

const oauthClientColumns = `client_id, registration_kind, client_name, redirect_uris, grant_types, response_types,
	token_endpoint_auth_method, scope, metadata, metadata_etag, metadata_expires_at, last_used_at, expires_at,
	created_at, updated_at`

const oauthAuthRequestColumns = `request_hash, browser_binding_hash, csrf_hash, client_id, redirect_uri, state,
	code_challenge, code_challenge_method, resource, requested_team_id, requested_scopes, expires_at, created_at`

const oauthCodeColumns = `code_hash, client_id, redirect_uri, code_challenge, code_challenge_method, auth_source,
	team_id, identity_id, membership_id, owner_id, credential_id, credential_key_fingerprint, sso_provider_id,
	resource, scopes, issued_grant_id, used_at, expires_at, created_at`

const oauthGrantColumns = `g.id, g.client_id, c.client_name, g.auth_source, g.team_id, g.identity_id,
	g.membership_id, g.owner_id, g.credential_id, g.credential_key_fingerprint, g.sso_provider_id, g.resource,
	g.scopes, g.created_at, g.last_used_at, g.expires_at, g.revoked_at, g.revoked_reason`

const oauthRefreshColumns = `id, token_hash, grant_id, parent_token_id, replaced_by_token_id, used_at, revoked_at,
	expires_at, created_at`

// oauthOwnerPredicate matches exactly one caller's grants. A NULL credential
// or identity parameter never matches.
const oauthOwnerPredicate = `g.team_id = $1 AND g.auth_source = $2
	AND ((g.auth_source = 'team_key' AND g.credential_id = $3) OR (g.auth_source = 'sso' AND g.identity_id = $4))`

func (r *oauthASRepository) CreateDCRClient(ctx context.Context, client *domain.OAuthClient, maxClients int) error {
	metadata, err := prepareOAuthClient(client, domain.OAuthRegistrationDCR)
	if err != nil {
		return fmt.Errorf("failed to create oauth dcr client: %w", err)
	}
	err = r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtext($1))`, "oauth-dcr-client-registration").Error; err != nil {
			return err
		}
		var count int64
		if err := tx.Raw(`SELECT count(*) FROM oauth_clients WHERE registration_kind = 'dcr'`).Row().Scan(&count); err != nil {
			return err
		}
		if count >= int64(maxClients) {
			return oauthOutcome{domain.ErrOAuthClientLimitReach}
		}
		return tx.Exec(`
			INSERT INTO oauth_clients (`+oauthClientColumns+`)
			VALUES ($1, 'dcr', $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, NULL, $11, $12, $12)
		`, client.ClientID, client.ClientName, pq.Array(client.RedirectURIs), pq.Array(client.GrantTypes),
			pq.Array(client.ResponseTypes), client.TokenEndpointAuthMethod, client.Scope, metadata,
			client.MetadataETag, client.MetadataExpiresAt, client.ExpiresAt, client.CreatedAt).Error
	})
	if err != nil {
		return oauthStoreError("create oauth dcr client", err)
	}
	return nil
}

func (r *oauthASRepository) UpsertCIMDClient(ctx context.Context, client *domain.OAuthClient) error {
	metadata, err := prepareOAuthClient(client, domain.OAuthRegistrationCIMD)
	if err != nil {
		return fmt.Errorf("failed to upsert oauth cimd client: %w", err)
	}
	err = r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			INSERT INTO oauth_clients (`+oauthClientColumns+`)
			VALUES ($1, 'cimd', $2, $3, $4, $5, $6, $7, $8::jsonb, $9, $10, NULL, $11, $12, $12)
			ON CONFLICT (client_id) DO UPDATE
			SET client_name = EXCLUDED.client_name,
			    redirect_uris = EXCLUDED.redirect_uris,
			    grant_types = EXCLUDED.grant_types,
			    response_types = EXCLUDED.response_types,
			    token_endpoint_auth_method = EXCLUDED.token_endpoint_auth_method,
			    scope = EXCLUDED.scope,
			    metadata = EXCLUDED.metadata,
			    metadata_etag = EXCLUDED.metadata_etag,
			    metadata_expires_at = EXCLUDED.metadata_expires_at,
			    expires_at = EXCLUDED.expires_at,
			    updated_at = EXCLUDED.updated_at
			WHERE oauth_clients.registration_kind = 'cimd'
			RETURNING created_at, last_used_at
		`, client.ClientID, client.ClientName, pq.Array(client.RedirectURIs), pq.Array(client.GrantTypes),
			pq.Array(client.ResponseTypes), client.TokenEndpointAuthMethod, client.Scope, metadata,
			client.MetadataETag, client.MetadataExpiresAt, client.ExpiresAt, client.UpdatedAt).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return errors.New("client id is registered by dynamic client registration")
		}
		if err := rows.Scan(&client.CreatedAt, &client.LastUsedAt); err != nil {
			return err
		}
		return rows.Err()
	})
	if err != nil {
		return oauthStoreError("upsert oauth cimd client", err)
	}
	return nil
}

func (r *oauthASRepository) GetClient(ctx context.Context, clientID string) (*domain.OAuthClient, error) {
	var client *domain.OAuthClient
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		client, err = oauthQueryOne(tx, scanOAuthClient, `SELECT `+oauthClientColumns+` FROM oauth_clients WHERE client_id = $1`, clientID)
		return err
	})
	if err != nil {
		return nil, oauthStoreError("get oauth client", err)
	}
	return client, nil
}

func (r *oauthASRepository) CreateAuthRequest(ctx context.Context, request *domain.OAuthAuthRequest) error {
	if request.CreatedAt.IsZero() {
		request.CreatedAt = time.Now().UTC()
	}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Exec(`
			INSERT INTO oauth_auth_requests (`+oauthAuthRequestColumns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		`, request.RequestHash, request.BrowserBindingHash, request.CSRFHash, request.ClientID, request.RedirectURI,
			request.State, request.CodeChallenge, request.CodeChallengeMethod, request.Resource, request.RequestedTeamID,
			pq.Array(nonNilStrings(request.RequestedScopes)), request.ExpiresAt, request.CreatedAt).Error
	})
	if err != nil {
		return oauthStoreError("create oauth auth request", err)
	}
	return nil
}

func (r *oauthASRepository) GetAuthRequest(ctx context.Context, requestHash, bindingHash string, now time.Time) (*domain.OAuthAuthRequest, error) {
	var request *domain.OAuthAuthRequest
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		found, err := oauthQueryOne(tx, scanOAuthAuthRequest, `SELECT `+oauthAuthRequestColumns+` FROM oauth_auth_requests WHERE request_hash = $1`, requestHash)
		if err != nil || found == nil {
			return err
		}
		if err := checkOAuthAuthRequest(found, bindingHash, now); err != nil {
			return err
		}
		request = found
		return nil
	})
	if err != nil {
		return nil, oauthStoreError("get oauth auth request", err)
	}
	return request, nil
}

func (r *oauthASRepository) SaveKeyPreview(ctx context.Context, hash, binding, csrf string, preview domain.OAuthKeyConsent, now time.Time) error {
	payload, err := json.Marshal(preview)
	if err != nil {
		return err
	}
	return r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		updated := tx.Exec(`UPDATE oauth_auth_requests SET key_preview=$1::jsonb
            WHERE request_hash=$2 AND browser_binding_hash=$3 AND csrf_hash=$4 AND expires_at>$5`,
			string(payload), hash, binding, csrf, now)
		if updated.Error != nil {
			return updated.Error
		}
		if updated.RowsAffected != 1 {
			return domain.ErrOAuthRecordNotFound
		}
		return nil
	})
}

// Lock the live source and the browser's most recent preview in the same
// transaction as code creation. An old tab cannot approve a newer preview.
func lockKeyPreviewTx(tx *gorm.DB, hash, binding, csrf string, code *domain.OAuthAuthorizationCode) error {
	preview := code.KeyPreview
	if preview == nil || preview.ID == uuid.Nil || code.Subject.CredentialID == nil || preview.CredentialID != *code.Subject.CredentialID ||
		preview.TeamID != code.Subject.TeamID || preview.MembershipID != code.Subject.MembershipID {
		return oauthOutcome{domain.ErrOAuthRecordNotFound}
	}
	payload, err := json.Marshal(preview)
	if err != nil {
		return err
	}
	var id uuid.UUID
	// GORM parses <@ as a named expression, which requires ? placeholders.
	scopes := pq.Array(code.Scopes)
	err = tx.Raw(`SELECT c.id FROM credentials c
        JOIN team_memberships m ON m.team_id=c.team_id AND m.actor_identity_id=c.actor_identity_id
        JOIN actor_identities a ON a.id=c.actor_identity_id AND a.active
        JOIN oauth_auth_requests r ON r.request_hash=? AND r.browser_binding_hash=? AND r.csrf_hash=?
        WHERE r.key_preview=?::jsonb AND c.team_id=? AND c.id=? AND c.key_revision=? AND c.read_revision=?
          AND c.management_class=? AND m.id=? AND m.status='active'
          AND NOT m.transfer_access_denied AND c.status='active' AND c.revoked_at IS NULL
          AND (c.expires_at IS NULL OR c.expires_at>clock_timestamp()) AND c.read_owner_notes=?
          AND ?::text[] <@ c.scopes AND ?::text[] <@ m.maximum_grants
          AND ?::text[] <@ ARRAY(SELECT grant_name FROM membership_grants WHERE membership_id=m.id FOR SHARE)
          AND m.team_admin=? AND c.owner_membership_id IS NOT DISTINCT FROM NULLIF(?::uuid,'00000000-0000-0000-0000-000000000000'::uuid)
          FOR UPDATE OF r FOR SHARE OF c,m,a`, hash, binding, csrf, string(payload), preview.TeamID, preview.CredentialID,
		preview.KeyRevision, preview.ReadRevision, preview.Class, preview.MembershipID, preview.ReadOwnerNotes,
		scopes, scopes, scopes, preview.Role == "manager", preview.OwnerMembershipID).Row().Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return oauthOutcome{domain.ErrOAuthRecordNotFound}
	}
	if err != nil {
		return err
	}
	// A consent or key revision does not change when an erase seals a
	// space. Lock its exact generation until the code has been issued.
	checkSpace := func(member, id uuid.UUID, generation int64) error {
		var actual uuid.UUID
		var current int64
		var state string
		err := tx.Raw(`SELECT id,generation,lifecycle_state FROM memory_spaces WHERE team_id=? AND owner_membership_id=?
 AND kind='private' AND NOT migration_archive FOR SHARE`, preview.TeamID, member).Row().Scan(&actual, &current, &state)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if id == uuid.Nil && state != "active" {
			return nil
		}
		if err != nil || state != "active" || actual != id || current != generation {
			return oauthOutcome{domain.ErrOAuthRecordNotFound}
		}
		return nil
	}
	if err := checkSpace(preview.MembershipID, preview.PrivateSpace, preview.PrivateGeneration); err != nil {
		return err
	}
	if preview.ReadOwnerNotes {
		if preview.OwnerMembershipID == uuid.Nil || preview.OwnerRead.Space.ID != uuid.Nil && preview.OwnerRead.MembershipID != preview.OwnerMembershipID {
			return oauthOutcome{domain.ErrOAuthRecordNotFound}
		}
		return checkSpace(preview.OwnerMembershipID, preview.OwnerRead.Space.ID, preview.OwnerRead.Space.Generation)
	}
	return err
}

func (r *oauthASRepository) SetAuthRequestCSRF(ctx context.Context, requestHash, bindingHash, csrfHash string, now time.Time) error {
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		found, err := oauthQueryOne(tx, scanOAuthAuthRequest, `SELECT `+oauthAuthRequestColumns+` FROM oauth_auth_requests WHERE request_hash = $1 FOR UPDATE`, requestHash)
		if err != nil {
			return err
		}
		if found == nil {
			return oauthOutcome{domain.ErrOAuthRecordNotFound}
		}
		if err := checkOAuthAuthRequest(found, bindingHash, now); err != nil {
			return err
		}
		return tx.Exec(`UPDATE oauth_auth_requests SET csrf_hash = $1 WHERE request_hash = $2`, csrfHash, requestHash).Error
	})
	if err != nil {
		return oauthStoreError("set oauth auth request csrf", err)
	}
	return nil
}

func (r *oauthASRepository) DeleteAuthRequest(ctx context.Context, requestHash, bindingHash, csrfHash string, now time.Time) (*domain.OAuthAuthRequest, error) {
	var request *domain.OAuthAuthRequest
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var err error
		request, err = deleteOAuthAuthRequestTx(tx, requestHash, bindingHash, csrfHash, now)
		return err
	})
	if err != nil {
		return nil, oauthStoreError("delete oauth auth request", err)
	}
	return request, nil
}

func lockOAuthTeamTx(tx *gorm.DB, team uuid.UUID) error {
	locked, err := storagepostgres.LockSystemWriteTeams(tx, []string{team.String()}, storagepostgres.TeamWriteOptions{})
	if err != nil {
		return err
	}
	if len(locked) == 0 {
		return oauthOutcome{domain.ErrOAuthRecordNotFound}
	}
	return nil
}

func (r *oauthASRepository) ConsumeAuthRequestForCode(ctx context.Context, requestHash, bindingHash, csrfHash string, code *domain.OAuthAuthorizationCode, now time.Time) error {
	if code.CreatedAt.IsZero() {
		code.CreatedAt = now
	}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := guardSSOCheckTx(ctx, tx); err != nil {
			return err
		}
		if err := lockOAuthTeamTx(tx, code.Subject.TeamID); err != nil {
			return err
		}
		if code.Subject.AuthSource == domain.OAuthAuthSourceTeamKey {
			if err := lockKeyPreviewTx(tx, requestHash, bindingHash, csrfHash, code); err != nil {
				return err
			}
		}
		request, err := deleteOAuthAuthRequestTx(tx, requestHash, bindingHash, csrfHash, now)
		if err != nil {
			return err
		}
		// A code must carry exactly the client, redirect, PKCE challenge, and
		// resource the browser approved; otherwise keep the request intact.
		if request.ClientID != code.ClientID || request.RedirectURI != code.RedirectURI ||
			request.CodeChallenge != code.CodeChallenge || request.Resource != code.Resource {
			return oauthOutcome{domain.ErrOAuthRecordNotFound}
		}
		subject := code.Subject
		return tx.Exec(`
			INSERT INTO oauth_authorization_codes (`+oauthCodeColumns+`)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, NULL, NULL, $16, $17)
		`, code.CodeHash, code.ClientID, code.RedirectURI, code.CodeChallenge, code.CodeChallengeMethod,
			subject.AuthSource, subject.TeamID, subject.IdentityID, subject.MembershipID, subject.OwnerID,
			subject.CredentialID, subject.CredentialKeyFingerprint, subject.SSOProviderID, code.Resource,
			pq.Array(code.Scopes), code.ExpiresAt, code.CreatedAt).Error
	})
	if err != nil {
		return oauthStoreError("consume oauth auth request", err)
	}
	return nil
}

func (r *oauthASRepository) RedeemAuthorizationCode(ctx context.Context, codeHash string, now time.Time, validate func(domain.OAuthAuthorizationCode) error, issue accessservice.OAuthTokenIssue) (*domain.OAuthGrant, error) {
	var grant *domain.OAuthGrant
	var replay error
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var entitlementErr error
		if issue.SSOCheck != nil {
			entitlementErr = guardSSOCheckTx(accesscontract.WithSSOEntitlementCheck(ctx, *issue.SSOCheck), tx)
			if entitlementErr != nil && !errors.Is(entitlementErr, accesscontract.ErrSSOEntitlementSuperseded) {
				return entitlementErr
			}
		}

		// Discover the owner without locking the code. Re-read the complete
		// record under lock for single-use and replay decisions.
		var team uuid.UUID
		err := tx.Raw("SELECT team_id FROM oauth_authorization_codes WHERE code_hash=$1", codeHash).Row().Scan(&team)
		if errors.Is(err, sql.ErrNoRows) {
			return oauthOutcome{domain.ErrOAuthRecordNotFound}
		}
		if err != nil {
			return err
		}
		if err := lockOAuthTeamTx(tx, team); err != nil {
			return err
		}
		code, err := oauthQueryOne(tx, scanOAuthCode, `SELECT `+oauthCodeColumns+` FROM oauth_authorization_codes WHERE code_hash = $1 AND team_id = $2 FOR UPDATE`, codeHash, team)
		if err != nil {
			return err
		}
		if code == nil {
			return oauthOutcome{domain.ErrOAuthRecordNotFound}
		}
		if code.UsedAt != nil {
			// Replay: revoke the issued family and commit before reporting it.
			replay = domain.ErrOAuthCodeReplayed
			if code.IssuedGrantID == nil {
				return nil
			}
			grant, err = revokeLockedOAuthGrantTx(tx, *code.IssuedGrantID, domain.OAuthRevokedCodeReplay, now)
			return err
		}
		if !code.ExpiresAt.After(now) {
			return oauthOutcome{domain.ErrOAuthRecordExpired}
		}
		if err := validate(*code); err != nil {
			return oauthOutcome{err}
		}
		// The issue is checked only when rows are inserted: a validate-only
		// precheck legitimately passes no tokens and always returns above.
		if entitlementErr != nil {
			return oauthOutcome{entitlementErr}
		}
		if err := prepareOAuthTokenIssue(&issue, true); err != nil {
			return err
		}
		subject := code.Subject
		if subject.SSOProviderID != nil {
			// FOR SHARE conflicts with a provider disable's row update, which the
			// foreign key's FOR KEY SHARE does not: a concurrent disable either is
			// seen here or waits for this grant and then revokes it.
			var providerID string
			if err := tx.Raw(`
				SELECT id::text FROM sso_providers
				WHERE id = $1 AND enabled = true AND retired_at IS NULL
				FOR SHARE
			`, *subject.SSOProviderID).Row().Scan(&providerID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return oauthOutcome{domain.ErrOAuthSSOProviderDisabled}
				}
				return err
			}
		}
		if err := tx.Exec(`
			INSERT INTO oauth_grants (
				id, client_id, auth_source, team_id, identity_id, membership_id, owner_id, credential_id,
				credential_key_fingerprint, sso_provider_id, resource, scopes, created_at, expires_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		`, issue.GrantID, code.ClientID, subject.AuthSource, subject.TeamID, subject.IdentityID, subject.MembershipID,
			subject.OwnerID, subject.CredentialID, subject.CredentialKeyFingerprint, subject.SSOProviderID,
			code.Resource, pq.Array(code.Scopes), now, issue.GrantExpiresAt).Error; err != nil {
			return err
		}
		if err := insertOAuthTokensTx(tx, issue.GrantID, nil, issue, now); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE oauth_authorization_codes SET used_at = $1, issued_grant_id = $2 WHERE code_hash = $3
		`, now, issue.GrantID, codeHash).Error; err != nil {
			return err
		}
		if err := touchOAuthClientTx(tx, code.ClientID, now); err != nil {
			return err
		}
		grant, err = loadOAuthGrantTx(tx, issue.GrantID, false)
		return err
	})
	if err != nil {
		return nil, oauthStoreError("redeem oauth authorization code", err)
	}
	return grant, replay
}

func (r *oauthASRepository) RotateRefreshToken(ctx context.Context, tokenHash string, now time.Time, validate func(domain.OAuthGrant, domain.OAuthRefreshToken) error, issue accessservice.OAuthTokenIssue) (*domain.OAuthGrant, error) {
	var grant *domain.OAuthGrant
	var outcome error
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var entitlementErr error
		if issue.SSOCheck != nil {
			entitlementErr = guardSSOCheckTx(accesscontract.WithSSOEntitlementCheck(ctx, *issue.SSOCheck), tx)
			if entitlementErr != nil && !errors.Is(entitlementErr, accesscontract.ErrSSOEntitlementSuperseded) {
				return entitlementErr
			}
		}

		// Lock the grant before the refresh row, matching family revocation's
		// grant-then-token order so rotation cannot deadlock with revocation.
		// A refresh row's grant_id never changes.
		var grantID, team uuid.UUID
		err := tx.Raw(`SELECT g.id,g.team_id FROM oauth_refresh_tokens t JOIN oauth_grants g ON g.id=t.grant_id
			WHERE t.token_hash = $1`, tokenHash).Row().Scan(&grantID, &team)
		if errors.Is(err, sql.ErrNoRows) {
			return oauthOutcome{domain.ErrOAuthRecordNotFound}
		}
		if err != nil {
			return err
		}
		if err := lockOAuthTeamTx(tx, team); err != nil {
			return err
		}
		grant, err = loadOAuthGrantTx(tx, grantID, true)
		if err != nil {
			return err
		}
		refresh, err := oauthQueryOne(tx, scanOAuthRefreshToken, `SELECT `+oauthRefreshColumns+` FROM oauth_refresh_tokens WHERE token_hash = $1 FOR UPDATE`, tokenHash)
		if err != nil {
			return err
		}
		if grant == nil || refresh == nil {
			return oauthOutcome{domain.ErrOAuthRecordNotFound}
		}
		if refresh.UsedAt != nil {
			// Replay of a rotated token: revoke the family and commit first.
			outcome = domain.ErrOAuthRefreshReplayed
			grant, err = revokeLockedOAuthGrantTx(tx, grant.ID, domain.OAuthRevokedRefreshReplay, now)
			return err
		}
		if refresh.RevokedAt != nil || grant.RevokedAt != nil {
			outcome = domain.ErrOAuthGrantRevoked
			return nil
		}
		if !refresh.ExpiresAt.After(now) || !grant.ExpiresAt.After(now) {
			return oauthOutcome{domain.ErrOAuthRecordExpired}
		}
		if err := validate(*grant, *refresh); err != nil {
			return oauthOutcome{err}
		}
		// Checked only when rows are inserted; see RedeemAuthorizationCode.
		if entitlementErr != nil {
			return oauthOutcome{entitlementErr}
		}
		if err := prepareOAuthTokenIssue(&issue, false); err != nil {
			return err
		}
		if err := insertOAuthTokensTx(tx, grant.ID, &refresh.ID, issue, now); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE oauth_refresh_tokens SET used_at = $1, replaced_by_token_id = $2 WHERE id = $3
		`, now, issue.RefreshToken.ID, refresh.ID).Error; err != nil {
			return err
		}
		var scopes any
		if len(issue.Scopes) > 0 {
			scopes = pq.Array(issue.Scopes)
		}
		if err := tx.Exec(`
			UPDATE oauth_grants SET expires_at = $1, scopes = COALESCE($2::text[], scopes) WHERE id = $3
		`, issue.GrantExpiresAt, scopes, grant.ID).Error; err != nil {
			return err
		}
		if err := touchOAuthClientTx(tx, grant.ClientID, now); err != nil {
			return err
		}
		grant, err = loadOAuthGrantTx(tx, grant.ID, false)
		return err
	})
	if err != nil {
		return nil, oauthStoreError("rotate oauth refresh token", err)
	}
	return grant, outcome
}

func (r *oauthASRepository) GetAccessTokenGrant(ctx context.Context, tokenHash string) (*domain.OAuthAccessToken, *domain.OAuthGrant, error) {
	var token *domain.OAuthAccessToken
	var grant *domain.OAuthGrant
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var found domain.OAuthAccessToken
		err := tx.Raw(`
			SELECT token_hash, grant_id, expires_at, revoked_at, created_at
			FROM oauth_access_tokens
			WHERE token_hash = $1
		`, tokenHash).Row().Scan(&found.TokenHash, &found.GrantID, &found.ExpiresAt, &found.RevokedAt, &found.CreatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		grant, err = loadOAuthGrantTx(tx, found.GrantID, false)
		if err != nil {
			return err
		}
		token = &found
		return nil
	})
	if err != nil {
		return nil, nil, oauthStoreError("get oauth access token", err)
	}
	return token, grant, nil
}

func (r *oauthASRepository) RevokeAccessToken(ctx context.Context, tokenHash, clientID string, now time.Time) (*domain.OAuthGrant, error) {
	if clientID == "" {
		return nil, nil
	}
	var grant *domain.OAuthGrant
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		var grantID uuid.UUID
		err := tx.Raw(`
			UPDATE oauth_access_tokens AS t
			SET revoked_at = COALESCE(t.revoked_at, $1)
			FROM oauth_grants AS g
			WHERE t.token_hash = $2 AND g.id = t.grant_id AND g.client_id = $3
			RETURNING g.id
		`, now, tokenHash, clientID).Row().Scan(&grantID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		grant, err = loadOAuthGrantTx(tx, grantID, false)
		return err
	})
	if err != nil {
		return nil, oauthStoreError("revoke oauth access token", err)
	}
	return grant, nil
}

func (r *oauthASRepository) RevokeGrantByRefreshToken(ctx context.Context, tokenHash, clientID, reason string, now time.Time) (*domain.OAuthGrant, error) {
	if clientID == "" {
		return nil, nil
	}
	var grant *domain.OAuthGrant
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		active, err := lockGrantOwnerTx(tx, `SELECT g.team_id FROM oauth_refresh_tokens t
			JOIN oauth_grants g ON g.id=t.grant_id WHERE t.token_hash=$1 AND g.client_id=$2`, tokenHash, clientID)
		if err != nil || !active {
			return err
		}
		var grantID uuid.UUID
		err = tx.Raw(`
			SELECT g.id
			FROM oauth_refresh_tokens AS t
			JOIN oauth_grants AS g ON g.id = t.grant_id
			WHERE t.token_hash = $1 AND g.client_id = $2
			FOR UPDATE OF g
		`, tokenHash, clientID).Row().Scan(&grantID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		grant, err = revokeLockedOAuthGrantTx(tx, grantID, reason, now)
		return err
	})
	if err != nil {
		return nil, oauthStoreError("revoke oauth grant by refresh token", err)
	}
	return grant, nil
}

// A concurrent deletion makes a revocation a no-op. The caller still
// rechecks the full owner and token predicates when locking the grant.
func lockGrantOwnerTx(tx *gorm.DB, lookup string, args ...any) (bool, error) {
	var team uuid.UUID
	err := tx.Raw(lookup, args...).Row().Scan(&team)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	locked, err := storagepostgres.LockSystemWriteTeams(tx, []string{team.String()}, storagepostgres.TeamWriteOptions{})
	return len(locked) != 0, err
}

func (r *oauthASRepository) RevokeGrant(ctx context.Context, grantID uuid.UUID, reason string, now time.Time) (*domain.OAuthGrant, error) {
	var grant *domain.OAuthGrant
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		active, err := lockGrantOwnerTx(tx, "SELECT team_id FROM oauth_grants WHERE id=$1", grantID)
		if err != nil || !active {
			return err
		}
		var lockedID uuid.UUID
		err = tx.Raw(`
			SELECT id FROM oauth_grants
			WHERE id = $1 AND revoked_at IS NULL AND expires_at > $2
			FOR UPDATE
		`, grantID, now).Row().Scan(&lockedID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		grant, err = revokeLockedOAuthGrantTx(tx, lockedID, reason, now)
		return err
	})
	if err != nil {
		return nil, oauthStoreError("revoke oauth grant", err)
	}
	return grant, nil
}

func (r *oauthASRepository) RevokeOwnedGrant(ctx context.Context, filter domain.OAuthGrantOwnerFilter, grantID uuid.UUID, reason string, now time.Time) (*domain.OAuthGrant, error) {
	if err := validateOAuthOwnerFilter(filter); err != nil {
		return nil, fmt.Errorf("failed to revoke owned oauth grant: %w", err)
	}
	var grant *domain.OAuthGrant
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		teams, err := storagepostgres.LockSystemWriteTeams(tx, []string{filter.TeamID.String()}, storagepostgres.TeamWriteOptions{})
		if err != nil || len(teams) == 0 {
			return err
		}
		var lockedID uuid.UUID
		err = tx.Raw(`
			SELECT g.id FROM oauth_grants AS g
			WHERE `+oauthOwnerPredicate+`
			  AND g.id = $5 AND g.revoked_at IS NULL AND g.expires_at > $6
			FOR UPDATE
		`, filter.TeamID, filter.AuthSource, filter.CredentialID, filter.IdentityID, grantID, now).Row().Scan(&lockedID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		grant, err = revokeLockedOAuthGrantTx(tx, lockedID, reason, now)
		return err
	})
	if err != nil {
		return nil, oauthStoreError("revoke owned oauth grant", err)
	}
	return grant, nil
}

func (r *oauthASRepository) ListOwnedGrants(ctx context.Context, filter domain.OAuthGrantOwnerFilter, now time.Time) ([]*domain.OAuthGrant, error) {
	if err := validateOAuthOwnerFilter(filter); err != nil {
		return nil, fmt.Errorf("failed to list owned oauth grants: %w", err)
	}
	grants := make([]*domain.OAuthGrant, 0)
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		rows, err := tx.Raw(`
			SELECT `+oauthGrantColumns+`
			FROM oauth_grants AS g
			JOIN oauth_clients AS c ON c.client_id = g.client_id
			WHERE `+oauthOwnerPredicate+`
			  AND g.revoked_at IS NULL AND g.expires_at > $5
			ORDER BY g.created_at DESC, g.id DESC
		`, filter.TeamID, filter.AuthSource, filter.CredentialID, filter.IdentityID, now).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			grant, err := scanOAuthGrant(rows, false)
			if err != nil {
				return err
			}
			grants = append(grants, grant)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, oauthStoreError("list owned oauth grants", err)
	}
	return grants, nil
}

func (r *oauthASRepository) ListActiveGrants(ctx context.Context, teamID *uuid.UUID, limit, offset int, now time.Time) ([]*domain.OAuthGrant, int64, error) {
	if limit <= 0 || offset < 0 {
		return nil, 0, fmt.Errorf("failed to list active oauth grants: invalid page limit %d offset %d", limit, offset)
	}
	grants := make([]*domain.OAuthGrant, 0)
	var total int64
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Raw(`
			SELECT count(*) FROM oauth_grants AS g
			WHERE g.revoked_at IS NULL AND g.expires_at > $1 AND ($2::uuid IS NULL OR g.team_id = $2)
		`, now, teamID).Row().Scan(&total); err != nil {
			return err
		}
		rows, err := tx.Raw(`
			SELECT `+oauthGrantColumns+`, t.name,
			       CASE WHEN g.auth_source = 'team_key' THEN COALESCE(credential.name, '')
			            ELSE COALESCE(NULLIF(identity.display_name, ''), identity.email, '') END
			FROM oauth_grants AS g
			JOIN oauth_clients AS c ON c.client_id = g.client_id
			JOIN teams AS t ON t.id = g.team_id
			LEFT JOIN credentials AS credential ON credential.id = g.credential_id
			LEFT JOIN sso_identities AS identity ON identity.id = g.identity_id AND g.auth_source = 'sso'
			WHERE g.revoked_at IS NULL AND g.expires_at > $1 AND ($2::uuid IS NULL OR g.team_id = $2)
			ORDER BY g.created_at DESC, g.id DESC
			LIMIT $3 OFFSET $4
		`, now, teamID, limit, offset).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			grant, err := scanOAuthGrant(rows, true)
			if err != nil {
				return err
			}
			grants = append(grants, grant)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, 0, oauthStoreError("list active oauth grants", err)
	}
	return grants, total, nil
}

func (r *oauthASRepository) CountActiveGrants(ctx context.Context, now time.Time) (int64, error) {
	var count int64
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		return tx.Raw(`SELECT count(*) FROM oauth_grants WHERE revoked_at IS NULL AND expires_at > $1`, now).Row().Scan(&count)
	})
	if err != nil {
		return 0, oauthStoreError("count active oauth grants", err)
	}
	return count, nil
}

// TouchGrantsLastUsed persists the newest activity per grant. Older queued
// events cannot move a timestamp backwards.
func (r *oauthASRepository) TouchGrantsLastUsed(ctx context.Context, updates []domain.OAuthGrantActivity) error {
	latest := make(map[uuid.UUID]time.Time, len(updates))
	for _, update := range updates {
		if update.GrantID == uuid.Nil || update.At.IsZero() {
			continue
		}
		if previous, ok := latest[update.GrantID]; !ok || update.At.After(previous) {
			latest[update.GrantID] = update.At.UTC()
		}
	}
	if len(latest) == 0 {
		return nil
	}
	ids := make([]string, 0, len(latest))
	times := make([]string, 0, len(latest))
	for id, at := range latest {
		ids = append(ids, id.String())
		times = append(times, at.Format(time.RFC3339Nano))
	}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		teams, err := lockActivityTeams(tx, "SELECT DISTINCT team_id::text FROM oauth_grants WHERE id=ANY(?::uuid[]) ORDER BY 1", ids)
		if err != nil || len(teams) == 0 {
			return err
		}
		return tx.Exec(`
			UPDATE oauth_grants AS g
			SET last_used_at = GREATEST(COALESCE(g.last_used_at, '-infinity'::timestamptz), updates.at)
			FROM unnest($1::uuid[], $2::timestamptz[]) AS updates(id, at)
			WHERE g.id = updates.id AND g.team_id = ANY($3::uuid[])
		`, pq.Array(ids), pq.Array(times), teams).Error
	})
	if err != nil {
		return oauthStoreError("touch oauth grants last used", err)
	}
	return nil
}

// oauthPrunableClientAge matches clients old enough to prune: unused or idle
// DCR clients and CIMD clients whose cached metadata expired.
const oauthPrunableClientAge = `
	(c.registration_kind = 'dcr' AND c.last_used_at IS NULL AND c.created_at < $2)
	OR (c.registration_kind = 'dcr' AND c.last_used_at < $3)
	OR (c.registration_kind = 'cimd' AND c.metadata_expires_at < $1)`

// Prune removes expired pending state and inactive history. A client is kept
// while any grant row references it, so its retained grant history is never
// cascaded away early, or while it has an in-flight request or code.
func (r *oauthASRepository) Prune(ctx context.Context, now time.Time) (domain.OAuthPruneResult, error) {
	var result domain.OAuthPruneResult
	clientAgeArgs := []any{now, now.Add(-oauthUnusedDCRClientAge), now.Add(-oauthIdleDCRClientAge)}
	err := r.rls.WithSystemTx(ctx, r.db, func(tx *gorm.DB) error {
		cutoff := now.Add(-oauthInactiveGrantRetention)
		var candidates []string
		if err := tx.Raw(`SELECT team_id::text FROM oauth_authorization_codes WHERE expires_at < $1
			UNION SELECT team_id::text FROM oauth_grants WHERE revoked_at < $2 OR expires_at < $2
			ORDER BY 1`, now, cutoff).Scan(&candidates).Error; err != nil {
			return err
		}
		teams, err := storagepostgres.LockSystemWriteTeams(tx, candidates, storagepostgres.TeamWriteOptions{IncludeInactive: true})
		if err != nil {
			return err
		}
		steps := []struct {
			count *int64
			query string
			args  []any
		}{
			{&result.AuthRequests, `DELETE FROM oauth_auth_requests WHERE expires_at <= $1`, []any{now}},
			{&result.Codes, `DELETE FROM oauth_authorization_codes WHERE expires_at < $1 AND team_id=ANY($2::uuid[])`, []any{now, teams}},
			{&result.AccessTokens, `DELETE FROM oauth_access_tokens WHERE expires_at < $1`, []any{now}},
			{&result.RefreshTokens, `DELETE FROM oauth_refresh_tokens WHERE expires_at < $1`, []any{now}},
			{&result.Grants, `DELETE FROM oauth_grants WHERE (revoked_at < $1 OR expires_at < $1) AND team_id=ANY($2::uuid[])`, []any{cutoff, teams}},
			{&result.Clients, `
				DELETE FROM oauth_clients AS c
				WHERE NOT EXISTS (SELECT 1 FROM oauth_grants AS g WHERE g.client_id = c.client_id)
				  AND NOT EXISTS (SELECT 1 FROM oauth_auth_requests AS a WHERE a.client_id = c.client_id)
				  AND NOT EXISTS (SELECT 1 FROM oauth_authorization_codes AS k WHERE k.client_id = c.client_id)
				  AND (` + oauthPrunableClientAge + `)
			`, clientAgeArgs},
		}
		for _, step := range steps {
			res := tx.Exec(step.query, step.args...)
			if res.Error != nil {
				return res.Error
			}
			*step.count = res.RowsAffected
		}
		// Counted after the deletes, so expired codes and history removed in
		// this pass no longer hold a client.
		return tx.Raw(`
			SELECT count(*) FROM oauth_clients AS c
			WHERE EXISTS (SELECT 1 FROM oauth_grants AS g WHERE g.client_id = c.client_id)
			  AND NOT EXISTS (SELECT 1 FROM oauth_grants AS g WHERE g.client_id = c.client_id AND g.revoked_at IS NULL AND g.expires_at > $1)
			  AND NOT EXISTS (SELECT 1 FROM oauth_auth_requests AS a WHERE a.client_id = c.client_id)
			  AND NOT EXISTS (SELECT 1 FROM oauth_authorization_codes AS k WHERE k.client_id = c.client_id)
			  AND (`+oauthPrunableClientAge+`)
		`, clientAgeArgs...).Row().Scan(&result.ClientsRetainedForHistory)
	})
	if err != nil {
		return domain.OAuthPruneResult{}, oauthStoreError("prune oauth authorization server state", err)
	}
	return result, nil
}

// deleteOAuthTeamRowsTx removes a team's codes, grants (and their tokens), and
// pending requests locked to the team, returning the grants that were still
// active. The transaction must be in system mode.
func deleteOAuthTeamRowsTx(tx *gorm.DB, teamID uuid.UUID) ([]domain.OAuthGrantRevocation, error) {
	if err := tx.Exec(`DELETE FROM oauth_authorization_codes WHERE team_id = $1`, teamID).Error; err != nil {
		return nil, err
	}
	rows, err := tx.Raw(`
		DELETE FROM oauth_grants WHERE team_id = $1
		RETURNING id, client_id, team_id, revoked_at IS NULL
	`, teamID).Rows()
	if err != nil {
		return nil, err
	}
	var active []domain.OAuthGrantRevocation
	for rows.Next() {
		item := domain.OAuthGrantRevocation{Reason: domain.OAuthRevokedTeamDeleted}
		var wasActive bool
		if err := rows.Scan(&item.GrantID, &item.ClientID, &item.TeamID, &wasActive); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if wasActive {
			active = append(active, item)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := tx.Exec(`DELETE FROM oauth_auth_requests WHERE requested_team_id = $1`, teamID).Error; err != nil {
		return nil, err
	}
	return active, nil
}

func revokeLockedOAuthGrantTx(tx *gorm.DB, grantID uuid.UUID, reason string, now time.Time) (*domain.OAuthGrant, error) {
	if _, err := storagepostgres.RevokeOAuthGrantFamiliesTx(tx, storagepostgres.OAuthGrantSelector{GrantID: &grantID}, reason, now); err != nil {
		return nil, err
	}
	return loadOAuthGrantTx(tx, grantID, false)
}

func loadOAuthGrantTx(tx *gorm.DB, grantID uuid.UUID, forUpdate bool) (*domain.OAuthGrant, error) {
	query := `SELECT ` + oauthGrantColumns + `
		FROM oauth_grants AS g
		JOIN oauth_clients AS c ON c.client_id = g.client_id
		WHERE g.id = $1`
	if forUpdate {
		query += ` FOR UPDATE OF g`
	}
	return oauthQueryOne(tx, func(rows *sql.Rows) (*domain.OAuthGrant, error) { return scanOAuthGrant(rows, false) }, query, grantID)
}

func insertOAuthTokensTx(tx *gorm.DB, grantID uuid.UUID, parentRefreshID *uuid.UUID, issue accessservice.OAuthTokenIssue, now time.Time) error {
	if err := tx.Exec(`
		INSERT INTO oauth_access_tokens (token_hash, grant_id, expires_at, created_at)
		VALUES ($1, $2, $3, $4)
	`, issue.AccessToken.TokenHash, grantID, issue.AccessToken.ExpiresAt, now).Error; err != nil {
		return err
	}
	return tx.Exec(`
		INSERT INTO oauth_refresh_tokens (id, token_hash, grant_id, parent_token_id, expires_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
	`, issue.RefreshToken.ID, issue.RefreshToken.TokenHash, grantID, parentRefreshID, issue.RefreshToken.ExpiresAt, now).Error
}

// touchOAuthClientTx records token issuance on dynamic clients so Prune can
// retire idle registrations. Hourly granularity keeps a busy client row from
// becoming a write hotspot.
func touchOAuthClientTx(tx *gorm.DB, clientID string, now time.Time) error {
	return tx.Exec(`
		UPDATE oauth_clients
		SET last_used_at = $1
		WHERE client_id = $2 AND registration_kind = 'dcr'
		  AND (last_used_at IS NULL OR last_used_at < $3)
	`, now, clientID, now.Add(-oauthClientActivityGranularity)).Error
}

func deleteOAuthAuthRequestTx(tx *gorm.DB, requestHash, bindingHash, csrfHash string, now time.Time) (*domain.OAuthAuthRequest, error) {
	request, err := oauthQueryOne(tx, scanOAuthAuthRequest, `
		DELETE FROM oauth_auth_requests
		WHERE request_hash = $1 AND browser_binding_hash = $2 AND csrf_hash = $3 AND csrf_hash <> ''
		  AND expires_at > $4
		RETURNING `+oauthAuthRequestColumns, requestHash, bindingHash, csrfHash, now)
	if err != nil {
		return nil, err
	}
	if request == nil {
		return nil, oauthOutcome{domain.ErrOAuthRecordNotFound}
	}
	return request, nil
}

func checkOAuthAuthRequest(request *domain.OAuthAuthRequest, bindingHash string, now time.Time) error {
	if subtle.ConstantTimeCompare([]byte(request.BrowserBindingHash), []byte(bindingHash)) != 1 {
		return oauthOutcome{domain.ErrOAuthBrowserMismatch}
	}
	if !request.ExpiresAt.After(now) {
		return oauthOutcome{domain.ErrOAuthRecordExpired}
	}
	return nil
}

func validateOAuthOwnerFilter(filter domain.OAuthGrantOwnerFilter) error {
	teamKeyOwner := filter.AuthSource == domain.OAuthAuthSourceTeamKey && filter.CredentialID != nil && filter.IdentityID == nil
	ssoOwner := filter.AuthSource == domain.OAuthAuthSourceSSO && filter.IdentityID != nil && filter.CredentialID == nil
	if filter.TeamID == uuid.Nil || !(teamKeyOwner || ssoOwner) {
		return errors.New("oauth grant owner filter must name one team and exactly one owner")
	}
	return nil
}

// prepareOAuthTokenIssue rejects incomplete token material and assigns the
// new refresh row its surrogate key when the caller did not.
func prepareOAuthTokenIssue(issue *accessservice.OAuthTokenIssue, requireGrantID bool) error {
	if issue.RefreshToken.ID == uuid.Nil {
		issue.RefreshToken.ID = uuid.New()
	}
	if (requireGrantID && issue.GrantID == uuid.Nil) ||
		issue.AccessToken.TokenHash == "" || issue.RefreshToken.TokenHash == "" ||
		issue.AccessToken.ExpiresAt.IsZero() || issue.RefreshToken.ExpiresAt.IsZero() || issue.GrantExpiresAt.IsZero() {
		return errors.New("oauth token issue is incomplete")
	}
	return nil
}

// prepareOAuthClient fixes the registration kind and the only supported token
// endpoint authentication method, and encodes metadata as a JSON object.
func prepareOAuthClient(client *domain.OAuthClient, kind string) (string, error) {
	client.RegistrationKind = kind
	if client.TokenEndpointAuthMethod == "" {
		client.TokenEndpointAuthMethod = domain.OAuthTokenEndpointAuthNone
	}
	client.RedirectURIs = nonNilStrings(client.RedirectURIs)
	client.GrantTypes = nonNilStrings(client.GrantTypes)
	client.ResponseTypes = nonNilStrings(client.ResponseTypes)
	now := time.Now().UTC()
	if client.CreatedAt.IsZero() {
		client.CreatedAt = now
	}
	client.UpdatedAt = now
	if client.Metadata == nil {
		return "{}", nil
	}
	metadata, err := json.Marshal(client.Metadata)
	if err != nil {
		return "", fmt.Errorf("encode oauth client metadata: %w", err)
	}
	return string(metadata), nil
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

func oauthQueryOne[T any](tx *gorm.DB, scan func(*sql.Rows) (*T, error), query string, args ...any) (*T, error) {
	rows, err := tx.Raw(query, args...).Rows()
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	item, err := scan(rows)
	if err != nil {
		return nil, err
	}
	return item, rows.Err()
}

func scanOAuthClient(rows *sql.Rows) (*domain.OAuthClient, error) {
	var client domain.OAuthClient
	var metadata []byte
	if err := rows.Scan(
		&client.ClientID, &client.RegistrationKind, &client.ClientName, pq.Array(&client.RedirectURIs),
		pq.Array(&client.GrantTypes), pq.Array(&client.ResponseTypes), &client.TokenEndpointAuthMethod,
		&client.Scope, &metadata, &client.MetadataETag, &client.MetadataExpiresAt, &client.LastUsedAt,
		&client.ExpiresAt, &client.CreatedAt, &client.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(metadata, &client.Metadata); err != nil {
		return nil, fmt.Errorf("decode oauth client metadata: %w", err)
	}
	return &client, nil
}

func scanOAuthAuthRequest(rows *sql.Rows) (*domain.OAuthAuthRequest, error) {
	var request domain.OAuthAuthRequest
	if err := rows.Scan(
		&request.RequestHash, &request.BrowserBindingHash, &request.CSRFHash, &request.ClientID,
		&request.RedirectURI, &request.State, &request.CodeChallenge, &request.CodeChallengeMethod,
		&request.Resource, &request.RequestedTeamID, pq.Array(&request.RequestedScopes), &request.ExpiresAt,
		&request.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &request, nil
}

func scanOAuthCode(rows *sql.Rows) (*domain.OAuthAuthorizationCode, error) {
	var code domain.OAuthAuthorizationCode
	subject := &code.Subject
	if err := rows.Scan(
		&code.CodeHash, &code.ClientID, &code.RedirectURI, &code.CodeChallenge, &code.CodeChallengeMethod,
		&subject.AuthSource, &subject.TeamID, &subject.IdentityID, &subject.MembershipID, &subject.OwnerID,
		&subject.CredentialID, &subject.CredentialKeyFingerprint, &subject.SSOProviderID, &code.Resource,
		pq.Array(&code.Scopes), &code.IssuedGrantID, &code.UsedAt, &code.ExpiresAt, &code.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &code, nil
}

// scanOAuthGrant reads oauthGrantColumns and, for the Control Portal read
// model, the appended team name and subject display name.
func scanOAuthGrant(rows *sql.Rows, withPortalProjection bool) (*domain.OAuthGrant, error) {
	var grant domain.OAuthGrant
	subject := &grant.Subject
	destinations := []any{
		&grant.ID, &grant.ClientID, &grant.ClientName, &subject.AuthSource, &subject.TeamID,
		&subject.IdentityID, &subject.MembershipID, &subject.OwnerID, &subject.CredentialID,
		&subject.CredentialKeyFingerprint, &subject.SSOProviderID, &grant.Resource, pq.Array(&grant.Scopes),
		&grant.CreatedAt, &grant.LastUsedAt, &grant.ExpiresAt, &grant.RevokedAt, &grant.RevokedReason,
	}
	if withPortalProjection {
		destinations = append(destinations, &grant.TeamName, &grant.SubjectDisplayName)
	}
	if err := rows.Scan(destinations...); err != nil {
		return nil, err
	}
	return &grant, nil
}

func scanOAuthRefreshToken(rows *sql.Rows) (*domain.OAuthRefreshToken, error) {
	var token domain.OAuthRefreshToken
	if err := rows.Scan(
		&token.ID, &token.TokenHash, &token.GrantID, &token.ParentTokenID, &token.ReplacedByTokenID,
		&token.UsedAt, &token.RevokedAt, &token.ExpiresAt, &token.CreatedAt,
	); err != nil {
		return nil, err
	}
	return &token, nil
}
