package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

func (s *Server) buildWireStatus(agentID string) map[string]any {
	brain := "idle"
	queued := 0
	var failure any
	if s.perception != nil {
		bs := s.perception.GetBrainState(agentID)
		if bs.Brain != "" {
			brain = bs.Brain
		}
		queued = bs.Queued
		if bs.Failure != nil {
			failure = bs.Failure
		}
	}
	onstage := true
	playedBy := ""
	var playedAct *stage.PlayedActivity
	var offstageSince int64
	if s.stage != nil {
		sr := s.stage.Get(agentID)
		onstage = sr.Onstage
		playedBy = sr.PlayedBy
		playedAct = sr.Activity
		if !sr.Onstage && sr.SinceMS > 0 {
			offstageSince = sr.SinceMS
		}
	}
	composing := []string{}
	if s.msgSvc != nil {
		if c := s.msgSvc.GetComposingChats(agentID); len(c) > 0 {
			composing = c
		}
	}
	out := map[string]any{
		"brain":       brain,
		"composingIn": composing,
		"queued":      queued,
		"onstage":     onstage,
	}
	if playedBy != "" {
		out["playedBy"] = playedBy
	}
	if offstageSince > 0 {
		out["offstageSince"] = offstageSince
	}
	if failure == nil {
		if df := s.decisionFailureOf(agentID); df != nil {
			failure = df
		}
	}
	if failure != nil {
		out["failure"] = failure
	}
	var t taskman.ActiveTask
	if playedBy != "" {
		if playedAct != nil {
			tm := map[string]any{
				"id":        playedAct.ID,
				"type":      playedAct.Type,
				"startedAt": playedAct.StartedAt,
			}
			if playedAct.Description != "" {
				tm["description"] = playedAct.Description
			}
			out["task"] = tm
		}
	} else if s.store.GetAgentJSON(agentID, "task", &t) && t.ID != "" && !t.IsFinished(s.currentSimMS()) {
		out["task"] = map[string]any{
			"id":          t.ID,
			"type":        string(t.Type),
			"description": t.Description,
			"startedAt":   t.StartedAtMS,
			"endAt":       t.EndAtMS,
		}
	}
	return out
}

func (s *Server) buildWireLocation(agentID string) map[string]any {
	var rec location.LocationRecord
	if s.store.GetAgentJSON(agentID, "location", &rec) && rec.PlaceID != "" {
		out := map[string]any{
			"placeId": rec.PlaceID,
			"since":   rec.Since,
		}
		if rec.Trip != nil {
			trip := *rec.Trip
			if trip.Legs == nil {
				trip.Legs = []location.Leg{}
			}
			out["trip"] = &trip
		}
		if len(rec.Noticed) > 0 {
			out["noticed"] = rec.Noticed
		}
		return out
	}
	if c, ok := s.store.GetCharacter(agentID); ok && c.Location != "" {
		return map[string]any{"placeId": c.Location, "since": 0}
	}
	return nil
}

func isUserID(id string) bool {
	return id == "owner" || strings.HasPrefix(id, "user:")
}

func audienceHasUser(members []string) bool {
	for _, m := range members {
		if isUserID(m) {
			return true
		}
	}
	return false
}

// translateSimEvent translates an event for the default owner viewer (convenience wrapper for tests).
func (s *Server) translateSimEvent(ev sim.StreamEvent) []map[string]any {
	return s.translateSimEventForViewer(ev, "owner", s.loadWorldMeta().UserID)
}

