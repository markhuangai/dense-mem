//go:build integration

package testfixture

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	session "github.com/markhuangai/dense-mem/internal/session/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// SeedLegacySession writes the single-event rows of the archived session writer.
// An unfinished submission has no result or receipt.
func SeedLegacySession(t testing.TB, db *gorm.DB, rls systemTransactions, id uuid.UUID, intake session.Intake, checkpoint, receipt json.RawMessage) {
	t.Helper()
	scope, req := intake.Scope, intake.Request
	require.Len(t, req.Events, 1)
	event := req.Events[0]
	body, err := json.Marshal(event)
	require.NoError(t, err)
	intakeBody, err := json.Marshal(intake)
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO session_submissions(team_id,owner_profile_id,space_id,space_generation,submission_id,idempotency_key,request_hash,intake,prior_context,new_event_indices,accepted_event_count,duplicate_event_count,result)
 VALUES(?,?,?,?,?,?,?,?::jsonb,'[]','[0]',1,0,NULLIF(?,'')::jsonb)`, scope.TeamID, scope.OwnerProfileID, scope.SpaceID, scope.SpaceGeneration, id, req.IdempotencyKey, intake.RequestHash, string(intakeBody), string(receipt)).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO session_events(team_id,owner_profile_id,space_id,space_generation,identity_hash,submission_id,event_index,framework,app_name,user_id,session_id,event_id,body)
 VALUES(?,?,?,?,?,?,0,?,?,?,?,?,?::jsonb)`, scope.TeamID, scope.OwnerProfileID, scope.SpaceID, scope.SpaceGeneration, session.IdentityHash(req, event.EventID), id, req.Framework, req.AppName, req.UserID, req.SessionID, event.EventID, string(body)).Error; err != nil {
			return err
		}
		if err := tx.Exec(`INSERT INTO session_extraction_checkpoints(team_id,owner_profile_id,space_id,space_generation,submission_id,window_index,body)
 VALUES(?,?,?,?,?,0,?::jsonb)`, scope.TeamID, scope.OwnerProfileID, scope.SpaceID, scope.SpaceGeneration, id, string(checkpoint)).Error; err != nil {
			return err
		}
		if len(receipt) == 0 {
			return nil
		}
		return tx.Exec(`INSERT INTO session_submission_receipts(team_id,owner_profile_id,space_id,space_generation,submission_id,body)
 VALUES(?,?,?,?,?,?::jsonb)`, scope.TeamID, scope.OwnerProfileID, scope.SpaceID, scope.SpaceGeneration, id, string(receipt)).Error
	}))
}

// SeedLegacyPrivateHistory puts one ingest per writer in a single pre-cutover private space.
func SeedLegacyPrivateHistory(t testing.TB, db *gorm.DB, rls systemTransactions, writerCount int) (uuid.UUID, []uuid.UUID, []uuid.UUID) {
	t.Helper()
	team, owner := uuid.New(), uuid.New()
	owners := make([]uuid.UUID, writerCount)
	ingests := make([]uuid.UUID, writerCount)
	for i := range owners {
		owners[i], ingests[i] = uuid.New(), uuid.New()
	}
	require.NoError(t, rls.WithSystemTx(t.Context(), db, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO teams(id,name) VALUES(?,'automatic private migration')`, team).Error; err != nil {
			return err
		}
		for _, actor := range append([]uuid.UUID{owner}, owners...) {
			if err := tx.Exec(`INSERT INTO actor_identities(id,kind,team_id,active) VALUES(?,'api_client',?,true)`, actor, team).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO team_memberships(team_id,actor_identity_id,status,maximum_grants) VALUES(?,?,'active',ARRAY['read','write'])`, team, actor).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO ownership_aliases(team_id,legacy_owner_id,canonical_identity_id) VALUES(?,?,?)`, team, actor, actor).Error; err != nil {
				return err
			}
		}
		var space uuid.UUID
		if err := tx.Raw(`INSERT INTO memory_spaces(team_id,kind,owner_profile_id) VALUES(?,'profile_private',?) RETURNING id`, team, owner).Row().Scan(&space); err != nil {
			return err
		}
		for index, ingest := range ingests {
			if err := tx.Exec(`INSERT INTO knowledge_ingests(team_id,ingest_id,owner_profile_id,space_id,status,request_hash,source_summary)
 VALUES(?,?,?,?,'completed',?,'original private intake')`, team, ingest, owners[index], space, "original-"+ingest.String()).Error; err != nil {
				return err
			}
			if err := tx.Exec(`INSERT INTO evidence_fragments(team_id,fragment_id,ingest_id,owner_profile_id,space_id,evidence_index,content,content_hash)
 VALUES(?,?,?,?,?,0,'original private evidence',?)`, team, uuid.New(), ingest, owners[index], space, "sha256:"+ingest.String()).Error; err != nil {
				return err
			}
		}
		return nil
	}))
	return team, owners, ingests
}

// InsertLegacyAssessment adds history the private migration will seal separately from the ingest.
func InsertLegacyAssessment(tx *gorm.DB, team, ingest uuid.UUID) error {
	return tx.Exec(`WITH attempt AS (
                INSERT INTO remember_attempts(team_id,attempt_id,owner_profile_id,space_id,space_generation,idempotency_key,request_hash,contract_version,outcome,public_result)
                SELECT team_id,ingest_id,owner_profile_id,space_id,1,'assessed','original-hash','dense-mem.v2.7.0','completed','{}'
                FROM knowledge_ingests WHERE team_id=? AND ingest_id=?
                RETURNING team_id,attempt_id,owner_profile_id
            )
            INSERT INTO semantic_assessments(team_id,attempt_id,owner_profile_id)
            SELECT team_id,attempt_id,owner_profile_id FROM attempt`, team, ingest).Error
}
