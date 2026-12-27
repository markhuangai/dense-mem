//go:build integration

package postgres

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v5"
	access "github.com/markhuangai/dense-mem/internal/access/postgres"
	"github.com/markhuangai/dense-mem/internal/config"
	"github.com/markhuangai/dense-mem/internal/crypto"
	"github.com/markhuangai/dense-mem/internal/domain"
	densehttp "github.com/markhuangai/dense-mem/internal/http"
	"github.com/markhuangai/dense-mem/internal/httperr"
	knowledge "github.com/markhuangai/dense-mem/internal/knowledge/contract"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	accessservice "github.com/markhuangai/dense-mem/internal/service/access"
	"github.com/markhuangai/dense-mem/internal/storage/inmem"
	storage "github.com/markhuangai/dense-mem/internal/storage/postgres"
	"github.com/markhuangai/dense-mem/internal/storage/postgres/testfixture"
	topiccontract "github.com/markhuangai/dense-mem/internal/topics/contract"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const legacyManagerID = "c15a5180-cb87-4201-958c-26533fbaa390"

func legacyManagementCreate() topiccontract.SaveDraftInput {
	return topiccontract.SaveDraftInput{OperationKey: "legacy-create", Reason: "Original draft", Edits: []topiccontract.ManagementEdit{
		{Action: "define", Kind: topiccontract.Topic, Definition: &topiccontract.Definition{Key: "legacy", Label: "Legacy"}},
	}}
}

const legacyManagementCreateHash = "sha256:61241159465bdfcd36581c9bc27ad2ee01e1b3e30658ab2023f20a25331c342f"

type legacyDraftReceipt struct {
	method, path, operationKey, hash string
	request                          any
	result                           topiccontract.ManagementDraft
}

func seedLegacyManagement(t *testing.T, f *ontologyFixture) ([]legacyDraftReceipt, topiccontract.PublicationResult, topiccontract.PublicationResult) {
	t.Helper()
	const draftID = "6c86a309-876b-4c89-b060-61bc3031b26a"
	const discardedID = "ef5753f4-04d7-425d-9766-ec84f06758eb"
	const targetID = "5f53a60f-b910-4037-b852-7803fe48fb0c"
	const topicID = "c65fe51c-c4b2-4c5c-91a2-00199b05eda0"
	create := legacyManagementCreate()
	update := topiccontract.SaveDraftInput{OperationKey: "legacy-update", ExpectedVersion: 1, Reason: "Updated draft", Edits: create.Edits}
	publish := topiccontract.DraftCommand{OperationKey: "legacy-publish", ExpectedVersion: 2, Reason: "Published draft"}
	createDiscard := topiccontract.SaveDraftInput{OperationKey: "legacy-create-discard", ExpectedRevision: 1, Reason: "Another draft", Edits: create.Edits}
	discard := topiccontract.DraftCommand{OperationKey: "legacy-discard", ExpectedVersion: 1, ExpectedRevision: 1, Reason: "Discarded draft"}
	updatedAt := time.Date(2026, time.November, 12, 10, 0, 0, 0, time.UTC)
	newDraft := func(id, state, reason string, version, revision int64) topiccontract.ManagementDraft {
		return topiccontract.ManagementDraft{ID: id, Version: version, State: state, BaseRevision: revision, Reason: reason, Edits: create.Edits, UpdatedAt: updatedAt}
	}
	published := topiccontract.PublicationResult{ID: targetID, Revision: 1, Records: []topiccontract.RevisionRef{{ID: topicID, Version: 1}}}
	rolledBack := topiccontract.PublicationResult{ID: "904ab146-417f-41f1-8c5b-abd5c6977d43", Revision: 2, Records: []topiccontract.RevisionRef{{ID: topicID, Version: 2}}}
	publishedDraft := newDraft(draftID, "published", publish.Reason, 3, 0)
	publishedDraft.Publication = &published
	draftPath := "/drafts/" + draftID
	receipts := []legacyDraftReceipt{
		{http.MethodPost, "/drafts", create.OperationKey, legacyManagementCreateHash, create, newDraft(draftID, "open", create.Reason, 1, 0)},
		{http.MethodPut, draftPath, update.OperationKey, "sha256:301367303e4c54e66e5dd5afe1812f8a2d7f206de5a91a4392bc8085d84ed8a3", update, newDraft(draftID, "open", update.Reason, 2, 0)},
		{http.MethodPost, draftPath + "/publish", publish.OperationKey, "sha256:65825c01f1310f9b47b630037840747fc75dfcbbd4bc5e3fed6b5d330c2efef3", publish, publishedDraft},
		{http.MethodPost, "/drafts", createDiscard.OperationKey, "sha256:566479da9c02286a43dec6623674c6bc27c9b4f0e4f7f5bb87508091d252f5fe", createDiscard, newDraft(discardedID, "open", createDiscard.Reason, 1, 1)},
		{http.MethodPost, "/drafts/" + discardedID + "/discard", discard.OperationKey, "sha256:85985d48f144c5f71a3742e3e9c4ea6baa9ee66d972aaea33cabb9f8629d2876", discard, newDraft(discardedID, "discarded", discard.Reason, 2, 1)},
	}
	record := topiccontract.Record{ID: topicID, Kind: topiccontract.Topic, Definition: create.Edits[0].Definition}
	for _, receipt := range receipts {
		prepared := testPublication(receipt.operationKey, receipt.result.BaseRevision, topiccontract.Change{Record: record})
		seedHistoricalDraftRevision(t, f, legacyManagerID, receipt.operationKey, receipt.hash, storedManagementDraft{Draft: receipt.result, Prepared: prepared})
	}
	publishedBody, err := json.Marshal(published)
	require.NoError(t, err)
	seedHistoricalPublication(t, f, historicalPublicationFixture{id: targetID, key: publish.OperationKey, hash: receipts[2].hash, origin: "manager", actor: legacyManagerID, reason: publish.Reason, result: publishedBody}, record)
	rolledBody, err := json.Marshal(rolledBack)
	require.NoError(t, err)
	record.Retired = true
	seedHistoricalPublication(t, f, historicalPublicationFixture{
		id: rolledBack.ID, key: "legacy-rollback", hash: "sha256:0be6e137320fc4b9dcb9c86627ae2c5830929e92ac5c448a3455906086ebfd0e",
		origin: "rollback", actor: legacyManagerID, reason: "Rolled back publication", rollbackOf: targetID, result: rolledBody,
	}, record)
	return receipts, published, rolledBack
}

