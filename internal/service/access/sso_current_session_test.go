package access

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	accesscontract "github.com/markhuangai/dense-mem/internal/access/contract"
	"github.com/markhuangai/dense-mem/internal/correlation"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func TestSSOCurrentSessionMaterializesNewMappedTeamFromCachedGroups(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 6, 8, 12, 0, 0, 0, time.UTC)
	sessionToken := "session-token"
	repo := currentSessionFixture(t, now, sessionToken)
	teamAID, teamBID := repo.mappings[0].TeamID, repo.mappings[1].TeamID
	profileAID := repo.teamProfiles[0].Membership.OwnerID
	svc := NewSSOService(repo, SSOConfig{
		GroupResolver: &ssoGroupResolverStub{t: t, unexpected: true},
		Now:           func() time.Time { return now },
	})

	info, err := svc.CurrentSession(ctx, sessionToken)

	require.NoError(t, err)
	assert.Equal(t, profileAID, info.Selected.Membership.OwnerID)
	require.Len(t, info.Teams, 2)
	assert.ElementsMatch(t, []uuid.UUID{teamAID, teamBID}, []uuid.UUID{info.Teams[0].Team.ID, info.Teams[1].Team.ID})
	require.Len(t, repo.teamProfiles, 2)
	assert.Equal(t, teamBID, repo.teamProfiles[1].Team.ID)
	assert.Equal(t, "Team B", repo.teamProfiles[1].Team.Name)
	assert.Equal(t, []string{CredentialScopeRead, CredentialScopeWrite}, repo.teamProfiles[1].Membership.Grants)
	assert.Equal(t, CredentialRoleManager, repo.teamProfiles[1].Membership.Role)

	_, err = svc.CurrentSession(ctx, sessionToken)
	require.NoError(t, err)
	assert.Len(t, repo.teamProfiles, 2)
}

func currentSessionFixture(t *testing.T, now time.Time, sessionToken string) *ssoRepositoryStub {
	t.Helper()
	providerID := uuid.New()
	identityID := uuid.New()
	teamAID := uuid.New()
	teamBID := uuid.New()
	profileAID := uuid.New()
	sessionHash := HashSSOToken(sessionToken)

	repo := &ssoRepositoryStub{
		t: t,
		providers: map[uuid.UUID]*domain.SSOProvider{
			providerID: {ID: providerID, Name: "Enterprise", Enabled: true},
		},
		cache: &domain.SSOEntitlementCache{
			ProviderID: providerID,
			Subject:    "subject-123",
			Groups:     []string{"group-a", "group-b"},
			Status:     "active",
			CheckedAt:  now.Add(-time.Minute),
			ExpiresAt:  now.Add(time.Minute),
		},
		mappings: []*domain.SSOGroupMapping{
			{ProviderID: providerID, TeamID: teamAID, TeamName: "Team A", GroupID: "group-a", Scopes: []string{CredentialScopeRead}, Role: CredentialRoleMember, Enabled: true},
			{ProviderID: providerID, TeamID: teamBID, TeamName: "Team B", GroupID: "group-b", Scopes: []string{CredentialScopeRead, CredentialScopeWrite}, Role: CredentialRoleManager, Enabled: true},
		},
		identities: map[uuid.UUID]*domain.SSOIdentity{
			identityID: {ID: identityID, ProviderID: providerID, Subject: "subject-123", Email: "ada@example.com", DisplayName: "Ada Lovelace"},
		},
		sessions: map[string]*domain.SSOSession{
			sessionHash: {
				SessionHash: sessionHash,
				IdentityID:  identityID,
				ProviderID:  providerID,
				OwnerID:     profileAID,
				TeamID:      teamAID,
				ExpiresAt:   now.Add(time.Hour),
			},
		},
	}
	repo.teamProfiles = []*domain.SSOTeamMembership{
		ssoTeamProfile(identityID, providerID, "subject-123", teamAID, profileAID, "Team A", []string{CredentialScopeRead}, CredentialRoleMember),
	}
	repo.ssoProfiles = map[uuid.UUID]*domain.SSOTeamMembership{
		profileAID: repo.teamProfiles[0],
	}
	return repo
}

