package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/editor"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/machine"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/milestones"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/sentpictures"
	"github.com/f1yingbanana/kazusa-go/internal/usage"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

// registerParityRoutes mounts the remaining KAZUSA_ROUTES endpoints so all 102 routes
// are live under /kazusa/* matching @kazusa/client Zod wire shapes.
func (s *Server) registerParityRoutes(mux *http.ServeMux) {
	ms := milestones.NewManager(s.store)
	modelSel := models.NewSelectionStore(s.store)
	machWatch := machine.NewMachineWatch()
	machWatch.Add(time.Now().UnixMilli(), machine.ReadMachine(s.cfg.DataDir, ""))

	worldPicDir := filepath.Join(s.cfg.DataDir, "shared", "pictures")
	workspaceOf := func(id string) (string, bool) {
		if s.workspacesDir == "" || id == "" || strings.Contains(id, "..") || strings.ContainsAny(id, "/\\") {
			return "", false
		}
		ws := filepath.Join(s.workspacesDir, id)
		fi, err := os.Stat(ws)
		if err != nil || !fi.IsDir() {
			return "", false
		}
		return ws, true
	}

	// ---- milestones & machine ----
	mux.HandleFunc("GET /kazusa/milestones", func(w http.ResponseWriter, _ *http.Request) {
		raw := ms.Read()
		out := map[string]any{
			"welcome":           nil,
			"firstPlay":         nil,
			"firstTurn":         nil,
			"firstOwnerMessage": nil,
		}
		for _, k := range []string{"welcome", "firstPlay", "firstTurn", "firstOwnerMessage"} {
			if v := raw[k]; v != "" {
				out[k] = v
			}
		}
		httphelper.SendJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /kazusa/machine", func(w http.ResponseWriter, _ *http.Request) {
		machWatch.Add(time.Now().UnixMilli(), machine.ReadMachine(s.cfg.DataDir, ""))
		res := machWatch.Current()
		if res == nil {
			res = []machine.MachineResource{}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"resources": res})
	})

	// ---- bridges (Discord) (`bridges/register.ts:376-456`) ----
	buildBridgesResp := func() map[string]any {
		st := map[string]any{}
		if s.discord != nil {
			st = s.discord.Status()
		}
		connected, _ := st["connected"].(bool)
		state := "off"
		if connected {
			state = "connected"
		}
		var links []map[string]any
		savedLinks := map[string]string{}
		if s.discord != nil {
			savedLinks = s.discord.LinksByChat()
		}
		for chatID, chID := range savedLinks {
			entry := map[string]any{"chatId": chatID, "channelId": chID}
			if connected && s.discord != nil {
				chk := s.discord.Check(chID)
				if chk.Name != "" {
					entry["channelName"] = chk.Name
				}
				if chk.Server != "" {
					entry["server"] = chk.Server
				}
				if chk.Problem != "" {
					entry["problem"] = chk.Problem
				}
			}
			links = append(links, entry)
		}
		if links == nil {
			links = []map[string]any{}
		}
		var savedTok string
		_ = s.store.GetWorldJSON("discord_bot_token", &savedTok)
		statusObj := map[string]any{"state": state}
		if name, ok := st["user"].(string); ok && name != "" {
			statusObj["name"] = name
		}
		return map[string]any{
			"discord": map[string]any{
				"hasToken": s.cfg.DiscordToken != "" || savedTok != "" || connected,
				"status":   statusObj,
			},
			"links": links,
		}
	}
	mux.HandleFunc("GET /kazusa/bridges", func(w http.ResponseWriter, _ *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, buildBridgesResp())
	})
	mux.HandleFunc("POST /kazusa/bridges/token", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Token *string `json:"token"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 8_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		tok := ""
		if body.Token != nil {
			tok = strings.TrimSpace(*body.Token)
		}
		if tok == "" {
			_ = s.store.SetWorldJSON("discord_bot_token", "")
			s.discord.Stop()
			httphelper.SendJSON(w, http.StatusOK, buildBridgesResp())
			return
		}
		if err := s.discord.Start(tok); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		_ = s.store.SetWorldJSON("discord_bot_token", tok)
		httphelper.SendJSON(w, http.StatusOK, buildBridgesResp())
	})
	mux.HandleFunc("POST /kazusa/bridges/link", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID     string  `json:"chatId"`
			ChannelID  *string `json:"channelId"`
			LocationID string  `json:"locationId"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 8_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		chatID := strings.TrimSpace(body.ChatID)
		if chatID == "" {
			chatID = strings.TrimSpace(body.LocationID)
		}
		if chatID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "chatId is required"})
			return
		}
		if body.ChannelID == nil || strings.TrimSpace(*body.ChannelID) == "" {
			if s.discord != nil {
				_ = s.discord.UnlinkChat(chatID)
			}
		} else {
			chID := strings.TrimSpace(*body.ChannelID)
			if s.discord != nil {
				_ = s.discord.LinkChannel(chID, chatID)
			}
		}
		httphelper.SendJSON(w, http.StatusOK, buildBridgesResp())
	})
	mux.HandleFunc("GET /kazusa/bridges/account", func(w http.ResponseWriter, r *http.Request) {
		viewerID, _ := s.viewerPersonID(r)
		if viewerID == "" {
			viewerID = "owner"
		}
		var bot any
		if s.discord != nil {
			if st := s.discord.Status(); st["connected"] == true {
				if u, ok := st["user"].(string); ok && u != "" {
					bot = u
				}
			}
		}
		var account any
		if s.userSettings != nil {
			if us := s.userSettings.Get(viewerID); us.Discord != nil {
				account = map[string]any{"name": us.Discord.Name, "linkedAt": us.Discord.LinkedAt}
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"account": account, "bot": bot})
	})
	mux.HandleFunc("POST /kazusa/bridges/account/code", func(w http.ResponseWriter, r *http.Request) {
		var st map[string]any
		if s.discord != nil {
			st = s.discord.Status()
		}
		if st["connected"] != true {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "Connect a Discord bot token first."})
			return
		}
		viewerID, _ := s.viewerPersonID(r)
		if viewerID == "" {
			viewerID = "owner"
		}
		var code string
		var until int64
		if s.discord != nil && s.discord.Core() != nil {
			var exp time.Time
			code, exp = s.discord.Core().MakeCode(viewerID, time.Now())
			until = exp.UnixMilli()
		} else {
			var raw [3]byte
			_, _ = rand.Read(raw[:])
			code = strings.ToUpper(hex.EncodeToString(raw[:]))
			until = time.Now().Add(10 * time.Minute).UnixMilli()
		}
		_ = s.store.SetWorldJSON("discord_link_code:"+viewerID, map[string]any{
			"code": code, "expiresAt": until,
		})
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"code": code, "until": until})
	})
	mux.HandleFunc("POST /kazusa/bridges/account/unlink", func(w http.ResponseWriter, r *http.Request) {
		viewerID, _ := s.viewerPersonID(r)
		if viewerID == "" {
			viewerID = "owner"
		}
		if s.userSettings != nil {
			cur := s.userSettings.Get(viewerID)
			cur.Discord = nil
			s.userSettings.Set(viewerID, cur)
		}
		var bot any
		if s.discord != nil {
			if st := s.discord.Status(); st["connected"] == true {
				if u, ok := st["user"].(string); ok && u != "" {
					bot = u
				}
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"account": nil, "bot": bot})
	})

	// ---- general world settings ----
	readGeneral := func() map[string]any {
		meta := s.loadWorldMeta()
		var saved map[string]any
		_ = s.store.GetWorldJSON("general_settings", &saved)
		if saved == nil {
			saved = map[string]any{}
		}
		strOr := func(k, def string) string {
			if v, ok := saved[k].(string); ok {
				return v
			}
			return def
		}
		nullStr := func(k, def string) any {
			if v, ok := saved[k].(string); ok && v != "" {
				return v
			}
			if def != "" {
				return def
			}
			return nil
		}
		strArr := func(k string, def []string) []string {
			raw, ok := saved[k].([]any)
			if !ok {
				if len(def) > 0 {
					cp := make([]string, len(def))
					copy(cp, def)
					return cp
				}
				return []string{}
			}
			out := make([]string, 0, len(raw))
			for _, x := range raw {
				if sx, ok := x.(string); ok {
					out = append(out, sx)
				}
			}
			return out
		}
		pics := map[string]string{}
		if entries, ok := core.ReadPictures(worldPicDir); ok {
			for _, pe := range entries {
				if pe.Name == "cover" || pe.Name == "avatar" {
					if _, _, safe := core.PictureBehind(pe.File); safe {
						pics[pe.Name] = core.PictureVersion(pe.ModifiedMS)
					}
				}
			}
		}
		return map[string]any{
			"displayName":          strOr("displayName", meta.Title),
			"description":          strOr("description", meta.Summary),
			"systemAgent":          nullStr("systemAgent", meta.SystemAgent),
			"language":             nullStr("language", ""),
			"defaultUserCharacter": nullStr("defaultUserCharacter", meta.DefaultUserCharacter),
			"defaultGroups":        strArr("defaultGroups", nil),
			"defaultCharacters":    strArr("defaultCharacters", meta.DefaultCharacters),
			"pictures":             pics,
		}
	}
	mux.HandleFunc("GET /kazusa/general", func(w http.ResponseWriter, _ *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, readGeneral())
	})
	mux.HandleFunc("POST /kazusa/general/save", func(w http.ResponseWriter, r *http.Request) {
		var patch map[string]any
		if err := httphelper.ReadJSONBody(r, &patch, 64_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		cur := readGeneral()
		for _, k := range []string{"displayName", "description", "systemAgent", "language", "defaultUserCharacter", "defaultGroups", "defaultCharacters"} {
			if v, ok := patch[k]; ok {
				cur[k] = v
			}
		}
		delete(cur, "pictures")
		if err := s.store.SetWorldJSON("general_settings", cur); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, readGeneral())
	})
	mux.HandleFunc("GET /kazusa/general/picture", func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("kind")
		if kind != "cover" && kind != "avatar" {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Picture not found."})
			return
		}
		for _, ext := range []string{"webp", "png", "jpg", "jpeg", "gif", "avif"} {
			p := filepath.Join(worldPicDir, kind+"."+ext)
			if ct, _, ok := editor.PictureType(mustHead(p), ""); ok && httphelper.SendPicture(w, p, ct) {
				return
			}
		}
		httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Picture not found."})
	})
	mux.HandleFunc("POST /kazusa/general/picture/upload", func(w http.ResponseWriter, r *http.Request) {
		kind := r.URL.Query().Get("kind")
		if kind != "cover" && kind != "avatar" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid picture kind."})
			return
		}
		const worldMaxPictureBytes = 1 << 20 // 1 MB (`world/general.ts:226`)
		data, err := httphelper.ReadBytes(r.Body, worldMaxPictureBytes)
		if err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "That picture is larger than 1 MB."})
			return
		}
		_, ext, ok := editor.PictureType(data, r.Header.Get("Content-Type"))
		if !ok || ext == "gif" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Use a WebP, PNG, JPEG or AVIF picture."})
			return
		}
		if _, err := editor.PutPicture(worldPicDir, kind, data, ext); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, readGeneral())
	})
	mux.HandleFunc("POST /kazusa/general/picture/remove", func(w http.ResponseWriter, r *http.Request) {
		kind := strings.TrimSpace(r.URL.Query().Get("kind"))
		if kind == "" {
			var body struct {
				Kind string `json:"kind"`
			}
			_ = httphelper.ReadJSONBody(r, &body, 8_000)
			kind = strings.TrimSpace(body.Kind)
		}
		if kind != "cover" && kind != "avatar" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid picture kind."})
			return
		}
		editor.RemovePicture(worldPicDir, kind)
		httphelper.SendJSON(w, http.StatusOK, readGeneral())
	})

	// ---- models & thinking ----
	buildModelsResp := func(agentID string) map[string]any {
		eff := modelSel.Read(agentID)
		opts := make([]map[string]any, 0)
		provStatuses := make([]map[string]any, 0)
		configured := ""
		if s.cfg.DefaultProv != "" && s.cfg.DefaultModel != "" {
			ref := s.cfg.DefaultProv + "/" + s.cfg.DefaultModel
			configured = ref
			avail := s.cfg.DefaultKey != ""
			status := "unavailable"
			if avail {
				status = "ready"
			}
			opts = append(opts, map[string]any{
				"ref":            ref,
				"provider":       s.cfg.DefaultProv,
				"id":             s.cfg.DefaultModel,
				"name":           s.cfg.DefaultModel,
				"available":      avail,
				"thinkingLevels": []any{},
			})
			provStatuses = append(provStatuses, map[string]any{
				"provider": s.cfg.DefaultProv,
				"status":   status,
			})
		}
		for id, spec := range providers.BuiltinCatalog {
			_, _, _, hasKey := s.store.GetProviderKey(id)
			if !hasKey {
				hasKey = os.Getenv(strings.ToUpper(id)+"_API_KEY") != ""
			}
			status := "unavailable"
			if hasKey {
				status = "ready"
			}
			provStatuses = append(provStatuses, map[string]any{
				"provider": id,
				"status":   status,
			})
			if hasKey {
				ref := id + "/" + spec.DefaultModel
				if configured == "" {
					configured = ref
				}
				opts = append(opts, map[string]any{
					"ref":            ref,
					"provider":       id,
					"id":             spec.DefaultModel,
					"name":           spec.DefaultModel,
					"available":      true,
					"thinkingLevels": []any{},
				})
			}
		}
		// Include custom providers' chat models (`models/http.ts`).
		var customProvs []providers.CustomProvider
		_ = s.store.GetWorldJSON("custom_providers", &customProvs)
		for _, cp := range customProvs {
			k, _, _, hasKey := s.store.GetProviderKey(cp.ID)
			avail := hasKey && k != ""
			st := "unavailable"
			if avail {
				st = "ready"
			}
			provStatuses = append(provStatuses, map[string]any{
				"provider": cp.ID,
				"status":   st,
			})
			for _, m := range cp.Models {
				if m.Use != "chat" {
					continue
				}
				ref := cp.ID + "/" + m.ID
				if configured == "" {
					configured = ref
				}
				opts = append(opts, map[string]any{
					"ref":            ref,
					"provider":       cp.ID,
					"id":             m.ID,
					"name":           m.Name,
					"available":      avail,
					"thinkingLevels": []map[string]string{
						{"id": "off", "label": "Off"},
						{"id": "low", "label": "Low"},
						{"id": "medium", "label": "Medium"},
						{"id": "high", "label": "High"},
					},
					"pictures":       m.Pictures,
				})
			}
		}
		resp := map[string]any{
			"models":    opts,
			"providers": provStatuses,
		}
		if agentID != "" {
			resp["agentId"] = agentID
			ov := modelSel.Overrides(agentID)
			ovMap := map[string]any{}
			if ov.Model != "" {
				ovMap["model"] = ov.Model
			}
			if ov.Thinking != "" {
				ovMap["thinking"] = ov.Thinking
			}
			resp["overrides"] = ovMap
		}
		if eff.Model != "" {
			resp["current"] = eff.Model
		} else if configured != "" {
			resp["current"] = configured
		}
		if configured != "" {
			resp["configured"] = configured
		}
		if eff.Thinking != "" {
			resp["thinking"] = eff.Thinking
		}
		return resp
	}
	mux.HandleFunc("GET /kazusa/models", func(w http.ResponseWriter, r *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, buildModelsResp(r.URL.Query().Get("agentId")))
	})
	mux.HandleFunc("POST /kazusa/model", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AgentID string  `json:"agentId"`
			Ref     *string `json:"ref"`
			Model   *string `json:"model"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		patch := models.ModelSelection{}
		clearModel := false
		if body.Ref != nil {
			if *body.Ref == "" {
				clearModel = true
			} else {
				patch.Model = *body.Ref
			}
		} else if body.Model != nil {
			if *body.Model == "" {
				clearModel = true
			} else {
				patch.Model = *body.Model
			}
		} else {
			// Explicit null (`{"ref": null}` / `{"model": null}`) clears the override (`models/http.ts:358-400`).
			clearModel = true
		}
		if _, err := modelSel.UpdateWithClears(body.AgentID, patch, clearModel, false); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, buildModelsResp(body.AgentID))
	})
	mux.HandleFunc("POST /kazusa/thinking", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AgentID  string  `json:"agentId"`
			Level    *string `json:"level"`
			Thinking *string `json:"thinking"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		patch := models.ModelSelection{}
		clearThinking := false
		if body.Level != nil {
			if *body.Level == "" {
				clearThinking = true
			} else {
				patch.Thinking = *body.Level
			}
		} else if body.Thinking != nil {
			if *body.Thinking == "" {
				clearThinking = true
			} else {
				patch.Thinking = *body.Thinking
			}
		} else {
			clearThinking = true
		}
		if _, err := modelSel.UpdateWithClears(body.AgentID, patch, false, clearThinking); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, buildModelsResp(body.AgentID))
	})

	// ---- voices ----
	readVoiceSettings := func() map[string]any {
		var vs map[string]any
		_ = s.store.GetWorldJSON("voice_settings", &vs)
		if vs == nil {
			vs = map[string]any{}
		}
		when, _ := vs["when"].(string)
		if when == "" {
			when = "players"
		}
		out := map[string]any{"when": when}
		if l, ok := vs["language"].(string); ok && l != "" {
			out["language"] = l
		}
		if tm, ok := vs["translationModel"].(string); ok && tm != "" {
			out["translationModel"] = tm
		}
		return out
	}
	voiceCatalogCache := voices.NewCatalogCache(10 * time.Minute)
	voiceClipCache := s.sharedClipCache()
	listVoiceModels := func(ctx context.Context) ([]voices.VoiceModelOption, map[string]int, int) {
		opts := make([]voices.VoiceModelOption, 0, 8)
		// 1. ElevenLabs live model catalog (`voices/elevenlabs.ts:50-64`) when configured.
		if apiKey, _, _, ok := s.store.GetProviderKey("elevenlabs"); ok && strings.TrimSpace(apiKey) != "" {
			elOpts := voiceCatalogCache.GetOrFetch("elevenlabs:"+apiKey[:min(6, len(apiKey))], func() ([]voices.VoiceModelOption, error) {
				models, err := voices.FetchElevenLabsModels(ctx, apiKey, nil)
				if err != nil {
					return nil, err
				}
				res := make([]voices.VoiceModelOption, 0, len(models))
				for _, m := range models {
					res = append(res, voices.VoiceModelOption{
						Ref:       "elevenlabs/" + m.ID,
						Provider:  "elevenlabs",
						Name:      m.Name,
						Available: true,
						Languages: m.Languages,
						Presets:   true,
						Clone:     false,
						Describe:  false,
						Library:   voices.ElevenLabsLibURL,
					})
				}
				return res, nil
			})
			opts = append(opts, elOpts...)
		}
		// 2. OpenRP live speech models (`voices/openrp.ts:33-65`) when configured.
		if apiKey, _, _, ok := s.store.GetProviderKey("openrp"); ok && strings.TrimSpace(apiKey) != "" {
			rpOpts := voiceCatalogCache.GetOrFetch("openrp", func() ([]voices.VoiceModelOption, error) {
				models, err := voices.FetchOpenRPSpeechModels(ctx, nil)
				if err != nil {
					return nil, err
				}
				res := make([]voices.VoiceModelOption, 0, len(models))
				for _, m := range models {
					maker := strings.Split(m.ID, "/")[0]
					keptAs := ""
					if maker != "" {
						keptAs = "openrp/" + maker
					}
					res = append(res, voices.VoiceModelOption{
						Ref:       "openrp/" + m.ID,
						Provider:  "openrp",
						Name:      m.Name,
						Available: true,
						Languages: m.Languages,
						Presets:   true,
						Clone:     m.Clone,
						Describe:  false,
						Library:   voices.LibraryOf(m.ID),
						KeptAs:    keptAs,
					})
				}
				return res, nil
			})
			opts = append(opts, rpOpts...)
		}
		// 3. Local/remote speech.cpp server (`voices/speech-cpp.ts`) when configured.
		if apiKey, baseURL, _, ok := s.store.GetProviderKey("speechcpp"); ok && (strings.TrimSpace(baseURL) != "" || strings.TrimSpace(apiKey) != "") {
			addr := strings.TrimSpace(baseURL)
			if addr == "" {
				addr = "http://127.0.0.1:8080"
			}
			scOpts := voiceCatalogCache.GetOrFetch("speechcpp:"+addr, func() ([]voices.VoiceModelOption, error) {
				models, err := voices.FetchSpeechCppModels(ctx, addr, apiKey, nil)
				if err != nil {
					return nil, err
				}
				res := make([]voices.VoiceModelOption, 0, len(models))
				for _, m := range models {
					res = append(res, voices.VoiceModelOption{
						Ref:       "speechcpp/" + m.Name,
						Provider:  "speechcpp",
						Name:      m.Name,
						Available: true,
						Languages: m.Languages,
						Presets:   true,
						Clone:     m.Clone,
						Describe:  m.Clone,
					})
				}
				return res, nil
			})
			opts = append(opts, scOpts...)
		}
		// 4. OpenAI built-in TTS options when OpenAI key is present.
		if apiKey, _, _, ok := s.store.GetProviderKey("openai"); ok && strings.TrimSpace(apiKey) != "" {
			opts = append(opts, voices.VoiceModelOption{
				Ref:       "openai/gpt-4o-mini-tts",
				Provider:  "openai",
				Name:      "GPT-4o Mini TTS",
				Available: true,
				Presets:   true,
				Clone:     false,
				Describe:  false,
			})
		}

		chars, _ := s.store.ListCharacters()
		withVoice := 0
		voiced := make(map[string]int, len(opts))
		for _, o := range opts {
			voiced[o.Ref] = 0
		}
		for _, c := range chars {
			ws, ok := workspaceOf(c.ID)
			if !ok {
				continue
			}
			vf, ver := voices.ReadVoiceProfile(ws)
			if len(vf.Voices) > 0 || ver != "" {
				withVoice++
			}
			for _, o := range opts {
				kept := o.KeptAs
				if kept == "" {
					kept = o.Provider
				}
				if _, ok := voices.VoiceFor(vf, ver, kept, o.Clone, c.ID); ok {
					voiced[o.Ref]++
				}
			}
		}
		return opts, voiced, withVoice
	}
	mux.HandleFunc("GET /kazusa/models/voice", func(w http.ResponseWriter, r *http.Request) {
		sel := s.readModelSelection()
		opts, voiced, withVoice := listVoiceModels(r.Context())
		resp := map[string]any{"options": opts, "voiced": voiced, "withVoice": withVoice}
		if sel.Voice != "" && sel.Voice != "off" {
			resp["current"] = sel.Voice
			resp["picked"] = sel.Voice
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /kazusa/models/voice/select", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Ref      string `json:"ref"`
			Provider string `json:"provider"`
			Model    string `json:"model"`
		}
		_ = httphelper.ReadJSONBody(r, &body, 16_000)
		ref := strings.TrimSpace(body.Ref)
		if ref == "" && body.Provider != "" && body.Model != "" {
			ref = strings.TrimSpace(body.Provider) + "/" + strings.TrimSpace(body.Model)
		}
		if ref != "" {
			sel := s.readModelSelection()
			sel.Voice = ref
			_ = s.writeModelSelection(sel)
		}
		opts, voiced, withVoice := listVoiceModels(r.Context())
		resp := map[string]any{"options": opts, "voiced": voiced, "withVoice": withVoice}
		if ref != "" && ref != "off" {
			resp["current"] = ref
			resp["picked"] = ref
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("GET /kazusa/voice/settings", func(w http.ResponseWriter, _ *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, readVoiceSettings())
	})
	mux.HandleFunc("POST /kazusa/voice/settings/save", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		cur := readVoiceSettings()
		for _, k := range []string{"when", "language", "translationModel"} {
			if v, ok := body[k]; ok {
				if sv, ok := v.(string); ok && sv == "" && k != "when" {
					delete(cur, k)
				} else {
					cur[k] = v
				}
			}
		}
		_ = s.store.SetWorldJSON("voice_settings", cur)
		httphelper.SendJSON(w, http.StatusOK, readVoiceSettings())
	})
	mux.HandleFunc("GET /kazusa/voice", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		resp := map[string]any{"voices": []any{}, "picks": []any{}}
		if ws, ok := workspaceOf(id); ok {
			vf, ver := voices.ReadVoiceProfile(ws)
			prov := ""
			if sel := s.readModelSelection(); sel.Voice != "" && sel.Voice != "off" {
				if p, _, ok := strings.Cut(sel.Voice, "/"); ok {
					prov = p
				}
			}
			if cv, has := voices.VoiceFor(vf, ver, prov, true, id); has {
				resp["voice"] = cv
			}
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /kazusa/voice/pick", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID       string                `json:"id"`
			Provider string                `json:"provider"`
			Voice    voices.CharacterVoice `json:"voice"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 32_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		ws, ok := workspaceOf(body.ID)
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Character not found."})
			return
		}
		_ = voices.PickVoice(ws, body.Provider, body.Voice)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"voices": []any{}})
	})
	mux.HandleFunc("POST /kazusa/voice/style", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID    string `json:"id"`
			Style string `json:"style"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		ws, ok := workspaceOf(body.ID)
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Character not found."})
			return
		}
		_ = voices.SaveVoiceStyle(ws, body.Style)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"voices": []any{}})
	})
	mux.HandleFunc("POST /kazusa/voice/describe", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID          string `json:"id"`
			Description string `json:"description"`
			Sample      string `json:"sample"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		ws, ok := workspaceOf(body.ID)
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Character not found."})
			return
		}
		// Match kazusa-ref `voices/register.ts:902-923`: synthesize reference WAV via speech.cpp when configured,
		// else persist voice description/style.
		if s.tts != nil {
			sample := strings.TrimSpace(body.Sample)
			if sample == "" {
				sample = "Hello there, it is good to see you again."
			}
			if wav, ct, err := s.tts.Speak(r.Context(), voices.SpeakRequest{
				Provider: "speech-cpp",
				VoiceID:  "none",
				Text:     sample,
			}); err == nil && (strings.Contains(ct, "wav") || voices.IsWave(wav)) {
				_ = voices.SaveRecording(ws, wav, voices.RecordingMeta{
					Source:      "description",
					Description: strings.TrimSpace(body.Description),
				})
				vf, ver := voices.ReadVoiceProfile(ws)
				resp := map[string]any{"voices": []any{}, "picks": []any{}}
				if cv, has := voices.VoiceFor(vf, ver, "speech-cpp", true, body.ID); has {
					resp["voice"] = cv
				}
				httphelper.SendJSON(w, http.StatusOK, resp)
				return
			}
		}
		_ = voices.SaveVoiceStyle(ws, body.Description)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"voices": []any{}, "picks": []any{}})
	})
	mux.HandleFunc("POST /kazusa/voice/record", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		ws, ok := workspaceOf(id)
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Character not found."})
			return
		}
		data, err := httphelper.ReadBytes(r.Body, 16*1024*1024)
		if err != nil || !voices.IsWave(data) {
			httphelper.SendJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "Invalid WAV recording."})
			return
		}
		if err := voices.SaveRecording(ws, data, voices.RecordingMeta{Source: "recording"}); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"voices": []any{}, "seconds": voices.WaveSeconds(data)})
	})
	mux.HandleFunc("POST /kazusa/voice/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
			Clone    bool   `json:"clone"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		if ws, ok := workspaceOf(body.ID); ok {
			_ = voices.RemoveVoice(ws, body.Provider, body.Clone)
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"voices": []any{}})
	})
	mux.HandleFunc("POST /kazusa/voice/speak", func(w http.ResponseWriter, r *http.Request) {
		// Match `voices/register.ts:1155-1181`: check hearing(viewer.role).may + ClipCache hit/store.
		when, _ := readVoiceSettings()["when"].(string)
		plays := true
		if v, ok := AuthViewerFromContext(r.Context()); ok && v.Role == "visitor" {
			plays = false
		}
		may := plays || when == "anyone" || when == "always"
		if !may {
			httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Only players hear voices here."})
			return
		}
		var req struct {
			ID       string `json:"id"`
			Provider string `json:"provider"`
			VoiceID  string `json:"voiceId"`
			Text     string `json:"text"`
		}
		if err := httphelper.ReadJSONBody(r, &req, 64_000); err != nil || strings.TrimSpace(req.Text) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "text is required"})
			return
		}
		prov := strings.TrimSpace(req.Provider)
		model := ""
		sel := s.readModelSelection()
		if prov == "" && sel.Voice != "" && sel.Voice != "off" {
			if p, m, ok := strings.Cut(sel.Voice, "/"); ok {
				prov, model = p, m
			}
		}
		voiceID := strings.TrimSpace(req.VoiceID)
		if voiceID == "" && strings.TrimSpace(req.ID) != "" {
			if ws, ok := workspaceOf(strings.TrimSpace(req.ID)); ok {
				vf, ver := voices.ReadVoiceProfile(ws)
				if v, ok := voices.VoiceFor(vf, ver, prov, true, strings.TrimSpace(req.ID)); ok {
					voiceID = v.ID
				}
			}
		}
		ck := voices.ClipKey(prov, model, voiceID, req.Text)
		if data, ct, ok := voiceClipCache.Get(ck); ok {
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		if s.tts == nil {
			httphelper.SendJSON(w, http.StatusBadGateway, map[string]string{"error": "voice client not configured"})
			return
		}
		vBase, vKey := s.voiceProviderConfig(prov)
		audio, ct, err := s.tts.Speak(r.Context(), voices.SpeakRequest{
			Provider: prov,
			Model:    model,
			VoiceID:  voiceID,
			Text:     req.Text,
			BaseURL:  vBase,
			APIKey:   vKey,
		})
		if err != nil {
			httphelper.SendJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		voiceClipCache.Put(ck, ct, audio)
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(audio)
	})

	// ---- wiki & memory ----
	formatFullWikiPage := func(parsed markdown.Page, upgraded bool) map[string]any {
		kind := parsed.Kind
		if kind == "" {
			kind = "concept"
		}
		aliases := parsed.Aliases
		if aliases == nil {
			aliases = []string{}
		}
		lead := parsed.Lead
		sections := make([]map[string]any, 0, len(parsed.Sections))
		for _, sec := range parsed.Sections {
			known := sec.KnownBy
			if known == nil {
				known = []string{}
			}
			sections = append(sections, map[string]any{
				"title": sec.Title, "text": sec.Text, "knownBy": known,
			})
		}
		notes := make([]map[string]any, 0, len(parsed.Notes))
		for _, n := range parsed.Notes {
			notes = append(notes, map[string]any{
				"date": n.Date, "source": n.Source, "certainty": n.Certainty, "text": n.Text,
			})
		}
		history := make([]map[string]any, 0, len(parsed.History))
		for _, h := range parsed.History {
			history = append(history, map[string]any{
				"date": h.Date, "news": h.News, "text": h.Text,
			})
		}
		openThreads := parsed.OpenThreads
		if openThreads == nil {
			openThreads = []string{}
		}
		out := map[string]any{
			"id": parsed.ID, "kind": kind, "name": parsed.Name, "aliases": aliases,
			"summary": parsed.Summary, "lead": lead,
			"sections": sections, "notes": notes,
			"history": history, "openThreads": openThreads,
			"place": parsed.Place, "group": parsed.Group,
		}
		if parsed.ShortName != "" {
			out["shortName"] = parsed.ShortName
		}
		if parsed.Frontmatter.Parent != "" {
			out["parent"] = parsed.Frontmatter.Parent
		}
		if parsed.TheyThinkOfMe != "" {
			out["theyThinkOfMe"] = parsed.TheyThinkOfMe
		}
		if parsed.Frontmatter.Relation != "" {
			out["relation"] = parsed.Frontmatter.Relation
		}
		if parsed.Frontmatter.Home != "" {
			out["home"] = parsed.Frontmatter.Home
		}
		if parsed.Seen != "" {
			out["seen"] = parsed.Seen
		}
		// Match `whoKnows` in kazusa-ref `memory/register.ts:1396-1425`.
		copyRefs := func(refs []markdown.GroupRef) []map[string]any {
			res := make([]map[string]any, 0, len(refs))
			for _, g := range refs {
				res = append(res, map[string]any{"ref": g.Ref, "level": string(g.Level)})
			}
			return res
		}
		if upgraded {
			if len(parsed.Frontmatter.Known) > 0 {
				out["known"] = copyRefs(parsed.Frontmatter.Known)
			}
			if len(parsed.Frontmatter.In) > 0 {
				out["in"] = copyRefs(parsed.Frontmatter.In)
			}
			if parsed.Frontmatter.Everyone != "" {
				out["everyone"] = string(parsed.Frontmatter.Everyone)
			}
		} else {
			var knownRefs, inRefs []markdown.GroupRef
			var everyone string
			for _, g := range parsed.Frontmatter.LegacyGroups {
				if strings.EqualFold(g.Ref, "everyone") {
					everyone = string(g.Level)
					continue
				}
				if parsed.Kind == "person" && g.Level != markdown.LevelHeardOf {
					inRefs = append(inRefs, g)
				} else {
					knownRefs = append(knownRefs, g)
				}
			}
			if everyone == "" {
				switch parsed.Frontmatter.Renown {
				case "famous":
					everyone = "knows"
				case "known":
					everyone = "heard of"
				}
			}
			out["known"] = copyRefs(knownRefs)
			out["in"] = copyRefs(inRefs)
			if everyone != "" {
				out["everyone"] = everyone
			}
		}
		return out
	}

	mux.HandleFunc("GET /kazusa/wiki/page", func(w http.ResponseWriter, r *http.Request) {
		agent := strings.TrimSpace(r.URL.Query().Get("agent"))
		if agent != "" && s.refuseSystemAgent(w, r, agent) {
			return
		}
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing required id query parameter."})
			return
		}
		if s.wikiDir == "" {
			httphelper.SendJSON(w, http.StatusOK, map[string]any{})
			return
		}
		// Match kazusa-ref `memory/register.ts:1455-1473`: return world, personal, and knowledge depth.
		mi := s.ensureFullMemoryIndex()
		if mi == nil {
			httphelper.SendJSON(w, http.StatusOK, map[string]any{})
			return
		}
		wm := mi.World()
		worldPage, hasWorld := wm.Pages[id]
		var personalPage markdown.Page
		hasPersonal := false
		if agent != "" {
			personalPage, hasPersonal = mi.Personal(agent)[id]
		}
		resp := map[string]any{}
		if hasWorld {
			resp["world"] = formatFullWikiPage(worldPage, wm.Upgraded())
		}
		if hasPersonal {
			resp["personal"] = formatFullWikiPage(personalPage, wm.Upgraded())
		}
		if agent != "" && hasWorld {
			resp["knowledge"] = wm.Depth(agent, id, hasPersonal)
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("GET /kazusa/wiki/source", func(w http.ResponseWriter, r *http.Request) {
		// Match kazusa-ref `memory/register.ts:1569-1580`: support ?agent= personal root & ?kind= fallback via ReadSource.
		agent := strings.TrimSpace(r.URL.Query().Get("agent"))
		if agent != "" && s.refuseSystemAgent(w, r, agent) {
			return
		}
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing required id query parameter."})
			return
		}
		root := s.wikiDir
		if agent != "" {
			ws, ok := workspaceOf(agent)
			if !ok {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown character: " + agent})
				return
			}
			root = filepath.Join(ws, "wiki")
		}
		kind := memory.WikiKind(strings.TrimSpace(r.URL.Query().Get("kind")))
		if root == "" {
			httphelper.SendJSON(w, http.StatusOK, map[string]any{
				"id": id, "path": "concepts/" + id + ".md", "text": "", "exists": false, "hash": nil,
			})
			return
		}
		src := memory.ReadSource(root, id, kind)
		httphelper.SendJSON(w, http.StatusOK, src)
	})
	mux.HandleFunc("POST /kazusa/wiki/save", func(w http.ResponseWriter, r *http.Request) {
		// Match kazusa-ref `memory/register.ts:1594-1653`: use memory.SaveSource with 409 {error, current}.
		var body struct {
			ID    string  `json:"id"`
			Agent string  `json:"agent"`
			Kind  string  `json:"kind"`
			Path  string  `json:"path"`
			Text  string  `json:"text"`
			Base  *string `json:"base"`
		}
		if err := httphelper.ReadJSONBody(r, &body, httphelper.TextBodyBytes); err != nil || strings.TrimSpace(body.ID) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		root := s.wikiDir
		scope := "world"
		if body.Agent != "" {
			ws, ok := workspaceOf(body.Agent)
			if !ok {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown character: " + body.Agent})
				return
			}
			root = filepath.Join(ws, "wiki")
			scope = "agent:" + body.Agent
		}
		kind := memory.WikiKind(strings.TrimSpace(body.Kind))
		if kind == "character" {
			kind = memory.WikiKindPerson
		}
		saved, err := memory.SaveSource(root, memory.SaveSourceInput{
			ID:      body.ID,
			Kind:    kind,
			Text:    body.Text,
			HasBase: true,
			Base:    body.Base,
		}, nil)
		if err != nil {
			var conflict *memory.SourceConflict
			if errors.As(err, &conflict) {
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{
					"error":   conflict.Error(),
					"current": conflict.Current,
				})
				return
			}
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if s.memIndex != nil {
			p := markdown.ParsePage(saved.Text, saved.Path)
			if p.ID == "" {
				p.ID = body.ID
			}
			_ = s.memIndex.UpsertPage(scope, p)
		}
		if body.Agent == "" {
			s.invalidateFullMap()
			invalidatePlacesCache()
			s.invalidateFullMemoryIndex()
		}
		httphelper.SendJSON(w, http.StatusOK, saved)
	})
	mux.HandleFunc("POST /kazusa/wiki/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID    string  `json:"id"`
			Agent string  `json:"agent"`
			Base  *string `json:"base"`
			Path  string  `json:"path"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil || body.ID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
			return
		}
		root := s.wikiDir
		if body.Agent != "" {
			if ws, ok := workspaceOf(body.Agent); ok {
				root = filepath.Join(ws, "wiki")
			}
		}
		rel := body.Path
		if rel == "" && root != "" {
			if list, err := editor.ListPages(root); err == nil {
				for _, p := range list {
					if p.ID == body.ID {
						rel = p.RelPath
						break
					}
				}
			}
		}
		if rel == "" {
			rel = "entities/" + body.ID + ".md"
		}
		changed := []string{}
		relocated := []map[string]any{}
		if root != "" {
			fullPath := filepath.Join(root, filepath.FromSlash(rel))
			cur := editor.ReadText(fullPath)
			if cur.Hash == nil || (body.Base != nil && *body.Base != *cur.Hash) {
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{
					"error":   "Page changed since you read it.",
					"current": map[string]any{"id": body.ID, "path": rel, "text": cur.Text, "exists": cur.Hash != nil, "hash": cur.Hash},
				})
				return
			}
			parsed := markdown.ParsePage(cur.Text, rel)
			// Match memory/register.ts:1783-1791: refuse deleting an active cast character's world person page.
			if body.Agent == "" && parsed.Kind == "person" {
				if c, ok := s.store.GetCharacter(body.ID); ok && c.ID != "" {
					name := parsed.Name
					if name == "" {
						name = c.Name
					}
					httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{
						"error": fmt.Sprintf("%s is a character in this world. Delete the character, not only their page.", name),
					})
					return
				}
			}
			// Match memory/register.ts:1792-1807 & location/register.ts:1130-1226:
			// deleting a place page removes cross-page references and relocates any character stationed there.
			if body.Agent == "" && parsed.Frontmatter.PlaceID != "" {
				placeID := parsed.Frontmatter.PlaceID
				beforeWorld, _ := location.LoadWorld(s.wikiDir, nil)
				var beforeMap *location.FullWorldMap
				if beforeWorld != nil {
					beforeMap = beforeWorld.Map
				}
				chars, _ := s.store.ListCharacters()
				wsDirs := make([]string, 0, len(chars))
				for _, c := range chars {
					if ws := s.safeWorkspaceDir(c.ID); ws != "" {
						wsDirs = append(wsDirs, ws)
					}
				}
				_, ch, rerr := location.RemovePlacePages(s.wikiDir, wsDirs, placeID, fullPath, s.wikiDir, nil)
				if rerr != nil {
					httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": rerr.Error()})
					return
				}
				if ch != nil {
					changed = ch
				}
				s.invalidateFullMap()
				invalidatePlacesCache()
				s.invalidateFullMemoryIndex()
				afterWorld, _ := location.LoadWorld(s.wikiDir, nil)
				var afterMap *location.FullWorldMap
				if afterWorld != nil {
					afterMap = afterWorld.Map
				}
				if afterMap != nil {
					simMS := s.currentSimMS()
					for _, c := range chars {
						var locRec location.LocationRecord
						hasRec := s.store.GetAgentJSON(c.ID, "location", &locRec)
						home := ""
						if afterWorld != nil {
							home = afterWorld.Homes[c.ID]
						}
						if !hasRec {
							if c.Location == placeID {
								to := location.Landing(placeID, beforeMap, afterMap, nil, home)
								if to != "" {
									_ = s.store.MoveCharacter(c.ID, to)
									_ = s.store.SetAgentJSON(c.ID, "location", location.LocationRecord{PlaceID: to, Since: simMS})
									if s.msgSvc != nil {
										s.msgSvc.LeavePlace(c.ID, placeID, "", simMS)
									}
									s.world.Broadcast("move", []string{c.ID}, map[string]any{"location": to})
									relocated = append(relocated, map[string]any{"id": c.ID, "from": placeID, "to": to})
								}
							}
							continue
						}
						next := location.ComputeRelocation(locRec, simMS, beforeMap, afterMap, nil, home)
						if next == nil {
							continue
						}
						if next.Kind == "updated" && next.Record != nil {
							_ = s.store.SetAgentJSON(c.ID, "location", *next.Record)
							continue
						}
						if next.Kind == "moved" && next.PlaceID != "" {
							from := locRec.PlaceID
							_ = s.store.MoveCharacter(c.ID, next.PlaceID)
							_ = s.store.SetAgentJSON(c.ID, "location", location.LocationRecord{PlaceID: next.PlaceID, Since: simMS})
							if s.msgSvc != nil && from != "" {
								s.msgSvc.LeavePlace(c.ID, from, "", simMS)
							}
							s.world.Broadcast("move", []string{c.ID}, map[string]any{"location": next.PlaceID})
							relocated = append(relocated, map[string]any{"id": c.ID, "from": from, "to": next.PlaceID})
						}
					}
				}
			} else {
				_ = os.Remove(fullPath)
				if body.Agent == "" {
					s.invalidateFullMemoryIndex()
				}
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"id":        body.ID,
			"changed":   changed,
			"relocated": relocated,
		})
	})
	// ---- wiki/form, wiki/form/save & wiki/reach (exact memory/register.ts + memory/form.ts parity) ----
	membersOfGroup := func(groupID string) []map[string]any {
		out := make([]map[string]any, 0)
		mi := s.ensureFullMemoryIndex()
		if mi == nil {
			return out
		}
		wm := mi.World()
		for _, page := range wm.Pages {
			if page.Kind != "person" {
				continue
			}
			if lvl, ok := wm.Memberships(page)[groupID]; ok {
				out = append(out, map[string]any{"id": page.ID, "name": page.Name, "level": string(lvl)})
			}
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i]["name"].(string) < out[j]["name"].(string)
		})
		return out
	}
	detectFormKind := func(root, id, asked string) string {
		if asked == "person" || asked == "concept" || asked == "day" {
			return asked
		}
		src := memory.ReadSource(root, id, "")
		low := strings.ToLower(src.Path)
		if strings.HasPrefix(low, "characters/") || strings.HasPrefix(low, "entities/characters/") || strings.HasPrefix(low, "people/") {
			return "person"
		}
		if strings.HasPrefix(low, "days/") {
			return "day"
		}
		return "concept"
	}
	mux.HandleFunc("GET /kazusa/wiki/form", func(w http.ResponseWriter, r *http.Request) {
		// Match kazusa-ref `memory/register.ts:1657-1677` using `memory.SplitPage`.
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Say which page, by its id."})
			return
		}
		agent := strings.TrimSpace(r.URL.Query().Get("agent"))
		if agent != "" && s.refuseSystemAgent(w, r, agent) {
			return
		}
		root := s.wikiDir
		if agent != "" {
			ws, ok := workspaceOf(agent)
			if !ok {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown character: " + agent})
				return
			}
			root = filepath.Join(ws, "wiki")
		}
		kind := detectFormKind(root, id, strings.TrimSpace(r.URL.Query().Get("kind")))
		src := memory.ReadSource(root, id, memory.WikiKind(kind))
		split := memory.SplitPage(src.Text, memory.PageSpot{ID: id, Kind: kind, Personal: agent != ""})
		kept := split.Kept
		if kept == nil {
			kept = []string{}
		}
		other := split.Other
		if other == nil {
			other = []memory.FormOtherField{}
		}
		resp := map[string]any{
			"id":     id,
			"kind":   kind,
			"exists": src.Exists,
			"hash":   src.Hash,
			"fields": split.Fields,
			"kept":   kept,
			"other":  other,
			"lead":   split.Lead,
			"close":  split.Close,
			"only":   split.Only,
		}
		if agent == "" && kind == "concept" {
			resp["members"] = membersOfGroup(id)
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /kazusa/wiki/form/save", func(w http.ResponseWriter, r *http.Request) {
		// Match kazusa-ref `memory/register.ts:1716-1769` using `memory.ComposePage` (preserves all YAML frontmatter!).
		var body struct {
			ID        string                    `json:"id"`
			Agent     string                    `json:"agent"`
			Kind      string                    `json:"kind"`
			Base      *string                   `json:"base"`
			Fields    memory.WikiPageFormFields `json:"fields"`
			Lead      string                    `json:"lead"`
			Close     string                    `json:"close"`
			Only      string                    `json:"only"`
			MoveOther bool                      `json:"moveOther"`
			Members   []struct {
				ID    string         `json:"id"`
				Level markdown.Level `json:"level"`
			} `json:"members"`
		}
		if err := httphelper.ReadJSONBody(r, &body, httphelper.TextBodyBytes); err != nil || strings.TrimSpace(body.ID) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "id is required"})
			return
		}
		root := s.wikiDir
		scope := "world"
		if body.Agent != "" {
			ws, ok := workspaceOf(body.Agent)
			if !ok {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown character: " + body.Agent})
				return
			}
			root = filepath.Join(ws, "wiki")
			scope = "agent:" + body.Agent
		}
		kind := detectFormKind(root, body.ID, strings.TrimSpace(body.Kind))
		src := memory.ReadSource(root, body.ID, memory.WikiKind(kind))
		composed := memory.ComposePage(src.Text, memory.WikiPageForm{
			Fields: body.Fields,
			Lead:   body.Lead,
			Close:  body.Close,
			Only:   body.Only,
		}, body.MoveOther, memory.PageSpot{
			ID:       body.ID,
			Kind:     kind,
			Personal: body.Agent != "",
		})
		saved, err := memory.SaveSource(root, memory.SaveSourceInput{
			ID:      body.ID,
			Kind:    memory.WikiKind(kind),
			Text:    composed,
			HasBase: true,
			Base:    body.Base,
		}, nil)
		if err != nil {
			var conflict *memory.SourceConflict
			if errors.As(err, &conflict) {
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{
					"error":   conflict.Error(),
					"current": conflict.Current,
				})
				return
			}
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		// Persist group memberships onto member character pages if supplied (`saveMembers`, memory/register.ts:1695-1715).
		if body.Agent == "" && body.Members != nil {
			mi := s.ensureFullMemoryIndex()
			if mi != nil {
				wm := mi.World()
				names := []string{body.ID}
				if gp, ok := wm.Pages[body.ID]; ok {
					names = append(names, gp.Name)
					names = append(names, gp.Aliases...)
				}
				wanted := map[string]markdown.Level{}
				for _, m := range body.Members {
					wanted[m.ID] = m.Level
				}
				before := map[string]markdown.Level{}
				for _, page := range wm.Pages {
					if page.Kind == "person" {
						if lvl, ok := wm.Memberships(page)[body.ID]; ok {
							before[page.ID] = lvl
						}
					}
				}
				allWho := map[string]bool{}
				for k := range before {
					allWho[k] = true
				}
				for k := range wanted {
					allWho[k] = true
				}
				for who := range allWho {
					if before[who] == wanted[who] {
						continue
					}
					cur := memory.ReadSource(s.wikiDir, who, memory.WikiKindPerson)
					if !cur.Exists {
						continue
					}
					updated := memory.WithMembership(cur.Text, body.ID, names, wanted[who])
					_, _ = memory.SaveSource(s.wikiDir, memory.SaveSourceInput{
						ID:      who,
						Kind:    memory.WikiKindPerson,
						Text:    updated,
						HasBase: true,
						Base:    cur.Hash,
					}, nil)
				}
			}
		}
		if s.memIndex != nil {
			p := markdown.ParsePage(saved.Text, saved.Path)
			if p.ID == "" {
				p.ID = body.ID
			}
			_ = s.memIndex.UpsertPage(scope, p)
		}
		if body.Agent == "" {
			s.invalidateFullMap()
			invalidatePlacesCache()
			s.invalidateFullMemoryIndex()
		}
		httphelper.SendJSON(w, http.StatusOK, saved)
	})
	mux.HandleFunc("GET /kazusa/wiki/reach", func(w http.ResponseWriter, r *http.Request) {
		// Match kazusa-ref `memory/register.ts:1474-1560`: real WorldModel.Depth + WorldModel.Members + personal notes.
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing required id query parameter."})
			return
		}
		meta := s.loadWorldMeta()
		well := make([]map[string]any, 0)
		knows := make([]map[string]any, 0)
		heard := make([]map[string]any, 0)
		members := make([]map[string]any, 0)
		notes := make([]map[string]any, 0)
		none := 0

		mi := s.ensureFullMemoryIndex()
		chars, _ := s.store.ListCharacters()
		castSet := make(map[string]bool, len(chars))
		for _, c := range chars {
			castSet[c.ID] = true
		}
		if mi != nil {
			wm := mi.World()
			for _, member := range wm.Members(id) {
				if !castSet[member] || (meta.SystemAgent != "" && member == meta.SystemAgent) {
					continue
				}
				mp, hasMP := wm.Pages[member]
				mName := member
				if hasMP && mp.Name != "" {
					mName = mp.Name
				}
				entry := map[string]any{"id": member, "name": mName}
				if hasMP {
					if lvl, ok := wm.Memberships(mp)[id]; ok && lvl != "" {
						entry["level"] = string(lvl)
					}
				}
				members = append(members, entry)
			}
			for _, c := range chars {
				agent := c.ID
				if agent == id || (meta.SystemAgent != "" && agent == meta.SystemAgent) {
					continue
				}
				agentName := c.Name
				if wp, ok := wm.Pages[agent]; ok && wp.Name != "" {
					agentName = wp.Name
				}
				personalMap := mi.Personal(agent)
				personalPage, hasPersonal := personalMap[id]
				k := wm.Depth(agent, id, hasPersonal)
				person := map[string]any{"id": agent, "name": agentName}
				if k.Depth != memory.DepthNone && k.Why != "" {
					person["why"] = k.Why
				}
				if k.Through != "" {
					person["through"] = k.Through
				}
				switch k.Depth {
				case memory.DepthIntimate:
					well = append(well, person)
				case memory.DepthFamiliar:
					knows = append(knows, person)
				case memory.DepthHeardOf:
					heard = append(heard, person)
				default:
					none++
				}
				if hasPersonal && (strings.TrimSpace(personalPage.Summary) != "" ||
					strings.TrimSpace(personalPage.Lead) != "" ||
					strings.TrimSpace(personalPage.Frontmatter.Relation) != "" ||
					len(personalPage.OpenThreads) > 0 ||
					len(personalPage.Notes) > 0) {
					noteEntry := map[string]any{
						"id":      agent,
						"name":    agentName,
						"summary": personalPage.Summary,
						"lead":    personalPage.Lead,
					}
					if personalPage.Frontmatter.Relation != "" {
						noteEntry["relation"] = personalPage.Frontmatter.Relation
					}
					if len(personalPage.OpenThreads) > 0 {
						noteEntry["openThreads"] = personalPage.OpenThreads
					}
					if len(personalPage.Notes) > 0 {
						nlist := make([]map[string]any, 0, len(personalPage.Notes))
						for _, n := range personalPage.Notes {
							nlist = append(nlist, map[string]any{"date": n.Date, "text": n.Text})
						}
						noteEntry["notes"] = nlist
					}
					notes = append(notes, noteEntry)
				}
			}
		}
		sortByName := func(list []map[string]any) {
			sort.Slice(list, func(i, j int) bool {
				return list[i]["name"].(string) < list[j]["name"].(string)
			})
		}
		sortByName(well)
		sortByName(knows)
		sortByName(heard)
		sortByName(members)
		sortByName(notes)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"well":    well,
			"knows":   knows,
			"heard":   heard,
			"none":    none,
			"members": members,
			"notes":   notes,
		})
	})

	// ---- usage (`usage/http.ts:58-96` + `decisions/usage.ts:103-154`) ----
	usage.RegisterHTTP(mux, func(startDate, endDate string) (usage.SessionsUsageResult, error) {
		buckets, berr := s.store.ListUsageBuckets(startDate, endDate)
		if berr != nil {
			return usage.SessionsUsageResult{}, berr
		}
		type totalsAgg struct {
			in, out, cacheRead, cacheWrite, missingCost int
			cost                                        float64
			calls, toolCalls, errors                    int
		}
		var grand totalsAgg
		modelMap := map[string]*struct {
			provider, model string
			agg             totalsAgg
		}{}
		agentMap := map[string]*totalsAgg{}
		dayMap := map[string]*totalsAgg{}

		if len(buckets) > 0 {
			for _, b := range buckets {
				grand.in += b.InputTokens
				grand.out += b.OutputTokens
				grand.cacheRead += b.CacheRead
				grand.cacheWrite += b.CacheWrite
				grand.cost += b.Cost
				grand.missingCost += b.Unpriced
				grand.calls += b.Calls
				grand.toolCalls += b.ToolCalls
				grand.errors += b.Errors

				mk := b.Provider + "/" + b.Model
				me := modelMap[mk]
				if me == nil {
					me = &struct {
						provider, model string
						agg             totalsAgg
					}{provider: b.Provider, model: b.Model}
					modelMap[mk] = me
				}
				me.agg.in += b.InputTokens
				me.agg.out += b.OutputTokens
				me.agg.cacheRead += b.CacheRead
				me.agg.cacheWrite += b.CacheWrite
				me.agg.cost += b.Cost
				me.agg.missingCost += b.Unpriced
				me.agg.calls += b.Calls

				if b.AgentID != "" {
					ae := agentMap[b.AgentID]
					if ae == nil {
						ae = &totalsAgg{}
						agentMap[b.AgentID] = ae
					}
					ae.in += b.InputTokens
					ae.out += b.OutputTokens
					ae.cacheRead += b.CacheRead
					ae.cacheWrite += b.CacheWrite
					ae.cost += b.Cost
					ae.missingCost += b.Unpriced
					ae.calls += b.Calls
				}

				de := dayMap[b.Date]
				if de == nil {
					de = &totalsAgg{}
					dayMap[b.Date] = de
				}
				de.in += b.InputTokens
				de.out += b.OutputTokens
				de.cacheRead += b.CacheRead
				de.cacheWrite += b.CacheWrite
				de.cost += b.Cost
				de.calls += b.Calls
				de.toolCalls += b.ToolCalls
				de.errors += b.Errors
			}
		} else {
			// Fallback to legacy `usage_stats` when `usage_buckets` has no entries yet.
			rows, err := s.store.ListUsage()
			if err != nil {
				return usage.SessionsUsageResult{}, err
			}
			for _, r := range rows {
				grand.in += r.PromptTokens
				grand.out += r.CompletionTokens
				grand.missingCost += r.Calls
				grand.calls += r.Calls
				mk := r.Provider + "/" + r.Model
				modelMap[mk] = &struct {
					provider, model string
					agg             totalsAgg
				}{
					provider: r.Provider,
					model:    r.Model,
					agg: totalsAgg{
						in: r.PromptTokens, out: r.CompletionTokens,
						missingCost: r.Calls, calls: r.Calls,
					},
				}
			}
		}

		makeTotals := func(a totalsAgg) map[string]any {
			return map[string]any{
				"input":              a.in,
				"output":             a.out,
				"cacheRead":          a.cacheRead,
				"cacheWrite":         a.cacheWrite,
				"totalTokens":        a.in + a.out,
				"totalCost":          a.cost,
				"missingCostEntries": a.missingCost,
			}
		}

		byModel := make([]map[string]any, 0, len(modelMap))
		for _, me := range modelMap {
			byModel = append(byModel, map[string]any{
				"provider": me.provider,
				"model":    me.model,
				"count":    me.agg.calls,
				"totals":   makeTotals(me.agg),
			})
		}
		sort.Slice(byModel, func(i, j int) bool {
			ti := byModel[i]["totals"].(map[string]any)["totalTokens"].(int)
			tj := byModel[j]["totals"].(map[string]any)["totalTokens"].(int)
			return ti > tj
		})

		byAgent := make([]any, 0, len(agentMap))
		agentKeys := make([]string, 0, len(agentMap))
		for aid := range agentMap {
			agentKeys = append(agentKeys, aid)
		}
		sort.Slice(agentKeys, func(i, j int) bool {
			ai, aj := agentMap[agentKeys[i]], agentMap[agentKeys[j]]
			if ai.in+ai.out != aj.in+aj.out {
				return ai.in+ai.out > aj.in+aj.out
			}
			return agentKeys[i] < agentKeys[j]
		})
		for _, aid := range agentKeys {
			byAgent = append(byAgent, map[string]any{
				"agentId": aid,
				"totals":  makeTotals(*agentMap[aid]),
			})
		}

		dayKeys := make([]string, 0, len(dayMap))
		for day := range dayMap {
			dayKeys = append(dayKeys, day)
		}
		sort.Strings(dayKeys)
		daily := make([]any, 0, len(dayKeys))
		for _, day := range dayKeys {
			d := dayMap[day]
			daily = append(daily, map[string]any{
				"date":      day,
				"tokens":    d.in + d.out,
				"cost":      d.cost,
				"messages":  d.calls,
				"toolCalls": d.toolCalls,
				"errors":    d.errors,
			})
		}
		sessCount := len(agentMap)
		if sessCount == 0 {
			sessCount = len(byModel)
		}
		return usage.SessionsUsageResult{
			StartDate:    startDate,
			EndDate:      endDate,
			Totals:       makeTotals(grand),
			CacheStatus:  "fresh",
			SessionCount: sessCount,
			Messages:     map[string]any{"total": grand.calls, "toolCalls": grand.toolCalls, "errors": grand.errors},
			ByAgent:      byAgent,
			ByModel:      byModel,
			Daily:        daily,
		}, nil
	})

	// ---- remaining routes from KAZUSA_ROUTES (clock/characters/location mounted via registerWiredRoutes) ----
	mux.HandleFunc("GET /kazusa/agents", func(w http.ResponseWriter, r *http.Request) {
		// Match messaging/http.ts:637-656: include avatarUrl and only show systemAgent to owner.
		_, isOwner := s.viewerPersonID(r)
		meta := s.loadWorldMeta()
		chars, _ := s.store.ListCharacters()
		agents := make([]map[string]any, 0, len(chars))
		for _, c := range chars {
			if !isOwner && meta.SystemAgent != "" && c.ID == meta.SystemAgent {
				continue
			}
			entry := map[string]any{"id": c.ID, "name": c.Name}
			if ws := s.safeWorkspaceDir(c.ID); ws != "" {
				if av, ok := characters.FindAvatarFile(ws); ok {
					entry["avatarUrl"] = fmt.Sprintf("/kazusa/avatar?id=%s&v=%d", c.ID, av.MtimeMS)
				}
			}
			agents = append(agents, entry)
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"agents": agents})
	})
	mux.HandleFunc("POST /kazusa/sent-picture/send", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID     string   `json:"chatId"`
			SessionKey string   `json:"sessionKey"`
			RequestID  string   `json:"requestId"`
			Picture    string   `json:"picture"`
			PictureID  string   `json:"pictureId"`
			ID         string   `json:"id"`
			Caption    string   `json:"caption"`
			Aloud      bool     `json:"aloud"`
			Members    []string `json:"members"`
			Title      *string  `json:"title"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 32_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		picName := body.Picture
		if picName == "" {
			picName = body.PictureID
		}
		if picName == "" {
			picName = body.ID
		}
		ref, ok := sentpictures.ParseSentPictureName(picName)
		if !ok {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid sent picture id."})
			return
		}
		meta := s.loadWorldMeta()
		viewerID, isOwner := s.viewerPersonID(r)
		sender := viewerID
		if pc := s.playingActorFor(viewerID); pc != nil {
			targetsConsole := false
			if isOwner && meta.SystemAgent != "" {
				targetsConsole = strings.Contains(body.SessionKey, meta.SystemAgent)
				for _, m := range body.Members {
					if m == meta.SystemAgent {
						targetsConsole = true
						break
					}
				}
			}
			if !targetsConsole {
				sender = pc.ID
			}
		}
		if body.RequestID == "" {
			body.RequestID = fmt.Sprintf("pic-%d", time.Now().UnixNano())
		}
		_, _, simSec := s.world.State()
		simMS := int64(simSec * 1000)
		captionText := strings.TrimSpace(body.Caption)
		// Match messaging/http.ts:514-571: call AI vision describer for the picture text, and send caption as a follow-up message.
		text := captionText
		if s.picDescriber != nil {
			if desc, derr := s.picDescriber.Describe(r.Context(), ref, captionText); derr == nil && strings.TrimSpace(desc) != "" {
				text = strings.TrimSpace(desc)
			}
		}
		if text == "" {
			text = "sent a picture"
		}
		chatID := body.ChatID
		sessionKey := strings.TrimSpace(body.SessionKey)
		if sessionKey == "" && len(body.Members) == 0 && !body.Aloud && chatID != "" {
			sessionKey = s.canonicalSendSessionKey(sender, chatID)
		}
		titleStr := ""
		if body.Title != nil {
			titleStr = *body.Title
		}
		if s.msgSvc != nil {
			cleanMembers := make([]string, 0, len(body.Members))
			for _, m := range body.Members {
				if m = strings.TrimSpace(m); m != "" && m != sender && m != "owner" {
					cleanMembers = append(cleanMembers, m)
				}
			}
			res, err := s.msgSvc.Send(sender, s.actorName(sender), messaging.SendRequest{
				RequestID:  body.RequestID,
				SessionKey: sessionKey,
				Members:    cleanMembers,
				Title:      titleStr,
				Aloud:      body.Aloud,
				Type:       "picture",
				Picture:    picName,
				Text:       text,
			}, s.allRosterMap(), true)
			if err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			status := res.Status
			if status == "" {
				status = "delivered"
			}
			msgObj := map[string]any{
				"id": res.Message.ID, "requestId": res.Message.RequestID, "sequence": res.Message.Sequence,
				"senderId": res.Message.SenderID, "senderName": res.Message.SenderName,
				"text": res.Message.Text, "type": "picture",
				"picture":   map[string]string{"url": sentpictures.SentPictureURL(ref)},
				"timestamp": res.Message.Timestamp,
			}
			aud := s.msgSvc.MembersOf(res.ChatID)
			if len(aud) == 0 {
				aud = []string{sender}
			}
			s.world.Broadcast("message.sent", aud, map[string]any{"chatId": res.ChatID, "message": msgObj})
			resp := map[string]any{
				"chatId": res.ChatID, "sessionKey": res.SessionKey, "message": msgObj, "status": status,
			}
			// Send caption as a separate follow-up message (`requestId + ":caption"`) matching messaging/http.ts:547-565.
			if captionText != "" {
				if capRes, cerr := s.msgSvc.Send(sender, s.actorName(sender), messaging.SendRequest{
					RequestID:  body.RequestID + ":caption",
					SessionKey: res.SessionKey,
					Text:       captionText,
				}, s.allRosterMap(), true); cerr == nil {
					capObj := map[string]any{
						"id": capRes.Message.ID, "requestId": capRes.Message.RequestID, "sequence": capRes.Message.Sequence,
						"senderId": capRes.Message.SenderID, "senderName": capRes.Message.SenderName,
						"text": capRes.Message.Text, "timestamp": capRes.Message.Timestamp,
					}
					s.world.Broadcast("message.sent", aud, map[string]any{"chatId": res.ChatID, "message": capObj})
					resp["caption"] = capObj
				}
			}
			if isOwner {
				ms.Reach("firstOwnerMessage")
			}
			// Wake AI recipients of the sent picture.
			s.recordMessageFamiliarity(sender, aud, simMS)
			if s.perception != nil {
				for _, m := range aud {
					if m == sender || isUserID(m) {
						continue
					}
					sk := s.canonicalSendSessionKey(m, res.ChatID)
					s.perception.Receive(m, perception.PendingItem{
						ID: res.Message.ID, SessionKey: sk, Sender: sender, SenderName: s.actorName(sender),
						Text: text, Timestamp: simMS, ByPlayer: sender != meta.UserID, OneToOne: len(aud) <= 2,
					})
					go s.perception.Drain(m)
				}
			}
			httphelper.SendJSON(w, http.StatusOK, resp)
			return
		}
		if chatID == "" {
			chatID = "direct:general"
		}
		if sessionKey == "" {
			sessionKey = "agent:owner:chat:" + chatID
		}
		seq, err := s.store.AppendMessage(simSec, chatID, sender, text)
		if err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		msgObj := map[string]any{
			"id": fmt.Sprintf("msg-%d", seq), "requestId": body.RequestID, "sequence": seq,
			"senderId": sender, "senderName": s.actorName(sender), "text": text, "type": "picture",
			"picture":   map[string]string{"url": sentpictures.SentPictureURL(ref)},
			"timestamp": int64(simSec * 1000),
		}
		s.world.Broadcast("message.sent", []string{sender}, map[string]any{"chatId": chatID, "message": msgObj})
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"chatId": chatID, "sessionKey": sessionKey, "message": msgObj, "status": "delivered",
		})
	})
	mux.HandleFunc("POST /kazusa/typing", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SessionKey string `json:"sessionKey"`
			IsTyping   bool   `json:"isTyping"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 8_000); err == nil && s.msgSvc != nil && body.SessionKey != "" {
			meta := s.loadWorldMeta()
			viewerID, isOwner := s.viewerPersonID(r)
			actor := viewerID
			if pc := s.playingActorFor(viewerID); pc != nil && (!isOwner || meta.SystemAgent == "" || !strings.Contains(body.SessionKey, meta.SystemAgent)) {
				actor = pc.ID
			}
			_ = s.msgSvc.SetTyping(actor, s.actorName(actor), body.SessionKey, body.IsTyping, "typing")
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"success": true})
	})
	// Embedding model routes (`GET /kazusa/models/embedding` & `POST /kazusa/models/embedding/select`)
	// are mounted by `EmbeddingModelsService.RegisterHTTP` in `routes_full.go`.
}

func mustHead(p string) []byte {
	f, err := os.Open(p)
	if err != nil {
		return nil
	}
	defer f.Close()
	buf := make([]byte, 32)
	n, _ := f.Read(buf)
	return buf[:n]
}
