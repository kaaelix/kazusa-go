package messaging

import (
	"context"
	"fmt"
	"math"
	"time"
)

const (
	ChunkIndexBatch       = 64
	ChunkIndexInterval    = 2 * time.Second
	ChunkIndexCallTimeout = 60 * time.Second
	ChunkIndexBackoff     = 15 * time.Second
	ChunkIndexMaxBackoff  = 10 * time.Minute
)

type ChunkEmbedder interface {
	ModelKey() string
	Embed(ctx context.Context, texts []string) ([][]float32, error)
}

func checkChunkVectors(vectors [][]float32, count int) error {
	if len(vectors) != count {
		return fmt.Errorf("embeddings returned %d vectors for %d chunks", len(vectors), count)
	}
	if count == 0 {
		return nil
	}
	dim := len(vectors[0])
	if dim == 0 {
		return fmt.Errorf("embeddings returned empty vector")
	}
	for _, v := range vectors {
		if len(v) != dim {
			return fmt.Errorf("embeddings returned mismatched vector lengths")
		}
		for _, f := range v {
			if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
				return fmt.Errorf("embeddings returned non-finite float")
			}
		}
	}
	return nil
}

// IndexChunks is a 100% port of `indexChunks` in kazusa-ref `messaging/chunk-index.ts`.
func IndexChunks(ctx context.Context, db *MessageDB, embedder ChunkEmbedder, nowSimMS int64, batch int) (int, error) {
	if db == nil {
		return 0, nil
	}
	_ = db.CloseQuiet(nowSimMS)
	if embedder == nil {
		return 0, nil
	}
	if batch <= 0 {
		batch = ChunkIndexBatch
	}
	modelKey := embedder.ModelKey()
	embedded := 0

	for {
		if err := ctx.Err(); err != nil {
			return embedded, err
		}
		items, through, err := db.PendingChunks(modelKey, batch)
		if err != nil {
			return embedded, err
		}
		state, err := db.ChunkIndexState(modelKey)
		if err != nil {
			return embedded, err
		}
		if through == state.EmbeddedThrough {
			return embedded, nil
		}

		texts := make([]string, len(items))
		for i, it := range items {
			texts[i] = it.Text
		}

		var vecs [][]float32
		if len(texts) > 0 {
			callCtx, cancel := context.WithTimeout(ctx, ChunkIndexCallTimeout)
			vecs, err = embedder.Embed(callCtx, texts)
			cancel()
			if err != nil {
				return embedded, err
			}
			if err := ctx.Err(); err != nil {
				return embedded, err
			}
			if err := checkChunkVectors(vecs, len(texts)); err != nil {
				return embedded, err
			}
		}

		pairs := make([]ChunkVectorEntry, len(items))
		for i, it := range items {
			pairs[i] = ChunkVectorEntry{Hash: it.Hash, Vector: vecs[i]}
		}
		if err := db.AddChunkVectors(modelKey, pairs, through); err != nil {
			return embedded, err
		}
		embedded += len(items)
	}
}

// StartChunkIndex mirrors `startChunkIndex` with 2s polling and exponential backoff (15s -> 10m).
func StartChunkIndex(ctx context.Context, db *MessageDB, embedderFn func() ChunkEmbedder, nowSimMS func() int64, warn func(string)) {
	go func() {
		failures := 0
		wait := time.Duration(0)
		for {
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			var emb ChunkEmbedder
			if embedderFn != nil {
				emb = embedderFn()
			}
			_, err := IndexChunks(ctx, db, emb, nowSimMS(), ChunkIndexBatch)
			if err != nil {
				failures++
				mult := 1 << uint(failures-1)
				if mult > 64 {
					mult = 64
				}
				wait = ChunkIndexBackoff * time.Duration(mult)
				if wait > ChunkIndexMaxBackoff {
					wait = ChunkIndexMaxBackoff
				}
				if warn != nil {
					warn(fmt.Sprintf("chunk index failed (retry in %s): %v", wait, err))
				}
				continue
			}
			failures = 0
			wait = ChunkIndexInterval
		}
	}()
}