func TestOntologyManagementHTTPPersistedWorkflow(t *testing.T) {
	f := newHistoricalOntologyFixture(t)
	migrator, err := storage.NewLegacyMigrator(f.admin)
	require.NoError(t, err)
	require.NoError(t, migrator.RunUpThroughEvidenceOnly(t.Context()))
	repository := access.NewCredentialRepository(f.app, f.rls, nil)
	keys := make([]string, 3)
	for index := range keys {
		key, err := crypto.GenerateRawKey()
		require.NoError(t, err)
		hash, err := crypto.HashKey(key)
		require.NoError(t, err)
		credential := &domain.Credential{ID: uuid.New(), TeamID: uuid.MustParse(f.team), Name: "http-manager-" + uuid.NewString(), Role: "manager", Scopes: []string{"read", "write"}, KeyHash: hash, KeyPrefix: crypto.GetKeyPrefix(key), KeySuffix: crypto.GetKeySuffix(key)}
		if index == 0 {
			credential.ID = uuid.MustParse(legacyManagerID)
		}
		if index == 2 {
			credential.Scopes = []string{"read"}
		}
		require.NoError(t, testfixture.CreateLegacyCredential(context.Background(), f.app, f.rls, credential))
		keys[index] = key
	}
	receipts, published, rolledBack := seedLegacyManagement(t, f)
	require.NoError(t, migrator.RunUp(t.Context()))
	evidence := f.evidence(t, 0, "Atlas uses PostgreSQL.")
	before := f.canonicalSnapshot(t)
	service := managementService(f)
	router := echo.New()
	router.HTTPErrorHandler = httperr.ErrorHandler
	densehttp.RegisterUserPortal(router, densehttp.UserPortalDeps{
		TopicManagement: service, CredentialRepo: repository,
		CredentialVerifier: crypto.NewArgon2Verifier(0), CredentialLookupPrefixes: crypto.GetLookupPrefixes,
		RateLimitSvc: accessservice.NewRateLimitService(inmem.NewInMemoryRateLimitStore()),
		Config:       &config.Config{RateLimitPerMinute: 100},
	})
	request := func(owner int, method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		encoded := []byte{}
		if body != nil {
			var err error
			encoded, err = json.Marshal(body)
			require.NoError(t, err)
		}
		req := httptest.NewRequest(method, "/ui/api/topics"+path, strings.NewReader(string(encoded)))
		req.Header.Set(echo.HeaderAuthorization, "Bearer "+keys[owner])
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set("X-Dense-Mem-Team-ID", uuid.NewString())
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	decode := func(rec *httptest.ResponseRecorder, target any) {
		t.Helper()
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Equal(t, "no-store", rec.Header().Get(echo.HeaderCacheControl))
		var envelope struct{ Data json.RawMessage }
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &envelope))
		require.NoError(t, json.Unmarshal(envelope.Data, target))
	}
	var status topiccontract.TeamTopicStatus
	decode(request(0, http.MethodGet, "/status", nil), &status)
	require.Equal(t, rolledBack.Revision, status.Revision)
	var sources topiccontract.ManagementSourcePage
	decode(request(0, http.MethodGet, "/sources?q="+evidence.Evidence[0].FragmentID, nil), &sources)
	require.Len(t, sources.Sources, 1)
	require.Equal(t, evidence.Evidence[0].FragmentID, sources.Sources[0].ID)
	edit := topiccontract.ManagementEdit{Action: "define", Kind: topiccontract.Topic, Definition: &topiccontract.Definition{Key: "http-storage", Label: "Storage", Description: "Durable storage"}}
	input := topiccontract.SaveEditsInput{OperationKey: uuid.NewString(), Reason: "Create current Topic", Edits: []topiccontract.ManagementEdit{edit}}
	var publication topiccontract.PublicationResult
	decode(request(0, http.MethodPost, "/edits", input), &publication)
	require.Len(t, publication.Records, 1)
	var replay topiccontract.PublicationResult
	decode(request(0, http.MethodPost, "/edits", input), &replay)
	require.Equal(t, publication.ID, replay.ID)
	require.True(t, replay.Existing)
	var record topiccontract.RecordView
	path := "/records/" + publication.Records[0].ID
	decode(request(1, http.MethodGet, path, nil), &record)
	require.Equal(t, "http-storage", record.Definition.Key)
	edit.RecordID, edit.ExpectedVersion = record.ID, record.EditVersion
	edit.Definition.Description = "Updated storage"
	update := topiccontract.SaveEditsInput{OperationKey: uuid.NewString(), Reason: "Update current Topic", Edits: []topiccontract.ManagementEdit{edit}}
	decode(request(0, http.MethodPost, "/edits", update), &publication)
	update.OperationKey = uuid.NewString()
	require.Equal(t, http.StatusConflict, request(0, http.MethodPost, "/edits", update).Code)
	decode(request(0, http.MethodGet, path+"?version=1", nil), &record)
	require.Equal(t, "Durable storage", record.Definition.Description)

	draftPath := "/drafts/" + receipts[0].result.ID
	readHistory := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		rec := request(0, http.MethodGet, path, nil)
		require.Equal(t, f.team, rec.Header().Get("X-Dense-Mem-Team-ID"))
		return rec
	}
	var drafts topiccontract.DraftPage
	decode(readHistory("/drafts?limit=1"), &drafts)
	require.Len(t, drafts.Drafts, 1)
	var draft topiccontract.ManagementDraft
	decode(readHistory(draftPath), &draft)
	require.Equal(t, receipts[2].result, draft)
	for _, receipt := range receipts {
		var replayed topiccontract.ManagementDraft
		decode(request(0, receipt.method, receipt.path, receipt.request), &replayed)
		require.Equal(t, receipt.result, replayed)
		require.Equal(t, http.StatusGone, request(1, receipt.method, receipt.path, receipt.request).Code)
		require.Equal(t, http.StatusForbidden, request(2, receipt.method, receipt.path, receipt.request).Code)
	}
	denied := request(1, http.MethodGet, draftPath, nil)
	require.Equal(t, http.StatusNotFound, denied.Code)
	require.Empty(t, denied.Header().Get("X-Dense-Mem-Team-ID"))
	require.Equal(t, http.StatusGone, request(0, http.MethodPost, draftPath+"/preview", map[string]int64{"expected_version": draft.Version}).Code)
	legacy := legacyManagementCreate()
	legacy.Reason = "Changed legacy content"
	require.Equal(t, http.StatusConflict, request(0, http.MethodPost, "/drafts", legacy).Code)
	legacy.OperationKey = uuid.NewString()
	require.Equal(t, http.StatusGone, request(0, http.MethodPost, "/drafts", legacy).Code)
	require.Equal(t, http.StatusGone, request(0, http.MethodPost, draftPath+"/publish", topiccontract.DraftCommand{
		OperationKey: "new-publish", ExpectedVersion: draft.Version, ExpectedRevision: draft.BaseRevision, Reason: "New publish",
	}).Code)
	rollbackPath := "/publications/" + published.ID + "/rollback"
	command := map[string]any{"operation_key": "legacy-rollback", "expected_revision": published.Revision, "reason": "Rolled back publication"}
	decode(request(0, http.MethodPost, rollbackPath, command), &replay)
	rolledBack.Existing = true
	require.Equal(t, rolledBack, replay)
	require.Equal(t, http.StatusConflict, request(1, http.MethodPost, rollbackPath, command).Code)
	require.Equal(t, http.StatusForbidden, request(2, http.MethodPost, rollbackPath, command).Code)
	command["reason"] = "Changed rollback content"
	require.Equal(t, http.StatusConflict, request(0, http.MethodPost, rollbackPath, command).Code)
	command["operation_key"] = "new-rollback"
	require.Equal(t, http.StatusGone, request(0, http.MethodPost, rollbackPath, command).Code)
	var page topiccontract.ManagementPublicationPage
	decode(readHistory("/publications?limit=1"), &page)
	require.Len(t, page.Publications, 1)
	var history topiccontract.ManagementPublication
	decode(readHistory("/publications/"+rolledBack.ID), &history)
	require.Equal(t, published.ID, history.RollbackOf)
	require.Len(t, history.RecordsView, 1)
	require.True(t, history.RecordsView[0].Retired)
	var revisions, publications, audits int64
	require.NoError(t, f.admin.Raw(`SELECT
		(SELECT count(*) FROM topic_draft_revisions WHERE team_id=?::uuid),
		(SELECT count(*) FROM topic_publications WHERE team_id=?::uuid),
		(SELECT count(*) FROM audit_log WHERE team_id=?::uuid AND operation IN ('TOPIC_PUBLISH','TOPIC_DRAFT_SAVE','TOPIC_DRAFT_DISCARD','TOPIC_ROLLBACK'))`,
		f.team, f.team, f.team).Row().Scan(&revisions, &publications, &audits))
	require.EqualValues(t, len(receipts), revisions)
	require.EqualValues(t, publication.Revision, publications)
	require.EqualValues(t, 2, audits)
	require.Equal(t, before, f.canonicalSnapshot(t))

}

