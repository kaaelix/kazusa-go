package httpapi

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/skills"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

var worldSaveOpMu sync.Mutex

func (s *Server) currentVersionsWire(worldDir string) map[string]any {
	var ver any
	if worldDir != "" {
		if wp, ok := world.ReadWorldPackage(worldDir); ok && strings.TrimSpace(wp.Version) != "" {
			ver = strings.TrimSpace(wp.Version)
		}
	}
	return map[string]any{
		"version":       ver,
		"kazusaVersion": "kazusa-go",
	}
}

func (s *Server) readSavesWire() (map[string]any, error) {
	worldDir := s.worldRootDir()
	savesOut := make([]map[string]any, 0)
	var reqOut any
	if worldDir != "" {
		if git, ok := world.FindGit(""); ok {
			if _, err := os.Stat(filepath.Join(worldDir, ".git")); err == nil {
				for _, sv := range world.ListSaves(git, worldDir) {
					savesOut = append(savesOut, sv.ToWire())
				}
			}
		}
		if req := world.ReadSaveRequest(worldDir); req != nil {
			reqOut = req
		}
	}
	return map[string]any{
		"saves":      savesOut,
		"request":    reqOut,
		"current":    s.currentVersionsWire(worldDir),
		"supervised": worldDir != "",
	}, nil
}

func (s *Server) executeSaveAction(op, name, ref string, beforeUpdate bool) (map[string]any, int, error) {
	worldSaveOpMu.Lock()
	defer worldSaveOpMu.Unlock()

	worldDir := s.worldRootDir()
	if worldDir == "" {
		return nil, http.StatusConflict, os.ErrNotExist
	}
	git, ok := world.FindGit("")
	if !ok {
		return nil, http.StatusInternalServerError, os.ErrNotExist
	}
	if err := world.EnsureWorldGitBase(git, worldDir); err != nil {
		return nil, http.StatusInternalServerError, err
	}

	switch op {
	case "delete":
		if !world.IsSaveRef(ref) {
			return nil, http.StatusBadRequest, &httpError{msg: "Invalid save ref."}
		}
		if err := world.DeleteSave(git, worldDir, ref); err != nil {
			return nil, http.StatusConflict, err
		}
		return map[string]any{}, http.StatusOK, nil

	case "save":
		var req world.SaveRequest
		var err error
		targetRef := ""
		kind := "save"
		if beforeUpdate {
			targetVer := ""
			if wp, ok := world.ReadWorldPackage(worldDir); ok {
				targetVer = wp.Version
			}
			req, err = world.StageBeforeUpdate(git, worldDir, targetVer)
			targetRef = world.RefBeforeUpdate
			kind = "autosave"
		} else {
			targetRef = world.NewSaveRef(git, worldDir, time.Now())
			req, err = world.StageSaveRequest(git, worldDir, "save", name, targetRef)
		}
		if err != nil {
			return nil, http.StatusConflict, err
		}
		// Pause clock briefly during consistent snapshot and restore speed afterwards.
		prevSpeed := 0.0
		if s.clk != nil {
			snap := s.clk.Now()
			prevSpeed = snap.Speed
			if prevSpeed > 0 {
				sp := prevSpeed
				req.Speed = &sp
				_, _ = s.clk.SetSpeed(0)
			}
		}
		req.Phase = "saving"
		req.At = time.Now().UnixMilli()
		_ = world.WriteSaveRequest(worldDir, req)

		simNow := s.currentSimMS()
		_, serr := world.SaveGame(git, worldDir, targetRef, world.SaveGameOptions{
			Kind:          kind,
			Name:          req.Name,
			KazusaVersion: "kazusa-go",
			SimTime:       &simNow,
			DataDir:       s.cfg.DataDir,
		})
		if prevSpeed > 0 && s.clk != nil {
			_, _ = s.clk.SetSpeed(prevSpeed)
		}
		if serr != nil {
			req.Phase = "failed"
			req.Error = serr.Error()
			req.At = time.Now().UnixMilli()
			_ = world.WriteSaveRequest(worldDir, req)
			return nil, http.StatusConflict, serr
		}
		req.Phase = "done"
		req.Ref = targetRef
		req.At = time.Now().UnixMilli()
		_ = world.WriteSaveRequest(worldDir, req)
		return map[string]any{"request": req}, http.StatusOK, nil

	case "load":
		if !world.IsSaveRef(ref) {
			return nil, http.StatusBadRequest, &httpError{msg: "Invalid save ref."}
		}
		req, err := world.StageSaveRequest(git, worldDir, "load", "", ref)
		if err != nil {
			return nil, http.StatusConflict, err
		}
		if s.clk != nil && s.clk.Now().Speed > 0 {
			_, _ = s.clk.SetSpeed(0)
		}
		req.Phase = "loading"
		req.At = time.Now().UnixMilli()
		_ = world.WriteSaveRequest(worldDir, req)

		warnings, lerr := world.LoadGameWithDataDir(git, worldDir, s.cfg.DataDir, ref)
		if lerr != nil {
			req.Phase = "failed"
			req.Error = lerr.Error()
			req.At = time.Now().UnixMilli()
			_ = world.WriteSaveRequest(worldDir, req)
			return nil, http.StatusConflict, lerr
		}
		s.invalidateFullMap()
		invalidatePlacesCache()
		s.invalidateFullMemoryIndex()

		req.Phase = "done"
		req.Warnings = warnings
		req.At = time.Now().UnixMilli()
		_ = world.WriteSaveRequest(worldDir, req)
		return map[string]any{"request": req}, http.StatusOK, nil

	default:
		return nil, http.StatusBadRequest, &httpError{msg: "Unknown action."}
	}
}

