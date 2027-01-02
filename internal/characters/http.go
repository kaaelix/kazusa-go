package characters

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
)

// CharacterTaskInfo matches `CharacterStatus.task` on the wire (#283: description & endAt optional for played activities).
type CharacterTaskInfo struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
	StartedAt   int64  `json:"startedAt"`
	EndAt       *int64 `json:"endAt,omitempty"`
}

// CharacterFailureInfo matches `CharacterStatus.failure` / `decisionFailure`.
type CharacterFailureInfo struct {
	Error    string `json:"error"`
	At       int64  `json:"at"`
	Reason   string `json:"reason,omitempty"`
	Provider string `json:"provider,omitempty"`
}

// CharacterStatus matches `CharacterStatus` in kazusa-ref `characters/http.ts`.
type CharacterStatus struct {
	Task            *CharacterTaskInfo    `json:"task,omitempty"`
	Brain           string                `json:"brain"`
	ComposingIn     []string              `json:"composingIn"`
	Queued          int                   `json:"queued"`
	Onstage         bool                  `json:"onstage"`
	OffstageSince   *int64                `json:"offstageSince,omitempty"`
	PlayedBy        string                `json:"playedBy,omitempty"`
	Failure         *CharacterFailureInfo `json:"failure,omitempty"`
	DecisionFailure *CharacterFailureInfo `json:"decisionFailure,omitempty"`
}

// CharacterSummary matches `CharacterSummary` on the wire.
type CharacterSummary struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	ShortName   string          `json:"shortName,omitempty"`
	Kind        string          `json:"kind"`
	AvatarURL   string          `json:"avatarUrl,omitempty"`
	PortraitURL string          `json:"portraitUrl,omitempty"`
	Summary     string          `json:"summary,omitempty"`
	Groups      []string        `json:"groups"`
	Aliases     []string        `json:"aliases"`
	Status      CharacterStatus `json:"status"`
}

// CharacterDetail matches `CharacterDetail` on the wire.
type CharacterDetail struct {
	CharacterSummary
	BodyMarkdown string `json:"bodyMarkdown"`
}

// CharacterData holds static wiki/identity data loaded for a character.
type CharacterData struct {
	Name        string   `json:"name"`
	ShortName   string   `json:"shortName,omitempty"`
	AvatarURL   string   `json:"avatarUrl,omitempty"`
	PortraitURL string   `json:"portraitUrl,omitempty"`
	Summary     string   `json:"summary,omitempty"`
	Groups      []string `json:"groups"`
	Aliases     []string `json:"aliases"`
	Lead        string   `json:"lead"`
}

// StageRecord represents a character's onstage/played state.
type StageRecord struct {
	Onstage  bool
	Since    int64
	PlayedBy string
	Activity *CharacterTaskInfo
}

// ViewerInfo represents the authenticated requester.
type ViewerInfo struct {
	ID   string
	Role string // "owner" | "collaborator"
}

// PlayedCharacter describes a player's currently controlled character.
type PlayedCharacter struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// PlayerEntry pairs a person id with the character id they play.
type PlayerEntry struct {
	PersonID  string
	Character string
}

// BrainStateSnapshot mirrors `perception.getBrainState(id)`.
type BrainStateSnapshot struct {
	Brain   string
	Queued  int
	Failure *CharacterFailureInfo
}

