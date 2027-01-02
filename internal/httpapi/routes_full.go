package httpapi

import (
	"context"
	"encoding/json"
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
	// Unified onto `models` store (`models/selection.ts`), with legacy `model_selection` fallback.
	if s.store == nil {
		return modelSelection{}
	}
	cur := s.selectionStore().Read("")
	sel := modelSelection{
		Picture:   cur.Picture,
		Decision:  cur.Decision,
		Voice:     cur.Voice,
		Embedding: cur.Embedding,
	}
	var legacy modelSelection
	if s.store.GetWorldJSON("model_selection", &legacy) {
		if sel.Picture == "" {
			sel.Picture = legacy.Picture
		}
		if sel.Decision == "" {
			sel.Decision = legacy.Decision
		}
		if sel.Voice == "" {
			sel.Voice = legacy.Voice
		}
		if sel.Embedding == "" {
			sel.Embedding = legacy.Embedding
		}
	}
	return sel
}

func (s *Server) writeModelSelection(sel modelSelection) error {
	_, err := s.selectionStore().UpdateWithClearFields("", models.ModelSelection{
		Picture:   sel.Picture,
		Decision:  sel.Decision,
		Voice:     sel.Voice,
		Embedding: sel.Embedding,
	}, models.ClearFields{
		Picture:   sel.Picture == "",
		Decision:  sel.Decision == "",
		Voice:     sel.Voice == "",
		Embedding: sel.Embedding == "",
	})
	// Keep legacy key clear so subsequent reads never resurrect cleared fields.
	_ = s.store.SetWorldJSON("model_selection", sel)
	return err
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
	var picOptMu sync.Mutex
	var picOptCached []models.PictureModel
	var picOptAt time.Time
	picOptions := func(fresh bool) []models.PictureModel {
		picOptMu.Lock()
		if !fresh && len(picOptCached) > 0 && time.Since(picOptAt) < 60*time.Second {
			cp := append([]models.PictureModel(nil), picOptCached...)
			picOptMu.Unlock()
			return cp
		}
		picOptMu.Unlock()
		opts := make([]models.PictureModel, 0)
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
				hasKey = os.Getenv(strings.ToUpper(spec.ID)+"_API_KEY") != "" ||
					(spec.ID == "google" && os.Getenv("GEMINI_API_KEY") != "") ||
					(spec.ID == "qwen" && (os.Getenv("MODELSTUDIO_API_KEY") != "" || os.Getenv("DASHSCOPE_API_KEY") != "")) ||
					s.cfg.DefaultKey != ""
			}
			if hasKey {
				mID := spec.DefaultModel
				if s.cfg.DefaultModel != "" {
					mID = s.cfg.DefaultModel
				}
				addOpt(models.PictureModel{
					Ref: spec.ID + "/" + mID, Provider: spec.ID, ID: mID,
					Name: mID, Available: true,
				})
			}
		} else if s.cfg.DefaultProv != "" && s.cfg.DefaultModel != "" {
			_, _, _, hasKey := s.store.GetProviderKey(s.cfg.DefaultProv)
			if !hasKey {
				hasKey = s.cfg.DefaultKey != ""
			}
			if hasKey {
				addOpt(models.PictureModel{
					Ref: s.cfg.DefaultProv + "/" + s.cfg.DefaultModel, Provider: s.cfg.DefaultProv, ID: s.cfg.DefaultModel,
					Name: s.cfg.DefaultModel, Available: true,
				})
			}
		}
		fetchLiveVisionModels := func(pid, baseURL, apiKey string) []models.PictureModel {
			if strings.TrimSpace(baseURL) == "" {
				return nil
			}
			client := &http.Client{Timeout: 4 * time.Second}
			req, err := http.NewRequest(http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
			if err != nil {
				return nil
			}
			if apiKey != "" {
				switch {
				case pid == "anthropic":
					req.Header.Set("x-api-key", apiKey)
					req.Header.Set("anthropic-version", "2023-06-01")
				case pid == "google" && strings.Contains(baseURL, "generativelanguage.googleapis.com"):
					req.Header.Set("x-goog-api-key", apiKey)
				default:
					req.Header.Set("Authorization", "Bearer "+apiKey)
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
			listed, ok := providers.ListedModels(body)
			if !ok {
				return nil
			}
			var found []models.PictureModel
			for _, m := range listed {
				if m.Use == "chat" && m.Pictures {
					found = append(found, models.PictureModel{
						Ref: pid + "/" + m.ID, Provider: pid, ID: m.ID, Name: m.Name, Available: true,
					})
				}
			}
			return found
		}
		// Include configured vision-capable built-in providers (`sent-pictures/register.ts` + `models/http.ts:188-200`).
		for _, pid := range []string{"openai", "anthropic", "google", "openrouter", "openrp", "qwen", "dashscope"} {
			if spec, ok := providers.BuiltinCatalog[pid]; ok {
				key, baseURL, _, hasKey := s.store.GetProviderKey(pid)
				if !hasKey {
					switch {
					case os.Getenv(strings.ToUpper(pid)+"_API_KEY") != "":
						key, hasKey = os.Getenv(strings.ToUpper(pid)+"_API_KEY"), true
					case pid == "google" && os.Getenv("GEMINI_API_KEY") != "":
						key, hasKey = os.Getenv("GEMINI_API_KEY"), true
					case (pid == "qwen" || pid == "dashscope") && os.Getenv("QWEN_API_KEY") != "":
						key, hasKey = os.Getenv("QWEN_API_KEY"), true
					case (pid == "qwen" || pid == "dashscope") && os.Getenv("MODELSTUDIO_API_KEY") != "":
						key, hasKey = os.Getenv("MODELSTUDIO_API_KEY"), true
					case (pid == "qwen" || pid == "dashscope") && os.Getenv("DASHSCOPE_API_KEY") != "":
						key, hasKey = os.Getenv("DASHSCOPE_API_KEY"), true
					case pid == s.cfg.DefaultProv && s.cfg.DefaultKey != "":
						key, hasKey = s.cfg.DefaultKey, true
					}
				}
				if !hasKey {
					continue
				}
				if baseURL == "" {
					baseURL = spec.BaseURL
				}
				if live := fetchLiveVisionModels(pid, baseURL, key); len(live) > 0 {
					for _, lm := range live {
						addOpt(lm)
					}
					continue
				}
				addOpt(models.PictureModel{
					Ref: pid + "/" + spec.DefaultModel, Provider: pid, ID: spec.DefaultModel,
					Name: spec.DefaultModel, Available: true,
				})
			}
		}
		picOptMu.Lock()
		picOptCached = append([]models.PictureModel(nil), opts...)
		picOptAt = time.Now()
		picOptMu.Unlock()
		return opts
	}
	worldModel := func() string {
		if picked := strings.TrimSpace(s.selectionStore().Read("").Model); picked != "" {
			return picked
		}
		var worldStarting string
		if s.store != nil && s.store.GetWorldJSON("model_starting", &worldStarting) && worldStarting != "" {
			return worldStarting
		}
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
	describer.PromptLoader = func() (string, string) {
		st := s.skillTextLoader("")
		if st.CandidateRoots == nil {
			return "", ""
		}
		p, _, _ := st.Maybe("picture-description#prompt", nil)
		cp, _, _ := st.Maybe("picture-description#caption", nil)
		return p, cp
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
	catFile := s.sharedStatsCatalog()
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
					if rec.Own == nil {
						rec.Own = map[string]stats.StatEntry{}
					}
					if rec.Toward == nil {
						rec.Toward = map[string]map[string]stats.StatEntry{}
					}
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
			s.statsCatMu.Lock()
			defer s.statsCatMu.Unlock()
			if !catFile.Readable() {
				return stats.ErrUnreadableCatalog
			}
			if base != stats.CatalogRevision(catFile.Read()) {
				return stats.ErrStaleCatalog
			}
			if err := catFile.Write(catalog); err != nil {
				return err
			}
			s.world.Broadcast("stats", nil, map[string]any{"catalog": true})
			return nil
		},
		SetValue: func(subject, name, toward string, value any, by string) error {
			return s.setStatValue(subject, name, toward, value, by)
		},
	})

	// 3. Providers catalog, keys, custom servers, pause switch (matches packages/client/src/index.ts:1117-1262).
	entries := []providers.ProviderEntry{
		{ID: "anthropic", Label: "Anthropic", KeysURL: "https://console.anthropic.com/settings/keys", KeyName: "ANTHROPIC_API_KEY", EnvVars: []string{"ANTHROPIC_API_KEY"}},
		{ID: "byteplus", Label: "BytePlus", KeyName: "BYTEPLUS_API_KEY", EnvVars: []string{"BYTEPLUS_API_KEY"}},
		{ID: "cerebras", Label: "Cerebras", KeysURL: "https://cloud.cerebras.ai", KeyName: "CEREBRAS_API_KEY", EnvVars: []string{"CEREBRAS_API_KEY"}},
		{ID: "chutes", Label: "Chutes", KeysURL: "https://chutes.ai/app/settings/api-keys", KeyName: "CHUTES_API_KEY", EnvVars: []string{"CHUTES_API_KEY"}},
		{ID: "deepinfra", Label: "DeepInfra", KeysURL: "https://deepinfra.com/dash/api_keys", KeyName: "DEEPINFRA_API_KEY", EnvVars: []string{"DEEPINFRA_API_KEY"}},
		{ID: "deepseek", Label: "DeepSeek", KeysURL: "https://platform.deepseek.com/api_keys", KeyName: "DEEPSEEK_API_KEY", EnvVars: []string{"DEEPSEEK_API_KEY"}},
		{ID: "elevenlabs", Label: "ElevenLabs", KeysURL: "https://elevenlabs.io/app/settings/api-keys", KeyName: "ELEVENLABS_API_KEY", EnvVars: []string{"ELEVENLABS_API_KEY", "XI_API_KEY"}, Speech: true},
		{ID: "fireworks", Label: "Fireworks", KeysURL: "https://fireworks.ai/account/api-keys", KeyName: "FIREWORKS_API_KEY", EnvVars: []string{"FIREWORKS_API_KEY"}},
		{ID: "google", Label: "Google Gemini", KeysURL: "https://aistudio.google.com/apikey", KeyName: "GEMINI_API_KEY", EnvVars: []string{"GEMINI_API_KEY", "GOOGLE_API_KEY"}},
		{ID: "groq", Label: "Groq", KeysURL: "https://console.groq.com/keys", KeyName: "GROQ_API_KEY", EnvVars: []string{"GROQ_API_KEY"}},
		{ID: "huggingface", Label: "Hugging Face", KeysURL: "https://huggingface.co/settings/tokens", KeyName: "HF_TOKEN", EnvVars: []string{"HUGGINGFACE_HUB_TOKEN", "HF_TOKEN"}},
		{ID: "litellm", Label: "LiteLLM", KeyName: "LITELLM_API_KEY", EnvVars: []string{"LITELLM_API_KEY"}, Address: "http://localhost:4000"},
		{ID: "lmstudio", Label: "LM Studio", KeysURL: "https://lmstudio.ai/download", KeyName: "LM_API_TOKEN", EnvVars: []string{"LM_API_TOKEN"}, Local: true, Address: "http://localhost:1234"},
		{ID: "mistral", Label: "Mistral AI", KeysURL: "https://console.mistral.ai/api-keys", KeyName: "MISTRAL_API_KEY", EnvVars: []string{"MISTRAL_API_KEY"}},
		{ID: "moonshot", Label: "Moonshot AI", KeysURL: "https://platform.kimi.ai", KeyName: "MOONSHOT_API_KEY", EnvVars: []string{"MOONSHOT_API_KEY", "KIMI_API_KEY"}},
		{ID: "novita", Label: "Novita AI", KeysURL: "https://novita.ai/settings/key-management", KeyName: "NOVITA_API_KEY", EnvVars: []string{"NOVITA_API_KEY"}},
		{ID: "nvidia", Label: "NVIDIA", KeysURL: "https://build.nvidia.com/settings/api-keys", KeyName: "NVIDIA_API_KEY", EnvVars: []string{"NVIDIA_API_KEY"}},
		{ID: "ollama", Label: "Ollama", KeysURL: "https://ollama.com/download", KeyName: "OLLAMA_API_KEY", EnvVars: []string{"OLLAMA_API_KEY"}, Local: true, Address: "http://127.0.0.1:11434"},
		{ID: "ollama-cloud", Label: "Ollama Cloud", Plugin: "ollama", KeysURL: "https://ollama.com/settings/keys", KeyName: "OLLAMA_API_KEY", EnvVars: []string{"OLLAMA_API_KEY"}},
		{ID: "openai", Label: "OpenAI", KeysURL: "https://platform.openai.com/api-keys", KeyName: "OPENAI_API_KEY", EnvVars: []string{"OPENAI_API_KEY"}},
		{ID: "opencode-go", Label: "OpenCode", KeyName: "OPENCODE_API_KEY", EnvVars: []string{"OPENCODE_API_KEY", "OPENCODE_ZEN_API_KEY"}},
		{ID: "openrouter", Label: "OpenRouter", KeysURL: "https://openrouter.ai/keys", KeyName: "OPENROUTER_API_KEY", EnvVars: []string{"OPENROUTER_API_KEY"}},
		{ID: "openrp", Label: "OpenRP", KeysURL: "https://openrp.ai/settings/api-keys", KeyName: "OPENRP_API_KEY", EnvVars: []string{"OPENRP_API_KEY"}},
		{ID: "qwen", Label: "Qwen Cloud", KeysURL: "https://home.qwencloud.com/api-keys", KeyName: "QWEN_API_KEY", EnvVars: []string{"QWEN_API_KEY", "MODELSTUDIO_API_KEY", "DASHSCOPE_API_KEY"}},
		{ID: "speechcpp", Label: "speech.cpp", Plugin: "kazusa", KeyName: "SPEECHCPP_API_KEY", Local: true, Address: "http://127.0.0.1:8080", Speech: true},
		{ID: "synthetic", Label: "Synthetic", KeyName: "SYNTHETIC_API_KEY", EnvVars: []string{"SYNTHETIC_API_KEY"}},
		{ID: "together", Label: "Together AI", KeysURL: "https://api.together.ai/settings/api-keys", KeyName: "TOGETHER_API_KEY", EnvVars: []string{"TOGETHER_API_KEY"}},
		{ID: "typesafe", Label: "TypeSafe", Plugin: "kazusa", KeyName: "TYPESAFE_API_KEY"},
		{ID: "venice", Label: "Venice AI", KeysURL: "https://venice.ai/settings/api", KeyName: "VENICE_API_KEY", EnvVars: []string{"VENICE_API_KEY"}},
		{ID: "volcengine", Label: "Volcano Engine", KeyName: "VOLCANO_ENGINE_API_KEY", EnvVars: []string{"VOLCANO_ENGINE_API_KEY"}},
		{ID: "xai", Label: "xAI", KeysURL: "https://console.x.ai", KeyName: "XAI_API_KEY", EnvVars: []string{"XAI_API_KEY"}},
		{ID: "zai", Label: "Z.AI", KeysURL: "https://z.ai/manage-apikey/apikey-list", KeyName: "ZAI_API_KEY", EnvVars: []string{"ZAI_API_KEY", "Z_AI_API_KEY"}},
	}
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
			err := s.store.SetWorldJSON("provider_addresses", addrs)
			if err == nil {
				s.invalidateStartingModels()
			}
			return err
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
			if entry.Speech || entry.ID == "typesafe" {
				return ""
			}
			if entry.ID == "anthropic" {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.anthropic.com/v1/models", nil)
				if err != nil {
					return ""
				}
				req.Header.Set("x-api-key", key)
				req.Header.Set("anthropic-version", "2023-06-01")
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					return "Couldn't reach Anthropic. Try again later."
				}
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
					return "Anthropic rejected this key."
				}
				if resp.StatusCode >= 500 {
					return fmt.Sprintf("Anthropic answered with an error (%d).", resp.StatusCode)
				}
				return ""
			}
			target := address
			if target == "" {
				target = entry.Address
			}
			if target == "" {
				if spec, ok := providers.BuiltinCatalog[entry.ID]; ok {
					target = spec.BaseURL
				}
			}
			if target == "" {
				return ""
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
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
		if agentID == "" || s.workspacesDir == "" || strings.Contains(agentID, "..") || strings.ContainsAny(agentID, "/\\") {
			return "", false
		}
		if s.store != nil {
			if _, ok := s.store.GetCharacter(agentID); !ok {
				return "", false
			}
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
	listDecisionRoutes := func(withPick bool) []decisions.JevRoute {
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
		// Match `routesWithPick` (`decisions/jev.ts:114-126`): preserve picked catalog model for GET display only,
		// NOT for POST /select validation (`decisions/http.ts:95,128`).
		if withPick {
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
		}
		return routes
	}
	decisions.RegisterHTTP(mux, decisions.HTTPDeps{
		Routes:           func() []decisions.JevRoute { return listDecisionRoutes(true) },
		SelectableRoutes: func() []decisions.JevRoute { return listDecisionRoutes(false) },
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
		IsCustomProvider: func(provider string) bool {
			var cps []providers.CustomProvider
			_ = s.store.GetWorldJSON("custom_providers", &cps)
			for _, cp := range cps {
				if cp.ID == provider {
					return true
				}
			}
			return false
		},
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
		if id == "" || s.workspacesDir == "" || strings.Contains(id, "..") || strings.ContainsAny(id, "/\\") {
			return "", false
		}
		if s.store != nil {
			if _, ok := s.store.GetCharacter(id); !ok {
				return "", false
			}
		}
		ws := filepath.Join(s.workspacesDir, id)
		fi, err := os.Stat(ws)
		if err != nil || !fi.IsDir() {
			return "", false
		}
		return ws, true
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
