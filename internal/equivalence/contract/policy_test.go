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

func TestPreparePublicationRejectsInvalidGroupAtomically(t *testing.T) {
	a := policySnapshot("a", EvidenceSource, "same")
	b := policySnapshot("b", EvidenceSource, "same")
	snapshots := map[string]SourceSnapshot{SourceKey(a.SourceHandle): a, SourceKey(b.SourceHandle): b}
	group := func(key string) Record {
		return Record{ID: policyID(key), Kind: EvidenceGroup, Group: &Group{Members: []SourceHandle{a.SourceHandle, b.SourceHandle}}, Sources: []SourceDependency{sourceDependency(t, a), sourceDependency(t, b)}}
	}
	for name, change := range map[string]func(*Record){
		"missing group":           func(r *Record) { r.Group = nil },
		"singleton":               func(r *Record) { r.Group.Members = r.Group.Members[:1] },
		"duplicate member":        func(r *Record) { r.Group.Members[1] = a.SourceHandle },
		"unknown version":         func(r *Record) { r.Group.Members[0].Version++ },
		"missing dependency":      func(r *Record) { r.Sources = r.Sources[:1] },
		"duplicate dependency":    func(r *Record) { r.Sources[1] = r.Sources[0] },
		"invalid dependency":      func(r *Record) { r.Sources[1].ID = "bad" },
		"invalid assessment":      func(r *Record) { r.Group.AssessmentID = "bad" },
		"invalid record":          func(r *Record) { r.ID = "" },
		"self reference":          func(r *Record) { r.Dependencies = []RevisionRef{{ID: r.ID, Version: 1}} },
		"non Evidence dependency": func(r *Record) { r.Dependencies = []RevisionRef{{ID: policyID("other"), Version: 1}} },
		"retire absent record":    func(r *Record) { r.Retired = true },
	} {
		t.Run(name, func(t *testing.T) {
			second := group("second")
			change(&second)
			records, err := PreparePublication(nil, snapshots, publicationFor(group("first"), second))
			require.ErrorIs(t, err, ErrInvalid)
			require.Empty(t, records)
		})
	}
	input := publicationFor(group("original"))
	accepted, err := PreparePublication(nil, snapshots, input)
	require.NoError(t, err)
	record := accepted[0]
	current := map[string]Record{record.ID: record}
	_, err = PreparePublication(current, snapshots, input)
	require.ErrorIs(t, err, ErrConflict)
	var rejection *PublicationRejection
	require.ErrorAs(t, err, &rejection)
	require.Equal(t, "record_version", rejection.Reason)
	require.Equal(t, record.ID, rejection.RecordID)
	retire := publicationFor(record)
	retire.Changes[0].ExpectedVersion = record.Version
	retire.Changes[0].Record.Retired = true
	retired, err := PreparePublication(current, nil, retire)
	require.NoError(t, err)
	require.True(t, retired[0].Retired)
	require.Equal(t, record.Version+1, retired[0].Version)
	retire.Changes[0].Record.Sources = nil
	_, err = PreparePublication(current, nil, retire)
	require.ErrorIs(t, err, ErrInvalid)
}
