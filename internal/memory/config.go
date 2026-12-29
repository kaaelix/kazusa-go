package memory

import (
	"errors"
	"fmt"
)

// SleepConfig configures bedtime consolidation.
type SleepConfig struct {
	Enabled      bool     `json:"enabled" yaml:"enabled"`
	Categories   []string `json:"categories" yaml:"categories"`
	MinMinutes   int      `json:"minMinutes" yaml:"minMinutes"`
	EveryMinutes int      `json:"everyMinutes" yaml:"everyMinutes"`
	NotesPerPage int      `json:"notesPerPage" yaml:"notesPerPage"`
}

// EmbeddingConfig configures an OpenAI-compatible embedding endpoint.
type EmbeddingConfig struct {
	BaseURL  string `json:"baseUrl" yaml:"baseUrl"`
	Provider string `json:"provider" yaml:"provider"`
	Model    string `json:"model" yaml:"model"`
}

// MemoryConfig mirrors `MEMORY_CONFIG` in kazusa-ref `memory/config.ts`.
type MemoryConfig struct {
	WikiDir     string            `json:"wikiDir,omitempty" yaml:"wikiDir,omitempty"`
	MaxTokens   int               `json:"maxTokens" yaml:"maxTokens"`
	RosterLimit int               `json:"rosterLimit" yaml:"rosterLimit"`
	Familiarity FamiliarityConfig `json:"familiarity" yaml:"familiarity"`
	Anchors     map[string]string `json:"anchors,omitempty" yaml:"anchors,omitempty"` // deprecated, ignored
	Sleep       SleepConfig       `json:"sleep" yaml:"sleep"`
	Embedding   EmbeddingConfig   `json:"embedding" yaml:"embedding"`
}

// DefaultMemoryConfig returns defaults matching `MEMORY_CONFIG`.
func DefaultMemoryConfig() MemoryConfig {
	return MemoryConfig{
		MaxTokens:   8000,
		RosterLimit: 20,
		Familiarity: FamiliarityConfig{
			Decay:        0.5,
			RecentKeep:   4,
			EpisodeHours: 24,
		},
		Sleep: SleepConfig{
			Enabled:      true,
			Categories:   []string{"sleeping"},
			MinMinutes:   180,
			EveryMinutes: 720,
			NotesPerPage: 30,
		},
		Embedding: EmbeddingConfig{
			BaseURL:  "https://openrouter.ai/api/v1",
			Provider: "openrouter",
			Model:    "openai/text-embedding-3-small",
		},
	}
}

// Validate checks `MemoryConfig` constraints matching the Zod schema in `memory/config.ts`.
func (c MemoryConfig) Validate() error {
	if c.MaxTokens < 0 || c.MaxTokens > 32_000 {
		return fmt.Errorf("memory.maxTokens must be in [0, 32000], got %d", c.MaxTokens)
	}
	if c.RosterLimit < 0 || c.RosterLimit > 200 {
		return fmt.Errorf("memory.rosterLimit must be in [0, 200], got %d", c.RosterLimit)
	}
	if c.Familiarity.Decay <= 0 || c.Familiarity.Decay >= 1 {
		return fmt.Errorf("memory.familiarity.decay must be in (0, 1), got %v", c.Familiarity.Decay)
	}
	if c.Familiarity.RecentKeep < 1 || c.Familiarity.RecentKeep > 32 {
		return fmt.Errorf("memory.familiarity.recent must be in [1, 32], got %d", c.Familiarity.RecentKeep)
	}
	if c.Familiarity.EpisodeHours < 0 {
		return fmt.Errorf("memory.familiarity.episodeHours must be >= 0, got %v", c.Familiarity.EpisodeHours)
	}
	for k, v := range c.Anchors {
		switch v {
		case "heard of", "familiar", "intimate":
		default:
			return fmt.Errorf("memory.anchors[%q] invalid depth %q", k, v)
		}
	}
	if c.Sleep.MinMinutes < 0 {
		return errors.New("memory.sleep.minMinutes must be >= 0")
	}
	if c.Sleep.EveryMinutes < 0 {
		return errors.New("memory.sleep.everyMinutes must be >= 0")
	}
	if c.Sleep.NotesPerPage < 1 {
		return errors.New("memory.sleep.notesPerPage must be >= 1")
	}
	return nil
}
