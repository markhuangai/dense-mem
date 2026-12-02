package postgres

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

func VectorLiteral(values []float32) (string, error) {
	if len(values) == 0 {
		return "", errors.New("embedding is required")
	}
	parts := make([]string, len(values))
	for index, value := range values {
		number := float64(value)
		if math.IsNaN(number) || math.IsInf(number, 0) {
			return "", fmt.Errorf("embedding contains non-finite value at index %d", index)
		}
		parts[index] = strconv.FormatFloat(number, 'g', -1, 32)
	}
	return "[" + strings.Join(parts, ",") + "]", nil
}
