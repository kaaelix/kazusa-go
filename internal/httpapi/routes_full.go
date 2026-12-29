package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/sentpictures"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

type modelSelection struct {
	Picture   string `json:"picture,omitempty"`
	Decision  string `json:"decision,omitempty"`
	Voice     string `json:"voice,omitempty"`
	Embedding string `json:"embedding,omitempty"`
}

func (s *Server) readModelSelection() modelSelection {
	var sel modelSelection
	_ = s.store.GetWorldJSON("model_selection", &sel)
	return sel
}

func (s *Server) writeModelSelection(sel modelSelection) error {
	return s.store.SetWorldJSON("model_selection", sel)
}

func (s *Server) registerFullRoutes(mux *http.ServeMux) {
	// 1. Sent pictures + picture model selection + live vision describer
	sentPicsDir := sentpictures.SentPicturesDir(s.cfg.DataDir)
	picOptions := func(_ bool) []models.PictureModel {
		var opts []models.PictureModel
		var custom []providers.CustomProvider
		_ = s.store.GetWorldJSON("custom_providers", &custom)
		seenRef := map[string]bool{}
		addOpt := func(o models.PictureModel) {
			if o.Ref == "" || seenRef[o.Ref] {
				return
			}
			seenRef[o.Ref] = true
			opts = append(opts, o)
		}
		for _, cp := range custom {
			_, _, _, hasKey := s.store.GetProviderKey(cp.ID)
			for _, m := range cp.Models {
				if m.Use == "chat" && m.Pictures {
					addOpt(models.PictureModel{
						Ref: cp.ID + "/" + m.ID, Provider: cp.ID, ID: m.ID, Name: m.Name, Available: hasKey,
					})
				}
			}
		}
		if spec, ok := providers.BuiltinCatalog[s.cfg.DefaultProv]; ok {
			_, _, _, hasKey := s.store.GetProviderKey(spec.ID)
			if !hasKey {
				hasKey = os.Getenv(strings.ToUpper(spec.ID)+"_API_KEY") != "" || s.cfg.DefaultKey != ""
			}
			mID := spec.DefaultModel
			if s.cfg.DefaultModel != "" {
				mID = s.cfg.DefaultModel
			}
			addOpt(models.PictureModel{
				Ref: spec.ID + "/" + mID, Provider: spec.ID, ID: mID,
				Name: mID, Available: hasKey,
			})
		} else if s.cfg.DefaultProv != "" && s.cfg.DefaultModel != "" {
			_, _, _, hasKey := s.store.GetProviderKey(s.cfg.DefaultProv)
			if !hasKey {
				hasKey = s.cfg.DefaultKey != ""
			}
			addOpt(models.PictureModel{
				Ref: s.cfg.DefaultProv + "/" + s.cfg.DefaultModel, Provider: s.cfg.DefaultProv, ID: s.cfg.DefaultModel,
				Name: s.cfg.DefaultModel, Available: hasKey,
			})
		}
		// Include all vision-capable built-in providers (matching sent-pictures/register.ts).
		for _, pid := range []string{"openai", "anthropic", "google", "openrouter", "openrp", "dashscope"} {
			if spec, ok := providers.BuiltinCatalog[pid]; ok {
				_, _, _, hasKey := s.store.GetProviderKey(pid)
				if !hasKey {
					hasKey = os.Getenv(strings.ToUpper(pid)+"_API_KEY") != "" || (pid == s.cfg.DefaultProv && s.cfg.DefaultKey != "")
				}
				addOpt(models.PictureModel{
					Ref: pid + "/" + spec.DefaultModel, Provider: pid, ID: spec.DefaultModel,
					Name: spec.DefaultModel, Available: hasKey,
				})
			}
		}
		return opts
	}
	worldModel := func() string {
		if m := s.cfg.DefaultModel; m != "" {
			if strings.Contains(m, "/") {
				return m
			}
			return s.cfg.DefaultProv + "/" + m
		}
		if spec, ok := providers.BuiltinCatalog[s.cfg.DefaultProv]; ok {
			return spec.ID + "/" + spec.DefaultModel
		}
		return ""
	}
	describer := sentpictures.NewDescriber(sentPicsDir, func() (sentpictures.VisionEndpoint, bool) {
		cur, _ := sentpictures.PictureModelFor(picOptions(false), s.readModelSelection().Picture, worldModel(), nil, nil)
		if cur == nil {
			return sentpictures.VisionEndpoint{}, false
		}
		key, baseURL, _, ok := s.store.GetProviderKey(cur.Provider)
		if !ok || key == "" {
			if cur.Provider == s.cfg.DefaultProv {
				key = s.cfg.DefaultKey
			} else {
				key = os.Getenv(strings.ToUpper(cur.Provider) + "_API_KEY")
			}
		}
		if baseURL == "" {
			if cur.Provider == s.cfg.DefaultProv && s.cfg.DefaultBaseURL != "" {
				baseURL = s.cfg.DefaultBaseURL
			} else if spec, ok := providers.BuiltinCatalog[cur.Provider]; ok {
				baseURL = spec.BaseURL
			}
		}
		if baseURL == "" || cur.ID == "" {
			return sentpictures.VisionEndpoint{}, false
		}
		return sentpictures.VisionEndpoint{BaseURL: baseURL, APIKey: key, Model: cur.ID}, true
	})
	s.picDescriber = describer
	sentpictures.RegisterHTTP(mux, sentpictures.HTTPDeps{
		Dir:        sentPicsDir,
		Options:    picOptions,
		GetPicked:  func() string { return s.readModelSelection().Picture },
		SetPicked: func(ref string) error {
			sel := s.readModelSelection()
			sel.Picture = ref
			return s.writeModelSelection(sel)
		},
		WorldModel: worldModel,
		Describer:  describer,
	})

	// 2. World/character stats catalog & values (`stats/http.ts`)
	statsPath := filepath.Join(s.cfg.DataDir, "shared", "stats.json")
	if s.wikiDir != "" {
		statsPath = filepath.Join(filepath.Dir(s.wikiDir), "stats.json")
	}
	catFile := stats.NewCatalogFile(statsPath, nil)
	stats.RegisterHTTP(mux, stats.HTTPDeps{
		Cast: func() []string {
			chars, err := s.store.ListCharacters()
			if err != nil {
				return nil
			}
			ids := make([]string, 0, len(chars))
			for _, c := range chars {
				ids = append(ids, c.ID)
			}
			return ids
		},
		Catalog: catFile.Read,
		Outfits: func(id string) []stats.ChoiceValue {
			ws := s.safeWorkspaceDir(id)
			if ws == "" {
				return nil
			}
			m := scene.ReadPortraits(ws)
			seen := map[string]bool{}
			for _, pf := range m.Portraits {
				if pf.Outfit != "" {
					seen[pf.Outfit] = true
				}
			}
			if len(seen) == 0 {
				return nil
			}
			names := make([]string, 0, len(seen))
			for k := range seen {
				names = append(names, k)
			}
			sort.Strings(names)
			out := make([]stats.ChoiceValue, 0, len(names))
			for _, k := range names {
				out = append(out, stats.ChoiceValue{Name: k})
			}
			return out
		},
		Records: func() map[string]stats.FullRecord {
			normalizeBy := func(by string) string {
				switch by {
				case "character", "reviewed", "user", "system":
					return by
				default:
					return "character"
				}
			}
			out := make(map[string]stats.FullRecord)
			for _, id := range s.store.ListAgentIDs("stats") {
				var rec stats.FullRecord
				if s.store.GetAgentJSON(id, "stats", &rec) {
					for k, e := range rec.Own {
						e.By = normalizeBy(e.By)
						rec.Own[k] = e
					}
					for tid, m := range rec.Toward {
						for k, e := range m {
							e.By = normalizeBy(e.By)
							m[k] = e
						}
						rec.Toward[tid] = m
					}
					out[id] = rec
				}
			}
			return out
		},
		SaveCatalog: func(catalog []stats.StatDef, base string) error {
			if !catFile.Readable() {
				return stats.ErrUnreadableCatalog
			}
			if base != "" && base != stats.CatalogRevision(catFile.Read()) {
				return stats.ErrStaleCatalog
			}
			if err := catFile.Write(catalog); err != nil {
				return err
			}
			s.world.Broadcast("stats", nil, map[string]any{"catalog": catalog})
			return nil
		},
		SetValue: func(subject, name, toward string, value any, by string) error {
			if name == "" {
				return fmt.Errorf("name is required")
			}
			if subject == "" {
				subject = stats.WorldKey
			}
			var rec stats.FullRecord
			s.store.GetAgentJSON(subject, "stats", &rec)
			_, _, simSec := s.world.State()
			var ep *stats.StatEntry
			if value != nil {
				e := stats.StatEntry{Value: value, At: int64(simSec * 1000), By: by}
				ep = &e
			}
			updated := stats.WithEntry(&rec, stats.StatTarget{Name: name, Toward: toward}, ep)
			if err := s.store.SetAgentJSON(subject, "stats", updated); err != nil {
				return err
			}
			s.world.Broadcast("stats", []string{subject}, map[string]any{"characterId": subject, "record": updated})
			return nil
		},
	})

	// 3. Providers catalog, keys, custom servers, pause switch
	provKeys := make([]string, 0, len(providers.BuiltinCatalog))
	for k := range providers.BuiltinCatalog {
		provKeys = append(provKeys, k)
	}
	sort.Strings(provKeys)
	entries := make([]providers.ProviderEntry, 0, len(provKeys))
	for _, id := range provKeys {
		spec := providers.BuiltinCatalog[id]
		entries = append(entries, providers.ProviderEntry{
			ID:      spec.ID,
			Label:   spec.Name,
			KeyName: strings.ToUpper(spec.ID) + "_API_KEY",
			EnvVars: []string{strings.ToUpper(spec.ID) + "_API_KEY"},
			Local:   spec.ID == "ollama",
			Address: spec.BaseURL,
		})
	}
	// Include speech providers (`elevenlabs`, `speech-cpp`) matching `providers/http.ts`.
	entries = append(entries,
		providers.ProviderEntry{
			ID:      "elevenlabs",
			Label:   "ElevenLabs",
			KeyName: "ELEVENLABS_API_KEY",
			EnvVars: []string{"ELEVENLABS_API_KEY"},
			Speech:  true,
			Address: "https://api.elevenlabs.io",
		},
		providers.ProviderEntry{
			ID:      "speech-cpp",
			Label:   "speech.cpp",
			KeyName: "SPEECH_CPP_API_KEY",
			EnvVars: []string{"SPEECH_CPP_API_KEY"},
			Local:   true,
			Speech:  true,
			Address: "http://127.0.0.1:8080",
		},
	)
	providers.RegisterHTTP(mux, providers.HTTPDeps{
		Entries: entries,
		Env: func() map[string]string {
			m := make(map[string]string)
			for _, e := range entries {
				for _, k := range e.EnvVars {
					if v := os.Getenv(k); v != "" {
						m[k] = v
					}
				}
			}
			return m
		},
		ReadKey: func(provider string) (string, bool) {
			k, _, _, ok := s.store.GetProviderKey(provider)
			return k, ok
		},
		SaveKey: func(provider, key string) error {
			// Preserve existing custom baseURL & model instead of wiping them on key update.
			_, prevURL, prevModel, _ := s.store.GetProviderKey(provider)
			return s.store.SaveProviderKey(provider, key, prevURL, prevModel)
		},
		RemoveKey: func(provider string) error {
			return s.store.DeleteProviderKey(provider)
		},
		ReadAddress: func(entry providers.ProviderEntry) string {
			var addrs map[string]string
			_ = s.store.GetWorldJSON("provider_addresses", &addrs)
			return addrs[entry.ID]
		},
		WriteAddress: func(entry providers.ProviderEntry, address string) error {
			var addrs map[string]string
			_ = s.store.GetWorldJSON("provider_addresses", &addrs)
			if addrs == nil {
				addrs = make(map[string]string)
			}
			if address == "" {
				delete(addrs, entry.ID)
			} else {
				addrs[entry.ID] = address
			}
			return s.store.SetWorldJSON("provider_addresses", addrs)
		},
		ListCustom: func() []providers.CustomProvider {
			var list []providers.CustomProvider
			_ = s.store.GetWorldJSON("custom_providers", &list)
			return list
		},
		SaveCustom: func(cp providers.CustomProvider, key string) error {
			var list []providers.CustomProvider
			_ = s.store.GetWorldJSON("custom_providers", &list)
			replaced := false
			for i := range list {
				if list[i].ID == cp.ID {
					list[i] = cp
					replaced = true
					break
				}
			}
			if !replaced {
				list = append(list, cp)
			}
			if err := s.store.SetWorldJSON("custom_providers", list); err != nil {
				return err
			}
			return s.store.SaveProviderKey(cp.ID, key, cp.Address, "")
		},
		GetPause: func() bool {
			var on bool
			if !s.store.GetWorldJSON("provider_pause_on_problem", &on) {
				return true
			}
			return on
		},
		SetPause: func(enabled bool) error {
			return s.store.SetWorldJSON("provider_pause_on_problem", enabled)
		},
		CheckKey: func(entry providers.ProviderEntry, key, address string) string {
			if entry.Speech {
				return ""
			}
			target := address
			if target == "" {
				target = entry.Address
			}
			if target == "" {
				return ""
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			res := providers.LookUp(ctx, target, key, nil)
			return res.Problem
		},
	})

	// 4. Scene portraits, backdrops & stickers (full manifest/outfits/patches/cut-stickers + immutable nosniff headers)
	backdropsDir := filepath.Join(s.cfg.DataDir, "shared", "backdrops")
	if s.wikiDir != "" {
		backdropsDir = scene.BackdropsBeside(s.wikiDir)
	}
	workspaceOf := func(agentID string) (string, bool) {
		if s.workspacesDir == "" || strings.Contains(agentID, "..") || strings.ContainsAny(agentID, "/\\") {
			return "", false
		}
		ws := filepath.Join(s.workspacesDir, agentID)
		fi, err := os.Stat(ws)
		if err != nil || !fi.IsDir() {
			return "", false
		}
		return ws, true
	}
	scene.RegisterHTTP(mux, scene.HTTPDeps{
		BackdropsDir: backdropsDir,
		WorkspaceOf:  workspaceOf,
	})
	stickers.RegisterHTTP(mux, workspaceOf)
	s.registerEditorRoutes(mux, backdropsDir, workspaceOf)

	// 5. Decision model selection (built-in JevRoutes + live FetchDecisionModels for keyed providers)
	decisions.RegisterHTTP(mux, decisions.HTTPDeps{
		Routes: func() []decisions.JevRoute {
			routes := append([]decisions.JevRoute(nil), decisions.JevRoutes...)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			for _, prov := range decisions.DecisionSources {
				key, baseURL, _, ok := s.store.GetProviderKey(prov)
				if !ok {
					key = os.Getenv(strings.ToUpper(prov) + "_API_KEY")
				}
				if key == "" || decisions.IsElsewhere(prov, baseURL) {
					continue
				}
				ep, ok := decisions.EndpointOf(prov, baseURL)
				if !ok {
					continue
				}
				for _, m := range decisions.FetchDecisionModels(ctx, prov, baseURL, key, nil) {
					routes = append(routes, decisions.JevRoute{
						Provider: prov, Model: m.ID, Name: m.Name,
						URL: ep.URL, Format: ep.Format, Own: ep.Own,
					})
				}
			}
			// Include custom providers' decision models (`decisions/jev.ts:86-97` customModels("decision"))
			// plus any custom Jev/decision models so they can be selected in Settings -> Models -> Decisions.
			var customProvs []providers.CustomProvider
			_ = s.store.GetWorldJSON("custom_providers", &customProvs)
			for _, cp := range customProvs {
				base := strings.TrimRight(strings.TrimSpace(cp.Address), "/")
				if base == "" {
					continue
				}
				for _, m := range cp.Models {
					isDec := m.Use == "decision" || strings.Contains(strings.ToLower(m.ID), "jev")
					if !isDec {
						continue
					}
					u := base
					if !strings.HasSuffix(u, "/systemone") {
						u = base + "/systemone"
					}
					name := m.Name
					if name == "" {
						name = m.ID
					}
					routes = append(routes, decisions.JevRoute{
						Provider: cp.ID, Model: m.ID, Name: name, URL: u, Own: base,
					})
				}
			}
			return routes
		},
		KeyConfigured: func(provider string) bool {
			if _, _, _, ok := s.store.GetProviderKey(provider); ok {
				return true
			}
			if provider == s.cfg.DefaultProv && s.cfg.DefaultBaseURL != "" {
				return true
			}
			var customProvs []providers.CustomProvider
			_ = s.store.GetWorldJSON("custom_providers", &customProvs)
			for _, cp := range customProvs {
				if cp.ID == provider && strings.TrimSpace(cp.Address) != "" {
					return true
				}
			}
			return os.Getenv(strings.ToUpper(provider)+"_API_KEY") != ""
		},
		GetPicked: func() string {
			return s.readModelSelection().Decision
		},
		SetPicked: func(ref string) error {
			sel := s.readModelSelection()
			sel.Decision = ref
			return s.writeModelSelection(sel)
		},
		Breaker:  decisionCB,
		Failures: decisionFailures,
	})

	// 5b. Real Embedding Models HTTP (`memory/embedding-models.ts`) backed by EmbeddingModelsService.
	s.embedSvc = memory.NewEmbeddingModelsService(memory.EmbeddingModelsDeps{
		ReadSelection: func() string { return s.readModelSelection().Embedding },
		UpdateSelection: func(ref string) error {
			sel := s.readModelSelection()
			sel.Embedding = ref
			return s.writeModelSelection(sel)
		},
		Configured: memory.EmbeddingChoice{
			Provider: "openai",
			Model:    "text-embedding-3-small",
			Name:     "text-embedding-3-small",
			BaseURL:  "https://api.openai.com/v1",
			Vectors:  "openai/text-embedding-3-small",
		},
		UseVectors: func(vectors string) {
			if mi := s.ensureFullMemoryIndex(); mi != nil && vectors != "" {
				mi.UseVectors(vectors)
			}
		},
		Progress: func() memory.EmbeddingProgress {
			if s.vecStore != nil {
				modelsList, _ := s.vecStore.Models()
				total := 0
				for _, m := range modelsList {
					total += m.Count
				}
				return memory.EmbeddingProgress{Embedded: total, Total: total}
			}
			return memory.EmbeddingProgress{}
		},
		KeyConfigured: func(provider string) bool {
			if k, _, _, ok := s.store.GetProviderKey(provider); ok && k != "" {
				return true
			}
			return os.Getenv(strings.ToUpper(provider)+"_API_KEY") != "" || (provider == s.cfg.DefaultProv && s.cfg.DefaultKey != "")
		},
		Custom: func() []memory.CustomEmbeddingModel {
			var list []providers.CustomProvider
			_ = s.store.GetWorldJSON("custom_providers", &list)
			var out []memory.CustomEmbeddingModel
			for _, cp := range list {
				for _, m := range cp.Models {
					if m.Use == "embedding" {
						out = append(out, memory.CustomEmbeddingModel{
							Provider: cp.ID, ID: m.ID, Name: m.Name, Address: cp.Address,
						})
					}
				}
			}
			return out
		},
	})
	s.embedSvc.RegisterHTTP(mux)

	// 6. Context engine settings (world + per-character overrides, live BrainSlots updates)
	slots := s.slots
	if slots == nil {
		slots = perception.NewBrainSlots(nil)
	}
	ceCfg := contextengine.DefaultConfig()
	baseSettings := contextengine.ContextSettings{
		MaxContextTokens:    ceCfg.MaxContextTokens,
		OnYourMindTokens:    1500,
		PeopleLimit:         24,
		PlacesLimit:         24,
		MaxConcurrentBrains: s.cfg.MaxConcurrent,
		AnswerPlayersFirst:  true,
	}
	contextengine.RegisterSettingsHTTP(mux, contextengine.NewSettingsStore(s.store), baseSettings, slots, func(id string) bool {
		chars, err := s.store.ListCharacters()
		if err != nil {
			return false
		}
		for _, c := range chars {
			if c.ID == id {
				return true
			}
		}
		return false
	})

	// 7. Voice profile & recording routes backed by workspaces/<id>/voice/
	voiceWS := func(id string) (string, bool) {
		if s.workspacesDir == "" || strings.Contains(id, "..") || strings.ContainsAny(id, "/\\") {
			return "", false
		}
		return filepath.Join(s.workspacesDir, id), true
	}
	mux.HandleFunc("GET /kazusa/voice/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws, ok := voiceWS(r.PathValue("id"))
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "workspace not configured"})
			return
		}
		vf, ver := voices.ReadVoiceProfile(ws)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"profile": vf, "recordingVersion": ver})
	})
	mux.HandleFunc("POST /kazusa/voice/{id}/style", func(w http.ResponseWriter, r *http.Request) {
		ws, ok := voiceWS(r.PathValue("id"))
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "workspace not configured"})
			return
		}
		var body struct {
			Style string `json:"style"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := voices.SaveVoiceStyle(ws, body.Style); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		vf, ver := voices.ReadVoiceProfile(ws)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"profile": vf, "recordingVersion": ver})
	})
	mux.HandleFunc("POST /kazusa/voice/{id}/pick", func(w http.ResponseWriter, r *http.Request) {
		ws, ok := voiceWS(r.PathValue("id"))
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "workspace not configured"})
			return
		}
		var body struct {
			Provider string                `json:"provider"`
			Voice    voices.CharacterVoice `json:"voice"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 32_000); err != nil || body.Provider == "" || body.Voice.ID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "provider and voice.id required"})
			return
		}
		if err := voices.PickVoice(ws, body.Provider, body.Voice); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		vf, ver := voices.ReadVoiceProfile(ws)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"profile": vf, "recordingVersion": ver})
	})
	mux.HandleFunc("POST /kazusa/voice/{id}/recording", func(w http.ResponseWriter, r *http.Request) {
		ws, ok := voiceWS(r.PathValue("id"))
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "workspace not configured"})
			return
		}
		data, err := httphelper.ReadBytes(r.Body, 16*1024*1024)
		if err != nil || !voices.IsWave(data) {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "expected valid WAV recording"})
			return
		}
		if err := voices.SaveRecording(ws, data, voices.RecordingMeta{Source: "recording"}); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		vf, ver := voices.ReadVoiceProfile(ws)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"profile": vf, "recordingVersion": ver, "seconds": voices.WaveSeconds(data)})
	})
	mux.HandleFunc("DELETE /kazusa/voice/{id}", func(w http.ResponseWriter, r *http.Request) {
		ws, ok := voiceWS(r.PathValue("id"))
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "workspace not configured"})
			return
		}
		kept := r.URL.Query().Get("provider")
		if err := voices.RemoveVoice(ws, kept, r.URL.Query().Get("clone") == "true"); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		vf, ver := voices.ReadVoiceProfile(ws)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"profile": vf, "recordingVersion": ver})
	})
}
