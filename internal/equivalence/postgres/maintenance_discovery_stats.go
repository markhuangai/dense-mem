package postgres

import (
	"context"

	group "github.com/markhuangai/dense-mem/internal/equivalence/contract"
)

type maintenanceDiscoveryStatsKey struct{}

type maintenanceDiscoveryStats struct {
	counts          group.MaintenanceDiscoveryCounts
	markerExpansion bool
	refreshed       map[string]bool
}

func newMaintenanceDiscoveryStats() *maintenanceDiscoveryStats {
	return &maintenanceDiscoveryStats{refreshed: map[string]bool{}}
}

func discoveryStats(ctx context.Context) *maintenanceDiscoveryStats {
	stats, _ := ctx.Value(maintenanceDiscoveryStatsKey{}).(*maintenanceDiscoveryStats)
	return stats
}

func recordMaintenanceMatches(ctx context.Context, count int) {
	if stats := discoveryStats(ctx); stats != nil {
		stats.counts.EnumeratedMatches += count
	}
}

func recordMaintenanceSource(ctx context.Context, handle group.SourceHandle) {
	if stats := discoveryStats(ctx); stats != nil {
		stats.refreshed[group.SourceKey(handle)] = true
		stats.counts.RefreshedSources = len(stats.refreshed)
	}
}
