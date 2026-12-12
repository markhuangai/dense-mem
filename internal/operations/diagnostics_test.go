package operations

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/markhuangai/dense-mem/internal/domain"
	"github.com/markhuangai/dense-mem/internal/observability"
	"github.com/stretchr/testify/require"
)

func TestDiagnosticBundleProjectsSafeStatesAndUnavailableSections(t *testing.T) {
	canary := "secret-prompt-evidence-database-error-canary"
	service := NewDiagnosticService(DiagnosticPresence{AuditExport: true}, []DiagnosticCheck{
		{Name: "postgres", Check: func(context.Context) error { return errors.New(canary) }},
		{Name: canary, Check: func(context.Context) error { t.Fatal("unapproved dependency evaluated"); return nil }},
		{Name: "pgvector", Check: func(context.Context) error { return nil }},
	}, nil, nil, AuthorityBootstrap{})
	raw, err := service.Bundle(context.Background())
	require.NoError(t, err)
	require.LessOrEqual(t, len(raw), DiagnosticMaxBytes)
	require.NotContains(t, string(raw), canary)
	var bundle DiagnosticBundle
	require.NoError(t, json.Unmarshal(raw, &bundle))
	require.Equal(t, 1, bundle.Version)
	require.Len(t, bundle.Dependencies, 2)
	require.Equal(t, "unavailable", bundle.Dependencies[0].Status)
	require.Equal(t, "check_failed", bundle.Dependencies[0].Reason)
	require.Equal(t, "healthy", bundle.Dependencies[1].Status)
	require.Contains(t, bundle.Unavailable, "schema")
	require.Contains(t, bundle.Unavailable, "operations")
	require.Contains(t, bundle.Unavailable, "exporters")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = service.Bundle(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestDiagnosticBundleReportsCompatibleAuthorityAndDisabledExporters(t *testing.T) {
	var exporters *observability.OTLP
	service := NewDiagnosticService(DiagnosticPresence{}, []DiagnosticCheck{{Name: "authority", Check: func(context.Context) error { return nil }}}, nil, exporters, AuthorityBootstrap{
		Mode: AuthorityActive,
		Marker: &domain.CompatibilityMarker{
			MarkerKind: domain.MigrationMarkerKindCutover,
			Version:    CutoverMarkerVersion,
			Status:     domain.MigrationMarkerCompatible,
		},
	})
	raw, err := service.Bundle(context.Background())
	require.NoError(t, err)
	var bundle DiagnosticBundle
	require.NoError(t, json.Unmarshal(raw, &bundle))
	require.Equal(t, "active", bundle.AuthorityStatus)
	require.Equal(t, "compatible", bundle.SchemaStatus)
	require.False(t, bundle.Exporters.Traces.Enabled)
	require.False(t, bundle.Exporters.Metrics.Enabled)
	require.Equal(t, observability.OTLPSpanQueueSize, bundle.Exporters.QueueCapacity)
	require.NotContains(t, bundle.Unavailable, "authority")
	require.NotContains(t, bundle.Unavailable, "schema")
}

func TestDiagnosticBundleRetainsUnavailableSectionsOnInternalDeadline(t *testing.T) {
	service := NewDiagnosticService(DiagnosticPresence{}, []DiagnosticCheck{{Name: "postgres", Check: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}}, nil, nil, AuthorityBootstrap{})
	raw, err := service.Bundle(context.Background())
	require.NoError(t, err)
	var bundle DiagnosticBundle
	require.NoError(t, json.Unmarshal(raw, &bundle))
	require.Equal(t, []DiagnosticDependency{{Name: "postgres", Status: "unavailable", Reason: "check_failed"}}, bundle.Dependencies)
	require.Contains(t, bundle.Unavailable, "postgres")
	require.Contains(t, bundle.Unavailable, "operations")
	caller, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancel()
	_, err = service.Bundle(caller)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestRuntimeBuildVersionAndDiagnosticBundle(t *testing.T) {
	original := BuildVersion
	t.Cleanup(func() { BuildVersion = original })
	for _, test := range []struct{ name, stamp, want string }{
		{"release", "v2.8.1-rc.2", "v2.8.1-rc.2"},
		{"preview", "test-956", "test-956"},
		{"maximum", strings.Repeat("a", 128), strings.Repeat("a", 128)},
		{"empty", "", "development"},
		{"control", "v2.8.1\n", "development"},
		{"oversized", strings.Repeat("a", 129), "development"},
		{"development", "development", "development"},
	} {
		t.Run(test.name, func(t *testing.T) {
			BuildVersion = test.stamp
			require.Equal(t, test.want, RuntimeBuildVersion())
			raw, err := NewDiagnosticService(DiagnosticPresence{}, nil, nil, nil, AuthorityBootstrap{}).Bundle(context.Background())
			require.NoError(t, err)
			var bundle DiagnosticBundle
			require.NoError(t, json.Unmarshal(raw, &bundle))
			require.Equal(t, test.want, bundle.BuildVersion)
		})
	}
}
