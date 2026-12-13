package transfer

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func transferReviewFixture(t *testing.T) (Actor, Review, Confirmation, time.Time) {
	t.Helper()
	source, err := GenerateIdentity()
	require.NoError(t, err)
	destination, err := GenerateIdentity()
	require.NoError(t, err)
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	actor := Actor{Reference: "local-session-reference", Class: "token_session", AuthorityVersion: strings.Repeat("1", 64)}
	review := Review{ID: uuid.New(), PairingID: uuid.New(), Choice: "authorized-choice", Actor: actor, Source: source.Public, Destination: destination.Public,
		Inventory:       Inventory{TeamID: uuid.New(), TeamName: "Engineering", Schema: "schema-one", Fingerprint: Digest([]byte("inventory")), Rows: 1, Bytes: 20},
		DestinationName: "Engineering moved", DestinationFingerprint: Digest([]byte("destination")), Findings: []Finding{{Code: "provider_setup", Level: "warning"}}, Status: "needs_acknowledgement", ExpiresAt: now.Add(PreviewTTL)}
	review.ScopeFingerprint, err = ScopeFingerprint(review)
	require.NoError(t, err)
	review.Version, err = ReviewVersion(review)
	require.NoError(t, err)
	confirmation := Confirmation{ReviewID: review.ID, Version: review.Version, OperationID: uuid.New(), CompatibilityAccepted: true, ScopeAccepted: true, Warnings: []string{"provider_setup"}}
	return actor, review, confirmation, now
}

func TestTeamTransferConfirmationRequiresExactCurrentScope(t *testing.T) {
	actor, review, confirmation, now := transferReviewFixture(t)
	require.NoError(t, ValidateConfirmation(actor, review, confirmation, now))
	tests := []struct {
		name   string
		change func(*Actor, *Review, *Confirmation)
		want   error
	}{
		{"missing compatibility acceptance", func(_ *Actor, _ *Review, c *Confirmation) { c.CompatibilityAccepted = false }, ErrDenied},
		{"missing scope acceptance", func(_ *Actor, _ *Review, c *Confirmation) { c.ScopeAccepted = false }, ErrDenied},
		{"missing warning acknowledgement", func(_ *Actor, _ *Review, c *Confirmation) { c.Warnings = nil }, ErrDenied},
		{"duplicate acknowledgement", func(_ *Actor, _ *Review, c *Confirmation) { c.Warnings = []string{"provider_setup", "provider_setup"} }, ErrDenied},
		{"unknown acknowledgement", func(_ *Actor, _ *Review, c *Confirmation) { c.Warnings = []string{"another_warning"} }, ErrDenied},
		{"different session", func(a *Actor, _ *Review, _ *Confirmation) { a.Reference = "another-session" }, ErrDenied},
		{"changed authority", func(a *Actor, _ *Review, _ *Confirmation) { a.AuthorityVersion = strings.Repeat("2", 64) }, ErrDenied},
		{"changed team", func(_ *Actor, r *Review, _ *Confirmation) { r.Inventory.TeamID = uuid.New() }, ErrStale},
		{"changed name", func(_ *Actor, r *Review, _ *Confirmation) { r.DestinationName = "Different name" }, ErrStale},
		{"changed inventory with equal counts", func(_ *Actor, r *Review, _ *Confirmation) { r.Inventory.Fingerprint = Digest([]byte("revoked key")) }, ErrStale},
		{"blank selection", func(_ *Actor, r *Review, _ *Confirmation) { r.Choice = "" }, ErrStale},
		{"missing review version", func(_ *Actor, _ *Review, c *Confirmation) { c.Version = "" }, ErrStale},
		{"another review", func(_ *Actor, _ *Review, c *Confirmation) { c.ReviewID = uuid.New() }, ErrStale},
		{"missing operation identity", func(_ *Actor, _ *Review, c *Confirmation) { c.OperationID = uuid.Nil }, ErrDenied},
		{"expired review", func(_ *Actor, r *Review, _ *Confirmation) { r.ExpiresAt = now }, ErrStale},
		{"blocked review", func(_ *Actor, r *Review, _ *Confirmation) { r.Status = "blocked" }, ErrBlocked},
		{"unreported blocker", func(_ *Actor, r *Review, _ *Confirmation) {
			r.Findings = append(r.Findings, Finding{Code: "identifier_conflict", Level: "blocked"})
		}, ErrBlocked},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			a, r, c := actor, review, confirmation
			r.Findings = append([]Finding(nil), review.Findings...)
			c.Warnings = append([]string(nil), confirmation.Warnings...)
			test.change(&a, &r, &c)
			require.ErrorIs(t, ValidateConfirmation(a, r, c, now), test.want)
		})
	}
}

