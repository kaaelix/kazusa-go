package providers

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/models"
)

// CheckDelaysMS mirrors `CHECK_DELAYS_MS` in `providers/pause.ts`.
var CheckDelaysMS = []int64{1_500, 6_000, 20_000}

func InlineKeyID(provider string) string { return "inline-api-key:" + provider }
func ProfileIDFor(provider string) string { return provider + ":manual" }

// ClearFailures resets cooldown/disable state on a ProfileStats copy (`clearFailures` in `pause.ts`).
func ClearFailures(s ProfileStats) ProfileStats {
	s.DisabledUntil = 0
	s.DisabledReason = ""
	s.CooldownUntil = 0
	s.CooldownReason = ""
	s.ErrorCount = 0
	s.FailureCounts = nil
	return s
}

type ProviderEntry struct {
	ID      string   `json:"id"`
	Label   string   `json:"label"`
	Plugin  string   `json:"plugin,omitempty"`
	KeysURL string   `json:"keysUrl,omitempty"`
	KeyName string   `json:"keyName,omitempty"`
	EnvVars []string `json:"envVars,omitempty"`
	Local   bool     `json:"local,omitempty"`
	Address string   `json:"address,omitempty"`
	Speech  bool     `json:"speech,omitempty"`
}

func KeySource(entry ProviderEntry, env map[string]string, hasConfigKey, hasProfileKey bool) string {
	if hasConfigKey {
		return "config"
	}
	if hasProfileKey {
		return "profile"
	}
	for _, k := range entry.EnvVars {
		if strings.TrimSpace(env[k]) != "" {
			return "env"
		}
	}
	return "none"
}

// KeyProblem mirrors `keyProblem` in kazusa-ref `providers/http.ts`.
func KeyProblem(entry ProviderEntry, info models.ProviderCatalogInfo, address string) string {
	if info.Pending {
		return fmt.Sprintf("%s is taking too long to list its models. Try again in a minute.", entry.Label)
	}
	if info.Status == "auth-rejected" {
		return fmt.Sprintf("%s rejected this key.", entry.Label)
	}
	if info.Status == "unavailable" {
		if address != "" {
			trimmed := strings.TrimPrefix(strings.TrimPrefix(address, "https://"), "http://")
			return fmt.Sprintf("Couldn't reach %s at %s. Is it running there?", entry.Label, trimmed)
		}
		if entry.Local {
			return fmt.Sprintf("Couldn't reach %s on this computer. Is it running?", entry.Label)
		}
		return fmt.Sprintf("Couldn't reach %s. Try again later.", entry.Label)
	}
	if info.Models == 0 {
		if entry.Local {
			return fmt.Sprintf("%s has no models yet. Download one in %s first.", entry.Label, entry.Label)
		}
		return fmt.Sprintf("%s offers no models for this key.", entry.Label)
	}
	return ""
}

// HTTPDeps configures `/kazusa/providers*` routes.
type HTTPDeps struct {
	Entries       []ProviderEntry
	Env           func() map[string]string
	HasConfigKey  func(provider string) bool
	ReadKey       func(provider string) (string, bool)
	SaveKey       func(provider, key string) error
	RemoveKey     func(provider string) error
	ReadAddress   func(entry ProviderEntry) string
	WriteAddress  func(entry ProviderEntry, address string) error
	ListCustom    func() []CustomProvider
	SaveCustom    func(p CustomProvider, key string) error
	DeleteCustom  func(id string) error
	Picked        func() map[string]bool
	LookUp        func(ctx context.Context, addr, key string) LookupResult
	GetPause      func() bool
	SetPause      func(enabled bool) error
	CheckKey      func(entry ProviderEntry, key, address string) string
	OnSaved       func(provider string)
}

