package settings

import (
	"context"
	"errors"
	"strconv"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/recall/contract/rerankwire"
)

var errRerankEvaluationPolicy = errors.New("owned rerank evaluation policy no longer matches its attested settings")

// ReadRerankEvaluationPolicy is used only by the owned evaluation runtime. Read
// the revision and both sets of settings in one fresh SELECT, bypassing the
// production TTL cache and distinguishing explicit values from defaults.
func (s *AppConfigServiceImpl) ReadRerankEvaluationPolicy(ctx context.Context, revision string, hop bool) (domain.DecisionRuntimeConfig, error) {
	var none domain.DecisionRuntimeConfig
	if s == nil || s.repo == nil || revision == "" {
		return none, errRerankEvaluationPolicy
	}
	keys := append([]string{domain.AppConfigUpdateTimeKey, domain.AppConfigRecallMultiHopEnabled,
		domain.AppConfigDecisionMaxInputTokens, domain.AppConfigDecisionMaxQuestionInputTokens}, decisionKeys()...)
	entries, err := s.repo.SelectEntries(ctx, keys...)
	if ctx.Err() != nil {
		return none, ctx.Err()
	}
	if err != nil || entries[domain.AppConfigUpdateTimeKey].Value != revision ||
		entries[domain.AppConfigRecallMultiHopEnabled].Value != strconv.FormatBool(hop) {
		return none, errRerankEvaluationPolicy
	}
	d, err := decisionSettingsFromEntries(entries, s.decisionOptions)
	if err != nil {
		return none, errRerankEvaluationPolicy
	}
	v := d.Effective
	want := domain.DecisionTasks{RecallReranking: true}
	explicit := domain.DecisionTasks{Deduplication: true, SecurityReview: true, ConflictReview: true, RecallReranking: true, TopicAssignment: true, CommunityPlacement: true}
	if v.Revision != revision || v.Stale || v.ConfigurationError != "" || v.Preferences != want || v.Effective != want || v.Overrides != explicit ||
		s.decisionOptions.QuestionInputInheritsRequest || !v.Provider.Configured || v.Provider.Provider != rerankwire.DecisionProvider ||
		v.Provider.Model != rerankwire.DecisionModel || v.Provider.MaxInputTokens != rerankwire.DecisionInputTokens ||
		v.Provider.MaxQuestionInputTokens != rerankwire.DecisionQuestionTokens || v.Provider.LongContextEnabled {
		return none, errRerankEvaluationPolicy
	}
	v.LastVerifiedAt = s.now().UTC()
	return v, nil
}
