package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

var defaultCapabilities = map[string]string{
	"clock":         "live",
	"characters":    "live",
	"status":        "live",
	"chats":         "live",
	"observe":       "live",
	"timeline":      "live",
	"places":        "live",
	"location":      "live",
	"relationships": "unavailable",
	"attention":     "unavailable",
	"desires":       "live",
	"stage":         "live",
	"models":        "live",
	"simulation":    "live",
	"general":       "live",
	"wiki":          "live",
	"brain":         "live",
	"usage":         "live",
	"context":       "live",
	"scene":         "live",
	"stats":         "live",
}

func (s *Server) registerObserveRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /kazusa/world", s.handleKazusaWorld)
	mux.HandleFunc("GET /kazusa/wiki", s.handleKazusaWiki)
	mux.HandleFunc("GET /kazusa/voice/cast", s.handleKazusaVoiceCast)
}

func (s *Server) handleKazusaWorld(w http.ResponseWriter, r *http.Request) {
	nowMS := time.Now().UnixMilli()
	var clockState map[string]any
	viewerID, isOwner := s.viewerPersonID(r)
	if s.clk != nil {
		cs := s.clk.ToState()
		clockState = map[string]any{
			"simTime":   cs.SimTime,
			"speed":     cs.Speed,
			"updatedAt": cs.UpdatedAt,
		}
		if isOwner && cs.Hold != nil {
			clockState["hold"] = cs.Hold
		}
	} else {
		running, speed, simSec := s.world.State()
		effSpeed := speed
		if !running {
			effSpeed = 0
		}
		clockState = map[string]any{
			"simTime":   int64(simSec * 1000),
			"speed":     effSpeed,
			"updatedAt": nowMS,
		}
	}
	meta := s.loadWorldMeta()
	caps := make(map[string]string, len(defaultCapabilities))
	for k, v := range defaultCapabilities {
		caps[k] = v
	}
	caps["relationships"] = "live"
	caps["attention"] = "live"
	operator := map[string]string{"id": meta.UserID, "name": meta.UserName}
	if !isOwner {
		if v, ok := AuthViewerFromContext(r.Context()); ok && v.Person != nil {
			operator = map[string]string{"id": v.Person.ID, "name": v.Person.Name}
		}
	}
	worldObj := map[string]any{
		"title":   meta.Title,
		"summary": meta.Summary,
	}
	// Match clock/http.ts:96-106: expose `world.package` ({name, version}) from world/package.json.
	if wr := s.worldRootDir(); wr != "" {
		if raw, err := os.ReadFile(filepath.Join(wr, "package.json")); err == nil {
			var pkg struct {
				Name        string `json:"name"`
				DisplayName string `json:"displayName"`
				Version     string `json:"version"`
			}
			if json.Unmarshal(raw, &pkg) == nil {
				pkgName := strings.TrimSpace(pkg.DisplayName)
				if pkgName == "" {
					pkgName = strings.TrimSpace(pkg.Name)
				}
				if pkgName != "" {
					pkgMap := map[string]any{"name": pkgName}
					if pkg.Version != "" {
						pkgMap["version"] = pkg.Version
					}
					worldObj["package"] = pkgMap
				}
			}
		}
	}
	// Match clock/http.ts:105-120: only owner receives `world.console`; non-owners never see console internals.
	if isOwner && meta.SystemAgent != "" {
		worldObj["console"] = map[string]string{"member": meta.SystemAgent, "agent": meta.SystemAgent}
	}
	var player any
	if pc := s.playingActorFor(viewerID); pc != nil {
		player = pc
	}
	resp := map[string]any{
		"operator":     operator,
		"player":       player,
		"serverNow":    nowMS,
		"clock":        clockState,
		"capabilities": caps,
		"world":        worldObj,
	}
	if viewerID != "" && s.stage != nil {
		// Match @kazusa/client WorldResponseSchema (`packages/client/src/index.ts:736-738`):
		// `players: z.array(z.object({ person: ActorSchema, character: z.string() })).optional()`.
		playersList := make([]map[string]any, 0)
		if chars, err := s.store.ListCharacters(); err == nil {
			for _, c := range chars {
				if sr := s.stage.Get(c.ID); sr.PlayedBy != "" {
					pName := sr.PlayerName
					if pName == "" {
						if sr.PlayedBy == meta.UserID || sr.PlayedBy == "owner" {
							pName = meta.UserName
						} else {
							pName = s.actorName(sr.PlayedBy)
						}
					}
					playersList = append(playersList, map[string]any{
						"person":    map[string]string{"id": sr.PlayedBy, "name": pName},
						"character": c.ID,
					})
				}
			}
		}
		resp["players"] = playersList
	}
	httphelper.SendJSON(w, http.StatusOK, resp)
}

