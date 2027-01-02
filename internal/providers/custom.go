package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/models"
)

// LocalKey mirrors `LOCAL_KEY` in kazusa-ref `providers/http.ts`.
const LocalKey = "local"

// CustomProviderIDs mirrors `CUSTOM_PROVIDER_IDS` slot pool (8 slots: custom-1..custom-8).
var CustomProviderIDs = []string{
	"custom-1", "custom-2", "custom-3", "custom-4",
	"custom-5", "custom-6", "custom-7", "custom-8",
}

type CustomModel struct {
	ID              string                  `json:"id"`
	Name            string                  `json:"name"`
	Use             string                  `json:"use"` // "chat" | "memory" | "decision"
	ContextWindow   int                     `json:"contextWindow,omitempty"`
	Pictures        bool                    `json:"pictures,omitempty"`
	Reasoning       bool                    `json:"reasoning,omitempty"`
	ThinkingLevels  []models.ThinkingOption `json:"thinkingLevels,omitempty"`
	ThinkingDefault string                  `json:"thinkingDefault,omitempty"`
}

type CustomProvider struct {
	ID      string        `json:"id"`
	Label   string        `json:"label"`
	Address string        `json:"address"`
	Models  []CustomModel `json:"models"`
}

var (
	reLocalName  = regexp.MustCompile(`(?i)^([^.:]+|.+\.(local|lan|home|internal))$`)
	reSuffixPath = regexp.MustCompile(`/(chat/completions|completions|models|embeddings|systemone)$`)
	reVersionEnd = regexp.MustCompile(`(?i)/v\d+[a-z0-9]*$`)
	reDecisionID = regexp.MustCompile(`(?i)(^|[/_-])(jev|kev|nimble|tev\d|clef|laya|d[13]|decider|decision)([-_.:]|$)`)
	reMemoryID   = regexp.MustCompile(`(?i)embed|(^|[/_-])(bge|e5|gte)[-_]`)
)

var privatePrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/32"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("169.254.0.0/16"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("::/127"),
	netip.MustParsePrefix("fc00::/7"),
	netip.MustParsePrefix("fe80::/10"),
}

func isNearby(hostname string) bool {
	host := strings.TrimSuffix(strings.TrimPrefix(hostname, "["), "]")
	if addr, err := netip.ParseAddr(host); err == nil {
		for _, p := range privatePrefixes {
			if p.Contains(addr) {
				return true
			}
		}
		return false
	}
	return reLocalName.MatchString(host)
}

// BaseURLs mirrors `baseUrls` in kazusa-ref `providers/custom.ts`.
func BaseURLs(raw string) ([]string, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return nil, fmt.Errorf("empty address")
	}
	hasScheme := strings.HasPrefix(strings.ToLower(text), "http://") || strings.HasPrefix(strings.ToLower(text), "https://")
	parseInput := text
	if !hasScheme {
		parseInput = "http://" + text
	}
	u, err := url.Parse(parseInput)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("invalid address: %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	if !hasScheme {
		if isNearby(u.Hostname()) {
			scheme = "http"
		} else {
			scheme = "https"
		}
	}
	host := strings.ToLower(u.Host)
	if scheme == "http" && strings.HasSuffix(host, ":80") {
		host = strings.TrimSuffix(host, ":80")
	} else if scheme == "https" && strings.HasSuffix(host, ":443") {
		host = strings.TrimSuffix(host, ":443")
	}
	path := strings.TrimRight(u.Path, "/")
	path = reSuffixPath.ReplaceAllString(path, "")
	base := scheme + "://" + host + path
	if reVersionEnd.MatchString(path) {
		return []string{base}, nil
	}
	if path != "" {
		return []string{base, base + "/v1"}, nil
	}
	return []string{base + "/v1", base}, nil
}

// NormalizeProviderAddress mirrors `normalizeProviderAddress` in `providers/http.ts`.
func NormalizeProviderAddress(raw string) (string, error) {
	text := strings.TrimSpace(raw)
	hasScheme := strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://")
	parseInput := text
	if !hasScheme {
		parseInput = "http://" + text
	}
	u, err := url.Parse(parseInput)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid address: %q", raw)
	}
	return u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/"), nil
}

// SameServer mirrors `sameServer` in `providers/http.ts`.
func SameServer(one, other string) bool {
	u1, err1 := BaseURLs(one)
	u2, err2 := BaseURLs(other)
	if err1 != nil || err2 != nil {
		return false
	}
	set := make(map[string]bool, len(u2))
	for _, x := range u2 {
		set[x] = true
	}
	for _, x := range u1 {
		if set[x] {
			return true
		}
	}
	return false
}

// FreeCustomID mirrors `freeId` in `providers/http.ts`.
func FreeCustomID(taken []CustomProvider, picked map[string]bool) string {
	used := make(map[string]bool, len(taken))
	for _, p := range taken {
		used[p.ID] = true
	}
	var free []string
	for _, id := range CustomProviderIDs {
		if !used[id] {
			free = append(free, id)
		}
	}
	if len(free) == 0 {
		return ""
	}
	for _, id := range free {
		if !picked[id] {
			return id
		}
	}
	return free[0]
}

// CustomModels returns all player-added models for a given use (`"chat"|"memory"|"decision"`).
func CustomModels(use string, providers []CustomProvider) []map[string]any {
	var out []map[string]any
	for _, p := range providers {
		for _, m := range p.Models {
			if m.Use == use {
				entry := map[string]any{
					"id":       m.ID,
					"name":     m.Name,
					"use":      m.Use,
					"provider": p.ID,
					"address":  p.Address,
				}
				if m.ContextWindow > 0 {
					entry["contextWindow"] = m.ContextWindow
				}
				if m.Pictures {
					entry["pictures"] = true
				}
				if m.Reasoning {
					entry["reasoning"] = true
				}
				out = append(out, entry)
			}
		}
	}
	return out
}

