package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/markhuangai/dense-mem/internal/evalharness"
	"github.com/markhuangai/dense-mem/internal/observability"
)

// The fixture uses the normal production image and a new, unseeded database.
// Control writes only follow the same physical target verification as scoring.
func runTopicProbes(ctx context.Context, m evalharness.Manifest, console io.Writer, logger *observability.Logger, protector *observability.CredentialProtector) error {
	work, cancel := context.WithDeadline(ctx, m.ModelDeadline)
	defer cancel()
	target, err := verifyRuntime(work, m)
	if err != nil {
		return err
	}
	if err = prepareHopControl(work, "run", m, target); err != nil {
		return err
	}
	db, err := sql.Open("pgx", os.Getenv("EVAL_DATABASE_URL"))
	if err != nil {
		return errors.New("probe database configuration unavailable")
	}
	defer db.Close()
	db.SetMaxOpenConns(2)
	capture := evalharness.NewConsoleCapture(console, logger.ContextSlog(), protector, m.RunID)
	client := &evalharness.HTTPClient{BaseURL: os.Getenv("EVAL_MCP_URL"), Capture: capture,
		Client: &http.Client{Timeout: 5 * time.Minute, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	n := &evalharness.Native{DB: db, Client: client, ControlURL: target.origin, ControlToken: target.token, ServerUsage: map[string]evalharness.UsageTotals{}}
	n.StopRuntime = func(ctx context.Context, cutoff bool) error { return stopRuntime(ctx, m.RunID, cutoff) }
	n.RuntimeLogs = func(ctx context.Context) error {
		ctx = context.WithValue(ctx, searchLogKey{}, &searchLogs{answers: true, multiHop: true})
		return runtimeLogs(ctx, m.RunID, capture, n.ServerUsage, true, true)
	}
	return n.RunTopicProbes(work, m)
}
