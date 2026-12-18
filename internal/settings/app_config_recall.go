package settings

import (
	"context"
	"errors"
	"strconv"

	"github.com/markhuangai/dense-mem/internal/domain"
)

func canonicalRecallBool(v string) bool { return v == "true" || v == "false" }

var errRecallSettingsUnavailable = errors.New("recall settings unavailable")

// Read only the authoritative key on the normal request path. Absence is a
// valid off; corruption or a failed read must never look like verified off.
func (s *AppConfigServiceImpl) RecallMultiHopEnabled(ctx context.Context) (bool, error) {
	if s == nil || s.repo == nil {
		return false, errRecallSettingsUnavailable
	}
	entries, err := s.repo.SelectEntries(ctx, domain.AppConfigRecallMultiHopEnabled)
	if err != nil {
		return false, err
	}
	entry, found := entries[domain.AppConfigRecallMultiHopEnabled]
	if found && !canonicalRecallBool(entry.Value) {
		return false, errRecallSettingsUnavailable
	}
	return found && entry.Value == "true", nil
}

func (s *AppConfigServiceImpl) GetRecallSettings(ctx context.Context) (*domain.RecallConfigSettings, error) {
	if s == nil || s.repo == nil {
		return nil, errRecallSettingsUnavailable
	}
	entries, err := s.repo.SelectEntries(ctx, domain.AppConfigRecallMultiHopEnabled, domain.AppConfigUpdateTimeKey)
	if err != nil {
		return nil, err
	}
	projected, err := projectRecallSettings(entries)
	if err != nil {
		return nil, err
	}
	return &projected, nil
}

func projectRecallSettings(entries map[string]domain.AppConfigEntry) (domain.RecallConfigSettings, error) {
	revision, ok := entries[domain.AppConfigUpdateTimeKey]
	if !ok || revision.Value == "" {
		return domain.RecallConfigSettings{}, errRecallSettingsUnavailable
	}
	key := domain.AppConfigRecallMultiHopEnabled
	entry, present := entries[key]
	invalid := present && !canonicalRecallBool(entry.Value)
	enabled := present && entry.Value == "true"
	stored := entry.Value
	if invalid {
		stored = ""
	}
	return domain.RecallConfigSettings{
		UpdateTime: revision.Value,
		Items:      []domain.AppConfigItem{{Key: key, Value: stored, EffectiveValue: strconv.FormatBool(enabled), UpdatedAt: entry.UpdatedAt}},
		Effective:  domain.RecallRuntimeConfig{MultiHopEnabled: enabled}, InvalidStoredValue: invalid,
	}, nil
}

func (s *AppConfigServiceImpl) UpdateRecallSettings(ctx context.Context, value, actorRole, clientIP, correlationID string) (*domain.RecallConfigSettings, error) {
	if !canonicalRecallBool(value) {
		return nil, ErrInvalidAppConfig
	}
	if s == nil || s.audit == nil {
		return nil, errRecallSettingsUnavailable
	}
	section := configSectionUpdate{"recall", map[string]string{domain.AppConfigRecallMultiHopEnabled: value}, actorRole, clientIP, correlationID}
	updated, _, err := updateConfigSection(ctx, s, section, projectRecallSettings, func(snapshot *domain.RecallConfigSettings) map[string]any {
		return map[string]any{"update_time": snapshot.UpdateTime, "items": snapshot.Items, "effective": snapshot.Effective, "invalid_stored_value": snapshot.InvalidStoredValue}
	})
	return updated, err
}
