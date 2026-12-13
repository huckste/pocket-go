package search

import (
	"context"
	"slices"
	"testing"
)

func TestSearchReusesIdenticalChunksAndPreservesSourceIDs(t *testing.T) {
	index := New("", "nomic-embed-text:latest", func(_ context.Context, texts []string) ([][]float64, error) {
		want := []string{"search_query: recorder", "search_document: shared fixture"}
		if !slices.Equal(texts, want) {
			t.Fatalf("embedding inputs = %v, want %v", texts, want)
		}
		return [][]float64{{1}, {1}}, nil
	})
	docs := []Document{{ID: "b", Text: "shared fixture"}, {ID: "a", Text: "shared fixture"}}
	hits, err := index.Search(t.Context(), "recorder", docs, 2)
	if err != nil || len(hits) != 2 || hits[0].ID != "a" || hits[1].ID != "b" {
		t.Fatalf("hits = %v, err = %v", hits, err)
	}
}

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
