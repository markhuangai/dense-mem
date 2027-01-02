package dto

import "time"

type RecallRequest struct {
	Query            string     `query:"query" validate:"required,max=512"`
	Limit            int        `query:"limit" validate:"min=0,max=50"`
	KnownAt          *time.Time `query:"known_at"`
	KnownEvidenceIDs []string   `query:"known_evidence_ids" validate:"max=200,unique,dive,uuid"`
}
