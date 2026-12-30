package httpapi

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/editor"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/world"
	"github.com/f1yingbanana/kazusa-go/internal/worldupdate"
)

func (s *Server) registerExtendedRoutes(mux *http.ServeMux) {
	// Stage & Player takeover
	mux.HandleFunc("POST /api/character/stage", s.handleStageSet)
	mux.HandleFunc("POST /api/player", s.handlePlayerTake)
	mux.HandleFunc("POST /api/player/release", s.handlePlayerRelease)

	// Memory, sleep consolidation & brain trace
	mux.HandleFunc("GET /api/memories/{id}", s.handleMemoriesGet)
	mux.HandleFunc("POST /api/sleep/{id}", s.handleSleepPost)
	mux.HandleFunc("GET /api/brain/trace", s.handleBrainTrace)

	// Scene assets (avatar served by characters.RegisterAvatarHTTP; stickers/portraits/backdrop in routes_full.go)
	mux.HandleFunc("GET /api/scene/time", s.handleSceneTime)

	// Live Wiki Editor & Search
	mux.HandleFunc("GET /api/wiki/pages", s.handleWikiList)
	mux.HandleFunc("GET /api/wiki/page", s.handleWikiRead)
	mux.HandleFunc("POST /api/wiki/page", s.handleWikiSave)
	mux.HandleFunc("GET /api/wiki/search", s.handleWikiSearch)

	// ARONA World Generator
	mux.HandleFunc("POST /api/world/generate", s.handleWorldGenerate)

	// Equivalents for the 10 apps/web/app/*/route.ts handlers
	mux.HandleFunc("GET /api/status", s.handleStatusRoute)
	mux.HandleFunc("GET /api/access", s.handleAccessGet)
	mux.HandleFunc("POST /api/access", s.handleAccessPost)
	mux.HandleFunc("GET /api/connection", s.handleConnectionGet)
	mux.HandleFunc("POST /api/owner", s.handleOwnerAuth)
	mux.HandleFunc("POST /api/sign-in", s.handleOwnerAuth)
	mux.HandleFunc("GET /api/saves", s.handleSavesGet)
	mux.HandleFunc("POST /api/saves", s.handleSavesPost)
	mux.HandleFunc("GET /api/setup", s.handleSetupGet)
	mux.HandleFunc("POST /api/update", s.handleWorldUpdateCheck)
}

func (s *Server) handleStageSet(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID      string `json:"id"`
		Onstage bool   `json:"onstage"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}
	_, _, simSec := s.world.State()
	simMS := int64(simSec * 1000)
	prev := s.stage.Get(body.ID)
	if err := s.stage.SetOnstage(body.ID, body.Onstage, simMS); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if !body.Onstage {
		if s.msgSvc != nil {
			s.msgSvc.Interrupt(body.ID, nil)
			var locRec location.LocationRecord
			if s.store.GetAgentJSON(body.ID, "location", &locRec) && locRec.PlaceID != "" {
				s.msgSvc.LeavePlace(body.ID, locRec.PlaceID, "", simMS)
			}
		}
		if s.slots != nil {
			s.slots.CancelWait(body.ID)
		}
		if s.taskWakes != nil {
			s.taskWakes.Set(body.ID, nil)
		}
		if s.arrivalWakes != nil {
			s.arrivalWakes.Set(body.ID, nil)
		}
		if s.perception != nil {
			s.perception.ForgetForeseen(body.ID)
		}
	} else if !prev.Onstage {
		if prev.SinceMS > 0 {
			var desRec desires.DesireRecord
			if s.store.GetAgentJSON(body.ID, "desires", &desRec) {
				dCfg := s.pluginDesiresConfig()
				if s.desiresSvc != nil {
					dCfg = s.desiresSvc.Config
				}
				resumed := desires.ResumeAfter(dCfg, desRec, prev.SinceMS, simMS)
				_ = s.store.SetAgentJSON(body.ID, "desires", resumed)
				if s.desiresSvc != nil {
					s.desiresSvc.Notify(body.ID, resumed)
				}
			}
		}
		var locRec location.LocationRecord
		if s.store.GetAgentJSON(body.ID, "location", &locRec) && locRec.PlaceID != "" {
			s.onLocationMoved(body.ID, locRec, "", simMS)
		}
		s.syncAllTaskWakes()
		if s.perception != nil {
			go s.perception.Drain(body.ID)
		}
	}
	s.world.Broadcast("stage", []string{body.ID}, map[string]any{"onstage": body.Onstage})
	writeJSON(w, http.StatusOK, s.stage.Get(body.ID))
}

func (s *Server) handlePlayerTake(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID       string `json:"id"`
		PlayerID string `json:"playerId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}
	if body.PlayerID == "" {
		body.PlayerID = "owner"
	}
	_, _, simSec := s.world.State()
	simMS := int64(simSec * 1000)
	prev := s.stage.Get(body.ID)
	if prev.PlayedBy != "" && prev.PlayedBy != body.PlayerID {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": body.ID + " is already being played."})
		return
	}
	_ = s.stage.PlayAsPlayer(body.ID, body.PlayerID, body.PlayerID, simMS, !prev.Onstage)
	s.settlePlayerTakeover(body.ID, simMS)
	s.world.Broadcast("player", nil, nil)
	writeJSON(w, http.StatusOK, s.stage.Get(body.ID))
}

