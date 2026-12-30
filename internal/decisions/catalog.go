package decisions

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type DecisionModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type SourceSpec struct {
	API    string
	List   string
	All    bool
	Known  []DecisionModel
	Path   string
	Format DecisionFormat
}

// Sources mirrors `SOURCES` in kazusa-ref `decisions/catalog.ts`.
var Sources = map[string]SourceSpec{
	"deepinfra": {API: "https://api.deepinfra.com/v1", List: "https://api.deepinfra.com/models/list"},
	"fireworks": {API: "https://api.fireworks.ai/inference/v1", Known: []DecisionModel{{ID: "accounts/fireworks/models/rune", Name: "Rune"}}},
	"google":    {API: "https://generativelanguage.googleapis.com/v1beta", List: "/models?pageSize=1000", Path: "/decisions", Format: FormatGoogle},
	"huggingface": {
		API: "https://router.huggingface.co/v1",
		List: "https://huggingface.co/api/models?filter=decision-model&inference_provider=all&limit=100",
		All: true,
	},
	"litellm":      {List: "/model/info"},
	"lmstudio":     {List: "/api/v1/models"},
	"nvidia":       {API: "https://integrate.api.nvidia.com/v1", List: "/models"},
	"ollama":       {List: "/api/tags"},
	"ollama-cloud": {API: "https://ollama.com/v1", List: "https://ollama.com/api/tags"},
	"openai":       {API: "https://api.openai.com/v1", Known: []DecisionModel{{ID: "gpt-6-luna", Name: "GPT-6 Luna"}}, Path: "/decisions", Format: FormatOpenAI},
	"openrouter":   {API: "https://openrouter.ai/api/v1", List: "/models?output_modalities=decisions", Path: "/decisions"},
	"typesafe":     {API: "https://api.typesafe.ai/v1", List: "/models", All: true},
	"venice":       {API: "https://api.venice.ai/api/v1", List: "/models?type=decision"},
}

var DecisionSources = []string{
	"deepinfra", "fireworks", "google", "huggingface", "litellm", "lmstudio",
	"nvidia", "ollama", "ollama-cloud", "openai", "openrouter", "typesafe", "venice",
}

var reUnfit = regexp.MustCompile(`^(scaledown/classify-1|respan/span-01(-lite)?|langchain/raven-1|morph/prism|jaredpalmer/kev-4b|fastino/GLiDE-0\.4B)(:|$)`)

type Endpoint struct {
	URL    string
	Format DecisionFormat
	Own    string
}

var defaultOwnAddresses = map[string]string{
	"ollama":   "http://127.0.0.1:11434",
	"lmstudio": "http://127.0.0.1:1234",
}

// OwnRoot returns the root URL (without `/v1`) for self-hosted decision sources (`ownRoot` in `decisions/catalog.ts:88`).
func OwnRoot(provider, address string) (string, bool) {
	spec, ok := Sources[provider]
	if !ok || spec.API != "" {
		return "", false
	}
	base := strings.TrimSpace(address)
	if base == "" {
		base = defaultOwnAddresses[provider]
	}
	base = strings.TrimRight(base, "/")
	if len(base) >= 3 && strings.EqualFold(base[len(base)-3:], "/v1") {
		base = base[:len(base)-3]
	}
	if base == "" {
		return "", false
	}
	return base, true
}

// DecidesAt checks whether a self-hosted provider at `address` lists at least one decision model
// (`decidesAt` in `decisions/catalog.ts`).
func DecidesAt(ctx context.Context, provider, address, key string, client *http.Client) bool {
	root, ok := OwnRoot(provider, address)
	if !ok {
		return false
	}
	return len(FetchDecisionModels(ctx, provider, root, key, client)) > 0
}

func EndpointOf(provider, root string) (Endpoint, bool) {
	spec, ok := Sources[provider]
	if !ok {
		return Endpoint{}, false
	}
	path := spec.Path
	if path == "" {
		path = "/systemone"
	}
	if spec.API == "" {
		if root == "" {
			return Endpoint{}, false
		}
		return Endpoint{URL: strings.TrimRight(root, "/") + "/v1/systemone", Own: root}, true
	}
	return Endpoint{URL: spec.API + path, Format: spec.Format}, true
}

func IsElsewhere(provider, configuredBaseURL string) bool {
	spec, ok := Sources[provider]
	addr := strings.TrimSpace(configuredBaseURL)
	if !ok || spec.API == "" || addr == "" {
		return false
	}
	u1, err1 := url.Parse(addr)
	u2, err2 := url.Parse(spec.API)
	if err1 != nil || err2 != nil || u1.Host == "" {
		return true
	}
	return u1.Host != u2.Host
}

func strSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func containsStr(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

func hasSuffixStr(ss []string, suf string) bool {
	for _, s := range ss {
		if strings.HasSuffix(s, suf) {
			return true
		}
	}
	return false
}

func markedDecision(row map[string]any) bool {
	if t, _ := row["type"].(string); t == "decision" {
		return true
	}
	if containsStr(strSlice(row["capabilities"]), "decision") {
		return true
	}
	if arch, ok := row["architecture"].(map[string]any); ok {
		if containsStr(strSlice(arch["output_modalities"]), "decisions") {
			eps := strSlice(row["endpoints"])
			if eps == nil || hasSuffixStr(eps, "/decisions") {
				return true
			}
		}
	}
	if hasSuffixStr(strSlice(row["supported_endpoints"]), "/systemone") {
		return true
	}
	if containsStr(strSlice(row["supportedGenerationMethods"]), "createDecision") {
		return true
	}
	if mi, ok := row["model_info"].(map[string]any); ok {
		if mode, _ := mi["mode"].(string); mode == "decisions" || mode == "evaluation" {
			return true
		}
	}
	return false
}

// SaysItDecides mirrors `saysItDecides` in `decisions/catalog.ts`.
func SaysItDecides(listed any) bool {
	row, ok := listed.(map[string]any)
	return ok && markedDecision(row)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// DecisionModelsIn mirrors `decisionModelsIn` in `decisions/catalog.ts`.
func DecisionModelsIn(body any, all bool, nowMS int64) ([]DecisionModel, bool) {
	var list []any
	switch v := body.(type) {
	case []any:
		list = v
	case map[string]any:
		if arr, ok := v["models"].([]any); ok {
			list = arr
		} else if arr, ok := v["data"].([]any); ok {
			list = arr
		}
	}
	if list == nil {
		return nil, false
	}
	found := make(map[string]DecisionModel)
	for _, item := range list {
		row, ok := item.(map[string]any)
		if !ok || !(all || markedDecision(row)) {
			continue
		}
		if dep, ok := row["deprecated"].(float64); ok && dep > 0 && int64(dep*1000) <= nowMS {
			continue
		}
		idRaw, _ := row["id"].(string)
		keyRaw, _ := row["key"].(string)
		mnameRaw, _ := row["model_name"].(string)
		nameRaw, _ := row["name"].(string)
		given := firstNonEmpty(idRaw, keyRaw, mnameRaw)
		id := given
		if id == "" {
			id = strings.TrimPrefix(nameRaw, "models/")
		}
		if id == "" || reUnfit.MatchString(id) {
			continue
		}
		specName := ""
		if ms, ok := row["model_spec"].(map[string]any); ok {
			specName, _ = ms["name"].(string)
		}
		disp1, _ := row["display_name"].(string)
		disp2, _ := row["displayName"].(string)
		givenName := ""
		if given != "" {
			givenName = nameRaw
		}
		last := id
		if idx := strings.LastIndex(id, "/"); idx >= 0 {
			last = id[idx+1:]
		}
		found[id] = DecisionModel{ID: id, Name: firstNonEmpty(specName, disp1, disp2, givenName, last)}
	}
	out := make([]DecisionModel, 0, len(found))
	for _, m := range found {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name) })
	return out, true
}

var (
	catCacheMu sync.Mutex
	catCache   = make(map[string]struct {
		at     time.Time
		models []DecisionModel
	})
)

func FetchDecisionModels(ctx context.Context, provider, root, key string, client *http.Client) []DecisionModel {
	spec, ok := Sources[provider]
	if !ok {
		return nil
	}
	base := spec.API
	if base == "" {
		base = strings.TrimRight(root, "/")
	}
	if spec.List == "" || base == "" {
		return spec.Known
	}
	u := spec.List
	if !strings.HasPrefix(u, "https:") {
		u = base + u
	}
	cacheKey := u + " " + key
	if spec.API != "" {
		catCacheMu.Lock()
		if hit, ok := catCache[cacheKey]; ok && time.Since(hit.at) < 5*time.Minute {
			catCacheMu.Unlock()
			return hit.models
		}
		catCacheMu.Unlock()
	}
	if client == nil {
		client = &http.Client{Timeout: 3 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil
	}
	if key != "" {
		if spec.Format == FormatGoogle {
			req.Header.Set("x-goog-api-key", key)
		} else {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	var body any
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil
	}
	models, ok := DecisionModelsIn(body, spec.All, time.Now().UnixMilli())
	if !ok {
		return nil
	}
	if spec.API != "" {
		catCacheMu.Lock()
		catCache[cacheKey] = struct {
			at     time.Time
			models []DecisionModel
		}{at: time.Now(), models: models}
		catCacheMu.Unlock()
	}
	return models
}
