package evalharness

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
)

const PostgresImage = "pgvector/pgvector:0.8.2-pg18-trixie"
const bootableSeedVersion = 2

var seedImagePattern = regexp.MustCompile(`^ghcr\.io/markhuangai/dense-mem-eval-postgres@sha256:[0-9a-f]{64}$`)
var digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var releasePattern = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+(?:-rc\.[0-9]+)?$`)

type SeedMetadata struct {
	IntakeProof         bool    `json:"intake_proof,omitempty"`
	AISecurityReview    string  `json:"ai_security_review,omitempty"`
	Version             int     `json:"version"`
	Dataset             string  `json:"dataset"`
	RegistryHash        string  `json:"registry_sha256"`
	BaseRelease         string  `json:"base_release"`
	SourceRevision      string  `json:"source_revision"`
	Scope               Scope   `json:"scope"`
	CorpusRows          int     `json:"corpus_rows"`
	CanonicalHash       string  `json:"canonical_sha256"`
	SearchHash          string  `json:"search_sha256"`
	MappingHash         string  `json:"mapping_sha256"`
	DumpHash            string  `json:"dump_sha256"`
	DumpBytes           int64   `json:"dump_bytes"`
	SchemaVersion       int64   `json:"schema_version"`
	PostgresImage       string  `json:"postgres_image"`
	Model               string  `json:"model"`
	ContextWindowTokens int     `json:"context_window_tokens"`
	EmbeddingModel      string  `json:"embedding_model"`
	EmbeddingDimensions int     `json:"embedding_dimensions"`
	ImportWorkers       int     `json:"import_workers"`
	ElapsedMS           float64 `json:"elapsed_ms"`
}

func (s SeedMetadata) Validate(manifest Manifest, scope Scope, corpusRows int) error {
	version := 1
	if manifest.PostgresRuntimeImage() != PostgresImage {
		version = bootableSeedVersion
	}
	if s.Version != version {
		return errors.New("seed metadata format differs from the PostgreSQL runtime")
	}
	if s.IntakeProof != manifest.IntakeProof || s.Dataset != manifest.Dataset || s.RegistryHash != manifest.RegistryHash || s.CorpusRows != corpusRows || corpusRows < 1 || s.Scope != scope {
		return errors.New("seed dataset, source registry, denominator or authenticated scope differs")
	}
	if !digestPattern.MatchString(s.CanonicalHash) || !digestPattern.MatchString(s.SearchHash) || !digestPattern.MatchString(s.MappingHash) || !digestPattern.MatchString(s.DumpHash) || s.DumpBytes <= 0 || s.SchemaVersion <= 0 || !releasePattern.MatchString(s.BaseRelease) || !revisionPattern.MatchString(s.SourceRevision) {
		return errors.New("seed provenance or content digest is incomplete")
	}
	for _, id := range []string{s.Scope.TeamID, s.Scope.CredentialID, s.Scope.OwnerID, s.Scope.SpaceID} {
		parsed, err := uuid.Parse(id)
		if err != nil || parsed == uuid.Nil {
			return errors.New("seed identity is invalid")
		}
	}
	if s.Scope.Generation < 1 || s.PostgresImage != PostgresImage || s.EmbeddingModel != manifest.EmbeddingModel || s.EmbeddingDimensions != manifest.EmbeddingDimensions || !modelPattern.MatchString(s.Model) || strings.Contains(s.Model, "://") || s.ContextWindowTokens < 16384 {
		return errors.New("seed runtime or embedding contract is incompatible")
	}
	if s.AISecurityReview != "" && s.AISecurityReview != "skipped" || s.IntakeProof && s.AISecurityReview != "skipped" {
		return errors.New("seed AI security review provenance is invalid")
	}
	return validateImportWorkers(s.ImportWorkers)
}

func ReadSeed(dir string) (SeedMetadata, KnowledgeMapping, error) {
	var seed SeedMetadata
	var mapping KnowledgeMapping
	if err := readJSON(filepath.Join(dir, "seed.json"), &seed); err != nil {
		return seed, mapping, err
	}
	hash, err := FileHash(filepath.Join(dir, "mapping.json"))
	if err != nil {
		return seed, mapping, err
	}
	if !digestPattern.MatchString(seed.MappingHash) || hash != seed.MappingHash {
		return seed, mapping, errors.New("seed mapping digest differs")
	}
	switch seed.Version {
	case 1:
		dump := filepath.Join(dir, "database.dump")
		hash, err := FileHash(dump)
		if err != nil {
			return seed, mapping, err
		}
		if !digestPattern.MatchString(seed.DumpHash) || hash != seed.DumpHash {
			return seed, mapping, errors.New("seed dump digest differs")
		}
		info, err := os.Stat(dump)
		if err != nil {
			return seed, mapping, err
		}
		if info.Size() != seed.DumpBytes {
			return seed, mapping, errors.New("seed dump size differs")
		}
	case bootableSeedVersion:
	default:
		return seed, mapping, errors.New("unknown seed metadata version")
	}
	err = readJSON(filepath.Join(dir, "mapping.json"), &mapping)
	return seed, mapping, err
}

func VerifySeed(ctx context.Context, manifest Manifest, corpus []CorpusItem, client *HTTPClient, native *Native) (SeedMetadata, KnowledgeMapping, map[string]CanonicalEvidence, NativeObservation, error) {
	seed, mapping, canonical, observation, err := verifySeedContent(ctx, manifest, corpus, client, native)
	if err == nil && manifest.PreparedTopics != nil {
		err = native.verifyTopicProof(ctx, manifest, observation, false)
	} else if err == nil {
		err = verifySeedCondition(native, manifest, observation)
	}
	if err == nil && manifest.Phase == "retrieval" && manifest.Operation == "run" {
		err = native.bindRetrievalSeed(manifest, seed, corpus, mapping, canonical)
	}
	if err != nil {
		native.retrieval = nil
		_ = client.Capture.EmitTerminal(ctx, "seed_verification_failed", map[string]any{
			"dataset": manifest.Dataset, "seed_image": manifest.SeedImage, "scope": native.Scope,
			"expected_rows": len(corpus), "mapped_rows": len(mapping.BySourceDocID),
			"expected_registry_sha256": manifest.RegistryHash, "observed_registry_sha256": seed.RegistryHash,
			"expected_canonical_sha256": seed.CanonicalHash, "observed_canonical_sha256": observation.CanonicalHash,
			"ontology_enabled": observation.TopicMaintenance.Enabled, "ontology_paused": observation.TopicMaintenance.Paused,
			"organized": observation.TopicMaintenance.Counts.Organized, "attempts": len(observation.ProviderAttempts),
			"search": observation.Search, "error": client.Capture.ProtectError(err),
		})
	}
	return seed, mapping, canonical, observation, err
}

func verifySeedContent(ctx context.Context, manifest Manifest, corpus []CorpusItem, client *HTTPClient, native *Native) (SeedMetadata, KnowledgeMapping, map[string]CanonicalEvidence, NativeObservation, error) {
	var observation NativeObservation
	if err := native.ResolveScope(ctx); err != nil {
		return SeedMetadata{}, KnowledgeMapping{}, nil, observation, err
	}
	seed, mapping, err := ReadSeed(manifest.SeedDir)
	if err != nil {
		return seed, mapping, nil, observation, err
	}
	if err = seed.Validate(manifest, native.Scope, len(corpus)); err != nil {
		return seed, mapping, nil, observation, err
	}
	if _, err = client.ensureContract(ctx); err != nil {
		return seed, mapping, nil, observation, err
	}
	canonical, err := native.VerifyMappings(ctx, corpus, mapping)
	if err != nil {
		return seed, mapping, nil, observation, err
	}
	if seed.AISecurityReview == "skipped" {
		if err := native.verifySkippedAIReview(ctx, len(corpus)); err != nil {
			return seed, mapping, nil, observation, err
		}
	}
	observation, err = native.Snapshot(ctx)
	if err == nil && (observation.CanonicalHash != seed.CanonicalHash || observation.ForeignSources != 0 || observation.ForeignWork != 0) {
		err = errors.New("restored seed canonical data or scope differs")
	}
	if err == nil {
		var searchHash string
		searchHash, err = native.SearchFingerprint(ctx)
		if err == nil && searchHash != seed.SearchHash {
			err = errors.New("restored search state changed; rebuild the seed instead of repairing it during evaluation")
		}
	}
	return seed, mapping, canonical, observation, err
}

func verifySeedCondition(native *Native, manifest Manifest, observation NativeObservation) error {
	if observation.TopicMaintenance.Counts.Organized != 0 || len(observation.ProviderAttempts) != 0 {
		return errors.New("restored seed contains organized sources or topic maintenance attempts")
	}
	return NativeReady(observation, false, true, manifest, native.Scope.TeamID)
}

func Prepare(ctx context.Context, manifest Manifest, corpus []CorpusItem, client *HTTPClient, native *Native) (SeedMetadata, error) {
	started := time.Now()
	seed := SeedMetadata{Version: 1, Dataset: manifest.Dataset, RegistryHash: manifest.RegistryHash, BaseRelease: manifest.BaseRelease, SourceRevision: manifest.SourceRevision, CorpusRows: len(corpus), PostgresImage: PostgresImage, Model: manifest.Model, ContextWindowTokens: manifest.ContextWindowTokens, EmbeddingModel: manifest.EmbeddingModel, EmbeddingDimensions: manifest.EmbeddingDimensions, ImportWorkers: manifest.ImportWorkers, IntakeProof: manifest.IntakeProof}
	if manifest.SkipAISecurityReview {
		seed.AISecurityReview = "skipped"
	}
	work, cancel := context.WithDeadline(ctx, manifest.ModelDeadline)
	defer cancel()
	if err := native.ResolveScope(work); err != nil {
		return seed, err
	}
	if manifest.ResumeScope != nil && *manifest.ResumeScope != native.Scope {
		return seed, errors.New("checkpoint database scope differs from the pinned bootstrap")
	}
	before, err := native.Snapshot(work)
	if err != nil {
		return seed, err
	}
	if (before.EvidenceCount != 0 && manifest.ResumeScope == nil) || before.ForeignSources != 0 || before.TopicMaintenance.Enabled || !before.TopicMaintenance.Paused {
		return seed, errors.New("seed preparation requires an empty bootstrap with topic maintenance disabled and paused")
	}
	options := corpusImportOptions{native: native}
	if manifest.SeedBuildID != "" && !manifest.IntakeProof {
		options.rateLimit = &importRateLimit{cooldown: seedRateLimitCooldown}
	}
	if manifest.ResumeScope != nil {
		recovered, canonical, err := native.readSeedMappings(work, corpus, true)
		if err != nil {
			return seed, err
		}
		if len(canonical) != before.EvidenceCount {
			return seed, errors.New("checkpoint contains Evidence outside its recorded shared space")
		}
		if err = NativeReady(before, false, true, manifest, native.Scope.TeamID); err != nil {
			return seed, err
		}
		if seed.AISecurityReview == "skipped" {
			if err := native.verifySkippedAIReview(work, len(recovered.Partitions)); err != nil {
				return seed, err
			}
		}
		options.recovered = recovered
	}
	mapping, err := client.importCorpusWithOutcomes(work, corpus, manifest.ImportWorkers, options)
	if err != nil {
		return seed, err
	}
	if _, err = native.VerifyMappings(work, corpus, mapping); err != nil {
		return seed, err
	}
	if seed.AISecurityReview == "skipped" {
		if err := native.verifySkippedAIReview(work, len(corpus)); err != nil {
			return seed, err
		}
	}
	ready, err := native.Snapshot(work)
	if err != nil {
		return seed, err
	}
	if err = NativeReady(ready, false, true, manifest, native.Scope.TeamID); err != nil {
		return seed, err
	}
	if ready.TopicMaintenance.Counts.Organized != 0 {
		return seed, errors.New("seed contains organized Evidence")
	}
	seed.Scope, seed.CanonicalHash = native.Scope, ready.CanonicalHash
	seed.SearchHash, err = native.SearchFingerprint(work)
	if err != nil {
		return seed, err
	}
	if seed.SchemaVersion, err = SeedSchemaVersion(work, native.DB); err != nil {
		return seed, err
	}
	if err = os.MkdirAll(manifest.SeedDir, 0700); err != nil {
		return seed, err
	}
	mappingPath := filepath.Join(manifest.SeedDir, "mapping.json")
	if err = writeJSON(mappingPath, mapping); err != nil {
		return seed, err
	}
	seed.MappingHash, err = FileHash(mappingPath)
	if err != nil {
		return seed, err
	}
	if manifest.HeadingPolicy != "" {
		if err = native.finishFreshHeadings(work, manifest.OutputDir); err != nil {
			return seed, err
		}
	}
	seed.ElapsedMS = float64(time.Since(started)) / float64(time.Millisecond)
	if err = writeJSON(filepath.Join(manifest.SeedDir, "seed.json"), seed); err != nil {
		return seed, err
	}
	err = client.Capture.Emit("seed_prepared", map[string]any{"dataset": seed.Dataset, "corpus_rows": seed.CorpusRows, "canonical_sha256": seed.CanonicalHash, "elapsed_ms": seed.ElapsedMS, "workers": seed.ImportWorkers})
	return seed, err
}

func (n *Native) SearchFingerprint(ctx context.Context) (string, error) {
	tx, err := n.systemTx(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var hash string
	err = tx.QueryRowContext(ctx, `SELECT encode(sha256(convert_to(COALESCE(string_agg(h,',' ORDER BY h),''),'UTF8')),'hex') FROM (SELECT encode(sha256(convert_to(to_jsonb(r)::text,'UTF8')),'hex') h FROM search_documents r WHERE team_id=$1::uuid) AS seed_documents`, n.Scope.TeamID).Scan(&hash)
	return hash, err
}

func (n *Native) verifySkippedAIReview(ctx context.Context, expected int) error {
	tx, err := n.systemTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var total, skipped int
	err = tx.QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE s.response_history->-1->'normalized_response'->>'ai_security_review'='skipped')
FROM remember_attempts a JOIN semantic_assessments s ON s.team_id=a.team_id AND s.attempt_id=a.attempt_id
WHERE a.team_id=$1::uuid AND a.owner_profile_id=$2::uuid AND a.space_id=$3::uuid AND a.space_generation=$4 AND a.outcome='completed'`,
		n.Scope.TeamID, n.Scope.OwnerID, n.Scope.SpaceID, n.Scope.Generation).Scan(&total, &skipped)
	if err != nil {
		return err
	}
	if total != expected || skipped != expected {
		return errors.New("seed assessment provenance differs from the selected AI security review policy")
	}
	return nil
}

