package evalharness

import (
	"bytes"
	"encoding/json"
	"errors"
	"github.com/markhuangai/dense-mem/internal/jsonstrict"
	"strings"
)

// New fields are optional but not nullable; absent legacy fields keep their exact representation.
func decodeOptionalRerank(raw []byte, out any) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for k, v := range fields {
		if strings.EqualFold(k, "rerank_unavailable") && (k != "rerank_unavailable" || bytes.Equal(v, []byte("null")) || bytes.Equal(v, []byte(`""`))) {
			return errors.New("ambiguous rerank disposition")
		}
		if strings.EqualFold(k, "rerank_partial") && (k != "rerank_partial" || bytes.Equal(v, []byte("null"))) {
			return errors.New("ambiguous partial rerank proof")
		}
		if strings.EqualFold(k, "rerank") && (k != "rerank" || bytes.Equal(v, []byte("null"))) {
			return errors.New("ambiguous rerank measurement")
		}
	}
	return jsonstrict.Decode(bytes.NewReader(raw), out, 16<<20)
}
func (s *CaseScore) UnmarshalJSON(raw []byte) error {
	type plain CaseScore
	var x plain
	if e := decodeOptionalRerank(raw, &x); e != nil {
		return e
	}
	*s = CaseScore(x)
	return nil
}
func (m *trialMeasurement) UnmarshalJSON(raw []byte) error {
	type plain trialMeasurement
	var x plain
	if e := decodeOptionalRerank(raw, &x); e != nil {
		return e
	}
	*m = trialMeasurement(x)
	return nil
}
func (m *RerankMeasurement) UnmarshalJSON(raw []byte) error {
	type plain RerankMeasurement
	var x plain
	if e := jsonstrict.Decode(bytes.NewReader(raw), &x, 16<<20); e != nil {
		return e
	}
	want, e := json.Marshal(x)
	if e != nil || !ExactRerankJSONShape(raw, want) {
		return errors.New("incomplete rerank measurement shape")
	}
	*m = RerankMeasurement(x)
	return nil
}

func (m *RerankPartialMeasurement) UnmarshalJSON(raw []byte) error {
	type plain RerankPartialMeasurement
	var x plain
	if err := jsonstrict.Decode(bytes.NewReader(raw), &x, 16<<20); err != nil {
		return err
	}
	want, err := json.Marshal(x)
	if err != nil || !ExactRerankJSONShape(raw, want) {
		return errors.New("incomplete partial rerank proof shape")
	}
	*m = RerankPartialMeasurement(x)
	return nil
}

// Older timings keep their reader contract. In v2 the presence of each
// exported numeric field is evidence: an omitted/null duration is not zero.
func (t *TrialTiming) UnmarshalJSON(raw []byte) error {
	type plain TrialTiming
	var x plain
	if err := jsonstrict.Decode(bytes.NewReader(raw), &x, 16<<20); err != nil {
		return err
	}
	if x.Version == 2 {
		want, err := json.Marshal(x)
		if err != nil || !ExactRerankJSONShape(raw, want) {
			return errors.New("incomplete rerank timing shape")
		}
	}
	*t = TrialTiming(x)
	return nil
}

// ExactRerankJSONShape rejects missing scalars, aliased keys, null masquerading as zero and padded fixed arrays.
func ExactRerankJSONShape(a, b []byte) bool {
	var x, y any
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && sameRerankShape(x, y)
}
func sameRerankShape(a, b any) bool {
	switch v := b.(type) {
	case map[string]any:
		x, ok := a.(map[string]any)
		if !ok || len(v) != len(x) {
			return false
		}
		for k, w := range v {
			u, ok := x[k]
			if !ok || !sameRerankShape(u, w) {
				return false
			}
		}
		return true
	case []any:
		x, ok := a.([]any)
		if !ok || len(v) != len(x) {
			return false
		}
		for i, w := range v {
			if !sameRerankShape(x[i], w) {
				return false
			}
		}
		return true
	case nil:
		return a == nil
	case string:
		_, ok := a.(string)
		return ok
	case bool:
		_, ok := a.(bool)
		return ok
	case float64:
		_, ok := a.(float64)
		return ok
	}
	return false
}
