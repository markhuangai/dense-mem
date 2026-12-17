package config

import (
	"bytes"
	"errors"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
	"os"
	"regexp"
)

var recallRun = regexp.MustCompile(`^[1-9][0-9]*-[a-z0-9_]+-off-([a-z]+)-(live|fixed)-[12]$`)

var splitRun = regexp.MustCompile(`^[1-9][0-9]*-([a-z0-9_]+)-off-(single|multi_turn)$`)
var splitHash = regexp.MustCompile(`^[0-9a-f]{64}$`)

func loadEvaluationProfile(runID, path string, expansion bool) (recallcontract.EvaluationProfile, error) {
	if runID == "" {
		return "", nil
	}
	var job struct {
		RunID   string                           `json:"run_id"`
		Profile recallcontract.EvaluationProfile `json:"profile"`
	}
	match := recallRun.FindStringSubmatch(runID)
	data, err := os.ReadFile(path)
	if split := splitRun.FindStringSubmatch(runID); split != nil {
		var binding recallcontract.SplitBinding
		if err != nil || expansion || !recallcontract.SplitEvaluation(split[1], split[2]) ||
			jsonstrict.Decode(bytes.NewReader(data), &binding, 1024) != nil ||
			binding.RunID != runID || binding.Profile != "" || binding.Trial != "split" || binding.ReaderPolicy != split[2] || !splitHash.MatchString(binding.ManifestHash) {
			return "", errors.New("invalid ordinary Recall split job binding")
		}
		return "", nil
	}
	if err != nil || len(match) != 3 || len(data) > 1024 || jsonstrict.Decode(bytes.NewReader(data), &job, 1024) != nil || job.RunID != runID || string(job.Profile) != match[1] || !job.Profile.Valid() || expansion != job.Profile.Expansion() {
		return "", errors.New("invalid CI Recall profile or job binding")
	}
	return job.Profile, nil
}
