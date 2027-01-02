package memory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	EmbedBatchSize   = 96
	EmbedInFlight    = 3
	EmbedQueryMS     = 3_000
	EmbedBatchMS     = 60_000
)

// BatchEmbedder mirrors `Embedder` in kazusa-ref `memory/embeddings.ts`.
type BatchEmbedder struct {
	Model   string
	Vectors string
	Embed   func(ctx context.Context, texts []string, timeout time.Duration) ([][]float32, error)
}

// NewOpenAIBatchEmbedder mirrors `openAiEmbedder` in kazusa-ref `memory/embeddings.ts`.
// The API key is requested on every call so newly saved keys take effect immediately.
func NewOpenAIBatchEmbedder(baseURL, model, vectors string, apiKey func() string, onCall func(outcome string, texts, chars, inputTokens int)) *BatchEmbedder {
	endpoint := strings.TrimRight(baseURL, "/") + "/embeddings"
	client := &http.Client{}
	return &BatchEmbedder{
		Model:   model,
		Vectors: vectors,
		Embed: func(ctx context.Context, texts []string, timeout time.Duration) ([][]float32, error) {
			key := ""
			if apiKey != nil {
				key = apiKey()
			}
			if key == "" {
				return nil, errors.New("Embeddings have no key.")
			}
			reqCtx := ctx
			var cancel context.CancelFunc
			if timeout > 0 {
				reqCtx, cancel = context.WithTimeout(ctx, timeout)
				defer cancel()
			}
			chars := 0
			for _, t := range texts {
				chars += len([]rune(t))
			}
			report := func(outcome string, inTok int) {
				if onCall != nil {
					onCall(outcome, len(texts), chars, inTok)
				}
			}
			payload, err := json.Marshal(map[string]any{
				"model": model,
				"input": texts,
			})
			if err != nil {
				return nil, err
			}
			req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(payload))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("api-key", key)
			resp, err := client.Do(req)
			if err != nil {
				if reqCtx.Err() != nil {
					report("aborted", 0)
				} else {
					report("transport", 0)
				}
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				_, _ = io.Copy(io.Discard, resp.Body)
				report(fmt.Sprintf("http-%d", resp.StatusCode), 0)
				return nil, fmt.Errorf("Embeddings failed: HTTP %d", resp.StatusCode)
			}
			var body struct {
				Data []struct {
					Index     *int      `json:"index"`
					Embedding []float32 `json:"embedding"`
				} `json:"data"`
				Usage *struct {
					PromptTokens int `json:"prompt_tokens"`
				} `json:"usage"`
			}
			if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&body); err != nil {
				report("invalid-response", 0)
				return nil, err
			}
			if body.Data == nil {
				report("invalid-response", 0)
				return nil, errors.New("Embeddings failed: no vectors in the response")
			}
			for _, item := range body.Data {
				if item.Index == nil || len(item.Embedding) == 0 {
					report("invalid-response", 0)
					return nil, errors.New("Embeddings failed: invalid vector item in the response")
				}
				for _, f := range item.Embedding {
					if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
						report("invalid-response", 0)
						return nil, errors.New("Embeddings failed: non-finite float in vector")
					}
				}
			}
			sort.SliceStable(body.Data, func(i, j int) bool { return *body.Data[i].Index < *body.Data[j].Index })
			out := make([][]float32, len(body.Data))
			for i, item := range body.Data {
				out[i] = item.Embedding
			}
			inTok := 0
			if body.Usage != nil {
				inTok = body.Usage.PromptTokens
			}
			report("ok", inTok)
			return out, nil
		},
	}
}

// PendingVectorStore provides the subset of `MemoryIndex` needed by `EmbedPending`.
type PendingVectorStore interface {
	VectorsModel() string
	ChunkGeneration() int
	Unembedded(scopes []string) []string
	AddVectors(pairs [][2]any, model string) error
}

// EmbedPending mirrors `embedPending` in kazusa-ref `memory/embeddings.ts`.
func EmbedPending(ctx context.Context, st PendingVectorStore, emb *BatchEmbedder, agentIDs []string) (int, error) {
	if st == nil || emb == nil || st.VectorsModel() != emb.Vectors {
		return 0, nil
	}
	scopes := make([]string, 0, 1+len(agentIDs))
	scopes = append(scopes, "world")
	for _, id := range agentIDs {
		scopes = append(scopes, PersonalScope(id))
	}

	var mu sync.Mutex
	texts := st.Unembedded(scopes)
	seen := st.ChunkGeneration()
	sent := map[string]bool{}
	next := 0
	embedded := 0
	var firstErr error

	var wg sync.WaitGroup
	worker := func() {
		defer wg.Done()
		for {
			mu.Lock()
			if firstErr != nil || st.VectorsModel() != emb.Vectors {
				mu.Unlock()
				return
			}
			if gen := st.ChunkGeneration(); gen != seen {
				seen = gen
				var fresh []string
				for _, t := range st.Unembedded(scopes) {
					if !sent[t] {
						fresh = append(fresh, t)
					}
				}
				texts = fresh
				next = 0
				if len(texts) == 0 {
					mu.Unlock()
					return
				}
			}
			if next >= len(texts) {
				mu.Unlock()
				return
			}
			end := next + EmbedBatchSize
			if end > len(texts) {
				end = len(texts)
			}
			batch := append([]string(nil), texts[next:end]...)
			next = end
			for _, t := range batch {
				sent[t] = true
			}
			mu.Unlock()

			vecs, err := emb.Embed(ctx, batch, time.Duration(EmbedBatchMS)*time.Millisecond)
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			if len(vecs) != len(batch) {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("embeddings returned %d vectors for %d texts", len(vecs), len(batch))
				}
				mu.Unlock()
				return
			}
			pairs := make([][2]any, len(batch))
			for i, t := range batch {
				pairs[i] = [2]any{t, vecs[i]}
			}
			if err := st.AddVectors(pairs, emb.Vectors); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			embedded += len(pairs)
			mu.Unlock()
		}
	}
	for i := 0; i < EmbedInFlight; i++ {
		wg.Add(1)
		go worker()
	}
	wg.Wait()
	return embedded, firstErr
}

// EmbedQueries mirrors `embedQueries` in kazusa-ref `memory/embeddings.ts`.
func EmbedQueries(ctx context.Context, emb *BatchEmbedder, texts []string, warn func(string)) [][]float32 {
	out := make([][]float32, len(texts))
	var asked []int
	var queryTexts []string
	for i, t := range texts {
		if SearchQuery(t) != "" {
			asked = append(asked, i)
			queryTexts = append(queryTexts, t)
		}
	}
	if len(asked) == 0 || emb == nil {
		return out
	}
	vecs, err := emb.Embed(ctx, queryTexts, time.Duration(EmbedQueryMS)*time.Millisecond)
	if err != nil {
		if warn != nil {
			warn(fmt.Sprintf("Memory: keywords only this turn: %v", err))
		}
		return out
	}
	for i, at := range asked {
		if i < len(vecs) {
			out[at] = vecs[i]
		}
	}
	return out
}
