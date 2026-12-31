package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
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
	sentPicsDir := filepath.Join(s.cfg.DataDir, ".state", "kazusa", "sent-pictures")
	if legacyDir := sentpictures.SentPicturesDir(s.cfg.DataDir); legacyDir != sentPicsDir {
		if _, err := os.Stat(sentPicsDir); os.IsNotExist(err) {
			if _, lerr := os.Stat(legacyDir); lerr == nil {
				_ = os.MkdirAll(filepath.Dir(sentPicsDir), 0o755)
				_ = os.Rename(legacyDir, sentPicsDir)
			}
		}
	}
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
	picModelsCfg := s.pluginModelsConfig()
	describer := sentpictures.NewDescriber(sentPicsDir, func() (sentpictures.VisionEndpoint, bool) {
		cur, _ := sentpictures.PictureModelFor(picOptions(false), s.readModelSelection().Picture, worldModel(), picModelsCfg.Picture, picModelsCfg.Providers)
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
	if st := s.skillTextLoader(""); st.CandidateRoots != nil {
		if p, ok, _ := st.Maybe("picture-description#prompt", nil); ok && strings.TrimSpace(p) != "" {
			describer.Prompt = p
		}
		if cp, ok, _ := st.Maybe("picture-description#caption", nil); ok && strings.TrimSpace(cp) != "" {
			describer.CaptionPrompt = cp
		}
	}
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
		Wanted:     picModelsCfg.Picture,
		Providers:  picModelsCfg.Providers,
		Describer:  describer,
	})

	// 2. World/character stats catalog & values (`stats/http.ts`)
	statsPath := core.SharedDir(s.cfg.DataDir, "stats.json")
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
			declared := stickers.DeclaredOutfits(ws)
			if len(declared) > 0 {
				names := make([]string, 0, len(declared))
				for k := range declared {
					names = append(names, k)
				}
				sort.Strings(names)
				out := make([]stats.ChoiceValue, 0, len(names))
				for _, k := range names {
					out = append(out, stats.ChoiceValue{Name: k, Description: declared[k]})
				}
				return out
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
			s.world.Broadcast("stats", nil, map[string]any{"catalog": true})
			return nil
		},
		SetValue: func(subject, name, toward string, value any, by string) error {
			if name == "" {
				return fmt.Errorf("name is required")
			}
			isWorld := subject == "" || subject == stats.WorldKey
			if subject == "" {
				subject = stats.WorldKey
			}
			// Validate stat name, scope (`on`), `toward`, and clamp/check `value` against catalog (`stats/register.ts:207-265`).
			cat := s.statsCatalogFor(subject)
			if isWorld {
				cat = catFile.Read()
			}
			if len(cat) > 0 {
				var def *stats.StatDef
				for i := range cat {
					if cat[i].Name == name {
						def = &cat[i]
						break
					}
				}
				if def == nil {
					return fmt.Errorf("Unknown state: %s", name)
				}
				if def.On == "world" && !isWorld {
					return fmt.Errorf("%s is a world state.", name)
				}
				if def.On == "character" && isWorld {
					return fmt.Errorf("%s needs a characterId.", name)
				}
				if def.On == "pair" && (isWorld || strings.TrimSpace(toward) == "") {
					return fmt.Errorf("%s needs both characterId and toward.", name)
				}
				if def.On == "pair" && strings.TrimSpace(toward) == subject {
					return fmt.Errorf("%s cannot point toward %s itself.", name, subject)
				}
				if def.On != "pair" && strings.TrimSpace(toward) != "" {
					return fmt.Errorf("%s is not a pair state.", name)
				}
				if value != nil {
					switch def.Kind {
					case "number":
						num, ok := value.(float64)
						if !ok {
							return fmt.Errorf("%s expects a number between %g and %g.", name, def.Min, def.Max)
						}
						if num < def.Min || num > def.Max {
							return fmt.Errorf("%s must be between %g and %g.", name, def.Min, def.Max)
						}
					case "choice":
						if sv, ok := value.(string); ok && len(def.Values) > 0 {
							found := false
							for _, cv := range def.Values {
								if cv.Name == sv {
									found = true
									break
								}
							}
							if !found {
								return fmt.Errorf("Invalid value %q for %s.", sv, name)
							}
						}
					}
				}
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
			payload := map[string]any{"record": updated}
			if !isWorld {
				payload["characterId"] = subject
			}
			s.world.Broadcast("stats", []string{subject}, payload)
			return nil
		},
	})

	// 3. Providers catalog, keys, custom servers, pause switch
	provKeys := make([]string, 0, len(providers.BuiltinCatalog))
	for k := range providers.BuiltinCatalog {
		provKeys = append(provKeys, k)
	}
	sort.Strings(provKeys)
	keysURLByProvider := map[string]string{
		"openrouter": "https://openrouter.ai/keys",
		"openai":     "https://platform.openai.com/api-keys",
		"anthropic":  "https://console.anthropic.com/settings/keys",
		"google":     "https://aistudio.google.com/apikey",
		"xai":        "https://console.x.ai/",
		"deepseek":   "https://platform.deepseek.com/api_keys",
		"groq":       "https://console.groq.com/keys",
		"mistral":    "https://console.mistral.ai/api-keys",
		"elevenlabs": "https://elevenlabs.io/app/settings/api-keys",
		"openrp":     "https://openrp.ai/settings/keys",
	}
	entries := make([]providers.ProviderEntry, 0, len(provKeys))
	for _, id := range provKeys {
		spec := providers.BuiltinCatalog[id]
		entries = append(entries, providers.ProviderEntry{
			ID:      spec.ID,
			Label:   spec.Name,
			KeyName: strings.ToUpper(spec.ID) + "_API_KEY",
			EnvVars: []string{strings.ToUpper(spec.ID) + "_API_KEY"},
			KeysURL: keysURLByProvider[spec.ID],
			Local:   spec.ID == "ollama" || spec.ID == "lmstudio",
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
			ID:      "speechcpp",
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
			err := s.store.SaveProviderKey(provider, key, prevURL, prevModel)
			if err == nil {
				s.providerPause().ClearProvider(provider)
				s.invalidateStartingModels()
			}
			return err
		},
		RemoveKey: func(provider string) error {
			err := s.store.DeleteProviderKey(provider)
			if err == nil {
				s.invalidateStartingModels()
			}
			return err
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
			err := s.store.SaveProviderKey(cp.ID, key, cp.Address, "")
			if err == nil {
				s.invalidateStartingModels()
			}
			return err
		},
		DeleteCustom: func(id string) error {
			var list []providers.CustomProvider
			_ = s.store.GetWorldJSON("custom_providers", &list)
			kept := make([]providers.CustomProvider, 0, len(list))
			for _, cp := range list {
				if cp.ID != id {
					kept = append(kept, cp)
				}
			}
			err := s.store.SetWorldJSON("custom_providers", kept)
			if err == nil {
				s.invalidateStartingModels()
			}
			return err
		},
		Picked: func() map[string]bool {
			out := make(map[string]bool)
			for _, p := range s.selectionStore().PickedProviders() {
				out[p] = true
			}
			return out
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
			if entry.ID == "speechcpp" {
				target := address
				if target == "" {
					target = entry.Address
				}
				if target == "" {
					return ""
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return voices.SpeechCppProblem(ctx, target, key, nil)
			}
			// Non-OpenAI / decision-only / speech providers cannot be checked via OpenAI GET /models.
			if entry.Speech || entry.ID == "typesafe" || entry.ID == "anthropic" || entry.ID == "google" {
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
			if res.Problem != "" {
				ownRoot, _ := decisions.OwnRoot(entry.ID, target)
				if decisions.DecidesAt(ctx, entry.ID, ownRoot, key, nil) {
					return ""
				}
			}
			return res.Problem
		},
		OnSaved: func(provider string) {
			if s.clk != nil {
				s.clk.ClearHold()
			}
			decisionCB.Success()
			_ = provider
		},
	})

	// 4. Scene portraits, backdrops & stickers (full manifest/outfits/patches/cut-stickers + immutable nosniff headers)
	backdropsDir := core.SharedDir(s.cfg.DataDir, "backdrops")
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

	// Broadcast live `status` SSE whenever decision failures appear or clear (`decisions/failures.ts`).
	decisionFailures.OnChange(func(agentID string) {
		if s.world != nil && agentID != "" {
			s.world.Broadcast("status", []string{agentID}, map[string]any{"id": agentID})
		}
	})

	// 5. Decision model selection (built-in JevRoutes + concurrent live FetchDecisionModels + decisions.OwnRoot + routesWithPick)
	localOwnRoot := func(prov, raw string) string {
		if r, ok := decisions.OwnRoot(prov, raw); ok {
			return r
		}
		r := strings.TrimRight(strings.TrimSpace(raw), "/")
		if r == "" {
			if spec, ok := providers.BuiltinCatalog[prov]; ok {
				r = strings.TrimRight(strings.TrimSpace(spec.BaseURL), "/")
			}
		}
		if strings.HasSuffix(strings.ToLower(r), "/v1") {
			r = r[:len(r)-3]
		}
		return r
	}
	decisions.RegisterHTTP(mux, decisions.HTTPDeps{
		Routes: func() []decisions.JevRoute {
			routes := append([]decisions.JevRoute(nil), decisions.JevRoutes...)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			perSource := make([][]decisions.JevRoute, len(decisions.DecisionSources))
			var wg sync.WaitGroup
			for i, prov := range decisions.DecisionSources {
				spec := decisions.Sources[prov]
				key, baseURL, _, ok := s.store.GetProviderKey(prov)
				if !ok {
					key = os.Getenv(strings.ToUpper(prov) + "_API_KEY")
				}
				isLocal := spec.API == ""
				if isLocal {
					if baseURL == "" {
						var addrs map[string]string
						if s.store.GetWorldJSON("provider_addresses", &addrs) {
							baseURL = addrs[prov]
						}
					}
					if key == "" && baseURL == "" {
						continue
					}
				} else if key == "" || decisions.IsElsewhere(prov, baseURL) {
					continue
				}
				root := baseURL
				if isLocal {
					root = localOwnRoot(prov, baseURL)
				}
				ep, ok := decisions.EndpointOf(prov, root)
				if !ok {
					continue
				}
				wg.Add(1)
				go func(idx int, p, rRoot, k string, endpoint decisions.Endpoint) {
					defer wg.Done()
					var found []decisions.JevRoute
					for _, m := range decisions.FetchDecisionModels(ctx, p, rRoot, k, nil) {
						// Filter duplicate OpenRouter `~typesafe/jev-latest` (already in JevRoutes as `openrouter/jev-latest`).
						if p == "openrouter" && (strings.EqualFold(m.ID, "~typesafe/jev-latest") || strings.EqualFold(m.ID, "typesafe/jev-latest")) {
							continue
						}
						found = append(found, decisions.JevRoute{
							Provider: p, Model: m.ID, Name: m.Name,
							URL: endpoint.URL, Format: endpoint.Format, Own: endpoint.Own,
						})
					}
					perSource[idx] = found
				}(i, prov, root, key, ep)
			}
			wg.Wait()
			for _, batch := range perSource {
				routes = append(routes, batch...)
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
			// Match `routesWithPick` (`decisions/jev.ts:114-126`): preserve picked catalog model even if live listing fails.
			if picked := strings.TrimSpace(s.readModelSelection().Decision); picked != "" && picked != decisions.ModelOff {
				exists := false
				for _, r := range routes {
					if r.Ref() == picked {
						exists = true
						break
					}
				}
				if !exists {
					if p, id, ok := strings.Cut(picked, "/"); ok && p != "" && id != "" {
						_, bURL, _, _ := s.store.GetProviderKey(p)
						if !decisions.IsElsewhere(p, bURL) {
							if ep, eok := decisions.EndpointOf(p, localOwnRoot(p, bURL)); eok {
								shortName := id
								if idx := strings.LastIndexByte(id, '/'); idx >= 0 {
									shortName = id[idx+1:]
								}
								routes = append(routes, decisions.JevRoute{
									Provider: p, Model: id, Name: shortName,
									URL: ep.URL, Format: ep.Format, Own: ep.Own,
								})
							}
						}
					}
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
			var addrs map[string]string
			_ = s.store.GetWorldJSON("provider_addresses", &addrs)
			if strings.TrimSpace(addrs[provider]) != "" {
				return true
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
		Wanted:   s.pluginModelsConfig().Decision,
		Providers: s.pluginModelsConfig().Providers,
		Breaker:  decisionCB,
		Failures: decisionFailures,
	})

	// 5b. Real Embedding Models HTTP (`memory/embedding-models.ts`) backed by EmbeddingModelsService.
	customEmbProvs := map[string]bool{}
	{
		var cps []providers.CustomProvider
		_ = s.store.GetWorldJSON("custom_providers", &cps)
		for _, cp := range cps {
			customEmbProvs[cp.ID] = true
		}
	}
	defModelsCfg := s.pluginModelsConfig()
	memCfg := s.pluginMemoryConfig()
	embSvc := memory.NewEmbeddingModelsService(memory.EmbeddingModelsDeps{
		ReadSelection: func() string { return s.readModelSelection().Embedding },
		UpdateSelection: func(ref string) error {
			sel := s.readModelSelection()
			sel.Embedding = ref
			return s.writeModelSelection(sel)
		},
		Configured:      memory.ConfiguredChoice(memCfg.Embedding),
		PreferredModels: defModelsCfg.Embedding,
		PreferredProvs:  defModelsCfg.Providers,
		CustomProviders: customEmbProvs,
		UseVectors: func(vectors string) {
			if mi := s.ensureFullMemoryIndex(); mi != nil {
				mi.UseVectors(vectors)
			}
		},
		FillIn: func() {
			go s.embedPendingMemoriesAsync()
		},
		Progress: func() memory.EmbeddingProgress {
			if mi := s.ensureFullMemoryIndex(); mi != nil {
				return mi.EmbeddingProgress()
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
					if m.Use == "memory" || m.Use == "embedding" {
						out = append(out, memory.CustomEmbeddingModel{
							Provider: cp.ID, ID: m.ID, Name: m.Name, Address: cp.Address,
						})
					}
				}
			}
			return out
		},
	})
	s.fullMemMu.Lock()
	s.embedSvc = embSvc
	s.fullMemMu.Unlock()
	embSvc.RegisterHTTP(mux)

	// 6. Context engine settings (world + per-character overrides, live BrainSlots updates)
	slots := s.slots
	if slots == nil {
		slots = perception.NewBrainSlots(nil)
	}
	baseSettings := s.contextBaseSettings()
	contextengine.RegisterSettingsHTTPWithModels(mux, s.contextSettingsStore(), baseSettings, slots, func(id string) bool {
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
	}, func(agentID string) int {
		eff := s.selectionStore().Read(agentID)
		if prov, mdl, ok := models.SplitModelRef(eff.Model); ok {
			var customProvs []providers.CustomProvider
			_ = s.store.GetWorldJSON("custom_providers", &customProvs)
			for _, cp := range customProvs {
				if cp.ID == prov {
					for _, cm := range cp.Models {
						if cm.ID == mdl && cm.ContextWindow > 0 {
							return cm.ContextWindow
						}
					}
				}
			}
		}
		return baseSettings.MaxContextTokens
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
