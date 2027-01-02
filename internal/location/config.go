package location

import (
	"errors"
	"fmt"
	"math"
)

// ValidLikelihoodWords enumerates the discrete likelihood labels.
var ValidLikelihoodWords = map[string]bool{
	"certain":   true,
	"likely":    true,
	"even":      true,
	"unlikely":  true,
	"no chance": true,
}

// LocationConfig mirrors `LOCATION_CONFIG` in kazusa-ref `location/config.ts`.
type LocationConfig struct {
	WikiDir            string             `json:"wikiDir" yaml:"wikiDir"`
	TravelCategories   []string           `json:"travelCategories" yaml:"travelCategories"`
	ListLimit          int                `json:"listLimit" yaml:"listLimit"`
	Likelihood         map[string]float64 `json:"likelihood" yaml:"likelihood"`
	FallbackLikelihood map[string]string  `json:"fallbackLikelihood" yaml:"fallbackLikelihood"`
	PassWindowMinutes  float64            `json:"passWindowMinutes" yaml:"passWindowMinutes"`
	JudgmentTimeoutMS  int                `json:"judgmentTimeoutMs" yaml:"judgmentTimeoutMs"`
}

// DefaultLocationConfig returns defaults matching `LOCATION_CONFIG`.
func DefaultLocationConfig(wikiDir string) LocationConfig {
	return LocationConfig{
		WikiDir:          wikiDir,
		TravelCategories: []string{"traveling"},
		ListLimit:        16,
		Likelihood: map[string]float64{
			"certain":   1,
			"likely":    0.8,
			"even":      0.5,
			"unlikely":  0.15,
			"no chance": 0,
		},
		FallbackLikelihood: map[string]string{
			"notice": "unlikely",
		},
		PassWindowMinutes: 2,
		JudgmentTimeoutMS: 30_000,
	}
}

// Validate checks `LocationConfig` constraints matching the Zod schema in `location/config.ts`.
func (c LocationConfig) Validate() error {
	if c.WikiDir == "" {
		return errors.New("location.wikiDir must be non-empty")
	}
	if len(c.TravelCategories) == 0 {
		return errors.New("location.travelCategories must have at least 1 entry")
	}
	for _, cat := range c.TravelCategories {
		if cat == "" {
			return errors.New("location.travelCategories entries must be non-empty")
		}
	}
	if c.ListLimit < 0 || c.ListLimit > 50 {
		return fmt.Errorf("location.listLimit must be in [0, 50], got %d", c.ListLimit)
	}
	for word := range ValidLikelihoodWords {
		p, ok := c.Likelihood[word]
		if !ok {
			return fmt.Errorf("location.likelihood missing %q", word)
		}
		if math.IsNaN(p) || math.IsInf(p, 0) || p < 0 || p > 1 {
			return fmt.Errorf("location.likelihood[%q] must be in [0, 1], got %v", word, p)
		}
	}
	for k := range c.Likelihood {
		if !ValidLikelihoodWords[k] {
			return fmt.Errorf("location.likelihood unknown key %q", k)
		}
	}
	for k, word := range c.FallbackLikelihood {
		if !ValidLikelihoodWords[word] {
			return fmt.Errorf("location.fallbackLikelihood[%q] invalid word %q", k, word)
		}
	}
	if math.IsNaN(c.PassWindowMinutes) || math.IsInf(c.PassWindowMinutes, 0) || c.PassWindowMinutes < 0 {
		return fmt.Errorf("location.passWindowMinutes must be >= 0, got %v", c.PassWindowMinutes)
	}
	if c.JudgmentTimeoutMS <= 0 {
		return fmt.Errorf("location.judgmentTimeoutMs must be > 0, got %d", c.JudgmentTimeoutMS)
	}
	return nil
}
