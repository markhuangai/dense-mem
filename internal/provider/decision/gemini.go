package decisionprovider

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/markhuangai/dense-mem/internal/modelprovider"
)

var geminiQuestionKey = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var errGeminiBlocked = errors.New("decision input blocked by Gemini")

func validateGeminiQuestion(question modelprovider.DecisionQuestion) error {
	if !geminiQuestionKey.MatchString(question.Name) {
		return fmt.Errorf("invalid Gemini question key")
	}
	for _, option := range question.Choices {
		key := option.Value
		if key == "" || len(key) > 512 || !utf8.ValidString(key) || utf8.RuneCountInString(key) > 128 || strings.TrimSpace(key) != key {
			return fmt.Errorf("invalid Gemini choice key")
		}
		for _, r := range key {
			if unicode.IsControl(r) || r != ' ' && unicode.IsSpace(r) {
				return fmt.Errorf("invalid whitespace or control in Gemini choice key")
			}
		}
	}
	return nil
}

func geminiSafetyError(body []byte) bool {
	var response struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if strict(body, &response) != nil {
		return false
	}
	switch response.Error.Code {
	case "safety", "prohibited_content", "blocklist", "image_safety", "content_blocked":
		return true
	}
	return false
}

func decodeGeminiEnvelope(body []byte) (json.RawMessage, string, *modelprovider.DecisionUsage, error) {
	var envelope struct {
		Answers  json.RawMessage `json:"answers"`
		Usage    json.RawMessage `json:"usage"`
		Feedback *struct {
			Reason  string `json:"block_reason"`
			Message string `json:"block_reason_message"`
		} `json:"prompt_feedback"`
	}
	if err := strict(body, &envelope); err != nil {
		return nil, "", nil, err
	}
	usage, err := geminiUsage(envelope.Usage)
	if err != nil {
		return nil, "", nil, err
	}
	if envelope.Feedback != nil && envelope.Feedback.Reason != "" {
		var answers map[string]json.RawMessage
		if envelope.Answers != nil && (json.Unmarshal(envelope.Answers, &answers) != nil || answers == nil || len(answers) != 0) {
			return nil, "", usage, fmt.Errorf("blocked Gemini prompt returned conflicting answers")
		}
		return nil, "", usage, errGeminiBlocked
	}
	// The Decisions response carries no resolved model identity.
	return envelope.Answers, "", usage, nil
}

func geminiUsage(raw json.RawMessage) (*modelprovider.DecisionUsage, error) {
	if raw == nil {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	var usage modelprovider.DecisionUsage
	for key, counter := range map[string]*int{"total_input_tokens": &usage.InputTokens, "total_output_tokens": &usage.OutputTokens} {
		value := fields[key]
		if bytes.Equal(value, []byte("null")) || json.Unmarshal(value, counter) != nil || *counter < 0 {
			return nil, fmt.Errorf("invalid Gemini %s", key)
		}
	}
	if usage.OutputTokens != 0 {
		return nil, fmt.Errorf("unexpected Gemini decision output tokens")
	}
	for key, value := range fields {
		if bytes.Equal(value, []byte("null")) {
			return nil, fmt.Errorf("null Gemini usage field %q", key)
		}
		switch key {
		case "total_input_tokens", "total_output_tokens":
			continue
		case "total_tokens", "initial_input_tokens", "total_cached_tokens", "total_thought_tokens", "total_tool_use_tokens":
			var count int
			if json.Unmarshal(value, &count) != nil || count < 0 {
				return nil, fmt.Errorf("invalid Gemini %s", key)
			}
			switch key {
			case "total_tokens":
				if count != usage.InputTokens {
					return nil, fmt.Errorf("inconsistent Gemini total tokens")
				}
			case "initial_input_tokens":
				if count > usage.InputTokens {
					return nil, fmt.Errorf("inconsistent Gemini initial input")
				}
			default:
				if count != 0 {
					return nil, fmt.Errorf("unexpected Gemini %s", key)
				}
			}
		case "input_tokens_by_modality", "output_tokens_by_modality", "cached_tokens_by_modality", "tool_use_tokens_by_modality":
			var counts []struct {
				Modality string `json:"modality"`
				Tokens   *int   `json:"tokens"`
			}
			if err := strict(value, &counts); err != nil {
				return nil, err
			}
			remaining := 0
			if key == "input_tokens_by_modality" {
				remaining = usage.InputTokens
			}
			seen := make(map[string]bool)
			for _, count := range counts {
				switch count.Modality {
				case "text", "image", "video", "audio", "document":
				default:
					return nil, fmt.Errorf("unknown Gemini token modality")
				}
				if seen[count.Modality] || count.Tokens == nil || *count.Tokens < 0 || *count.Tokens > remaining || count.Modality != "text" && *count.Tokens != 0 {
					return nil, fmt.Errorf("invalid Gemini modality count")
				}
				seen[count.Modality] = true
				remaining -= *count.Tokens
			}
			if remaining != 0 {
				return nil, fmt.Errorf("inconsistent Gemini modality total")
			}
		case "grounding_tool_count":
			var tools []struct {
				Type  string `json:"type"`
				Count *int   `json:"count"`
			}
			if err := strict(value, &tools); err != nil {
				return nil, err
			}
			for _, tool := range tools {
				if (tool.Type != "google_search" && tool.Type != "google_maps") || tool.Count == nil || *tool.Count != 0 {
					return nil, fmt.Errorf("unexpected Gemini grounding tool usage")
				}
			}
		default:
			return nil, fmt.Errorf("unknown Gemini usage field %q", key)
		}
	}
	return &usage, nil
}

func validateGeminiConfidence(model string, answers map[string]modelprovider.DecisionAnswer) error {
	for name, answer := range answers {
		if answer.Confidence == nil {
			return fmt.Errorf("missing Gemini confidence for %q", name)
		}
		var expected float64
		switch answer.Type {
		case modelprovider.DecisionPredicate:
			p := *answer.Probability
			if model == "gemini-decision-1" && (p < 0.01 || p > 0.99) {
				return fmt.Errorf("probability for Gemini Decision 1 outside [0.01,0.99] for %q", name)
			}
			expected = math.Max(p, 1-p)
		case modelprovider.DecisionChoice:
			expected = answer.Probabilities[answer.Choice]
		case modelprovider.DecisionScore:
			// Decision 2 reports spread-aware confidence independently of the winning level.
			if model == "gemini-decision-2" {
				continue
			}
			for _, probability := range answer.Probabilities {
				expected = max(expected, probability)
			}
		}
		if math.Abs(*answer.Confidence-expected) > 0.001 {
			return fmt.Errorf("inconsistent Gemini confidence for %q", name)
		}
	}
	return nil
}
