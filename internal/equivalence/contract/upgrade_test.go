package contract

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExistingGroupFingerprintAndInvalidation(t *testing.T) {
	// Generated with the v2.9.9 contract on the same two synthetic records.
	// Keep literal expected values so both sides cannot drift together.
	a := SourceSnapshot{SourceHandle: SourceHandle{Kind: EvidenceSource, ID: "00000000-0000-4000-8000-000000000001", Version: 1},
		Eligible: true, State: map[string]string{"content": "Juniper ships on Friday."}, MeaningKey: "Juniper ships on Friday."}
	b := a
	b.ID = "00000000-0000-4000-8000-000000000002"
	snapshots := map[string]SourceSnapshot{SourceKey(a.SourceHandle): a, SourceKey(b.SourceHandle): b}
	rec := Record{ID: "00000000-0000-4000-8000-000000000003", Kind: EvidenceGroup, Version: 1,
		Group:       &Group{Members: []SourceHandle{b.SourceHandle, a.SourceHandle}},
		Fingerprint: "sha256:d9d815ee594a22e827f4184e2c41ef5820436887d70f78a598c6a6d06d90093a",
		Sources: []SourceDependency{
			{SourceHandle: a.SourceHandle, Fingerprint: "sha256:88e449c775defa064c6ba10786b027af77a547caae05f98378c184e18a5339d4"},
			{SourceHandle: b.SourceHandle, Fingerprint: "sha256:12608a473f43ae768482a0efa225bc70dc807264b0def4ccbc73dba152eeb355"},
		}}
	require.NoError(t, CheckSourceDependencies(rec, snapshots))
	current, err := RecordFingerprint(rec, snapshots)
	require.NoError(t, err)
	require.Equal(t, rec.Fingerprint, current)

	batch := NewRecordFingerprints(map[SourceHandle]SourceSnapshot{a.SourceHandle: a, b.SourceHandle: b})
	require.NoError(t, batch.CheckSourceDependencies(rec))
	cached, err := batch.Fingerprint(rec)
	require.NoError(t, err)
	require.Equal(t, rec.Fingerprint, cached)

	b.State = map[string]string{"content": "Juniper ships on Saturday."}
	snapshots[SourceKey(b.SourceHandle)] = b
	require.ErrorIs(t, CheckSourceDependencies(rec, snapshots), ErrSourceStale)
	changed, err := RecordFingerprint(rec, snapshots)
	require.NoError(t, err)
	require.NotEqual(t, rec.Fingerprint, changed)
	b.Eligible = false
	snapshots[SourceKey(b.SourceHandle)] = b
	_, err = RecordFingerprint(rec, snapshots)
	require.ErrorIs(t, err, ErrSourceStale)
}