type httpError struct{ msg string }

func (e *httpError) Error() string { return e.msg }

// registerWorldSavesRoutes mounts Git-backed full-world saves matching `@kazusa/client` `SavesResponseSchema`
// & `SaveActionSchema` (`GET/POST /kazusa/saves` and `GET/POST /saves`).
func (s *Server) registerWorldSavesRoutes(mux *http.ServeMux) {
	handleGet := func(w http.ResponseWriter, r *http.Request) {
		if _, isOwner := s.viewerPersonID(r); !isOwner {
			httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Owner access required."})
			return
		}
		resp, err := s.readSavesWire()
		if err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error(), "supervised": false})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	}
	handlePost := func(w http.ResponseWriter, r *http.Request) {
		if _, isOwner := s.viewerPersonID(r); !isOwner {
			httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Owner access required."})
			return
		}
		var body struct {
			Op           string `json:"op"`
			Name         string `json:"name"`
			Ref          string `json:"ref"`
			BeforeUpdate bool   `json:"beforeUpdate"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Unknown action."})
			return
		}
		res, status, err := s.executeSaveAction(strings.TrimSpace(body.Op), body.Name, strings.TrimSpace(body.Ref), body.BeforeUpdate)
		if err != nil {
			httphelper.SendJSON(w, status, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, status, res)
	}
	mux.HandleFunc("GET /kazusa/saves", handleGet)
	mux.HandleFunc("POST /kazusa/saves", handlePost)
	mux.HandleFunc("GET /saves", handleGet)
	mux.HandleFunc("POST /saves", handlePost)
}

// startSkillsWatcher mirrors `skills/watch.ts` + `skills/register.ts` watcher lifecycle:
// watches world shared skills, bundled engine skills, and character workspaces (`skills/` & `.agents/skills/`)
// with 300ms burst settling and refreshes skill revisions when files change.
func (s *Server) startSkillsWatcher() {
	var roots []skills.SkillRoot
	if s.wikiDir != "" {
		roots = append(roots, skills.SkillsFolder(filepath.Join(filepath.Dir(s.wikiDir), "skills")))
		kazusaRoot := filepath.Dir(filepath.Dir(filepath.Dir(s.wikiDir)))
		for _, sub := range []string{
			filepath.Join(kazusaRoot, "shared", "skills"),
			filepath.Join(kazusaRoot, "plugins", "kazusa", "skills"),
		} {
			if fi, err := os.Stat(sub); err == nil && fi.IsDir() {
				roots = append(roots, skills.SkillsFolder(sub))
			}
		}
	}
	if s.workspacesDir != "" {
		roots = append(roots, skills.SkillRoot{
			Dir:    s.workspacesDir,
			Skills: skills.CharacterSkillsRe,
		})
	}
	if len(roots) == 0 {
		return
	}
	skills.WatchSkills(roots, func() {
		var extra []string
		if s.wikiDir != "" {
			ws := filepath.Join(filepath.Dir(s.wikiDir), "skills")
			if fi, err := os.Stat(ws); err == nil && fi.IsDir() {
				extra = append(extra, ws)
			}
		}
		var ids []string
		if s.store != nil {
			if chars, err := s.store.ListCharacters(); err == nil {
				for _, c := range chars {
					ids = append(ids, c.ID)
				}
			}
		}
		found := skills.CharacterSkills(extra, ids, skills.EngineSkills(), s.safeWorkspaceDir)
		log.Printf("[skills-watch] detected skill changes (%d character/world skills indexed)", len(found))
	}, func(msg string) {
		log.Printf("[skills-watch] %s", msg)
	}, skills.DefaultSettleMS)
}