func TestTeamTransferReviewHashSurvivesJSONRoundTrip(t *testing.T) {
	_, review, _, _ := transferReviewFixture(t)
	raw, err := json.Marshal(review)
	require.NoError(t, err)
	var decoded Review
	require.NoError(t, json.Unmarshal(raw, &decoded))
	version, err := ReviewVersion(decoded)
	require.NoError(t, err)
	require.Equal(t, review.Version, version)
	peer := PeerJob(Job{Actor: review.Actor, Review: review})
	require.Empty(t, peer.Actor.Reference)
	require.Empty(t, peer.Review.Actor.AuthorityVersion)
	scope, err := ScopeFingerprint(peer.Review)
	require.NoError(t, err)
	require.Equal(t, review.ScopeFingerprint, scope)
}

func TestTeamTransferPeerCheckpointSurvivesWaitsAndRetries(t *testing.T) {
	claim := Job{Phase: Downloading, VerifiedParts: 2}
	checkpoint := claim
	checkpoint.PeerStepCompleted = true
	require.True(t, ApplyAttemptOutcome(checkpoint, claim, "", false).PeerStepCompleted)
	claim = checkpoint
	require.True(t, ApplyAttemptOutcome(checkpoint, claim, "connection_failed", true).PeerStepCompleted)
	require.False(t, ApplyAttemptOutcome(checkpoint, claim, "", false).PeerStepCompleted)
	checkpoint.VerifiedParts++
	require.False(t, ApplyAttemptOutcome(checkpoint, claim, "", false).PeerStepCompleted)
	checkpoint.Phase = Validating
	require.False(t, ApplyAttemptOutcome(checkpoint, claim, "worker_stopped", true).PeerStepCompleted)
	require.False(t, PeerJob(claim).PeerStepCompleted)
}

func TestTeamTransferSourceResumeKeepsDestinationPhaseRestrictions(t *testing.T) {
	require.True(t, ResumablePhase("source", Snapshotting))
	require.False(t, ResumablePhase("destination", Snapshotting))
	require.False(t, ResumablePhase("source", Downloading))
	require.False(t, ResumablePhase("source", Released))
	require.False(t, ResumablePhase("unknown", Snapshotting))
	require.True(t, ResumablePhase("destination", Downloading))
	require.True(t, ResumablePhase("destination", Released))
}

func TestTeamTransferPeerFailureKindsKeepPolicyAndInfrastructureSeparate(t *testing.T) {
	for _, err := range []error{ErrDenied, ErrInvalid, ErrStale, ErrBlocked, ErrConflict, ErrIntegrity, ErrNotFound, ErrLeaseLost, ErrProviderOutcomeUnknown} {
		require.True(t, IsPolicyError(err), "%v", err)
	}
	for _, err := range []error{ErrStorageUnavailable, ErrPeerUnavailable, context.DeadlineExceeded, context.Canceled} {
		require.False(t, IsPolicyError(err), "%v", err)
	}
}

func TestTeamTransferSourceAddressPolicy(t *testing.T) {
	for _, raw := range []string{"https://source.example.test", "https://source.example.test/lab", "https://source.example.test:443/lab"} {
		normalized, err := SourceBase(raw)
		require.NoError(t, err)
		require.Equal(t, raw, normalized)
	}
	for _, raw := range []string{"", "http://source.example.test", "https://127.0.0.1", "https://[::1]", "https://localhost", "https://source.example.test:8443", "https://user:password@source.example.test", "https://source.example.test?secret=x", "https://source.example.test#fragment", "https://source.example.test/a/../b", "https://source.example.test/a%2fb", "https://source.example.test./lab", " https://source.example.test"} {
		_, err := SourceBase(raw)
		require.ErrorIs(t, err, ErrInvalid)
	}
}

