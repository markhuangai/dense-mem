package settings

import (
	"context"
	"errors"
	"strconv"

	"github.com/markhuangai/dense-mem/internal/domain"
)

const auditLogSection = "audit-logs"

var errAuditLogSettings = errors.New("audit retention settings unavailable")

func auditLogSettings(entries map[string]domain.AppConfigEntry) (domain.AuditLogSettings, error) {
	revision := entries[domain.AppConfigUpdateTimeKey].Value
	if revision == "" {
		return domain.AuditLogSettings{}, errAuditLogSettings
	}
	const key = domain.AppConfigAuditLogRetentionDays
	entry, found := entries[key]
	item := domain.AppConfigItem{Key: key, UpdatedAt: entry.UpdatedAt}
	_, valid := domain.AuditLogRetentionDays(entry.Value)
	if !found {
		item.EffectiveValue = strconv.Itoa(domain.DefaultAuditLogRetentionDays)
	} else if valid {
		item.Value = entry.Value
		item.EffectiveValue = entry.Value
	}
	return domain.AuditLogSettings{UpdateTime: revision, Items: []domain.AppConfigItem{item}, InvalidStoredValue: found && !valid}, nil
}

func (s *AppConfigServiceImpl) GetAuditLogSettings(ctx context.Context) (*domain.AuditLogSettings, error) {
	entries, err := s.repo.SelectEntries(ctx, domain.AppConfigAuditLogRetentionDays, domain.AppConfigUpdateTimeKey)
	if err != nil {
		return nil, err
	}
	cfg, err := auditLogSettings(entries)
	return &cfg, err
}

func (s *AppConfigServiceImpl) UpdateAuditLogSettings(ctx context.Context, value, role, ip, correlation string) (*domain.AuditLogSettings, error) {
	if value == "" {
		value = strconv.Itoa(domain.DefaultAuditLogRetentionDays)
	}
	input := configSectionUpdate{auditLogSection, map[string]string{domain.AppConfigAuditLogRetentionDays: value}, role, ip, correlation}
	if _, ok := domain.AuditLogRetentionDays(value); !ok {
		s.logConfigUpdate(ctx, input, nil, nil, ErrInvalidAppConfig)
		return nil, ErrInvalidAppConfig
	}
	if s.audit == nil {
		return nil, errAuditLogSettings
	}
	updated, _, err := updateConfigSection(ctx, s, input, auditLogSettings, func(v *domain.AuditLogSettings) map[string]any {
		return map[string]any{"items": v.Items, "invalid_stored_value": v.InvalidStoredValue, "update_time": v.UpdateTime}
	})
	return updated, err
}
