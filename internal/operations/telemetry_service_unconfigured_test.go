package operations

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestPrometheusTelemetryService_UnconfiguredPreservesProfileAndTeamSeriesStates(t *testing.T) {
	teamID := uuid.New()
	profileID := uuid.New()

	for _, tc := range []struct {
		name      string
		scope     string
		profileID *uuid.UUID
		wantEmbed string
	}{
		{name: "team", scope: "team", wantEmbed: TelemetryItemUnavailable},
		{name: "profile", scope: "profile", profileID: &profileID, wantEmbed: TelemetryItemUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := NewPrometheusTelemetryService(nil, time.Second, "", nil)

			snapshot, err := svc.Snapshot(context.Background(), TelemetryFilter{
				Window:    "15m",
				Scope:     tc.scope,
				TeamID:    &teamID,
				ProfileID: tc.profileID,
			})
			require.NoError(t, err)

			embed := telemetrySeriesByID(snapshot.ActivitySeries, "embedding_requests")
			require.NotNil(t, embed)
			require.Equal(t, tc.wantEmbed, embed.Status)
			if tc.scope == "team" {
				require.Equal(t, "source_unconfigured", embed.ReasonCode)
			} else {
				require.Equal(t, "scope_unsupported", embed.ReasonCode)
			}

			require.Nil(t, telemetrySeriesByID(snapshot.ActivitySeries, "llm_recall_used_rate"))
			require.Nil(t, telemetrySeriesByID(snapshot.ActivitySeries, "dream_feedbacks"))
		})
	}
}