// CharactersHTTPDeps injects runtime dependencies matching `characters/http.ts`.
type CharactersHTTPDeps struct {
	WikiDir          func() string
	CastIDs          func() []string
	AllAgentIDs      func() []string
	WorkspaceDir     func(id string) string
	ConfiguredName   func(id string) string
	PortraitURL      func(id, workspaceDir string) string
	ConsoleFace      func() string
	LookupTask       func(id string) *CharacterTaskInfo
	GetBrainState    func(id string) BrainStateSnapshot
	DecisionFailure  func(id string) *CharacterFailureInfo
	GetComposingIn   func(id string) []string
	LookupStage      func(id string) (StageRecord, bool)
	SetOnstage       func(id string, onstage bool, together []string) error
	StopTurn         func(id string)
	CreateCastEntry  func(id, workspaceDir string) error
	DeleteCastEntry  func(id string) error
	RestoreCastEntry func(id string) error
	RemovePage       func(id string) ([]string, error)
	HasPageOn        func(owner, target string) bool
	EverMet          func(id string) []string
	LastName         func(id string) (string, bool)
	LeaveGroups      func(id string) (settle func(ok bool), err error)
	Forget           func(id string) error
	BroadcastStatus  func(id string, status CharacterStatus)
	ViewerOf         func(r *http.Request) ViewerInfo
	PlayingOf        func(viewer ViewerInfo) *PlayedCharacter
	Play             func(personID string, characterID string, guard func(current string) bool) error
	SetPlayedActivity func(agentID, actType, description string, clear bool) error
	AllPlayers       func() []PlayerEntry
	ExpectAbsence    func(personID string)
	Warn             func(msg string)
}

// WikiPageIDs mirrors `wikiPageIds` in kazusa-ref `characters/http.ts`.
func WikiPageIDs(wikiDir string) map[string]bool {
	ids := make(map[string]bool)
	_ = filepath.WalkDir(wikiDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".md") {
			ids[strings.TrimSuffix(d.Name(), ".md")] = true
		}
		return nil
	})
	return ids
}

// LoadCharacterData mirrors `loadCharacterData` in kazusa-ref `characters/http.ts`.
func LoadCharacterData(deps CharactersHTTPDeps, agentID string) CharacterData {
	wikiDir := ""
	if deps.WikiDir != nil {
		wikiDir = deps.WikiDir()
	}
	var card *CharacterCard
	if wikiDir != "" {
		if c, ok := ReadCharacterCard(wikiDir, agentID); ok {
			card = &c
		}
	}
	configured := ""
	if deps.ConfiguredName != nil {
		configured = strings.TrimSpace(deps.ConfiguredName(agentID))
	}
	ws := ""
	if deps.WorkspaceDir != nil {
		ws = deps.WorkspaceDir(agentID)
	}
	avatarURL, _ := LocalAvatarURL(agentID, ws)
	portraitURL := ""
	if deps.PortraitURL != nil {
		portraitURL = deps.PortraitURL(agentID, ws)
	}

	name := configured
	if name == "" && card != nil && card.Page.Name != "" {
		name = card.Page.Name
	}
	if name == "" {
		name = agentID
	}

	shortName := ""
	if card != nil && card.Page.ShortName != "" && (configured == "" || configured == card.Page.Name) {
		shortName = card.Page.ShortName
	}

	groups := []string{}
	aliases := []string{}
	summary := ""
	lead := ""
	if card != nil {
		summary = card.Page.Summary
		lead = card.Page.Lead
		for _, g := range card.Page.Frontmatter.In {
			groups = append(groups, g.Ref)
		}
		for _, g := range card.Page.Frontmatter.LegacyGroups {
			if g.Level != "heard of" {
				groups = append(groups, g.Ref)
			}
		}
		aliases = append(aliases, card.Page.Aliases...)
	}

	return CharacterData{
		Name:        name,
		ShortName:   shortName,
		AvatarURL:   avatarURL,
		PortraitURL: portraitURL,
		Summary:     summary,
		Groups:      groups,
		Aliases:     aliases,
		Lead:        lead,
	}
}

