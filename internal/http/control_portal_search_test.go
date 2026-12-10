package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/markhuangai/dense-mem/internal/config"
	httpcontract "github.com/markhuangai/dense-mem/internal/http/contract"
	searchapp "github.com/markhuangai/dense-mem/internal/search"
)

type controlSearchConvergenceReader struct {
	value *searchapp.SearchConvergence
	err   error
}

func (r controlSearchConvergenceReader) GetSearchConvergence(context.Context) (*searchapp.SearchConvergence, error) {
	return r.value, r.err
}

type controlSearchLogger struct{ warnings []string }

func (*controlSearchLogger) Info(string, ...httpcontract.LogAttr)         {}
func (*controlSearchLogger) Error(string, error, ...httpcontract.LogAttr) {}
func (l *controlSearchLogger) Warn(message string, _ ...httpcontract.LogAttr) {
	l.warnings = append(l.warnings, message)
}
func (*controlSearchLogger) Debug(string, ...httpcontract.LogAttr)                   {}
func (l *controlSearchLogger) With(...httpcontract.LogAttr) httpcontract.LogProvider { return l }

func TestControlPortalSearchConvergenceMapsCurrentDocumentProjection(t *testing.T) {
	now := time.Date(2026, time.August, 26, 1, 0, 0, 0, time.UTC)
	start, finish := now.Add(-time.Minute), now.Add(-time.Second)
	converted := toControlSearchConvergence(&searchapp.SearchConvergence{
		ObservedAt: now, Status: "attention_required", ExpectedDocuments: 10, CurrentDocuments: 7,
		DriftedDocuments: 3, AffectedTeamCount: 2, OldestDriftAge: 2 * time.Minute,
		Contract:     &searchapp.ActiveSearchContract{EmbeddingProvider: "openai", EmbeddingModel: "model", EmbeddingDimensions: 3, IndexGeneration: 4, IndexStrategy: "hnsw"},
		DriftClasses: []searchapp.SearchDocumentDriftCount{{Class: "missing_vector", Count: 3}},
		LatestRun:    &searchapp.SearchReconciliationRun{RunID: "run", LocalRunDate: now, Status: "failed", SelectedCount: 4, EmbeddedCount: 2, UpdatedCount: 1, DriftedCount: 3, LastError: "provider response contained private details", StartedAt: &start, CompletedAt: &finish, UpdatedAt: now},
	})
	require.Equal(t, "attention_required", converted.Status)
	require.Equal(t, int64(10), converted.ExpectedDocuments)
	require.Equal(t, 3, converted.Contract.Dimensions)
	require.Equal(t, []controlSearchDriftResponse{{Class: "missing_vector", Count: 3}}, converted.DriftClasses)
	require.Equal(t, "reconciliation operation failed", converted.LatestRun.LastError)
	require.Equal(t, start.Format(time.RFC3339), converted.LatestRun.StartedAt)
	require.Nil(t, toControlSearchConvergence(nil).Contract)
	require.Equal(t, "safe message", boundedControlSearchRunError("  safe   message  "))
	require.Equal(t, "reconciliation operation failed", boundedControlSearchRunError(strings.Repeat("x", 129)))
	require.Equal(t, "reconciliation operation failed", boundedControlSearchRunError("provider failed"))
	require.Empty(t, boundedControlSearchRunError(""))
}

func TestControlPortalSearchConvergenceHandlerBoundsFailures(t *testing.T) {
	baseConfig := &config.Config{ControlPortalToken: "secret"}
	for _, test := range []struct {
		name   string
		reader searchapp.SearchConvergenceReader
		want   int
	}{
		{name: "unavailable dependency", reader: controlSearchConvergenceReader{err: searchapp.ErrSearchConvergenceUnavailable}, want: http.StatusServiceUnavailable},
		{name: "backend failure", reader: controlSearchConvergenceReader{err: errors.New("pq: private details")}, want: http.StatusInternalServerError},
	} {
		t.Run(test.name, func(t *testing.T) {
			logger := &controlSearchLogger{}
			server, err := NewControlPortalServerWithServices(baseConfig, &controlProfileSvc{}, &controlKeySvc{}, nil, ControlPortalServices{Convergence: test.reader}, HealthConfig{}, logger)
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodGet, "/control/api/search/convergence", nil)
			req.Header.Set("Authorization", "Bearer secret")
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			require.Equal(t, test.want, rec.Code)
			require.NotContains(t, rec.Body.String(), "private details")
			if test.name == "backend failure" {
				require.Contains(t, logger.warnings, "control_search_convergence_failed")
			}
		})
	}
	server, err := NewControlPortalServerWithServices(baseConfig, &controlProfileSvc{}, &controlKeySvc{}, nil, ControlPortalServices{}, HealthConfig{}, nil)
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodGet, "/control/api/search/convergence", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNotFound, rec.Code)
}

type blockingSearchConvergenceReader struct{ started chan struct{} }

func (r blockingSearchConvergenceReader) GetSearchConvergence(ctx context.Context) (*searchapp.SearchConvergence, error) {
	close(r.started)
	<-ctx.Done()
	return nil, fmt.Errorf("search: convergence projection: %w", ctx.Err())
}

func TestSearchConvergenceCancelledRequestIsNotAnError(t *testing.T) {
	baseConfig := &config.Config{ControlPortalToken: "secret"}
	logger := &controlSearchLogger{}
	reader := blockingSearchConvergenceReader{started: make(chan struct{})}
	server, err := NewControlPortalServerWithServices(baseConfig, &controlProfileSvc{}, &controlKeySvc{}, nil, ControlPortalServices{Convergence: reader}, HealthConfig{}, logger)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	req := httptest.NewRequest(http.MethodGet, "/control/api/search/convergence", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	go func() {
		<-reader.started
		cancel()
	}()
	server.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, "a cancelled poll must not be reported as a server error")
	require.Empty(t, rec.Body.String())
	require.NotContains(t, logger.warnings, "control_search_convergence_failed")

	logger = &controlSearchLogger{}
	server, err = NewControlPortalServerWithServices(baseConfig, &controlProfileSvc{}, &controlKeySvc{}, nil,
		ControlPortalServices{Convergence: controlSearchConvergenceReader{err: context.Canceled}}, HealthConfig{}, logger)
	require.NoError(t, err)
	req = httptest.NewRequest(http.MethodGet, "/control/api/search/convergence", nil)
	req.Header.Set("Authorization", "Bearer secret")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	require.Equal(t, http.StatusInternalServerError, rec.Code, "a cancellation the client did not cause stays a failure")
	require.Contains(t, logger.warnings, "control_search_convergence_failed")
}
