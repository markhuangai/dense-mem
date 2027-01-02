package contract

import (
	"strconv"
)

type PublicationRejection struct {
	Cause    error  `json:"-"`
	Reason   string `json:"reason"`
	RecordID string `json:"record_id,omitempty"`
	Expected string `json:"expected,omitempty"`
	Observed string `json:"observed,omitempty"`
}

func (e *PublicationRejection) Error() string { return e.Cause.Error() }
func (e *PublicationRejection) Unwrap() error { return e.Cause }

func PublicationVersionRejection(reason, id string, expected, observed int64) error {
	return &PublicationRejection{Cause: ErrConflict, Reason: reason, RecordID: id, Expected: strconv.FormatInt(expected, 10), Observed: strconv.FormatInt(observed, 10)}
}