// translateSimEventForViewer converts internal sim.StreamEvent values into @kazusa/client StreamEventSchema frames
// filtered per connected viewer matching `messaging/http.ts:691-750` 1:1.
func (s *Server) translateSimEventForViewer(ev sim.StreamEvent, viewerRole, viewerID string) []map[string]any {
	isOwner := viewerRole == "owner"
	isVisitor := viewerRole == "visitor"
	manages := isOwner
	meta := s.loadWorldMeta()

	// Resolve who this viewer owns right now (read per event since they may switch mid-stream).
	var playedID string
	if !isVisitor && viewerID != "" {
		if pc := s.playingActorFor(viewerID); pc != nil {
			playedID = pc.ID
		}
	}
	ownsAudience := func(audience []string, chatID string) bool {
		if isVisitor {
			return false
		}
		hasUser := audienceHasUser(audience)
		if !isOwner && hasUser {
			return false
		}
		for _, m := range audience {
			if playedID != "" && m == playedID {
				return true
			}
			if isOwner && (m == meta.UserID || m == "owner" || (strings.HasPrefix(m, "user:") && !strings.HasPrefix(m, "user:invited-")) || (meta.SystemAgent != "" && m == meta.SystemAgent)) {
				return true
			}
		}
		if isOwner && ((meta.SystemAgent != "" && (chatID == "direct:"+meta.SystemAgent || strings.HasPrefix(chatID, "direct:"+meta.SystemAgent+":"))) || (meta.UserID != "" && (chatID == "direct:"+meta.UserID || strings.HasPrefix(chatID, "direct:"+meta.UserID+":")))) {
			return true
		}
		return false
	}

	var out []map[string]any
	switch ev.Kind {
	case "message.sent":
		chatID, _ := ev.Payload["chatId"].(string)
		msg, _ := ev.Payload["message"].(map[string]any)
		if chatID != "" && msg != nil {
			audience := ev.Actors
			if s.msgSvc != nil && s.msgSvc.HasChat(chatID) {
				if mems := s.msgSvc.MembersOf(chatID); len(mems) > 0 {
					audience = mems
				}
			}
			inner := map[string]any{
				"type":    "message",
				"chatId":  chatID,
				"message": msg,
			}
			own := ownsAudience(audience, chatID)
			if own {
				out = append(out, inner)
			} else if !audienceHasUser(audience) {
				out = append(out, map[string]any{
					"type":  "observed",
					"event": inner,
				})
			}
		}
	case "chat.created":
		chatID, _ := ev.Payload["chatId"].(string)
		if chatID != "" {
			audience := ev.Actors
			if s.msgSvc != nil && s.msgSvc.HasChat(chatID) {
				if mems := s.msgSvc.MembersOf(chatID); len(mems) > 0 {
					audience = mems
				}
			}
			inner := map[string]any{"type": "chats", "chatId": chatID}
			if ownsAudience(audience, chatID) {
				out = append(out, inner)
			}
			if !audienceHasUser(audience) {
				out = append(out, map[string]any{"type": "observed", "event": inner})
			}
		}
	case "move", "travel", "arrive":
		for _, id := range ev.Actors {
			if !manages && meta.SystemAgent != "" && id == meta.SystemAgent {
				continue
			}
			if rec := s.buildWireLocation(id); rec != nil {
				out = append(out, map[string]any{
					"type":        "location",
					"characterId": id,
					"record":      rec,
				})
			}
		}
	case "status", "task.started", "task.finished", "task.delayed":
		for _, id := range ev.Actors {
			if id == "" {
				continue
			}
			if !manages && meta.SystemAgent != "" && id == meta.SystemAgent {
				continue
			}
			st := ev.Payload["status"]
			if st == nil {
				st = s.buildWireStatus(id)
			}
			out = append(out, map[string]any{
				"type":        "status",
				"characterId": id,
				"status":      st,
			})
		}
	case "clock.play", "clock.hold", "clock":
		if s.clk != nil {
			cs := s.clk.ToState()
			clkMap := map[string]any{
				"simTime":   cs.SimTime,
				"speed":     cs.Speed,
				"updatedAt": cs.UpdatedAt,
			}
			if manages && cs.Hold != nil {
				clkMap["hold"] = cs.Hold
			}
			out = append(out, map[string]any{
				"type":  "clock",
				"clock": clkMap,
			})
		}
	case "journal":
		if evObj, ok := ev.Payload["event"]; ok && evObj != nil {
			if !manages {
				if audienceHasUser(ev.Actors) {
					break
				}
				// Match identity.ts `involvesUser`: also hide attention.decided lines authored by user:* outsiders.
				if m, ok := evObj.(map[string]any); ok {
					if p, ok := m["payload"].(map[string]any); ok {
						if lines, ok := p["lines"].([]any); ok {
							hasUserLine := false
							for _, ln := range lines {
								if lm, ok := ln.(map[string]any); ok {
									if snd, _ := lm["sender"].(string); isUserID(snd) {
										hasUserLine = true
										break
									}
								}
							}
							if hasUserLine {
								break
							}
						}
					}
				}
			}
			out = append(out, map[string]any{
				"type":  "journal",
				"event": evObj,
			})
		}
	case "places":
		out = append(out, map[string]any{"type": "places"})
	case "player":
		if !isVisitor {
			out = append(out, map[string]any{"type": "player"})
		}
	case "friends":
		if pair, ok := ev.Payload["pair"].([]string); ok && len(pair) > 0 {
			out = append(out, map[string]any{
				"type": "friends",
				"pair": pair,
			})
		}
	case "typing":
		if tp, ok := ev.Payload["typing"]; ok && tp != nil {
			audience := ev.Actors
			if ownsAudience(audience, "") {
				if b, err := json.Marshal(tp); err == nil {
					var m map[string]any
					if json.Unmarshal(b, &m) == nil {
						out = append(out, m)
					}
				}
			} else if !audienceHasUser(audience) {
				out = append(out, map[string]any{
					"type":  "observed",
					"event": tp,
				})
			}
		}
	case "desires":
		// Match `desires/http.ts:25-30`: `{ type: "desires", characterId, record }` (flat envelope, never double-nested).
		frame := map[string]any{"type": "desires"}
		for k, v := range ev.Payload {
			frame[k] = v
		}
		out = append(out, frame)
	case "stats":
		// Match `stats/register.ts:539-546`: `{ type: "stats", characterId?, record }` or `{ type: "stats", catalog: true }`.
		frame := map[string]any{"type": "stats"}
		if _, hasCat := ev.Payload["catalog"]; hasCat {
			frame["catalog"] = true
		} else {
			for k, v := range ev.Payload {
				frame[k] = v
			}
		}
		out = append(out, frame)
	case "read":
		if rd, ok := ev.Payload["read"]; ok && rd != nil {
			if ownsAudience(ev.Actors, "") {
				if b, err := json.Marshal(rd); err == nil {
					var m map[string]any
					if json.Unmarshal(b, &m) == nil {
						out = append(out, m)
					}
				}
			}
		}
	}
	return out
}