func (n *Native) bindRetrievalSeed(m Manifest, seed SeedMetadata, corpus []CorpusItem, mapping KnowledgeMapping, canonical map[string]CanonicalEvidence) error {
	hash := sha256.New()
	for _, v := range []any{n.Scope, m.SeedImage, m.RegistryHash, m.SourceRevision, m.Image, seed, corpus, mapping, canonical} {
		if err := json.NewEncoder(hash).Encode(v); err != nil {
			return err
		}
	}
	identity := hex.EncodeToString(hash.Sum(nil))
	if previous := n.retrieval; previous != nil {
		if previous.verified || previous.Identity != identity {
			n.retrieval = nil
			return errors.New("retrieval seed changed during scoring")
		}
		previous.verified = true
		return nil
	}
	byID := make(map[string]CorpusItem, len(corpus))
	for _, item := range corpus {
		byID[item.SourceDocID] = item
	}
	n.retrieval = &RetrievalSeed{Identity: identity, Mapping: mapping, Canonical: canonical, Scope: n.Scope, Corpus: byID}
	return nil
}

// SeedSchemaVersion reports the latest effective ordinary migration. The
// separately approved retirement always sorts below the v3 entry.
func SeedSchemaVersion(ctx context.Context, db *sql.DB) (int64, error) {
	var version int64
	err := db.QueryRowContext(ctx, `SELECT COALESCE(max(version_id),0) FROM (SELECT DISTINCT ON (version_id) version_id,is_applied FROM goose_db_version ORDER BY version_id,id DESC) latest WHERE is_applied`).Scan(&version)
	return version, err
}
