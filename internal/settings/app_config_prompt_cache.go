package settings

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
)

func (s *AppConfigServiceImpl) cacheSnapshot(ctx context.Context, entries map[string]domain.AppConfigEntry, err error) modelprovider.PromptCache {
	entry, present := entries[domain.AppConfigPromptCacheEnabled]
	p := modelprovider.PromptCache{Verified: true, Revision: "default"}
	if present {
		p.Revision = entry.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	switch {
	case err != nil:
		p.Reason = "read_failed"
	case present && !canonicalRecallBool(entry.Value):
		p.Reason = "invalid_stored_value"
	default:
		p.Enabled = entry.Value == "true"
		return p
	}
	p.Verified = false
	s.decisionLog(ctx, slog.LevelWarn, "prompt_cache.unverified", observability.String("reason", p.Reason), observability.String("action", "request_off"))
	return p
}
func (s *AppConfigServiceImpl) ReadPromptCache(ctx context.Context) modelprovider.PromptCache {
	entries, err := s.repo.SelectEntries(ctx, domain.AppConfigPromptCacheEnabled)
	return s.cacheSnapshot(ctx, entries, err)
}

func (s *AppConfigServiceImpl) ReadRecallPolicy(ctx context.Context) (modelprovider.PromptCache, bool, error) {
	entries, err := s.repo.SelectEntries(ctx, domain.AppConfigPromptCacheEnabled, domain.AppConfigRecallMultiHopEnabled)
	cache := s.cacheSnapshot(ctx, entries, err)
	entry, found := entries[domain.AppConfigRecallMultiHopEnabled]
	if err == nil && found && !canonicalRecallBool(entry.Value) {
		err = errRecallSettingsUnavailable
	}
	return cache, err == nil && entry.Value == "true", err
}

func (s *AppConfigServiceImpl) projectPromptCache(entries map[string]domain.AppConfigEntry) (domain.PromptCacheSettings, error) {
	key := domain.AppConfigPromptCacheEnabled
	entry, present := entries[key]
	invalid := present && !canonicalRecallBool(entry.Value)
	if invalid {
		entry.Value = ""
	}
	enabled := entry.Value == "true"
	revision := entries[domain.AppConfigUpdateTimeKey].Value
	if revision == "" {
		return domain.PromptCacheSettings{}, errRecallSettingsUnavailable
	}
	return domain.PromptCacheSettings{UpdateTime: revision, Items: []domain.AppConfigItem{{Key: key, Value: entry.Value, EffectiveValue: strconv.FormatBool(enabled), UpdatedAt: entry.UpdatedAt}}, Enabled: enabled, InvalidStoredValue: invalid, DecisionSupported: s.decisionOptions.DecisionCache, GenerationSupported: s.decisionOptions.GenerationCache}, nil
}

func (s *AppConfigServiceImpl) GetPromptCacheSettings(ctx context.Context) (*domain.PromptCacheSettings, error) {
	entries, err := s.repo.SelectEntries(ctx, domain.AppConfigPromptCacheEnabled, domain.AppConfigUpdateTimeKey)
	if err != nil {
		return nil, err
	}
	result, err := s.projectPromptCache(entries)
	return &result, err
}
func (s *AppConfigServiceImpl) UpdatePromptCacheSettings(ctx context.Context, value, role, ip, correlation string) (*domain.PromptCacheSettings, error) {
	if !canonicalRecallBool(value) {
		return nil, ErrInvalidAppConfig
	}
	if s.audit == nil {
		return nil, errRecallSettingsUnavailable
	}
	updated, _, err := updateConfigSection(ctx, s, configSectionUpdate{"prompt-cache", map[string]string{domain.AppConfigPromptCacheEnabled: value}, role, ip, correlation}, s.projectPromptCache, func(v *domain.PromptCacheSettings) map[string]any {
		return map[string]any{"items": v.Items, "enabled": v.Enabled, "invalid_stored_value": v.InvalidStoredValue, "update_time": v.UpdateTime}
	})
	return updated, err
}
