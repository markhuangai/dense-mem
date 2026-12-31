package postgres

import "github.com/google/uuid"

var privateMigrationJSONReferences = map[string][]string{
	"relationship_observations":           {"evidence"},
	"relationship_correction_submissions": {"patch", "supports", "candidates", "selection"},
	"relationship_correction_events":      {"patch", "supports"},
	"submission_relationship_results":     {"splits"},
}

func privateMigrationUUIDs(value any) []string {
	var result []string
	switch v := value.(type) {
	case string:
		if _, err := uuid.Parse(v); err == nil {
			result = append(result, v)
		}
	case []any:
		for _, item := range v {
			result = append(result, privateMigrationUUIDs(item)...)
		}
	case map[string]any:
		for _, item := range v {
			result = append(result, privateMigrationUUIDs(item)...)
		}
	}
	return result
}

func privateMigrationReferenceField(key string) bool {
	switch key {
	case "evidence_id", "fragment_id", "entity_id", "subject_entity_id", "object_entity_id", "relationship_id", "successor_relationship_id", "occurrence_id", "evidence_ids", "relationship_ids", "entity_ids":
		return true
	default:
		return false
	}
}

func privateMigrationReferenceIDs(value any) []string {
	var result []string
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			result = append(result, privateMigrationReferenceIDs(item)...)
		}
	case map[string]any:
		for key, item := range v {
			if privateMigrationReferenceField(key) {
				result = append(result, privateMigrationUUIDs(item)...)
			} else {
				result = append(result, privateMigrationReferenceIDs(item)...)
			}
		}
	}
	return result
}
