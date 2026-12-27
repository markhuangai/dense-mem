package contract

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestReceiptRejectsChangedSourcesAndAttempts(t *testing.T) {
	a := SourceHandle{Kind: EvidenceSource, ID: "00000000-0000-4000-8000-000000000001", Version: 1}
	b := SourceHandle{Kind: EvidenceSource, ID: "00000000-0000-4000-8000-000000000002", Version: 1}
	hash := "sha256:" + strings.Repeat("a", 64)
	id := uuid.NewString()
	fixture := func() OrganizationReceipt {
		return OrganizationReceipt{ID: id, OperationKey: "review", InputHash: hash, BatchHash: hash, ContextHash: hash, ProviderIdentity: "fixture",
			Sources: []SourceDependency{{SourceHandle: a, Fingerprint: hash}, {SourceHandle: b, Fingerprint: hash}},
			Result:  OrganizationResult{AssessmentID: id, Outcomes: []OrganizationOutcome{{Source: a, Status: "ambiguous"}, {Source: b, Status: "ambiguous"}}, Attempts: []AssessmentAttempt{{Number: 1}}, AmbiguousComparisons: []AmbiguousComparison{{Left: a, Right: b}}}}
	}
	require.NoError(t, ValidateOrganizationReceipt(fixture()))
	type receipt = OrganizationReceipt
	for name, change := range map[string]func(*receipt){
		"unbound result":      func(r *receipt) { r.Result.AssessmentID = uuid.NewString() },
		"unknown source type": func(r *receipt) { r.Sources[1].Kind = "topic" },
		"duplicate source":    func(r *receipt) { r.Sources[1] = r.Sources[0] },
		"reversed pair":       func(r *receipt) { r.Result.AmbiguousComparisons[0] = AmbiguousComparison{Left: b, Right: a} },
		"repeated pair": func(r *receipt) {
			r.Result.AmbiguousComparisons = append(r.Result.AmbiguousComparisons, r.Result.AmbiguousComparisons[0])
		},
		"stale comparison":       func(r *receipt) { r.Result.AmbiguousComparisons[0].Right.Version++ },
		"repeated outcome":       func(r *receipt) { r.Result.Outcomes[1].Source = a },
		"unrecognized status":    func(r *receipt) { r.Result.Outcomes[1].Status = "ignored" },
		"oversized reason":       func(r *receipt) { r.Result.Outcomes[1].Reason = strings.Repeat("x", 129) },
		"invalid record":         func(r *receipt) { r.Result.Outcomes[1].RecordIDs = []string{"invalid"} },
		"missing attempt":        func(r *receipt) { r.Result.Attempts[0].Number = 2 },
		"unclassified rejection": func(r *receipt) { r.Result.Attempts[0].Validation = &AssessmentValidation{} },
		"unversioned dependency": func(r *receipt) { r.Dependencies = []RevisionRef{{ID: id}} },
	} {
		r := fixture()
		change(&r)
		require.ErrorIs(t, ValidateOrganizationReceipt(r), ErrInvalid, name)
	}
}

