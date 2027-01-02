package postgres

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMigrationReadsStructuralReferencesWithoutTreatingQuotesAsIDs(t *testing.T) {
	id := uuid.NewString()
	raw := json.RawMessage(`[{"evidence_id":"` + id + `","quote":"` + uuid.NewString() + `","span_start":0}]`)
	var evidence any
	require.NoError(t, json.Unmarshal(raw, &evidence))
	require.Equal(t, []string{id}, privateMigrationReferenceIDs(evidence))
}
