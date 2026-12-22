package semanticwrite

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type providerStub struct {
	available bool
	model     string
	dims      int
	vectors   []IndexedEmbedding
	returned  string
	err       error
	calls     int
	texts     []string
}

func (p *providerStub) EmbedBatch(_ context.Context, texts []string) ([]IndexedEmbedding, string, error) {
	p.calls++
	p.texts = append([]string(nil), texts...)
	return p.vectors, p.returned, p.err
}
func (p *providerStub) ModelName() string { return p.model }
func (p *providerStub) Dimensions() int   { return p.dims }
func (p *providerStub) IsAvailable() bool { return p.available }

func validPlan() Plan {
	return Plan{
		Documents: []Document{{Hash: "hash-a", Text: "a"}, {Hash: "hash-b", Text: "b"}},
		Fence: Fence{
			Model: "model", Dimensions: 2, EmbeddingContractID: "contract",
			SearchGenerationID: "generation", SearchGenerationVersion: 1,
		},
		Timeout: time.Second,
	}
}

func validProvider() *providerStub {
	return &providerStub{
		available: true, model: "model", dims: 2, returned: "model",
		vectors: []IndexedEmbedding{{Index: 0, Vector: []float32{1, 2}}, {Index: 1, Vector: []float32{3, 4}}},
	}
}

func TestExecutorAssociatesOrderedVectorsWithHashes(t *testing.T) {
	provider := validProvider()
	result, err := NewExecutor(provider).Execute(context.Background(), validPlan())
	require.NoError(t, err)
	require.Equal(t, 1, provider.calls)
	require.Equal(t, []string{"a", "b"}, provider.texts)
	require.Equal(t, []Embedding{{DocumentHash: "hash-a", Vector: []float32{1, 2}}, {DocumentHash: "hash-b", Vector: []float32{3, 4}}}, result.Embeddings)
	provider.vectors[0].Vector[0] = 99
	require.Equal(t, float32(1), result.Embeddings[0].Vector[0])
}

func TestExecutorRejectsMissingDuplicateUnknownAndOutOfOrderIndices(t *testing.T) {
	cases := []struct {
		name string
		edit func([]IndexedEmbedding) []IndexedEmbedding
	}{
		{"missing index", func(values []IndexedEmbedding) []IndexedEmbedding {
			return []IndexedEmbedding{{Index: 0, Vector: []float32{1, 2}}}
		}},
		{"duplicate index", func(values []IndexedEmbedding) []IndexedEmbedding {
			return []IndexedEmbedding{{Index: 0, Vector: []float32{1, 2}}, {Index: 0, Vector: []float32{3, 4}}}
		}},
		{"unknown index", func(values []IndexedEmbedding) []IndexedEmbedding {
			return []IndexedEmbedding{{Index: 0, Vector: []float32{1, 2}}, {Index: 2, Vector: []float32{3, 4}}}
		}},
		{"out of order", func(values []IndexedEmbedding) []IndexedEmbedding {
			return []IndexedEmbedding{{Index: 1, Vector: []float32{1, 2}}, {Index: 0, Vector: []float32{3, 4}}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := validProvider()
			provider.vectors = tc.edit(provider.vectors)
			_, err := NewExecutor(provider).Execute(context.Background(), validPlan())
			require.ErrorIs(t, err, ErrProviderResponseInvalid)
		})
	}
}

func TestExecutorRejectsMalformedPlansBeforeProvider(t *testing.T) {
	provider := validProvider()
	cases := []struct {
		name string
		plan Plan
	}{
		{"missing fence", Plan{Documents: validPlan().Documents, Timeout: time.Second}},
		{"duplicate hash", func() Plan { plan := validPlan(); plan.Documents[1].Hash = plan.Documents[0].Hash; return plan }()},
		{"non-canonical hash", func() Plan { plan := validPlan(); plan.Documents[0].Hash = " hash-a "; return plan }()},
		{"non-canonical model", func() Plan { plan := validPlan(); plan.Fence.Model = " model "; return plan }()},
		{"non-canonical embedding contract", func() Plan { plan := validPlan(); plan.Fence.EmbeddingContractID = " contract "; return plan }()},
		{"non-canonical search generation", func() Plan { plan := validPlan(); plan.Fence.SearchGenerationID = " generation "; return plan }()},
		{"document limit", func() Plan {
			plan := validPlan()
			plan.Documents = make([]Document, MaxDocuments+1)
			for index := range plan.Documents {
				plan.Documents[index] = Document{Hash: fmt.Sprintf("hash-%d", index), Text: "text"}
			}
			return plan
		}()},
		{"zero search generation version", func() Plan {
			plan := validPlan()
			plan.Fence.SearchGenerationVersion = 0
			return plan
		}()},
		{"blank text", func() Plan { plan := validPlan(); plan.Documents[0].Text = " "; return plan }()},
		{"zero timeout", func() Plan { plan := validPlan(); plan.Timeout = 0; return plan }()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewExecutor(provider).Execute(context.Background(), tc.plan)
			require.ErrorIs(t, err, ErrInvalidPlan)
			require.Zero(t, provider.calls)
		})
	}
}