func TestCatalogEditsRequireCurrentDefinitions(t *testing.T) {
	id := uuid.NewString()
	def := &Definition{Key: "storage", Label: "Storage"}
	catalog := ManagementContext{Revision: 3, Records: map[string]Record{id: {ID: id, Kind: Topic, Version: 2, Definition: def}}}
	update := ManagementEdit{Action: "define", Kind: Topic, RecordID: id, ExpectedVersion: 2, Definition: &Definition{Key: "storage", Label: "Durable storage"}}
	compile := func(edits ...ManagementEdit) error {
		_, err := CompileManagementEdits(SaveDraftInput{OperationKey: "rename", Reason: "Correct label", ExpectedRevision: 3, Edits: edits}, catalog)
		return err
	}
	require.NoError(t, compile(update))
	require.ErrorIs(t, compile(), ErrInvalid)
	require.ErrorIs(t, compile(update, update), ErrInvalid)
	for _, tc := range []struct {
		change func(*ManagementEdit)
		want   error
	}{
		{func(e *ManagementEdit) { e.RecordID = "" }, ErrConflict},
		{func(e *ManagementEdit) { e.RecordID = uuid.NewString() }, ErrNotFound},
		{func(e *ManagementEdit) { e.ExpectedVersion-- }, ErrConflict},
		{func(e *ManagementEdit) { e.ExpectedVersion = -1 }, ErrInvalid},
		{func(e *ManagementEdit) { e.Definition = nil }, ErrInvalid},
		{func(e *ManagementEdit) { e.Definition = &Definition{Label: "Label without a key"} }, ErrInvalid},
	} {
		edit := update
		tc.change(&edit)
		require.ErrorIs(t, compile(edit), tc.want)
	}
	catalog.Records[id] = Record{ID: id, Version: 2, Kind: EvidenceGroup}
	require.ErrorIs(t, compile(update), ErrInvalid)
}

func TestPublicationFencesAndSourceReferences(t *testing.T) {
	topic := Record{ID: uuid.NewString(), Version: 1, Kind: Topic, Definition: &Definition{Key: "storage", Label: "Storage"}}
	source := SourceHandle{Kind: EvidenceSource, ID: uuid.NewString(), Version: 1}
	assignment := Record{ID: uuid.NewString(), Kind: AssignmentKind, Assignment: &Assignment{DefinitionID: topic.ID, Source: source}}
	prepare := func(previous Record, next Record, version int64) error {
		current := map[string]Record{}
		if previous.ID != "" {
			current[previous.ID] = previous
		}
		_, err := PreparePublication(current, nil, Publication{OperationKey: "review", Reason: "Verify current assignment", Changes: []Change{{Record: next, ExpectedVersion: version}}}, true)
		return err
	}
	require.NoError(t, prepare(Record{}, topic, 0))
	for _, kind := range []Kind{AssignmentKind, OverrideKind, EvidenceGroup, "invalid"} {
		malformed := topic
		malformed.Kind = kind
		require.ErrorIs(t, ValidateRecord(malformed), ErrInvalid)
	}
	malformed := assignment
	malformed.Kind = Topic
	require.ErrorIs(t, ValidateRecord(malformed), ErrInvalid)
	require.ErrorContains(t, prepare(Record{}, assignment, 0), "reference is missing")
	require.ErrorContains(t, prepare(topic, assignment, 0), "source dependency missing")
	wrong := assignment
	wrong.ID = topic.ID
	require.ErrorIs(t, prepare(topic, wrong, 1), ErrConflict)
	retired := topic
	retired.Retired = true
	require.ErrorIs(t, prepare(Record{}, retired, 0), ErrInvalid)
	require.NoError(t, prepare(topic, retired, 1))
	retired.Definition = &Definition{Key: "changed", Label: "Changed"}
	require.ErrorContains(t, prepare(topic, retired, 1), "retain accepted")
	changed := topic
	changed.Dependencies = []RevisionRef{{ID: uuid.NewString(), Version: 1}}
	require.ErrorContains(t, prepare(topic, changed, 1), "reference is missing")
	parent := Record{ID: changed.Dependencies[0].ID, Version: 2, Kind: Topic, Definition: &Definition{Key: "systems", Label: "Systems"}}
	require.ErrorIs(t, prepare(parent, changed, 0), ErrConflict)
	changed.Dependencies[0].ID = topic.ID
	require.ErrorIs(t, ValidateRecord(changed), ErrInvalid)
	assignment.Sources = []SourceDependency{{SourceHandle: source, Fingerprint: "invalid"}}
	require.ErrorIs(t, ValidateRecord(assignment), ErrInvalid)
	assignment.Sources[0].Version++
	require.ErrorIs(t, ValidateRecord(assignment), ErrInvalid)
}
