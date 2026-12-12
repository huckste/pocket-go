package search

import (
	"context"
	"testing"
)

func TestSearchRebuildsIncompatibleCachedEmbedding(t *testing.T) {
	cache := t.TempDir()
	docs := []Document{{ID: "clip", Text: "a recorder test transcript"}}
	for _, dim := range []int{2, 3} {
		index := New(cache, "nomic-embed-text:latest", func(_ context.Context, texts []string) ([][]float64, error) {
			vectors := make([][]float64, len(texts))
			for i := range vectors {
				vectors[i] = make([]float64, dim)
				vectors[i][0] = 1
			}
			return vectors, nil
		})
		hits, err := index.Search(t.Context(), "recorder", docs, 1)
		if err != nil || len(hits) != 1 || hits[0].ID != "clip" || hits[0].Score != 1 {
			t.Fatalf("search with %d dimensions: %v, %v", dim, hits, err)
		}
	}
}
