package evalharness

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"

	"github.com/markhuangai/dense-mem/internal/domain"
)

// One experimental snapshot, shared with the manual dispatch and pinning code.
// It cannot serve as a public preparation or promotion receipt.
//
//go:embed hotpotqa_pilot.json
var pilotJSON []byte

type pilotPin struct {
	Tag         string `json:"tag"`
	Seed        string `json:"seed_image"`
	Application string `json:"application"`
	Revision    string `json:"application_revision"`
	Roster      string `json:"roster_sha256"`
	Binding     struct {
		Registry string     `json:"registry_sha256"`
		Proof    TopicProof `json:"proof"`
	} `json:"binding"`
}

var hotpotPilot = func() pilotPin {
	var pin pilotPin
	if err := json.Unmarshal(pilotJSON, &pin); err != nil {
		panic(err)
	}
	return pin
}()

func (pin pilotPin) accepts(m Manifest) bool {
	roster, err := rosterHash(m.QuestionIDs)
	return err == nil && roster == pin.Roster && m.PlannedRosterSHA256 == pin.Roster &&
		m.SeedBuildID == "" && m.Operation == "run" && m.Mode == "live" && m.Phase == "answers" &&
		m.Dataset == "hotpotqa" && m.ScoringSet == scoringQuick && m.ReaderMode == readerSingle &&
		m.MultiHopEnabled() && m.DecisionProvider == "absent" && m.AnswerWorkers == 4 &&
		m.Model == "dense-mem-testing" && m.ContextWindowTokens == 500000 &&
		m.Image == pin.Application && m.SeedImage == pin.Seed && m.RegistryHash == pin.Binding.Registry &&
		m.ExpectedHeadings != nil && m.PreparedTopics != nil && *m.PreparedTopics == pin.Binding.Proof &&
		os.Getenv("GITHUB_EVENT_NAME") == "workflow_dispatch" && os.Getenv("GITHUB_REPOSITORY") == "markhuangai/dense-mem" &&
		os.Getenv("GITHUB_REF") == "refs/heads/eval/hotpotqa-quick100-pilot" && os.Getenv("GITHUB_SHA") == m.SourceRevision &&
		prPattern.MatchString(os.Getenv("EVAL_SOURCE_PR")) && os.Getenv("EVAL_IMAGE_REVISION") == pin.Revision &&
		os.Getenv("EVAL_SEED_VERSION") == pin.Tag && os.Getenv("EVAL_SEED_IMAGE") == pin.Seed
}

// The pilot trusts the immutable export. Load only the inputs used to score
// answers, without reconstructing historical provider work or seed proofs.
func (n *Native) loadPilotInputs(ctx context.Context, dir string) (SeedMetadata, KnowledgeMapping, map[string]CanonicalEvidence, error) {
	seed, mapping, err := ReadSeed(dir)
	if err != nil {
		return seed, mapping, nil, err
	}
	if err = n.ResolveScope(ctx); err != nil {
		return seed, mapping, nil, err
	}
	if n.Scope != seed.Scope {
		return seed, mapping, nil, errors.New("HotpotQA scoring scope mismatch")
	}
	if _, err = n.Client.ensureContract(ctx); err != nil {
		return seed, mapping, nil, err
	}
	tx, err := n.systemTx(ctx)
	if err != nil {
		return seed, mapping, nil, err
	}
	defer tx.Rollback()
	canonical, err := n.scoringEvidence(ctx, tx)
	return seed, mapping, canonical, err
}

func (r *Report) bindPilotProvenance(m Manifest, seed SeedMetadata) {
	r.Headings = m.ExpectedHeadings
	r.Identity.CanonicalHash = seed.CanonicalHash
}

// The startup guard already paused this isolated database. Reading the two
// runtime flags avoids asking the maintenance API to count the entire backlog.
func (n *Native) selectPilotTopics(ctx context.Context, enabled bool) error {
	items := []map[string]string{{"key": domain.AppConfigTopicMaintenanceEnabled, "value": strconv.FormatBool(enabled)}}
	if err := n.Control(ctx, http.MethodPatch, "/config/topic-maintenance", map[string]any{"items": items}, nil); err != nil {
		return err
	}
	tx, err := n.systemTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var paused, selected bool
	if err = tx.QueryRowContext(ctx, `SELECT paused, (SELECT value::boolean FROM app_config WHERE key=$1)
 FROM topic_maintenance_state WHERE singleton`, domain.AppConfigTopicMaintenanceEnabled).Scan(&paused, &selected); err != nil {
		return err
	}
	if !paused || selected != enabled {
		return errors.New("unexpected HotpotQA pilot Topic settings")
	}
	return nil
}