func inferModelUse(id, typ string, raw map[string]any) string {
	if typ == "decision" || (reDecisionID.MatchString(id) && !reMemoryID.MatchString(typ)) || decisions.SaysItDecides(raw) {
		return "decision"
	}
	if reMemoryID.MatchString(id) || reMemoryID.MatchString(typ) {
		return "memory"
	}
	return "chat"
}

// ListedModels mirrors `listedModels` in kazusa-ref `providers/custom.ts`.
func ListedModels(body any) ([]CustomModel, bool) {
	var rows []any
	switch v := body.(type) {
	case []any:
		rows = v
	case map[string]any:
		arr, ok := v["data"].([]any)
		if !ok {
			return nil, false
		}
		rows = arr
	default:
		return nil, false
	}
	seen := make(map[string]CustomModel)
	for _, r := range rows {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		id, _ := m["id"].(string)
		if id == "" {
			continue
		}
		typ, _ := m["type"].(string)
		use := inferModelUse(id, typ, m)
		name, _ := m["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" {
			if idx := strings.LastIndexByte(id, '/'); idx >= 0 && idx+1 < len(id) {
				name = id[idx+1:]
			} else {
				name = id
			}
		}
		if runes := []rune(name); len(runes) > 100 {
			name = string(runes[:100])
		}
		cm := CustomModel{ID: id, Name: name, Use: use}
		if use == "chat" {
			for _, k := range []string{"max_model_len", "context_length"} {
				if f, ok := m[k].(float64); ok && f > 0 && math.Trunc(f) == f {
					cm.ContextWindow = int(f)
					break
				}
			}
			if cm.ContextWindow == 0 {
				if meta, ok := m["meta"].(map[string]any); ok {
					if f, ok := meta["n_ctx_train"].(float64); ok && f > 0 && math.Trunc(f) == f {
						cm.ContextWindow = int(f)
					}
				}
			}
			if arch, ok := m["architecture"].(map[string]any); ok {
				if mods, ok := arch["input_modalities"].([]any); ok {
					for _, mod := range mods {
						if s, _ := mod.(string); s == "image" {
							cm.Pictures = true
							break
						}
					}
				}
			}
			// Preserve provider-reported thinkingLevels / thinkingDefault when `/models` advertises them.
			for _, tk := range []string{"thinkingLevels", "thinking_levels", "supported_thinking_levels"} {
				if arr, ok := m[tk].([]any); ok && len(arr) > 0 {
					opts := make([]models.ThinkingOption, 0, len(arr))
					for _, item := range arr {
						switch v := item.(type) {
						case string:
							if id := strings.TrimSpace(v); id != "" {
								opts = append(opts, models.ThinkingOption{ID: id, Label: strings.ToUpper(id[:1]) + id[1:]})
							}
						case map[string]any:
							id, _ := v["id"].(string)
							id = strings.TrimSpace(id)
							if id == "" {
								continue
							}
							lbl, _ := v["label"].(string)
							if strings.TrimSpace(lbl) == "" {
								lbl = strings.ToUpper(id[:1]) + id[1:]
							}
							opts = append(opts, models.ThinkingOption{ID: id, Label: lbl})
						}
					}
					if len(opts) > 0 {
						cm.ThinkingLevels = opts
						cm.Reasoning = true
						break
					}
				}
			}
			for _, dk := range []string{"thinkingDefault", "thinking_default", "default_thinking_level"} {
				if s, ok := m[dk].(string); ok && strings.TrimSpace(s) != "" {
					cm.ThinkingDefault = strings.TrimSpace(s)
					break
				}
			}
		}
		seen[id] = cm
	}
	out := make([]CustomModel, 0, len(seen))
	for _, cm := range seen {
		out = append(out, cm)
	}
	sort.Slice(out, func(i, j int) bool {
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, true
}

type LookupResult struct {
	Address string        `json:"address,omitempty"`
	Models  []CustomModel `json:"models,omitempty"`
	Problem string        `json:"problem,omitempty"`
}

// LookUp mirrors `lookUp` in kazusa-ref `providers/custom.ts`.
func LookUp(ctx context.Context, raw, key string, client *http.Client) LookupResult {
	candidates, err := BaseURLs(raw)
	if err != nil {
		return LookupResult{Problem: fmt.Sprintf(`"%s" isn't an address. Write it like https://api.example.com/v1.`, raw)}
	}
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	reached := ""
	for _, addr := range candidates {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, addr+"/models", nil)
		if err != nil {
			break
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(req)
		if err != nil {
			break
		}
		status := resp.StatusCode
		var body any
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body)
		_ = resp.Body.Close()
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			if key != "" {
				return LookupResult{Problem: "The server rejected this key."}
			}
			return LookupResult{Problem: "The server asks for an API key."}
		}
		if status >= 500 {
			return LookupResult{Problem: fmt.Sprintf("The server answered with an error (%d).", status)}
		}
		if reached == "" {
			reached = addr
		}
		if status < 200 || status >= 300 {
			continue
		}
		if models, ok := ListedModels(body); ok {
			return LookupResult{Address: addr, Models: models}
		}
	}
	if reached != "" {
		return LookupResult{Address: reached, Models: []CustomModel{}}
	}
	trimmed := strings.TrimPrefix(strings.TrimPrefix(candidates[0], "https://"), "http://")
	return LookupResult{Problem: fmt.Sprintf("Couldn't reach %s. Is the server running?", trimmed)}
}
