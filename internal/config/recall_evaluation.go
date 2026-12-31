package config

import (
	"bytes"
	"errors"
	"os"
	"regexp"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	recallcontract "github.com/markhuangai/dense-mem/internal/recall/contract"
)

var recallRun = regexp.MustCompile(`^[1-9][0-9]*-[a-z0-9_]+-off-([a-z]+)-(live|fixed)-[12]$`)
var topicSeedRun = regexp.MustCompile(`^local-[0-9a-f]{32}-(hotpotqa|musique|2wikimultihopqa|nq_rear|popqa)$`)

func loadEvaluationProfile(runID, path string, expansion bool) (recallcontract.EvaluationProfile, *bool, error) {
	if runID == "" {
		return "", nil, nil
	}
	var job struct {
		RunID   string                           `json:"run_id"`
		Profile recallcontract.EvaluationProfile `json:"profile"`
	}
	match := recallRun.FindStringSubmatch(runID)
	data, err := os.ReadFile(path)
	if err != nil || len(match) != 3 || len(data) > 1024 || jsonstrict.Decode(bytes.NewReader(data), &job, 1024) != nil || job.RunID != runID || string(job.Profile) != match[1] || !job.Profile.Valid() || expansion != job.Profile.Expansion() {
		return "", nil, errors.New("invalid CI Recall profile or job binding")
	}
	expected := false
	return job.Profile, &expected, nil
}
