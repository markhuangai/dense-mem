package evalharness

import (
	_ "embed"
	"encoding/json"
	"os"

	topic "github.com/markhuangai/dense-mem/internal/topics/contract"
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

// Check the real paused status without marking the outstanding work complete.
// The same ledger digest is recomputed before and after scoring.
func (pin pilotPin) matchesStatus(s topic.MaintenanceStatus) bool {
	p := pin.Binding.Proof
	return s.Paused && s.ConfigurationError == "" && s.DiscoveryComplete && !s.CoverageComplete &&
		s.Counts == (topic.MaintenanceCounts{Eligible: p.Eligible, Organized: p.Assigned, Uncategorized: p.Uncategorized, Failed: p.Failed}) &&
		s.Work == (topic.WorkCounts{PendingSeeds: p.PendingConsolidation}) &&
		s.Equivalence == (topic.EquivalenceCounts{Completed: p.Eligible}) &&
		s.Communities.Failed == 0 && s.Communities.Pending == 0 &&
		s.ActiveWork == 0 && s.Usage.UnreconciledAttempts == 0
}