// ResolveCharacterStatus mirrors `resolveCharacterStatus` in kazusa-ref `characters/http.ts`.
func ResolveCharacterStatus(agentID string, deps CharactersHTTPDeps) CharacterStatus {
	var task *CharacterTaskInfo
	if deps.LookupTask != nil {
		task = deps.LookupTask(agentID)
	}
	brain := BrainStateSnapshot{Brain: "idle"}
	if deps.GetBrainState != nil {
		brain = deps.GetBrainState(agentID)
		if brain.Brain == "" {
			brain.Brain = "idle"
		}
	}
	var stage StageRecord
	onstage := true
	hasStage := false
	if deps.LookupStage != nil {
		if sr, ok := deps.LookupStage(agentID); ok {
			stage = sr
			onstage = sr.Onstage
			hasStage = true
		}
	}
	composing := []string{}
	if deps.GetComposingIn != nil {
		if c := deps.GetComposingIn(agentID); len(c) > 0 {
			composing = append(composing, c...)
		}
	}
	var decFail *CharacterFailureInfo
	if deps.DecisionFailure != nil {
		decFail = deps.DecisionFailure(agentID)
	}

	// Played: only what the person says they are doing (#283).
	if stage.PlayedBy != "" {
		task = stage.Activity
	}
	status := CharacterStatus{
		Task:            task,
		Brain:           brain.Brain,
		ComposingIn:     composing,
		Queued:          brain.Queued,
		Onstage:         onstage,
		PlayedBy:        stage.PlayedBy,
		Failure:         brain.Failure,
		DecisionFailure: decFail,
	}
	if !onstage && hasStage {
		since := stage.Since
		status.OffstageSince = &since
	}
	return status
}

func makeSummary(id string, data CharacterData, status CharacterStatus) CharacterSummary {
	return CharacterSummary{
		ID:          id,
		Name:        data.Name,
		ShortName:   data.ShortName,
		Kind:        "agent",
		AvatarURL:   data.AvatarURL,
		PortraitURL: data.PortraitURL,
		Summary:     data.Summary,
		Groups:      data.Groups,
		Aliases:     data.Aliases,
		Status:      status,
	}
}