func (s *Server) handleKazusaEventsSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	viewerRole := "owner"
	viewerID, isOwner := s.viewerPersonID(r)
	if v, ok := AuthViewerFromContext(r.Context()); ok {
		viewerRole = v.Role
	} else if !isOwner {
		viewerRole = "visitor"
	}

	writeSSE := func(frame map[string]any) bool {
		b, err := json.Marshal(frame)
		if err != nil {
			return true
		}
		evType, _ := frame["type"].(string)
		if evType != "" {
			if _, werr := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, b); werr != nil {
				return false
			}
		} else {
			if _, werr := fmt.Fprintf(w, "data: %s\n\n", b); werr != nil {
				return false
			}
		}
		flusher.Flush()
		return true
	}

	// Track collaborator page presence so idle collaborators auto-release after 30m (`stage/absence.ts`).
	if viewerRole == "collaborator" && viewerID != "" && s.absence != nil {
		leavePresence := s.absence.Here(viewerID)
		defer leavePresence()
	}

	// Subscribe BEFORE building the initial connected snapshot so no events are missed in-flight (`messaging/http.ts:780-805`).
	ch, unsub := s.world.Subscribe()
	defer unsub()

	// Send initial connected frame expected by @kazusa/client ObserverConnectedEventSchema (`typing` + `statuses`).
	activeTyping := []any{}
	if s.msgSvc != nil {
		for _, tev := range s.msgSvc.GetTyping("") {
			if !isOwner && (isUserID(tev.SenderID) || (tev.ChatID != "" && audienceHasUser(s.msgSvc.MembersOf(tev.ChatID)))) {
				continue
			}
			activeTyping = append(activeTyping, tev)
		}
	}
	meta := s.loadWorldMeta()
	statuses := map[string]any{}
	if chars, err := s.store.ListCharacters(); err == nil {
		for _, c := range chars {
			if !isOwner && meta.SystemAgent != "" && c.ID == meta.SystemAgent {
				continue
			}
			statuses[c.ID] = s.buildWireStatus(c.ID)
		}
	}
	writeSSE(map[string]any{
		"type":     "connected",
		"typing":   activeTyping,
		"statuses": statuses,
	})

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, werr := fmt.Fprint(w, ": ping\n\n"); werr != nil {
				return
			}
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			for _, frame := range s.translateSimEventForViewer(ev, viewerRole, viewerID) {
				if !writeSSE(frame) {
					return
				}
			}
		}
	}
}
