package service

import (
	"bytes"
	"context"
	"github.com/google/uuid"
	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/modelprovider"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/markhuangai/dense-mem/internal/requestctx"
	"log/slog"
	"strings"
	"testing"
	"time"

	session "github.com/markhuangai/dense-mem/internal/session/contract"
	"github.com/stretchr/testify/require"
)

func sessionRequest(events ...session.Event) session.Request {
	return session.Request{IdempotencyKey: "retained-key", Framework: "generic", AppName: "notes", UserID: "external-user", SessionID: "external-session", Events: events}
}

func TestSessionWindowsPreserveLongUnicodeAndBoundaries(t *testing.T) {
	text := strings.Repeat("Ari writes Go. café 🧭\n", 2000)
	req := sessionRequest(session.Event{EventID: "long", Text: text})
	require.NoError(t, ValidateRequest(req))
	windows, err := BuildWindows(req, "o200k_base")
	require.NoError(t, err)
	require.Greater(t, len(windows), 1)
	var rebuilt strings.Builder
	end := 0
	for i, window := range windows {
		if i > 0 {
			require.Equal(t, windows[i-1].Core[len(windows[i-1].Core)-1], *window.Before)
		}
		if i+1 < len(windows) {
			require.Equal(t, windows[i+1].Core[0], *window.After)
		}
		for _, segment := range window.Core {
			require.Equal(t, end, segment.Start)
			require.Equal(t, string([]rune(text)[segment.Start:segment.End]), segment.Text)
			rebuilt.WriteString(segment.Text)
			end = segment.End
		}
	}
	require.Equal(t, text, rebuilt.String())
}

func TestSessionRepeatedEventsAndTimestampConflicts(t *testing.T) {
	event := session.Event{EventID: "one", Text: "Ari uses Go."}
	req := sessionRequest(event, event)
	require.NoError(t, ValidateRequest(req))
	windows, err := BuildWindows(req, "o200k_base")
	require.NoError(t, err)
	require.Len(t, windows, 1)
	require.Len(t, windows[0].Core, 1)
	changed := "2026-10-10T12:00:00Z"
	req.Events[1].OccurredAt = &changed
	require.ErrorIs(t, ValidateRequest(req), session.ErrEventConflict)
}

func TestSessionWholeRequestHashIncludesOrderAndProvenance(t *testing.T) {
	req := sessionRequest(session.Event{EventID: "one", Text: "Ari uses Go."}, session.Event{EventID: "two", Text: "Ari uses Rust."})
	original, err := RequestHash(req)
	require.NoError(t, err)
	req.Events[0], req.Events[1] = req.Events[1], req.Events[0]
	reordered, err := RequestHash(req)
	require.NoError(t, err)
	require.NotEqual(t, original, reordered)
	req.AppName = "another-app"
	changed, err := RequestHash(req)
	require.NoError(t, err)
	require.NotEqual(t, changed, reordered)
}

func TestSessionAdmissionRejectsOversizedTextWithoutTruncation(t *testing.T) {
	req := sessionRequest(session.Event{EventID: "huge", Text: strings.Repeat("🧭", 100000)})
	windows, err := BuildWindows(req, "o200k_base")
	require.ErrorIs(t, err, session.ErrBudget)
	require.Nil(t, windows)
}

func TestSessionAdmissionRejectsInvalidIdentityTextAndOccurrence(t *testing.T) {
	for _, change := range []func(*session.Request){
		func(r *session.Request) { r.IdempotencyKey = "" },
		func(r *session.Request) { r.Framework = string([]byte{0xff}) },
		func(r *session.Request) { r.Events = nil },
		func(r *session.Request) { r.Events[0].EventID = " " },
		func(r *session.Request) { r.Events[0].Text = " " },
		func(r *session.Request) { invalid := "yesterday"; r.Events[0].OccurredAt = &invalid },
	} {
		request := sessionRequest(session.Event{EventID: "one", Text: "Ari uses Go."})
		change(&request)
		require.ErrorIs(t, ValidateRequest(request), session.ErrInvalidInput)
	}
}

type timingReplayStore struct {
	session.Repository
	session.Preparer
	session.Extractor
	saved session.Submission
}

func (s *timingReplayStore) WithSessionLock(_ context.Context, _ session.Scope, _ session.Request, fn func() error) error {
	return fn()
}
func (s *timingReplayStore) LookupSession(context.Context, session.Scope, string) (*session.Submission, error) {
	return &s.saved, nil
}

func TestMCPStageTimingSessionReplay(t *testing.T) {
	ctx := requestctx.WithActor(t.Context(), requestctx.Actor{TeamID: uuid.New(), OwnerID: uuid.New(), Grants: []string{"read", "write"}, AllowedSpaces: []domain.MemorySpaceAccess{{ID: uuid.New(), Kind: domain.MemorySpacePrivate, Generation: 1}}})
	scope, err := PrivateScope(ctx)
	require.NoError(t, err)
	req := sessionRequest(session.Event{EventID: "one", Text: "Ari uses Go."})
	hash, err := RequestHash(req)
	require.NoError(t, err)
	store := &timingReplayStore{saved: session.Submission{Intake: session.Intake{Scope: scope, RequestHash: hash}, Result: &session.Result{ProcessingState: "completed"}}}
	svc := NewService(Dependencies{Enabled: true, Repository: store, Extractor: store, Preparer: store})
	var logs bytes.Buffer
	logger := observability.NewConsoleWithProtector(slog.LevelDebug, nil, &logs)
	ctx, call := observability.NewMCPObserver([]string{"ingest_session"}, nil, nil).Start(ctx, "ingest_session", time.Now(), logger.ContextSlog())
	ctx = modelprovider.WithPromptCache(ctx, modelprovider.PromptCache{Verified: true, Enabled: true, Revision: "after-save"})
	result, err := svc.Ingest(ctx, req)
	require.NoError(t, err)
	require.Equal(t, "completed", result.ProcessingState)
	call.Finish(ctx, time.Now(), "success")
	require.Contains(t, logs.String(), "lock_wait")
	require.Contains(t, logs.String(), "replay_lookup")
	for _, stage := range []string{"session_staging", "extraction", "checkpoint", "provider_attempt", "commit"} {
		require.NotContains(t, logs.String(), stage)
	}
}
