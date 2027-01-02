package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/skills"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
	"github.com/google/uuid"
)

type sqliteClockStore struct {
	st *store.Store
}

func (cs sqliteClockStore) Load() (clock.PersistedRecord, bool, error) {
	var rec clock.PersistedRecord
	if cs.st.GetWorldJSON("clock_v2", &rec) {
		return rec, true, nil
	}
	var legacy struct {
		Running bool    `json:"running"`
		Speed   float64 `json:"speed"`
		SimTime float64 `json:"simTime"`
	}
	if cs.st.GetWorldJSON("clock", &legacy) {
		sp := 0.0
		if legacy.Running && legacy.Speed > 0 {
			sp = legacy.Speed
		}
		return clock.PersistedRecord{
			SimTime: int64(legacy.SimTime * 1000),
			Speed:   sp,
			Ran:     legacy.Running || legacy.SimTime > 0,
		}, true, nil
	}
	return clock.PersistedRecord{}, false, nil
}

func (cs sqliteClockStore) Save(rec clock.PersistedRecord) error {
	return cs.st.SetWorldJSON("clock_v2", rec)
}

var (
	wirePlacesMu  sync.Mutex
	wirePlacesKey string
	wirePlacesVal []location.WirePlace
)

func invalidatePlacesCache() {
	wirePlacesMu.Lock()
	wirePlacesKey = ""
	wirePlacesVal = nil
	wirePlacesMu.Unlock()
}

func (s *Server) characterIDs() []string {
	chars, _ := s.store.ListCharacters()
	ids := make([]string, 0, len(chars))
	for _, c := range chars {
		ids = append(ids, c.ID)
	}
	return ids
}

func (s *Server) playingActorFor(viewerID string) *characters.PlayedCharacter {
	if s.stage == nil || viewerID == "" {
		return nil
	}
	chars, _ := s.store.ListCharacters()
	for _, c := range chars {
		sr := s.stage.Get(c.ID)
		if sr.PlayedBy != "" && sr.PlayedBy == viewerID {
			return &characters.PlayedCharacter{ID: c.ID, Name: c.Name}
		}
	}
	return nil
}

// viewerPersonID resolves the authenticated requester's person ID (matching `players.of(viewer)` in kazusa-ref):
// collaborator -> X-Kazusa-Person ID, visitor -> "", owner -> world operator ID.
func (s *Server) viewerPersonID(r *http.Request) (personID string, isOwner bool) {
	if v, ok := AuthViewerFromContext(r.Context()); ok {
		switch v.Role {
		case "collaborator":
			if v.Person != nil {
				meta := s.loadWorldMeta()
				// Match `player.ts:93-95`: reject collaborators impersonating the operator ID.
				if meta.UserID != "" && v.Person.ID == meta.UserID {
					return "", false
				}
				return v.Person.ID, false
			}
			return "", false
		case "visitor":
			return "", false
		}
	}
	return s.loadWorldMeta().UserID, true
}

func (s *Server) isOwnerRequest(r *http.Request) bool {
	_, isOwner := s.viewerPersonID(r)
	return isOwner
}

// refuseSystemAgent mirrors `refuseSystemAgent` in kazusa-ref `http/helpers.ts:139-152`.
// Returns true and writes 403 if a non-owner attempts to read the system agent's private state.
func (s *Server) refuseSystemAgent(w http.ResponseWriter, r *http.Request, agentID string) bool {
	if agentID == "" || s.isOwnerRequest(r) {
		return false
	}
	meta := s.loadWorldMeta()
	if meta.SystemAgent != "" && agentID == meta.SystemAgent {
		httphelper.SendJSON(w, http.StatusForbidden, map[string]string{
			"error": "Only the owner can read the system agent's thoughts and memory.",
		})
		return true
	}
	return false
}