func TestOntologyManagementDraftIsolationReplayAndRLS(t *testing.T) {
	f := newHistoricalOntologyFixture(t)
	migrator, err := storage.NewLegacyMigrator(f.admin)
	require.NoError(t, err)
	require.NoError(t, migrator.RunUpThroughEvidenceOnly(t.Context()))
	managementOwnerC(t, f)
	service := managementService(f)
	ctx := f.actor(0, "manager")
	before := f.canonicalSnapshot(t)
	input := legacyManagementCreate()
	draft := topiccontract.ManagementDraft{ID: uuid.NewString(), Version: 1, State: "open", Reason: input.Reason, Edits: input.Edits, UpdatedAt: time.Now().UTC().Truncate(time.Microsecond)}
	seedHistoricalDraftRevision(t, f, f.owners[0], input.OperationKey, legacyManagementCreateHash, storedManagementDraft{Draft: draft, Prepared: testPublication(input.OperationKey, 0)})
	require.NoError(t, migrator.RunUp(t.Context()))
	page, err := service.Drafts(ctx, "", 50)
	require.NoError(t, err)
	require.Equal(t, []topiccontract.ManagementDraft{draft}, page.Drafts)
	other, err := service.Drafts(f.actor(1, "manager"), "", 50)
	require.NoError(t, err)
	require.Empty(t, other.Drafts)
	stored, err := managementService(f).Draft(ctx, draft.ID)
	require.NoError(t, err)
	require.Equal(t, draft, stored)
	replayed, err := service.ReplayDraft(ctx, "", "save", input.OperationKey, input)
	require.NoError(t, err)
	require.Equal(t, draft, replayed)
	changed := input
	changed.Reason = "Changed retry"
	_, err = service.ReplayDraft(ctx, "", "save", changed.OperationKey, changed)
	require.ErrorIs(t, err, topiccontract.ErrConflict)
	_, err = service.Draft(f.actor(1, "manager"), draft.ID)
	require.ErrorIs(t, err, topiccontract.ErrNotFound)
	_, err = service.Draft(f.actor(2, "member"), draft.ID)
	require.ErrorIs(t, err, topiccontract.ErrUnauthorized)
	actor, _ := requestctx.ActorFromContext(ctx)
	actor.Grants = []string{"read"}
	readOnly := requestctx.WithActor(context.Background(), actor)
	_, err = service.Draft(readOnly, draft.ID)
	require.NoError(t, err)
	_, err = service.ReplayDraft(readOnly, "", "save", input.OperationKey, input)
	require.ErrorIs(t, err, topiccontract.ErrUnauthorized)
	foreign := maintenanceOtherTeam(t, f)
	_, err = service.Draft(foreign.actor(0, "manager"), draft.ID)
	require.ErrorIs(t, err, topiccontract.ErrNotFound)
	var count, forced int
	require.NoError(t, f.rls.WithTeamProfileReadOnlyRepeatableTx(ctx, f.app, f.team, f.owners[1], func(tx *gorm.DB) error { return tx.Raw(`SELECT count(*) FROM topic_draft_heads`).Row().Scan(&count) }))
	require.Zero(t, count)
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM pg_class WHERE relname IN ('topic_draft_heads','topic_draft_revisions') AND relforcerowsecurity AND relrowsecurity`).Row().Scan(&forced))
	require.Equal(t, 2, forced)
	require.Error(t, f.admin.Exec(`UPDATE topic_draft_revisions SET version=version+1`).Error)
	require.ErrorIs(t, service.RetiredPreview(ctx), topiccontract.ErrLegacyMutation)
	require.Equal(t, before, f.canonicalSnapshot(t))
}

func TestOntologyManagementAuditFailureIsAtomic(t *testing.T) {
	f := newOntologyFixture(t)
	service := managementService(f)
	ctx := f.actor(0, "manager")
	input := managementEdits(topiccontract.ManagementEdit{Action: "define", Kind: topiccontract.Topic, Definition: &topiccontract.Definition{Key: "atomic", Label: "Atomic", Description: "Audit atomicity"}})
	before := f.canonicalSnapshot(t)
	require.NoError(t, f.admin.Exec(`CREATE FUNCTION reject_management_publication_audit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF NEW.operation='TOPIC_PUBLISH' THEN RAISE EXCEPTION 'fixture audit rejection'; END IF; RETURN NEW; END $$;
 CREATE TRIGGER reject_management_publication_audit BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION reject_management_publication_audit()`).Error)
	_, err := service.SaveEdits(ctx, input)
	require.ErrorIs(t, err, topiccontract.ErrAuditUnavailable)
	page, err := service.Publications(ctx, 0, 20)
	require.NoError(t, err)
	require.Empty(t, page.Publications)
	require.NoError(t, f.admin.Exec(`DROP TRIGGER reject_management_publication_audit ON audit_log`).Error)
	published, err := service.SaveEdits(ctx, input)
	require.NoError(t, err)
	replayed, err := service.SaveEdits(ctx, input)
	require.NoError(t, err)
	require.True(t, replayed.Existing)
	require.Equal(t, published.ID, replayed.ID)
	var count int
	require.NoError(t, f.admin.Raw(`SELECT count(*) FROM audit_log WHERE team_id=?::uuid AND operation='TOPIC_PUBLISH'`, f.team).Row().Scan(&count))
	require.Equal(t, 1, count)
	require.Equal(t, before, f.canonicalSnapshot(t))
}

func TestOntologyManagementCompetingDraftsAndPublications(t *testing.T) {
	f := newOntologyFixture(t)
	service := managementService(f)
	ctx := f.actor(0, "manager")
	definition := &topiccontract.Definition{Key: "races", Label: "Races"}
	input := managementEdits(topiccontract.ManagementEdit{Action: "define", Kind: topiccontract.Topic, Definition: definition})
	var group sync.WaitGroup
	publications := make([]topiccontract.PublicationResult, 2)
	errs := make([]error, 2)
	for i := range 2 {
		group.Add(1)
		go func(index int) { defer group.Done(); publications[index], errs[index] = service.SaveEdits(ctx, input) }(i)
	}
	group.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, publications[0].ID, publications[1].ID)
	require.NotEqual(t, publications[0].Existing, publications[1].Existing)
	target := publications[0].Records[0]
	for i := range 2 {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			edited := *definition
			edited.Description = []string{"First edit", "Second edit"}[index]
			_, errs[index] = service.SaveEdits(f.actor(index, "manager"), managementEdits(topiccontract.ManagementEdit{
				Action: "define", Kind: topiccontract.Topic, RecordID: target.ID, ExpectedVersion: target.Version, Definition: &edited,
			}))
		}(i)
	}
	group.Wait()
	if errs[0] == nil {
		require.ErrorIs(t, errs[1], topiccontract.ErrConflict)
	} else {
		require.ErrorIs(t, errs[0], topiccontract.ErrConflict)
		require.NoError(t, errs[1])
	}
	page, err := service.Publications(ctx, 0, 20)
	require.NoError(t, err)
	require.Len(t, page.Publications, 2)
}

func TestOntologyManagementPrivateForeignAndStaleSources(t *testing.T) {
	f := newOntologyFixture(t)
	service := managementService(f)
	ctx := f.actor(0, "manager")
	private := &domain.Credential{ID: uuid.New(), TeamID: uuid.MustParse(f.team), Name: "private", KeyHash: "synthetic-private", KeyPrefix: strings.ReplaceAll(uuid.NewString(), "-", "")[:24], KeySuffix: "privat", Scopes: []string{"read", "write"}}
	require.NoError(t, access.NewCredentialRepository(f.admin, f.rls, nil).CreateCredential(context.Background(), private))
	privateContext := requestctx.WithAllowedSpaces(context.Background(), []domain.MemorySpaceAccess{{ID: private.MemorySpaceID, Kind: domain.MemorySpacePrivate, Generation: private.MemorySpaceGeneration}})
	privateEvidence, err := f.knowledge.CreateIngestForTest(privateContext, knowledge.CreateIngestInput{TeamID: f.team, OwnerProfileID: private.ID.String(), SpaceID: private.MemorySpaceID.String(), SpaceGeneration: private.MemorySpaceGeneration, Evidence: []knowledge.EvidenceInput{{Content: "Private canary"}}})
	require.NoError(t, err)
	foreign := maintenanceOtherTeam(t, f)
	foreignEvidence := foreign.evidence(t, 0, "Foreign canary")
	shared := f.evidence(t, 1, "Atlas uses PostgreSQL.")
	handle := topiccontract.SourceHandle{Kind: topiccontract.EvidenceSource, ID: shared.Evidence[0].FragmentID, Version: 1}
	topic := testTopic("storage")
	_, err = f.store.PublishAutomatic(context.Background(), f.team, testPublication("seed", 0, topiccontract.Change{Record: topic}))
	require.NoError(t, err)
	for _, id := range []string{privateEvidence.Evidence[0].FragmentID, foreignEvidence.Evidence[0].FragmentID} {
		source := topiccontract.SourceHandle{Kind: topiccontract.EvidenceSource, ID: id, Version: 1}
		_, err = service.SaveEdits(ctx, managementEdits(topiccontract.ManagementEdit{Action: "classify", Source: &source, DefinitionID: topic.ID}))
		require.ErrorIs(t, err, topiccontract.ErrInvalid)
		page, err := service.Sources(ctx, topiccontract.EvidenceSource, "", id, 50)
		require.NoError(t, err)
		require.Empty(t, page.Sources)
	}
	_, err = service.SaveEdits(ctx, managementEdits(topiccontract.ManagementEdit{Action: "classify", Source: &handle, DefinitionID: topic.ID}))
	require.ErrorIs(t, err, topiccontract.ErrInvalid)
	visible, err := service.Sources(ctx, topiccontract.EvidenceSource, "", handle.ID, 50)
	require.NoError(t, err)
	require.Len(t, visible.Sources, 1)
	_, err = f.knowledge.RetractEvidence(f.actor(1, "member"), knowledge.RetractEvidenceInput{TeamID: f.team, OwnerProfileID: f.owners[1], EvidenceIDs: []string{handle.ID}, IdempotencyKey: uuid.NewString(), RequestHash: testHash("retract"), Reason: "Source retired"})
	require.NoError(t, err)
	visible, err = service.Sources(ctx, topiccontract.EvidenceSource, "", handle.ID, 50)
	require.NoError(t, err)
	require.Empty(t, visible.Sources)

}
