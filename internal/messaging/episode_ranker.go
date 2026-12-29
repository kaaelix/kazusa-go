package messaging

import (
	"math"
	"sort"
)

type RankedEpisode struct {
	Chunk Chunk   `json:"chunk"`
	Score float64 `json:"score"`
}

type EpisodeQuery struct {
	Query       string
	ReaderID    string
	ActiveChat  string
	Speakers    []string
	NowMS       int64
	MaxTokens   int
	Diversity   float64
	MaxEpisodes int
	Weights     RecallWeights
}

// RankEpisodes runs full chunk retrieval + weighting (BM25 + age + sameChat + speaker + Jaccard diversity)
// within `EpisodesTokens` budget, mirroring kazusa-ref `messaging/episodes.ts`.
func RankEpisodes(db *MessageDB, q EpisodeQuery) ([]RankedEpisode, error) {
	if db == nil || q.Query == "" {
		return nil, nil
	}
	if q.MaxTokens <= 0 {
		q.MaxTokens = EpisodesTokens
	}
	if q.MaxEpisodes <= 0 {
		q.MaxEpisodes = 6
	}
	if q.Weights.Words == 0 {
		q.Weights = DefaultRecallWeights()
	}

	hits, err := db.SearchChunks(q.Query, q.ReaderID, DiversePool)
	if err != nil || len(hits) == 0 {
		return nil, err
	}

	maxBM25 := 0.0
	for _, h := range hits {
		if h.Score > maxBM25 {
			maxBM25 = h.Score
		}
	}
	if maxBM25 <= 0 {
		maxBM25 = 1
	}

	candidates := make([]RankedEpisode, 0, len(hits))
	for _, h := range hits {
		wordShare := h.Score / maxBM25
		ageHours := math.Max(0, float64(q.NowMS-h.Chunk.LastAt)/3_600_000.0)
		score := q.Weights.Words*wordShare + q.Weights.Age*math.Log1p(ageHours)
		if q.ActiveChat != "" && h.Chunk.ChatID == q.ActiveChat {
			score += q.Weights.SameChat
		}
		for rank, sp := range q.Speakers {
			for _, aud := range h.Chunk.Audience {
				if aud == sp {
					score += q.Weights.Speaker / float64(1+rank)
					break
				}
			}
		}
		if score > RecallFloor {
			candidates = append(candidates, RankedEpisode{Chunk: h.Chunk, Score: score})
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Score > candidates[j].Score
	})

	var picked []RankedEpisode
	var pickedWords []map[string]struct{}
	usedTokens := 0
	for len(picked) < q.MaxEpisodes && len(candidates) > 0 {
		bestIdx := 0
		bestAdj := -1e18
		for i, c := range candidates {
			cw := ChunkWords([]ChunkLine{{Text: c.Chunk.Text}})
			maxSim := 0.0
			for _, pw := range pickedWords {
				if s := WordSimilarity(cw, pw); s > maxSim {
					maxSim = s
				}
			}
			adj := c.Score * (1.0 - q.Diversity*maxSim)
			if adj > bestAdj {
				bestAdj = adj
				bestIdx = i
			}
		}
		chosen := candidates[bestIdx]
		candidates = append(candidates[:bestIdx], candidates[bestIdx+1:]...)
		tok := (len(chosen.Chunk.Text) + 3) / 4
		if usedTokens > 0 && usedTokens+tok > q.MaxTokens {
			continue
		}
		usedTokens += tok
		picked = append(picked, chosen)
		pickedWords = append(pickedWords, ChunkWords([]ChunkLine{{Text: chosen.Chunk.Text}}))
	}
	return picked, nil
}
