package semanticwrite

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/markhuangai/dense-mem/internal/domain"
	semanticcontract "github.com/markhuangai/dense-mem/internal/semanticwrite/contract"
)

const MaxDocuments = domain.MaxEmbeddingBatchDocuments

var (
	ErrInvalidPlan             = errors.New("semantic write: invalid embedding plan")
	ErrProviderUnavailable     = errors.New("semantic write: embedding provider unavailable")
	ErrProviderResponseInvalid = errors.New("semantic write: embedding provider response invalid")
	ErrProviderTimeout         = errors.New("semantic write: embedding provider timed out")
)

type FailureReason string

const (
	ReasonProviderUnavailable FailureReason = "provider_unavailable"
	ReasonContractMismatch    FailureReason = "provider_contract_mismatch"
	ReasonProviderCall        FailureReason = "provider_call_failed"
	ReasonInvalidResponse     FailureReason = "provider_response_invalid"
)

// ExecutionError keeps diagnostic causes separate from bounded public text.
type ExecutionError struct {
	Reason FailureReason
	Kind   error
	Cause  error
}

func (e *ExecutionError) Error() string {
	if e.Reason == ReasonProviderCall && e.Kind == ErrProviderUnavailable {
		return e.Kind.Error() + ": provider call failed"
	}
	return e.Kind.Error()
}
func (e *ExecutionError) Unwrap() []error {
	if e.Cause == nil {
		return []error{e.Kind}
	}
	return []error{e.Kind, e.Cause}
}

// Document is one rendered search document. Hash is the canonical document
// identity used to associate the provider result with its planned source.
type Document = semanticcontract.Document
type Fence = semanticcontract.Fence
type Plan = semanticcontract.Plan
type Embedding = semanticcontract.Embedding
type IndexedEmbedding = semanticcontract.IndexedEmbedding
type Result = semanticcontract.Result
type BatchProvider = semanticcontract.BatchProvider

type Executor struct {
	provider BatchProvider
}

func NewExecutor(provider BatchProvider) *Executor {
	return &Executor{provider: provider}
}

// Execute performs at most one provider call. An empty plan is a valid
// not-required path and therefore does not call the provider.
func (e *Executor) Execute(ctx context.Context, plan Plan) (Result, error) {
	result := Result{Fence: plan.Fence, Model: plan.Fence.Model, Embeddings: []Embedding{}}
	if len(plan.Documents) == 0 {
		return result, nil
	}
	if err := validatePlan(plan); err != nil {
		return Result{}, err
	}
	if e == nil || e.provider == nil {
		return Result{}, &ExecutionError{Reason: ReasonProviderUnavailable, Kind: ErrProviderUnavailable}
	}
	if !e.provider.IsAvailable() {
		return Result{}, &ExecutionError{Reason: ReasonProviderUnavailable, Kind: ErrProviderUnavailable}
	}
	if model := strings.TrimSpace(e.provider.ModelName()); model != plan.Fence.Model {
		return Result{}, &ExecutionError{Reason: ReasonContractMismatch, Kind: ErrProviderResponseInvalid}
	}
	if dimensions := e.provider.Dimensions(); dimensions != plan.Fence.Dimensions {
		return Result{}, &ExecutionError{Reason: ReasonContractMismatch, Kind: ErrProviderResponseInvalid}
	}

	texts := make([]string, 0, len(plan.Documents))
	for _, document := range plan.Documents {
		texts = append(texts, document.Text)
	}
	providerCtx, cancel := context.WithTimeout(ctx, plan.Timeout)
	defer cancel()
	if err := providerCtx.Err(); err != nil {
		return Result{}, providerContextError(ctx, providerCtx, err)
	}
	vectors, model, err := e.provider.EmbedBatch(providerCtx, texts)
	if err != nil {
		if providerCtx.Err() != nil {
			contextErr := providerContextError(ctx, providerCtx, providerCtx.Err())
			// Headers can establish a rejection or backoff before the body
			// times out. Keep that evidence unless the caller canceled.
			if contextErr == ErrProviderTimeout && providerHTTPFailure(err) {
				return Result{}, &ExecutionError{Reason: ReasonProviderCall, Kind: contextErr, Cause: err}
			}
			return Result{}, contextErr
		}
		var executionError *ExecutionError
		if errors.As(err, &executionError) {
			return Result{}, err
		}
		kind := ErrProviderUnavailable
		if errors.Is(err, ErrProviderResponseInvalid) {
			kind = ErrProviderResponseInvalid
		}
		if errors.Is(err, ErrProviderTimeout) {
			kind = ErrProviderTimeout
		}
		return Result{}, &ExecutionError{Reason: ReasonProviderCall, Kind: kind, Cause: err}
	}
	if err := providerCtx.Err(); err != nil {
		return Result{}, providerContextError(ctx, providerCtx, err)
	}
	if model != plan.Fence.Model {
		return Result{}, &ExecutionError{Reason: ReasonInvalidResponse, Kind: ErrProviderResponseInvalid}
	}
	if len(vectors) != len(plan.Documents) {
		return Result{}, &ExecutionError{Reason: ReasonInvalidResponse, Kind: ErrProviderResponseInvalid}
	}

	result.Embeddings = make([]Embedding, len(plan.Documents))
	seenIndices := make(map[int]struct{}, len(vectors))
	for responseIndex, item := range vectors {
		if item.Index < 0 || item.Index >= len(plan.Documents) {
			return Result{}, &ExecutionError{Reason: ReasonInvalidResponse, Kind: ErrProviderResponseInvalid}
		}
		if _, ok := seenIndices[item.Index]; ok || item.Index != responseIndex {
			return Result{}, &ExecutionError{Reason: ReasonInvalidResponse, Kind: ErrProviderResponseInvalid}
		}
		seenIndices[item.Index] = struct{}{}
		if err := validateVector(item.Vector, plan.Fence.Dimensions); err != nil {
			return Result{}, &ExecutionError{Reason: ReasonInvalidResponse, Kind: ErrProviderResponseInvalid}
		}
		result.Embeddings[responseIndex] = Embedding{
			DocumentHash: plan.Documents[item.Index].Hash,
			Vector:       append([]float32(nil), item.Vector...),
		}
	}
	return result, nil
}