func TestExecutorAcceptsMaximumDocumentBoundary(t *testing.T) {
	provider := validProvider()
	plan := validPlan()
	plan.Documents = make([]Document, MaxDocuments)
	provider.vectors = make([]IndexedEmbedding, MaxDocuments)
	for index := range plan.Documents {
		plan.Documents[index] = Document{Hash: fmt.Sprintf("hash-%d", index), Text: "text"}
		provider.vectors[index] = IndexedEmbedding{Index: index, Vector: []float32{1, 2}}
	}
	result, err := NewExecutor(provider).Execute(context.Background(), plan)
	require.NoError(t, err)
	require.Len(t, result.Embeddings, MaxDocuments)
	require.Equal(t, 1, provider.calls)
}

func TestExecutorRejectsProviderAvailabilityAndContractMismatches(t *testing.T) {
	cases := []struct {
		name string
		edit func(*providerStub)
		want error
	}{
		{"unavailable", func(p *providerStub) { p.available = false }, ErrProviderUnavailable},
		{"configured model", func(p *providerStub) { p.model = "other" }, ErrProviderResponseInvalid},
		{"configured dimensions", func(p *providerStub) { p.dims = 3 }, ErrProviderResponseInvalid},
		{"returned model", func(p *providerStub) { p.returned = "other" }, ErrProviderResponseInvalid},
		{"count", func(p *providerStub) { p.vectors = p.vectors[:1] }, ErrProviderResponseInvalid},
		{"dimensions", func(p *providerStub) { p.vectors[0].Vector = []float32{1} }, ErrProviderResponseInvalid},
		{"NaN", func(p *providerStub) { p.vectors[1].Vector[1] = float32(math.NaN()) }, ErrProviderResponseInvalid},
		{"positive infinity", func(p *providerStub) { p.vectors[1].Vector[1] = float32(math.Inf(1)) }, ErrProviderResponseInvalid},
		{"negative infinity", func(p *providerStub) { p.vectors[1].Vector[1] = float32(math.Inf(-1)) }, ErrProviderResponseInvalid},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			provider := validProvider()
			tc.edit(provider)
			_, err := NewExecutor(provider).Execute(context.Background(), validPlan())
			require.ErrorIs(t, err, tc.want)
		})
	}
}

func TestExecutorPreservesTypedProviderResponseErrors(t *testing.T) {
	provider := validProvider()
	provider.err = ErrProviderResponseInvalid

	_, err := NewExecutor(provider).Execute(context.Background(), validPlan())

	require.ErrorIs(t, err, ErrProviderResponseInvalid)
	require.NotErrorIs(t, err, ErrProviderUnavailable)
}

func TestExecutorRejectsNilExecutorAndProvider(t *testing.T) {
	var nilExecutor *Executor
	_, err := nilExecutor.Execute(context.Background(), validPlan())
	require.ErrorIs(t, err, ErrProviderUnavailable)

	_, err = NewExecutor(nil).Execute(context.Background(), validPlan())
	require.ErrorIs(t, err, ErrProviderUnavailable)
}

func TestExecutorBoundsProviderFailureAndHonorsContextDeadline(t *testing.T) {
	provider := validProvider()
	provider.err = errors.New("provider failed")
	_, err := NewExecutor(provider).Execute(context.Background(), validPlan())
	require.ErrorIs(t, err, ErrProviderUnavailable)
	require.NotContains(t, err.Error(), "provider failed")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	provider.err = nil
	_, err = NewExecutor(provider).Execute(ctx, validPlan())
	require.Error(t, err)
}

type blockingProvider struct {
	providerStub
}

func (p *blockingProvider) EmbedBatch(ctx context.Context, _ []string) ([]IndexedEmbedding, string, error) {
	<-ctx.Done()
	return nil, "", ctx.Err()
}

func TestExecutorClassifiesItsOwnTimeout(t *testing.T) {
	provider := &blockingProvider{providerStub: *validProvider()}
	plan := validPlan()
	plan.Timeout = 10 * time.Millisecond

	_, err := NewExecutor(provider).Execute(context.Background(), plan)

	require.ErrorIs(t, err, ErrProviderTimeout)
	require.NotErrorIs(t, err, context.DeadlineExceeded)
}

