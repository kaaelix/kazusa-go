package httpapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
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
		if face := core.ReadFace(wr); face != "" {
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
			if ws := s.safeWorkspaceDir(agentID); ws != "" {
				roots = append(roots, filepath.Join(ws, "skills"))
			}
			if s.wikiDir != "" {
				// 1. World-level skills override (`<world>/shared/skills`).
				roots = append(roots, filepath.Join(filepath.Dir(s.wikiDir), "skills"))
				// 2. Bundled Kazusa engine skills (`apps/kazusa/shared/skills`).
				kazusaRoot := filepath.Dir(filepath.Dir(filepath.Dir(s.wikiDir)))
				for _, sub := range []string{
					filepath.Join(kazusaRoot, "shared", "skills"),
					filepath.Join(kazusaRoot, "plugins", "kazusa", "skills"),
				} {
					if fi, err := os.Stat(sub); err == nil && fi.IsDir() {
						roots = append(roots, sub)
					}
				}
			}
			return roots
		},
	}
}

func (s *Server) appendTaskLedger(agentID, text string, simMS int64, kind string, payload map[string]any) {
	if s.ledger == nil || agentID == "" || strings.TrimSpace(text) == "" {
		return
	}
	_ = s.ledger.Append(agentID, "tasks", text, simMS, kind, payload)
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

func (s *Server) syncAllTaskWakes() {
	s.initTaskWakes()
	s.syncAllArrivalWakes()
	nowMS := s.currentSimMS()
	for _, id := range s.store.ListAgentIDs("task") {
		var t taskman.ActiveTask
		if !s.store.GetAgentJSON(id, "task", &t) || t.ID == "" {
			continue
		}
		if s.stage != nil && !s.stage.IsAIControlled(id) {
			s.taskWakes.Set(id, nil)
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
		s.taskWakes.Set(id, &endAt)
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
		_ = s.store.SetAgentJSON(agentID, "last_deadline_fired", deadlineKey)
		// Re-anchor desires so the finishing task's effects settle.
		// Matches kazusa-ref taskman/register.ts + index.ts:522-540:
		// DO NOT delete the task lease here — keep it in store so the waking character
		// can call `delay_task` (extending it) or `start_task` (recording priorTask + notes + company).
		var drec desires.DesireRecord
		if s.store.GetAgentJSON(agentID, "desires", &drec) && drec.AnchorAt > 0 {
			settled := desires.AnchorAt(desires.DefaultConfig(), &drec, nowMS)
			settled.Effects = nil
			_ = s.store.SetAgentJSON(agentID, "desires", settled)
		}
		if t.Type == taskman.CatSleeping && (s.stage == nil || s.stage.IsAIControlled(agentID)) {
			// Skip legacy runSleepConsolidation if SleepService already handled bedtime consolidation for this sleep task.
			sleepAlreadyRan := false
			if s.sleepSvc != nil {
				for _, sr := range s.sleepSvc.Runs(agentID) {
					if sr.At >= t.StartedAtMS {
						sleepAlreadyRan = true
						break
					}
				}
			}
			var lastSleep string
			_ = s.store.GetAgentJSON(agentID, "last_sleep_consolidated", &lastSleep)
			if !sleepAlreadyRan && lastSleep != t.ID {
				_ = s.store.SetAgentJSON(agentID, "last_sleep_consolidated", t.ID)
				go func(id string, at int64) {
					_, _ = s.runSleepConsolidation(context.Background(), id, at)
				}(agentID, nowMS)
			}
		}
		if note == "" {
			note = fmt.Sprintf("Your activity (%s) has finished.", t.Description)
		}
		if s.perception != nil {
			s.perception.Deadline(agentID, t.ID, time.UnixMilli(t.EndAtMS).UTC().Format(time.RFC3339), note)
		}
		// Matches perception/perception.ts:1881-1891: release any DMs deferred until this task ended.
		go s.drainDeferredStimuliFor(agentID, t.ID)
		s.world.Broadcast("status", []string{agentID}, map[string]any{"id": agentID, "task": t})
		// Trigger real check-in brain turn when a task deadline fires (matching perception.deadline handoff).
		// Respect #280 pacing: a slowed character waits until notBefore instead of running an immediate turn.
		if notBefore, slowed := s.slowedUntil(agentID, nowMS); slowed && notBefore > nowMS {
			if s.taskWakes != nil {
				nb := notBefore
				s.taskWakes.Set(agentID, &nb)
			}
			return
		}
		busy := (s.turnQ != nil && s.turnQ.isTurnActive(agentID)) || (s.slots != nil && s.slots.HasSlotOrWaiting(agentID))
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
	meta := s.loadWorldMeta()
	chars, _ := s.store.ListCharacters()
	cast := make([]string, 0, len(chars))
	for _, c := range chars {
		if c.ID == meta.SystemAgent || c.Location == "" {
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
				StartedAt:   time.UnixMilli(t.StartedAtMS).UTC().Format(time.RFC3339),
				EndAt:       time.UnixMilli(t.EndAtMS).UTC().Format(time.RFC3339),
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
			prompt, ok := s.skillTextLoader(agentID).LoadBody("task-lifecycle")
			if !ok || prompt == "" {
				prompt = "You have no active activity right now. Decide what you want to do next: start an activity or travel (`start_task`), message someone (`send_message`), speak aloud (`speak`), or start a group (`create_group`)."
			}
			s.perception.IdleWake(agentID, prompt)
			// Drain dispatches once through perception_wire's deliver callback; never spawn a second concurrent turn.
			_ = s.perception.Drain(agentID)
		},
		MaxAgentsPerTick: 2,
	})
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
	const windowMS int64 = 5 * 60_000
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
		s.appendTaskLedger(id, fmt.Sprintf("Stopped %s (%s).", activeTask.Type, activeTask.Description), atMS, "task.stopped", payload)
		_ = s.store.SetAgentJSON(id, "task", activeTask)
		payload["seq"] = journalSeq(atMS, "task.stopped", []string{id}, payload)
		s.world.Broadcast("task.stopped", []string{id}, payload)
		s.world.Broadcast("status", []string{id}, map[string]any{"id": id, "task": activeTask})
	}
	var desRec desires.DesireRecord
	var desPtr *desires.DesireRecord
	if s.store.GetAgentJSON(id, "desires", &desRec) {
		desPtr = &desRec
	}
	settled := desires.AnchorAt(desires.DefaultConfig(), desPtr, atMS)
	settled.Effects = nil
	_ = s.store.SetAgentJSON(id, "desires", settled)
	if s.world != nil {
		s.world.Broadcast("desires", []string{id}, map[string]any{"characterId": id, "record": settled})
	}
}

// handBackCharacter mirrors `createHandBack` + `desires.resume` when a person releases a character (`index.ts:682-693`).
func (s *Server) handBackCharacter(id string, sinceMS, nowMS int64) {
	var desRec desires.DesireRecord
	if s.store.GetAgentJSON(id, "desires", &desRec) {
		resumed := desires.ResumeAfter(desires.DefaultConfig(), desRec, sinceMS, nowMS)
		_ = s.store.SetAgentJSON(id, "desires", resumed)
	}
	stage.HandBack(stage.HandBackDeps{
		MessageLog: func(afterMS int64, limit int, _ []string) []stage.PlayedMessage {
			if s.msgSvc != nil {
				var out []stage.PlayedMessage
				for _, sum := range s.msgSvc.ListChats(id, "") {
					cid := sum.SessionKey
					if _, after, ok := strings.Cut(cid, ":chat:"); ok && after != "" {
						cid = after
					} else {
						cid = strings.TrimPrefix(cid, "chat:")
					}
					hist := s.msgSvc.GetChatHistory(cid, id, nil, 50)
					for _, lm := range hist.Messages {
						if lm.Timestamp <= afterMS {
							continue
						}
						out = append(out, stage.PlayedMessage{
							Sender:    lm.SenderID,
							ByPlayer:  lm.SenderID == id,
							Timestamp: lm.Timestamp,
							Text:      lm.Text,
							Audience:  sum.Members,
						})
					}
				}
				return out
			}
			rows, _ := s.store.RecentMessages("direct:"+id, limit)
			var out []stage.PlayedMessage
			for _, m := range rows {
				ts := int64(m.SimTime * 1000)
				if ts <= afterMS {
					continue
				}
				out = append(out, stage.PlayedMessage{
					Sender:    m.ActorID,
					ByPlayer:  m.ActorID == id,
					Timestamp: ts,
					Text:      m.Content,
				})
			}
			return out
		},
		NameOf: s.actorName,
		MovedSince: func(cid string, since int64) bool {
			var locRec location.LocationRecord
			return s.store.GetAgentJSON(cid, "location", &locRec) && locRec.Since > since
		},
		IdleWake: func(cid string) {
			if s.perception != nil {
				s.perception.IdleWake(cid, "You are back in control of yourself.")
				_ = s.perception.Drain(cid)
			}
		},
		LookBack: func(cid, lines string) {
			// Match index.ts:685-692 & memory/sleep.ts:907-921: open a review night + deliver look-back turn.
			msg := "While someone else guided you:\n" + lines
			if sleepSvc := s.ensureSleepService(); sleepSvc != nil {
				if night := sleepSvc.BeginManualNight(cid, true); night != nil {
					if offer := sleepSvc.BuildOffer(cid, night, lines); offer != "" {
						msg = msg + "\n\n" + offer
					}
				}
			}
			if s.perception != nil {
				s.perception.Receive(cid, perception.PendingItem{
					ID:         fmt.Sprintf("handback:%s:%d", cid, nowMS),
					SessionKey: "agent:" + cid + ":tasks",
					Sender:     "kazusa:stage",
					Text:       msg,
					Timestamp:  nowMS,
					Idle:       true,
				})
				_ = s.perception.Drain(cid)
			}
		},
	}, id, sinceMS)
	s.syncAllTaskWakes()
}

// whereaboutsFor renders `Where you are` using `location.RenderWhereabouts` and familiarity.
func (s *Server) whereaboutsFor(agentID, fallbackLoc string, simMS int64) string {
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
	for _, tf := range memory.TopFamiliar(famRec, simMS, memory.DefaultFamiliarityConfig().Decay, 12) {
		famMap[tf.ID] = tf.Activation
		known[tf.ID] = true
	}
	var company []location.Companion
	chars, _ := s.store.ListCharacters()
	for _, c := range chars {
		if c.ID != agentID && c.Location == locRec.PlaceID && (s.stage == nil || s.stage.IsOnstage(c.ID)) {
			company = append(company, location.Companion{ID: c.ID, Name: c.Name})
		}
	}
	return location.RenderWhereabouts(fm, &locRec, simMS, location.PlaceKnowledge{
		Known:       known,
		Familiarity: famMap,
	}, 8, company, "", nil)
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

// judgeLocationFeasibility mirrors `location/judgment.ts`: uses the configured LLM +
// deterministic `location.DecideJudgment` (`SeededRoll`) to judge ambiguous moves/encounters.
func (s *Server) judgeLocationFeasibility(ctx context.Context, charID, from, to, purpose string, simMS int64) location.Judgment {
	seed := []any{charID, from, to, simMS / 60_000}
	bURL, key, mdl := s.loadLLMConfig("")
	if s.llm == nil || bURL == "" || mdl == "" || !decisionCB.Allow(time.Now()) {
		return location.DecideJudgment(location.LikelihoodUnlikely, location.DefaultLikelihoodProbabilities, seed, "fallback", "no direct route")
	}
	jctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	judgeSys := "Judge how likely this character can reach the destination on foot/transit in-world. Reply ONLY with one label: certain, likely, even, unlikely, or no chance."
	if rubric := s.skillTextLoader(charID).RubricInstructions("location-judgment"); rubric != "" {
		judgeSys = rubric + "\n\nReply ONLY with one likelihood label: certain, likely, even, unlikely, or no chance."
	}
	raw, err := s.llm.ChatCompletion(jctx, bURL, key, mdl, []providers.ChatMessage{
		{Role: "system", Content: judgeSys},
		{Role: "user", Content: fmt.Sprintf("Character: %s\nFrom: %s\nTo: %s\nPurpose: %s", s.actorName(charID), from, to, purpose)},
	}, 24)
	if err != nil {
		return location.DecideJudgment(location.LikelihoodUnlikely, location.DefaultLikelihoodProbabilities, seed, "fallback", err.Error())
	}
	low := strings.ToLower(strings.TrimSpace(raw))
	word := location.LikelihoodUnlikely
	switch {
	case strings.Contains(low, "no chance"):
		word = location.LikelihoodNoChance
	case strings.Contains(low, "unlikely"):
		word = location.LikelihoodUnlikely
	case strings.Contains(low, "certain"):
		word = location.LikelihoodCertain
	case strings.Contains(low, "likely"):
		word = location.LikelihoodLikely
	case strings.Contains(low, "even"):
		word = location.LikelihoodEven
	}
	return location.DecideJudgment(word, location.DefaultLikelihoodProbabilities, seed, "model", low)
}

// characterOutfits lists a character's non-usual outfit portraits (sorted) for `stats.StatsOf`.
func (s *Server) characterOutfits(id string) []stats.ChoiceValue {
	ws := s.safeWorkspaceDir(id)
	if ws == "" {
		return nil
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
}

// statsCatalogFor returns a character's effective stat catalog (world `shared/stats.json` + their outfits),
// matching `statsOf(file.read(), { outfits })` in `kazusa-ref/src/stats/register.ts:200-201`.
func (s *Server) statsCatalogFor(charID string) []stats.StatDef {
	statsPath := filepath.Join(s.cfg.DataDir, "shared", "stats.json")
	if s.wikiDir != "" {
		statsPath = filepath.Join(filepath.Dir(s.wikiDir), "stats.json")
	}
	cat := stats.NewCatalogFile(statsPath, nil).Read()
	if charID == "" {
		return cat
	}
	return stats.StatsOf(cat, s.characterOutfits(charID))
}

// statsSituationFor renders formatted own & pair stats via `stats.StatsTextFull` (`stats/stats.ts`).
func (s *Server) statsSituationFor(charID string, here []string) string {
	cat := s.statsCatalogFor(charID)
	if len(cat) == 0 {
		return ""
	}
	var rec stats.FullRecord
	_ = s.store.GetAgentJSON(charID, "stats", &rec)
	toward := make([]stats.LabelledPerson, 0, len(here))
	for _, id := range here {
		if id != charID {
			toward = append(toward, stats.LabelledPerson{ID: id, Label: core.PersonLabel(s.actorName(id), id)})
		}
	}
	return strings.TrimSpace(stats.StatsTextFull(stats.StatsView{
		Catalog: cat,
		Record:  &rec,
		Toward:  toward,
	}))
}

// knownPeopleRoster formats top familiar & active onstage friends not currently standing with `charID`.
func (s *Server) knownPeopleRoster(charID string, simMS int64, exclude map[string]bool) string {
	seen := make(map[string]bool)
	var names []string
	addPerson := func(id string) {
		if id == "" || id == charID || exclude[id] || seen[id] {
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
				if len(names) >= 8 {
					break
				}
			}
		}
	}
	var famRec memory.FamiliarityRecord
	if s.store.GetAgentJSON(charID, "familiarity", &famRec) && len(famRec) > 0 {
		top := memory.TopFamiliar(famRec, simMS, memory.DefaultFamiliarityConfig().Decay, 10)
		for _, tf := range top {
			addPerson(tf.ID)
			if len(names) >= 10 {
				break
			}
		}
	}
	return strings.Join(names, ", ")
}
