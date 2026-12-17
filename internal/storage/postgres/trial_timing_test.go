package postgres

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestRecallTrialTimingORMStopsBeforeFormatting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		logger := observability.NewConsoleWithProtector(slog.LevelDebug, observability.NewCredentialProtector(), &out)
		start := time.Now()
		ctx, call := observability.NewMCPObserver([]string{"trace_memory"}, nil, nil).Start(t.Context(), "trace_memory", start, logger.ContextSlog())
		time.Sleep(3 * time.Millisecond)
		begin := time.Now()
		time.Sleep(7 * time.Millisecond)
		newGORMLogger(io.Discard).Trace(observability.WithSinkSuppressed(ctx), begin, func() (string, int64) {
			time.Sleep(10 * time.Millisecond)
			return "SELECT private_value", 1
		}, nil)
		call.Finish(ctx, time.Now(), "success")
		require.NotContains(t, out.String(), "private_value")
		var row struct {
			SQL [][2]int64 `json:"sql_offsets_us"`
		}
		require.NoError(t, json.Unmarshal([]byte(strings.Split(out.String(), "\n")[0]), &row))
		require.Equal(t, [][2]int64{{3000, 10000}}, row.SQL)
	})
}
