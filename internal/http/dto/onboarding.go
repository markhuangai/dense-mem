package dto

import (
	"encoding/json"
	"errors"
)

// OnboardingProviderTestRequest admits an explicit empty JSON object only.
type OnboardingProviderTestRequest struct{}

func (*OnboardingProviderTestRequest) UnmarshalJSON(data []byte) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(data, &object); err != nil || object == nil || len(object) != 0 {
		return errors.New("expected an empty JSON object")
	}
	return nil
}
