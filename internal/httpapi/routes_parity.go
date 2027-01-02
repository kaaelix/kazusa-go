package httpapi

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/bridges"
	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/editor"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/machine"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/f1yingbanana/kazusa-go/internal/sentpictures"
	"github.com/f1yingbanana/kazusa-go/internal/usage"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

// registerParityRoutes mounts the remaining KAZUSA_ROUTES endpoints so all 102 routes
// are live under /kazusa/* matching @kazusa/client Zod wire shapes.
func (s *Server) registerParityRoutes(mux *http.ServeMux) {
	ms := s.milestonesMgr()
	modelSel := s.selectionStore()
	machWatch := s.machineWatch()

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
			entry := map[string]any{"platform": "discord", "chatId": chatID, "channelId": chID}
			if s.msgSvc != nil && !s.msgSvc.HasChat(chatID) {
				entry["problem"] = bridges.MissingChatMsg
			}
			if s.discord != nil && s.discord.Core() != nil {
				if note := s.discord.Core().NoteOf(chatID); note != "" && entry["problem"] == nil {
					entry["problem"] = note
				}
			}
			if connected && s.discord != nil {
				var chk bridges.ChannelCheck
				if s.discord.Core() != nil {
					chk = s.discord.Core().CheckCached(chatID, chID, 15*time.Second)
				} else {
					chk = s.discord.Check(chID)
				}
				if chk.Name != "" {
					entry["channelName"] = chk.Name
				}
				if chk.Server != "" {
					entry["server"] = chk.Server
				}
				if chk.Problem != "" && entry["problem"] == nil {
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
			if s.discord != nil {
				s.discord.Stop()
			}
			httphelper.SendJSON(w, http.StatusOK, buildBridgesResp())
			return
		}
		_ = s.store.SetWorldJSON("discord_bot_token", tok)
		if s.discord == nil {
			resp := buildBridgesResp()
			if dc, ok := resp["discord"].(map[string]any); ok {
				dc["status"] = map[string]any{"state": "failed", "error": "discord bridge unavailable"}
			}
			httphelper.SendJSON(w, http.StatusOK, resp)
			return
		}
		if err := s.discord.Start(tok); err != nil {
			resp := buildBridgesResp()
			if dc, ok := resp["discord"].(map[string]any); ok {
				dc["status"] = map[string]any{"state": "failed", "error": err.Error()}
			}
			httphelper.SendJSON(w, http.StatusOK, resp)
			return
		}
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
		s.bridgeLinkMu.Lock()
		defer s.bridgeLinkMu.Unlock()
		if body.ChannelID == nil || strings.TrimSpace(*body.ChannelID) == "" {
			if s.discord != nil {
				_ = s.discord.UnlinkChat(chatID)
			}
		} else {
			chID := strings.TrimSpace(*body.ChannelID)
			if !bridges.ValidChannelID(chID) {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "A Discord channel ID is 17 to 20 digits."})
				return
			}
			if !strings.HasPrefix(chatID, "group:") && !strings.HasPrefix(chatID, "direct:") {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Only group or direct chats can be linked to Discord."})
				return
			}
			if s.msgSvc != nil && !s.msgSvc.HasChat(chatID) {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Chat not found."})
				return
			}
			if s.discord != nil {
				if st := s.discord.Status(); st["connected"] != true {
					httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "Connect a Discord bot token first."})
					return
				}
				for existingChat, existingCh := range s.discord.LinksByChat() {
					if existingCh == chID && existingChat != chatID {
						httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "That channel is already linked to another chat."})
						return
					}
				}
				if chk := s.discord.Check(chID); chk.Problem != "" {
					httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": chk.Problem})
					return
				}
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
			s.userSettingsMu.Lock()
			cur := s.userSettings.Get(viewerID)
			cur.Discord = nil
			s.userSettings.Set(viewerID, cur)
			s.userSettingsMu.Unlock()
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

	// ---- general world settings (backed by world package.json when present + SQLite mirror) ----
	worldCastIDs := func() []string {
		chars, _ := s.store.ListCharacters()
		out := make([]string, 0, len(chars))
		for _, c := range chars {
			out = append(out, c.ID)
		}
		return out
	}
	readGeneral := func() map[string]any {
		wr := s.worldRootDir()
		if wr != "" {
			if wp, ok := world.ReadWorldPackage(wr); ok {
				gs := world.GeneralOf(wp, worldCastIDs(), wr)
				// Also include any pictures in worldPicDir if package.json didn't declare them.
				if entries, ok := core.ReadPictures(worldPicDir); ok {
					for _, pe := range entries {
						if (pe.Name == "cover" || pe.Name == "avatar") && gs.Pictures[pe.Name] == "" {
							if _, _, safe := core.PictureBehind(pe.File); safe {
								gs.Pictures[pe.Name] = core.PictureVersion(pe.ModifiedMS)
							}
						}
					}
				}
				var m map[string]any
				b, _ := json.Marshal(gs)
				_ = json.Unmarshal(b, &m)
				return m
			}
		}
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
			"defaultStartDate":     nullStr("defaultStartDate", meta.DefaultStartDate),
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
		// Always validate patch via `world.ApplyGeneral` (`world/general.ts`), even when package.json is absent.
		var change world.GeneralChange
		if v, ok := patch["displayName"].(string); ok {
			change.DisplayName = &v
		}
		if v, ok := patch["description"].(string); ok {
			change.Description = &v
		}
		if v, ok := patch["systemAgent"]; ok {
			change.HasSystemAgent = true
			if sv, ok := v.(string); ok && sv != "" {
				change.SystemAgent = &sv
			}
		}
		if v, ok := patch["language"]; ok {
			change.HasLanguage = true
			if sv, ok := v.(string); ok && sv != "" {
				change.Language = &sv
			}
		}
		if v, ok := patch["defaultUserCharacter"]; ok {
			change.HasDefaultUserChar = true
			if sv, ok := v.(string); ok && sv != "" {
				change.DefaultUserCharacter = &sv
			}
		}
		if v, ok := patch["defaultGroups"].([]any); ok {
			arr := make([]string, 0, len(v))
			for _, x := range v {
				if sx, ok := x.(string); ok {
					arr = append(arr, sx)
				}
			}
			change.HasDefaultGroups = true
			change.DefaultGroups = arr
		}
		if v, ok := patch["defaultCharacters"].([]any); ok {
			arr := make([]string, 0, len(v))
			for _, x := range v {
				if sx, ok := x.(string); ok {
					arr = append(arr, sx)
				}
			}
			change.HasDefaultCharacters = true
			change.DefaultCharacters = arr
		}
		if v, ok := patch["defaultStartDate"]; ok {
			change.HasDefaultStartDate = true
			if sv, ok := v.(string); ok && sv != "" {
				change.DefaultStartDate = &sv
			}
		}
		var played []string
		if s.stage != nil {
			for _, c := range worldCastIDs() {
				if st := s.stage.Get(c); st.PlayedBy != "" {
					played = append(played, c)
				}
			}
		}
		playingID := ""
		if pc := s.playingActorFor("owner"); pc != nil {
			playingID = pc.ID
		}
		pkgPath := ""
		var rawPkg map[string]any
		hasPkgFile := false
		if wr := s.worldRootDir(); wr != "" {
			pkgPath = filepath.Join(wr, "package.json")
			if rawBytes, err := os.ReadFile(pkgPath); err == nil {
				if json.Unmarshal(rawBytes, &rawPkg) == nil {
					hasPkgFile = true
				}
			}
		}
		if rawPkg == nil {
			rawPkg = map[string]any{"kazusa": readGeneral()}
		}
		nextPkg, aerr := world.ApplyGeneral(rawPkg, change, worldCastIDs(), playingID, played)
		if aerr != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": aerr.Error()})
			return
		}
		if hasPkgFile && pkgPath != "" {
			if outBytes, merr := json.MarshalIndent(nextPkg, "", "  "); merr == nil {
				if werr := editor.WriteWhole(pkgPath, append(outBytes, '\n')); werr != nil {
					httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": werr.Error()})
					return
				}
			}
		}
		cur := readGeneral()
		for _, k := range []string{"displayName", "description", "systemAgent", "language", "defaultUserCharacter", "defaultGroups", "defaultCharacters", "defaultStartDate"} {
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
		if wr := s.worldRootDir(); wr != "" {
			if wp, ok := world.ReadWorldPackage(wr); ok {
				if file, ct, ok := world.WorldPicture(wr, wp, kind); ok && httphelper.SendPicture(w, file, ct) {
					return
				}
			}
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
		picTargetDir := worldPicDir
		if wr := s.worldRootDir(); wr != "" {
			picTargetDir = filepath.Join(wr, "shared")
		}
		if _, err := editor.PutPicture(picTargetDir, kind, data, ext); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if wr := s.worldRootDir(); wr != "" {
			pkgPath := filepath.Join(wr, world.WorldPackageFile)
			if rawPkg, rerr := os.ReadFile(pkgPath); rerr == nil {
				var doc map[string]any
				if json.Unmarshal(rawPkg, &doc) == nil {
					kz, _ := doc["kazusa"].(map[string]any)
					if kz == nil {
						kz = map[string]any{}
						doc["kazusa"] = kz
					}
					kz[kind] = "shared/" + kind + "." + ext
					if b, merr := json.MarshalIndent(doc, "", "  "); merr == nil {
						_ = editor.WriteWhole(pkgPath, append(b, '\n'))
					}
				}
			}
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
		if wr := s.worldRootDir(); wr != "" {
			editor.RemovePicture(filepath.Join(wr, "shared"), kind)
			pkgPath := filepath.Join(wr, world.WorldPackageFile)
			if rawPkg, rerr := os.ReadFile(pkgPath); rerr == nil {
				var doc map[string]any
				if json.Unmarshal(rawPkg, &doc) == nil {
					if kz, ok := doc["kazusa"].(map[string]any); ok {
						delete(kz, kind)
						if b, merr := json.MarshalIndent(doc, "", "  "); merr == nil {
							_ = editor.WriteWhole(pkgPath, append(b, '\n'))
						}
					}
				}
			}
		}
		httphelper.SendJSON(w, http.StatusOK, readGeneral())
	})

	// ---- models & thinking (live discovery + thinkingLevels + 404/409 parity with models/http.ts) ----
	type discoveredProvCache struct {
		models  []providers.CustomModel
		expires time.Time
	}
	var discMu sync.Mutex
	discCache := make(map[string]discoveredProvCache)
	discClient := &http.Client{Timeout: 2500 * time.Millisecond}

	thinkingLevelsFor := func(reported []models.ThinkingOption) []models.ThinkingOption {
		if len(reported) > 0 {
			return reported
		}
		return []models.ThinkingOption{}
	}

	discoverModelsFor := func(ctx context.Context, provID, baseURL, apiKey string, refresh bool) []providers.CustomModel {
		if baseURL == "" || provID == "typesafe" || provID == "speechcpp" || provID == "elevenlabs" {
			return nil
		}
		keySum := sha256.Sum256([]byte(apiKey))
		cacheKey := provID + "|" + baseURL + "|" + hex.EncodeToString(keySum[:])
		if !refresh {
			discMu.Lock()
			ent, ok := discCache[cacheKey]
			discMu.Unlock()
			if ok && time.Now().Before(ent.expires) {
				return ent.models
			}
		}
		lctx, cancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		defer cancel()
		res := providers.LookUp(lctx, baseURL, apiKey, discClient)
		var chat []providers.CustomModel
		if res.Problem == "" {
			for _, m := range res.Models {
				if m.Use == "chat" {
					chat = append(chat, m)
				}
			}
		}
		discMu.Lock()
		discCache[cacheKey] = discoveredProvCache{models: chat, expires: time.Now().Add(5 * time.Minute)}
		discMu.Unlock()
		return chat
	}

	knownModelScope := func(agentID string, w http.ResponseWriter) bool {
		if agentID == "" {
			return true
		}
		if s.castRosterMap()[agentID] {
			return true
		}
		cIDs := s.consoleIDs()
		if agentID == cIDs.Agent || agentID == cIDs.Member || agentID == s.loadWorldMeta().SystemAgent {
			return true
		}
		httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown agent: " + agentID + "."})
		return false
	}

	buildModelsCatalog := func(ctx context.Context, agentID string, refresh bool) (map[string]any, []models.ModelOption, string) {
		eff := modelSel.Read(agentID)
		rawModels := make([]models.RawModel, 0, 16)
		provOutcomes := make([]models.ProviderOutcome, 0, 16)
		seenRef := make(map[string]bool)
		seenProv := make(map[string]bool)
		configured := ""
		boolPtr := func(v bool) *bool { return &v }
		addRaw := func(prov, id, name string, avail bool, ctxWin int, lvls []models.ThinkingOption, defThink string) {
			ref := prov + "/" + id
			if seenRef[ref] || id == "" {
				return
			}
			seenRef[ref] = true
			if name == "" {
				name = id
			}
			rawModels = append(rawModels, models.RawModel{
				ID:              id,
				Name:            name,
				Provider:        prov,
				Available:       boolPtr(avail),
				ContextWindow:   ctxWin,
				Reasoning:       len(lvls) > 0,
				ThinkingLevels:  lvls,
				ThinkingDefault: defThink,
			})
		}

		// 1. Environment default provider (e.g. sera/gemini).
		if s.cfg.DefaultProv != "" && s.cfg.DefaultModel != "" {
			avail := s.cfg.DefaultKey != "" || s.cfg.DefaultBaseURL != ""
			status := "unavailable"
			if avail {
				status = "ready"
			}
			seenProv[s.cfg.DefaultProv] = true
			provOutcomes = append(provOutcomes, models.ProviderOutcome{Provider: s.cfg.DefaultProv, Status: status})
			addRaw(s.cfg.DefaultProv, s.cfg.DefaultModel, s.cfg.DefaultModel, avail, 0, thinkingLevelsFor(nil), "")
			if avail && s.cfg.DefaultBaseURL != "" {
				for _, dm := range discoverModelsFor(ctx, s.cfg.DefaultProv, s.cfg.DefaultBaseURL, s.cfg.DefaultKey, refresh) {
					addRaw(s.cfg.DefaultProv, dm.ID, dm.Name, true, dm.ContextWindow, thinkingLevelsFor(dm.ThinkingLevels), dm.ThinkingDefault)
				}
			}
		}

		// 2. Builtin catalog providers (sorted deterministically; live-discover connected ones).
		builtinIDs := make([]string, 0, len(providers.BuiltinCatalog))
		for id := range providers.BuiltinCatalog {
			builtinIDs = append(builtinIDs, id)
		}
		sort.Strings(builtinIDs)
		type connectedProv struct {
			id      string
			spec    providers.ProviderSpec
			baseURL string
			apiKey  string
		}
		var connected []connectedProv
		var worldAddrs map[string]string
		_ = s.store.GetWorldJSON("provider_addresses", &worldAddrs)
		for _, id := range builtinIDs {
			spec := providers.BuiltinCatalog[id]
			apiKey, customURL, _, hasKey := s.store.GetProviderKey(id)
			if !hasKey {
				if envK := providerEnvAPIKey(id); envK != "" {
					apiKey = envK
					hasKey = true
				}
			}
			if customURL == "" && worldAddrs != nil {
				customURL = strings.TrimSpace(worldAddrs[id])
			}
			if !hasKey && customURL != "" {
				hasKey = true
			}
			status := "unavailable"
			if hasKey {
				status = "ready"
			}
			if !seenProv[id] {
				seenProv[id] = true
				provOutcomes = append(provOutcomes, models.ProviderOutcome{Provider: id, Status: status})
			}
			if hasKey {
				bURL := strings.TrimSpace(customURL)
				if bURL == "" {
					bURL = spec.BaseURL
				}
				connected = append(connected, connectedProv{id: id, spec: spec, baseURL: bURL, apiKey: apiKey})
			}
		}
		discResults := make([][]providers.CustomModel, len(connected))
		if len(connected) > 0 {
			var wg sync.WaitGroup
			for i, cp := range connected {
				if !refresh {
					discMu.Lock()
					ent, ok := discCache[cp.id+"|"+cp.baseURL]
					discMu.Unlock()
					if ok && time.Now().Before(ent.expires) {
						discResults[i] = ent.models
						continue
					}
				}
				// Cold discovery runs even without ?refresh=1 (`models/http.ts:288-298`).
				wg.Add(1)
				go func(idx int, c connectedProv) {
					defer wg.Done()
					discResults[idx] = discoverModelsFor(ctx, c.id, c.baseURL, c.apiKey, refresh)
				}(i, cp)
			}
			wg.Wait()
		}
		for i, cp := range connected {
			defID := cp.spec.DefaultModel
			if strings.HasPrefix(defID, cp.id+"/") {
				defID = strings.TrimPrefix(defID, cp.id+"/")
			}
			addRaw(cp.id, defID, defID, true, 0, thinkingLevelsFor(nil), "")
			for _, dm := range discResults[i] {
				addRaw(cp.id, dm.ID, dm.Name, true, dm.ContextWindow, thinkingLevelsFor(dm.ThinkingLevels), dm.ThinkingDefault)
			}
		}

		// 3. Custom providers' chat models.
		var customProvs []providers.CustomProvider
		_ = s.store.GetWorldJSON("custom_providers", &customProvs)
		customIDs := make([]string, 0, len(customProvs))
		for _, cp := range customProvs {
			customIDs = append(customIDs, cp.ID)
			k, u, _, hasKey := s.store.GetProviderKey(cp.ID)
			avail := (hasKey && (k != "" || u != "")) || strings.TrimSpace(cp.Address) != ""
			st := "unavailable"
			if avail {
				st = "ready"
			}
			if !seenProv[cp.ID] {
				seenProv[cp.ID] = true
				provOutcomes = append(provOutcomes, models.ProviderOutcome{Provider: cp.ID, Status: st})
			}
			for _, m := range cp.Models {
				if m.Use != "chat" {
					continue
				}
				lvls := thinkingLevelsFor(m.ThinkingLevels)
				addRaw(cp.ID, m.ID, m.Name, avail, m.ContextWindow, lvls, m.ThinkingDefault)
			}
		}

		catalog := models.CatalogModels(models.ModelsListPayload{
			Models:           rawModels,
			ProviderOutcomes: provOutcomes,
		}, nil)
		if catalog == nil {
			catalog = []models.ModelOption{}
		}
		// Derive and persist world/console starting model (`models/starting.ts`, `models/http.ts:320-348`).
		isConsoleAgent := s.isConsoleAgentID(agentID)
		cands := make([]models.Candidate, 0, len(catalog))
		for _, opt := range catalog {
			if opt.Available {
				cands = append(cands, models.Candidate{
					Ref: opt.Ref, Provider: opt.Provider, ID: opt.ID, Name: opt.Name, Available: true,
				})
			}
		}
		var worldStarting, consoleStarting string
		_ = s.store.GetWorldJSON("model_starting", &worldStarting)
		_ = s.store.GetWorldJSON("model_starting_console", &consoleStarting)
		if agentID == "" && len(cands) > 0 {
			mCfg := s.pluginModelsConfig()
			if worldStarting == "" {
				if startRef := models.StartingModel(cands, mCfg, "chat", customIDs); startRef != "" {
					worldStarting = startRef
					_ = s.store.SetWorldJSON("model_starting", worldStarting)
				}
			}
			if consoleStarting == "" {
				if cRef := models.StartingModel(cands, mCfg, "console", customIDs); cRef != "" {
					consoleStarting = cRef
					_ = s.store.SetWorldJSON("model_starting_console", consoleStarting)
				}
			}
		}
		if configured == "" {
			if isConsoleAgent && consoleStarting != "" {
				configured = consoleStarting
			} else if worldStarting != "" {
				configured = worldStarting
			} else if len(cands) > 0 {
				configured = cands[0].Ref
			}
		}
		ownModel := ""
		if agentID != "" {
			ownModel = modelSel.Overrides(agentID).Model
		}
		current := ownModel
		if current == "" && isConsoleAgent && consoleStarting != "" {
			current = consoleStarting
		}
		if current == "" {
			current = eff.Model
		}
		if current == "" {
			current = configured
		}
		resp := map[string]any{
			"models":    catalog,
			"providers": provOutcomes,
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
		if current != "" {
			resp["current"] = current
		}
		if configured != "" {
			resp["configured"] = configured
		}
		if eff.Thinking != "" {
			resp["thinking"] = eff.Thinking
		}
		return resp, catalog, current
	}

	mux.HandleFunc("GET /kazusa/models", func(w http.ResponseWriter, r *http.Request) {
		agentID := r.URL.Query().Get("agentId")
		if !knownModelScope(agentID, w) {
			return
		}
		refresh := r.URL.Query().Has("refresh")
		resp, _, _ := buildModelsCatalog(r.Context(), agentID, refresh)
		httphelper.SendJSON(w, http.StatusOK, resp)
	})
	mux.HandleFunc("POST /kazusa/model", func(w http.ResponseWriter, r *http.Request) {
		// Strict parity with `ModelSelectPayloadSchema` (`packages/client/src/index.ts:1643-1646`).
		var raw map[string]json.RawMessage
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16_000))
		if err := dec.Decode(&raw); err != nil || raw == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		for k := range raw {
			if k != "agentId" && k != "ref" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Unknown field: " + k + "."})
				return
			}
		}
		refRaw, hasRef := raw["ref"]
		if !hasRef {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "ref is required (string or null)."})
			return
		}
		agentID := ""
		if aRaw, hasAgent := raw["agentId"]; hasAgent {
			if err := json.Unmarshal(aRaw, &agentID); err != nil || strings.TrimSpace(agentID) == "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "agentId must be a non-empty string."})
				return
			}
		}
		if !knownModelScope(agentID, w) {
			return
		}
		target := ""
		clearModel := false
		if strings.TrimSpace(string(refRaw)) == "null" {
			clearModel = true
		} else {
			if err := json.Unmarshal(refRaw, &target); err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "ref must be a model ref string or null."})
				return
			}
			if _, _, ok := models.SplitModelRef(target); !ok {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "ref must look like provider/model."})
				return
			}
		}
		if !clearModel {
			_, catalog, _ := buildModelsCatalog(r.Context(), agentID, false)
			var found *models.ModelOption
			for i := range catalog {
				if catalog[i].Ref == target {
					found = &catalog[i]
					break
				}
			}
			if found == nil {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": target + " isn't in the model catalog."})
				return
			}
			if !found.Available {
				reason := found.UnavailableReason
				if reason == "" {
					reason = "unavailable"
				}
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": found.Name + " can't run yet: " + reason + "."})
				return
			}
		}
		patch := models.ModelSelection{Model: target}
		if _, err := modelSel.UpdateWithClears(agentID, patch, clearModel, false); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		_, _, cur := buildModelsCatalog(r.Context(), agentID, false)
		out := map[string]any{}
		if agentID != "" {
			out["agentId"] = agentID
		}
		if cur != "" {
			out["current"] = cur
		}
		httphelper.SendJSON(w, http.StatusOK, out)
	})
	validThinking := map[string]bool{
		"off": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "adaptive": true, "max": true,
	}
	mux.HandleFunc("POST /kazusa/thinking", func(w http.ResponseWriter, r *http.Request) {
		// Strict parity with `ThinkingSelectPayloadSchema` (`packages/client/src/index.ts:1656-1659`).
		var raw map[string]json.RawMessage
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16_000))
		if err := dec.Decode(&raw); err != nil || raw == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON body."})
			return
		}
		for k := range raw {
			if k != "agentId" && k != "level" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Unknown field: " + k + "."})
				return
			}
		}
		lvlRaw, hasLevel := raw["level"]
		if !hasLevel {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "level is required (string or null)."})
			return
		}
		agentID := ""
		if aRaw, hasAgent := raw["agentId"]; hasAgent {
			if err := json.Unmarshal(aRaw, &agentID); err != nil || strings.TrimSpace(agentID) == "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "agentId must be a non-empty string."})
				return
			}
		}
		if !knownModelScope(agentID, w) {
			return
		}
		level := ""
		clearThinking := false
		if strings.TrimSpace(string(lvlRaw)) == "null" {
			clearThinking = true
		} else {
			if err := json.Unmarshal(lvlRaw, &level); err != nil || !validThinking[level] {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid thinking level."})
				return
			}
		}
		if !clearThinking {
			_, catalog, cur := buildModelsCatalog(r.Context(), agentID, false)
			var curOpt *models.ModelOption
			for i := range catalog {
				if catalog[i].Ref == cur {
					curOpt = &catalog[i]
					break
				}
			}
			if curOpt == nil {
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "The current model isn't in this agent's catalog."})
				return
			}
			supported := false
			for _, lv := range curOpt.ThinkingLevels {
				if lv.ID == level {
					supported = true
					break
				}
			}
			if !supported {
				name := curOpt.Alias
				if name == "" {
					name = curOpt.Name
				}
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": name + " can't think at \"" + level + "\"."})
				return
			}
		}
		patch := models.ModelSelection{Thinking: level}
		if _, err := modelSel.UpdateWithClears(agentID, patch, false, clearThinking); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		eff := modelSel.Read(agentID)
		out := map[string]any{}
		if agentID != "" {
			out["agentId"] = agentID
		}
		if eff.Thinking != "" {
			out["thinking"] = eff.Thinking
		}
		httphelper.SendJSON(w, http.StatusOK, out)
	})

	// ---- voices ----
	readVoiceSettings := s.readVoiceSettingsMap
	voiceCatalogCache := voices.NewCatalogCache(10 * time.Minute)
	var scCacheMu sync.Mutex
	var scCacheAddr, scCacheKey string
	var scCacheAt time.Time
	var scCacheCats []voices.CatalogModel
	var scCacheHeld *voices.HeldModel
	var scCacheErr error
	readSpeechCppCached := func(ctx context.Context, addr, key string, fresh bool) ([]voices.CatalogModel, *voices.HeldModel, error) {
		scCacheMu.Lock()
		if !fresh && scCacheAddr == addr && scCacheKey == key && time.Since(scCacheAt) < 15*time.Second {
			c, h, e := scCacheCats, scCacheHeld, scCacheErr
			scCacheMu.Unlock()
			return c, h, e
		}
		scCacheMu.Unlock()
		c, h, e := voices.ReadSpeechCpp(ctx, addr, key, nil)
		scCacheMu.Lock()
		scCacheAddr, scCacheKey, scCacheAt, scCacheCats, scCacheHeld, scCacheErr = addr, key, time.Now(), c, h, e
		scCacheMu.Unlock()
		return c, h, e
	}
	var elVoicesMu sync.Mutex
	var elVoicesKey string
	var elVoicesAt time.Time
	var elVoicesList []voices.VoiceOption
	fetchElevenVoicesCached := func(ctx context.Context, key string) ([]voices.VoiceOption, error) {
		elVoicesMu.Lock()
		if elVoicesKey == key && time.Since(elVoicesAt) < 10*time.Minute && len(elVoicesList) > 0 {
			cp := append([]voices.VoiceOption(nil), elVoicesList...)
			elVoicesMu.Unlock()
			return cp, nil
		}
		elVoicesMu.Unlock()
		list, err := voices.FetchElevenLabsVoices(ctx, key, nil)
		if err == nil {
			elVoicesMu.Lock()
			elVoicesKey, elVoicesAt, elVoicesList = key, time.Now(), append([]voices.VoiceOption(nil), list...)
			elVoicesMu.Unlock()
		}
		return list, err
	}
	listVoiceModels := func(ctx context.Context) ([]voices.VoiceModelOption, map[string]int, int, string, *voices.HeldModel) {
		opts := make([]voices.VoiceModelOption, 0, 8)
		var speechDown string
		var speechHeld *voices.HeldModel
		// 1. Local/remote speech.cpp server (`voices/speech-cpp.ts`) when connected under Providers.
		scAddr, scKey := s.voiceProviderConfig("speechcpp")
		if strings.TrimSpace(scAddr) != "" || strings.TrimSpace(scKey) != "" {
			addr := strings.TrimSpace(scAddr)
			if addr == "" {
				addr = "http://127.0.0.1:8080"
			}
			cats, held, rerr := readSpeechCppCached(ctx, addr, scKey, false)
			if rerr != nil {
				speechDown = addr
			} else {
				speechHeld = held
				for _, m := range cats {
					var own *voices.HeldModel
					if held != nil && held.Name == m.Name {
						own = held
					}
					langs := m.Languages
					clone := m.Clone
					presets := false
					describe := false
					if own != nil {
						if len(own.Languages) > 0 {
							langs = own.Languages
						}
						clone = own.Clone
						presets = len(own.Voices) > 0
						for _, optName := range own.Options {
							if optName == "voice_caption" {
								describe = true
								break
							}
						}
					}
					opts = append(opts, voices.VoiceModelOption{
						Ref:       "speechcpp/" + m.Name,
						Provider:  "speechcpp",
						Name:      m.Name,
						Available: true,
						Languages: langs,
						Presets:   presets,
						Clone:     clone,
						Describe:  describe,
					})
				}
			}
		}
		// 2. ElevenLabs live model catalog (`voices/elevenlabs.ts:50-64`) when configured.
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
		// 3. OpenRP live speech models (`voices/openrp.ts:33-65`) when configured.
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
		// 4. OpenAI built-in TTS options (listed even when unconfigured with `missing-auth`, matching `voices/register.ts`).
		oaiKey, _, _, oaiOK := s.store.GetProviderKey("openai")
		oaiAvail := (oaiOK && strings.TrimSpace(oaiKey) != "") || strings.TrimSpace(os.Getenv("OPENAI_API_KEY")) != ""
		oaiOpt := voices.VoiceModelOption{
			Ref:       "openai/gpt-4o-mini-tts",
			Provider:  "openai",
			Name:      "GPT-4o Mini TTS",
			Available: oaiAvail,
			Presets:   true,
			Clone:     false,
			Describe:  false,
		}
		if !oaiAvail {
			oaiOpt.UnavailableReason = "missing-auth"
		}
		opts = append(opts, oaiOpt)
		// 5. Google Gemini native TTS option.
		gKey, _, _, gOK := s.store.GetProviderKey("google")
		gAvail := (gOK && strings.TrimSpace(gKey) != "") || strings.TrimSpace(os.Getenv("GOOGLE_API_KEY")) != ""
		gOpt := voices.VoiceModelOption{
			Ref:       "google/gemini-2.5-flash-preview-tts",
			Provider:  "google",
			Name:      "Gemini 2.5 Flash TTS",
			Available: gAvail,
			Presets:   true,
			Clone:     false,
			Describe:  false,
		}
		if !gAvail {
			gOpt.UnavailableReason = "missing-auth"
		}
		opts = append(opts, gOpt)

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
		return opts, voiced, withVoice, speechDown, speechHeld
	}
	voiceModelsResponse := func(ctx context.Context) map[string]any {
		sel := s.readModelSelection()
		opts, voiced, withVoice, down, _ := listVoiceModels(ctx)
		resp := map[string]any{"options": opts, "voiced": voiced, "withVoice": withVoice}
		picked := strings.TrimSpace(sel.Voice)
		if picked != "" && picked != "off" {
			resp["picked"] = picked
			var found *voices.VoiceModelOption
			for i := range opts {
				if opts[i].Ref == picked {
					found = &opts[i]
					break
				}
			}
			if found != nil && found.Available {
				resp["current"] = picked
			} else {
				prov, _, _ := strings.Cut(picked, "/")
				if prov == "speechcpp" || prov == "speech-cpp" {
					if down != "" {
						shown := strings.TrimPrefix(strings.TrimPrefix(down, "https://"), "http://")
						resp["problem"] = fmt.Sprintf("speech.cpp isn't answering at %s. Start it again and voices come back.", shown)
					} else {
						resp["problem"] = "speech.cpp isn't connected. Connect it under Providers."
					}
				} else {
					resp["problem"] = fmt.Sprintf("%s isn't offered any more. Pick another voice model.", picked)
				}
			}
		}
		return resp
	}
	mux.HandleFunc("GET /kazusa/models/voice", func(w http.ResponseWriter, r *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, voiceModelsResponse(r.Context()))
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
		if ref != "" && ref != "off" {
			opts, _, _, _, held := listVoiceModels(r.Context())
			var chosen *voices.VoiceModelOption
			for i := range opts {
				if opts[i].Ref == ref {
					chosen = &opts[i]
					break
				}
			}
			prov, modelName, _ := strings.Cut(ref, "/")
			hasProvOpt := false
			for i := range opts {
				if opts[i].Provider == prov {
					hasProvOpt = true
					break
				}
			}
			if (hasProvOpt || (prov == "speechcpp" && len(opts) > 0)) && chosen == nil {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": ref + " isn't offered here."})
				return
			}
			if chosen != nil && !chosen.Available {
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": fmt.Sprintf("%s through %s needs its key first.", chosen.Name, chosen.Provider)})
				return
			}
			// Preload selected speech.cpp model in background (`voices/register.ts:1022-1025`).
			if prov == "speechcpp" && modelName != "" && (held == nil || held.Name != modelName) {
				if addr, key := s.voiceProviderConfig("speechcpp"); addr != "" {
					targetModel := modelName
					go func() {
						s.speechLoadMu.Lock()
						defer s.speechLoadMu.Unlock()
						lctx, lcancel := context.WithTimeout(context.Background(), 5*time.Minute)
						defer lcancel()
						if lerr := voices.LoadSpeechCppModel(lctx, addr, targetModel, key, nil); lerr == nil {
							s.speechGivenMu.Lock()
							s.speechGiven = make(map[string]string)
							s.speechGivenMu.Unlock()
						}
					}()
				}
			}
		}
		if ref != "" {
			sel := s.readModelSelection()
			sel.Voice = ref
			_ = s.writeModelSelection(sel)
			if !strings.HasPrefix(ref, "speechcpp/") {
				s.speechGivenMu.Lock()
				s.speechGiven = make(map[string]string)
				s.speechGivenMu.Unlock()
			}
		}
		httphelper.SendJSON(w, http.StatusOK, voiceModelsResponse(r.Context()))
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
		if v, ok := body["when"]; ok {
			sv, ok := v.(string)
			if !ok || (sv != "asked" && sv != "players" && sv != "anyone" && sv != "always") {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid when setting."})
				return
			}
			cur["when"] = sv
		}
		if v, ok := body["language"]; ok {
			sv, ok := v.(string)
			if !ok || len([]rune(sv)) > 20 {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid language setting."})
				return
			}
			if sv == "" {
				delete(cur, "language")
			} else {
				cur["language"] = sv
			}
		}
		if v, ok := body["translationModel"]; ok {
			sv, ok := v.(string)
			if !ok || len([]rune(sv)) > 300 {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid translationModel setting."})
				return
			}
			if sv == "" {
				delete(cur, "translationModel")
			} else {
				cur["translationModel"] = sv
			}
		}
		_ = s.store.SetWorldJSON("voice_settings", cur)
		httphelper.SendJSON(w, http.StatusOK, readVoiceSettings())
	})
	buildVoiceResp := func(ctx context.Context, id string) map[string]any {
		resp := map[string]any{"voices": []voices.VoiceOption{}, "picks": []map[string]any{}}
		sel := s.readModelSelection()
		prov := ""
		var activeOpt *voices.VoiceModelOption
		if sel.Voice != "" && sel.Voice != "off" {
			if p, _, ok := strings.Cut(sel.Voice, "/"); ok {
				prov = p
			}
			opts, _, _, _, held := listVoiceModels(ctx)
			for i := range opts {
				if opts[i].Ref == sel.Voice {
					opt := opts[i]
					activeOpt = &opt
					resp["model"] = opt
					break
				}
			}
			if prov == "speechcpp" && held != nil && activeOpt != nil && held.Name == activeOpt.Name {
				ownVoices := make([]voices.VoiceOption, 0, len(held.Voices))
				for _, hv := range held.Voices {
					if !strings.HasPrefix(hv.ID, voices.ClonePrefix) {
						ownVoices = append(ownVoices, hv)
					}
				}
				resp["voices"] = ownVoices
			} else if prov == "elevenlabs" {
				if _, vKey := s.voiceProviderConfig("elevenlabs"); vKey != "" {
					if presetList, err := fetchElevenVoicesCached(ctx, vKey); err == nil && len(presetList) > 0 {
						resp["voices"] = presetList
					}
				}
			} else if prov == "openai" {
				resp["voices"] = voices.OpenAIVoices()
			} else if prov == "google" {
				resp["voices"] = voices.GeminiVoices()
			}
		}
		if ws, ok := workspaceOf(id); ok {
			vf, ver := voices.ReadVoiceProfile(ws)
			if vf.Style != "" {
				resp["style"] = vf.Style
			}
			if _, recMeta, recSec, recSaved, hasRec := voices.ReadRecordingInfo(ws); hasRec {
				recObj := map[string]any{
					"source":  recMeta.Source,
					"seconds": recSec,
					"saved":   recSaved,
				}
				if recMeta.Description != "" {
					recObj["description"] = recMeta.Description
				}
				if recMeta.File != "" {
					recObj["file"] = recMeta.File
				}
				resp["recording"] = recObj
			}
			picks := make([]map[string]any, 0, len(vf.Voices))
			for kept, cv := range vf.Voices {
				picks = append(picks, map[string]any{"kept": kept, "voice": cv})
			}
			resp["picks"] = picks
			kept := prov
			clone := true
			if activeOpt != nil {
				if activeOpt.KeptAs != "" {
					kept = activeOpt.KeptAs
				}
				clone = activeOpt.Clone
			}
			if cv, has := voices.VoiceFor(vf, ver, kept, clone, id); has {
				resp["voice"] = cv
			}
		}
		return resp
	}
	mux.HandleFunc("GET /kazusa/voice", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if _, ok := workspaceOf(id); !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Character not found."})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, buildVoiceResp(r.Context(), id))
	})
	mux.HandleFunc("POST /kazusa/voice/pick", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID       string          `json:"id"`
			Provider string          `json:"provider"`
			Voice    json.RawMessage `json:"voice"`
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
		kept := strings.TrimSpace(body.Provider)
		if kept == "" {
			if sel := s.readModelSelection(); sel.Voice != "" && sel.Voice != "off" {
				if p, m, ok := strings.Cut(sel.Voice, "/"); ok {
					kept = p
					// Match voices/register.ts:177-184: OpenRP picks are stored under `openrp/<maker>`.
					if p == voices.OpenRPID {
						if maker, _, mok := strings.Cut(m, "/"); mok && maker != "" {
							kept = "openrp/" + maker
						}
					}
				}
			}
		}
		var cv voices.CharacterVoice
		var voiceStr string
		if err := json.Unmarshal(body.Voice, &voiceStr); err == nil && strings.TrimSpace(voiceStr) != "" {
			pasted := strings.TrimSpace(voiceStr)
			vid := pasted
			if extracted, ok := voices.VoiceIDIn(pasted); ok {
				vid = extracted
			}
			vname := ""
			if kept == voices.ElevenLabsID {
				if _, vKey := s.voiceProviderConfig(voices.ElevenLabsID); vKey != "" {
					lv, err := voices.ElevenLabsVoice(r.Context(), vKey, vid, nil)
					if err != nil {
						httphelper.SendJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
						return
					}
					if lv == nil {
						httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Voice not found."})
						return
					}
					vid = lv.ID
					vname = lv.Name
				}
			} else if strings.HasPrefix(kept, voices.OpenRPID) {
				_, mName, _ := strings.Cut(s.readModelSelection().Voice, "/")
				ov, err := voices.FetchOpenRPVoice(r.Context(), mName, vid, nil)
				if err != nil {
					httphelper.SendJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
					return
				}
				if ov == nil {
					httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Voice not found."})
					return
				}
				vname = ov.Name
			}
			cv = voices.CharacterVoice{ID: vid, Name: vname, Source: "preset"}
		} else {
			_ = json.Unmarshal(body.Voice, &cv)
			if cv.Source == "" {
				cv.Source = "preset"
			}
		}
		if kept == "" || strings.TrimSpace(cv.ID) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "A valid voice id and provider are required."})
			return
		}
		if err := voices.PickVoice(ws, kept, cv); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, buildVoiceResp(r.Context(), body.ID))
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
		if len([]rune(body.Style)) > 500 {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Style description is too long."})
			return
		}
		if err := voices.SaveVoiceStyle(ws, body.Style); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, buildVoiceResp(r.Context(), body.ID))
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
		if len([]rune(body.Description)) > 500 || len([]rune(body.Sample)) > 200 {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Voice description or sample is too long."})
			return
		}
		if err := s.describeCharacterVoice(r.Context(), ws, body.Description, body.Sample); err != nil {
			httphelper.SendJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, buildVoiceResp(r.Context(), body.ID))
	})
	mux.HandleFunc("POST /kazusa/voice/record", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		ws, ok := workspaceOf(id)
		if !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Character not found."})
			return
		}
		const voiceMaxBytes = 12_000_000
		data, err := httphelper.ReadBytes(r.Body, voiceMaxBytes)
		if err != nil {
			httphelper.SendJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "That recording is longer than a minute."})
			return
		}
		if !voices.IsWave(data) {
			httphelper.SendJSON(w, http.StatusUnsupportedMediaType, map[string]any{"error": "Invalid WAV recording."})
			return
		}
		fileName := r.URL.Query().Get("file")
		if fr := []rune(fileName); len(fr) > 200 {
			fileName = string(fr[:200])
		}
		if err := voices.SaveRecording(ws, data, voices.RecordingMeta{Source: "recording", File: fileName}); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, buildVoiceResp(r.Context(), id))
	})
	mux.HandleFunc("POST /kazusa/voice/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID       string `json:"id"`
			Remove   string `json:"remove"`
			Provider string `json:"provider"`
			Clone    bool   `json:"clone"`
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
		if rem := strings.TrimSpace(body.Remove); rem != "" {
			if rem == "recording" {
				_ = voices.DeleteRecording(ws)
			} else {
				_ = voices.ForgetVoice(ws, rem)
			}
		} else {
			_ = voices.RemoveVoice(ws, body.Provider, body.Clone)
		}
		httphelper.SendJSON(w, http.StatusOK, buildVoiceResp(r.Context(), body.ID))
	})
	mux.HandleFunc("POST /kazusa/voice/speak", func(w http.ResponseWriter, r *http.Request) {
		// Match `voices/register.ts:739-858,1155-1198`: hearing check, cue/translation/acting, speechcpp clone upload, ClipCache.
		vs := readVoiceSettings()
		when, _ := vs["when"].(string)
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
			ID      string `json:"id"`
			Text    string `json:"text"`
			Face    string `json:"face"`
			Mood    string `json:"mood"`
			Message bool   `json:"message"`
		}
		if err := httphelper.ReadJSONBody(r, &req, 64_000); err != nil || strings.TrimSpace(req.Text) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "text is required"})
			return
		}
		if len([]rune(req.Text)) > 2000 || len([]rune(req.Mood)) > 40 {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "text or mood is too long"})
			return
		}
		if _, ok := workspaceOf(req.ID); !ok {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{"error": "Character not found."})
			return
		}
		audio, ct, found, err := s.synthesizeCharacterVoice(r.Context(), voiceSpeakInput{
			ID:      req.ID,
			Text:    req.Text,
			Face:    req.Face,
			Mood:    req.Mood,
			Message: req.Message,
		})
		if !found {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err != nil {
			httphelper.SendJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Cache-Control", "private, max-age=86400")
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
		}, recorder.NoteWrite)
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
			ws, ok := workspaceOf(body.Agent)
			if !ok {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Character not found."})
				return
			}
			root = filepath.Join(ws, "wiki")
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
			absRoot, rErr := filepath.Abs(root)
			if rErr != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid wiki root."})
				return
			}
			if filepath.IsAbs(rel) || strings.Contains(rel, "..") {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid page path."})
				return
			}
			fullPath := filepath.Clean(filepath.Join(absRoot, filepath.FromSlash(rel)))
			if fullPath != absRoot && !strings.HasPrefix(fullPath, absRoot+string(filepath.Separator)) {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid page path."})
				return
			}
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
				// Match memory/register.ts:1808-1812: strip dangling `[[id]]` / `[[id|label]]` links across world + character wikis.
				if body.Agent == "" && s.wikiDir != "" {
					if unlinked, uerr := location.UnlinkPage(s.wikiDir, s.allWorkspaceDirs(), body.ID, parsed.Name, parsed.Aliases, s.wikiDir); uerr == nil {
						changed = append(changed, unlinked...)
					}
				}
				s.invalidateFullMemoryIndex()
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
		}, recorder.NoteWrite)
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
					}, recorder.NoteWrite)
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

		makeTotals := func(a totalsAgg) map[string]any {
			return map[string]any{
				"input":              a.in,
				"output":             a.out,
				"cacheRead":          a.cacheRead,
				"cacheWrite":         a.cacheWrite,
				"totalTokens":        a.in + a.out,
				"totalCost":          a.cost,
				"inputCost":          0.0,
				"outputCost":         0.0,
				"cacheReadCost":      0.0,
				"cacheWriteCost":     0.0,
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
		// Match messaging/http.ts:637-656: include avatarUrl, only show systemAgent to owner, and hide worn console agent.
		_, isOwner := s.viewerPersonID(r)
		meta := s.loadWorldMeta()
		cIDs := s.consoleIDs()
		consoleWorn := cIDs.Member != "" && meta.SystemAgent != "" && cIDs.Member != meta.SystemAgent
		chars, _ := s.store.ListCharacters()
		agents := make([]map[string]any, 0, len(chars))
		for _, c := range chars {
			if meta.SystemAgent != "" && c.ID == meta.SystemAgent && (!isOwner || consoleWorn) {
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
		cMem := s.consoleIDs().Member
		targetsConsole := false
		if meta.SystemAgent != "" {
			targetsConsole = strings.Contains(body.SessionKey, meta.SystemAgent) || (cMem != "" && strings.Contains(body.SessionKey, cMem))
			if !targetsConsole && body.ChatID != "" && s.msgSvc != nil {
				for _, m := range s.msgSvc.MembersOf(body.ChatID) {
					if m == meta.SystemAgent || (cMem != "" && m == cMem) {
						targetsConsole = true
						break
					}
				}
			}
			if !targetsConsole {
				for _, m := range body.Members {
					if m == meta.SystemAgent || (cMem != "" && m == cMem) {
						targetsConsole = true
						break
					}
				}
			}
		}
		if targetsConsole && !isOwner {
			httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Only the owner can message the system agent."})
			return
		}
		sender := ""
		byPlayer := true
		if targetsConsole && isOwner {
			sender = meta.UserID
			byPlayer = false
		} else if pc := s.playingActorFor(viewerID); pc != nil {
			sender = pc.ID
		} else {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "You're watching. Play as someone to do that."})
			return
		}
		if body.RequestID == "" {
			body.RequestID = fmt.Sprintf("pic-%d", time.Now().UnixNano())
		}
		_, _, simSec := s.world.State()
		simMS := int64(simSec * 1000)
		captionText := strings.TrimSpace(body.Caption)
		// Match messaging/http.ts:520-530: check AcceptedSend on retry BEFORE describing again,
		// so retries keep the exact words originally sent.
		text := ""
		if s.msgSvc != nil {
			if earlier, found := s.msgSvc.AcceptedSend(sender, body.RequestID); found && earlier.Type == "picture" && earlier.Picture == picName {
				text = strings.TrimSpace(earlier.Text)
			}
		}
		if text == "" {
			if s.picDescriber == nil {
				httphelper.SendJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "No picture model is configured."})
				return
			}
			desc, derr := s.picDescriber.Describe(r.Context(), ref, captionText)
			if derr != nil || strings.TrimSpace(desc) == "" {
				errMsg := "Picture description failed."
				if derr != nil {
					errMsg = derr.Error()
				}
				httphelper.SendJSON(w, http.StatusBadGateway, map[string]any{"error": errMsg})
				return
			}
			text = strings.TrimSpace(desc)
		}
		// Re-check playing actor after slow `describe()` (`messaging/http.ts:531-535`).
		if byPlayer {
			if pc := s.playingActorFor(viewerID); pc == nil || pc.ID != sender {
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "You're watching. Play as someone to do that."})
				return
			}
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
			}, s.allRosterMap(), byPlayer)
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
			if !res.Duplicate {
				s.world.Broadcast("message.sent", aud, map[string]any{"chatId": res.ChatID, "message": msgObj})
			}
			resp := map[string]any{
				"chatId": res.ChatID, "sessionKey": res.SessionKey, "message": msgObj, "status": status,
			}
			// Send caption as a separate follow-up message (`requestId + ":caption"`) matching messaging/http.ts:547-565.
			var capMsgID string
			capDup := true
			if captionText != "" {
				capRes, cerr := s.msgSvc.Send(sender, s.actorName(sender), messaging.SendRequest{
					RequestID:  body.RequestID + ":caption",
					SessionKey: res.SessionKey,
					Text:       captionText,
				}, s.allRosterMap(), byPlayer)
				if cerr != nil {
					httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": cerr.Error()})
					return
				}
				capDup = capRes.Duplicate
				capMsgID = capRes.Message.ID
				capObj := map[string]any{
					"id": capRes.Message.ID, "requestId": capRes.Message.RequestID, "sequence": capRes.Message.Sequence,
					"senderId": capRes.Message.SenderID, "senderName": capRes.Message.SenderName,
					"text": capRes.Message.Text, "timestamp": capRes.Message.Timestamp,
				}
				if !capRes.Duplicate {
					s.world.Broadcast("message.sent", aud, map[string]any{"chatId": res.ChatID, "message": capObj})
				}
				resp["caption"] = capObj
			}
			if isOwner && !res.Duplicate {
				ms.Reach("firstOwnerMessage")
			}
			if res.Duplicate && capDup {
				httphelper.SendJSON(w, http.StatusOK, resp)
				return
			}
			if !res.Duplicate && status != "duplicate" {
				s.recordMessageFamiliarity(sender, aud, simMS)
			}
			// Wake AI recipients for picture (and caption) via turnQ coalescing matching routes_real.go:832-854.
			wakeText := "[picture: " + text + "]"
			if captionText != "" {
				wakeText += "\n" + captionText
			}
			delIDs := []string{res.Message.ID}
			if capMsgID != "" {
				delIDs = append(delIDs, capMsgID)
			}
			bURL, apiKey, mdl := s.loadLLMConfig("")
			isGrp := strings.HasPrefix(res.ChatID, "group:") || strings.HasPrefix(res.ChatID, "huddle:")
			byPl := sender != meta.UserID
			cIDs := s.consoleIDs()
			aiFloorIdx := 0
			for idx, m := range aud {
				if m == sender || isUserID(m) {
					continue
				}
				sk := s.canonicalSendSessionKey(m, res.ChatID)
				targetBrain := m
				if !isGrp && meta.SystemAgent != "" && (sender == meta.UserID || sender == "owner" || strings.HasPrefix(sender, "user:")) {
					targetBrain = core.BrainFor(cIDs, m, sk)
				}
				item := perception.PendingItem{
					ID: res.Message.ID, SessionKey: sk, Sender: sender, SenderName: s.actorName(sender),
					Text: wakeText, Timestamp: simMS, ByPlayer: byPl, OneToOne: len(aud) <= 2,
				}
				if s.perception != nil {
					s.perception.Receive(targetBrain, item)
				}
				isSys := s.isConsoleTurn(targetBrain, res.ChatID, sk)
				if s.stage != nil && !s.stage.IsAIControlled(targetBrain) && !isSys {
					continue
				}
				if s.llm == nil || bURL == "" || mdl == "" {
					continue
				}
				curFloorIdx := aiFloorIdx
				aiFloorIdx++
				q := queuedStimulus{
					chatID: res.ChatID, sessionKey: sk, deliveryIDs: delIDs,
					charID: targetBrain, planID: fmt.Sprintf("pic-%s-%d", res.Message.ID, idx),
					senderID: sender, senderName: s.actorName(sender), text: wakeText,
					simMS: simMS, isGroup: isGrp, byPlayer: byPl,
					baseURL: bURL, apiKey: apiKey, model: mdl, floorIdx: curFloorIdx,
				}
				if s.turnQ != nil {
					s.turnQ.enqueue(q, s.coalesceDelayFor(m, item))
				} else {
					go s.processCoalescedBatch([]queuedStimulus{q})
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
		if err := httphelper.ReadJSONBody(r, &body, 8_000); err != nil || strings.TrimSpace(body.SessionKey) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "sessionKey is required"})
			return
		}
		if s.msgSvc != nil {
			meta := s.loadWorldMeta()
			viewerID, isOwner := s.viewerPersonID(r)
			targetsConsole := meta.SystemAgent != "" && strings.Contains(body.SessionKey, meta.SystemAgent)
			if targetsConsole && !isOwner {
				httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Only the owner can type in the console chat."})
				return
			}
			actor := ""
			if targetsConsole && isOwner {
				actor = meta.UserID
				if actor == "" {
					actor = viewerID
				}
			} else if pc := s.playingActorFor(viewerID); pc != nil {
				actor = pc.ID
			} else {
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "Pick a character to play before doing that."})
				return
			}
			_ = s.msgSvc.SetTyping(actor, s.actorName(actor), body.SessionKey, body.IsTyping, "typing")
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"success": true})
	})
	// Embedding model routes (`GET /kazusa/models/embedding` & `POST /kazusa/models/embedding/select`)
	// are mounted by `EmbeddingModelsService.RegisterHTTP` in `routes_full.go`.
	s.registerWorldSavesRoutes(mux)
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