func (s *Server) handleKazusaChats(w http.ResponseWriter, _ *http.Request) {
	httphelper.SendJSON(w, http.StatusOK, map[string]any{
		"operator": map[string]string{"id": "owner", "name": "Owner"},
		"player":   nil,
		"chats":    []any{},
	})
}

func (s *Server) handleKazusaMessages(w http.ResponseWriter, r *http.Request) {
	ch := r.URL.Query().Get("channel")
	if ch == "" {
		ch = r.URL.Query().Get("chat")
	}
	msgs, _ := s.store.RecentMessages(ch, 50)
	if msgs == nil {
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"messages": []any{}, "hasMore": false})
		return
	}
	httphelper.SendJSON(w, http.StatusOK, map[string]any{"messages": msgs, "hasMore": false})
}

func (s *Server) handleKazusaTimeline(w http.ResponseWriter, _ *http.Request) {
	httphelper.SendJSON(w, http.StatusOK, map[string]any{
		"events":  []any{},
		"hasMore": false,
	})
}

func (s *Server) handleKazusaWiki(w http.ResponseWriter, r *http.Request) {
	// Match kazusa-ref `memory/register.ts:1383-1394,1444-1454`: list personal or world pages with full listItem fields.
	agent := strings.TrimSpace(r.URL.Query().Get("agent"))
	if agent != "" {
		if s.refuseSystemAgent(w, r, agent) {
			return
		}
	}
	pages := make([]map[string]any, 0)
	upgraded := true
	if mi := s.ensureFullMemoryIndex(); mi != nil {
		wm := mi.World()
		upgraded = wm.Upgraded()
		src := wm.Pages
		if agent != "" {
			src = mi.Personal(agent)
		}
		list := make([]markdown.Page, 0, len(src))
		for _, p := range src {
			list = append(list, p)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
		for _, p := range list {
			kind := p.Kind
			if kind == "" {
				kind = "concept"
			}
			aliases := p.Aliases
			if aliases == nil {
				aliases = []string{}
			}
			item := map[string]any{
				"id":      p.ID,
				"kind":    kind,
				"name":    p.Name,
				"aliases": aliases,
				"summary": p.Summary,
				"place":   p.Place,
				"group":   p.Group,
			}
			if p.ShortName != "" {
				item["shortName"] = p.ShortName
			}
			if p.Frontmatter.Parent != "" {
				item["parent"] = p.Frontmatter.Parent
			}
			if p.Seen != "" {
				item["seen"] = p.Seen
			}
			pages = append(pages, item)
		}
	}
	httphelper.SendJSON(w, http.StatusOK, map[string]any{
		"pages":    pages,
		"upgraded": upgraded,
	})
}

func (s *Server) handleKazusaFriends(w http.ResponseWriter, _ *http.Request) {
	httphelper.SendJSON(w, http.StatusOK, map[string]any{"friends": []any{}})
}

func (s *Server) handleKazusaVoiceCast(w http.ResponseWriter, r *http.Request) {
	// Match kazusa-ref `voices/register.ts:1155-1175` (`hearing(viewer.role)` + `voiceOn`).
	var vs map[string]any
	_ = s.store.GetWorldJSON("voice_settings", &vs)
	when, _ := vs["when"].(string)
	if when == "" {
		when = "players"
	}
	plays := true
	if v, ok := AuthViewerFromContext(r.Context()); ok && v.Role == "visitor" {
		plays = false
	}
	may := plays || when == "anyone" || when == "always"
	auto := may && when != "asked"
	if !may {
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"ids": []string{}, "auto": false})
		return
	}
	var sel struct {
		Voice string `json:"voice"`
	}
	_ = s.store.GetWorldJSON("model_selection", &sel)
	picked := strings.TrimSpace(sel.Voice)
	provider := ""
	if idx := strings.IndexByte(picked, '/'); idx > 0 {
		provider = picked[:idx]
	}
	cloneSupported := provider == "speech-cpp" || provider == "openrp" || provider == "fish-audio" || provider == ""
	ids := make([]string, 0)
	if chars, err := s.store.ListCharacters(); err == nil {
		for _, c := range chars {
			ws := s.safeWorkspaceDir(c.ID)
			if ws == "" {
				continue
			}
			vf, ver := voices.ReadVoiceProfile(ws)
			hasVoice := false
			if provider != "" {
				if _, ok := voices.VoiceFor(vf, ver, provider, cloneSupported, c.ID); ok {
					hasVoice = true
				}
			} else if len(vf.Voices) > 0 || ver != "" {
				hasVoice = true
			}
			if hasVoice {
				ids = append(ids, c.ID)
			}
		}
	}
	httphelper.SendJSON(w, http.StatusOK, map[string]any{"ids": ids, "auto": auto})
}
