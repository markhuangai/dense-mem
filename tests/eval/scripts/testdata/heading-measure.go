//go:build integration

// Database-only probe for the disposable seed round-trip test. The initial
// export measures a locked cluster. Later boots use the runner's guard handoff.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/markhuangai/dense-mem/internal/evalharness"
)

func main() {
	if err := measure(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func measure() error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	open := func(user, password string) (*sql.DB, error) {
		conn, err := sql.Open("pgx", "host=127.0.0.1 dbname=densemem sslmode=disable port="+os.Getenv("TEST_PORT")+" user="+user+" password="+password)
		if err != nil || conn.PingContext(ctx) != nil {
			return nil, errors.New("test PostgreSQL connection failed")
		}
		return conn, nil
	}
	db, err := open("densemem", os.Getenv("TEST_PASSWORD"))
	if err != nil {
		return err
	}
	defer db.Close()
	n := evalharness.Native{DB: db}
	var h *evalharness.HeadingMeasurement
	var lock *sql.Conn
	if runtime := os.Getenv("TEST_RUNTIME"); runtime != "" {
		app, err := open("eval_runtime", runtime)
		if err != nil {
			return err
		}
		defer app.Close()
		var proof evalharness.HeadingMeasurement
		if err := json.NewDecoder(os.Stdin).Decode(&proof); err != nil {
			return err
		}
		if err := db.QueryRowContext(ctx, "SELECT team_id, owner_profile_id, space_id, space_generation FROM remember_submitted_items").Scan(&n.Scope.TeamID, &n.Scope.OwnerID, &n.Scope.SpaceID, &n.Scope.Generation); err != nil {
			return err
		}
		locked, observed, err := n.VerifyHeadingsForTest(ctx, proof)
		if err != nil {
			return err
		}
		lock, h = locked, observed
	} else {
		lock, err = db.Conn(ctx)
		if err != nil {
			return err
		}
		if _, err = lock.ExecContext(ctx, "SELECT pg_advisory_lock(hashtext('dense-mem.heading.v1'))"); err != nil {
			return err
		}
		h, err = evalharness.MeasureFrozenHeadings(ctx, lock)
		if err != nil {
			return err
		}
	}
	defer lock.Close()
	return json.NewEncoder(os.Stdout).Encode(h.Proof())
}
