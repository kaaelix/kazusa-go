package models

import (
	"regexp"
	"slices"
	"sort"
	"strings"
)

type ModelsConfig struct {
	Providers []string `json:"providers"`
	Chat      []string `json:"chat"`
	Console   []string `json:"console"`
	Decision  []string `json:"decision"`
	Embedding []string `json:"embedding"`
	Picture   []string `json:"picture"`
}

func DefaultModelsConfig() ModelsConfig {
	return ModelsConfig{
		Providers: []string{"openrp", "openrouter"},
		Chat:      []string{"Gemma 4 31B", "GLM 5.3 Flash", "MiMo V2.6 Flash", "DeepSeek V4.1 Flash"},
		Console:   []string{"GLM 5.3", "GLM 5.3 Flash", "DeepSeek V4.1 Flash"},
		Decision:  []string{"Jev"},
		Embedding: []string{"text-embedding-3-small"},
		Picture:   []string{"Gemini 3.8 Flash", "GPT-5.4 Mini", "Claude Haiku 5.5"},
	}
}

type Candidate struct {
	Provider  string `json:"provider"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Ref       string `json:"ref"`
	Available bool   `json:"available"`
}

var (
	nonAlnumRe     = regexp.MustCompile(`[^a-z0-9]`)
	vendorPrefixRe = regexp.MustCompile(`^[^:]*:\s*`)
)

func modelKey(s string) string {
	return nonAlnumRe.ReplaceAllString(strings.ToLower(s), "")
}

func nameKey(name string) string {
	return modelKey(vendorPrefixRe.ReplaceAllString(name, ""))
}

func idKey(id string) string {
	if idx := strings.LastIndexByte(id, '/'); idx >= 0 {
		id = id[idx+1:]
	}
	return modelKey(id)
}

// Preferred picks the first wanted model served by the highest-ranked provider (`models/config.ts`).
func Preferred(candidates []Candidate, wanted, providers []string) (Candidate, bool) {
	rank := func(c Candidate) int {
		if i := slices.Index(providers, c.Provider); i >= 0 {
			return i
		}
		return len(providers)
	}
	for _, want := range wanted {
		target := modelKey(want)
		var matches []Candidate
		for _, c := range candidates {
			if idKey(c.ID) == target || nameKey(c.Name) == target {
				matches = append(matches, c)
			}
		}
		if len(matches) == 0 {
			continue
		}
		sort.SliceStable(matches, func(i, j int) bool {
			return rank(matches[i]) < rank(matches[j])
		})
		return matches[0], true
	}
	return Candidate{}, false
}

// StartingModel picks the initial chat or console model ref (`models/starting.ts`).
func StartingModel(candidates []Candidate, cfg ModelsConfig, role string, customProviderIDs []string) string {
	if role == "" {
		role = "chat"
	}
	var avail []Candidate
	for _, c := range candidates {
		if c.Available {
			avail = append(avail, c)
		}
	}
	wanted := cfg.Chat
	if role == "console" {
		wanted = cfg.Console
	}
	if best, ok := Preferred(avail, wanted, cfg.Providers); ok {
		return best.Ref
	}
	if role == "console" {
		return ""
	}
	for _, c := range avail {
		if slices.Contains(customProviderIDs, c.Provider) {
			return c.Ref
		}
	}
	return ""
}
