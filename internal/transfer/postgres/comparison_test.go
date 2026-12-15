package postgres

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestTeamTransferCredentialCollisionPolicy(t *testing.T) {
	item := relation{Name: "credentials"}
	common := strings.Repeat("a", 12)
	cases := []struct {
		name, source, destination string
		collision                 bool
	}{
		{"different current prefixes share an ancestor", common + strings.Repeat("1", 12), common + strings.Repeat("2", 12), false},
		{"same current lookup", common + strings.Repeat("1", 12), common + strings.Repeat("1", 12), true},
		{"incoming legacy shadows a current lookup", common, common + strings.Repeat("1", 12), true},
		{"existing legacy shadows an incoming current lookup", common + strings.Repeat("1", 12), common, true},
		{"distinct legacy lookups", common, strings.Repeat("b", 12), false},
		{"same legacy lookup", common, common, true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			source, err := json.Marshal(map[string]string{"id": uuid.NewString(), "key_prefix": test.source, "kind": "api_key"})
			require.NoError(t, err)
			destination, err := json.Marshal(map[string]string{"id": uuid.NewString(), "key_prefix": test.destination, "kind": "api_key"})
			require.NoError(t, err)
			incoming, err := tagsForRow("preview-specific-challenge", item, source, []string{"id"}, true)
			require.NoError(t, err)
			local, err := tagsForRow("preview-specific-challenge", item, destination, []string{"id"}, false)
			require.NoError(t, err)
			collision := false
			for _, a := range incoming {
				for _, b := range local {
					if a == b {
						collision = true
					}
				}
			}
			require.Equal(t, test.collision, collision)
		})
	}
}

func TestTeamTransferClosedLocalTableClassification(t *testing.T) {
	require.True(t, classifyLocal("team_transfer_rebuild_history"))
	for _, suffix := range []string{"attempts", "batches", "community_work", "markers", "runs", "sources", "state", "teams", "windows"} {
		name := "topic_maintenance_" + suffix
		require.True(t, classifyLocal(name), name)
		require.NotEmpty(t, exclusions[name], name)
	}
	for _, suffix := range []string{"runs", "corpus_items", "source_maps", "checkpoints", "errors", "exclusions", "gate_results", "operator_actions"} {
		name := "v2_migration_" + suffix
		require.True(t, classifyLocal(name), name)
		require.NotEmpty(t, exclusions[name], name)
	}
	require.False(t, classifyLocal("team_transfer_unreviewed_payloads"))
	require.False(t, classifyLocal("topic_maintenance_unreviewed_history"))
	require.False(t, classifyLocal("v2_migration_unreviewed_payloads"))
}

func TestTeamTransferIncomingClientCannotCollideWithExistingHuman(t *testing.T) {
	id := uuid.NewString()
	item := relation{Name: "actor_identities"}
	client, err := json.Marshal(map[string]string{"id": id, "kind": "api_client"})
	require.NoError(t, err)
	human, err := json.Marshal(map[string]string{"id": id, "kind": "human"})
	require.NoError(t, err)
	incoming, err := tagsForRow("preview-challenge", item, client, []string{"id"}, true)
	require.NoError(t, err)
	existing, err := tagsForRow("preview-challenge", item, human, []string{"id"}, false)
	require.NoError(t, err)
	require.Len(t, incoming, 1)
	require.Equal(t, incoming, existing)
	mapped, err := tagsForRow("preview-challenge", item, human, []string{"id"}, true)
	require.NoError(t, err)
	require.Empty(t, mapped)
}
