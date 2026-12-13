package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/transfer"
	"gorm.io/gorm"
)

func (r *store) sourceSettings(ctx context.Context, team uuid.UUID) (int, *int, error) {
	if r.settings == nil {
		return 0, nil, transfer.ErrBlocked
	}
	privacy, err := r.settings.GetPrivateMemorySettings(ctx)
	if err != nil {
		return 0, nil, err
	}
	maintenance, err := r.settings.GetTopicMaintenanceSettings(ctx)
	if err != nil {
		return 0, nil, err
	}
	var override *int
	for _, value := range maintenance.Effective.TeamConcurrencyOverrides {
		if value.TeamID == team.String() {
			copied := value.MaxConcurrency
			override = &copied
		}
	}
	return privacy.Effective.RetentionDays, override, nil
}

func (r *store) destinationSettings(ctx context.Context, source transfer.Inventory) (string, []transfer.Finding, error) {
	if r.settings == nil {
		return "", nil, transfer.ErrBlocked
	}
	privacy, err := r.settings.GetPrivateMemorySettings(ctx)
	if err != nil {
		return "", nil, err
	}
	maintenance, err := r.settings.GetTopicMaintenanceSettings(ctx)
	if err != nil {
		return "", nil, err
	}
	retention := privacy.Effective.RetentionDays
	findings := transfer.RetentionFindings(source.RetentionDays, retention)
	var existing *int
	for _, value := range maintenance.Effective.TeamConcurrencyOverrides {
		if value.TeamID == source.TeamID.String() {
			copied := value.MaxConcurrency
			existing = &copied
		}
	}
	if source.MaintenanceConcurrency != nil {
		if *source.MaintenanceConcurrency > maintenance.Effective.MaxConcurrency {
			findings = append(findings, transfer.Finding{Code: "maintenance_capacity", Level: "blocked", Message: "The incoming team's maintenance concurrency exceeds B's deployment capacity.", Remedy: "Resolve the capacity difference before pausing A."})
		}
		if existing != nil && *existing != *source.MaintenanceConcurrency {
			findings = append(findings, transfer.Finding{Code: "maintenance_override_conflict", Level: "blocked", Message: "B already has a different override for the incoming team identifier.", Remedy: "Resolve the scoped override without changing another team's settings."})
		}
		if existing == nil && len(maintenance.Effective.TeamConcurrencyOverrides) >= 128 {
			findings = append(findings, transfer.Finding{Code: "maintenance_override_capacity", Level: "blocked", Message: "B's team override list has reached its configured format limit.", Remedy: "Resolve the settings capacity before continuing."})
		}
	}
	raw, err := json.Marshal(struct {
		Retention          int
		Capacity           int
		Existing, Incoming *int
	}{retention, maintenance.Effective.MaxConcurrency, existing, source.MaintenanceConcurrency})
	if err != nil {
		return "", nil, err
	}
	return transfer.Digest(raw), findings, nil
}

func (r *store) checkPublicationPolicyTx(tx *gorm.DB, job transfer.Job) error {
	schema, err := schemaTx(tx)
	if err != nil {
		return err
	}
	if schema != job.Review.Inventory.Schema {
		return fmt.Errorf("%w: destination transfer schema changed", transfer.ErrStale)
	}
	if r.settings == nil {
		return transfer.ErrBlocked
	}
	var revision string
	if err := tx.Raw("SELECT value FROM app_config WHERE key=? FOR UPDATE", domain.AppConfigUpdateTimeKey).Row().Scan(&revision); err != nil {
		return err
	}
	var entries []domain.AppConfigEntry
	if err := tx.Raw("SELECT key,value,updated_at FROM app_config WHERE key IN (?,?)", domain.AppConfigUpdateTimeKey, domain.AppConfigPrivateMemoryRetentionDays).Scan(&entries).Error; err != nil {
		return err
	}
	snapshot := make(map[string]domain.AppConfigEntry, len(entries))
	for _, entry := range entries {
		snapshot[entry.Key] = entry
	}
	current, err := r.settings.PrivateMemoryConfigFromEntries(snapshot)
	if err != nil {
		return err
	}
	if transfer.ReviewStatus(transfer.RetentionFindings(job.Review.Inventory.RetentionDays, current.RetentionDays)) == "blocked" {
		return fmt.Errorf("%w: destination private-memory retention became unsafe", transfer.ErrStale)
	}
	return nil
}

func (r *store) applyTeamSettingsTx(ctx context.Context, tx *gorm.DB, job transfer.Job) error {
	if job.Review.Inventory.MaintenanceConcurrency == nil {
		return nil
	}
	if r.settings == nil {
		return transfer.ErrBlocked
	}
	var revision string
	if err := tx.Raw("SELECT value FROM app_config WHERE key=? FOR UPDATE", domain.AppConfigUpdateTimeKey).Row().Scan(&revision); err != nil {
		return err
	}
	type entry struct {
		Key, Value string
		UpdatedAt  time.Time
	}
	entries := []entry{}
	if err := tx.Raw("SELECT key,value,updated_at FROM app_config WHERE key IN (?,?,?)", domain.AppConfigUpdateTimeKey, domain.AppConfigTopicMaintenanceConcurrency, domain.AppConfigTopicMaintenanceTeamOverrides).Scan(&entries).Error; err != nil {
		return err
	}
	before := map[string]domain.AppConfigEntry{}
	for _, entry := range entries {
		before[entry.Key] = domain.AppConfigEntry{Key: entry.Key, Value: entry.Value, UpdatedAt: entry.UpdatedAt}
	}
	values, err := r.settings.PrepareTeamTransferOverride(before, job.Review.Inventory.TeamID.String(), job.Review.Inventory.MaintenanceConcurrency)
	if err != nil {
		return fmt.Errorf("%w: scoped maintenance settings changed", transfer.ErrStale)
	}
	if len(values) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for key, value := range values {
		if key != domain.AppConfigTopicMaintenanceTeamOverrides {
			return transfer.ErrIntegrity
		}
		if err := tx.Exec("INSERT INTO app_config(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=EXCLUDED.value,updated_at=EXCLUDED.updated_at", key, value, now).Error; err != nil {
			return err
		}
	}
	return tx.Exec("UPDATE app_config SET value=?,updated_at=? WHERE key=?", now.Format(time.RFC3339Nano), now, domain.AppConfigUpdateTimeKey).Error
}