type reconciliationStore struct {
	*ssoRepositoryStub
	reads, cacheReads int
	validationErr     error
	afterWrite        func()
}

func (r *reconciliationStore) GetSession(ctx context.Context, hash string) (*domain.SSOSession, error) {
	r.reads++
	return r.ssoRepositoryStub.GetSession(ctx, hash)
}

func (r *reconciliationStore) GetEntitlementCache(ctx context.Context, id uuid.UUID, subject string) (*domain.SSOEntitlementCache, error) {
	r.cacheReads++
	if r.cacheReads == 2 && r.validationErr != nil {
		return nil, r.validationErr
	}
	return r.ssoRepositoryStub.GetEntitlementCache(ctx, id, subject)
}

func (r *reconciliationStore) UpsertTeamMembershipForMapping(ctx context.Context, identity domain.SSOIdentity, mapping domain.SSOGroupMapping, name string) (*domain.Membership, error) {
	member, err := r.ssoRepositoryStub.UpsertTeamMembershipForMapping(ctx, identity, mapping, name)
	if r.afterWrite != nil && r.upsertProfileCalls == 1 {
		r.afterWrite()
	}
	return member, err
}

type reconciliationSink []observability.LogRecord

func (s *reconciliationSink) WriteLog(_ context.Context, record observability.LogRecord) error {
	if record.Message == "sso_session_reconciliation" {
		*s = append(*s, record)
	}
	return nil
}

