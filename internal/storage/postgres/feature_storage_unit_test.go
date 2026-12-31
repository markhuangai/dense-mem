package postgres

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestFeatureStorageUnitFingerprintBindsOrderAndExactContent(t *testing.T) {
	first := advanceFeatureFingerprint("", []byte(`{"text":"café 🧭","version":1}`))
	ordered := advanceFeatureFingerprint(first, []byte(`{"version":2}`))
	reversed := advanceFeatureFingerprint(advanceFeatureFingerprint("", []byte(`{"version":2}`)), []byte(`{"text":"café 🧭","version":1}`))
	require.NotEqual(t, ordered, reversed)
	require.NotEqual(t, first, advanceFeatureFingerprint("", []byte(`{"text":"cafe 🧭","version":1}`)))
	require.Len(t, ordered, 64)
}