// RegisterCharactersHTTP registers all `/kazusa/character*`, `/kazusa/characters`,
// `/kazusa/player*`, and `/kazusa/avatar` routes matching `characters/http.ts`.
func RegisterCharactersHTTP(mux *http.ServeMux, deps CharactersHTTPDeps) {
	var castMu sync.Mutex

	allIDs := func() []string {
		if deps.AllAgentIDs != nil {
			return deps.AllAgentIDs()
		}
		if deps.CastIDs != nil {
			return deps.CastIDs()
		}
		return nil
	}
	castIDs := func() []string {
		if deps.CastIDs != nil {
			return deps.CastIDs()
		}
		return nil
	}
	wsDir := func(id string) string {
		if deps.WorkspaceDir != nil {
			return deps.WorkspaceDir(id)
		}
		return ""
	}
	viewerOf := func(r *http.Request) ViewerInfo {
		if deps.ViewerOf != nil {
			return deps.ViewerOf(r)
		}
		return ViewerInfo{ID: "owner", Role: "owner"}
	}
	broadcast := func(id string) {
		if deps.BroadcastStatus != nil {
			deps.BroadcastStatus(id, ResolveCharacterStatus(id, deps))
		}
	}
	consoleFace := func() string {
		if deps.ConsoleFace != nil {
			return deps.ConsoleFace()
		}
		return ""
	}
	warn := func(msg string) {
		if deps.Warn != nil {
			deps.Warn(msg)
		}
	}

	RegisterAvatarHTTP(mux, AvatarDeps{
		AgentIDs:     allIDs,
		WorkspaceDir: wsDir,
	})

	mux.HandleFunc("GET /kazusa/characters", func(w http.ResponseWriter, _ *http.Request) {
		ids := castIDs()
		chars := make([]CharacterSummary, 0, len(ids))
		for _, id := range ids {
			data := LoadCharacterData(deps, id)
			status := ResolveCharacterStatus(id, deps)
			chars = append(chars, makeSummary(id, data, status))
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"characters": chars})
	})

	mux.HandleFunc("POST /kazusa/character/stage", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			IDs     []string `json:"ids"`
			Onstage *bool    `json:"onstage"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 0); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if len(body.IDs) == 0 || len(body.IDs) > 500 || body.Onstage == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "ids (1..500) and onstage are required."})
			return
		}
		for _, id := range body.IDs {
			if id == "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "ids must be non-empty strings."})
				return
			}
		}
		onstage := *body.Onstage
		roster := make(map[string]bool)
		for _, id := range castIDs() {
			roster[id] = true
		}
		var unknown []string
		for _, id := range body.IDs {
			if !roster[id] {
				unknown = append(unknown, id)
			}
		}
		if len(unknown) > 0 {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{
				"error": "Character not found: " + strings.Join(unknown, ", "),
			})
			return
		}
		seen := make(map[string]bool)
		var group []string
		for _, id := range body.IDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			if !onstage && deps.LookupStage != nil {
				if sr, ok := deps.LookupStage(id); ok && sr.PlayedBy != "" {
					continue
				}
			}
			group = append(group, id)
		}
		statuses := make(map[string]CharacterStatus, len(group))
		for _, id := range group {
			if deps.SetOnstage != nil {
				if err := deps.SetOnstage(id, onstage, group); err != nil {
					httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
					return
				}
			}
			status := ResolveCharacterStatus(id, deps)
			if deps.BroadcastStatus != nil {
				deps.BroadcastStatus(id, status)
			}
			statuses[id] = status
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"statuses": statuses})
	})

	mux.HandleFunc("POST /kazusa/player", func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]json.RawMessage
		if err := httphelper.ReadJSONBody(r, &raw, 0); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		rawID, hasKey := raw["characterId"]
		if !hasKey {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "characterId is required (string or null)."})
			return
		}
		var charID *string
		if err := json.Unmarshal(rawID, &charID); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "characterId must be a string or null."})
			return
		}
		if charID != nil && *charID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "characterId must be non-empty."})
			return
		}
		castMu.Lock()
		defer castMu.Unlock()
		viewer := viewerOf(r)
		target := ""
		if charID != nil {
			target = *charID
			if !containsString(castIDs(), target) {
				httphelper.SendJSON(w, http.StatusNotFound, map[string]string{
					"error": "Character not found: " + target,
				})
				return
			}
			if target == consoleFace() {
				msg := "They're the world's console operator, so nobody can play them."
				if viewer.Role == "owner" {
					msg = "They're the console operator. Pick someone else for that first."
				}
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": msg})
				return
			}
		}
		var before *PlayedCharacter
		if deps.PlayingOf != nil {
			before = deps.PlayingOf(viewer)
		}
		if deps.Play != nil {
			if err := deps.Play(viewer.ID, target, nil); err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if viewer.Role == "collaborator" && target != "" && deps.ExpectAbsence != nil {
			deps.ExpectAbsence(viewer.ID)
		}
		var after *PlayedCharacter
		if deps.PlayingOf != nil {
			after = deps.PlayingOf(viewer)
		}
		changed := make(map[string]bool)
		if before != nil && before.ID != "" {
			changed[before.ID] = true
		}
		if after != nil && after.ID != "" {
			changed[after.ID] = true
		}
		for id := range changed {
			broadcast(id)
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"player": after})
	})

	// POST /kazusa/player/activity (#283): set or clear what the played character is doing.
	mux.HandleFunc("POST /kazusa/player/activity", func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]json.RawMessage
		if err := httphelper.ReadJSONBody(r, &raw, 256_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid JSON body"})
			return
		}
		rawAct, hasAct := raw["activity"]
		if !hasAct {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "activity is required (object or null)."})
			return
		}
		var act *struct {
			Type        *string `json:"type"`
			Description string  `json:"description"`
		}
		if err := json.Unmarshal(rawAct, &act); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid activity payload."})
			return
		}
		if act != nil && act.Type == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "activity.type is required."})
			return
		}
		castMu.Lock()
		defer castMu.Unlock()
		viewer := viewerOf(r)
		var actor *PlayedCharacter
		if deps.PlayingOf != nil {
			actor = deps.PlayingOf(viewer)
		}
		if actor == nil || actor.ID == "" {
			httphelper.SendJSON(w, http.StatusConflict, map[string]string{"error": "You're watching. Play as someone to do that."})
			return
		}
		if act != nil {
			if len([]rune(act.Description)) > 200 {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Activity description is at most 200 characters."})
				return
			}
			desc := strings.Join(strings.Fields(act.Description), " ")
			if deps.SetPlayedActivity != nil {
				if err := deps.SetPlayedActivity(actor.ID, strings.TrimSpace(*act.Type), desc, false); err != nil {
					httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
					return
				}
			}
		} else if deps.SetPlayedActivity != nil {
			if err := deps.SetPlayedActivity(actor.ID, "", "", true); err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		status := ResolveCharacterStatus(actor.ID, deps)
		broadcast(actor.ID)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"status": status})
	})

	mux.HandleFunc("POST /kazusa/player/release", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CharacterID string `json:"characterId"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 0); err != nil || body.CharacterID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Missing characterId"})
			return
		}
		if deps.AllPlayers != nil && deps.Play != nil {
			castMu.Lock()
			defer castMu.Unlock()
			for _, p := range deps.AllPlayers() {
				if p.Character == body.CharacterID {
					id := body.CharacterID
					if err := deps.Play(p.PersonID, "", func(cur string) bool { return cur == id }); err != nil {
						httphelper.SendJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
						return
					}
					broadcast(id)
					break
				}
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	mux.HandleFunc("POST /kazusa/character/create", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 0); err != nil || body.ID == "" || strings.TrimSpace(body.Name) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Missing id or name"})
			return
		}
		body.Name = strings.TrimSpace(body.Name)
		if len([]rune(body.Name)) > 120 {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Character name is at most 120 characters."})
			return
		}
		if !isValidCharacterSlug(body.ID) {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Character id must be lowercase letters, numbers, hyphens, or underscores."})
			return
		}
		castMu.Lock()
		defer castMu.Unlock()

		wikiDir := ""
		if deps.WikiDir != nil {
			wikiDir = deps.WikiDir()
		}
		taken := containsString(allIDs(), body.ID) || (wikiDir != "" && WikiPageIDs(wikiDir)[body.ID])
		ws := wsDir(body.ID)
		_, wsErr := os.Stat(ws)
		wsExists := ws != "" && wsErr == nil
		if taken || wsExists {
			httphelper.SendJSON(w, http.StatusConflict, map[string]string{
				"error": fmt.Sprintf("There is already a page or character called %s.", body.ID),
			})
			return
		}

		pagePath := CharacterPagePath(wikiDir, body.ID)
		nameJSON, _ := json.Marshal(body.Name)
		if err := os.MkdirAll(filepath.Dir(pagePath), 0o755); err != nil {
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
			return
		}
		pageContent := fmt.Sprintf("---\nname: %s\n---\n\n# %s\n", string(nameJSON), body.Name)
		if err := writeExclusive(pagePath, []byte(pageContent)); err != nil {
			httphelper.SendJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
			return
		}
		if ws != "" {
			if err := os.MkdirAll(filepath.Join(ws, "wiki"), 0o755); err != nil {
				_ = os.Remove(pagePath)
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
			if err := writeExclusive(filepath.Join(ws, "MEMORY.md"), []byte("# "+body.Name+"\n")); err != nil {
				_ = os.Remove(pagePath)
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		cleanup := func() {
			_ = os.Remove(pagePath)
			if ws != "" {
				_ = os.RemoveAll(ws)
			}
		}
		if deps.SetOnstage != nil {
			if err := deps.SetOnstage(body.ID, false, []string{body.ID}); err != nil {
				cleanup()
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if deps.CreateCastEntry != nil {
			if err := deps.CreateCastEntry(body.ID, ws); err != nil {
				cleanup()
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]string{"id": body.ID})
	})

	mux.HandleFunc("GET /kazusa/character/past", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if id == "" || !isValidCharacterSlug(id) {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid or missing id query parameter."})
			return
		}
		met := make(map[string]bool)
		if deps.EverMet != nil {
			for _, m := range deps.EverMet(id) {
				met[m] = true
			}
		}
		knownBy := []string{}
		for _, other := range castIDs() {
			if other == id {
				continue
			}
			hasPage := deps.HasPageOn != nil && deps.HasPageOn(other, id)
			if met[other] || hasPage {
				knownBy = append(knownBy, other)
			}
		}
		resp := map[string]any{
			"knownBy": knownBy,
			"used":    len(met) > 0 || len(knownBy) > 0,
		}
		if deps.LastName != nil {
			if name, ok := deps.LastName(id); ok {
				resp["name"] = name
				resp["used"] = true
			}
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	})

	mux.HandleFunc("POST /kazusa/character/delete", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ID string `json:"id"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 0); err != nil || body.ID == "" || !isValidCharacterSlug(body.ID) {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid or missing id"})
			return
		}
		castMu.Lock()
		defer castMu.Unlock()

		if !containsString(castIDs(), body.ID) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{"error": "Character not found: " + body.ID})
			return
		}
		if body.ID == consoleFace() {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{
				"error": "They're the console operator. Pick someone else for that first.",
			})
			return
		}
		if deps.LookupStage != nil {
			if sr, ok := deps.LookupStage(body.ID); ok && sr.PlayedBy != "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{
					"error": "They're being played. Whoever plays them has to stop first.",
				})
				return
			}
		}
		ws := wsDir(body.ID)
		erase := func() {
			if ws == "" {
				return
			}
			if err := os.RemoveAll(ws); err != nil {
				warn(fmt.Sprintf("Could not delete all of %s: %v", body.ID, err))
			}
		}
		if deps.SetOnstage != nil {
			if err := deps.SetOnstage(body.ID, false, []string{body.ID}); err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if deps.StopTurn != nil {
			deps.StopTurn(body.ID)
		}
		var settle func(bool)
		if deps.LeaveGroups != nil {
			var err error
			settle, err = deps.LeaveGroups(body.ID)
			if err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		var changed []string
		ok := false
		defer func() {
			if settle != nil {
				settle(ok)
			}
		}()
		if deps.DeleteCastEntry != nil {
			if err := deps.DeleteCastEntry(body.ID); err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		if deps.RemovePage != nil {
			var err error
			changed, err = deps.RemovePage(body.ID)
			if err != nil {
				if deps.RestoreCastEntry != nil {
					_ = deps.RestoreCastEntry(body.ID)
				}
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
				return
			}
		}
		ok = true
		erase()
		if deps.Forget != nil {
			if err := deps.Forget(body.ID); err != nil {
				warn(fmt.Sprintf("Could not delete all of %s: %v", body.ID, err))
			}
		}
		if changed == nil {
			changed = []string{}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"id":        body.ID,
			"changed":   changed,
			"relocated": []string{},
		})
	})

	mux.HandleFunc("GET /kazusa/character", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if id == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Missing required id query parameter."})
			return
		}
		if !containsString(castIDs(), id) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{"error": "Character not found: " + id})
			return
		}
		data := LoadCharacterData(deps, id)
		status := ResolveCharacterStatus(id, deps)
		detail := CharacterDetail{
			CharacterSummary: makeSummary(id, data, status),
			BodyMarkdown:     data.Lead,
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"character": detail})
	})
}

func writeExclusive(path string, content []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(content)
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

func isValidCharacterSlug(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	c0 := id[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	for i := 1; i < len(id); i++ {
		c := id[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_'
		if !ok {
			return false
		}
	}
	return true
}
