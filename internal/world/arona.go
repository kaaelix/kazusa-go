package world

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type GeneratedWorld struct {
	Places []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"places"`
	Characters []struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Location string `json:"location"`
		Prompt   string `json:"prompt"`
		Mood     string `json:"mood"`
	} `json:"characters"`
}

// GenerateWithArona uses an LLM to build a playable world (places + cast) from one prompt.
func GenerateWithArona(
	ctx context.Context,
	llm *providers.Client,
	baseURL, apiKey, model, prompt string,
	st *store.Store,
	wm *location.WorldMap,
) (GeneratedWorld, error) {
	msgs := []providers.ChatMessage{
		{
			Role: "system",
			Content: `You are ARONA, the world builder of Kazusa. Given a setting prompt, reply ONLY with valid JSON:
{"places":[{"id":"cafe","name":"Cafe","description":"..."}],"characters":[{"id":"alice","name":"Alice","location":"cafe","prompt":"...","mood":"cheerful"}]}`,
		},
		{Role: "user", Content: prompt},
	}
	raw, err := llm.ChatCompletion(ctx, baseURL, apiKey, model, msgs, 2048)
	if err != nil {
		return GeneratedWorld{}, err
	}
	clean := strings.TrimSpace(raw)
	start := strings.IndexByte(clean, '{')
	end := strings.LastIndexByte(clean, '}')
	if start < 0 || end <= start {
		return GeneratedWorld{}, fmt.Errorf("arona returned non-JSON response")
	}
	var gw GeneratedWorld
	if err := json.Unmarshal([]byte(clean[start:end+1]), &gw); err != nil {
		return GeneratedWorld{}, err
	}
	for _, p := range gw.Places {
		if p.ID == "" {
			continue
		}
		wm.AddPlace(location.PlaceNode{ID: p.ID, Name: p.Name, Summary: p.Description, EntryMinutes: 1})
		_ = st.UpsertPlace(store.Place{ID: p.ID, Name: p.Name, Description: p.Description})
	}
	for _, c := range gw.Characters {
		if c.ID == "" {
			continue
		}
		loc := c.Location
		if loc == "" && len(gw.Places) > 0 {
			loc = gw.Places[0].ID
		}
		mood := c.Mood
		if mood == "" {
			mood = "calm"
		}
		_ = st.UpsertCharacter(store.Character{
			ID:       c.ID,
			Name:     c.Name,
			Location: loc,
			Activity: "arrived",
			Mood:     mood,
			Prompt:   c.Prompt,
		})
	}
	return gw, nil
}