func (s *Server) handlePlayerRelease(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "id required"})
		return
	}
	_, _, simSec := s.world.State()
	simMS := int64(simSec * 1000)
	sr := s.stage.Get(body.ID)
	playedSince := sr.PlayedSince
	if playedSince <= 0 {
		playedSince = sr.SinceMS
	}
	_ = s.stage.ReleasePlayer(body.ID, simMS)
	s.handBackCharacter(body.ID, playedSince, simMS)
	s.world.Broadcast("player", nil, nil)
	writeJSON(w, http.StatusOK, s.stage.Get(body.ID))
}

func (s *Server) handleMemoriesGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	q := r.URL.Query().Get("q")
	mems, err := s.store.SearchMemories(id, "", 50)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if q != "" {
		_, _, simSec := s.world.State()
		mems = memory.RankMemories(q, mems, int64(simSec*1000), 12)
	}
	writeJSON(w, http.StatusOK, map[string]any{"agentId": id, "memories": mems})
}

func (s *Server) handleSleepPost(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Reflections []memory.Reflection `json:"reflections"`
		Diary       string              `json:"diary"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	_, _, simSec := s.world.State()
	run, err := memory.ConsolidateSleep(s.store, id, int64(simSec*1000), body.Reflections, body.Diary)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) handleBrainTrace(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"traces": s.traces.List()})
}

func (s *Server) handleAvatarGet(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	p, ct, ok := scene.FindAsset(s.workspacesDir, id, "", "avatar")
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "avatar not found"})
		return
	}
	w.Header().Set("Content-Type", ct)
	http.ServeFile(w, r, p)
}

func (s *Server) handleStickerGet(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	name := r.URL.Query().Get("name")
	p, ct, ok := scene.FindAsset(s.workspacesDir, id, "stickers", name)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "sticker not found"})
		return
	}
	w.Header().Set("Content-Type", ct)
	http.ServeFile(w, r, p)
}

func (s *Server) handlePortraitsList(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	writeJSON(w, http.StatusOK, map[string]any{
		"id":        id,
		"portraits": scene.ListAssets(s.workspacesDir, id, "portraits"),
	})
}

func (s *Server) handlePortraitGet(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	name := r.URL.Query().Get("name")
	p, ct, ok := scene.FindAsset(s.workspacesDir, id, "portraits", name)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "portrait not found"})
		return
	}
	w.Header().Set("Content-Type", ct)
	http.ServeFile(w, r, p)
}

func (s *Server) handleSceneTime(w http.ResponseWriter, _ *http.Request) {
	_, _, simSec := s.world.State()
	writeJSON(w, http.StatusOK, map[string]any{
		"simTime":   simSec,
		"timeOfDay": scene.TimeOfDay(int64(simSec * 1000)),
	})
}

func (s *Server) handleWikiList(w http.ResponseWriter, _ *http.Request) {
	pages, err := editor.ListPages(s.wikiDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"pages": pages})
}

func (s *Server) handleWikiRead(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	raw, page, err := editor.ReadPage(s.wikiDir, rel)
	if err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"raw": raw, "page": page})
}

func (s *Server) handleWikiSave(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	page, err := editor.SavePage(s.wikiDir, body.Path, body.Content)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.memIndex != nil {
		_ = s.memIndex.UpsertPage("world", page)
	}
	_, _, _ = world.LoadWikiDir(s.wikiDir, s.store, s.worldMap)
	s.invalidateFullMap()
	s.invalidateFullMemoryIndex()
	writeJSON(w, http.StatusOK, page)
}

func (s *Server) handleWikiSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if s.memIndex != nil && strings.TrimSpace(q) != "" {
		if hits, err := s.memIndex.SearchFTS("world", q, 25); err == nil {
			writeJSON(w, http.StatusOK, map[string]any{"results": hits})
			return
		}
	}
	pages, err := editor.SearchPages(s.wikiDir, q, 25)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": pages})
}

func (s *Server) handleWorldGenerate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Prompt   string `json:"prompt"`
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Prompt == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "prompt is required"})
		return
	}
	prov := body.Provider
	if prov == "" {
		prov = s.cfg.DefaultProv
	}
	apiKey, baseURL, savedModel, ok := s.store.GetProviderKey(prov)
	if !ok {
		apiKey = s.cfg.DefaultKey
	}
	if spec, hasSpec := providers.BuiltinCatalog[prov]; hasSpec {
		if baseURL == "" {
			baseURL = spec.BaseURL
		}
		if body.Model == "" {
			if savedModel != "" {
				body.Model = savedModel
			} else {
				body.Model = spec.DefaultModel
			}
		}
	}
	gw, err := world.GenerateWithArona(r.Context(), s.llm, baseURL, apiKey, body.Model, body.Prompt, s.store, s.worldMap)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, gw)
}

func (s *Server) handleStatusRoute(w http.ResponseWriter, _ *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	configured, _ := s.store.ListConfiguredProviders()
	writeJSON(w, http.StatusOK, map[string]any{
		"runtime":             "kazusa-go",
		"ok":                  true,
		"allocMB":             float64(ms.Alloc) / (1024 * 1024),
		"sysMB":               float64(ms.Sys) / (1024 * 1024),
		"configuredProviders": configured,
	})
}

func (s *Server) handleAccessGet(w http.ResponseWriter, _ *http.Request) {
	var access map[string]any
	if !s.store.GetWorldJSON("access", &access) {
		access = map[string]any{"mode": "private", "tokenProtected": s.cfg.OwnerToken != ""}
	}
	writeJSON(w, http.StatusOK, access)
}

func (s *Server) handleAccessPost(w http.ResponseWriter, r *http.Request) {
	var access map[string]any
	if err := json.NewDecoder(r.Body).Decode(&access); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	_ = s.store.SetWorldJSON("access", access)
	writeJSON(w, http.StatusOK, access)
}

func (s *Server) handleConnectionGet(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"gatewayUrl": "http://127.0.0.1:" + s.cfg.Port,
		"nextProxy":  s.nextURL != "",
		"wikiDir":    s.wikiDir,
	})
}

func (s *Server) handleOwnerAuth(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if s.cfg.OwnerToken != "" && subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.cfg.OwnerToken)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleSavesGet(w http.ResponseWriter, _ *http.Request) {
	if s.worldRootDir() != "" {
		if resp, err := s.readSavesWire(); err == nil {
			writeJSON(w, http.StatusOK, resp)
			return
		}
	}
	savesDir := filepath.Join(s.cfg.DataDir, "saves")
	entries, err := os.ReadDir(savesDir)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"saves": []string{}})
		return
	}
	names := []string{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sqlite") {
			names = append(names, e.Name())
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"saves": names})
}

func (s *Server) handleSavesPost(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Op           string `json:"op"`
		Name         string `json:"name"`
		Ref          string `json:"ref"`
		BeforeUpdate bool   `json:"beforeUpdate"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid save request required"})
		return
	}
	if s.worldRootDir() != "" {
		op := strings.TrimSpace(body.Op)
		if op == "" {
			op = "save"
		}
		res, status, err := s.executeSaveAction(op, body.Name, strings.TrimSpace(body.Ref), body.BeforeUpdate)
		if err != nil {
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, status, res)
		return
	}
	if body.Name == "" || strings.Contains(body.Name, "..") || strings.ContainsAny(body.Name, "/\\") {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "valid save name required"})
		return
	}
	savesDir := filepath.Join(s.cfg.DataDir, "saves")
	dst := filepath.Join(savesDir, body.Name+".sqlite")
	if err := s.store.BackupTo(dst); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"saved": dst})
}

func (s *Server) handleSetupGet(w http.ResponseWriter, _ *http.Request) {
	configured, _ := s.store.ListConfiguredProviders()
	chars, _ := s.store.ListCharacters()
	writeJSON(w, http.StatusOK, map[string]any{
		"ready":      len(configured) > 0 || s.cfg.DefaultKey != "",
		"characters": len(chars),
		"wikiDir":    s.wikiDir,
	})
}

func (s *Server) handleWorldUpdateCheck(w http.ResponseWriter, _ *http.Request) {
	if s.wikiDir == "" {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "pending": false})
		return
	}
	worldDir := filepath.Dir(filepath.Dir(s.wikiDir))
	report, err := worldupdate.ReadReport(worldDir)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"pending": report != nil,
		"report":  report,
	})
}
