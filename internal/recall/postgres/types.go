package postgres

import (
	"context"
	"errors"
	"github.com/markhuangai/dense-mem/internal/requestctx"

	"gorm.io/gorm"

	equivalence "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	searchcontract "github.com/markhuangai/dense-mem/internal/search/contract"
	storagepostgres "github.com/markhuangai/dense-mem/internal/storage/postgres"
)

type (
	RecallEvidenceInput            = recallcontract.RecallEvidenceInput
	RecallEvidenceResult           = recallcontract.RecallEvidenceResult
	RecallEvidenceHit              = recallcontract.RecallEvidenceHit
	ActiveSearchContract           = searchcontract.ActiveSearchContract
	SearchHit                      = searchcontract.SearchHit
	EvidenceConflictCaseRecord     = recallcontract.EvidenceConflictCaseRecord
	EvidenceConflictEventRecord    = recallcontract.EvidenceConflictEventRecord
	EvidenceConflictPositionRecord = recallcontract.EvidenceConflictPositionRecord
)

const (
	EvidenceConflictMaxResults = knowledgecontract.EvidenceConflictMaxResults
)

var (
	ErrSearchContractMismatch   = knowledgecontract.ErrSearchContractMismatch
	ErrEvidenceConflictNotFound = knowledgecontract.ErrEvidenceConflictNotFound
)

// Store is Recall's PostgreSQL read adapter. It owns query construction,
// visibility predicates, temporal fences, and hydration while using the
// existing Search adapter for the active embedding contract.
type Store struct {
	db                  *gorm.DB
	rls                 storagepostgres.RLSHelper
	search              searchcontract.SearchRepository
	evidenceConflicts   EvidenceConflictReader
	organizationReader  func() OrganizationReader
	snapshot            *gorm.DB
	snapshotTeam        string
	snapshotReader      requestctx.Actor
	organizationFailure string
}

type OrganizationReader func(context.Context, *gorm.DB, string, equivalence.RecallReadInput) (equivalence.RecallOrganization, error)

func (r *Store) WithOrganizationReader(reader func() OrganizationReader) *Store {
	r.organizationReader = reader
	return r
}

func NewStore(db *gorm.DB, rls storagepostgres.RLSHelper, search searchcontract.SearchRepository, evidenceConflicts EvidenceConflictReader) *Store {
	return &Store{
		db:                db,
		rls:               rls,
		search:            search,
		evidenceConflicts: evidenceConflicts,
	}
}

func (r *Store) GetActiveSearchContract(ctx context.Context) (*ActiveSearchContract, error) {
	if r == nil || r.search == nil {
		return nil, errors.New("recall: search adapter is required")
	}
	return r.search.GetActiveSearchContract(ctx)
}

func (r *Store) withTeamTx(ctx context.Context, teamID string, fn func(*gorm.DB) error) error {
	if r == nil || r.db == nil {
		return errors.New("recall: database is required")
	}
	if r.rls == nil {
		return errors.New("recall: rls helper is required")
	}
	if r.snapshot != nil {
		current, _ := requestctx.ActorFromContext(ctx)
		if teamID != r.snapshotTeam || current.OwnerRead != r.snapshotReader.OwnerRead ||
			current.OwnerID != r.snapshotReader.OwnerID || current.ReadRevision != r.snapshotReader.ReadRevision {
			return equivalence.ErrUnauthorized
		}
		return fn(r.snapshot.WithContext(ctx))
	}
	if actor, ok := requestctx.ActorFromContext(ctx); ok {
		if _, delegated := actor.DelegatedSpace(); delegated {
			return storagepostgres.WithEvidenceReadTx(ctx, r.rls, r.db, teamID, fn)
		}
	}
	return r.rls.WithTeamTx(ctx, r.db, teamID, fn)
}

func (r *Store) database() (*gorm.DB, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("recall: database is required")
	}
	return r.db, nil
}

var _ recallcontract.Repository = (*Store)(nil)
