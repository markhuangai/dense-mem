package assessment

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/markhuangai/dense-mem/internal/jsonstrict"

	"github.com/markhuangai/dense-mem/internal/assessor"
	contract "github.com/markhuangai/dense-mem/internal/equivalence/contract"
)

const EquivalenceSchemaName = "evidence_equivalence_v1"

type Item struct {
	Ref      string              `json:"ref"`
	Kind     contract.SourceKind `json:"kind"`
	Text     string              `json:"text"`
	OwnerRef string              `json:"owner_ref"`
	Context  map[string]string   `json:"context"`
}

type Pair struct {
	Ref              string `json:"ref"`
	LeftRef          string `json:"left_ref"`
	RightRef         string `json:"right_ref"`
	RequiredRelation string `json:"required_relation"`
}

type Request struct {
	// Proposal is internal. A complete screening answer never authorizes publication.
	Proposal        bool   `json:"-"`
	SeedRef         string `json:"-"`
	EquivalenceOnly bool   `json:"equivalence_only,omitempty"`
	RequestID       string `json:"request_id"`
	Items           []Item `json:"items"`
	Pairs           []Pair `json:"pairs"`
}

type Equivalence struct {
	Ref      string `json:"ref"`
	Relation string `json:"relation"`
}

type Response struct {
	RequestID string `json:"request_id"`
	// The v1 wire contract requires both arrays and disallows entries.
	Definitions []struct{}    `json:"definitions"`
	Items       []struct{}    `json:"items"`
	Equivalence []Equivalence `json:"equivalence"`
}

func (request Request) questions() Request {
	questions := Request{RequestID: request.RequestID}
	for _, pair := range request.Pairs {
		if pair.RequiredRelation == "" {
			questions.Pairs = append(questions.Pairs, pair)
		}
	}
	return questions
}

func (request Request) withServerDecisions(response Response) Response {
	pairs := make(map[string]Equivalence, len(response.Equivalence))
	for _, decision := range response.Equivalence {
		pairs[decision.Ref] = decision
	}
	response.Equivalence = make([]Equivalence, 0, len(request.Pairs))
	for _, pair := range request.Pairs {
		decision := pairs[pair.Ref]
		if pair.RequiredRelation != "" {
			decision = Equivalence{Ref: pair.Ref, Relation: pair.RequiredRelation}
		}
		response.Equivalence = append(response.Equivalence, decision)
	}
	return response
}

func Decode(raw string) (Response, error) {
	if len(raw) > contract.MaxPublicationBytes {
		return Response{}, validationResult([]assessor.SemanticValidationError{validationIssue("response", "strict_json", "JSON input exceeds %d bytes", contract.MaxPublicationBytes)}, nil)
	}
	fields, errs := jsonstrict.ValidateResponseObject([]byte(raw), "", []string{"request_id", "definitions", "items", "equivalence"}, nil, nil)
	for _, section := range []struct {
		name   string
		fields []string
	}{
		{"definitions", nil},
		{"items", nil},
		{"equivalence", []string{"ref", "relation"}},
	} {
		if value, ok := fields[section.name]; ok && !bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			errs = append(errs, jsonstrict.ValidateResponseArrayObjects(value, section.name, section.fields, nil, nil)...)
		}
	}
	for i := range errs {
		if errs[i].Field == "" {
			errs[i].Field = "response"
		}
		switch errs[i].Message {
		case "is required", "must not be null":
			errs[i].Code = "missing_field"
		case "must be an array":
			errs[i].Code = "array_decode"
		default:
			errs[i].Code = "strict_json"
		}
	}
	if len(errs) > 0 {
		return Response{}, validationResult(errs, nil)
	}
	var response Response
	decode := func(raw json.RawMessage, path string, target any) {
		if err := json.Unmarshal(raw, target); err != nil {
			issue := jsonstrict.ResponseJSONValidationError(err, path)
			issue.Code = "strict_json"
			issue.Message += fmt.Sprintf("; %v; offending item: %s", err, raw)
			errs = append(errs, issue)
		}
	}
	decode(fields["request_id"], "request_id", &response.RequestID)
	decode(fields["definitions"], "definitions", &response.Definitions)
	decode(fields["items"], "items", &response.Items)
	decode(fields["equivalence"], "equivalence", &response.Equivalence)
	if len(errs) > 0 {
		return Response{}, validationResult(errs, nil)
	}
	return response, nil
}

func Validate(request Request, response Response) error {
	return validateDecisions(request, request, response)
}

func ValidateModelResponse(request Request, response Response) error {
	return validateDecisions(request, request.questions(), response)
}

