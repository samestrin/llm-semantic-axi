package quality

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/samestrin/llm-semantic-axi/v2/internal/semantic"
)

type cacheRecorder struct {
	semantic.EmbedderInterface
	vectors map[string][]float32
}

func (r *cacheRecorder) EmbedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	vectors, err := r.EmbedderInterface.EmbedBatch(ctx, texts)
	if err != nil {
		return nil, err
	}
	if len(vectors) != len(texts) {
		return nil, fmt.Errorf("embedder returned %d vectors for %d inputs", len(vectors), len(texts))
	}
	for i, text := range texts {
		r.vectors[text] = append([]float32(nil), vectors[i]...)
	}
	return vectors, nil
}

// GenerateCache embeds the corpus and query set through apiURL and records the
// exact vectors. Generation needs a real endpoint; replay through RunModes does
// not. The temporary index only discovers the production embedding inputs.
func GenerateCache(ctx context.Context, root, cachePath, queriesPath, apiURL, model string) (err error) {
	embedder, err := semantic.NewEmbedder(semantic.EmbedderConfig{APIURL: apiURL, Model: model})
	if err != nil {
		return err
	}
	recorder := &cacheRecorder{EmbedderInterface: embedder, vectors: map[string][]float32{}}
	tmp, err := os.MkdirTemp("", "quality-cache-")
	if err != nil {
		return err
	}
	defer func() {
		if rmErr := os.RemoveAll(tmp); err == nil && rmErr != nil {
			err = fmt.Errorf("remove scratch directory: %w", rmErr)
		}
	}()
	opts := semantic.IndexOptions{OverlapLines: 3, IncludeParentContext: true, EmbedBatchSize: 64}
	if _, err := indexWithOptions(ctx, root, filepath.Join(tmp, "index.db"), recorder, opts); err != nil {
		return err
	}
	if queriesPath == "" {
		queriesPath = QueriesFile
	}
	set, err := LoadQueries(queriesPath)
	if err != nil {
		return err
	}
	var queries []string
	seen := map[string]bool{}
	for _, row := range set.Queries {
		for _, query := range row.Queries {
			if !seen[query] {
				seen[query] = true
				queries = append(queries, query)
			}
		}
	}
	if _, err := recorder.EmbedBatch(ctx, queries); err != nil {
		return fmt.Errorf("embed quality queries: %w", err)
	}
	if err := SaveCache(cachePath, model, recorder.vectors); err != nil {
		return fmt.Errorf("save embedding cache: %w", err)
	}
	return nil
}
