package contract

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func policyID(key string) string {
	return uuid.NewSHA1(uuid.NameSpaceURL, []byte("equivalence-test:"+key)).String()
}
func publicationFor(records ...Record) Publication {
	input := Publication{OperationKey: "test-operation", Reason: "organization correction"}
	for _, record := range records {
		input.Changes = append(input.Changes, Change{Record: record})
	}
	return input
}
func policySnapshot(key string, kind SourceKind, meaning string) SourceSnapshot {
	return SourceSnapshot{SourceHandle: SourceHandle{Kind: kind, ID: policyID(key), Version: 1}, TeamID: policyID("team"), SpaceID: policyID("space"), Generation: 1, OwnerID: policyID("owner"), Eligible: true, State: map[string]string{"content": meaning}, MeaningKey: meaning}
}
func sourceDependency(t *testing.T, snapshot SourceSnapshot) SourceDependency {
	t.Helper()
	fingerprint, err := SourceFingerprint(snapshot)
	require.NoError(t, err)
	return SourceDependency{SourceHandle: snapshot.SourceHandle, Fingerprint: fingerprint}
}

func TestGroupingKeepsDistinctContext(t *testing.T) {
	first := policySnapshot("first", EvidenceSource, "Alice|uses|PostgreSQL|+|2026|production")
	second := policySnapshot("second", EvidenceSource, first.MeaningKey)
	group := Record{ID: policyID("group"), Kind: EvidenceGroup, Group: &Group{Members: []SourceHandle{first.SourceHandle, second.SourceHandle}}, Sources: []SourceDependency{sourceDependency(t, first), sourceDependency(t, second)}}
	snapshots := map[string]SourceSnapshot{SourceKey(first.SourceHandle): first, SourceKey(second.SourceHandle): second}
	_, err := PreparePublication(nil, snapshots, publicationFor(group))
	require.NoError(t, err)
	for _, meaning := range []string{"Bob|uses|PostgreSQL|+|2026|production", "Alice|uses|PostgreSQL|-|2026|production", "Alice|uses|PostgreSQL|+|2025|production", "Alice|uses|PostgreSQL|+|2026|staging"} {
		second.MeaningKey = meaning
		snapshots[SourceKey(second.SourceHandle)] = second
		group.Sources[1] = sourceDependency(t, second)
		_, err := PreparePublication(nil, snapshots, publicationFor(group))
		require.ErrorIs(t, err, ErrInvalid)
	}
}