func TestExecutorPreservesCallerDeadline(t *testing.T) {
	provider := &blockingProvider{providerStub: *validProvider()}
	callerCtx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	plan := validPlan()
	plan.Timeout = time.Second

	_, err := NewExecutor(provider).Execute(callerCtx, plan)

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.NotErrorIs(t, err, ErrProviderTimeout)
}

func TestExecutorPreservesCallerCancellation(t *testing.T) {
	provider := &blockingProvider{providerStub: *validProvider()}
	callerCtx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := NewExecutor(provider).Execute(callerCtx, validPlan())

	require.ErrorIs(t, err, context.Canceled)
	require.NotErrorIs(t, err, ErrProviderTimeout)
}

func TestExecutorAllowsEmptyNotRequiredPlanWithoutProviderCall(t *testing.T) {
	provider := validProvider()
	plan := validPlan()
	plan.Documents = nil
	result, err := NewExecutor(provider).Execute(context.Background(), plan)
	require.NoError(t, err)
	require.Empty(t, result.Embeddings)
	require.Zero(t, provider.calls)
}

func TestExecutorRetainsInternalCauseWithBoundedPublicText(t *testing.T) {
	provider := validProvider()
	cause := errors.New("private upstream diagnostic")
	provider.err = cause
	_, err := NewExecutor(provider).Execute(context.Background(), validPlan())
	require.ErrorIs(t, err, ErrProviderUnavailable)
	require.ErrorIs(t, err, cause)
	require.NotContains(t, err.Error(), cause.Error())
	var failure *ExecutionError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, ReasonProviderCall, failure.Reason)
	require.Same(t, cause, failure.Cause)
}

type lateSuccessProvider struct{ providerStub }

func (p *lateSuccessProvider) EmbedBatch(ctx context.Context, _ []string) ([]IndexedEmbedding, string, error) {
	<-ctx.Done()
	return p.vectors, p.returned, nil
}

func TestExecutorRejectsLateSuccessAfterDeadlineAndCancellation(t *testing.T) {
	for _, canceled := range []bool{false, true} {
		provider := &lateSuccessProvider{providerStub: *validProvider()}
		plan := validPlan()
		plan.Timeout = time.Millisecond
		ctx := context.Background()
		want := ErrProviderTimeout
		if canceled {
			var cancel context.CancelFunc
			ctx, cancel = context.WithCancel(ctx)
			time.AfterFunc(time.Millisecond, cancel)
			defer cancel()
			plan.Timeout = time.Second
			want = context.Canceled
		}
		result, err := NewExecutor(provider).Execute(ctx, plan)
		require.ErrorIs(t, err, want)
		require.Empty(t, result.Embeddings)
	}
}

func TestExecutorEmptyPlanNeedsNeitherFenceNorProvider(t *testing.T) {
	result, err := NewExecutor(nil).Execute(context.Background(), Plan{})
	require.NoError(t, err)
	require.Empty(t, result.Embeddings)
}

func TestHeadingUnitEmbedding(t *testing.T) {
	plan := validPlan()
	plan.Documents = nil
	p := validProvider()
	p.vectors = nil
	for i := range 100 {
		for _, prefix := range []string{"", "Atlas\n"} {
			if i == 0 && prefix != "" {
				continue
			}
			text := fmt.Sprintf("%sPassage %d", prefix, i)
			plan.Documents = append(plan.Documents, Document{Text: text, Hash: fmt.Sprintf("%x", sha256.Sum256([]byte(text)))})
			p.vectors = append(p.vectors, IndexedEmbedding{Index: len(p.vectors), Vector: []float32{1, float32(i)}})
		}
	}
	result, err := NewExecutor(p).Execute(t.Context(), plan)
	require.NoError(t, err)
	require.Len(t, result.Embeddings, 199)
	for i, doc := range plan.Documents {
		require.Equal(t, doc.Text, p.texts[i])
		require.Equal(t, doc.Hash, result.Embeddings[i].DocumentHash)
	}
	for _, invalid := range []IndexedEmbedding{{Index: 198, Vector: []float32{0, 0}}, {Index: 198, Vector: []float32{1}}, {Index: 0, Vector: []float32{1, 2}}, {Index: 199, Vector: []float32{1, 2}}} {
		p.vectors[198] = invalid
		_, err = NewExecutor(p).Execute(t.Context(), plan)
		require.ErrorIs(t, err, ErrProviderResponseInvalid)
	}
	p.vectors = p.vectors[:198]
	_, err = NewExecutor(p).Execute(t.Context(), plan)
	require.ErrorIs(t, err, ErrProviderResponseInvalid)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = NewExecutor(p).Execute(ctx, plan)
	require.Error(t, err)
}
