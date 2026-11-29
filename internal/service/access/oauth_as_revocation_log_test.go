package access

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

func TestObserveOAuthGrantsRevokedLogsEachLifecycleRevocation(t *testing.T) {
	f := newOAuthTestFixture(t)
	teamID := uuid.New()
	rotated, retired := uuid.New(), uuid.New()
	clientID := "dmc_" + strings.Repeat("A", 22)
	ctx := requestctx.WithActor(t.Context(), requestctx.Actor{Role: "manager"})

	f.service.ObserveOAuthGrantsRevoked(ctx, []domain.OAuthGrantRevocation{
		{GrantID: rotated, ClientID: clientID, TeamID: teamID, Reason: domain.OAuthRevokedKeyRotated},
		{GrantID: retired, ClientID: clientID, TeamID: teamID, Reason: domain.OAuthRevokedKeyRetired},
	})

	byGrant := map[string]oauthLogRecord{}
	for _, record := range f.logRecords() {
		if record["stage"] == oauthStageRevoke {
			byGrant[record["grant_id"].(string)] = record
		}
	}
	require.Len(t, byGrant, 2, f.logs.String())
	for grantID, reason := range map[uuid.UUID]string{rotated: domain.OAuthRevokedKeyRotated, retired: domain.OAuthRevokedKeyRetired} {
		record := byGrant[grantID.String()]
		require.NotNil(t, record, grantID.String())
		require.Equal(t, "INFO", record["level"])
		require.Equal(t, clientID, record["oauth_client_id"])
		require.Equal(t, teamID.String(), record["team_id"])
		require.Equal(t, reason, record["revocation_reason"])
		require.Equal(t, "manager", record["actor_role"])
		require.Equal(t, true, record["revoked_family"])
	}

	// Revocations committed outside an authenticated request (for example a
	// control-plane job) still identify their actor class.
	f.logs.Reset()
	f.service.ObserveOAuthGrantsRevoked(t.Context(), []domain.OAuthGrantRevocation{
		{GrantID: uuid.New(), ClientID: clientID, TeamID: teamID, Reason: domain.OAuthRevokedTeamDeleted},
	})
	record := f.requireLog(oauthStageRevoke, "")
	require.Equal(t, "system", record["actor_role"])
	require.Equal(t, domain.OAuthRevokedTeamDeleted, record["revocation_reason"])
}
