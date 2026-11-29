package postgres

import "context"

type inlineEmbeddingResultsContextKey struct{}

func WithInlineEmbeddingResults(ctx context.Context, results []InlineEmbeddingResult) context.Context {
	copyResults := make([]InlineEmbeddingResult, len(results))
	copy(copyResults, results)
	return context.WithValue(ctx, inlineEmbeddingResultsContextKey{}, copyResults)
}

func inlineEmbeddingResults(ctx context.Context) []InlineEmbeddingResult {
	results, _ := ctx.Value(inlineEmbeddingResultsContextKey{}).([]InlineEmbeddingResult)
	return results
}

type inlineEmbeddingVectorsContextKey struct{}

// withInlineEmbeddingVectors carries validated provider vectors, rendered as
// pgvector literals and keyed by rendered document hash, to the search
// document upsert inside one Remember commit.
func withInlineEmbeddingVectors(ctx context.Context, vectors map[string]string) context.Context {
	return context.WithValue(ctx, inlineEmbeddingVectorsContextKey{}, vectors)
}

// inlineEmbeddingVector returns the vector literal for a rendered document, or
// an empty string when the caller supplied no vector for it.
func inlineEmbeddingVector(ctx context.Context, documentHash string) string {
	vectors, _ := ctx.Value(inlineEmbeddingVectorsContextKey{}).(map[string]string)
	return vectors[documentHash]
}
