package httpapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

var activityToolNames = map[string]bool{
	"start_task": true,
	"delay_task": true,
}

func journalSeq(simMS int64, kind string, actors []string, payload map[string]any) int64 {
	return core.JournalSeq(core.JournalIdentity{
		SimTime: float64(simMS),
		Kind:    kind,
		Actors:  actors,
		Payload: payload,
	})
}

func (s *Server) worldRootDir() string {
	if s.wikiDir == "" {
		return ""
	}
	return filepath.Dir(filepath.Dir(s.wikiDir))
}

func (s *Server) consoleIDs() core.ConsoleIDs {
	meta := s.loadWorldMeta()
	agent := meta.SystemAgent
	if agent == "" {
		agent = "arona"
	}
	member := agent
	if wr := s.worldRootDir(); wr != "" {
		if face := core.ReadFace(wr); face != "" && (face == agent || s.castRosterMap()[face]) {
			member = face
		}
	}
	return core.ConsoleIDs{Agent: agent, Member: member}
}

// isConsoleTurn mirrors kazusa-ref `console.ts:64-90` (`brainFor` + `isConsoleChat`):
// when the console wears a cast character's face (e.g. ARONA in Kivotos), ONLY turns in
// the operator's direct chat (`user:*`) run as the console (`isOp = true`); in-world
// huddles, group chats, DMs with other characters, and tasks run as the character's own brain.
func (s *Server) isConsoleTurn(charID, chatID, sessionKey string) bool {
	cIDs := s.consoleIDs()
	if cIDs.Agent == "" {
		return false
	}
	// Dedicated console agent outside the cast always runs in console mode.
	if charID == cIDs.Agent && cIDs.Agent != cIDs.Member {
		return true
	}
	if charID != cIDs.Agent && charID != cIDs.Member {
		return false
	}
	meta := s.loadWorldMeta()
	if sessionKey != "" {
		if _, after, ok := strings.Cut(sessionKey, ":chat:"); ok && after != "" {
			if strings.HasPrefix(after, "direct:user:") || (meta.UserID != "" && after == "direct:"+meta.UserID) {
				return true
			}
			if strings.HasPrefix(after, "huddle:") || strings.HasPrefix(after, "group:") || strings.HasPrefix(after, "tasks:") {
				return false
			}
		}
	}
	if strings.HasPrefix(chatID, "huddle:") || strings.HasPrefix(chatID, "group:") || strings.HasPrefix(chatID, "tasks:") {
		return false
	}
	if strings.HasPrefix(chatID, "direct:user:") || (meta.UserID != "" && chatID == "direct:"+meta.UserID) {
		return true
	}
	if meta.UserID != "" && chatID != "" {
		if opCanon, err := messaging.CanonicalConversationID(cIDs.Member, "agent:"+cIDs.Member+":chat:direct:"+meta.UserID); err == nil && chatID == opCanon {
			return true
		}
	}
	if chatID != "" && s.msgSvc != nil && s.msgSvc.HasChat(chatID) {
		return core.IsConsoleChat(cIDs, s.msgSvc.MembersOf(chatID))
	}
	return false
}

func (s *Server) skillTextLoader(agentID string) core.SkillText {
	return core.SkillText{
		CandidateRoots: func() []string {
			var roots []string
			seen := map[string]bool{}
			addDir := func(d string) {
				if d == "" || seen[d] {
					return
				}
				if fi, err := os.Stat(d); err == nil && fi.IsDir() {
					seen[d] = true
					roots = append(roots, d)
				}
			}
			if ws := s.safeWorkspaceDir(agentID); ws != "" {
				addDir(filepath.Join(ws, "skills"))
			}
			if s.wikiDir != "" {
				// 1. World-level skills override (`<world>/shared/skills`).
				addDir(filepath.Join(filepath.Dir(s.wikiDir), "skills"))
				// 2. Reference Kazusa engine skills (`apps/kazusa/shared/skills`).
				kazusaRoot := filepath.Dir(filepath.Dir(filepath.Dir(s.wikiDir)))
				addDir(filepath.Join(kazusaRoot, "shared", "skills"))
				addDir(filepath.Join(kazusaRoot, "plugins", "kazusa", "skills"))
			}
			// 3. Bundled standalone kazusa-go engine skills (`./shared/skills` or `<exeDir>/../shared/skills`).
			if cwd, err := os.Getwd(); err == nil {
				addDir(filepath.Join(cwd, "shared", "skills"))
			}
			if exe, err := os.Executable(); err == nil {
				exeDir := filepath.Dir(exe)
				addDir(filepath.Join(exeDir, "shared", "skills"))
				addDir(filepath.Join(filepath.Dir(exeDir), "shared", "skills"))
			}
			if s.cfg.DataDir != "" {
				addDir(filepath.Join(filepath.Dir(s.cfg.DataDir), "shared", "skills"))
			}
			return roots
		},
	}
}

func (s *Server) appendTaskLedger(agentID, text string, simMS int64, kind string, payload map[string]any) {
	if s.ledger == nil || agentID == "" || (strings.TrimSpace(text) == "" && kind == "") {
		return
	}
	if err := s.ledger.Append(agentID, "tasks", text, simMS, kind, payload); err != nil {
		fmt.Fprintf(os.Stderr, "[taskman] ledger append failed for %s (%s): %v\n", agentID, kind, err)
	}
}

func (s *Server) ensureFullMap() *location.FullWorldMap {
	s.fullMapMu.RLock()
	fm := s.fullMap
	s.fullMapMu.RUnlock()
	if fm != nil || s.wikiDir == "" {
		return fm
	}
	s.fullMapMu.Lock()
	defer s.fullMapMu.Unlock()
	if s.fullMap != nil {
		return s.fullMap
	}
	if wf, err := location.LoadWorld(s.wikiDir, nil); err == nil && wf != nil {
		s.fullMap = wf.Map
	}
	return s.fullMap
}

func (s *Server) invalidateFullMap() {
	s.fullMapMu.Lock()
	s.fullMap = nil
	s.fullMapMu.Unlock()
}

func (s *Server) allWorkspaceDirs() []string {
	if s.workspacesDir == "" {
		return nil
	}
	entries, err := os.ReadDir(s.workspacesDir)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			out = append(out, filepath.Join(s.workspacesDir, e.Name()))
		}
	}
	return out
}

func (s *Server) initTaskWakes() {
	if s.taskWakes != nil {
		return
	}
	s.taskWakes = taskman.NewWakeSchedule(
		func() int64 { return s.currentSimMS() },
		func() float64 {
			if s.clk != nil {
				return s.clk.Now().Speed
			}
			_, sp, _ := s.world.State()
			return sp
		},
		func(agentID string) {
			go s.onTaskWakeFired(agentID)
		},
		30_000,
	)
}

func (s *Server) initArrivalWakes() {
	if s.arrivalWakes != nil {
		return
	}
	// Match location/register.ts:370-380: a walk over to do something settles when it arrives
	// on a timer of its own, without waking a check-in turn while the activity continues.
	s.arrivalWakes = taskman.NewWakeSchedule(
		func() int64 { return s.currentSimMS() },
		func() float64 {
			if s.clk != nil {
				return s.clk.Now().Speed
			}
			_, sp, _ := s.world.State()
			return sp
		},
		func(agentID string) {
			go func() {
				s.settleTripArrival(agentID, s.currentSimMS())
			}()
		},
		30_000,
	)
}

func (s *Server) scheduleTripArrival(agentID string, arriveAt *int64) {
	if agentID == "" {
		return
	}
	s.initArrivalWakes()
	s.arrivalWakes.Set(agentID, arriveAt)
}