// characterSkillSummary discovers world and character skills via internal/skills
// and formats concise instructions for the character's LLM system prompt.
func (s *Server) characterSkillSummary(charID string) string {
	var extraDirs []string
	if s.wikiDir != "" {
		// <worldDir>/shared/wiki -> <worldDir>/shared/skills
		worldSkills := filepath.Join(filepath.Dir(s.wikiDir), "skills")
		if fi, err := os.Stat(worldSkills); err == nil && fi.IsDir() {
			extraDirs = append(extraDirs, worldSkills)
		}
	}
	wsOf := func(id string) string {
		if s.workspacesDir == "" || id == "" || strings.Contains(id, "..") || strings.ContainsAny(id, "/\\") {
			return ""
		}
		return filepath.Join(s.workspacesDir, id)
	}
	found := skills.CharacterSkills(extraDirs, []string{charID}, skills.EngineSkills(), wsOf)
	if len(found) == 0 {
		return ""
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	var sb strings.Builder
	sb.WriteString("\n\nAvailable character/world skills:")
	for _, n := range names {
		desc := ""
		copies := found[n]
		if len(copies) > 0 {
			desc = strings.TrimSpace(copies[0].Description)
			for _, cp := range copies {
				if cp.Owner == charID {
					desc = strings.TrimSpace(cp.Description)
					break
				}
			}
		}
		if desc != "" {
			fmt.Fprintf(&sb, "\n- %s: %s", n, desc)
		} else {
			fmt.Fprintf(&sb, "\n- %s", n)
		}
	}
	return sb.String()
}

var skillsSyncMu sync.Mutex

func (s *Server) syncCharacterSkills() map[string]any {
	skillsSyncMu.Lock()
	defer skillsSyncMu.Unlock()
	core.ClearSkillCaches()
	var extra []string
	if s.wikiDir != "" {
		ws := filepath.Join(filepath.Dir(s.wikiDir), "skills")
		if fi, err := os.Stat(ws); err == nil && fi.IsDir() {
			extra = append(extra, ws)
		}
	}
	var agentIDs []string
	if s.store != nil {
		if chars, err := s.store.ListCharacters(); err == nil {
			agentIDs = make([]string, 0, len(chars))
			for _, c := range chars {
				agentIDs = append(agentIDs, c.ID)
			}
		}
	}
	found := skills.CharacterSkills(extra, agentIDs, skills.EngineSkills(), s.safeWorkspaceDir)
	sharedSet := map[string]bool{}
	ownSets := map[string]map[string]bool{}
	allNames := make([]string, 0, len(found))
	prevRevs := map[string]string{}
	if s.store != nil {
		_ = s.store.GetWorldJSON("skills_revisions", &prevRevs)
	}
	nextRevs := make(map[string]string, len(found))
	changedSet := map[string]bool{}
	wr := s.worldRootDir()
	for name, copies := range found {
		allNames = append(allNames, name)
		for _, cp := range copies {
			if cp.Owner == "world" {
				sharedSet[name] = true
			} else {
				if ownSets[cp.Owner] == nil {
					ownSets[cp.Owner] = map[string]bool{}
				}
				ownSets[cp.Owner][name] = true
			}
		}
		rev := skills.SkillRevision(name, copies, wr)
		nextRevs[name] = rev
		if prevRevs[name] != rev {
			changedSet[name] = true
		}
	}
	goneNames := []string{}
	for oldName := range prevRevs {
		if _, still := nextRevs[oldName]; !still {
			goneNames = append(goneNames, oldName)
			changedSet[oldName] = true
		}
	}
	if s.store != nil {
		_ = s.store.SetWorldJSON("skills_revisions", nextRevs)
	}
	sharedNames := make([]string, 0, len(sharedSet))
	for n := range sharedSet {
		sharedNames = append(sharedNames, n)
	}
	ownNames := make(map[string][]string, len(ownSets))
	for owner, set := range ownSets {
		list := make([]string, 0, len(set))
		for n := range set {
			list = append(list, n)
		}
		sort.Strings(list)
		ownNames[owner] = list
	}
	changedNames := make([]string, 0, len(changedSet))
	for n := range changedSet {
		changedNames = append(changedNames, n)
	}
	sort.Strings(allNames)
	sort.Strings(sharedNames)
	sort.Strings(changedNames)
	sort.Strings(goneNames)
	return map[string]any{
		"shared": sharedNames, "own": ownNames, "changed": changedNames, "gone": goneNames, "skills": allNames,
	}
}

// registerWiredRoutes mounts the full ported internal/* HTTP packages directly:
//   - internal/clock        (POST /kazusa/clock)
//   - internal/desires      (GET /kazusa/desires)
//   - internal/characters   (GET /kazusa/characters, GET /kazusa/character, GET /kazusa/avatar,
//                            POST /kazusa/player, POST /kazusa/player/release,
//                            POST /kazusa/character/stage, POST /kazusa/character/create,
//                            POST /kazusa/character/delete, GET /kazusa/character/past)
//   - internal/location     (GET /kazusa/places, POST /kazusa/places/edit,
//                            GET /kazusa/locations, POST /kazusa/move)
func (s *Server) registerWiredRoutes(mux *http.ServeMux) {
	if s.stage != nil {
		if stCfg, ok := s.pluginStageConfig(); ok {
			s.stage.Configure(stCfg)
		}
	}
	zeroSpeed := 0.0
	_, _, initSimSec := s.world.State()
	initTimeMS := int64(initSimSec * 1000)
	defSpeed := &zeroSpeed
	if cfgStartMS, cfgSpeed := s.pluginClockConfig(); cfgStartMS != nil || cfgSpeed != nil {
		if cfgStartMS != nil {
			initTimeMS = *cfgStartMS
		}
		if cfgSpeed != nil {
			defSpeed = cfgSpeed
		}
	}
	clk, err := clock.New(clock.Options{
		Store:        sqliteClockStore{st: s.store},
		InitialTime:  initTimeMS,
		DefaultSpeed: defSpeed,
		// Match #291 (`clock/register.ts:52-55`): every world starts paused; KAZUSA_LOADED_SAVE only clears stale hold.
		StartPaused: true,
		LoadedSave:  os.Getenv("KAZUSA_LOADED_SAVE") == "1",
	})
	if err == nil {
		_ = clk.Init()
		snap := clk.Now()
		// Keep sim.World strictly in sync with internal/clock so the UI never says
		// "paused" while sim.World silently ticks in the background.
		s.world.SyncFromClock(snap.Speed > 0, snap.Speed, float64(snap.SimTime)/1000.0)
		clk.OnChange(func(snap, before clock.Snapshot) {
			s.world.SyncFromClock(snap.Speed > 0, snap.Speed, float64(snap.SimTime)/1000.0)
			// Broadcast `clock` SSE on every change (play, pause, speed, advance) (`clock/http.ts`).
			s.world.Broadcast("clock", nil, nil)
			if s.taskWakes != nil {
				s.taskWakes.Rearm()
			}
			if s.arrivalWakes != nil {
				s.arrivalWakes.Rearm()
			}
			if before.Speed <= 0 && snap.Speed > 0 {
				// Matches providers/pause.ts `resetOnResume`: clear benched keys & guard stale failures.
				s.providerPause().ResetOnResume(time.Now().UnixMilli())
				// Matches perception/register.ts & perception.ts:1274-1279: drain queued & deferred items when clock resumes.
				if s.perception != nil {
					go s.perception.Resume()
				}
				go s.drainAllDeferredStimuli()
			}
			if s.engine != nil {
				s.engine.Wake()
			}
		})
		s.clk = clk
		msMgr := s.milestonesMgr()
		clk.RegisterHTTP(mux, func() {
			msMgr.Reach("firstPlay")
			s.world.Broadcast("clock.play", nil, nil)
		})
	}

	s.desiresSvc = &desires.Service{
		Config: s.pluginDesiresConfig(),
		Cast: func() []string {
			roster := s.castRosterMap()
			ids := make([]string, 0, len(roster))
			for id := range roster {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			return ids
		},
		Entries: func() map[string]desires.DesireRecord {
			out := make(map[string]desires.DesireRecord)
			for _, id := range s.store.ListAgentIDs("desires") {
				var rec desires.DesireRecord
				if s.store.GetAgentJSON(id, "desires", &rec) {
					out[id] = rec
				}
			}
			return out
		},
	}
	s.desiresSvc.OnChange(func(agentID string, rec desires.DesireRecord) {
		if s.world != nil && agentID != "" {
			s.world.Broadcast("desires", []string{agentID}, map[string]any{"characterId": agentID, "record": rec})
		}
	})
	s.desiresSvc.RegisterHTTP(mux)

	wsDir := func(id string) string {
		if s.workspacesDir == "" || id == "" || strings.Contains(id, "..") || strings.ContainsAny(id, "/\\") {
			return ""
		}
		return filepath.Join(s.workspacesDir, id)
	}
	viewerOf := func(r *http.Request) characters.ViewerInfo {
		if v, ok := AuthViewerFromContext(r.Context()); ok {
			if v.Role == "collaborator" && v.Person != nil {
				return characters.ViewerInfo{ID: v.Person.ID, Role: "collaborator"}
			}
			if v.Role == "visitor" {
				return characters.ViewerInfo{ID: "", Role: "visitor"}
			}
		}
		return characters.ViewerInfo{ID: s.loadWorldMeta().UserID, Role: "owner"}
	}
	var deletedBackup map[string]store.Character
	deletedBackup = make(map[string]store.Character)
	var backupMu sync.Mutex

	// Wire collaborator 30m idle absence auto-release (`stage/absence.ts`).
	if s.absence == nil {
		s.absence = stage.NewAbsence(func(personID string) {
			if s.stage == nil {
				return
			}
			s.playMu.Lock()
			defer s.playMu.Unlock()
			pc := s.playingActorFor(personID)
			if pc == nil || pc.ID == "" {
				return
			}
			simMS := s.currentSimMS()
			sr := s.stage.Get(pc.ID)
			playedSince := sr.PlayedSince
			if playedSince <= 0 {
				playedSince = sr.SinceMS
			}
			wasBroughtOn := sr.BroughtOn
			wasActivity := sr.Activity
			if err := s.stage.ReleasePlayer(pc.ID, simMS); err != nil {
				fmt.Fprintf(os.Stderr, "[stage] absence release failed for %s: %v\n", pc.ID, err)
				return
			}
			if wasActivity != nil {
				s.finishPlayedActivity(pc.ID, *wasActivity, simMS)
			}
			if meta := s.loadWorldMeta(); wasBroughtOn && personID != meta.UserID && personID != "owner" {
				// Match stage/register.ts:173-181: resume desires before sending brought-on character offstage.
				s.resumeDesiresIfElapsed(pc.ID, playedSince, simMS)
				if err := s.stage.SetOnstage(pc.ID, false, simMS); err != nil {
					fmt.Fprintf(os.Stderr, "[stage] absence offstage failed for %s: %v\n", pc.ID, err)
				}
				if s.msgSvc != nil {
					s.msgSvc.Interrupt(pc.ID, nil)
					var locRec location.LocationRecord
					if s.store.GetAgentJSON(pc.ID, "location", &locRec) && locRec.PlaceID != "" {
						s.msgSvc.LeavePlace(pc.ID, locRec.PlaceID, "", simMS)
					}
				}
				if s.slots != nil {
					s.slots.CancelWait(pc.ID)
				}
				if s.taskWakes != nil {
					s.taskWakes.Set(pc.ID, nil)
				}
				if s.arrivalWakes != nil {
					s.arrivalWakes.Set(pc.ID, nil)
				}
				if s.perception != nil {
					s.perception.ForgetForeseen(pc.ID)
				}
			} else {
				s.handBackCharacter(pc.ID, playedSince, simMS)
			}
			s.world.Broadcast("player", nil, nil)
			s.world.Broadcast("status", []string{pc.ID}, map[string]any{"id": pc.ID})
		}, stage.AwayMS)
	}

	characters.RegisterCharactersHTTP(mux, characters.CharactersHTTPDeps{
		WikiDir: func() string { return s.wikiDir },
		CastIDs: func() []string {
			all := s.characterIDs()
			sys := s.loadWorldMeta().SystemAgent
			if sys == "" {
				return all
			}
			out := make([]string, 0, len(all))
			for _, id := range all {
				if id != sys {
					out = append(out, id)
				}
			}
			return out
		},
		AllAgentIDs:  s.characterIDs,
		WorkspaceDir: wsDir,
		PortraitURL:  scene.DefaultPortraitURL,
		ConsoleFace:  func() string { return s.consoleIDs().Member },
		ConfiguredName: func(id string) string {
			if c, ok := s.store.GetCharacter(id); ok && c.Name != "" && c.Name != id {
				return c.Name
			}
			return ""
		},
		GetBrainState: func(id string) characters.BrainStateSnapshot {
			if s.perception != nil {
				bs := s.perception.GetBrainState(id)
				var fail *characters.CharacterFailureInfo
				if bs.Failure != nil {
					fail = &characters.CharacterFailureInfo{
						Error:    bs.Failure.Error,
						At:       bs.Failure.At,
						Reason:   bs.Failure.Reason,
						Provider: bs.Failure.Provider,
					}
				}
				return characters.BrainStateSnapshot{Brain: bs.Brain, Queued: bs.Queued, Failure: fail}
			}
			return characters.BrainStateSnapshot{Brain: "idle"}
		},
		ExpectAbsence: func(personID string) {
			if s.absence != nil && personID != "" {
				s.absence.Expect(personID)
			}
		},
		DecisionFailure: s.decisionFailureOf,
		StopTurn: func(id string) {
			if s.limiter != nil {
				s.limiter.StopAgent(id, "deleted")
			}
			if s.msgSvc != nil {
				s.msgSvc.Interrupt(id, nil)
			}
			if s.slots != nil {
				s.slots.CancelWait(id)
			}
		},
		EverMet: func(id string) []string {
			if s.msgSvc != nil {
				return s.msgSvc.EverMet(id)
			}
			return nil
		},
		LastName: func(id string) (string, bool) {
			if s.msgSvc != nil {
				return s.msgSvc.LastName(id)
			}
			return "", false
		},
		LeaveGroups: func(id string) (func(bool), error) {
			if s.msgSvc != nil {
				return s.msgSvc.LeaveGroups(id), nil
			}
			return func(bool) {}, nil
		},
		GetComposingIn: func(id string) []string {
			if s.msgSvc != nil {
				return s.msgSvc.GetComposingChats(id)
			}
			return nil
		},
		LookupTask: func(id string) *characters.CharacterTaskInfo {
			var t taskman.ActiveTask
			if !s.store.GetAgentJSON(id, "task", &t) || t.ID == "" {
				return nil
			}
			_, _, simSec := s.world.State()
			if t.IsFinished(int64(simSec * 1000)) {
				return nil
			}
			endAt := t.EndAtMS
			return &characters.CharacterTaskInfo{
				ID:          t.ID,
				Type:        string(t.Type),
				Description: t.Description,
				StartedAt:   t.StartedAtMS,
				EndAt:       &endAt,
			}
		},
		LookupStage: func(id string) (characters.StageRecord, bool) {
			if s.stage == nil {
				return characters.StageRecord{Onstage: true}, true
			}
			sr := s.stage.Get(id)
			var act *characters.CharacterTaskInfo
			if sr.Activity != nil {
				act = &characters.CharacterTaskInfo{
					ID:          sr.Activity.ID,
					Type:        sr.Activity.Type,
					Description: sr.Activity.Description,
					StartedAt:   sr.Activity.StartedAt,
				}
			}
			return characters.StageRecord{
				Onstage:  sr.Onstage,
				Since:    sr.SinceMS,
				PlayedBy: sr.PlayedBy,
				Activity: act,
			}, true
		},
		SetOnstage: func(id string, onstage bool, _ []string) error {
			if s.stage == nil {
				return nil
			}
			simMS := s.currentSimMS()
			prev := s.stage.Get(id)
			if prev.Onstage == onstage {
				return nil
			}
			if err := s.stage.SetOnstage(id, onstage, simMS); err != nil {
				return err
			}
			if !onstage {
				// Match stageControl (`stage/register.ts:73-78` + `index.ts:646-658`):
				// interrupt speech, cancel wakes & queued slot wait, exit place, forget foreseen sightings.
				if s.msgSvc != nil {
					s.msgSvc.Interrupt(id, nil)
				}
				if s.slots != nil {
					s.slots.CancelWait(id)
				}
				if s.taskWakes != nil {
					s.taskWakes.Set(id, nil)
				}
				if s.arrivalWakes != nil {
					s.arrivalWakes.Set(id, nil)
				}
				if s.msgSvc != nil {
					var locRec location.LocationRecord
					placeID := ""
					if s.store.GetAgentJSON(id, "location", &locRec) && locRec.PlaceID != "" {
						placeID = locRec.PlaceID
					} else if c, ok := s.store.GetCharacter(id); ok {
						placeID = c.Location
					}
					if placeID != "" {
						s.msgSvc.LeavePlace(id, placeID, "", simMS)
					}
				}
				if s.perception != nil {
					s.perception.ForgetForeseen(id)
				}
				return nil
			}
			// Match stageControl (`stage/register.ts:80-85` + `index.ts:646-658`):
			// 1. resumeDesires, 2. enter (location), 3. reschedule (task wake), 4. drain pending inbox only.
			// Idle characters with no pending inbox are woken gradually by `taskman/supervisor.ts`
			// (`maxAgentsPerTick * clockSpeed`), never all at once inside POST /kazusa/character/stage.
			if !prev.Onstage && prev.SinceMS > 0 {
				s.resumeDesiresIfElapsed(id, prev.SinceMS, simMS)
			}
			var locRec location.LocationRecord
			if !s.store.GetAgentJSON(id, "location", &locRec) || locRec.PlaceID == "" {
				if c, ok := s.store.GetCharacter(id); ok && c.Location != "" {
					locRec = location.LocationRecord{PlaceID: c.Location, Since: simMS}
					_ = s.store.SetAgentJSON(id, "location", locRec)
				}
			}
			if locRec.PlaceID != "" {
				s.world.Broadcast("move", []string{id}, map[string]any{"location": locRec.PlaceID})
				s.onLocationMoved(id, locRec, "", simMS)
			}
			// Reschedule existing task wake (matching `taskman/register.ts:204-214`).
			s.initTaskWakes()
			var t taskman.ActiveTask
			if s.store.GetAgentJSON(id, "task", &t) && t.ID != "" && s.stage.IsAIControlled(id) {
				key := fmt.Sprintf("%s@%d", t.ID, t.EndAtMS)
				var fired string
				_ = s.store.GetAgentJSON(id, "last_deadline_fired", &fired)
				if !t.IsFinished(simMS) || fired != key {
					endAt := t.EndAtMS
					s.taskWakes.Set(id, &endAt)
				}
			}
			if locRec.Trip != nil && s.stage.IsAIControlled(id) {
				if locRec.Trip.ArriveAt <= simMS {
					s.settleTripArrival(id, simMS)
				} else {
					arrAt := locRec.Trip.ArriveAt
					s.scheduleTripArrival(id, &arrAt)
				}
			}
			// Drain only pending inbox items that arrived while offstage (`perception.drain(id)`).
			if s.perception != nil {
				_ = s.perception.Drain(id)
			}
			return nil
		},
		BroadcastStatus: func(id string, status characters.CharacterStatus) {
			s.world.Broadcast("status", []string{id}, map[string]any{"id": id, "status": status})
		},
		ViewerOf: viewerOf,
		PlayingOf: func(v characters.ViewerInfo) *characters.PlayedCharacter {
			return s.playingActorFor(v.ID)
		},
		Play: func(personID, characterID string, guard func(current string) bool) error {
			if s.stage == nil {
				return nil
			}
			// Serialize concurrent play/stage transitions (`stage/register.ts` playControl queue).
			s.playMu.Lock()
			defer s.playMu.Unlock()
			simMS := s.currentSimMS()
			cur := ""
			if pc := s.playingActorFor(personID); pc != nil {
				cur = pc.ID
			}
			if cur == characterID || (guard != nil && !guard(cur)) {
				return nil
			}
			if characterID != "" {
				if curRec := s.stage.Get(characterID); curRec.PlayedBy != "" && curRec.PlayedBy != personID {
					return fmt.Errorf("%s is already being played.", characterID)
				}
			}
			if cur != "" && cur != characterID {
				sr := s.stage.Get(cur)
				playedSince := sr.PlayedSince
				if playedSince <= 0 {
					playedSince = sr.SinceMS
				}
				wasBroughtOn := sr.BroughtOn
				wasPlayedBy := sr.PlayedBy
				wasActivity := sr.Activity
				if err := s.stage.ReleasePlayer(cur, simMS); err != nil {
					return err
				}
				if wasActivity != nil {
					s.finishPlayedActivity(cur, *wasActivity, simMS)
				}
				// Match stage/register.ts:171-181: resume desires before sending brought-on collaborator character offstage.
				if meta := s.loadWorldMeta(); wasBroughtOn && wasPlayedBy != "" && wasPlayedBy != meta.UserID && wasPlayedBy != "owner" {
					s.resumeDesiresIfElapsed(cur, playedSince, simMS)
					if err := s.stage.SetOnstage(cur, false, simMS); err != nil {
						fmt.Fprintf(os.Stderr, "[stage] release offstage failed for %s: %v\n", cur, err)
					}
					if s.msgSvc != nil {
						s.msgSvc.Interrupt(cur, nil)
					}
					if s.slots != nil {
						s.slots.CancelWait(cur)
					}
					if s.taskWakes != nil {
						s.taskWakes.Set(cur, nil)
					}
					if s.arrivalWakes != nil {
						s.arrivalWakes.Set(cur, nil)
					}
					if s.perception != nil {
						s.perception.ForgetForeseen(cur)
					}
					if s.msgSvc != nil {
						var locRec location.LocationRecord
						if s.store.GetAgentJSON(cur, "location", &locRec) && locRec.PlaceID != "" {
							s.msgSvc.LeavePlace(cur, locRec.PlaceID, "", simMS)
						}
					}
				} else {
					s.handBackCharacter(cur, playedSince, simMS)
				}
			}
			if characterID != "" {
				prevRec := s.stage.Get(characterID)
				broughtOn := !prevRec.Onstage
				// Persist stage takeover FIRST atomically so no AI turn starts or state half-mutates on error.
				pName := s.actorName(personID)
				if meta := s.loadWorldMeta(); personID == meta.UserID || personID == "owner" {
					pName = meta.UserName
				}
				if err := s.stage.PlayAsPlayer(characterID, personID, pName, simMS, broughtOn); err != nil {
					return err
				}
				if broughtOn {
					if prevRec.SinceMS > 0 {
						s.resumeDesiresIfElapsed(characterID, prevRec.SinceMS, simMS)
					}
					var locRec location.LocationRecord
					if !s.store.GetAgentJSON(characterID, "location", &locRec) || locRec.PlaceID == "" {
						if c, ok := s.store.GetCharacter(characterID); ok && c.Location != "" {
							locRec = location.LocationRecord{PlaceID: c.Location, Since: simMS}
							_ = s.store.SetAgentJSON(characterID, "location", locRec)
						}
					}
					if locRec.PlaceID != "" {
						s.world.Broadcast("move", []string{characterID}, map[string]any{"location": locRec.PlaceID})
					}
				}
				s.settlePlayerTakeover(characterID, simMS)
			}
			s.world.Broadcast("player", nil, nil)
			return nil
		},
		SetPlayedActivity: func(agentID, actType, description string, clear bool) error {
			return s.setPlayedActivity(agentID, actType, description, clear)
		},
		AllPlayers: func() []characters.PlayerEntry {
			if s.stage == nil {
				return nil
			}
			var out []characters.PlayerEntry
			chars, _ := s.store.ListCharacters()
			for _, c := range chars {
				if sr := s.stage.Get(c.ID); sr.PlayedBy != "" {
					out = append(out, characters.PlayerEntry{PersonID: sr.PlayedBy, Character: c.ID})
				}
			}
			return out
		},
		CreateCastEntry: func(id, _ string) error {
			name := id
			if s.wikiDir != "" {
				if raw, err := os.ReadFile(wikilayout.CharacterFile(s.wikiDir, id)); err == nil {
					if pg := markdown.ParsePage(string(raw), ""); strings.TrimSpace(pg.Name) != "" {
						name = strings.TrimSpace(pg.Name)
					}
				}
			}
			return s.store.UpsertCharacter(store.Character{ID: id, Name: name})
		},
		DeleteCastEntry: func(id string) error {
			chars, _ := s.store.ListCharacters()
			for _, c := range chars {
				if c.ID == id {
					backupMu.Lock()
					deletedBackup[id] = c
					backupMu.Unlock()
					break
				}
			}
			_, err := s.store.DeleteCharacter(id)
			return err
		},
		RestoreCastEntry: func(id string) error {
			backupMu.Lock()
			c, ok := deletedBackup[id]
			backupMu.Unlock()
			if !ok {
				return nil
			}
			return s.store.UpsertCharacter(c)
		},
		RemovePage: func(id string) ([]string, error) {
			if s.wikiDir == "" {
				return nil, nil
			}
			p := wikilayout.CharacterFile(s.wikiDir, id)
			var pageName string
			var aliases []string
			if raw, err := os.ReadFile(p); err == nil {
				pg := markdown.ParsePage(string(raw), p)
				pageName = pg.Name
				aliases = pg.Aliases
			}
			if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			changed := []string{p}
			var workspaces []string
			if s.workspacesDir != "" {
				if entries, err := os.ReadDir(s.workspacesDir); err == nil {
					for _, e := range entries {
						if e.IsDir() {
							workspaces = append(workspaces, filepath.Join(s.workspacesDir, e.Name()))
						}
					}
				}
			}
			if unlinked, err := location.UnlinkPage(s.wikiDir, workspaces, id, pageName, aliases, s.worldRootDir()); err == nil {
				changed = append(changed, unlinked...)
			}
			s.invalidateFullMemoryIndex()
			return changed, nil
		},
		HasPageOn: func(owner, target string) bool {
			ws := wsDir(owner)
			if ws == "" {
				return false
			}
			if _, err := os.Stat(wikilayout.CharacterFile(filepath.Join(ws, "wiki"), target)); err == nil {
				return true
			}
			_, err := os.Stat(filepath.Join(ws, "wiki", "people", target+".md"))
			return err == nil
		},
		Forget: func(id string) error {
			chatsMu.Lock()
			chats := s.loadChats()
			filtered := make([]persistedChat, 0, len(chats))
			for _, c := range chats {
				if c.ID == "direct:"+id {
					continue
				}
				filtered = append(filtered, c)
			}
			err := s.saveChats(filtered)
			chatsMu.Unlock()
			// Clean all agent KV state namespaces (`state.ts:154-203`) by deleting rows instead of writing "null".
			for _, ns := range []string{
				"desires", "stats", "stage", "location", "task", "tasks", "familiarity",
				"deferred_stimuli", "records", "perception", "turn_notes", "turn-notes",
				"model_selection", "context_settings", "contextSettings", "memory",
				"inbox", "last_deadline_fired", "pace", "brain-closings", "sleep_runs",
				"ledger_tasks",
			} {
				_ = s.store.DeleteAgentState(id, ns)
			}
			_ = s.store.DeleteAgentState("agent:"+id, "contextSettings")
			if s.stage != nil {
				s.stage.Forget(id)
			}
			s.recordsFromMu.Lock()
			delete(s.recordsFrom, id)
			s.recordsFromMu.Unlock()
			if s.friends != nil {
				for _, other := range s.characterIDs() {
					if other != id {
						_, _ = s.friends.Remove(id, other)
					}
				}
			}
			if s.ledger != nil {
				s.ledger.ForgetAgent(id)
			}
			s.closingsStore().Forget(id)
			_ = s.selectionStore().DeleteScope(id)
			s.world.Broadcast("character.deleted", []string{id}, map[string]any{"id": id})
			return err
		},
	})

	backdropsDir := core.SharedDir(s.cfg.DataDir, "backdrops")
	if s.wikiDir != "" {
		backdropsDir = scene.BackdropsBeside(s.wikiDir)
	}
	loadLib := func() scene.BackdropLibrary {
		return scene.ReadBackdrops(backdropsDir)
	}
	location.RegisterLocationHTTP(mux, location.LocationHTTPDeps{
		FullPlaces: func() []location.WirePlace {
			lib := loadLib()
			if s.wikiDir != "" {
				cacheKey := s.wikiDir + "|" + lib.Key
				wirePlacesMu.Lock()
				cached := wirePlacesVal
				hit := wirePlacesKey == cacheKey && cached != nil
				wirePlacesMu.Unlock()
				if hit {
					return cached
				}
				bdSet := make(map[string]bool, len(lib.Order))
				for _, name := range lib.Order {
					bdSet[name] = true
				}
				if wf, err := location.LoadWorld(s.wikiDir, bdSet); err == nil && wf != nil && wf.Map != nil && len(wf.Map.Places) > 0 {
					ids := make([]string, 0, len(wf.Map.Places))
					for id := range wf.Map.Places {
						ids = append(ids, id)
					}
					sort.Slice(ids, func(i, j int) bool {
						return wf.Map.Places[ids[i]].Name < wf.Map.Places[ids[j]].Name
					})
					built := make([]location.WirePlace, 0, len(ids))
					for _, id := range ids {
						p := wf.Map.Places[id]
						aliases := make([]string, len(p.Aliases))
						copy(aliases, p.Aliases)
						conns := make([]markdown.Connection, len(p.Connections))
						for i, cn := range p.Connections {
							conns[i] = cn
							if cn.Ways != nil {
								conns[i].Ways = append([]markdown.Way(nil), cn.Ways...)
							} else {
								conns[i].Ways = []markdown.Way{}
							}
						}
						built = append(built, location.WirePlace{
							ID:           p.ID,
							Name:         p.Name,
							Aliases:      aliases,
							Parent:       p.Parent,
							Summary:      p.Summary,
							EntryMinutes: p.EntryMinutes,
							Connections:  conns,
							Map:          p.Map,
							Backdrop:     wf.Map.BackdropOf(p.ID),
							BodyMarkdown: p.BodyMarkdown,
						})
					}
					wirePlacesMu.Lock()
					wirePlacesKey = cacheKey
					wirePlacesVal = built
					wirePlacesMu.Unlock()
					return built
				}
			}
			// Fallback to SQLite places if wikiDir has no place graph.
			if s.worldMap != nil && len(s.worldMap.Places) > 0 {
				return nil
			}
			stored, _ := s.store.ListPlaces()
			out := make([]location.WirePlace, 0, len(stored))
			for _, p := range stored {
				out = append(out, location.WirePlace{
					ID:           p.ID,
					Name:         p.Name,
					Aliases:      []string{},
					Summary:      p.Description,
					Connections:  []markdown.Connection{},
					BodyMarkdown: p.Description,
				})
			}
			return out
		},
		WorldMap: func() *location.WorldMap { return s.worldMap },
		BackdropsWire: func() any {
			return scene.BackdropsOnWire(loadLib())
		},
		Times: func() []map[string]any {
			bands := s.pluginSceneTimes()
			out := make([]map[string]any, 0, len(bands))
			for _, b := range bands {
				out = append(out, map[string]any{"name": b.Name, "from": b.From})
			}
			return out
		},
		EditPlace: func(raw map[string]any) (any, error) {
			if s.wikiDir == "" {
				return nil, &location.PlaceEditError{Status: http.StatusConflict, Message: "wikiDir not configured"}
			}
			b, err := json.Marshal(raw)
			if err != nil {
				return nil, &location.PlaceEditError{Status: http.StatusBadRequest, Message: err.Error()}
			}
			var edit location.PlaceEditSpec
			if err := json.Unmarshal(b, &edit); err != nil {
				return nil, &location.PlaceEditError{Status: http.StatusBadRequest, Message: err.Error()}
			}
			wf, _ := location.LoadWorld(s.wikiDir, nil)
			var fm *location.FullWorldMap
			if wf != nil {
				fm = wf.Map
			}
			outcome, err := location.ApplyPlaceEdit(s.wikiDir, fm, edit, s.wikiDir)
			if err != nil {
				return nil, err
			}
			wsDirs := s.allWorkspaceDirs()
			for _, remID := range outcome.Remove {
				if _, remChanged, rerr := location.RemovePlacePages(s.wikiDir, wsDirs, remID, "", s.wikiDir, nil); rerr != nil {
					fmt.Fprintf(os.Stderr, "[location] RemovePlacePages failed for %s: %v\n", remID, rerr)
					outcome.Skipped = append(outcome.Skipped, remID)
				} else {
					outcome.Changed = append(outcome.Changed, remChanged...)
				}
			}
			for _, ren := range outcome.Renamed {
				if renChanged := location.RenameCards(wsDirs, ren.ID, ren.Name, s.wikiDir); len(renChanged) > 0 {
					outcome.Changed = append(outcome.Changed, renChanged...)
				}
			}
			s.invalidateFullMap()
			invalidatePlacesCache()
			s.invalidateFullMemoryIndex()
			changed := outcome.Changed
			if changed == nil {
				changed = []string{}
			}
			skipped := outcome.Skipped
			if skipped == nil {
				skipped = []string{}
			}
			relocated := make([]map[string]any, 0)
			if len(edit.Remove) > 0 {
				afterWorld, _ := location.LoadWorld(s.wikiDir, nil)
				if afterWorld != nil && afterWorld.Map != nil {
					simMS := s.currentSimMS()
					chars, _ := s.store.ListCharacters()
					for _, c := range chars {
						var locRec location.LocationRecord
						if !s.store.GetAgentJSON(c.ID, "location", &locRec) {
							locRec = location.LocationRecord{PlaceID: c.Location, Since: simMS}
						}
						if locRec.PlaceID == "" {
							continue
						}
						next := location.ComputeRelocation(locRec, simMS, fm, afterWorld.Map, nil, afterWorld.Homes[c.ID])
						if next != nil && next.Kind == "moved" && next.PlaceID != "" {
							from := locRec.PlaceID
							_ = s.store.MoveCharacter(c.ID, next.PlaceID)
							_ = s.store.SetAgentJSON(c.ID, "location", location.LocationRecord{PlaceID: next.PlaceID, Since: simMS})
							if s.msgSvc != nil {
								s.msgSvc.LeavePlace(c.ID, from, "", simMS)
							}
							s.world.Broadcast("move", []string{c.ID}, map[string]any{"location": next.PlaceID})
							relocated = append(relocated, map[string]any{"id": c.ID, "from": from, "to": next.PlaceID})
						}
					}
				}
			}
			return map[string]any{
				"changed":   changed,
				"relocated": relocated,
				"skipped":   skipped,
			}, nil
		},
		Participants: func() []string {
			all := s.characterIDs()
			if s.stage == nil {
				return all
			}
			out := make([]string, 0, len(all))
			for _, id := range all {
				if s.stage.IsOnstage(id) {
					out = append(out, id)
				}
			}
			return out
		},
		Record: func(id string) (location.LocationRecord, bool) {
			var rec location.LocationRecord
			if s.store.GetAgentJSON(id, "location", &rec) && rec.PlaceID != "" {
				return rec, true
			}
			chars, _ := s.store.ListCharacters()
			for _, c := range chars {
				if c.ID == id && c.Location != "" {
					return location.LocationRecord{PlaceID: c.Location, Since: 0}, true
				}
			}
			return location.LocationRecord{}, false
		},
		PlayingActorID: func(r *http.Request) (string, bool) {
			v := viewerOf(r)
			if v.ID == "" {
				return "", false
			}
			if pc := s.playingActorFor(v.ID); pc != nil {
				return pc.ID, true
			}
			return "", false
		},
		PlaceActor: func(actorID, placeID string) (location.LocationRecord, error) {
			// Matches kazusa-ref `location/http.test.ts:114-120`: refuse any place not on the world map.
			knownPlace := false
			if s.wikiDir != "" {
				if wf, err := location.LoadWorld(s.wikiDir, nil); err == nil && wf != nil && wf.Map != nil {
					_, knownPlace = wf.Map.Places[placeID]
				}
			}
			if !knownPlace && s.worldMap != nil {
				if _, ok := s.worldMap.ResolvePlace(placeID); ok {
					knownPlace = true
				}
			}
			if !knownPlace {
				if places, err := s.store.ListPlaces(); err == nil {
					for _, pl := range places {
						if pl.ID == placeID {
							knownPlace = true
							break
						}
					}
				}
			}
			if !knownPlace {
				return location.LocationRecord{}, fmt.Errorf("No place called %s.", placeID)
			}
			if err := s.store.MoveCharacter(actorID, placeID); err != nil {
				return location.LocationRecord{}, err
			}
			simMS := s.currentSimMS()
			// Match location/register.ts:1115-1122: no-op if already standing at placeID; onLocationMoved handles LeavePlace.
			var prevRec location.LocationRecord
			if s.store.GetAgentJSON(actorID, "location", &prevRec) && prevRec.PlaceID == placeID && prevRec.Trip == nil {
				return prevRec, nil
			}
			// Match #283 (`location/register.ts:1126`): moving somewhere else ends what a played character was doing here.
			_ = s.setPlayedActivity(actorID, "", "", true)
			rec := location.LocationRecord{PlaceID: placeID, Since: simMS}
			_ = s.store.SetAgentJSON(actorID, "location", rec)
			beforePlace := prevRec.PlaceID
			if prevRec.Trip != nil {
				beforePlace = ""
			}
			s.onLocationMoved(actorID, rec, beforePlace, simMS)
			s.world.Broadcast("move", []string{actorID}, map[string]any{"location": placeID})
			return rec, nil
		},
	})
}

// finishPlayedActivity logs `task.stopped` when a played character's activity ends (#283).
func (s *Server) finishPlayedActivity(agentID string, act stage.PlayedActivity, simMS int64) {
	st := s.skillTextLoader(agentID)
	line, ok, _ := st.Maybe("kazusa-results#ledger-finished", map[string]any{"type": act.Type})
	if !ok || strings.TrimSpace(line) == "" {
		line = fmt.Sprintf("Finished %s.", act.Type)
	}
	payload := map[string]any{"taskId": act.ID, "type": act.Type}
	if act.Description != "" {
		payload["description"] = act.Description
	}
	if s.ledger != nil {
		_ = s.ledger.Append(agentID, "tasks", line, simMS, "task.stopped", payload)
	}
	if s.world != nil {
		evObj := map[string]any{
			"id":      core.JournalKey(core.JournalIdentity{SimTime: float64(simMS), Kind: "task.stopped", Actors: []string{agentID}, Payload: payload}),
			"seq":     journalSeq(simMS, "task.stopped", []string{agentID}, payload),
			"simTime": simMS,
			"kind":    "task.stopped",
			"actors":  []string{agentID},
			"payload": payload,
		}
		s.world.Broadcast("journal", []string{agentID}, map[string]any{"event": evObj})
		s.world.Broadcast("status", []string{agentID}, map[string]any{"id": agentID})
	}
}

// setPlayedActivity mirrors `taskman.setPlayed` in kazusa-ref `taskman/register.ts` (#283).
func (s *Server) setPlayedActivity(agentID, actType, description string, clear bool) error {
	if s.stage == nil {
		return fmt.Errorf("Nobody is played here.")
	}
	var next *stage.PlayedActivity
	simMS := s.currentSimMS()
	if !clear {
		valid := false
		for _, cat := range s.worldActivityCategories() {
			if cat == actType {
				valid = true
				break
			}
		}
		if !valid {
			return fmt.Errorf(`This world has no activity "%s".`, actType)
		}
		next = &stage.PlayedActivity{
			ID:          uuid.NewString(),
			Type:        actType,
			Description: description,
			StartedAt:   simMS,
		}
	}
	prev, err := s.stage.SetActivity(agentID, next)
	if err != nil {
		return err
	}
	before := prev.Activity
	if next == nil && before == nil {
		return nil
	}
	if next == nil {
		s.finishPlayedActivity(agentID, *before, simMS)
		return nil
	}
	st := s.skillTextLoader(agentID)
	say := func(sec string, vals map[string]any, fallback string) string {
		if txt, ok, _ := st.Maybe("kazusa-results#"+sec, vals); ok && strings.TrimSpace(txt) != "" {
			return strings.TrimSpace(txt)
		}
		return fallback
	}
	var headParts []string
	if before != nil {
		headParts = append(headParts, say("ledger-finished", map[string]any{"type": before.Type}, fmt.Sprintf("Finished %s.", before.Type)))
	}
	headParts = append(headParts, say("ledger-started", map[string]any{"type": next.Type}, fmt.Sprintf("Started %s.", next.Type)))
	lines := []string{strings.Join(headParts, " ")}
	if next.Description != "" {
		lines = append(lines, say("ledger-now", map[string]any{"description": next.Description}, next.Description))
	}
	payload := map[string]any{"taskId": next.ID, "type": next.Type}
	if next.Description != "" {
		payload["description"] = next.Description
	}
	if before != nil {
		payload["replacedTaskId"] = before.ID
	}
	if s.ledger != nil {
		_ = s.ledger.Append(agentID, "tasks", strings.Join(lines, "\n"), simMS, "task.started", payload)
	}
	if s.world != nil {
		evObj := map[string]any{
			"id":      core.JournalKey(core.JournalIdentity{SimTime: float64(simMS), Kind: "task.started", Actors: []string{agentID}, Payload: payload}),
			"seq":     journalSeq(simMS, "task.started", []string{agentID}, payload),
			"simTime": simMS,
			"kind":    "task.started",
			"actors":  []string{agentID},
			"payload": payload,
		}
		s.world.Broadcast("journal", []string{agentID}, map[string]any{"event": evObj})
		s.world.Broadcast("status", []string{agentID}, map[string]any{"id": agentID})
	}
	return nil
}