func TestTeamTransferPartIntegrity(t *testing.T) {
	_, review, _, _ := transferReviewFixture(t)
	data := []byte("an exact fragment\n")
	snapshot := uuid.New()
	part := Part{SnapshotID: snapshot, Ordinal: 0, Data: data, Spans: []PartSpan{{Section: 0, CopyID: Digest([]byte("record")), SpaceID: uuid.New(), Generation: 1, Bytes: len(data), RowBytes: int64(len(data))}}}
	part.Digest = PartDigest(part)
	manifest := Manifest{SnapshotID: snapshot, TeamID: review.Inventory.TeamID, ReviewVersion: review.Version, Fingerprint: review.Inventory.Fingerprint, Schema: review.Inventory.Schema, Rows: review.Inventory.Rows, Bytes: int64(len(data)), Parts: []PartDescriptor{{Ordinal: 0, Bytes: len(data), Digest: part.Digest}}}
	require.NoError(t, ValidateManifest(manifest, review))
	for _, change := range []func(*Manifest){
		func(m *Manifest) { m.Parts = nil },
		func(m *Manifest) { m.Parts[0].Ordinal++ },
		func(m *Manifest) { m.Bytes++ },
	} {
		invalid := manifest
		invalid.Parts = append([]PartDescriptor(nil), manifest.Parts...)
		change(&invalid)
		require.ErrorIs(t, ValidateManifest(invalid, review), ErrIntegrity)
		_, err := ReceiptFor(Job{Review: review, Manifest: &invalid}, "prepared", "release")
		require.ErrorIs(t, err, ErrIntegrity)
	}
	require.NoError(t, ValidatePart(manifest, part, 0))
	wrong := part
	wrong.Data = []byte("an altered fragment\n")
	require.ErrorIs(t, ValidatePart(manifest, wrong, 0), ErrIntegrity)
	wrong = part
	wrong.SnapshotID = uuid.New()
	require.ErrorIs(t, ValidatePart(manifest, wrong, 0), ErrIntegrity)
	require.ErrorIs(t, ValidatePart(manifest, part, 1), ErrIntegrity)
	wrong = part
	wrong.Spans = append([]PartSpan(nil), part.Spans...)
	wrong.Spans[0].SpaceID = uuid.New()
	require.ErrorIs(t, ValidatePart(manifest, wrong, 0), ErrIntegrity)
	wrong = part
	wrong.Spans = append([]PartSpan(nil), part.Spans...)
	wrong.Spans[0].RowOffset = 1
	wrong.Digest = PartDigest(wrong)
	badManifest := manifest
	badManifest.Parts = append([]PartDescriptor(nil), manifest.Parts...)
	badManifest.Parts[0].Digest = wrong.Digest
	require.ErrorIs(t, ValidatePart(badManifest, wrong, 0), ErrIntegrity)
	manifest.Bytes++
	require.ErrorIs(t, ValidateManifest(manifest, review), ErrIntegrity)
}

func TestTeamTransferPartSpanContinuity(t *testing.T) {
	copyID := Digest([]byte("one stable row"))
	space := uuid.New()
	part := Part{SnapshotID: uuid.New(), Data: []byte("abcdefgh"), Spans: []PartSpan{{Section: 1, CopyID: copyID, SpaceID: space, Generation: 2, Bytes: 4, RowBytes: 8}, {Section: 1, CopyID: copyID, SpaceID: space, Generation: 2, Offset: 4, Bytes: 4, RowOffset: 4, RowBytes: 8}}}
	validate := func(value Part) error {
		value.Digest = PartDigest(value)
		return ValidatePart(Manifest{SnapshotID: value.SnapshotID, Parts: []PartDescriptor{{Bytes: len(value.Data), Digest: value.Digest}}}, value, 0)
	}
	require.NoError(t, validate(part))
	cases := []struct {
		name   string
		change func(*Part)
	}{
		{"missing spans", func(value *Part) { value.Spans = nil }},
		{"unaccounted tail", func(value *Part) { value.Spans = value.Spans[:1] }},
		{"repeated row bytes", func(value *Part) { value.Spans[1].RowOffset = 0 }},
		{"changed scope", func(value *Part) { value.Spans[1].SpaceID = uuid.New() }},
		{"changed private owner", func(value *Part) { value.Spans[1].OwnerMembershipID = uuid.New() }},
		{"changed generation", func(value *Part) { value.Spans[1].Generation++ }},
		{"changed section", func(value *Part) { value.Spans[1].Section++ }},
		{"changed framed size", func(value *Part) { value.Spans[1].RowBytes++ }},
		{"new row begins at a middle offset", func(value *Part) { value.Spans[1].CopyID = Digest([]byte("another row")) }},
		{"new row before previous row is complete", func(value *Part) { value.Spans[1].CopyID = Digest([]byte("another row")); value.Spans[1].RowOffset = 0 }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			value := part
			value.Spans = append([]PartSpan(nil), part.Spans...)
			test.change(&value)
			require.ErrorIs(t, validate(value), ErrIntegrity)
		})
	}
}

func TestTeamTransferRetryDelayBounds(t *testing.T) {
	require.Equal(t, time.Second, retryDelay(0))
	require.LessOrEqual(t, retryDelay(1000), time.Minute)
	for attempt := 1; attempt <= MaxRetries; attempt++ {
		for range 20 {
			delay := retryDelay(attempt)
			require.GreaterOrEqual(t, delay, 500*time.Millisecond)
			require.LessOrEqual(t, delay, time.Minute)
		}
	}
}

