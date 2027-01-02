package contract

// These version tags are part of the exact bytes hashed in v2.9.9 and
// pre-release group receipts. Changing either would invalidate existing
// source dependencies or cause paid comparisons to be repeated on upgrade.
const (
	fingerprintVersion        = "ontology-source-v1"
	organizationPolicyVersion = "ontology-evidence-organization-v3"
)

func groupFingerprint(record Record, sources []string) (string, error) {
	// The persisted group hash includes empty fields for historical record kinds.
	// Keep the exact order and null representation to verify accepted groups.
	group := *record.Group
	group.Members = sortedSources(group.Members)
	return hashJSON(struct {
		Version                string
		ID                     string
		Kind                   Kind
		Retired                bool
		Definition, Assignment *struct{}
		Group                  *Group
		Override               *struct{}
		Sources                []string
		Dependencies           []RevisionRef
	}{Version: fingerprintVersion, ID: record.ID, Kind: record.Kind, Retired: record.Retired,
		Group: &group, Sources: sources, Dependencies: []RevisionRef{}})
}
