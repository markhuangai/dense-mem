//go:build integration

package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	accesspostgres "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/domain"
	knowledgepostgres "github.com/markhuangai/dense-mem/internal/knowledge/postgres"
	recallapp "github.com/markhuangai/dense-mem/internal/recall"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
)

func inventoryCredentialContext(ctx context.Context, credential *domain.Credential, grants []string) context.Context {
	return requestctx.WithActor(ctx, requestctx.Actor{
		TeamID: credential.TeamID, OwnerID: credential.OwnerID,
		MembershipID: credential.MembershipID, IdentityID: credential.ActorIdentityID,
		CredentialID: &credential.ID, KeyRevision: credential.KeyRevision, ReadRevision: credential.ReadRevision, AuthMethod: "api_key",
		Grants: grants, AllowedSpaces: credential.MemorySpaces(),
	})
}

func TestInventoryPagesCanonicalFragmentsWithoutSearchProjection(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "inventory-pages")
	owner := createLedgerProfile(t, admin, rls, team, "inventory-owner")
	credential, err := accesspostgres.NewCredentialRepository(admin, rls, nil).
		GetByIDForTeam(ctx, uuid.MustParse(team), uuid.MustParse(owner))
	require.NoError(t, err)
	require.NotNil(t, credential)
	writeCtx := inventoryCredentialContext(ctx, credential, []string{"read", "write"})
	readCtx := inventoryCredentialContext(ctx, credential, []string{"read"})
	space, generation := duplicateTeamSharedSpace(t, admin, rls, team)
	allowed := domain.MemorySpaceAccess{
		ID: uuid.MustParse(space), Kind: domain.MemorySpaceTeamShared, Generation: generation,
	}
	ledger := knowledgepostgres.NewStore(app, rls)
	store := NewStore(app, rls, nil, nil)
	svc := recallapp.NewInventoryService(store, nil)
	var expected []string
	contents := map[string]string{}
	for i := 1; i <= 14; i++ {
		id := fmt.Sprintf("11111111-1111-1111-1111-%012d", i)
		content := fmt.Sprintf("inventory %d", i)
		if i == 1 {
			content = strings.Repeat("界", 255) + "🙂"
		}
		if i == 3 {
			content = strings.Repeat("界", 255) + "🙂尾"
		}
		metadata := map[string]any{}
		if i%2 == 0 {
			metadata["conflict_resolution_deletion_only"] = true
		} else {
			expected = append(expected, id)
			contents[id] = content
		}
		ingest, err := ledger.CreateIngestForTest(writeCtx, CreateIngestInput{
			TeamID: team, OwnerProfileID: owner, SpaceID: space, SpaceGeneration: generation,
			IdempotencyKey: fmt.Sprintf("inventory-%d", i), RequestHash: sha256Hex(content),
			Evidence: []EvidenceInput{{FragmentID: id, ForceInsert: true, Content: content, Metadata: metadata}},
		})
		require.NoError(t, err)
		require.Equal(t, id, ingest.Evidence[0].FragmentID)
	}
	// Only two fragments have projections, and neither projection is ready.
	insertSearchTestContract(t, admin, rls, "inventory-projections", 3, "exact", "")
	search := newSearchFixtureStore(app, rls)
	for i, state := range []string{"pending", "failed"} {
		document, err := search.UpsertSearchDocument(writeCtx, UpsertSearchDocumentInput{
			TeamID: team, OwnerProfileID: owner, SourceKind: "evidence",
			SourceID: expected[i], SourceVersion: 1, DocumentText: contents[expected[i]],
		})
		require.NoError(t, err)
		require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
			return tx.Exec(`UPDATE search_documents SET search_state = ?
				WHERE team_id = ?::uuid AND search_document_id = ?::uuid`, state, team, document.SearchDocumentID).Error
		}))
	}
	size := 2
	req := recallcontract.InventoryRequest{Space: "team_shared", PageSize: &size}
	var got []string
	pages := 0
	for {
		page, err := svc.ListEvidence(readCtx, req)
		require.NoError(t, err)
		require.LessOrEqual(t, len(page.Evidence), size)
		pages++
		for _, entry := range page.Evidence {
			got = append(got, entry.EvidenceID)
			runes := []rune(contents[entry.EvidenceID])
			require.False(t, entry.CreatedAt.IsZero())
			require.Equal(t, len(runes) > 256, entry.PreviewTruncated)
			require.Equal(t, string(runes[:min(256, len(runes))]), entry.Preview)
		}
		if page.NextCursor == "" {
			break
		}
		require.Equal(t, page.Evidence[len(page.Evidence)-1].EvidenceID, page.NextCursor)
		req.Cursor = page.NextCursor
		require.Less(t, pages, 10)
	}
	require.Equal(t, 4, pages)
	require.Equal(t, expected, got)
	req.Cursor = expected[len(expected)-1]
	empty, err := svc.ListEvidence(readCtx, req)
	require.NoError(t, err)
	require.Empty(t, empty.Evidence)
	require.Empty(t, empty.NextCursor)
	size = 7
	req.Cursor = ""
	exact, err := svc.ListEvidence(readCtx, req)
	require.NoError(t, err)
	require.Len(t, exact.Evidence, 7)
	require.Empty(t, exact.NextCursor)
	require.NoError(t, rls.WithTeamTx(readCtx, app, team, func(tx *gorm.DB) error {
		var privileged bool
		if err := tx.Raw(`SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = current_user`).
			Row().Scan(&privileged); err != nil {
			return err
		}
		require.False(t, privileged)
		var forcedRLS bool
		if err := tx.Raw(`SELECT relrowsecurity AND relforcerowsecurity FROM pg_class
			WHERE oid = 'public.evidence_fragments'::regclass`).Row().Scan(&forcedRLS); err != nil {
			return err
		}
		require.True(t, forcedRLS)
		var validIndex bool
		var indexDefinition string
		if err := tx.Raw(`SELECT indisvalid, pg_get_indexdef(indexrelid) FROM pg_index
			WHERE indexrelid = 'public.topic_evidence_seek_idx'::regclass`).Row().Scan(&validIndex, &indexDefinition); err != nil {
			return err
		}
		require.True(t, validIndex)
		require.Contains(t, indexDefinition, "ON public.evidence_fragments USING btree (team_id, space_id, space_generation, fragment_id)")
		if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
			return err
		}
		statement, args := inventoryStatement(recallcontract.InventoryInput{
			TeamID: uuid.MustParse(team), Space: allowed, Request: req,
		})
		rows, err := tx.Raw("EXPLAIN "+statement, args...).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				return err
			}
			plan.WriteString(line)
			plan.WriteByte('\n')
		}
		require.Contains(t, plan.String(), "topic_evidence_seek_idx")
		t.Log("inventory application-role indexed access:", plan.String())
		return rows.Err()
	}))
}

