package serverapp

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestEvalProfileComposition(t *testing.T) {
	normal := recallApplicationDependencies{}.recallDependencies()
	require.Empty(t, normal.EvaluationProfile)
	require.False(t, normal.ExpansionEnabled)
	control := recallApplicationDependencies{EvaluationProfile: "e", ExpansionEnabled: true}.recallDependencies()
	require.True(t, control.ExpansionEnabled)
	require.False(t, control.EvaluationProfile.Relax() || control.EvaluationProfile.Refine() || control.EvaluationProfile.Overlap())
}
