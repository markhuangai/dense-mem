//go:build integration

package testfixture

import (
	"context"
	"database/sql"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// AfterInterruptions fails each SQL call site in turn on the real connection.
// Use for atomic operations or explicitly resumable batches, with idempotent
// reads. Rebuild mutable inputs on each attempt and verify the final state.
// No SQL or bound values appear in diagnostics.
func AfterInterruptions(t testing.TB, db *gorm.DB, operation func(*gorm.DB) error) {
	t.Helper()
	pool, err := db.DB()
	require.NoError(t, err)
	seen := map[uintptr]bool{}
	for attempt := 1; attempt <= 256; attempt++ {
		p := &interruptPool{ConnPool: pool, seen: seen}
		app := db.Session(&gorm.Session{NewDB: true, Initialized: true, Logger: logger.Discard})
		app.Statement.ConnPool = p
		err := operation(app)
		require.Positive(t, p.begun, "no transaction on attempt %d", attempt)
		if p.interrupted == nil {
			require.NoError(t, err, "clean retry after %d interruptions", attempt-1)
			require.Greater(t, len(seen), 1, "operation did not reach SQL beyond RLS setup")
			return
		}
		require.Error(t, err, "statement failure was swallowed on attempt %d", attempt)
		require.True(t, p.interrupted.rolledBack, "transaction did not roll back on attempt %d", attempt)
	}
	t.Fatal("transaction did not reach a clean retry")
}

// RetriedResult also returns the result of the successful retry for assertions.
func RetriedResult[T any](t testing.TB, db *gorm.DB, operation func(*gorm.DB) (T, error)) T {
	t.Helper()
	var result T
	AfterInterruptions(t, db, func(d *gorm.DB) error {
		var err error
		result, err = operation(d)
		return err
	})
	return result
}

type interruptPool struct {
	gorm.ConnPool
	seen        map[uintptr]bool
	begun       int
	interrupted *interruptTx
}

func (p *interruptPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	p.begun++
	tx, err := p.ConnPool.(*sql.DB).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &interruptTx{Tx: tx, pool: p}, nil
}

type interruptTx struct {
	*sql.Tx
	pool       *interruptPool
	rolledBack bool
}

func (tx *interruptTx) Rollback() error {
	err := tx.Tx.Rollback()
	tx.rolledBack = err == nil
	return err
}

// Have PostgreSQL abort the transaction with lock_not_available. This also
// exercises errors deferred to Row.Scan, without faking a successful query.
func (tx *interruptTx) next(query string, args []any) (string, []any) {
	p := tx.pool
	if p.interrupted != nil {
		return query, args
	}
	// One interruption per application call site bounds loops over manifest
	// tables, generated identifiers and variable-length batches.
	var pcs [32]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if strings.HasPrefix(f.Function, "github.com/markhuangai/dense-mem/") {
			if p.seen[f.PC] {
				break
			}
			p.seen[f.PC] = true
			p.interrupted = tx
			return "DO $$ BEGIN RAISE lock_not_available; END $$", nil
		}
		if !more {
			break
		}
	}
	return query, args
}

func (tx *interruptTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	q, args = tx.next(q, args)
	return tx.Tx.ExecContext(ctx, q, args...)
}
func (tx *interruptTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	q, args = tx.next(q, args)
	return tx.Tx.QueryContext(ctx, q, args...)
}
func (tx *interruptTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	q, args = tx.next(q, args)
	return tx.Tx.QueryRowContext(ctx, q, args...)
}
