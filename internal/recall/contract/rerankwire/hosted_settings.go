package rerankwire

import (
	"regexp"
	"time"
)

// The host writes this one non-secret record after both owned Portal readbacks.
// The fixed read-only mount is not a public input or a runtime setting.
const (
	SettingsMountName       = "rerank-admission"
	SettingsMountPath       = "/run/dense-mem-rerank-admission"
	SettingsReceiptName     = "settings.json"
	SettingsReceiptVersion  = 1
	MaxSettingsReceiptBytes = 1024
)

type SettingsReceipt struct {
	Version          int    `json:"version"`
	ProfileSHA256    string `json:"profile_sha256"`
	SettingsRevision string `json:"settings_revision"`
}

var profileSHA256 = regexp.MustCompile("^[0-9a-f]{64}$")

func (r SettingsReceipt) ValidFor(expectedProfile string) bool {
	if r.Version != SettingsReceiptVersion || !profileSHA256.MatchString(expectedProfile) ||
		r.ProfileSHA256 != expectedProfile {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, r.SettingsRevision)
	if err != nil || t.IsZero() {
		return false
	}
	// Canonical timestamps from the settings service or the existing SQL
	// fixed-microsecond migration. Never rewrite an attested revision.
	t = t.UTC()
	return r.SettingsRevision == t.Format(time.RFC3339Nano) ||
		r.SettingsRevision == t.Format("2006-01-02T15:04:05.000000Z")
}
