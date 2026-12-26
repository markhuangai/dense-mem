package domain

import "time"

const (
	V3AuthorityVersion          = "dense-mem.v3.entry.v1"
	V3Fresh                     = "v3_fresh"
	V3Upgrade                   = "v3_upgrade"
	MigrationMarkerKindCutover  = "v2_cutover"
	MigrationMarkerCompatible   = "compatible"
	MigrationMarkerIncompatible = "incompatible"
	MigrationMarkerCorrupt      = "corrupt"
)

type CompatibilityMarker struct {
	MarkerID       string         `json:"marker_id"`
	MarkerKind     string         `json:"marker_kind"`
	Version        string         `json:"version"`
	Status         string         `json:"status"`
	RunID          string         `json:"run_id,omitempty"`
	CorpusHash     string         `json:"corpus_hash,omitempty"`
	GateReportHash string         `json:"gate_report_hash,omitempty"`
	Metadata       map[string]any `json:"metadata,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
}
