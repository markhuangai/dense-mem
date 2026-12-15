package contract

import (
	"github.com/stretchr/testify/require"
	"strings"
	"testing"
)

func TestMetadataFilterLiteralBounds(t *testing.T) {
	for _, filter := range []map[string]string{nil, {"": ""}, {"π.dot/[]": "  Café 🧭  "}} {
		require.NoError(t, ValidateMetadataFilter(filter))
	}
	for _, filter := range []map[string]string{{}, {"contract_authority": "primary"}, {"contract_source_group": "x"}, {"supersedes_evidence_ids": "x"}, {"conflict_resolution_deletion_only": "true"}, {"long": strings.Repeat("x", 16384)}, {"zero": "\x00"}} {
		require.Error(t, ValidateMetadataFilter(filter))
	}
}