func TestTeamTransferStagingEstimateIncludesIndependentEncryptionAndRebuild(t *testing.T) {
	inventory := Inventory{Bytes: 1024, Rows: 10, Search: SearchImpact{PrivateDocuments: 2, SharedDocuments: 3, TopicDocuments: 1, InputBytes: 12000}}
	snapshot, err := EstimatedStagingBytes(inventory, SearchContract{}, false)
	require.NoError(t, err)
	require.Greater(t, snapshot, inventory.Bytes)
	rebuild, err := EstimatedStagingBytes(inventory, SearchContract{Dimensions: 1536}, true)
	require.NoError(t, err)
	require.Greater(t, rebuild, snapshot+inventory.Search.InputBytes)
	inventory.Search.PrivateDocuments = MaxTeamRows
	_, err = EstimatedStagingBytes(inventory, SearchContract{Dimensions: 1536}, true)
	require.ErrorIs(t, err, ErrIntegrity)
}

func TestTeamTransferTeamVolumeLimits(t *testing.T) {
	for _, test := range []struct {
		name        string
		rows, bytes int64
		allowed     bool
	}{
		{"exact row limit", MaxTeamRows, 1, true},
		{"row overflow", MaxTeamRows + 1, 1, false},
		{"exact byte limit", 1, MaxTeamBytes, true},
		{"byte overflow", 1, MaxTeamBytes + 1, false},
		{"both exact limits", MaxTeamRows, MaxTeamBytes, true},
		{"negative rows", -1, 1, false},
		{"negative bytes", 1, -1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := EstimatedStagingBytes(Inventory{Rows: test.rows, Bytes: test.bytes}, SearchContract{}, false)
			if test.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrIntegrity)
			}
		})
	}
}

func TestTeamTransferRetentionCompatibility(t *testing.T) {
	for _, test := range []struct {
		name                string
		source, destination int
		status, code        string
	}{
		{"unlimited on both", 0, 0, "compatible", ""},
		{"same finite period", 30, 30, "compatible", ""},
		{"shorter destination period", 30, 7, "blocked", "unsafe_retention"},
		{"finite destination for unlimited source", 0, 30, "blocked", "unsafe_retention"},
		{"longer destination period", 30, 60, "needs_acknowledgement", "retention_difference"},
		{"unlimited destination for finite source", 30, 0, "needs_acknowledgement", "retention_difference"},
	} {
		t.Run(test.name, func(t *testing.T) {
			findings := RetentionFindings(test.source, test.destination)
			require.Equal(t, test.status, ReviewStatus(findings))
			if test.code == "" {
				require.Empty(t, findings)
			} else {
				require.Len(t, findings, 1)
				require.Equal(t, test.code, findings[0].Code)
			}
		})
	}
}

func TestTeamTransferInventorySummaryIsBoundToItsFingerprint(t *testing.T) {
	inventory := Inventory{TeamID: uuid.New(), Rows: 1, Bytes: 20, Summary: []Counter{{Name: "evidence.private", Count: 1}}}
	fingerprint, err := InventoryFingerprint(inventory)
	require.NoError(t, err)
	inventory.Fingerprint = fingerprint
	same, err := InventoryFingerprint(inventory)
	require.NoError(t, err)
	require.Equal(t, fingerprint, same)
	inventory.Summary[0].Count = 0
	changed, err := InventoryFingerprint(inventory)
	require.NoError(t, err)
	require.NotEqual(t, fingerprint, changed)
}

func TestTeamTransferAbortReceiptBeforeManifestAndAfterSnapshot(t *testing.T) {
	_, review, _, _ := transferReviewFixture(t)
	job := Job{ID: uuid.New(), PairingID: review.PairingID, Review: review}
	receipt := ReadyReceipt{Protocol: Protocol, JobID: job.ID, SourceID: review.Source.ID, DestinationID: review.Destination.ID, TeamID: review.Inventory.TeamID, ReviewVersion: review.Version, Decision: "abort", SnapshotID: uuid.New()}
	require.NoError(t, ValidateAbortReceipt(job, receipt))
	job.Manifest = &Manifest{SnapshotID: receipt.SnapshotID}
	require.NoError(t, ValidateAbortReceipt(job, receipt))
	receipt.SnapshotID = uuid.New()
	require.ErrorIs(t, ValidateAbortReceipt(job, receipt), ErrIntegrity)
	receipt.SnapshotID = job.Manifest.SnapshotID
	receipt.TeamID = uuid.New()
	require.ErrorIs(t, ValidateAbortReceipt(job, receipt), ErrIntegrity)
}
