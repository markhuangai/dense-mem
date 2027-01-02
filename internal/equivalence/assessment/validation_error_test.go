package assessment

import (
	"encoding/json"
	"testing"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"

	"github.com/markhuangai/dense-mem/internal/assessor"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
	"github.com/stretchr/testify/require"
)

type correctionFeedback struct {
	ValidationErrors []assessor.SemanticValidationError `json:"validation_errors"`
	Instruction      string                             `json:"instruction"`
}

func correctionMessages(feedback correctionFeedback) string {
	return (&assessor.SemanticAssessmentResponseValidationError{Errors: feedback.ValidationErrors}).Error()
}

func requireCorrectionErrors(t *testing.T, err error, actual []assessor.SemanticValidationError) {
	t.Helper()
	var rejected *assessor.SemanticAssessmentResponseValidationError
	require.ErrorAs(t, err, &rejected)
	expected, marshalErr := json.Marshal(jsonstrict.BoundIssues(rejected.Errors))
	require.NoError(t, marshalErr)
	encoded, marshalErr := json.Marshal(actual)
	require.NoError(t, marshalErr)
	require.JSONEq(t, string(expected), string(encoded))
}

func requireValidation(t *testing.T, err error, stage, code, family string, responses ...Response) contract.AssessmentValidation {
	t.Helper()
	var rejected *assessor.SemanticAssessmentResponseValidationError
	require.ErrorAs(t, err, &rejected)
	request, response := assessmentFixture()
	if len(responses) > 0 {
		response = responses[0]
	}
	diagnostic := validationDiagnostic(stage, err, request, response)
	require.NotNil(t, diagnostic)
	require.True(t, diagnostic.Valid(), "%+v", diagnostic)
	require.Equal(t, stage, diagnostic.Stage)
	require.Equal(t, code, diagnostic.Code)
	require.Equal(t, family, diagnostic.FieldFamily)
	return *diagnostic
}

func TestEquivalenceOnlyWireResponse(t *testing.T) {
	request, response := assessmentFixture()
	raw, err := json.Marshal(response)
	require.NoError(t, err)
	decoded, err := Decode(string(raw))
	require.NoError(t, err)
	require.NoError(t, ValidateModelResponse(request, decoded))
	for _, reply := range []string{
		`{"request_id":"request","definitions":[],"items":[],"equivalence":[{"ref":"pair","relation":"equivalent","extra":1}]}`,
		`{"request_id":"request","definitions":[{}],"items":[],"equivalence":[{"ref":"pair","relation":"equivalent"}]}`,
		`{"request_id":"request","definitions":[],"items":[{}],"equivalence":[{"ref":"pair","relation":"equivalent"}]}`,
		`{"request_id":"request","definitions":[],"items":[],"equivalence":null}`,
		`{"request_id":"request","definitions":[],"items":[],"equivalence":[{"ref":"pair"}]}`,
		`{"request_id":"request","definitions":[],"items":[],"equivalence":[],"equivalence":[]}`,
	} {
		value, err := Decode(reply)
		if err == nil {
			err = ValidateModelResponse(request, value)
		}
		require.Error(t, err, reply)
	}
}
