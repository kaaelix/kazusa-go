package stories

import (
	"encoding/json"
	"fmt"
)

// CharactersFilter mirrors `"everyone" | string[]` in `stories/config.ts`.
type CharactersFilter struct {
	Everyone bool
	IDs      []string
}

func (c *CharactersFilter) UnmarshalJSON(data []byte) error {
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		if s == "everyone" {
			c.Everyone = true
			c.IDs = nil
			return nil
		}
		return fmt.Errorf("invalid stories.characters string %q", s)
	}
	var ids []string
	if err := json.Unmarshal(data, &ids); err != nil {
		return err
	}
	for _, id := range ids {
		if id == "" {
			return fmt.Errorf("stories.characters must not contain empty ids")
		}
	}
	c.Everyone = false
	c.IDs = ids
	return nil
}

func (c CharactersFilter) MarshalJSON() ([]byte, error) {
	if c.Everyone {
		return json.Marshal("everyone")
	}
	if c.IDs == nil {
		return []byte("[]"), nil
	}
	return json.Marshal(c.IDs)
}

func (c CharactersFilter) Active() bool {
	return c.Everyone || len(c.IDs) > 0
}

// StoriesConfig mirrors `STORIES_CONFIG` in kazusa-ref `stories/config.ts`.
type StoriesConfig struct {
	Characters     CharactersFilter `json:"characters"`
	Model          string           `json:"model,omitempty"`
	LookAfterChars int              `json:"lookAfterChars"`
	RestHours      float64          `json:"restHours"`
	LookAfterHours float64          `json:"lookAfterHours"`
}

func DefaultStoriesConfig() StoriesConfig {
	return StoriesConfig{
		Characters:     CharactersFilter{Everyone: true},
		LookAfterChars: 20_000,
		RestHours:      3,
		LookAfterHours: 24,
	}
}
