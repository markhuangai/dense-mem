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
		"unknown source type": func(r *receipt) { r.Sources[1].Kind = "invalid" },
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
