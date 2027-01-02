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
	"time"
	"unicode"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

// Embedder computes optional remote OpenAI-compatible embeddings or zero-RAM local lexical scores.
type Embedder struct {
	http *http.Client
}

func NewEmbedder() *Embedder {
	return &Embedder{http: &http.Client{Timeout: 20 * time.Second}}
}

func (e *Embedder) FetchEmbedding(ctx context.Context, baseURL, apiKey, model, text string) ([]float32, error) {
	payload, _ := json.Marshal(map[string]any{
		"model": model,
		"input": text,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/embeddings", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("api-key", apiKey)
	}
	resp, err := e.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, fmt.Errorf("Embeddings failed: HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var out struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if len(out.Data) == 0 || len(out.Data[0].Embedding) == 0 {
		return nil, errors.New("Embeddings failed: empty vector response")
	}
	return out.Data[0].Embedding, nil
}

func CosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		dot += fa * fb
		na += fa * fa
		nb += fb * fb
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

func tokenize(s string) map[string]int {
	tokens := make(map[string]int)
	var cur strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
		} else if cur.Len() > 0 {
			tokens[cur.String()]++
			cur.Reset()
		}
	}
	if cur.Len() > 0 {
		tokens[cur.String()]++
	}
	return tokens
}

// RankMemories scores candidate memories by lexical overlap + recency without keeping vectors in RAM.
func RankMemories(query string, candidates []store.MemoryNote, nowMS int64, limit int) []store.MemoryNote {
	qTok := tokenize(query)
	scored := make([]store.MemoryNote, len(candidates))
	copy(scored, candidates)
	for i := range scored {
		mTok := tokenize(scored[i].Topic + " " + scored[i].Content)
		var overlap float64
		for k := range qTok {
			if mTok[k] > 0 {
				overlap += 1.0
			}
		}
		if len(qTok) > 0 {
			overlap /= float64(len(qTok))
		}
		ageHours := math.Max(1.0, float64(nowMS-scored[i].SimTimeMS)/hourMS)
		recency := 1.0 / math.Sqrt(ageHours)
		scored[i].Score = overlap*0.75 + recency*0.25
	}
	sort.Slice(scored, func(i, j int) bool {
		return scored[i].Score > scored[j].Score
	})
	if limit > 0 && len(scored) > limit {
		scored = scored[:limit]
	}
	return scored
}