func (s *Server) settleTripArrival(agentID string, nowMS int64) string {
	if s.store == nil || agentID == "" {
		return ""
	}
	s.tripArriveMu.Lock()
	defer s.tripArriveMu.Unlock()
	var locRec location.LocationRecord
	if !s.store.GetAgentJSON(agentID, "location", &locRec) || locRec.Trip == nil {
		return ""
	}
	fm := s.ensureFullMap()
	if fm == nil {
		return ""
	}
	arr, ok := location.Arrive(fm, locRec, nowMS)
	if !ok {
		return ""
	}
	_ = s.store.SetAgentJSON(agentID, "location", arr.Record)
	_ = s.store.MoveCharacter(agentID, arr.Record.PlaceID)
	if s.arrivalWakes != nil {
		s.arrivalWakes.Set(agentID, nil)
	}
	s.world.Broadcast("arrive", []string{agentID}, map[string]any{
		"placeId": arr.Record.PlaceID,
		"seq":     journalSeq(nowMS, "location.arrived", []string{agentID}, map[string]any{"placeId": arr.Record.PlaceID}),
	})
	s.appendTaskLedger(agentID, arr.Note, nowMS, "location.arrived", map[string]any{"placeId": arr.Record.PlaceID})
	// Emit `arrive` / `comes` / crossing encounter moments (`location/register.ts:713-773`).
	s.onLocationMoved(agentID, arr.Record, "", arr.Record.Since)
	return arr.Note
}

func (s *Server) syncAllArrivalWakes() {
	s.initArrivalWakes()
	if s.store == nil {
		return
	}
	nowMS := s.currentSimMS()
	for _, id := range s.store.ListAgentIDs("location") {
		if s.stage != nil && !s.stage.IsAIControlled(id) {
			s.arrivalWakes.Set(id, nil)
			continue
		}
		var locRec location.LocationRecord
		if !s.store.GetAgentJSON(id, "location", &locRec) || locRec.Trip == nil {
			s.arrivalWakes.Set(id, nil)
			continue
		}
		if locRec.Trip.ArriveAt <= nowMS {
			s.settleTripArrival(id, nowMS)
			continue
		}
		arrAt := locRec.Trip.ArriveAt
		s.arrivalWakes.Set(id, &arrAt)
	}
}

func (s *Server) activeDesiresConfig() desires.Config {
	if s.desiresSvc != nil {
		return s.desiresSvc.Config
	}
	return s.pluginDesiresConfig()
}

func (s *Server) writeDesireRecord(agentID string, rec desires.DesireRecord) error {
	if err := s.store.SetAgentJSON(agentID, "desires", rec); err != nil {
		return err
	}
	if s.desiresSvc != nil {
		s.desiresSvc.Notify(agentID, rec)
	} else if s.world != nil {
		s.world.Broadcast("desires", []string{agentID}, map[string]any{"characterId": agentID, "record": rec})
	}
	return nil
}

func (s *Server) resumeDesiresIfElapsed(agentID string, sinceMS, nowMS int64) {
	var desRec desires.DesireRecord
	if !s.store.GetAgentJSON(agentID, "desires", &desRec) {
		return
	}
	anchor := desRec.AnchorAt
	if sinceMS > anchor {
		anchor = sinceMS
	}
	if nowMS <= anchor {
		return
	}
	resumed := desires.ResumeAfter(s.activeDesiresConfig(), desRec, sinceMS, nowMS)
	_ = s.writeDesireRecord(agentID, resumed)
}

func (s *Server) nextTaskWakeGen(agentID string) uint64 {
	s.taskWakeGenMu.Lock()
	if s.taskWakeGen == nil {
		s.taskWakeGen = make(map[string]uint64)
	}
	s.taskWakeGen[agentID]++
	g := s.taskWakeGen[agentID]
	s.taskWakeGenMu.Unlock()
	return g
}

func (s *Server) isCurrentTaskWakeGen(agentID string, gen uint64) bool {
	s.taskWakeGenMu.Lock()
	cur := s.taskWakeGen[agentID]
	s.taskWakeGenMu.Unlock()
	return cur == gen
}

func (s *Server) sharedStatsCatalog() *stats.CatalogFile {
	statsPath := core.SharedDir(s.cfg.DataDir, "stats.json")
	if s.wikiDir != "" {
		statsPath = filepath.Join(filepath.Dir(s.wikiDir), "stats.json")
	}
	s.statsCatMu.Lock()
	defer s.statsCatMu.Unlock()
	if s.statsCat == nil || s.statsCatPath != statsPath {
		s.statsCatPath = statsPath
		s.statsCat = stats.NewCatalogFile(statsPath, func(msg string) {
			fmt.Fprintf(os.Stderr, "[stats] %s\n", msg)
		})
	}
	return s.statsCat
}

func (s *Server) syncAllTaskWakes() {
	s.initTaskWakes()
	s.syncAllArrivalWakes()
	nowMS := s.currentSimMS()
	for _, id := range s.store.ListAgentIDs("task") {
		gen := s.nextTaskWakeGen(id)
		var t taskman.ActiveTask
		if !s.store.GetAgentJSON(id, "task", &t) || t.ID == "" {
			continue
		}
		if s.stage != nil && !s.stage.IsAIControlled(id) {
			if s.isCurrentTaskWakeGen(id, gen) {
				s.taskWakes.Set(id, nil)
			}
			continue
		}
		if t.IsFinished(nowMS) {
			key := fmt.Sprintf("%s@%d", t.ID, t.EndAtMS)
			var fired string
			if s.store.GetAgentJSON(id, "last_deadline_fired", &fired) && fired == key {
				continue
			}
		}
		endAt := t.EndAtMS
		if s.isCurrentTaskWakeGen(id, gen) {
			s.taskWakes.Set(id, &endAt)
		}
	}
}

