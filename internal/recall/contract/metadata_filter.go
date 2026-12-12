package contract

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"
)

// ValidateMetadataFilter preserves literal caller strings within the existing metadata write bounds.
func ValidateMetadataFilter(filter map[string]string) error {
	if filter == nil {
		return nil
	}
	if len(filter) < 1 || len(filter) > 50 {
		return errors.New("metadata_filter must contain between 1 and 50 entries")
	}
	for key, value := range filter {
		if !utf8.ValidString(key) || !utf8.ValidString(value) || strings.ContainsRune(key, '\x00') || strings.ContainsRune(value, '\x00') {
			return errors.New("metadata_filter must contain valid PostgreSQL JSON strings")
		}
		switch key {
		case "contract_authority", "contract_source_group", "supersedes_evidence_ids", "conflict_resolution_deletion_only":
			return errors.New("metadata_filter contains a reserved internal metadata key")
		}
	}
	encoded, err := json.Marshal(filter)
	if err != nil || len(encoded) > 16384 {
		return errors.New("metadata_filter exceeds maximum encoded size of 16384 bytes")
	}
	return nil
}