func providerContextError(parent, child context.Context, childErr error) error {
	if parentErr := parent.Err(); parentErr != nil {
		if errors.Is(parentErr, context.Canceled) {
			return parentErr
		}
		if errors.Is(parentErr, context.DeadlineExceeded) {
			parentDeadline, parentHasDeadline := parent.Deadline()
			childDeadline, childHasDeadline := child.Deadline()
			if !parentHasDeadline || !childHasDeadline || !childDeadline.Before(parentDeadline) {
				return parentErr
			}
		}
	}
	if errors.Is(childErr, context.Canceled) {
		return childErr
	}
	if errors.Is(childErr, context.DeadlineExceeded) {
		return ErrProviderTimeout
	}
	return childErr
}

func validatePlan(plan Plan) error {
	if len(plan.Documents) > MaxDocuments {
		return fmt.Errorf("%w: %d documents exceeds limit %d", ErrInvalidPlan, len(plan.Documents), MaxDocuments)
	}
	if plan.Timeout <= 0 {
		return fmt.Errorf("%w: timeout must be positive", ErrInvalidPlan)
	}
	if strings.TrimSpace(plan.Fence.Model) == "" ||
		strings.TrimSpace(plan.Fence.Model) != plan.Fence.Model ||
		plan.Fence.Dimensions <= 0 ||
		strings.TrimSpace(plan.Fence.EmbeddingContractID) == "" ||
		strings.TrimSpace(plan.Fence.EmbeddingContractID) != plan.Fence.EmbeddingContractID ||
		strings.TrimSpace(plan.Fence.SearchGenerationID) == "" ||
		strings.TrimSpace(plan.Fence.SearchGenerationID) != plan.Fence.SearchGenerationID ||
		plan.Fence.SearchGenerationVersion < 1 {
		return fmt.Errorf("%w: complete active search fence is required", ErrInvalidPlan)
	}
	seen := make(map[string]struct{}, len(plan.Documents))
	for index, document := range plan.Documents {
		hash := strings.TrimSpace(document.Hash)
		if hash == "" || hash != document.Hash || strings.TrimSpace(document.Text) == "" {
			return fmt.Errorf("%w: document %d requires hash and text", ErrInvalidPlan, index)
		}
		if _, ok := seen[hash]; ok {
			return fmt.Errorf("%w: document hash %q is duplicated", ErrInvalidPlan, hash)
		}
		seen[hash] = struct{}{}
	}
	return nil
}

func validateVector(vector []float32, dimensions int) error {
	if len(vector) != dimensions {
		return fmt.Errorf("dimensions %d, expected %d", len(vector), dimensions)
	}
	nonzero := false
	for index, value := range vector {
		nonzero = nonzero || value != 0
		f := float64(value)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return fmt.Errorf("non-finite value at index %d", index)
		}
	}
	if !nonzero {
		return errors.New("zero-norm embedding")
	}
	return nil
}
