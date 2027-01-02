package location

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"math"
)

type Likelihood string

const (
	LikelihoodCertain  Likelihood = "certain"
	LikelihoodLikely   Likelihood = "likely"
	LikelihoodEven     Likelihood = "even"
	LikelihoodUnlikely Likelihood = "unlikely"
	LikelihoodNoChance Likelihood = "no chance"
)

var DefaultLikelihoodProbabilities = map[Likelihood]float64{
	LikelihoodCertain:  1.0,
	LikelihoodLikely:   0.8,
	LikelihoodEven:     0.5,
	LikelihoodUnlikely: 0.15,
	LikelihoodNoChance: 0.0,
}

type Judgment struct {
	Word        Likelihood `json:"word"`
	Probability float64    `json:"probability"`
	Roll        float64    `json:"roll"`
	Happens     bool       `json:"happens"`
	Source      string     `json:"source"` // "model" | "fallback"
	Note        string     `json:"note,omitempty"`
}

// SeededRoll is an exact 1:1 port of `seededRoll` in kazusa-ref `location/judgment.ts`.
func SeededRoll(parts []any) float64 {
	if parts == nil {
		parts = []any{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(parts)
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(b)
	return float64(binary.BigEndian.Uint32(sum[:4])) / math.Pow(2, 32)
}

func DecideJudgment(word Likelihood, probs map[Likelihood]float64, seed []any, source, note string) Judgment {
	prob := probs[word]
	roll := SeededRoll(seed)
	return Judgment{
		Word:        word,
		Probability: prob,
		Roll:        roll,
		Happens:     roll < prob,
		Source:      source,
		Note:        note,
	}
}
