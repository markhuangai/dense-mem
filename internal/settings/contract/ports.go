package contract

import (
	"context"
	"errors"
	"time"

	audit "github.com/markhuangai/dense-mem/internal/audit/contract"
	"github.com/markhuangai/dense-mem/internal/domain"
)

var (
	ErrPublicBaseURLAuthorizationActive = errors.New("PUBLIC_BASE_URL destination has live OAuth authorizations: revoke its active grants and allow pending authorizations to expire before changing the URL")
	ErrPublicBaseURLAuthorizationBusy   = errors.New("OAuth authorization changes are in progress: retry the PUBLIC_BASE_URL update after they complete")
)

// PrepareConfigUpdate projects the transaction's before and after states and optionally prepares its audit.
type PrepareConfigUpdate func(before, after map[string]domain.AppConfigEntry, changed bool) (*audit.Entry, error)

// AppConfigRepository is the persistence boundary for system application
// settings. The settings application owns normalization and effective values.
type AppConfigRepository interface {
	GetUpdateTime(context.Context) (string, error)
	List(context.Context) (map[string]domain.AppConfigEntry, error)
	SelectEntries(context.Context, ...string) (map[string]domain.AppConfigEntry, error)
	UpdateValues(context.Context, map[string]string, string, time.Time, ...PrepareConfigUpdate) (bool, error)
}

// SecurityRepository persists global security settings, failure counters, and
// normalized IP bans. Security policy remains in the settings application.
type SecurityRepository interface {
	GetSettings(context.Context) (*domain.SecuritySettings, error)
	UpdateSettings(context.Context, domain.SecuritySettings) (*domain.SecuritySettings, error)
	GetActiveBan(context.Context, string, time.Time) (*domain.SecurityIPBan, error)
	RecordFailure(context.Context, string, string, string, int, time.Time) (*domain.SecurityIPFailure, error)
	// UpsertBan reports whether the conditional insert or update committed.
	UpsertBan(context.Context, *domain.SecurityIPBan) (bool, error)
	ListBans(context.Context, bool, int, int) ([]domain.SecurityIPBan, int64, error)
	DeleteBan(context.Context, string, time.Time) error
}
