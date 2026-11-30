//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgecontract "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

// TestKnownEvidenceFenceRejectsStaleAndRetiredGeneration covers the
// known-evidence fence after it compares the fragment generation with the
// joined memory_spaces row instead of calling the per-row helper.
func TestKnownEvidenceFenceRejectsStaleAndRetiredGeneration(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	for _, change := range []struct {
		name   string
		update string
	}{
		{"generation bump", `UPDATE memory_spaces SET generation = generation + 1, updated_at = now() WHERE id = ?::uuid`},
		{"retirement", `UPDATE memory_spaces SET lifecycle_state = 'retired', sealed_at = now(), retired_at = now(), updated_at = now() WHERE id = ?::uuid`},
	} {
		t.Run(change.name, func(t *testing.T) {
			suffix := strings.ReplaceAll(change.name, " ", "-")
			teamID := createLedgerTeam(t, adminDB, rls, "known-fence-"+suffix)
			ownerID := createLedgerProfile(t, adminDB, rls, teamID, "known-fence-owner-"+suffix)
			store := NewStore(appDB, rls)
			space, err := ensurePrivateSpaceForOwner(t, appDB, rls, ctx, uuid.MustParse(teamID), uuid.MustParse(ownerID))
			require.NoError(t, err)
			privateCtx := requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: space.ID, Kind: domain.MemorySpacePrivate}})
			known, err := createTestIngest(privateCtx, store, CreateIngestInput{
				TeamID: teamID, OwnerProfileID: ownerID, SpaceID: space.ID.String(),
				SpaceGeneration: privateSpaceGeneration(t, ctx, adminDB, rls, space.ID),
				IdempotencyKey:  "known-fence-" + suffix, RequestHash: "known-fence-hash-" + suffix,
				Evidence: []EvidenceInput{{Content: "Known evidence must follow its space generation: " + change.name}},
			})
			require.NoError(t, err)
			require.Len(t, known.Evidence, 1)
			loaded, err := loadKnownEvidenceSnapshotForTest(privateCtx, store, knowledgecontract.SubmissionAssessmentKnownEvidenceInput{
				TeamID: teamID, OwnerProfileID: ownerID, SpaceID: space.ID.String(), EvidenceIDs: []string{known.Evidence[0].FragmentID},
			})
			require.NoError(t, err)
			require.Len(t, loaded.Evidence, 1)
			commitInput := CommitSubmissionAssessmentInput{
				RememberCommitScope:   RememberCommitScope{TeamID: teamID, OwnerProfileID: ownerID, IngestID: uuid.NewString()},
				KnownEvidenceSnapshot: loaded.Evidence,
			}
			reauthorize := func() error {
				return rls.WithTeamProfileTx(privateCtx, appDB, teamID, ownerID, func(tx *gorm.DB) error {
					return reauthorizeSubmissionKnownEvidence(ctx, tx, commitInput)
				})
			}
			require.NoError(t, reauthorize(), "current private evidence must reauthorize")
			require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
				result := tx.Exec(change.update, space.ID)
				if result.Error == nil && result.RowsAffected != 1 {
					return fmt.Errorf("space update affected %d rows", result.RowsAffected)
				}
				return result.Error
			}))
			require.ErrorIs(t, reauthorize(), ErrSubmissionAssessmentKnownEvidenceStale)
		})
	}
}

