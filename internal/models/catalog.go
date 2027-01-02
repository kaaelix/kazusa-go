package models

import "slices"

type ThinkingOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type RawModel struct {
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Provider          string           `json:"provider"`
	Alias             string           `json:"alias,omitempty"`
	Available         *bool            `json:"available,omitempty"`
	UnavailableReason string           `json:"unavailableReason,omitempty"`
	ContextWindow     int              `json:"contextWindow,omitempty"`
	Reasoning         bool             `json:"reasoning,omitempty"`
	SupportsTools     *bool            `json:"supportsTools,omitempty"`
	Input             []string         `json:"input,omitempty"`
	ThinkingLevels    []ThinkingOption `json:"thinkingLevels,omitempty"`
	ThinkingDefault   string           `json:"thinkingDefault,omitempty"`
}

type ProviderOutcome struct {
	Provider string `json:"provider"`
	Status   string `json:"status"` // "ready" | "auth-rejected" | "unavailable"
}

type ModelsListPayload struct {
	Models           []RawModel        `json:"models"`
	ProviderOutcomes []ProviderOutcome `json:"providerOutcomes,omitempty"`
	PendingProviders []string          `json:"pendingProviders,omitempty"`
}

type ModelOption struct {
	Ref               string           `json:"ref"`
	Provider          string           `json:"provider"`
	ID                string           `json:"id"`
	Name              string           `json:"name"`
	Alias             string           `json:"alias,omitempty"`
	Available         bool             `json:"available"`
	UnavailableReason string           `json:"unavailableReason,omitempty"`
	ContextWindow     int              `json:"contextWindow,omitempty"`
	Reasoning         bool             `json:"reasoning,omitempty"`
	ThinkingLevels    []ThinkingOption `json:"thinkingLevels"`
	ThinkingDefault   string           `json:"thinkingDefault,omitempty"`
}

type PictureModel struct {
	Ref       string `json:"ref"`
	Provider  string `json:"provider"`
	ID        string `json:"id"`
	Name      string `json:"name"`
	Alias     string `json:"alias,omitempty"`
	Available bool   `json:"available"`
}

var validThinkingLevels = map[string]bool{
	"off": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "adaptive": true, "max": true,
}

func filterThinkingOptions(levels []ThinkingOption) []ThinkingOption {
	out := make([]ThinkingOption, 0, len(levels))
	for _, l := range levels {
		if validThinkingLevels[l.ID] {
			out = append(out, l)
		}
	}
	return out
}

// CatalogModels filters models runnable by characters (`models/http.ts`).
func CatalogModels(payload ModelsListPayload, shortlistAliases map[string]string) []ModelOption {
	out := make([]ModelOption, 0, len(payload.Models))
	for _, m := range payload.Models {
		if m.SupportsTools != nil && !*m.SupportsTools {
			continue
		}
		if m.UnavailableReason == "missing-auth" {
			continue
		}
		ref := m.Provider + "/" + m.ID
		alias := m.Alias
		if alias == "" {
			if shortlistAliases != nil {
				alias = shortlistAliases[ref]
			}
		}
		avail := m.Available == nil || *m.Available
		td := ""
		if validThinkingLevels[m.ThinkingDefault] {
			td = m.ThinkingDefault
		}
		out = append(out, ModelOption{
			Ref:               ref,
			Provider:          m.Provider,
			ID:                m.ID,
			Name:              m.Name,
			Alias:             alias,
			Available:         avail,
			UnavailableReason: m.UnavailableReason,
			ContextWindow:     m.ContextWindow,
			Reasoning:         m.Reasoning,
			ThinkingLevels:    filterThinkingOptions(m.ThinkingLevels),
			ThinkingDefault:   td,
		})
	}
	return out
}

// PictureModels filters models accepting image input (`models/http.ts`).
func PictureModels(payload ModelsListPayload) []PictureModel {
	out := make([]PictureModel, 0)
	for _, m := range payload.Models {
		if !slices.Contains(m.Input, "image") || m.UnavailableReason == "missing-auth" {
			continue
		}
		avail := m.Available == nil || *m.Available
		out = append(out, PictureModel{
			Ref:       m.Provider + "/" + m.ID,
			Provider:  m.Provider,
			ID:        m.ID,
			Name:      m.Name,
			Alias:     m.Alias,
			Available: avail,
		})
	}
	return out
}

type ProviderCatalogInfo struct {
	Status  string `json:"status,omitempty"`
	Models  int    `json:"models"`
	Pending bool   `json:"pending"`
}

func ProviderInCatalog(payload ModelsListPayload, provider string) ProviderCatalogInfo {
	info := ProviderCatalogInfo{
		Pending: slices.Contains(payload.PendingProviders, provider),
	}
	for _, o := range payload.ProviderOutcomes {
		if o.Provider == provider {
			info.Status = o.Status
			break
		}
	}
	for _, m := range CatalogModels(payload, nil) {
		if m.Provider == provider && m.Available {
			info.Models++
		}
	}
	return info
}
