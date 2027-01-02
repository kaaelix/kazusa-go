package messaging

import (
	"math"
	"strings"
	"unicode"
)

const (
	EpisodesTokens = 1500
	DiversePool    = 40
	ShortWordLen   = 3
	RecallFloor    = 0.0
	LinkSpreads    = 1.5
	LinksPerPage   = 2
	HubShare       = 0.2
	HubFloor       = 3
)

type RecallWeights struct {
	Text         float64
	Context      float64
	Words        float64
	ContextWords float64
	Age          float64
	SameChat     float64
	Speaker      float64
	Open         float64
	Link         float64
	Source       float64
}

// PartialRecallWeights mirrors `Partial<RecallWeights>` in kazusa-ref `messaging/episodes.ts:250,317`.
type PartialRecallWeights struct {
	Text         *float64
	Context      *float64
	Words        *float64
	ContextWords *float64
	Age          *float64
	SameChat     *float64
	Speaker      *float64
	Open         *float64
	Link         *float64
	Source       *float64
}

func DefaultRecallWeights() RecallWeights {
	return RecallWeights{
		Text:         0.4,
		Context:      0.4,
		Words:        2.5,
		ContextWords: 2,
		Age:          -0.4,
		SameChat:     1,
		Speaker:      2,
		Open:         3,
		Link:         1.5,
		Source:       1,
	}
}

// ChunkWords extracts normalized content words (length >= 3) for chunk diversity checks.
func ChunkWords(lines []ChunkLine) map[string]struct{} {
	words := make(map[string]struct{})
	for _, l := range lines {
		var cur strings.Builder
		for _, r := range strings.ToLower(l.Text) {
			if unicode.IsLetter(r) || unicode.IsNumber(r) || r == '\'' {
				cur.WriteRune(r)
			} else if cur.Len() > 0 {
				if len([]rune(cur.String())) >= ShortWordLen {
					words[cur.String()] = struct{}{}
				}
				cur.Reset()
			}
		}
		if cur.Len() > 0 && len([]rune(cur.String())) >= ShortWordLen {
			words[cur.String()] = struct{}{}
		}
	}
	return words
}

// WordSimilarity computes Jaccard overlap between two word sets.
func WordSimilarity(a, b map[string]struct{}) float64 {
	shared := 0
	for w := range a {
		if _, ok := b[w]; ok {
			shared++
		}
	}
	denom := len(a) + len(b) - shared
	if denom == 0 {
		denom = 1
	}
	return float64(shared) / float64(denom)
}

// CurveOf computes mean and standard deviation of hit scores.
func CurveOf(scores []float64) (mean, spread float64, ok bool) {
	if len(scores) < 2 {
		return 0, 0, false
	}
	sum := 0.0
	for _, s := range scores {
		sum += s
	}
	mean = sum / float64(len(scores))
	varSq := 0.0
	for _, s := range scores {
		d := s - mean
		varSq += d * d
	}
	spread = math.Sqrt(varSq / float64(len(scores)))
	return mean, spread, true
}