func (s *Server) onTaskWakeFired(agentID string) {
	nowMS := s.currentSimMS()
	// Settle any arrived trip via location.Arrive (`index.ts:522-540`).
	note := s.settleTripArrival(agentID, nowMS)
	var t taskman.ActiveTask
	if s.store.GetAgentJSON(agentID, "task", &t) && t.ID != "" && t.IsFinished(nowMS) {
		// Matches perception/perception.ts:787 (deterministic task-deadline:${task.id}:${task.endAt}):
		// fire each (taskID, endAt) deadline at most once.
		deadlineKey := fmt.Sprintf("%s@%d", t.ID, t.EndAtMS)
		var lastFired string
		if s.store.GetAgentJSON(agentID, "last_deadline_fired", &lastFired) && lastFired == deadlineKey {
			return
		}
		// Delay marking deadline fired until after slowedUntil, busy, and LLM checks so a busy turn or transient outage retries.
		if notBefore, slowed := s.slowedUntil(agentID, nowMS); slowed && notBefore > nowMS {
			if s.taskWakes != nil {
				nb := notBefore
				s.taskWakes.Set(agentID, &nb)
			}
			return
		}
		busy := (s.turnQ != nil && s.turnQ.isTurnActive(agentID)) || (s.slots != nil && s.slots.HasSlotOrWaiting(agentID))
		if s.stage != nil && !s.stage.IsAIControlled(agentID) {
			_ = s.store.SetAgentJSON(agentID, "last_deadline_fired", deadlineKey)
		} else if !busy {
			bURL, _, mdl := s.loadLLMConfig("")
			if bURL != "" && mdl != "" && s.llm != nil {
				_ = s.store.SetAgentJSON(agentID, "last_deadline_fired", deadlineKey)
			}
		}
		// Re-anchor desires so the finishing task's effects settle.
		// Matches kazusa-ref taskman/register.ts + index.ts:522-540:
		// DO NOT delete the task lease here — keep it in store so the waking character
		// can call `delay_task` (extending it) or `start_task` (recording priorTask + notes + company).
		var drec desires.DesireRecord
		if s.store.GetAgentJSON(agentID, "desires", &drec) {
			settled := desires.AnchorAt(s.activeDesiresConfig(), &drec, nowMS)
			settled.Effects = nil
			_ = s.writeDesireRecord(agentID, settled)
		}
		if note == "" {
			if txt, ok, _ := s.skillTextLoader(agentID).Maybe("kazusa-deliveries#check-in", map[string]any{
				"type": t.Type,
				"time": contextengine.FormatSimTime(t.EndAtMS),
				"note": "",
			}); ok && txt != "" {
				note = txt
			} else {
				note = fmt.Sprintf("Your activity (%s) has finished.", t.Description)
			}
		}
		// Matches perception/perception.ts:1881-1891: release any DMs deferred until this task ended.
		go s.drainDeferredStimuliFor(agentID, t.ID)
		s.world.Broadcast("status", []string{agentID}, map[string]any{"id": agentID, "task": t})
		if (s.stage == nil || s.stage.IsAIControlled(agentID)) && !busy {
			bURL, key, mdl := s.loadLLMConfig("")
			if bURL != "" && mdl != "" && s.llm != nil {
				lc, _ := s.skillTextLoader(agentID).LoadBody("task-lifecycle")
				if lc == "" {
					lc = "Decide what to do next (start_task, delay_task, send_message, create_group, or stay quiet)."
				}
				checkIn := note + "\n\n" + lc
				go s.runCharacterTurn("tasks:"+agentID, agentID, fmt.Sprintf("wake-%s-%d", agentID, time.Now().UnixNano()), checkIn, bURL, key, mdl, nowMS, false, false)
			}
		}
	}
	if s.engine != nil {
		s.engine.Wake()
	}
}

// runIdleSupervisorTick mirrors `taskman/supervisor.ts` (`RunSupervisorTick` -> `perception.IdleWake`).
func (s *Server) runIdleSupervisorTick() []string {
	if s.perception == nil {
		return nil
	}
	tmCfg := s.pluginTaskmanConfig()
	if !tmCfg.Supervisor.Enabled {
		return nil
	}
	meta := s.loadWorldMeta()
	chars, _ := s.store.ListCharacters()
	cast := make([]string, 0, len(chars))
	for _, c := range chars {
		if c.ID == meta.SystemAgent {
			continue
		}
		cast = append(cast, c.ID)
	}
	return taskman.RunSupervisorTick(taskman.IdleSupervisorDeps{
		Cast: cast,
		Simulated: func(ids []string) []string {
			if s.stage == nil {
				return ids
			}
			out := make([]string, 0, len(ids))
			for _, id := range ids {
				if s.stage.IsAIControlled(id) {
					out = append(out, id)
				}
			}
			return out
		},
		ClockSpeed: func() float64 {
			if s.clk != nil {
				return s.clk.Now().Speed
			}
			running, sp, _ := s.world.State()
			if !running {
				return 0
			}
			return sp
		},
		SimTime: func() int64 { return s.currentSimMS() },
		LookupTask: func(agentID string) *taskman.TaskLease {
			var t taskman.ActiveTask
			if !s.store.GetAgentJSON(agentID, "task", &t) || t.ID == "" {
				return nil
			}
			return &taskman.TaskLease{
				ID:          t.ID,
				Type:        t.Type,
				Description: t.Description,
				StartedAt:   time.UnixMilli(t.StartedAtMS).UTC().Format(time.RFC3339Nano),
				EndAt:       time.UnixMilli(t.EndAtMS).UTC().Format(time.RFC3339Nano),
			}
		},
		IsThinking: func(agentID string) bool {
			if (s.turnQ != nil && s.turnQ.isTurnActive(agentID)) ||
				(s.slots != nil && s.slots.HasSlotOrWaiting(agentID)) {
				return true
			}
			// Match taskman/supervisor.ts:84 (#280): leave a slowed character waiting for their next turn alone.
			if nb, slowed := s.slowedUntil(agentID, s.currentSimMS()); slowed && nb > s.currentSimMS() {
				return true
			}
			return false
		},
		IdleWake: func(agentID string) {
			st := s.skillTextLoader(agentID)
			idleLine := "You have no scheduled activity right now and should pick something to do."
			if txt, ok, _ := st.Maybe("kazusa-deliveries#idle-check-in", nil); ok && txt != "" {
				idleLine = txt
			}
			if lc, ok := st.LoadBody("task-lifecycle"); ok && lc != "" {
				idleLine = idleLine + "\n\n" + lc
			}
			s.perception.IdleWake(agentID, idleLine)
			// Drain dispatches once through perception_wire's deliver callback; never spawn a second concurrent turn.
			_ = s.perception.Drain(agentID)
		},
		MaxAgentsPerTick: tmCfg.Supervisor.MaxAgentsPerTick,
	})
}

const justLeftMinutes = 10

type seenDeparture struct {
	id      string
	placeID string
	toward  string
	at      int64
}

type rememberedPlaceMatch struct {
	id     string
	byName bool
}

// justLeftFor mirrors `location.justLeft(agentId, at)` in kazusa-ref `location/register.ts:1528-1546`.
func (s *Server) justLeftFor(agentID string) []messaging.JustLeftEntry {
	if s.store == nil || agentID == "" {
		return nil
	}
	simMS := s.currentSimMS()
	var locRec location.LocationRecord
	if !s.store.GetAgentJSON(agentID, "location", &locRec) || (locRec.PlaceID == "" && locRec.Trip == nil) {
		if c, ok := s.store.GetCharacter(agentID); ok && c.Location != "" {
			locRec = location.LocationRecord{PlaceID: c.Location, Since: 0}
		} else {
			return nil
		}
	}
	pos := location.PositionAt(locRec, simMS)
	if pos.Kind != "at" {
		return nil
	}
	here := make(map[string]bool)
	chars, _ := s.store.ListCharacters()
	for _, c := range chars {
		if s.stage != nil && !s.stage.IsOnstage(c.ID) {
			continue
		}
		var oRec location.LocationRecord
		otherPlace := c.Location
		if s.store.GetAgentJSON(c.ID, "location", &oRec) && (oRec.PlaceID != "" || oRec.Trip != nil) {
			op := location.PositionAt(oRec, simMS)
			if op.Kind != "at" {
				continue
			}
			otherPlace = op.PlaceID
		}
		if otherPlace == pos.PlaceID {
			here[c.ID] = true
		}
	}
	s.departuresMu.Lock()
	list := s.departuresSeen[agentID]
	s.departuresMu.Unlock()
	if len(list) == 0 {
		return nil
	}
	windowMS := int64(justLeftMinutes) * 60_000
	var out []messaging.JustLeftEntry
	for _, item := range list {
		if item.placeID == pos.PlaceID && item.at <= simMS && simMS-item.at <= windowMS && !here[item.id] {
			out = append(out, messaging.JustLeftEntry{
				ID:     item.id,
				At:     item.at,
				Toward: item.toward,
			})
		}
	}
	return out
}