func TestInventoryReauthorizesPrivateSharedAndForeignSpaces(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := uuid.MustParse(createLedgerTeam(t, admin, rls, "inventory-isolation"))
	foreign := uuid.MustParse(createLedgerTeam(t, admin, rls, "inventory-foreign"))
	credentials := make([]*domain.Credential, 3)
	repo := accesspostgres.NewCredentialRepository(admin, rls, nil)
	ledger := knowledgepostgres.NewStore(app, rls)
	svc := recallapp.NewInventoryService(NewStore(app, rls, nil, nil), nil)
	privateIDs := make([]string, 3)
	for i := range credentials {
		selectedTeam := team
		if i == 2 {
			selectedTeam = foreign
		}
		credential := &domain.Credential{
			ID: uuid.New(), TeamID: selectedTeam, Name: fmt.Sprintf("inventory-reader-%d", i),
			KeyHash: uuid.NewString(), KeyPrefix: "dm_" + uuid.NewString()[:20], KeySuffix: "test",
			Scopes: []string{"read"},
		}
		require.NoError(t, repo.CreateCredential(ctx, credential))
		credentials[i] = credential
		content := fmt.Sprintf("private inventory %d", i)
		ingest, err := ledger.CreateIngestForTest(inventoryCredentialContext(ctx, credential, []string{"read"}), CreateIngestInput{
			TeamID: credential.TeamID.String(), OwnerProfileID: credential.OwnerID.String(),
			SpaceID: credential.MemorySpaceID.String(), SpaceGeneration: credential.MemorySpaceGeneration,
			IdempotencyKey: "private-inventory", RequestHash: sha256Hex(content),
			Evidence: []EvidenceInput{{Content: content}},
		})
		require.NoError(t, err)
		privateIDs[i] = ingest.Evidence[0].FragmentID
	}
	sharedID, generation := duplicateTeamSharedSpace(t, admin, rls, team.String())
	sharedOwner := createLedgerProfile(t, admin, rls, team.String(), "inventory-shared-writer")
	sharedWriter, err := repo.GetByIDForTeam(ctx, team, uuid.MustParse(sharedOwner))
	require.NoError(t, err)
	require.NotNil(t, sharedWriter)
	shared := createSemanticIngest(t, inventoryCredentialContext(ctx, sharedWriter, []string{"read", "write"}),
		ledger, team.String(), sharedOwner, "shared-inventory", "shared inventory")
	for i, credential := range credentials {
		readCtx := inventoryCredentialContext(ctx, credential, []string{"read"})
		page, err := svc.ListEvidence(readCtx, recallcontract.InventoryRequest{Space: "private"})
		require.NoError(t, err)
		require.Len(t, page.Evidence, 1)
		require.Equal(t, privateIDs[i], page.Evidence[0].EvidenceID)
		page, err = svc.ListEvidence(readCtx, recallcontract.InventoryRequest{Space: "team_shared"})
		require.NoError(t, err)
		if i == 2 {
			require.Empty(t, page.Evidence)
		} else {
			require.Len(t, page.Evidence, 1)
			require.Equal(t, shared.Evidence[0].FragmentID, page.Evidence[0].EvidenceID)
		}
		page, err = svc.ListEvidence(readCtx, recallcontract.InventoryRequest{
			Space: "private", Cursor: privateIDs[(i+1)%3],
		})
		require.NoError(t, err)
		for _, entry := range page.Evidence {
			require.Equal(t, privateIDs[i], entry.EvidenceID)
		}
	}
	a, b, c := credentials[0], credentials[1], credentials[2]
	for _, input := range []recallcontract.InventoryInput{
		{
			TeamID:  team,
			Space:   domain.MemorySpaceAccess{ID: b.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: b.MemorySpaceGeneration},
			Request: recallcontract.InventoryRequest{Space: "private"},
		},
		{
			TeamID:  team,
			Space:   domain.MemorySpaceAccess{ID: c.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: c.MemorySpaceGeneration},
			Request: recallcontract.InventoryRequest{Space: "private"},
		},
		{
			TeamID:  foreign,
			Space:   domain.MemorySpaceAccess{ID: c.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: c.MemorySpaceGeneration},
			Request: recallcontract.InventoryRequest{Space: "private"},
		},
	} {
		forged, err := NewStore(app, rls, nil, nil).ListEvidence(inventoryCredentialContext(ctx, a, []string{"read"}), input)
		require.NoError(t, err)
		require.Empty(t, forged.Evidence, "inventory query must reject an ungranted private scope")
	}
	privateActor, ok := requestctx.ActorFromContext(inventoryCredentialContext(ctx, a, []string{"read"}))
	require.True(t, ok)
	privateActor.AllowedSpaces = []domain.MemorySpaceAccess{{
		ID: a.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: a.MemorySpaceGeneration,
	}}
	_, err = svc.ListEvidence(requestctx.WithActor(ctx, privateActor), recallcontract.InventoryRequest{Space: "team_shared"})
	require.ErrorIs(t, err, recallcontract.ErrInventoryAccessDenied)
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		return tx.Exec("UPDATE memory_spaces SET generation = generation + 1 WHERE id = ?::uuid", sharedID).Error
	}))
	staleActor, ok := requestctx.ActorFromContext(inventoryCredentialContext(ctx, a, []string{"read"}))
	require.True(t, ok)
	staleActor.AllowedSpaces = []domain.MemorySpaceAccess{{
		ID: uuid.MustParse(sharedID), Kind: domain.MemorySpaceTeamShared, Generation: generation,
	}}
	page, err := svc.ListEvidence(requestctx.WithActor(ctx, staleActor), recallcontract.InventoryRequest{Space: "team_shared"})
	require.NoError(t, err)
	require.Empty(t, page.Evidence)
}

