package httpapi

import (
	"context"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
)

// isProviderConfigured mirrors `providerKeyConfigured` in `providers/keys.ts` + local addresses.
func (s *Server) isProviderConfigured(prov string) bool {
	if prov == "" {
		return false
	}
	if prov == s.cfg.DefaultProv && (s.cfg.DefaultKey != "" || s.cfg.DefaultBaseURL != "") {
		return true
	}
	if s.store != nil {
		if k, u, _, ok := s.store.GetProviderKey(prov); ok && (k != "" || u != "") {
			return true
		}
		var addrs map[string]string
		if s.store.GetWorldJSON("provider_addresses", &addrs) && strings.TrimSpace(addrs[prov]) != "" {
			return true
		}
	}
	if os.Getenv(strings.ToUpper(prov)+"_API_KEY") != "" {
		return true
	}
	return false
}

// ensureStartingModels computes & persists `model_starting` and `model_starting_console`
// on gateway start or first turn (`models/starting.ts`, `models/register.ts:165-184`).
func (s *Server) ensureStartingModels(ctx context.Context) (string, string) {
	if s.store == nil {
		return "", ""
	}
	var worldStarting, consoleStarting string
	_ = s.store.GetWorldJSON("model_starting", &worldStarting)
	_ = s.store.GetWorldJSON("model_starting_console", &consoleStarting)
	if worldStarting != "" && consoleStarting != "" {
		return worldStarting, consoleStarting
	}

	cands := make([]models.Candidate, 0, 16)
	seen := make(map[string]bool)
	addCand := func(prov, id, name string) {
		ref := prov + "/" + id
		if prov == "" || id == "" || seen[ref] {
			return
		}
		seen[ref] = true
		if name == "" {
			name = id
		}
		cands = append(cands, models.Candidate{
			Ref: ref, Provider: prov, ID: id, Name: name, Available: true,
		})
	}
	if s.cfg.DefaultProv != "" && s.cfg.DefaultModel != "" && (s.cfg.DefaultKey != "" || s.cfg.DefaultBaseURL != "") {
		addCand(s.cfg.DefaultProv, s.cfg.DefaultModel, s.cfg.DefaultModel)
	}
	builtinIDs := make([]string, 0, len(providers.BuiltinCatalog))
	for id := range providers.BuiltinCatalog {
		builtinIDs = append(builtinIDs, id)
	}
	sort.Strings(builtinIDs)
	for _, id := range builtinIDs {
		if !s.isProviderConfigured(id) {
			continue
		}
		spec := providers.BuiltinCatalog[id]
		if spec.DefaultModel != "" {
			addCand(id, spec.DefaultModel, spec.DefaultModel)
		}
	}
	var customProvs []providers.CustomProvider
	_ = s.store.GetWorldJSON("custom_providers", &customProvs)
	customIDs := make([]string, 0, len(customProvs))
	for _, cp := range customProvs {
		customIDs = append(customIDs, cp.ID)
		if !s.isProviderConfigured(cp.ID) {
			continue
		}
		for _, m := range cp.Models {
			if m.Use == "chat" {
				addCand(cp.ID, m.ID, m.Name)
			}
		}
	}
	if len(cands) == 0 {
		return worldStarting, consoleStarting
	}
	mCfg := s.pluginModelsConfig()
	if worldStarting == "" {
		if ref := models.StartingModel(cands, mCfg, "chat", customIDs); ref != "" {
			worldStarting = ref
			_ = s.store.SetWorldJSON("model_starting", worldStarting)
		}
	}
	if consoleStarting == "" {
		if ref := models.StartingModel(cands, mCfg, "console", customIDs); ref != "" {
			consoleStarting = ref
			_ = s.store.SetWorldJSON("model_starting_console", consoleStarting)
		}
	}
	_ = ctx
	return worldStarting, consoleStarting
}

// resolveCharacterModel mirrors `model(agentId)` + `ensureInOwnCatalog` in `models/register.ts:79-195`.
func (s *Server) resolveCharacterModel(ctx context.Context, agentID string) (provider, model string) {
	if s.store == nil {
		return "", ""
	}
	selStore := s.selectionStore()
	override := strings.TrimSpace(selStore.Overrides(agentID).Model)
	if override != "" {
		if p, m, ok := models.SplitModelRef(override); ok && s.isProviderConfigured(p) {
			s.ensureModelInOwnCatalog(ctx, agentID, override)
			return p, m
		}
	}

	worldStarting, consoleStarting := s.ensureStartingModels(ctx)
	isConsole := agentID != "" && agentID == s.loadWorldMeta().SystemAgent
	fallback := ""
	if isConsole && consoleStarting != "" {
		fallback = consoleStarting
	}
	if fallback == "" {
		fallback = strings.TrimSpace(selStore.Read("").Model)
	}
	if fallback == "" {
		fallback = worldStarting
	}
	if override != "" {
		if p, m, ok := models.SplitModelRef(fallback); ok && s.isProviderConfigured(p) {
			log.Printf("[kazusa] Character %q model override %q has no configured key; falling back to world model %q", agentID, override, fallback)
			s.ensureModelInOwnCatalog(ctx, agentID, fallback)
			return p, m
		}
		if p, m, ok := models.SplitModelRef(override); ok {
			return p, m
		}
		return "", override
	}
	if fallback == "" {
		return "", ""
	}
	if p, m, ok := models.SplitModelRef(fallback); ok {
		s.ensureModelInOwnCatalog(ctx, agentID, fallback)
		return p, m
	}
	return "", fallback
}

func (s *Server) ensureModelInOwnCatalog(ctx context.Context, agentID, modelRef string) {
	if agentID == "" || modelRef == "" {
		return
	}
	loader := func(lctx context.Context, _ string, refresh bool, provs []string) ([]models.CatalogEntry, error) {
		var entries []models.CatalogEntry
		if s.cfg.DefaultProv != "" && s.cfg.DefaultModel != "" {
			entries = append(entries, models.CatalogEntry{Provider: s.cfg.DefaultProv, ID: s.cfg.DefaultModel})
		}
		for id, spec := range providers.BuiltinCatalog {
			if spec.DefaultModel != "" {
				entries = append(entries, models.CatalogEntry{Provider: id, ID: spec.DefaultModel})
			}
		}
		var customProvs []providers.CustomProvider
		_ = s.store.GetWorldJSON("custom_providers", &customProvs)
		for _, cp := range customProvs {
			for _, m := range cp.Models {
				entries = append(entries, models.CatalogEntry{Provider: cp.ID, ID: m.ID})
			}
		}
		if refresh && len(provs) > 0 {
			client := &http.Client{Timeout: 2 * time.Second}
			for _, p := range provs {
				bURL, key, _ := s.loadLLMConfig(p)
				if bURL == "" {
					continue
				}
				rctx, cancel := context.WithTimeout(lctx, 2*time.Second)
				res := providers.LookUp(rctx, bURL, key, client)
				cancel()
				for _, m := range res.Models {
					entries = append(entries, models.CatalogEntry{Provider: p, ID: m.ID})
				}
			}
		}
		return entries, nil
	}
	_ = s.ownCatalogTracker().EnsureInOwnCatalog(ctx, agentID, modelRef, loader)
}