// TestDuplicateCheckSpaceFenceMatchesLegacy compares both rewritten
// duplicate-check space predicates with the per-row helpers they replace, for
// every synthetic fragment the caller can read.
func TestDuplicateCheckSpaceFenceMatchesLegacy(t *testing.T) {
	adminDB, appDB, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := context.Background()
	type actor struct{ team, owner, shared, private string }
	actors := make([]actor, 2)
	for index := range actors {
		suffix := fmt.Sprintf("duplicate-fence-%d", index)
		actors[index].team = createLedgerTeam(t, adminDB, rls, suffix)
		actors[index].owner = createLedgerProfile(t, adminDB, rls, actors[index].team, suffix+"-owner")
		space, err := ensurePrivateSpaceForOwner(t, appDB, rls, ctx, uuid.MustParse(actors[index].team), uuid.MustParse(actors[index].owner))
		require.NoError(t, err)
		actors[index].private = space.ID.String()
	}
	sealedOwner := createLedgerProfile(t, adminDB, rls, actors[0].team, "duplicate-fence-sealed")
	sealed, err := ensurePrivateSpaceForOwner(t, appDB, rls, ctx, uuid.MustParse(actors[0].team), uuid.MustParse(sealedOwner))
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, adminDB, func(tx *gorm.DB) error {
		for index := range actors {
			if err := tx.Raw(`SELECT id::text FROM memory_spaces WHERE team_id = ?::uuid AND kind = 'team_shared'`, actors[index].team).
				Row().Scan(&actors[index].shared); err != nil {
				return err
			}
		}
		if err := tx.Exec(`UPDATE memory_spaces SET generation = generation + 1 WHERE id = ?::uuid`, actors[0].private).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE memory_spaces SET lifecycle_state = 'sealed', sealed_at = now() WHERE id = ?::uuid`, sealed.ID).Error
	}))

	var cells []map[string]any
	for _, team := range []string{actors[0].team, actors[1].team} {
		for _, space := range []any{actors[0].shared, actors[0].private, sealed.ID.String(), actors[1].shared, actors[1].private, uuid.NewString(), nil} {
			for _, generation := range []int64{1, 2, 3} {
				cells = append(cells, map[string]any{"team_id": team, "space_id": space, "space_generation": generation})
			}
		}
	}
	grid, err := json.Marshal(cells)
	require.NoError(t, err)

	sharedPredicate, args := rememberDuplicateSpacePredicate("", 0, "fragment")
	require.Empty(t, args)
	joined := func(generation string) string {
		return `EXISTS (SELECT 1 FROM memory_spaces AS space WHERE space.team_id = fragment.team_id AND space.id = fragment.space_id
			AND space.lifecycle_state = 'active' AND fragment.space_generation = ` + generation + `)`
	}
	forms := []struct{ name, legacy, current string }{
		{"team-shared duplicate scope",
			`fragment.space_id = dense_mem_team_shared_space(fragment.team_id) AND fragment.space_generation = dense_mem_active_space_generation(fragment.team_id, fragment.space_id)`,
			strings.TrimPrefix(sharedPredicate, "AND ")},
		{"joined space generation",
			joined("dense_mem_active_space_generation(fragment.team_id, fragment.space_id)"), joined("space.generation")},
	}
	compare := func(label string, tx *gorm.DB) {
		for _, form := range forms {
			var differing, allowed int
			require.NoError(t, tx.Raw(fmt.Sprintf(`SELECT
					count(*) FILTER (WHERE coalesce((%[1]s), false) IS DISTINCT FROM coalesce((%[2]s), false)),
					count(*) FILTER (WHERE coalesce((%[2]s), false))
				FROM (SELECT (jsonb_populate_record(NULL::public.evidence_fragments, cell.value)).* FROM jsonb_array_elements(?::jsonb) AS cell) AS fragment
				WHERE current_setting('app.tx_mode', true) IN ('system', 'migration')
				   OR fragment.team_id = NULLIF(current_setting('app.current_team_id', true), '')::uuid`, form.legacy, form.current), string(grid)).
				Row().Scan(&differing, &allowed), "%s / %s", label, form.name)
			require.Zero(t, differing, "%s / %s: rewritten predicate disagrees with the helper", label, form.name)
			require.Positive(t, allowed, "%s / %s: the grid must contain matching rows", label, form.name)
		}
	}
	require.NoError(t, rls.WithSystemTx(ctx, appDB, func(tx *gorm.DB) error {
		compare("system", tx)
		return nil
	}))
	for _, caller := range actors {
		spaceCtx := requestctx.WithAllowedSpaces(ctx, []domain.MemorySpaceAccess{{ID: uuid.MustParse(caller.private), Kind: domain.MemorySpacePrivate}})
		require.NoError(t, rls.WithTeamProfileTx(spaceCtx, appDB, caller.team, caller.owner, func(tx *gorm.DB) error {
			compare("profile "+caller.team, tx)
			return nil
		}))
	}
}