func TestInventoryExcludesAliasesQuarantineLifecycleAndOldSources(t *testing.T) {
	admin, app, rls, cleanup := setupLedgerRepositoryDB(t)
	defer cleanup()
	ctx := t.Context()
	team := createLedgerTeam(t, admin, rls, "inventory-lifecycle")
	owner := createLedgerProfile(t, admin, rls, team, "inventory-lifecycle-owner")
	credential, err := accesspostgres.NewCredentialRepository(admin, rls, nil).
		GetByIDForTeam(ctx, uuid.MustParse(team), uuid.MustParse(owner))
	require.NoError(t, err)
	require.NotNil(t, credential)
	writeCtx := inventoryCredentialContext(ctx, credential, []string{"read", "write"})
	readCtx := inventoryCredentialContext(ctx, credential, []string{"read"})
	ledger := knowledgepostgres.NewStore(app, rls)
	canonical := createSemanticIngest(t, writeCtx, ledger, team, owner, "inventory-canonical", "canonical inventory")
	alias, err := ledger.CreateIngestForTest(writeCtx, CreateIngestInput{
		TeamID: team, OwnerProfileID: owner, IdempotencyKey: "inventory-alias", RequestHash: sha256Hex("canonical inventory"),
		Evidence: []EvidenceInput{{Content: "canonical inventory", ForceInsert: true}},
	})
	require.NoError(t, err)
	quarantined, err := ledger.CreateIngestForTest(writeCtx, CreateIngestInput{
		TeamID: team, OwnerProfileID: owner, IdempotencyKey: "inventory-quarantine", RequestHash: sha256Hex("inventory-quarantine"),
		Evidence: []EvidenceInput{{Content: "quarantined inventory", InitialEvent: &knowledgepostgres.SecurityEventDraft{
			EventKind: "deterministic_scan", Decision: "quarantine", Reason: "Requires security review",
		}}},
	})
	require.NoError(t, err)
	retired := createSemanticIngest(t, writeCtx, ledger, team, owner, "inventory-retired", "retired inventory")
	_, err = ledger.RetractEvidence(writeCtx, RetractEvidenceInput{
		TeamID: team, OwnerProfileID: owner, EvidenceIDs: []string{retired.Evidence[0].FragmentID},
		Reason: "fixture", IdempotencyKey: "inventory-retire", RequestHash: sha256Hex("inventory-retire"),
	})
	require.NoError(t, err)
	original := createSemanticIngest(t, writeCtx, ledger, team, owner, "inventory-before", "Original inventory Evidence.")
	replacement, err := ledger.CreateIngestForTest(writeCtx, CreateIngestInput{
		TeamID: team, OwnerProfileID: owner, IdempotencyKey: "inventory-replacement", RequestHash: sha256Hex("inventory-replacement"),
		Evidence: []EvidenceInput{{Content: "Replacement inventory Evidence.", IdempotencyKey: "inventory-replacement-evidence",
			SupersedesEvidenceIDs: []string{original.Evidence[0].FragmentID}}},
	})
	require.NoError(t, err)
	_, err = ledger.CreateIngestForTest(writeCtx, CreateIngestInput{
		TeamID: team, OwnerProfileID: owner, IdempotencyKey: "inventory-deletion-only", RequestHash: sha256Hex("inventory-deletion-only"),
		Evidence: []EvidenceInput{{Content: "Conflict deletion-only record.", Metadata: map[string]any{"conflict_resolution_deletion_only": true}}},
	})
	require.NoError(t, err)
	require.NoError(t, rls.WithSystemTx(ctx, admin, func(tx *gorm.DB) error {
		if err := tx.Exec(`INSERT INTO evidence_exact_aliases (
			team_id, alias_fragment_id, alias_owner_profile_id, canonical_fragment_id, canonical_owner_profile_id
		) VALUES (?::uuid, ?::uuid, ?::uuid, ?::uuid, ?::uuid)`,
			team, alias.Evidence[0].FragmentID, owner, canonical.Evidence[0].FragmentID, owner).Error; err != nil {
			return err
		}
		var quarantinedRows int64
		if err := tx.Raw(`SELECT count(*) FROM evidence_quarantines
			WHERE team_id = ?::uuid AND fragment_id = ?::uuid AND status = 'active'
			AND space_id = ?::uuid AND space_generation = ?`, team, quarantined.Evidence[0].FragmentID,
			credential.TeamSharedSpaceID, credential.TeamSharedSpaceGeneration).Scan(&quarantinedRows).Error; err != nil {
			return err
		}
		require.EqualValues(t, 1, quarantinedRows)
		var supersededRows int64
		if err := tx.Raw(`SELECT count(*) FROM evidence_lifecycle_events
			WHERE team_id = ?::uuid AND target_fragment_id = ?::uuid
			AND replacement_fragment_id = ?::uuid AND action = 'supersede'`,
			team, original.Evidence[0].FragmentID, replacement.Evidence[0].FragmentID).Scan(&supersededRows).Error; err != nil {
			return err
		}
		require.EqualValues(t, 1, supersededRows)
		return nil
	}))
	var currentID string
	for i := 1; i <= 2; i++ {
		previous := ""
		if i == 2 {
			previous = "revision-1"
		}
		ingest, err := ledger.CreateIngestForTest(writeCtx, CreateIngestInput{
			TeamID: team, OwnerProfileID: owner, IdempotencyKey: fmt.Sprintf("inventory-source-%d", i), RequestHash: sha256Hex(fmt.Sprint(i)),
			Evidence: []EvidenceInput{{Content: fmt.Sprintf("inventory source revision %d", i), SourceType: "document",
				SourceKey: "inventory-source", SourceRevisionToken: fmt.Sprintf("revision-%d", i),
				ExpectedPreviousRevisionToken: previous, SourceRevisionContentHash: sha256Hex(fmt.Sprint(i))}},
		})
		require.NoError(t, err)
		currentID = ingest.Evidence[0].FragmentID
	}
	svc := recallapp.NewInventoryService(NewStore(app, rls, nil, nil), nil)
	page, err := svc.ListEvidence(readCtx, recallcontract.InventoryRequest{Space: "team_shared"})
	require.NoError(t, err)
	var ids []string
	for _, entry := range page.Evidence {
		ids = append(ids, entry.EvidenceID)
	}
	require.ElementsMatch(t, []string{canonical.Evidence[0].FragmentID, currentID, replacement.Evidence[0].FragmentID}, ids)
	_, err = ledger.RetractEvidence(writeCtx, RetractEvidenceInput{
		TeamID: team, OwnerProfileID: owner, EvidenceIDs: []string{canonical.Evidence[0].FragmentID},
		Reason: "changed between pages", IdempotencyKey: "inventory-live-retire", RequestHash: sha256Hex("inventory-live-retire"),
	})
	require.NoError(t, err)
	page, err = svc.ListEvidence(readCtx, recallcontract.InventoryRequest{Space: "team_shared"})
	require.NoError(t, err)
	ids = nil
	for _, entry := range page.Evidence {
		ids = append(ids, entry.EvidenceID)
	}
	require.ElementsMatch(t, []string{currentID, replacement.Evidence[0].FragmentID}, ids)
}
