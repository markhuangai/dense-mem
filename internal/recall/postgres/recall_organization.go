package postgres

import (
	"context"
	"errors"

	"github.com/markhuangai/dense-mem/internal/domain"
	equivalence "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"gorm.io/gorm"
)

type organizationReadError struct{ cause error }

func (e *organizationReadError) Error() string { return "recall: optional organization read failed" }
func (e *organizationReadError) Unwrap() error { return e.cause }

func organizationReadFailureCode(err error) string {
	if errors.Is(err, equivalence.ErrContextBound) {
		return "equivalence_bound_exceeded"
	}
	return "equivalence_unavailable"
}

func (r *Store) WithEvidenceSnapshot(ctx context.Context, teamID string, fn func(recallcontract.SearchRepository) error) error {
	if r == nil || r.db == nil || r.rls == nil {
		return errors.New("recall: database and RLS helper are required")
	}
	read := func(degradation string) error {
		return storagepostgres.WithEvidenceReadTx(ctx, r.rls, r.db, teamID, func(tx *gorm.DB) error {
			bound := *r
			bound.snapshotReader, _ = requestctx.ActorFromContext(ctx)
			bound.snapshot, bound.snapshotTeam, bound.organizationFailure = tx, teamID, degradation
			if r.organizationReader != nil {
				reader := r.organizationReader()
				bound.organizationReader = func() OrganizationReader { return reader }
			}
			return fn(&bound)
		})
	}
	err := read("")
	var optional *organizationReadError
	if errors.As(err, &optional) && ctx.Err() == nil {
		return read(organizationReadFailureCode(optional.cause))
	}
	return err
}

func (r *Store) withRecallTx(ctx context.Context, teamID string, organized bool, fn func(*gorm.DB) error) error {
	if !organized || r.snapshot != nil {
		return r.withTeamTx(ctx, teamID, fn)
	}
	if r == nil || r.db == nil || r.rls == nil {
		return errors.New("recall: database and RLS helper are required")
	}
	return storagepostgres.WithEvidenceReadTx(ctx, r.rls, r.db, teamID, fn)
}

func (r *Store) readOrganization(ctx context.Context, tx *gorm.DB, input RecallEvidenceInput, ids []string) (equivalence.RecallOrganization, error) {
	if !input.OrganizationEnabled || (input.SpaceKind != "" && input.SpaceKind != string(domain.MemorySpaceTeamShared)) {
		return equivalence.RecallOrganization{}, nil
	}
	if r.organizationFailure != "" {
		return equivalence.RecallOrganization{Degradation: r.organizationFailure}, nil
	}
	if input.KnownAt != nil {
		return equivalence.RecallOrganization{Degradation: "equivalence_temporal_not_supported"}, nil
	}
	if r.organizationReader == nil {
		return equivalence.RecallOrganization{Degradation: "equivalence_unavailable"}, nil
	}
	result, err := r.organizationReader()(ctx, tx, input.TeamID, equivalence.RecallReadInput{SpaceID: input.SpaceID, EvidenceIDs: ids})
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return result, &organizationReadError{cause: err}
	}
	return result, nil
}

func (r *Store) HydrateOrganizedEvidence(ctx context.Context, input RecallEvidenceInput, contract *ActiveSearchContract, ids []string) (*recallcontract.EvidenceHydration, error) {
	result := &recallcontract.EvidenceHydration{}
	err := r.withRecallTx(ctx, input.TeamID, input.OrganizationEnabled, func(tx *gorm.DB) error {
		requested := domain.NormalizeReadIDList(append(append([]string(nil), ids...), input.KnownEvidenceIDs...))
		organization, err := r.readOrganization(ctx, tx, input, requested)
		if err != nil {
			return err
		}
		result.Groups, result.OrganizationDegradation = organization.Groups, organization.Degradation
		for _, group := range organization.Groups {
			requested = append(requested, group.Members...)
		}
		requested = domain.NormalizeReadIDList(requested)
		if len(requested) > equivalence.MaxDependencyRecords {
			return &organizationReadError{cause: equivalence.ErrContextBound}
		}
		result.Hits, err = hydrateRecallEvidence(ctx, tx, input, contract, requested)
		return err
	})
	var optional *organizationReadError
	if errors.As(err, &optional) && r.snapshot == nil {
		input.OrganizationEnabled = false
		hits, requiredErr := r.HydrateEvidence(ctx, input, contract, ids)
		return &recallcontract.EvidenceHydration{Hits: hits, OrganizationDegradation: organizationReadFailureCode(optional.cause)}, requiredErr
	}
	return result, err
}
