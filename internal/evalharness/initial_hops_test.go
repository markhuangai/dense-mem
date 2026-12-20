package evalharness

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSharedInitialHops(t *testing.T) {
	c := &Capture{InitialRecalls: map[string]*InitialHops{}}
	q := Question{ID: "test:0", GoldSources: []string{"a", "b", "a"}}
	c.RegisterInitial("first", q)
	require.NotContains(t, c.InitialRecalls, "later")
	h := c.InitialRecalls["first"]
	evidence := map[string]CanonicalEvidence{"one": {SourceID: "a"}, "two": {SourceID: "b"}}
	h.Measure(1, map[int]string{1: "one", 3: "one", 6: "two"}, evidence)
	h.Measure(2, map[int]string{}, evidence)
	require.Empty(t, c.initialHops())
	h.Finish(false, 2)
	rows := c.initialHops()
	require.Len(t, rows, 1)
	require.Equal(t, [3]float64{.5, .5, 1}, *rows[0].Recall[0])
	require.Equal(t, [3]float64{}, *rows[0].Recall[1])
	h.Measure(1, map[int]string{}, evidence)
	require.Nil(t, c.initialHops()[0].Recall[0])
	h.Finish(false, 2)
	require.Empty(t, c.initialHops())
	c.RegisterInitial("disabled", q)
	c.InitialRecalls["disabled"].Finish(true, 0)
	require.True(t, c.initialHops()[0].Disabled)
	c.RegisterInitial("disabled", q)
	require.Empty(t, c.initialHops())
}
