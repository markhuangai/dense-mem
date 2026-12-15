package contract

import "encoding/json"

type TransferDocument struct {
	Kind             string          `json:"kind"`
	TeamID           string          `json:"team_id"`
	OwnerID          string          `json:"owner_id"`
	SpaceID          string          `json:"space_id"`
	Generation       int64           `json:"generation"`
	SourceID         string          `json:"source_id"`
	SourceVersion    int64           `json:"source_version"`
	SourceTable      string          `json:"source_table"`
	SourceKey        json.RawMessage `json:"source_key"`
	SearchDocumentID string          `json:"search_document_id"`
	Text             string          `json:"text"`
	Hash             string          `json:"hash"`
	Current          bool            `json:"current"`
	Private          bool            `json:"private"`
}