func RegisterHTTP(mux *http.ServeMux, deps HTTPDeps) {
	var writeMu sync.Mutex

	findEntry := func(id string) (ProviderEntry, bool) {
		for _, e := range deps.Entries {
			if e.ID == id {
				return e, true
			}
		}
		return ProviderEntry{}, false
	}
	findCustom := func(id string) (CustomProvider, bool) {
		if deps.ListCustom == nil {
			return CustomProvider{}, false
		}
		for _, p := range deps.ListCustom() {
			if p.ID == id {
				return p, true
			}
		}
		return CustomProvider{}, false
	}
	envMap := func() map[string]string {
		if deps.Env != nil {
			return deps.Env()
		}
		return nil
	}
	summaryOf := func(e ProviderEntry) map[string]any {
		hasCfg := deps.HasConfigKey != nil && deps.HasConfigKey(e.ID)
		hasProf := false
		if deps.ReadKey != nil {
			_, hasProf = deps.ReadKey(e.ID)
		}
		out := map[string]any{
			"id":      e.ID,
			"label":   e.Label,
			"keyName": e.KeyName,
			"key":     KeySource(e, envMap(), hasCfg, hasProf),
		}
		if e.KeysURL != "" {
			out["keysUrl"] = e.KeysURL
		}
		if e.Local {
			out["local"] = true
		}
		if e.Speech {
			out["speech"] = true
		}
		if e.Address != "" {
			addr := e.Address
			if deps.ReadAddress != nil {
				if custom := deps.ReadAddress(e); custom != "" {
					addr = custom
				}
			}
			out["address"] = addr
			out["defaultAddress"] = e.Address
		}
		return out
	}
	customSummary := func(p CustomProvider) map[string]any {
		key, ok := "", false
		if deps.ReadKey != nil {
			key, ok = deps.ReadKey(p.ID)
		}
		ksrc := "none"
		if ok {
			ksrc = "profile"
		}
		mods := p.Models
		if mods == nil {
			mods = []CustomModel{}
		}
		return map[string]any{
			"id":      p.ID,
			"label":   p.Label,
			"keyName": "",
			"key":     ksrc,
			"address": p.Address,
			"custom": map[string]any{
				"models": mods,
				"keyed":  ok && key != LocalKey,
			},
		}
	}
	askOwn := func(ctx context.Context, addr, given string, own *CustomProvider) (LookupResult, string) {
		key := given
		if key == "" && own != nil && deps.ReadKey != nil {
			if saved, ok := deps.ReadKey(own.ID); ok && saved != LocalKey {
				key = saved
			}
		}
		if own != nil && key != "" && given == "" && !SameServer(addr, own.Address) {
			return LookupResult{Problem: "That's a different server. Enter its API key too."}, ""
		}
		if deps.LookUp == nil {
			return LookUp(ctx, addr, key, nil), key
		}
		return deps.LookUp(ctx, addr, key), key
	}

	mux.HandleFunc("GET /kazusa/providers", func(w http.ResponseWriter, _ *http.Request) {
		list := make([]map[string]any, 0, len(deps.Entries))
		if deps.ListCustom != nil {
			for _, p := range deps.ListCustom() {
				list = append(list, customSummary(p))
			}
		}
		for _, e := range deps.Entries {
			list = append(list, summaryOf(e))
		}
		pause := true
		if deps.GetPause != nil {
			pause = deps.GetPause()
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"providers": list, "pauseOnProblem": pause})
	})

	mux.HandleFunc("POST /kazusa/providers/pause", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil || body.Enabled == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "enabled boolean is required."})
			return
		}
		if deps.SetPause != nil {
			if err := deps.SetPause(*body.Enabled); err != nil {
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"pauseOnProblem": *body.Enabled})
	})

	mux.HandleFunc("POST /kazusa/providers/key", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Provider string  `json:"provider"`
			Key      string  `json:"key"`
			Address  *string `json:"address"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 64_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		body.Provider = strings.TrimSpace(body.Provider)
		body.Key = strings.TrimSpace(body.Key)
		if body.Provider == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "provider is required."})
			return
		}
		if body.Address != nil {
			trimmedAddr := strings.TrimSpace(*body.Address)
			if len([]rune(trimmedAddr)) > 500 {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "address is too long."})
				return
			}
			body.Address = &trimmedAddr
		}
		entry, ok := findEntry(body.Provider)
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown provider: " + body.Provider + "."})
			return
		}
		if deps.HasConfigKey != nil && deps.HasConfigKey(entry.ID) {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": entry.Label + " reads its key from openclaw.json; change it there."})
			return
		}
		key := body.Key
		if key == "" && body.Address != nil && deps.ReadKey != nil {
			key, _ = deps.ReadKey(entry.ID)
		}
		if key == "" && entry.Local {
			key = LocalKey
		}
		if key == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Paste a " + entry.Label + " key."})
			return
		}
		addr := ""
		if entry.Address != "" && body.Address != nil && *body.Address != "" {
			norm, err := NormalizeProviderAddress(*body.Address)
			if err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": fmt.Sprintf(`"%s" isn't an address. Write it like %s.`, *body.Address, entry.Address)})
				return
			}
			if norm != entry.Address {
				addr = norm
			}
		} else if entry.Address != "" && body.Address == nil && deps.ReadAddress != nil {
			addr = deps.ReadAddress(entry)
		}
		writeMu.Lock()
		if deps.CheckKey != nil {
			if prob := deps.CheckKey(entry, key, addr); prob != "" {
				writeMu.Unlock()
				httphelper.SendJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": prob})
				return
			}
		}
		prevAddr := ""
		if deps.ReadAddress != nil && entry.Address != "" {
			prevAddr = deps.ReadAddress(entry)
		}
		if deps.WriteAddress != nil && entry.Address != "" {
			if err := deps.WriteAddress(entry, addr); err != nil {
				writeMu.Unlock()
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
		}
		if deps.SaveKey != nil {
			if err := deps.SaveKey(entry.ID, key); err != nil {
				if deps.WriteAddress != nil && entry.Address != "" {
					_ = deps.WriteAddress(entry, prevAddr)
				}
				writeMu.Unlock()
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
		}
		writeMu.Unlock()
		if deps.OnSaved != nil {
			deps.OnSaved(entry.ID)
		}
		httphelper.SendJSON(w, http.StatusOK, summaryOf(entry))
	})

	mux.HandleFunc("POST /kazusa/providers/custom/models", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Provider string `json:"provider"`
			Address  string `json:"address"`
			Key      string `json:"key"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 64_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		body.Address = strings.TrimSpace(body.Address)
		body.Key = strings.TrimSpace(body.Key)
		if body.Address == "" || len([]rune(body.Address)) > 500 {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "address must be 1..500 characters."})
			return
		}
		var own *CustomProvider
		if body.Provider != "" {
			p, ok := findCustom(body.Provider)
			if !ok {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown provider: " + body.Provider + "."})
				return
			}
			own = &p
		}
		res, _ := askOwn(r.Context(), body.Address, body.Key, own)
		if res.Problem != "" {
			httphelper.SendJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": res.Problem})
			return
		}
		mods := res.Models
		if mods == nil {
			mods = []CustomModel{}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"address": res.Address, "models": mods})
	})

	mux.HandleFunc("POST /kazusa/providers/custom", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Provider string        `json:"provider"`
			Label    string        `json:"label"`
			Address  string        `json:"address"`
			Key      string        `json:"key"`
			Models   []CustomModel `json:"models"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 128_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		body.Label = strings.TrimSpace(body.Label)
		body.Address = strings.TrimSpace(body.Address)
		body.Key = strings.TrimSpace(body.Key)
		if body.Label == "" || len([]rune(body.Label)) > 60 {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "label must be 1..60 characters."})
			return
		}
		if body.Address == "" || len([]rune(body.Address)) > 500 {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "address must be 1..500 characters."})
			return
		}
		if len(body.Models) < 1 || len(body.Models) > 500 {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "models must have 1..500 entries."})
			return
		}
		for i := range body.Models {
			m := &body.Models[i]
			m.ID = strings.TrimSpace(m.ID)
			m.Name = strings.TrimSpace(m.Name)
			if m.ID == "" || strings.ContainsAny(m.ID, " \t\r\n") || len([]rune(m.ID)) > 200 {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "A model id has no spaces."})
				return
			}
			if m.Name == "" || len([]rune(m.Name)) > 100 {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "model name must be 1..100 characters."})
				return
			}
			if m.Use != "chat" && m.Use != "memory" && m.Use != "decision" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "model use must be chat, memory, or decision."})
				return
			}
			if m.ContextWindow < 0 {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "contextWindow must be positive."})
				return
			}
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		var all []CustomProvider
		if deps.ListCustom != nil {
			all = deps.ListCustom()
		}
		var own *CustomProvider
		if body.Provider != "" {
			for i := range all {
				if all[i].ID == body.Provider {
					own = &all[i]
					break
				}
			}
			if own == nil {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown provider: " + body.Provider + "."})
				return
			}
		}
		id := ""
		if own != nil {
			id = own.ID
		} else {
			var picked map[string]bool
			if deps.Picked != nil {
				picked = deps.Picked()
			}
			id = FreeCustomID(all, picked)
		}
		if id == "" {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("You can add %d providers of your own. Remove one first.", len(CustomProviderIDs))})
			return
		}
		res, key := askOwn(r.Context(), body.Address, body.Key, own)
		if res.Problem != "" {
			httphelper.SendJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": res.Problem})
			return
		}
		if key == "" {
			key = LocalKey
		}
		cp := CustomProvider{ID: id, Label: body.Label, Address: res.Address, Models: body.Models}
		if deps.SaveCustom != nil {
			if err := deps.SaveCustom(cp, key); err != nil {
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
		}
		if deps.OnSaved != nil {
			deps.OnSaved(cp.ID)
		}
		httphelper.SendJSON(w, http.StatusOK, customSummary(cp))
	})

	mux.HandleFunc("POST /kazusa/providers/remove", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Provider string `json:"provider"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		body.Provider = strings.TrimSpace(body.Provider)
		if body.Provider == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "provider is required."})
			return
		}
		if own, ok := findCustom(body.Provider); ok {
			writeMu.Lock()
			var rerr error
			if deps.RemoveKey != nil {
				rerr = deps.RemoveKey(own.ID)
			}
			if rerr == nil && deps.DeleteCustom != nil {
				rerr = deps.DeleteCustom(own.ID)
			}
			writeMu.Unlock()
			if rerr != nil {
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": rerr.Error()})
				return
			}
			httphelper.SendJSON(w, http.StatusOK, customSummary(own))
			return
		}
		entry, ok := findEntry(body.Provider)
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown provider: " + body.Provider + "."})
			return
		}
		writeMu.Lock()
		var rerr error
		if deps.RemoveKey != nil {
			rerr = deps.RemoveKey(entry.ID)
		}
		writeMu.Unlock()
		if rerr != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": rerr.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, summaryOf(entry))
	})
}