func TestSSOCurrentSessionReconciliationBoundary(t *testing.T) {
	const token = "reconciliation-token"
	stale := fmt.Errorf("guard: %w", accesscontract.ErrSSOEntitlementSuperseded)
	databaseErr := errors.New("write unavailable")
	for _, tc := range []struct {
		name           string
		writeErr, want error
		reads          int
		level          slog.Level
		events         []string
	}{
		{"cache", nil, stale, 1, observability.LevelTrace, nil},
		{"mapping", nil, stale, 1, observability.LevelTrace, nil},
		{"validation", nil, stale, 1, observability.LevelTrace, nil},
		{"database", databaseErr, databaseErr, 1, observability.LevelTrace, nil},
		{"inactive", accesscontract.ErrTeamInactive, nil, 1, observability.LevelTrace, nil},
		{"ended", accesscontract.ErrMembershipEndedAfterCheck, nil, 1, observability.LevelTrace, nil},
		{"imported", accesscontract.ErrImportedMembershipDenied, nil, 1, observability.LevelTrace, nil},
		{"cancel", stale, context.Canceled, 1, observability.LevelTrace, []string{"WARN superseded", "WARN cancelled"}},
		{"replace", stale, nil, 2, observability.LevelTrace, []string{"WARN superseded", "INFO revalidated"}},
		{"warn", stale, nil, 2, slog.LevelWarn, []string{"WARN superseded"}},
		{"exhaust", stale, stale, 2, slog.LevelError, []string{"ERROR exhausted"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(correlation.WithID(t.Context(), uuid.NewString()))
			defer cancel()
			now := time.Now()
			r := &reconciliationStore{ssoRepositoryStub: currentSessionFixture(t, now, token)}
			target := r.mappings[1].TeamID
			r.providers[r.cache.ProviderID].AuthorityRevision = 4
			r.cache.Check = domain.SSOEntitlementCheck{AuthorityRevision: 4, Order: 10}
			r.upsertProfileErrors = map[uuid.UUID]error{target: tc.writeErr}
			switch tc.name {
			case "cache":
				r.cacheErr = stale
			case "mapping":
				r.mappingsForGroupsErr = stale
			case "validation":
				r.mappings = r.mappings[:1]
				r.validationErr = stale
			case "cancel":
				r.afterWrite = cancel
			case "replace", "warn":
				r.afterWrite = func() { r.cache.Check.Order++; delete(r.upsertProfileErrors, target) }
			}
			var buf bytes.Buffer
			var sink reconciliationSink
			logger := observability.NewConsoleWithProtector(tc.level, observability.NewCredentialProtector(token), &buf)
			require.NoError(t, logger.AttachSink(&sink))
			svc := NewSSOService(r, SSOConfig{Logger: logger, Now: func() time.Time { return now }})
			info, err := svc.CurrentSession(ctx, token)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, tc.reads, r.reads)
			if tc.want != nil {
				require.Nil(t, info)
			} else {
				require.NotNil(t, info)
				require.Equal(t, r.teamProfiles[0].Membership.OwnerID, info.Selected.Membership.OwnerID)
				require.Len(t, info.Teams, tc.reads)
			}
			require.NotContains(t, buf.String(), token)
			var got []string
			for decoder := json.NewDecoder(&buf); decoder.More(); {
				var event map[string]any
				require.NoError(t, decoder.Decode(&event))
				if event["msg"] != "sso_session_reconciliation" {
					continue
				}
				require.Less(t, len(got), len(sink))
				record := sink[len(got)]
				require.NotEmpty(t, record.CorrelationID)
				require.Equal(t, record.CorrelationID, event["correlation_id"])
				require.Equal(t, record.Severity, event["level"])
				require.Equal(t, record.Attrs["reason_code"], event["reason_code"])
				got = append(got, fmt.Sprint(event["level"], " ", event["reason_code"]))
				require.Equal(t, ssoRedactedHash(target.String()), event["target_team_id_hash"])
				require.Equal(t, "claims", event["entitlement_source"])
				require.EqualValues(t, 4, event["authority_revision"])
				require.Equal(t, ssoRedactedHash(r.cache.Subject), event["subject_hash"])
				require.Equal(t, []any{ssoRedactedHash("group-a"), ssoRedactedHash("group-b")}, event["groups_hashes"])
				switch event["reason_code"] {
				case "superseded":
					require.Equal(t, "reload_session", event["next_action"])
					require.EqualValues(t, 10, event["check_order"])
				case "cancelled":
					require.Equal(t, "stop", event["next_action"])
				case "exhausted":
					require.Equal(t, "check_concurrent_refresh", event["next_action"])
				case "revalidated":
					require.Equal(t, true, event["target_retained"])
					require.Equal(t, "continue", event["next_action"])
					require.EqualValues(t, 11, event["check_order"])
				}
			}
			require.Len(t, sink, len(got))
			require.Equal(t, tc.events, got)
		})
	}
}

func TestSSOCurrentSessionReplacementRejectsChangedBinding(t *testing.T) {
	const token = "current-session"
	for field, change := range map[string]func(*domain.SSOSession){
		"identity":   func(s *domain.SSOSession) { s.IdentityID = uuid.New() },
		"provider":   func(s *domain.SSOSession) { s.ProviderID = uuid.New() },
		"team":       func(s *domain.SSOSession) { s.TeamID = uuid.New() },
		"membership": func(s *domain.SSOSession) { s.MembershipID = uuid.New() },
		"owner":      func(s *domain.SSOSession) { s.OwnerID = uuid.New() },
	} {
		t.Run(field, func(t *testing.T) {
			r := &reconciliationStore{ssoRepositoryStub: currentSessionFixture(t, time.Now(), token)}
			r.upsertProfileErrors = map[uuid.UUID]error{r.mappings[1].TeamID: accesscontract.ErrSSOEntitlementSuperseded}
			r.afterWrite = func() { change(r.sessions[HashSSOToken(token)]) }
			info, err := NewSSOService(r, SSOConfig{}).CurrentSession(t.Context(), token)
			require.ErrorIs(t, err, ErrSSOSessionInvalid)
			require.Nil(t, info)
			require.Equal(t, 2, r.reads)
			require.Equal(t, 1, r.cacheReads)
		})
	}
}
