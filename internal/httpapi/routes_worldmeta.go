package httpapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// worldPackageMeta reads metadata from `<worldDir>/package.json` matching kazusa-ref `world/package.ts`.
type worldPackageMeta struct {
	Title                string
	Summary              string
	SystemAgent          string
	DefaultUserCharacter string
	DefaultCharacters    []string
	DefaultStartDate     string
	Activities           []string
	UserID               string
	UserName             string
	Welcome              []string
}

func (s *Server) worldPackagePath() string {
	if s.wikiDir == "" {
		return ""
	}
	// wikiDir is typically `<worldDir>/shared/wiki`.
	return filepath.Join(filepath.Dir(filepath.Dir(s.wikiDir)), "package.json")
}

func (s *Server) loadWorldMeta() worldPackageMeta {
	meta := worldPackageMeta{
		Title:    "Kazusa",
		Summary:  "Kazusa multi-agent roleplay society",
		UserID:   "user:owner",
		UserName: "Owner",
	}
	pkgPath := s.worldPackagePath()
	if pkgPath == "" {
		return meta
	}
	raw, err := os.ReadFile(pkgPath)
	if err != nil {
		return meta
	}
	var pkg struct {
		Name        string `json:"name"`
		DisplayName string `json:"displayName"`
		Description string `json:"description"`
		Kazusa      struct {
			SystemAgent          string   `json:"systemAgent"`
			DefaultUserCharacter string   `json:"defaultUserCharacter"`
			DefaultCharacters    []string `json:"defaultCharacters"`
			DefaultStartDate     string   `json:"defaultStartDate"`
			Config               struct {
				Welcome []string `json:"welcome"`
				Taskman struct {
					Categories []string `json:"categories"`
				} `json:"taskman"`
				User    struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"user"`
				World struct {
					Title   string `json:"title"`
					Summary string `json:"summary"`
				} `json:"world"`
			} `json:"config"`
		} `json:"kazusa"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return meta
	}
	switch {
	case pkg.Kazusa.Config.World.Title != "":
		meta.Title = pkg.Kazusa.Config.World.Title
	case pkg.DisplayName != "":
		meta.Title = pkg.DisplayName
	case pkg.Name != "":
		meta.Title = pkg.Name
	}
	switch {
	case pkg.Kazusa.Config.World.Summary != "":
		meta.Summary = pkg.Kazusa.Config.World.Summary
	case pkg.Description != "":
		meta.Summary = pkg.Description
	}
	meta.SystemAgent = pkg.Kazusa.SystemAgent
	meta.DefaultUserCharacter = pkg.Kazusa.DefaultUserCharacter
	meta.DefaultCharacters = pkg.Kazusa.DefaultCharacters
	meta.DefaultStartDate = pkg.Kazusa.DefaultStartDate
	meta.Activities = pkg.Kazusa.Config.Taskman.Categories
	meta.Welcome = pkg.Kazusa.Config.Welcome
	if pkg.Kazusa.Config.User.ID != "" {
		meta.UserID = pkg.Kazusa.Config.User.ID
	}
	if pkg.Kazusa.Config.User.Name != "" {
		meta.UserName = pkg.Kazusa.Config.User.Name
	}
	return meta
}

// syncWorldDefaults applies defaultCharacters onstage roster, seeds direct chats for
// active characters + system agent, and delivers the world's welcome message once.
func (s *Server) syncWorldDefaults() {
	meta := s.loadWorldMeta()
	_, _, simSec := s.world.State()
	simMS := int64(simSec * 1000)

	// 1. Seed initial active onstage roster ONLY on an untouched world (matching `stage/stage.ts:179` `untouched()`),
	// so owner changes to who's active persist across server restarts.
	if len(meta.DefaultCharacters) > 0 && s.stage != nil {
		untouched := len(s.store.ListAgentIDs("stage")) == 0
		active := make(map[string]bool, len(meta.DefaultCharacters)+1)
		for _, id := range meta.DefaultCharacters {
			active[id] = true
		}
		if meta.SystemAgent != "" {
			active[meta.SystemAgent] = true
		}
		chars, _ := s.store.ListCharacters()
		for _, c := range chars {
			// Also clear old fallback console_room assignments on non-console NPCs.
			if c.ID != meta.SystemAgent && c.ID != "arona" && c.Location == "console_room" {
				_ = s.store.MoveCharacter(c.ID, "")
			}
			if untouched {
				_ = s.stage.SetOnstage(c.ID, active[c.ID], simMS)
			}
		}
	}

	// 2. Seed clean direct chats for systemAgent + defaultCharacters (never leave junk "Audit Group").
	chatsMu.Lock()
	var chats []persistedChat
	_ = s.store.GetWorldJSON("kazusa_chats", &chats)
	cleaned := make([]persistedChat, 0, len(chats))
	seen := map[string]bool{}
	for _, c := range chats {
		if strings.HasPrefix(c.Name, "Audit Group") {
			continue
		}
		if !seen[c.ID] {
			seen[c.ID] = true
			cleaned = append(cleaned, c)
		}
	}
	addDirect := func(charID string) {
		if charID == "" || charID == meta.DefaultUserCharacter {
			return
		}
		cid := "direct:" + charID
		if seen[cid] {
			return
		}
		seen[cid] = true
		cleaned = append(cleaned, persistedChat{
			ID:         cid,
			SessionKey: "agent:" + charID + ":chat:direct:" + meta.UserID,
			Type:       "direct",
			Name:       s.actorName(charID),
			Members:    []string{meta.UserID, charID},
		})
	}
	if meta.SystemAgent != "" {
		addDirect(meta.SystemAgent)
	} else {
		addDirect("arona")
	}
	_ = s.saveChats(cleaned)
	chatsMu.Unlock()

	// 3. Legacy store welcome fallback only when msgSvc is absent; real delivery lives
	// exclusively in the `kazusa-welcome` service (`messaging/welcome.ts:43-73`).
	if s.msgSvc == nil && len(meta.Welcome) > 0 {
		var welcomed bool
		if !s.store.GetWorldJSON("welcome_sent", &welcomed) || !welcomed {
			sysID := meta.SystemAgent
			if sysID == "" {
				sysID = "arona"
			}
			cid := "direct:" + sysID
			var nonEmpty []string
			for _, line := range meta.Welcome {
				if t := strings.TrimSpace(line); t != "" {
					nonEmpty = append(nonEmpty, t)
				}
			}
			if len(nonEmpty) > 0 {
				existing, _ := s.store.RecentMessages(cid, 1)
				if len(existing) == 0 {
					for _, line := range nonEmpty {
						_, _ = s.store.AppendMessage(simSec, cid, sysID, line)
					}
				}
				_ = s.store.SetWorldJSON("welcome_sent", true)
			}
		}
	}
}