func (s *Server) recordSeenDeparture(observerID, who, placeID, toward string, at int64) {
	if observerID == "" || who == "" || placeID == "" {
		return
	}
	windowMS := int64(justLeftMinutes) * 60_000
	s.departuresMu.Lock()
	defer s.departuresMu.Unlock()
	if s.departuresSeen == nil {
		s.departuresSeen = make(map[string][]seenDeparture)
	}
	prev := s.departuresSeen[observerID]
	next := make([]seenDeparture, 0, len(prev)+1)
	for _, item := range prev {
		if item.id != who && at-item.at <= windowMS {
			next = append(next, item)
		}
	}
	next = append(next, seenDeparture{
		id:      who,
		placeID: placeID,
		toward:  toward,
		at:      at,
	})
	s.departuresSeen[observerID] = next
}

// rememberedPlaces mirrors `memory.places(agentId, text, now)` in kazusa-ref `memory/register.ts:1071-1081`.
func (s *Server) rememberedPlaces(agentID, evidence string, simMS int64) []rememberedPlaceMatch {
	if strings.TrimSpace(evidence) == "" || agentID == "" {
		return nil
	}
	mi := s.ensureFullMemoryIndex()
	if mi == nil {
		return nil
	}
	entities := memory.RetrieveFull(mi, memory.FullRetrievalRequest{
		AgentID:  agentID,
		Stimulus: evidence,
		Now:      simMS,
	})
	var out []rememberedPlaceMatch
	for _, ent := range entities {
		isPlace := (ent.World != nil && ent.World.Place) || (ent.Personal != nil && ent.Personal.Place)
		if !isPlace {
			continue
		}
		hasMention := false
		hasKeyword := false
		for _, sig := range ent.Signals {
			if sig == memory.SigMention {
				hasMention = true
			} else if sig == memory.SigKeyword {
				hasKeyword = true
			}
		}
		if !hasMention && !hasKeyword {
			continue
		}
		out = append(out, rememberedPlaceMatch{id: ent.ID, byName: hasMention})
	}
	return out
}

// placeMeant mirrors `placeMeant()` in kazusa-ref `location/register.ts:969-996`.
// Resolves `where` directly if it names a map place, else via `rememberedPlaces`
// (for travel, keyword or mention matches; for stationary tasks, mention matches only).
func (s *Server) placeMeant(fm *location.FullWorldMap, agentID, where string, at int64, moving bool) (string, error) {
	trimmed := strings.TrimSpace(where)
	if trimmed == "" || fm == nil {
		return where, nil
	}
	if _, ok := fm.ResolvePlaceFull(where); ok {
		return where, nil
	}
	raw := s.rememberedPlaces(agentID, where, at)
	var matches []rememberedPlaceMatch
	seen := make(map[string]bool)
	for _, m := range raw {
		if !(moving || m.byName) {
			continue
		}
		if _, ok := fm.Places[m.id]; !ok || seen[m.id] {
			continue
		}
		seen[m.id] = true
		matches = append(matches, m)
	}
	if len(matches) == 1 {
		return matches[0].id, nil
	}
	if len(matches) > 1 {
		limit := len(matches)
		if limit > 4 {
			limit = 4
		}
		labels := make([]string, limit)
		for i := 0; i < limit; i++ {
			id := matches[i].id
			name := fm.Places[id].Name
			if name == "" || name == id {
				labels[i] = "`" + id + "`"
			} else {
				labels[i] = fmt.Sprintf("%s `%s`", name, id)
			}
		}
		if msg, ok, _ := s.skillTextLoader(agentID).Maybe("kazusa-results#where-which", map[string]any{
			"where":  trimmed,
			"places": strings.Join(labels, ", "),
		}); ok && msg != "" {
			return "", fmt.Errorf("%s", msg)
		}
		return "", fmt.Errorf("%q could mean several places: %s.", trimmed, strings.Join(labels, ", "))
	}
	return where, nil
}