func validateDecisions(request, questions Request, response Response) error {
	var errs []assessor.SemanticValidationError

	if response.RequestID != request.RequestID {
		errs = append(errs, validationIssue("request_id", "request_id_mismatch", "must equal %q; received %q", request.RequestID, response.RequestID))
	}
	if response.Equivalence == nil {
		errs = append(errs, validationIssue("equivalence", "missing_array", "equivalence must be an array"))
	}
	if response.Definitions == nil || len(response.Definitions) != 0 {
		errs = append(errs, validationIssue("definitions", "empty_array_required", "definitions must be an empty array"))
	}
	if response.Items == nil || len(response.Items) != 0 {
		errs = append(errs, validationIssue("items", "empty_array_required", "items must be an empty array"))
	}
	groups := []assessor.SemanticAssessmentEvidenceEquivalenceCandidateGroup{}
	choices := []assessor.SemanticAssessmentEvidenceEquivalenceResult{}
	pairs := map[string]Pair{}
	pairRefs := []string{}
	for _, pair := range questions.Pairs {
		pairs[pair.Ref] = pair
		pairRefs = append(pairRefs, pair.Ref)
		groups = append(groups, assessor.SemanticAssessmentEvidenceEquivalenceCandidateGroup{EvidenceID: pair.Ref, Candidates: []assessor.SemanticAssessmentEvidenceEquivalenceCandidate{{EvidenceID: "equivalent", Content: "complete meaning equivalence"}}})
	}
	equivalent := map[string]bool{}
	for _, pair := range request.Pairs {
		if pair.RequiredRelation == "equivalent" {
			equivalent[pairKey(pair.LeftRef, pair.RightRef)] = true
		}
	}
	for i, decision := range response.Equivalence {
		path := fmt.Sprintf("equivalence[%d]", i)
		pair, ok := pairs[decision.Ref]
		if !ok {
			errs = append(errs, validationIssue(path+".ref", "equivalence_ref", "pair ref %q is outside the requested pair allowlist", decision.Ref))
		}
		choice := assessor.SemanticAssessmentEvidenceEquivalenceResult{EvidenceID: decision.Ref, Action: "new"}
		switch decision.Relation {
		case "equivalent":
			value := "equivalent"
			choice.Action = "reuse"
			choice.CandidateEvidenceID = &value
			if ok {
				equivalent[pairKey(pair.LeftRef, pair.RightRef)] = true
			}
		case "distinct", "ambiguous":
		default:
			errs = append(errs, validationIssue(path+".relation", "equivalence_relation", "pair %q relation must be equivalent, distinct or ambiguous; received %q", decision.Ref, decision.Relation))
		}
		if ok && pair.RequiredRelation != "" && decision.Relation != pair.RequiredRelation {
			errs = append(errs, validationIssue(path+".relation", "equivalence_required_relation", "pair %q contradicts fixed relationship: must equal required_relation %q; received %q", decision.Ref, pair.RequiredRelation, decision.Relation))
		}
		choices = append(choices, choice)
	}
	coverageErrors := assessor.ValidateEvidenceEquivalenceResults(groups, choices)
	if len(coverageErrors) > 0 {
		received, _ := json.Marshal(response.Equivalence)
		errs = append(errs, validationIssue("equivalence", "equivalence_coverage", "return exactly one decision per requested pair ref %q, including distinct and ambiguous pairs; duplicate pair refs are not allowed; received %s", pairRefs, received))
		for _, issue := range coverageErrors {
			field := strings.ReplaceAll(strings.ReplaceAll(issue.Field, "evidence_equivalence_results", "equivalence"), ".evidence_id", ".ref")
			errs = append(errs, validationIssue(field, "equivalence_coverage", "%s", issue.Message))
		}
	} else if !request.Proposal {
	transitivity:
		for _, a := range request.Items {
			for _, b := range request.Items {
				for _, c := range request.Items {
					if a.Ref != c.Ref && equivalent[pairKey(a.Ref, b.Ref)] && equivalent[pairKey(b.Ref, c.Ref)] && !equivalent[pairKey(a.Ref, c.Ref)] {
						errs = append(errs, validationIssue("equivalence", "equivalence_transitivity", "equivalence is not transitive: items %q and %q, and %q and %q, are equivalent but %q and %q are not", a.Ref, b.Ref, b.Ref, c.Ref, a.Ref, c.Ref))
						break transitivity
					}
				}
			}
		}
	}
	return validationResult(errs, nil)
}

func pairKey(left, right string) string {
	if left > right {
		left, right = right, left
	}
	return left + ":" + right
}

func ResponseSchema(requestID string) map[string]any {
	ref := map[string]any{"type": "string", "maxLength": 64}
	empty := map[string]any{"type": "array", "maxItems": 0, "items": map[string]any{"type": "string"}}
	pair := closedObject(map[string]any{"ref": ref, "relation": map[string]any{"type": "string", "enum": []string{"equivalent", "distinct", "ambiguous"}}})
	return closedObject(map[string]any{"request_id": map[string]any{"type": "string", "enum": []string{requestID}}, "definitions": empty, "items": empty, "equivalence": map[string]any{"type": "array", "maxItems": 190, "items": pair}})
}

func closedObject(properties map[string]any) map[string]any {
	required := []string{}
	for key := range properties {
		required = append(required, key)
	}
	sort.Strings(required)
	return map[string]any{"type": "object", "additionalProperties": false, "properties": properties, "required": required}
}