// placeChangesSince mirrors `changesSince` in kazusa-ref `memory/register.ts:660-671`.
func (s *Server) placeChangesSince(agentID, placeID string, simMS int64) []string {
	if agentID == "" || placeID == "" {
		return nil
	}
	mi := s.ensureFullMemoryIndex()
	if mi == nil {
		return nil
	}
	wp, ok := mi.World().Pages[placeID]
	if !ok || len(wp.History) == 0 {
		return nil
	}
	seen := ""
	if pp, ok := mi.Personal(agentID)[placeID]; ok {
		seen = pp.Seen
	}
	today := time.UnixMilli(simMS).UTC().Format("2006-01-02")
	var out []string
	for _, line := range wp.History {
		if line.Date <= today && (seen == "" || line.Date > seen) {
			if t := strings.TrimSpace(line.Text); t != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

// rememberVisitedPlace writes a personal place stub on leave (`location/register.ts:448-458,1044-1053`).
func (s *Server) rememberVisitedPlace(who, placeID string, at int64) {
	if who == "" || placeID == "" {
		return
	}
	fm := s.ensureFullMap()
	if fm == nil {
		return
	}
	pl, ok := fm.Places[placeID]
	if !ok {
		return
	}
	if ws := s.safeWorkspaceDir(who); ws != "" {
		_, _ = location.WritePlaceStub(ws, location.PlaceNode{ID: pl.ID, Name: pl.Name}, at)
	}
}

// relocateCharactersForWorldChange mirrors `repair()` in kazusa-ref `location/register.ts:1138-1194`.
func (s *Server) relocateCharactersForWorldChange(ch location.WorldChange) []map[string]any {
	relocated := []map[string]any{}
	if ch.After == nil || ch.After.Map == nil {
		return relocated
	}
	simMS := s.currentSimMS()
	if s.msgSvc != nil && len(ch.Renames) > 0 {
		for from, to := range ch.Renames {
			s.msgSvc.RenamePlace(from, to)
		}
	}
	if s.store == nil {
		return relocated
	}
	var beforeMap *location.FullWorldMap
	if ch.Before != nil {
		beforeMap = ch.Before.Map
	}
	afterMap := ch.After.Map
	chars, err := s.store.ListCharacters()
	if err != nil {
		return relocated
	}
	for _, c := range chars {
		home := ch.After.Homes[c.ID]
		var locRec location.LocationRecord
		hasStored := s.store.GetAgentJSON(c.ID, "location", &locRec) && (locRec.PlaceID != "" || locRec.Trip != nil)
		if !hasStored {
			if ch.Before == nil {
				continue
			}
			wasHome := ch.Before.Homes[c.ID]
			if wasHome == "" || home != "" {
				continue
			}
			to := location.Landing(wasHome, beforeMap, afterMap, ch.Renames, "")
			if to == "" {
				continue
			}
			_ = s.store.MoveCharacter(c.ID, to)
			movedRec := location.LocationRecord{PlaceID: to, Since: simMS}
			_ = s.store.SetAgentJSON(c.ID, "location", movedRec)
			s.scheduleTripArrival(c.ID, nil)
			s.onLocationMoved(c.ID, movedRec, "", simMS)
			if s.world != nil {
				s.world.Broadcast("move", []string{c.ID}, map[string]any{"location": to})
			}
			relocated = append(relocated, map[string]any{"id": c.ID, "from": wasHome, "to": to})
			continue
		}
		next := location.ComputeRelocation(locRec, simMS, beforeMap, afterMap, ch.Renames, home)
		if next == nil {
			continue
		}
		if next.Kind == "updated" && next.Record != nil {
			_ = s.store.SetAgentJSON(c.ID, "location", *next.Record)
		} else if next.Kind == "moved" && next.PlaceID != "" {
			pos := location.PositionAt(locRec, simMS)
			from := pos.PlaceID
			if pos.Kind == "traveling" {
				from = pos.Near
			}
			_ = s.store.MoveCharacter(c.ID, next.PlaceID)
			movedRec := location.LocationRecord{PlaceID: next.PlaceID, Since: simMS}
			_ = s.store.SetAgentJSON(c.ID, "location", movedRec)
			s.scheduleTripArrival(c.ID, nil)
			s.onLocationMoved(c.ID, movedRec, from, simMS)
			if s.world != nil {
				s.world.Broadcast("move", []string{c.ID}, map[string]any{"location": next.PlaceID})
			}
			relocated = append(relocated, map[string]any{"id": c.ID, "from": from, "to": next.PlaceID})
		}
	}
	return relocated
}

// onLocationMoved mirrors `moved()` + `leave()` + `sight()` in kazusa-ref `location/register.ts:610-773`.
// Handles departure notices (to anyone who noticed them), `arrive` / `comes` sightings, and mid-trip `cross` / `meet` crossings.
func (s *Server) onLocationMoved(who string, current location.LocationRecord, before string, at int64) int {
	if s.store == nil || who == "" {
		return 0
	}
	fm := s.ensureFullMap()
	placeName := func(pid string) string {
		if pid == "" {
			return ""
		}
		if fm != nil {
			if p, ok := fm.Places[pid]; ok && p.Name != "" {
				return p.Name
			}
		}
		if s.worldMap != nil {
			return s.worldMap.PlaceLabel(pid)
		}
		return pid
	}
	actorLabel := func(id string) string {
		n := s.actorName(id)
		if n == "" || n == id {
			return "`" + id + "`"
		}
		return fmt.Sprintf("%s `%s`", n, id)
	}
	pos := location.PositionAt(current, at)
	after := ""
	if pos.Kind == "at" {
		after = pos.PlaceID
	}
	towardID := after
	if pos.Kind == "traveling" && pos.Trip != nil {
		for _, leg := range pos.Trip.Legs {
			if leg.At > at {
				towardID = leg.PlaceID
				break
			}
		}
	}
	toward := placeName(towardID)
	chars, _ := s.store.ListCharacters()
	// Snapshot onstage character locations once to avoid repeated SQLite reads per move.
	onstageLocs := make(map[string]location.LocationRecord, len(chars))
	onstageOrder := make([]string, 0, len(chars))
	for _, c := range chars {
		if s.stage != nil && !s.stage.IsOnstage(c.ID) {
			continue
		}
		var r location.LocationRecord
		if s.store.GetAgentJSON(c.ID, "location", &r) {
			onstageLocs[c.ID] = r
			onstageOrder = append(onstageOrder, c.ID)
		} else if c.Location != "" {
			onstageLocs[c.ID] = location.LocationRecord{PlaceID: c.Location, Since: 0}
			onstageOrder = append(onstageOrder, c.ID)
		}
	}
	occupantsAt := func(pid string) []string {
		var out []string
		for _, id := range onstageOrder {
			p := location.PositionAt(onstageLocs[id], at)
			if p.Kind == "at" && p.PlaceID == pid {
				out = append(out, id)
			}
		}
		return out
	}
	drainSet := make(map[string]bool)
	drainOrder := make([]string, 0, 8)
	markDrain := func(id string) {
		if id != "" && !drainSet[id] {
			drainSet[id] = true
			drainOrder = append(drainOrder, id)
		}
	}
	sight := func(observer, kind, subject, placeID string, when int64, between string) {
		if s.perception == nil || observer == "" || subject == "" || observer == subject {
			return
		}
		if s.stage != nil && !s.stage.IsAIControlled(observer) {
			return
		}
		idParts := []string{"sighting", kind, subject, placeID, fmt.Sprintf("%d", when)}
		if between != "" {
			idParts = append(idParts, between)
		}
		s.perception.Receive(observer, perception.PendingItem{
			ID:         strings.Join(idParts, "|"),
			SessionKey: "agent:" + observer + ":tasks",
			Sender:     subject,
			SenderName: s.actorName(subject),
			Text:       actorLabel(subject) + " is here.",
			Timestamp:  when,
			Foreseen:   true,
		})
		markDrain(observer)
	}

	count := 0
	// 1. Departure: notify anyone who noticed `who` at `before` (and isn't in the same huddle), then leave huddles.
	if before != "" && before != after {
		huddled := make(map[string]bool)
		if s.msgSvc != nil {
			for _, h := range s.msgSvc.HuddlesAt(before) {
				inThis := false
				for _, m := range h.Members {
					if m == who {
						inThis = true
						break
					}
				}
				if inThis {
					for _, m := range h.Members {
						huddled[m] = true
					}
				}
			}
		}
		for _, other := range occupantsAt(before) {
			if other == who {
				continue
			}
			oRec, ok := onstageLocs[other]
			if !ok {
				continue
			}
			noticed := false
			nextNoticed := make([]string, 0, len(oRec.Noticed))
			for _, nid := range oRec.Noticed {
				if nid == who {
					noticed = true
				} else {
					nextNoticed = append(nextNoticed, nid)
				}
			}
			if !noticed && !huddled[other] {
				continue
			}
			s.recordSeenDeparture(other, who, before, toward, at)
			if !noticed {
				continue
			}
			oRec.Noticed = nextNoticed
			onstageLocs[other] = oRec
			_ = s.store.SetAgentJSON(other, "location", oRec)
			if huddled[other] || s.perception == nil || (s.stage != nil && !s.stage.IsAIControlled(other)) {
				continue
			}
			txt := actorLabel(who) + " has left."
			if toward != "" {
				txt = fmt.Sprintf("%s has left, heading toward %s.", actorLabel(who), toward)
			}
			s.perception.Receive(other, perception.PendingItem{
				ID:         fmt.Sprintf("departure|%s|%s|%d", who, before, at),
				SessionKey: "agent:" + other + ":tasks",
				Sender:     who,
				SenderName: s.actorName(who),
				Text:       txt,
				Timestamp:  at,
			})
			markDrain(other)
			count++
		}
		if s.msgSvc != nil {
			s.msgSvc.LeavePlace(who, before, toward, at)
		}
	}

	// 2. Arrival: `arrive` (observer walks in on occupants / huddles) + `comes` (occupants notice newcomer).
	if after != "" && after != before {
		others := make([]string, 0)
		otherSet := make(map[string]bool)
		for _, id := range occupantsAt(after) {
			if id != who {
				others = append(others, id)
				otherSet[id] = true
			}
		}
		inHuddle := make(map[string]bool)
		if s.msgSvc != nil {
			for _, h := range s.msgSvc.HuddlesAt(after) {
				var present []string
				for _, m := range h.Members {
					if otherSet[m] {
						inHuddle[m] = true
						present = append(present, m)
					}
				}
				if len(present) > 0 {
					first := present[0]
					for _, p := range present[1:] {
						if p < first {
							first = p
						}
					}
					sight(who, "arrive", first, after, at, "")
					count++
				}
			}
		}
		for _, other := range others {
			if !inHuddle[other] {
				sight(who, "arrive", other, after, at, "")
				count++
			}
			sight(other, "comes", who, after, at, "")
			count++
		}
	}

	// 3. Foreseen trip crossings (`cross` / `meet`) — check whenever either actor has a trip (`location/register.ts:749-772`).
	from := at
	if cur := s.currentSimMS(); cur > from {
		from = cur
	}
	windowMS := int64(s.pluginLocationConfig().PassWindowMinutes * 60_000)
	for _, id := range onstageOrder {
		if id == who {
			continue
		}
		otherRec := onstageLocs[id]
		if current.Trip == nil && otherRec.Trip == nil {
			continue
		}
		for _, cr := range location.Crossings(
			location.ActorLocation{ID: who, Record: current},
			location.ActorLocation{ID: id, Record: otherRec},
			from,
			windowMS,
		) {
			if cr.Observer == "" || cr.Subject == "" {
				continue
			}
			kind := "cross"
			if cr.Between != "" {
				kind = "meet"
			}
			sight(cr.Observer, kind, cr.Subject, cr.PlaceID, cr.At, cr.Between)
			count++
		}
	}
	// Drain only actors that received a stimulus, in one background goroutine.
	if s.perception != nil && len(drainOrder) > 0 {
		go func(ids []string) {
			for _, id := range ids {
				_ = s.perception.Drain(id)
			}
		}(drainOrder)
	}
	return count
}

// checkEncounters retains backward compatibility for callers expecting trip crossing checks.
func (s *Server) checkEncounters(moverID string, moverRec location.LocationRecord, nowMS int64) int {
	return s.onLocationMoved(moverID, moverRec, "", nowMS)
}

// settlePlayerTakeover mirrors `playControl` when a person takes over a character (`index.ts:660-685`).
func (s *Server) settlePlayerTakeover(id string, atMS int64) {
	if s.limiter != nil {
		s.limiter.StopAgent(id, "a person took them over")
	}
	if s.msgSvc != nil {
		s.msgSvc.Interrupt(id, nil)
	}
	if s.perception != nil {
		s.perception.TakeOver(id)
	}
	if s.taskWakes != nil {
		s.taskWakes.Set(id, nil)
	}
	if s.arrivalWakes != nil {
		s.arrivalWakes.Set(id, nil)
	}
	// Matches index.ts:674 (`location.halt(id)`): settle any in-progress trip at current near place.
	var locRec location.LocationRecord
	if s.store.GetAgentJSON(id, "location", &locRec) && locRec.Trip != nil {
		pos := location.PositionAt(locRec, atMS)
		placeID := pos.PlaceID
		if placeID == "" {
			placeID = pos.Near
		}
		if placeID == "" {
			placeID = locRec.PlaceID
		}
		halted := location.LocationRecord{PlaceID: placeID, Since: atMS}
		_ = s.store.SetAgentJSON(id, "location", halted)
		if placeID != "" {
			_ = s.store.MoveCharacter(id, placeID)
			s.world.Broadcast("move", []string{id}, map[string]any{"location": placeID})
		}
	}
	// Matches taskman/register.ts `end(agentId, at)`: cut active task short at player takeover.
	var activeTask taskman.ActiveTask
	if s.store.GetAgentJSON(id, "task", &activeTask) && activeTask.ID != "" && activeTask.EndAtMS > atMS {
		activeTask.EndAtMS = atMS
		dur := int((atMS - activeTask.StartedAtMS) / 60_000)
		if dur < 0 {
			dur = 0
		}
		activeTask.DurationMin = dur
		payload := map[string]any{"taskId": activeTask.ID, "type": activeTask.Type, "description": activeTask.Description}
		stopText := fmt.Sprintf("Stopped %s (%s).", activeTask.Type, activeTask.Description)
		if txt, ok, _ := s.skillTextLoader(id).Maybe("kazusa-results#task-stopped", map[string]any{
			"type": activeTask.Type, "description": activeTask.Description,
		}); ok && strings.TrimSpace(txt) != "" {
			stopText = strings.TrimSpace(txt)
		}
		s.appendTaskLedger(id, stopText, atMS, "task.stopped", payload)
		if err := s.store.SetAgentJSON(id, "task", activeTask); err != nil {
			fmt.Fprintf(os.Stderr, "[taskman] settle takeover task save failed for %s: %v\n", id, err)
		}
		payload["seq"] = journalSeq(atMS, "task.stopped", []string{id}, payload)
		s.world.Broadcast("task.stopped", []string{id}, payload)
		s.world.Broadcast("journal", []string{id}, map[string]any{
			"event": map[string]any{
				"id":      core.JournalKey(core.JournalIdentity{SimTime: float64(atMS), Kind: "task.stopped", Actors: []string{id}, Payload: payload}),
				"seq":     payload["seq"],
				"simTime": atMS,
				"kind":    "task.stopped",
				"actors":  []string{id},
				"payload": payload,
			},
		})
		s.world.Broadcast("status", []string{id}, map[string]any{"id": id, "task": activeTask})
	}
	var desRec desires.DesireRecord
	if !s.store.GetAgentJSON(id, "desires", &desRec) {
		return
	}
	settled := desires.AnchorAt(s.activeDesiresConfig(), &desRec, atMS)
	settled.Effects = nil
	_ = s.writeDesireRecord(id, settled)
}

// handBackCharacter mirrors `desires.resume` + `handBack: (id) => perception.idleWake(id)` (`index.ts:672`).
func (s *Server) handBackCharacter(id string, sinceMS, nowMS int64) {
	s.resumeDesiresIfElapsed(id, sinceMS, nowMS)
	if s.perception != nil {
		s.perception.IdleWake(id, "You are back in control of yourself.")
		_ = s.perception.Drain(id)
	}
	s.syncAllTaskWakes()
}

// whereaboutsFor renders `Where you are` using `location.RenderWhereabouts` and familiarity.
func (s *Server) whereaboutsFor(agentID, fallbackLoc string, simMS int64) string {
	return s.whereaboutsForWithLimit(agentID, fallbackLoc, simMS, 16, "", nil)
}

func (s *Server) whereaboutsForWithLimit(agentID, fallbackLoc string, simMS int64, placesLimit int, evidence string, exclude map[string]bool) string {
	if placesLimit <= 0 {
		placesLimit = 16
	}
	fm := s.ensureFullMap()
	if fm == nil {
		return fallbackLoc
	}
	var locRec location.LocationRecord
	if !s.store.GetAgentJSON(agentID, "location", &locRec) || locRec.PlaceID == "" {
		if fallbackLoc == "" {
			return ""
		}
		locRec = location.LocationRecord{PlaceID: fallbackLoc, Since: 0}
	}
	var famRec memory.FamiliarityRecord
	_ = s.store.GetAgentJSON(agentID, "familiarity", &famRec)
	famMap := make(map[string]float64)
	known := make(map[string]bool)
	for _, tf := range memory.TopFamiliar(famRec, simMS, memory.DefaultFamiliarityConfig().Decay, placesLimit) {
		famMap[tf.ID] = tf.Activation
		known[tf.ID] = true
	}
	// Load personal wiki place cards (`location/knowledge.ts:ReadPlaceCards`) and scan evidence for named places.
	var named []string
	namedSet := make(map[string]bool)
	addNamed := func(pid string) {
		if pid != "" && !namedSet[pid] {
			namedSet[pid] = true
			named = append(named, pid)
		}
	}
	var cards []location.PlaceCard
	if ws := s.safeWorkspaceDir(agentID); ws != "" {
		cards = location.ReadPlaceCards(ws)
		for _, pc := range cards {
			if pc.PlaceID == "" {
				continue
			}
			known[pc.PlaceID] = true
		}
	}
	// Match location/register.ts:1076-1105: rememberedPlaces, then places/aliases named in evidence, then MEMORY.md.
	for _, rm := range s.rememberedPlaces(agentID, evidence, simMS) {
		addNamed(rm.id)
	}
	addNamedIn := func(text string) {
		low := strings.ToLower(text)
		if low == "" {
			return
		}
		if fm != nil {
			for id, pl := range fm.Places {
				matched := false
				if len([]rune(pl.Name)) >= 3 && strings.Contains(low, strings.ToLower(pl.Name)) {
					matched = true
				} else {
					for _, al := range pl.Aliases {
						if len([]rune(al)) >= 3 && strings.Contains(low, strings.ToLower(al)) {
							matched = true
							break
						}
					}
				}
				if matched {
					addNamed(id)
				}
			}
		} else if s.worldMap != nil {
			for _, pid := range location.PlacesNamedIn(s.worldMap, text) {
				addNamed(pid)
			}
		}
		for _, pc := range cards {
			if pc.PlaceID == "" {
				continue
			}
			for _, al := range pc.Aliases {
				if len([]rune(al)) >= 3 && strings.Contains(low, strings.ToLower(al)) {
					addNamed(pc.PlaceID)
					break
				}
			}
		}
	}
	addNamedIn(evidence)
	if ws := s.safeWorkspaceDir(agentID); ws != "" {
		if rawMem, err := os.ReadFile(filepath.Join(ws, "MEMORY.md")); err == nil && len(rawMem) > 0 {
			addNamedIn(string(rawMem))
		}
	}
	homePlace := ""
	if mi := s.ensureFullMemoryIndex(); mi != nil {
		if pg, ok := mi.World().Pages[agentID]; ok && pg.Frontmatter.Home != "" {
			homePlace = pg.Frontmatter.Home
			known[homePlace] = true
		}
	}
	// Resolve own active huddle & companion huddles/activities at `locRec.PlaceID` (`location/register.ts`).
	ownHuddle := ""
	huddleOf := make(map[string]string)
	if s.msgSvc != nil && locRec.PlaceID != "" {
		for _, h := range s.msgSvc.HuddlesAt(locRec.PlaceID) {
			for _, m := range h.Members {
				huddleOf[m] = h.Address
				if m == agentID {
					ownHuddle = h.Address
				}
			}
		}
	}
	noticedSet := make(map[string]bool, len(locRec.Noticed))
	for _, n := range locRec.Noticed {
		noticedSet[n] = true
	}
	var company []location.Companion
	chars, _ := s.store.ListCharacters()
	for _, c := range chars {
		if c.ID == agentID || (s.stage != nil && !s.stage.IsOnstage(c.ID)) {
			continue
		}
		var oRec location.LocationRecord
		otherPlace := c.Location
		if s.store.GetAgentJSON(c.ID, "location", &oRec) && (oRec.PlaceID != "" || oRec.Trip != nil) {
			pos := location.PositionAt(oRec, simMS)
			if pos.Kind != "at" {
				continue
			}
			otherPlace = pos.PlaceID
		}
		if otherPlace != locRec.PlaceID {
			continue
		}
		// Match location/register.ts:1479-1486: empty Noticed means nobody is noticed (except huddle mates).
		if !noticedSet[c.ID] && (ownHuddle == "" || huddleOf[c.ID] != ownHuddle) {
			continue
		}
		actType := ""
		actDesc := ""
		if s.stage != nil && !s.stage.IsAIControlled(c.ID) {
			if sr := s.stage.Get(c.ID); sr.Activity != nil {
				actType = sr.Activity.Type
				actDesc = sr.Activity.Description
			}
		} else {
			var ct taskman.ActiveTask
			if s.store.GetAgentJSON(c.ID, "task", &ct) && ct.ID != "" && !ct.IsFinished(simMS) {
				actType = string(ct.Type)
				actDesc = ct.Description
			}
		}
		doing := ""
		// Match #283 (`location/register.ts:1494`): up close (same huddle), show exact description; across the room, only the category.
		if actDesc != "" && ownHuddle != "" && huddleOf[c.ID] == ownHuddle {
			doing = actDesc
		}
		company = append(company, location.Companion{
			ID:       c.ID,
			Name:     c.Name,
			Activity: actType,
			Doing:    doing,
			Huddle:   huddleOf[c.ID],
		})
	}
	rendered := location.RenderWhereabouts(fm, &locRec, simMS, location.PlaceKnowledge{
		Known:       known,
		Named:       named,
		Familiarity: famMap,
		Home:        homePlace,
	}, placesLimit, company, ownHuddle, exclude)
	if pos := location.PositionAt(locRec, simMS); pos.Kind == "at" {
		if changes := s.placeChangesSince(agentID, pos.PlaceID, simMS); len(changes) > 0 {
			return rendered + "\nSince you were last here: " + strings.Join(changes, " ")
		}
	}
	return rendered
}

// searchMemoryVectors runs real cosine similarity search over `shared/memory-vectors.sqlite`
// when a query vector is provided (and falls back cleanly otherwise).
func (s *Server) searchMemoryVectors(queryVec []float32, limit int) []memory.VectorHit {
	if s.vecStore == nil || len(queryVec) == 0 {
		return nil
	}
	models, err := s.vecStore.Models()
	if err != nil || len(models) == 0 {
		return nil
	}
	hits, _ := s.vecStore.SearchTopK(queryVec, models[0].Model, limit)
	return hits
}

// judgeLocationFeasibility mirrors `location/judgment.ts`: uses `s.callDecisionQuestions`
// (or fallback decision LLM) + `pluginLocationConfig()` + deterministic `location.DecideJudgment`.
func (s *Server) judgeLocationFeasibility(ctx context.Context, charID, from, to, purpose string, simMS int64) location.Judgment {
	seed := []any{charID, from, to, simMS / 60_000}
	locCfg := s.pluginLocationConfig()
	probs := make(map[location.Likelihood]float64, len(location.DefaultLikelihoodProbabilities))
	for k, v := range location.DefaultLikelihoodProbabilities {
		probs[k] = v
	}
	for k, v := range locCfg.Likelihood {
		probs[location.Likelihood(k)] = v
	}
	fallbackWord := location.LikelihoodUnlikely
	if fb := strings.TrimSpace(locCfg.FallbackLikelihood["move"]); fb != "" {
		fallbackWord = location.Likelihood(fb)
	} else if fb := strings.TrimSpace(locCfg.FallbackLikelihood["default"]); fb != "" {
		fallbackWord = location.Likelihood(fb)
	}
	timeout := time.Duration(locCfg.JudgmentTimeoutMS) * time.Millisecond
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if !decisionCB.Allow(time.Now()) {
		return location.DecideJudgment(fallbackWord, probs, seed, "fallback", "decision breaker open")
	}
	jctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	judgeSys := "Judge how likely this character can reach the destination on foot/transit in-world. Reply ONLY with one label: certain, likely, even, unlikely, or no chance."
	if rubric := s.skillTextLoader(charID).RubricInstructions("location-judgment"); rubric != "" {
		judgeSys = rubric + "\n\nReply ONLY with one likelihood label: certain, likely, even, unlikely, or no chance."
	}
	stateText := fmt.Sprintf("Character: %s\nFrom: %s\nTo: %s\nPurpose: %s", s.actorName(charID), from, to, purpose)
	questions := map[string]any{
		"likelihood": map[string]any{
			"type":         "choice",
			"instructions": judgeSys,
			"criteria": map[string]string{
				"CERTAIN":   "Easily reachable right now.",
				"LIKELY":    "Very likely reachable.",
				"EVEN":      "About even odds.",
				"UNLIKELY":  "Difficult or restricted access.",
				"NO_CHANCE": "Impossible right now.",
			},
		},
	}
	parseWord := func(raw string) location.Likelihood {
		low := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case strings.Contains(low, "no chance") || strings.Contains(low, "no_chance"):
			return location.LikelihoodNoChance
		case strings.Contains(low, "unlikely"):
			return location.LikelihoodUnlikely
		case strings.Contains(low, "certain"):
			return location.LikelihoodCertain
		case strings.Contains(low, "likely"):
			return location.LikelihoodLikely
		case strings.Contains(low, "even"):
			return location.LikelihoodEven
		default:
			return fallbackWord
		}
	}
	if ans, ju, handled, err := s.callDecisionQuestions(jctx, charID, stateText, questions); handled {
		s.recordDecisionUsage(charID, s.decisionProviderName(), mdl, ju, err != nil)
		if err != nil {
			return location.DecideJudgment(fallbackWord, probs, seed, "fallback", err.Error())
		}
		ch := jevAnswerChoice(ans, "likelihood")
		return location.DecideJudgment(parseWord(ch), probs, seed, "model", strings.ToLower(ch))
	}
	if s.llm == nil || bURL == "" || mdl == "" {
		return location.DecideJudgment(fallbackWord, probs, seed, "fallback", "no decision model")
	}
	raw, err := s.llm.ChatCompletion(jctx, bURL, key, mdl, []providers.ChatMessage{
		{Role: "system", Content: judgeSys},
		{Role: "user", Content: stateText},
	}, 24)
	if err != nil {
		return location.DecideJudgment(fallbackWord, probs, seed, "fallback", err.Error())
	}
	return location.DecideJudgment(parseWord(raw), probs, seed, "model", strings.ToLower(strings.TrimSpace(raw)))
}

// characterOutfits lists a character's non-usual outfit portraits (sorted) for `stats.StatsOf`.
func (s *Server) characterOutfits(id string) []stats.ChoiceValue {
	return s.characterOutfitsUnified(id)
}

// statsCatalogFor returns a character's effective stat catalog (world `shared/stats.json` + their outfits),
// matching `statsOf(file.read(), { outfits })` in `kazusa-ref/src/stats/register.ts:200-201`.
func (s *Server) statsCatalogFor(charID string) []stats.StatDef {
	cat := s.sharedStatsCatalog().Read()
	if charID == "" {
		return cat
	}
	return stats.StatsOf(cat, s.characterOutfits(charID))
}

// statsSituationFor renders formatted own, world, pair, and nearby-present stats via `stats.StatsTextFull` (`stats/register.ts`).
// When prompt is supplied, matches stats/register.ts:424-437 by extracting up to 4 backticked IDs for remote `toward` pair stats.
func (s *Server) statsSituationFor(charID string, here []string, prompt ...string) string {
	cat := s.statsCatalogFor(charID)
	hasOwnVisible := false
	for _, d := range cat {
		if d.Shown != "nobody" {
			hasOwnVisible = true
			break
		}
	}
	if !hasOwnVisible && len(here) == 0 {
		return ""
	}
	var rec stats.FullRecord
	_ = s.store.GetAgentJSON(charID, "stats", &rec)
	var worldRec stats.FullRecord
	var worldPtr *stats.FullRecord
	if s.store.GetAgentJSON(stats.WorldKey, "stats", &worldRec) && len(worldRec.Own) > 0 {
		worldPtr = &worldRec
	}
	toward := make([]stats.LabelledPerson, 0, len(here))
	present := make([]stats.PresentPerson, 0, len(here))
	seen := map[string]bool{charID: true}
	for _, id := range here {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		lbl := core.PersonLabel(s.actorName(id), id)
		toward = append(toward, stats.LabelledPerson{ID: id, Label: lbl})
		var pRec stats.FullRecord
		if s.store.GetAgentJSON(id, "stats", &pRec) && len(pRec.Own) > 0 {
			present = append(present, stats.PresentPerson{
				Label:   lbl,
				Catalog: s.statsCatalogFor(id),
				Record:  &pRec,
			})
		}
	}
	if len(prompt) > 0 && prompt[0] != "" {
		const namedShown = 4
		added := 0
		pText := prompt[0]
		for added < namedShown {
			openIdx := strings.IndexByte(pText, '`')
			if openIdx < 0 {
				break
			}
			rest := pText[openIdx+1:]
			closeIdx := strings.IndexByte(rest, '`')
			if closeIdx < 0 {
				break
			}
			cand := rest[:closeIdx]
			pText = rest[closeIdx+1:]
			if cand == "" || strings.ContainsAny(cand, " \t\n\r") || seen[cand] {
				continue
			}
			if s.store != nil {
				if _, ok := s.store.GetCharacter(cand); !ok {
					if !strings.HasPrefix(cand, "user:") && !strings.HasPrefix(cand, "guest:") {
						continue
					}
				}
			}
			seen[cand] = true
			toward = append(toward, stats.LabelledPerson{ID: cand, Label: core.PersonLabel(s.actorName(cand), cand)})
			added++
		}
	}
	return strings.TrimSpace(stats.StatsTextFull(stats.StatsView{
		Catalog: cat,
		Record:  &rec,
		World:   worldPtr,
		Toward:  toward,
		Present: present,
	}))
}

// knownPeopleRoster formats top familiar & active onstage friends not currently standing with `charID`.
func (s *Server) knownPeopleRoster(charID string, simMS int64, exclude map[string]bool) string {
	return s.knownPeopleRosterWithLimit(charID, simMS, exclude, 20)
}

func (s *Server) knownPeopleRosterWithLimit(charID string, simMS int64, exclude map[string]bool, limit int) string {
	if limit <= 0 {
		limit = 20
	}
	if mi := s.ensureFullMemoryIndex(); mi != nil {
		personal := mi.Personal(charID)
		var pages []markdown.Page
		for _, p := range personal {
			if p.Kind == "person" && p.ID != charID {
				pages = append(pages, p)
			}
		}
		if len(pages) > 0 {
			var famRec memory.FamiliarityRecord
			scores := make(map[string]float64)
			if s.store != nil && s.store.GetAgentJSON(charID, "familiarity", &famRec) {
				for k, e := range famRec {
					scores[k] = memory.Activation(e, simMS, memory.DefaultFamiliarityConfig().Decay)
				}
			}
			rendered := memory.RenderRoster(pages, limit, func(id string) string { return s.actorName(id) }, scores, exclude)
			if strings.TrimSpace(rendered) != "" {
				return rendered
			}
		}
	}
	seen := make(map[string]bool)
	var names []string
	addPerson := func(id string) {
		if id == "" || id == charID || exclude[id] || seen[id] || len(names) >= limit {
			return
		}
		seen[id] = true
		names = append(names, fmt.Sprintf("%s (phone: chat:direct:%s)", core.PersonLabel(s.actorName(id), id), id))
	}
	if s.friends != nil {
		if chars, err := s.store.ListCharacters(); err == nil {
			var onstage []string
			meta := s.loadWorldMeta()
			for _, c := range chars {
				if c.ID != charID && c.ID != meta.SystemAgent && (s.stage == nil || s.stage.IsOnstage(c.ID)) {
					onstage = append(onstage, c.ID)
				}
			}
			fl := s.friends.ListOf(charID, onstage)
			for _, fid := range fl.Friends {
				addPerson(fid)
			}
		}
	}
	var famRec memory.FamiliarityRecord
	if s.store.GetAgentJSON(charID, "familiarity", &famRec) && len(famRec) > 0 {
		top := memory.TopFamiliar(famRec, simMS, memory.DefaultFamiliarityConfig().Decay, limit)
		for _, tf := range top {
			addPerson(tf.ID)
		}
	}
	return strings.Join(names, ", ")
}
