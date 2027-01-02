package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
	"github.com/f1yingbanana/kazusa-go/internal/timeline"
)

type msgSpeechAdapter struct {
	svc *messaging.Service
}

func (a msgSpeechAdapter) Current(agentID string) *perception.CurrentSpeech {
	if a.svc == nil {
		return nil
	}
	cur, ok := a.svc.CurrentSpeech(agentID)
	if !ok || cur == nil {
		return nil
	}
	return &perception.CurrentSpeech{
		SessionKey: cur.SessionKey,
		Medium:     cur.Medium,
		State:      cur.State,
		Said:       cur.Said,
		Unsaid:     cur.Unsaid,
	}
}

func (a msgSpeechAdapter) Interrupt(agentID string, handoff *perception.SpeechHandoff) bool {
	if a.svc == nil || handoff == nil {
		return false
	}
	return a.svc.Interrupt(agentID, &messaging.SpeechHandoff{
		Message: handoff.Message,
		AtPause: handoff.AtPause,
	})
}

func (a msgSpeechAdapter) PeerTyping(agentID, sessionKey string) bool {
	if a.svc == nil {
		return false
	}
	return a.svc.IsPeerTyping(agentID, sessionKey)
}

type msgConvAdapter struct {
	svc *messaging.Service
	srv *Server
}

func (a msgConvAdapter) TuneOut(agentID, conversation string) bool {
	if a.svc == nil {
		return false
	}
	sk := conversation
	if !strings.HasPrefix(sk, "agent:") {
		sk = "agent:" + agentID + ":" + conversation
	}
	_, ok := a.svc.TuneOut(agentID, sk)
	if ok && a.srv != nil && a.srv.ledger != nil {
		_ = a.srv.ledger.Append(agentID, "tasks", "Tuned out of "+conversation, a.srv.currentSimMS(), "chat.members_changed", map[string]any{
			"chatId":   conversation,
			"tunedOut": conversation,
		})
	}
	return ok
}

// initPerceptionWiring connects the full `perception.PerceptionEngine` orchestrator (`orchestrator.go`,
// 1:1 port of `kazusa-ref/src/perception/perception.ts`) with MessagingService, Stage, Clock, Taskman,
// DecisionDB, SkillTextLoader, and BrainState SSE broadcasts (`messaging/register.ts:484-597`).
func (s *Server) initPerceptionWiring() {
	if s.perception == nil {
		return
	}
	p := s.perception
	if s.msgSvc != nil {
		p.AttachSpeech(msgSpeechAdapter{svc: s.msgSvc})
		p.AttachConversations(msgConvAdapter{svc: s.msgSvc, srv: s})
		p.OnRead(func(agentID string, keys, sessionKeys []string) {
			s.msgSvc.MarkRead(agentID, keys, sessionKeys)
		})
	}
	p.OnBrainStateChange(func(agentID, _ string, _ int) {
		if s.world != nil {
			s.world.Broadcast("status", []string{agentID}, map[string]any{"id": agentID})
		}
	})
	p.SetHooks(perception.PerceptionHooks{
		Played: func(agentID string) bool {
			return s.stage != nil && s.stage.Get(agentID).PlayedBy != ""
		},
		Onstage: func(agentID string) bool {
			return s.stage == nil || s.stage.IsOnstage(agentID)
		},
		IsSystemAgent: func(agentID string) bool {
			meta := s.loadWorldMeta()
			return meta.SystemAgent != "" && agentID == meta.SystemAgent
		},
		Realtime: func(_ string, item perception.PendingItem) bool {
			return item.IsHuddle()
		},
		ClockSpeed: func() float64 {
			if s.clk != nil {
				return s.clk.Now().Speed
			}
			if s.world != nil {
				running, spd, _ := s.world.State()
				if running {
					return spd
				}
			}
			return 0
		},
		TaskLookup: func(agentID string) *perception.ActiveTaskRef {
			if s.store == nil {
				return nil
			}
			var t taskman.ActiveTask
			if !s.store.GetAgentJSON(agentID, "task", &t) || t.ID == "" {
				return nil
			}
			return &perception.ActiveTaskRef{
				ID:          t.ID,
				Type:        string(t.Type),
				Description: t.Description,
				EndAt:       time.UnixMilli(t.EndAtMS).UTC().Format(time.RFC3339),
			}
		},
		GuidanceText: func(agentID, skillName string) string {
			txt, _ := s.skillTextLoader(agentID).LoadBody(skillName)
			return txt
		},
		TurnOver: func(agentID string) {
			if s.turns != nil {
				s.turns.ReopenActivityChoice(agentID)
			}
		},
		OnDecision: func(agentID string, _ perception.AttentionDecision, _ perception.DecisionTrace, rec *perception.DecisionRecord) {
			if s.decDB != nil && rec != nil {
				_ = s.decDB.Record(agentID, *rec)
			}
		},
		EvaluateDecision: func(ctx context.Context, req perception.DecisionRequest) perception.DecisionResult {
			return s.evaluatePerceptionDecision(ctx, req)
		},
		Simulation: func() perception.SimulationSettings {
			return s.simulationSettings().Effective()
		},
		Confirm: func(agentID string, item perception.PendingItem) (string, bool) {
			if !item.Foreseen {
				return item.Text, true
			}
			// Support canonical `sighting|<kind>|<subject>|<place>|<at>[|<between>]` (`location/register.ts:796-930`)
			// as well as legacy `sight:<observer>:<subject>:<at>`.
			var kind, subjID, placeID, betweenID string
			if strings.HasPrefix(item.ID, "sighting|") {
				parts := strings.Split(item.ID, "|")
				if len(parts) < 5 {
					return "", false
				}
				kind, subjID, placeID = parts[1], parts[2], parts[3]
				if len(parts) >= 6 {
					betweenID = parts[5]
				}
				switch kind {
				case "arrive", "comes", "cross", "meet":
				default:
					return "", false
				}
			} else if strings.HasPrefix(item.ID, "sight:") {
				parts := strings.Split(item.ID, ":")
				if len(parts) < 3 {
					return "", false
				}
				kind, subjID = "cross", parts[2]
			} else {
				return item.Text, true
			}
			at := item.Timestamp
			if at <= 0 {
				at = s.currentSimMS()
			}
			if s.stage != nil && (!s.stage.PresentAt(agentID, at) || !s.stage.PresentAt(subjID, at) || !s.stage.IsOnstage(subjID)) {
				return "", false
			}
			if fmCheck := s.ensureFullMap(); fmCheck != nil && placeID != "" {
				if _, ok := fmCheck.Places[placeID]; !ok {
					return "", false
				}
				if kind == "meet" && betweenID != "" {
					if _, ok := fmCheck.Places[betweenID]; !ok {
						return "", false
					}
				}
			}
			loadLoc := func(id string) (location.LocationRecord, bool) {
				var rec location.LocationRecord
				if s.store.GetAgentJSON(id, "location", &rec) && (rec.PlaceID != "" || rec.Trip != nil) {
					return rec, true
				}
				if c, ok := s.store.GetCharacter(id); ok && c.Location != "" {
					return location.LocationRecord{PlaceID: c.Location, Since: 0}, true
				}
				return location.LocationRecord{}, false
			}
			obsLoc, okObs := loadLoc(agentID)
			subjLoc, okSubj := loadLoc(subjID)
			if !okObs || !okSubj {
				return "", false
			}
			nearAt := func(rec location.LocationRecord) (pid string, passing bool, fromID, towardID string) {
				pos := location.PositionAt(rec, at)
				if pos.Kind == "at" {
					return pos.PlaceID, false, "", ""
				}
				pid = pos.Near
				if pos.Trip != nil {
					for _, leg := range pos.Trip.Legs {
						if leg.At <= at {
							fromID = leg.PlaceID
						} else if towardID == "" {
							towardID = leg.PlaceID
						}
					}
				}
				return pid, true, fromID, towardID
			}
			obsPlace, obsPassing, obsFrom, obsToward := nearAt(obsLoc)
			subjPlace, subjPassing, subjFrom, subjToward := nearAt(subjLoc)
			if kind == "meet" {
				if betweenID == "" {
					return "", false
				}
				ends := map[string]bool{placeID: true, betweenID: true}
				if !obsPassing || !subjPassing || !ends[obsFrom] || !ends[obsToward] || subjFrom != obsToward || subjToward != obsFrom {
					return "", false
				}
			} else if placeID != "" {
				if obsPlace != placeID || subjPlace != placeID {
					return "", false
				}
			} else if obsPlace == "" || obsPlace != subjPlace {
				return "", false
			}
			// Match location/register.ts:843-866: group huddle members on arrive/cross, suppress self-huddle.
			present := []string{subjID}
			inGroupHuddle := false
			huddleAddr := ""
			if kind != "comes" && betweenID == "" && s.msgSvc != nil && obsPlace != "" {
				for _, h := range s.msgSvc.HuddlesAt(obsPlace) {
					hasSubj := false
					hasObs := false
					for _, m := range h.Members {
						if m == subjID {
							hasSubj = true
						}
						if m == agentID {
							hasObs = true
						}
					}
					if !hasSubj {
						continue
					}
					if hasObs {
						return "", false
					}
					var hPresent []string
					for _, m := range h.Members {
						if mRec, ok := loadLoc(m); ok {
							if mp, _, _, _ := nearAt(mRec); mp == obsPlace {
								hPresent = append(hPresent, m)
							}
						}
					}
					sort.Strings(hPresent)
					if len(hPresent) > 0 {
						if hPresent[0] != subjID {
							return "", false
						}
						present = hPresent
						inGroupHuddle = len(hPresent) > 1
						huddleAddr = h.Address
					}
					break
				}
			}
			// Deduplicate against already-noticed occupants when stationary (`location/register.ts:863-866`).
			if !obsPassing {
				noticedSet := make(map[string]bool, len(obsLoc.Noticed))
				for _, nid := range obsLoc.Noticed {
					noticedSet[nid] = true
				}
				allNoticed := true
				for _, pid := range present {
					if !noticedSet[pid] {
						allNoticed = false
						break
					}
				}
				if allNoticed {
					return "", false
				}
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
				return pid
			}
			actorLabel := func(id string) string {
				n := s.actorName(id)
				if n == "" || n == id {
					return "`" + id + "`"
				}
				return fmt.Sprintf("%s `%s`", n, id)
			}
			labels := make([]string, len(present))
			for i, id := range present {
				labels[i] = actorLabel(id)
			}
			whoLabel := labels[0]
			if len(labels) > 1 {
				whoLabel = strings.Join(labels[:len(labels)-1], ", ") + " and " + labels[len(labels)-1]
			}
			if inGroupHuddle {
				whoLabel += ", talking"
			}
			passesWord := "passes"
			if len(present) > 1 {
				passesWord = "pass"
			}
			pName := placeName(obsPlace)
			var text string
			switch {
			case kind == "meet" && betweenID != "":
				text = fmt.Sprintf("On the way between %s and %s, you pass %s going the other way.", placeName(placeID), placeName(betweenID), whoLabel)
			case kind == "comes":
				text = fmt.Sprintf("%s comes in.", actorLabel(subjID))
			case kind == "arrive":
				text = fmt.Sprintf("You see %s here.", whoLabel)
			case !obsPassing:
				tw := placeName(subjToward)
				if tw != "" {
					text = fmt.Sprintf("%s %s through %s, heading toward %s.", whoLabel, passesWord, pName, tw)
				} else {
					text = fmt.Sprintf("%s %s through %s.", whoLabel, passesWord, pName)
				}
			case subjPassing:
				text = fmt.Sprintf("On your way through %s, you notice %s passing too.", pName, whoLabel)
			default:
				text = fmt.Sprintf("On your way through %s, you notice %s there.", pName, whoLabel)
			}
			// Judge sighting via `location-judgment` (`notice` likelihood + seeded roll, `location/register.ts:868-941`).
			judgment := s.judgeSightingNotice(agentID, present, obsPlace, betweenID, kind, obsPassing, inGroupHuddle, at)
			if !judgment.Happens {
				return "", false
			}
			if !obsPassing && !subjPassing {
				// Re-read location immediately before updating Noticed so concurrent moves/trips are never clobbered.
				freshLoc, _ := loadLoc(agentID)
				seen := make(map[string]bool, len(freshLoc.Noticed))
				for _, nid := range freshLoc.Noticed {
					seen[nid] = true
				}
				for _, pid := range present {
					if !seen[pid] {
						seen[pid] = true
						freshLoc.Noticed = append(freshLoc.Noticed, pid)
					}
				}
				_ = s.store.SetAgentJSON(agentID, "location", freshLoc)
			}
			// Append `location.noticed` ledger row and broadcast `journal` SSE event (`location/register.ts:932-958`).
			payload := map[string]any{
				"subjects":    present,
				"placeId":     obsPlace,
				"moment":      kind,
				"word":        string(judgment.Word),
				"probability": judgment.Probability,
				"roll":        judgment.Roll,
				"source":      judgment.Source,
			}
			if betweenID != "" {
				payload["between"] = betweenID
			}
			if huddleAddr != "" {
				payload["huddle"] = huddleAddr
			}
			s.appendTaskLedger(agentID, text, at, "location.noticed", payload)
			if s.world != nil {
				ev := timeline.WithJournalSeq(timeline.JournalEvent{
					SimTime: float64(at),
					Kind:    "location.noticed",
					Actors:  []string{agentID},
					PlaceID: obsPlace,
					Payload: payload,
				})
				s.world.Broadcast("journal", []string{agentID}, map[string]any{
					"event": ev,
				})
			}
			return text, true
		},
	})
	p.SetDeliver(func(d perception.Delivery) error {
		bURL, key, mdl := s.loadLLMConfig("")
		if s.llm == nil || bURL == "" || mdl == "" {
			return fmt.Errorf("llm unavailable")
		}
		if s.turnQ != nil && s.turnQ.isTurnActive(d.AgentID) {
			// Release slot without halting the agent's perception inbox (stopped=false would mark unread keys read).
			s.perception.Ended(d.AgentID, d.ID, false)
			return fmt.Errorf("turn already active")
		}
		cid := "tasks:" + d.AgentID
		isGrp := false
		for _, sk := range d.SessionKeys {
			if _, after, ok := strings.Cut(sk, ":chat:"); ok && after != "" {
				cid = after
				isGrp = strings.HasPrefix(cid, "group:") || strings.HasPrefix(cid, "huddle:")
				break
			}
		}
		nowMS := s.currentSimMS()
		go s.runCharacterTurn(cid, d.AgentID, d.ID, d.Message, bURL, key, mdl, nowMS, isGrp, false)
		return nil
	})
	// Matches `perception/perception.ts:620`: recover any in-flight deliveries after restart.
	p.Recover()
}

func excerptRunes(s string, max int) *string {
	if s == "" {
		return nil
	}
	r := []rune(s)
	if len(r) > max {
		s = string(r[:max])
	}
	return &s
}

// readLocationPersonEvidence mirrors `person()` in kazusa-ref `location/register.ts:479-516`.
func (s *Server) readLocationPersonEvidence(wm *memory.WorldModel, fm *location.FullWorldMap, id string, simMS int64, passing bool) map[string]any {
	out := map[string]any{
		"id":             id,
		"name":           s.actorName(id),
		"passingThrough": passing,
	}
	placeLabel := func(pid string) string {
		if pid == "" {
			return ""
		}
		if fm != nil {
			if pl, ok := fm.Places[pid]; ok && pl.Name != "" {
				return fmt.Sprintf("%s `%s`", pl.Name, pid)
			}
		}
		return pid
	}
	if wm != nil {
		if pg, ok := wm.Pages[id]; ok && pg.Frontmatter.Home != "" {
			out["home"] = placeLabel(pg.Frontmatter.Home)
		}
	}
	identityTxt, soulTxt := "", ""
	if ws := s.safeWorkspaceDir(id); ws != "" {
		if raw, err := os.ReadFile(filepath.Join(ws, "IDENTITY.md")); err == nil {
			identityTxt = strings.TrimSpace(string(raw))
		}
		if raw, err := os.ReadFile(filepath.Join(ws, "SOUL.md")); err == nil {
			soulTxt = strings.TrimSpace(string(raw))
		}
	}
	if (identityTxt == "" || soulTxt == "") && s.wikiDir != "" {
		if card, ok := characters.ReadCharacterCard(s.wikiDir, id); ok && strings.TrimSpace(card.Text) != "" {
			if identityTxt == "" {
				identityTxt = strings.TrimSpace(card.Text)
			}
			if soulTxt == "" {
				soulTxt = strings.TrimSpace(card.Text)
			}
		}
	}
	if ex := excerptRunes(identityTxt, 4000); ex != nil {
		out["identity"] = *ex
	} else {
		out["identity"] = nil
	}
	if ex := excerptRunes(soulTxt, 16000); ex != nil {
		out["soul"] = *ex
	} else {
		out["soul"] = nil
	}
	actType, actDesc := "", ""
	if s.stage != nil && !s.stage.IsAIControlled(id) {
		if sr := s.stage.Get(id); sr.Activity != nil {
			actType = sr.Activity.Type
			actDesc = sr.Activity.Description
		}
	} else if s.store != nil {
		var ct taskman.ActiveTask
		if s.store.GetAgentJSON(id, "task", &ct) && ct.ID != "" && !ct.IsFinished(simMS) {
			actType = string(ct.Type)
			actDesc = ct.Description
		}
	}
	if actType != "" {
		act := map[string]any{"type": actType}
		if actDesc != "" {
			act["description"] = actDesc
		}
		out["activity"] = act
	}
	whereNow := "unknown"
	if s.store != nil {
		var rec location.LocationRecord
		hasLoc := s.store.GetAgentJSON(id, "location", &rec) && (rec.PlaceID != "" || rec.Trip != nil)
		if !hasLoc {
			if c, ok := s.store.GetCharacter(id); ok && c.Location != "" {
				rec = location.LocationRecord{PlaceID: c.Location, Since: 0}
				hasLoc = true
			}
		}
		if hasLoc {
			pos := location.PositionAt(rec, simMS)
			if pos.Kind == "at" {
				whereNow = placeLabel(pos.PlaceID)
			} else if pos.Trip != nil {
				whereNow = "on the way to " + placeLabel(pos.Trip.To)
			}
		}
	}
	out["whereNow"] = whereNow
	return out
}

// judgeSightingNotice mirrors `location/judgment.ts:62-138` (`location-judgment` `notice` rubric + `SeededRoll`).
func (s *Server) judgeSightingNotice(observerID string, others []string, placeID, betweenID, moment string, obsPassing, talkingTogether bool, simMS int64) location.Judgment {
	// Match location/register.ts:885 seed tuple: ["notice", observer, ...present, placeId, at].
	seed := make([]any, 0, len(others)+4)
	seed = append(seed, "notice", observerID)
	for _, id := range others {
		seed = append(seed, id)
	}
	seed = append(seed, placeID, simMS)
	cfg := s.pluginLocationConfig()
	probs := location.DefaultLikelihoodProbabilities
	if len(cfg.Likelihood) > 0 {
		m := make(map[location.Likelihood]float64, len(location.DefaultLikelihoodProbabilities))
		for k, v := range location.DefaultLikelihoodProbabilities {
			m[k] = v
		}
		for k, v := range cfg.Likelihood {
			m[location.Likelihood(k)] = v
		}
		probs = m
	}
	fbWord := location.Likelihood(cfg.FallbackLikelihood["notice"])
	if fbWord == "" {
		fbWord = location.LikelihoodEven
	}
	fallbackRoll := func(note string) location.Judgment {
		return location.DecideJudgment(fbWord, probs, seed, "fallback", note)
	}
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if bURL == "" || mdl == "" || !decisionCB.Allow(time.Now()) {
		return fallbackRoll("decision unavailable")
	}
	var wm *memory.WorldModel
	var personal map[string]markdown.Page
	if mi := s.ensureFullMemoryIndex(); mi != nil {
		wm = mi.World()
		personal = mi.Personal(observerID)
	}
	fm := s.ensureFullMap()
	isPassingAt := func(id string) bool {
		if s.store == nil {
			return false
		}
		var rec location.LocationRecord
		if s.store.GetAgentJSON(id, "location", &rec) && rec.Trip != nil {
			return location.PositionAt(rec, simMS).Kind == "traveling"
		}
		return false
	}
	obsWS := s.safeWorkspaceDir(observerID)
	impressionOf := func(oid string) any {
		if obsWS != "" {
			if card, ok := characters.ReadCharacterCard(filepath.Join(obsWS, "wiki"), oid); ok && strings.TrimSpace(card.Text) != "" {
				if ex := excerptRunes(card.Text, 4000); ex != nil {
					return *ex
				}
			}
		}
		_, _, yours, hasYours := s.buildAcquaintance(wm, personal, observerID, oid)
		if hasYours {
			return yours
		}
		return nil
	}
	othersState := make([]map[string]any, 0, len(others))
	for _, oid := range others {
		them := s.readLocationPersonEvidence(wm, fm, oid, simMS, isPassingAt(oid))
		them["whatTheObserverKnowsOfThem"] = impressionOf(oid)
		othersState = append(othersState, them)
	}
	obsState := s.readLocationPersonEvidence(wm, fm, observerID, simMS, obsPassing)
	var placeObj any = placeID
	placeNameOf := func(pid string) string {
		if fm != nil {
			if pl, ok := fm.Places[pid]; ok && pl.Name != "" {
				return pl.Name
			}
		}
		return pid
	}
	if fm != nil {
		if pl, ok := fm.Places[placeID]; ok {
			desc := pl.BodyMarkdown
			if dr := []rune(desc); len(dr) > 1200 {
				desc = string(dr[:1200])
			}
			placeObj = map[string]any{
				"name":        fmt.Sprintf("%s `%s`", pl.Name, pl.ID),
				"summary":     pl.Summary,
				"description": desc,
			}
		}
	}
	momentText := moment
	switch moment {
	case "arrive":
		momentText = "the observer just came in"
	case "comes":
		momentText = "they just came in"
	case "meet":
		if betweenID != "" {
			momentText = fmt.Sprintf("they pass each other going opposite ways, on the way between %s and %s", placeNameOf(placeID), placeNameOf(betweenID))
		} else {
			momentText = "they pass each other going opposite ways"
		}
	case "cross":
		momentText = "their paths cross here"
	}
	stateObj := map[string]any{
		"simulationTime":  contextengine.FormatSimTime(simMS),
		"place":           placeObj,
		"moment":          momentText,
		"observer":        obsState,
		"others":          othersState,
		"talkingTogether": talkingTogether,
	}
	stateBytes, _ := json.Marshal(stateObj)
	rubricDoc, _ := s.skillTextLoader(observerID).LoadRubric("location-judgment")
	rubricInstr := rubricDoc.Instructions
	if rubricInstr == "" {
		rubricInstr = "Judge how likely the observer notices the other person(s) here in this moment."
	}
	if noticeDesc := rubricDoc.Questions["notice"]; noticeDesc != "" {
		rubricInstr = joinRubricInstructions(rubricInstr, noticeDesc)
	}
	criteria := map[string]string{
		"certain":   "Bound to see each other immediately.",
		"likely":    "Good chance of noticing them.",
		"even":      "Could go either way.",
		"unlikely":  "Easy to miss in passing or busy space.",
		"no chance": "No realistic chance of noticing them.",
	}
	for k, v := range rubricDoc.Likelihood {
		if _, ok := criteria[k]; ok && v != "" {
			criteria[k] = v
		}
	}
	jctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.JudgmentTimeoutMS)*time.Millisecond)
	defer cancel()
	word := location.LikelihoodUnlikely
	if ans, ju, _, handled, out := s.callDecisionQuestionsOutcomeOpts(jctx, observerID, string(stateBytes), map[string]any{
		"notice": map[string]any{
			"type":         "choice",
			"instructions": rubricInstr,
			"criteria":     criteria,
		},
	}, decisions.CallOptions{RubricVersion: rubricDoc.Version}); handled {
		var decErr error
		if !out.OK {
			errMsg := out.Reason
			if out.Why != "" {
				errMsg += " (" + out.Why + ")"
			}
			decErr = fmt.Errorf("decision call failed: %s", errMsg)
		}
		s.recordDecisionUsage(observerID, s.decisionProviderName(), mdl, ju, decErr != nil)
		if decErr != nil {
			return fallbackRoll(decErr.Error())
		}
		switch strings.ToLower(jevAnswerChoice(ans, "notice")) {
		case "certain":
			word = location.LikelihoodCertain
		case "likely":
			word = location.LikelihoodLikely
		case "even":
			word = location.LikelihoodEven
		case "unlikely":
			word = location.LikelihoodUnlikely
		case "no chance":
			word = location.LikelihoodNoChance
		default:
			return fallbackRoll("unusable answer")
		}
	} else if s.llm != nil && bURL != "" && mdl != "" {
		raw, err := s.llm.ChatCompletion(jctx, bURL, key, mdl, []providers.ChatMessage{
			{Role: "system", Content: rubricInstr + "\n\nReply ONLY with one label: certain, likely, even, unlikely, or no chance."},
			{Role: "user", Content: string(stateBytes)},
		}, 24)
		if err != nil {
			if !isDecisionTimeoutErr(err) {
				decisionCB.Trip(time.Now(), 0)
			}
			return fallbackRoll(err.Error())
		}
		decisionCB.Success()
		low := strings.ToLower(strings.Trim(strings.TrimSpace(raw), ".!\"'`"))
		switch low {
		case "no chance":
			word = location.LikelihoodNoChance
		case "unlikely":
			word = location.LikelihoodUnlikely
		case "certain":
			word = location.LikelihoodCertain
		case "even":
			word = location.LikelihoodEven
		case "likely":
			word = location.LikelihoodLikely
		default:
			return fallbackRoll("unusable answer")
		}
	} else {
		return fallbackRoll("no decision runtime")
	}
	return location.DecideJudgment(word, probs, seed, "model", "")
}

// evaluatePerceptionDecision bridges `PerceptionEngine.Classify` / `DrainState` to our rubric v30 decision gate.
func (s *Server) evaluatePerceptionDecision(ctx context.Context, req perception.DecisionRequest) perception.DecisionResult {
	hasRoute := s.hasDecisionRoute()
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if !hasRoute && (bURL == "" || mdl == "") {
		return perception.DecisionResult{OK: false, Reason: "decision model off or unavailable"}
	}
	if !decisionCB.Allow(time.Now()) {
		return perception.DecisionResult{OK: false, Reason: "decision circuit breaker open"}
	}
	var curTask taskman.ActiveTask
	hasTask := s.store != nil && s.store.GetAgentJSON(req.AgentID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(s.currentSimMS())
	chatID := ""
	if len(req.Incoming) > 0 {
		if _, after, ok := strings.Cut(req.Incoming[0].SessionKey, ":chat:"); ok {
			chatID = after
		}
	}
	var csPtr *messaging.CurrentSpeech
	if req.CurrentSpeech != nil {
		csPtr = &messaging.CurrentSpeech{
			SessionKey: req.CurrentSpeech.SessionKey,
			Medium:     req.CurrentSpeech.Medium,
			State:      req.CurrentSpeech.State,
			Said:       req.CurrentSpeech.Said,
			Unsaid:     req.CurrentSpeech.Unsaid,
		}
	}
	qr := req.QueuedReview
	payload, counts, hasQuietIn := s.buildFullDecisionContextForBundle(req.AgentID, chatID, req.Incoming, s.currentSimMS(), hasTask, curTask, false, csPtr, &qr)
	if payload == nil {
		return perception.DecisionResult{OK: false, Reason: "decision context exceeded budget"}
	}
	quietInConv := ""
	if hasQuietIn && req.BrainStatus == "idle" {
		if qm, ok := payload["quietIn"].(map[string]any); ok {
			if c, ok := qm["conversation"].(string); ok {
				quietInConv = c
			}
		}
	}
	asleep := req.ActiveTask != nil && req.ActiveTask.Type == string(taskman.CatSleeping)
	dctx, cancel := context.WithTimeout(ctx, time.Duration(s.pluginPerceptionConfig().DecisionTimeoutMS)*time.Millisecond)
	defer cancel()

	habit := perception.HabitOrdinary
	weights := perception.DefaultReplyWeights()
	again := perception.DefaultAgainConfig()
	pr := s.loadPerceptionRubric(req.AgentID)
	if pr != nil {
		habit, weights, again = pr.Habit, pr.Weights, pr.Again
	}
	counts.Asleep = asleep

	// Build rubric-driven questions matching kazusa-ref decision-context.ts:600-636,705-744 & perception.ts:2196-2254.
	isSilence := false
	isPhone := false
	isGroup := false
	if len(req.Incoming) > 0 {
		firstSK := req.Incoming[0].SessionKey
		if req.BrainStatus == "idle" && req.CurrentSpeech == nil && (strings.Contains(firstSK, ":chat:direct:") || strings.Contains(firstSK, ":chat:group:")) {
			isPhone = true
			for _, it := range req.Incoming {
				if it.SessionKey != firstSK || it.Deadline != nil || it.Idle {
					isPhone = false
					break
				}
			}
		}
		if strings.Contains(firstSK, ":chat:group:") {
			isGroup = true
		}
	}
	for _, it := range req.Incoming {
		if it.Silence != nil {
			isSilence = true
		}
		if it.ByPlayer {
			counts.Player = true
		}
	}
	evalQuestions := make(map[string]any)
	rubricInstr := ""
	var anchors []float64
	replyMode := false
	buildChoiceQ := func(src perception.RubricQuestion, fallbackDesc string, fallbackCrit map[string]string, withRubric bool) map[string]any {
		desc := strings.TrimSpace(src.Description)
		if desc == "" {
			desc = fallbackDesc
		}
		crit := src.Criteria
		if len(crit) == 0 {
			crit = fallbackCrit
		}
		instr := desc
		if withRubric {
			instr = joinRubricInstructions(rubricInstr, desc)
		}
		return map[string]any{"type": "choice", "instructions": instr, "criteria": crit}
	}
	if pr != nil {
		rubricInstr = pr.Instructions
	}
	switch {
	case req.Question == "attention_allocation" || req.BrainStatus == "busy_thinking":
		var q perception.RubricQuestion
		if pr != nil {
			q = pr.Questions["attention_allocation"]
		}
		evalQuestions["attention_allocation"] = buildChoiceQ(
			q,
			"Decide how to handle this stimulus arriving while the character is busy thinking or speaking.",
			map[string]string{
				"IGNORE":     "Not meant for them or needs no response.",
				"STEER":      "Urgent, directly contradicts or invalidates what they are about to say, or says it first.",
				"QUEUE_NEXT": "Finish the current thought or message first, then handle this next.",
				"DEFER":      "Can wait until the current activity ends.",
			},
			true,
		)
	case isPhone && !isSilence:
		replyMode = true
		getRQ := func(k string) perception.RubricQuestion {
			if pr != nil {
				if q, ok := pr.ReplyQuestions[k]; ok {
					return q
				}
			}
			return perception.RubricQuestion{}
		}
		needQ := getRQ("need")
		if isGroup && pr != nil {
			if gq, ok := pr.GroupQuestions["need"]; ok {
				needQ = gq
			}
		}
		evalQuestions["need"] = buildChoiceQ(needQ, "How much does the new text need from them?", map[string]string{"NOTHING": "Closing, ack, goodbye, sticker, or repeat needing no reply.", "TALK": "Casual remark, joke, or chatter.", "ASK": "Open question, request, or invitation.", "STUCK": "Urgent/emergency where they cannot go on without this character."}, false)
		evalQuestions["pull"] = buildChoiceQ(getRQ("pull"), "Who is the sender to this person?", map[string]string{"NONE": "Stranger or someone avoided.", "SOME": "Acquaintance, classmate, or colleague.", "FRIEND": "Friend, teammate, or enjoyed rival.", "COMPELS": "Someone they drop things for."}, false)
		evalQuestions["free"] = buildChoiceQ(getRQ("free"), "Could they use a phone right now?", map[string]string{"NO": "Busy hands, lesson, job, or asleep.", "PEEK": "Quiet desk work or slow shift, can sneak a look.", "YES": "Free right now."}, false)
		evalQuestions["spark"] = buildChoiceQ(getRQ("spark"), "Does the new text touch something this person cares about?", map[string]string{"NO": "Nothing special to them.", "SOME": "A running joke, hobby, food, or liked topic.", "STRONG": "One of their great loves, fears, hopes, or sore spots."}, false)
		if isGroup {
			var dutyQ perception.RubricQuestion
			if pr != nil {
				dutyQ = pr.GroupQuestions["duty"]
			}
			evalQuestions["duty"] = buildChoiceQ(dutyQ, "Are they on the job this group chat is part of right now?", map[string]string{"NO": "Not on duty for this group.", "YES": "Staffing, working a shift, or on duty for this group."}, false)
		}
	case isPhone && isSilence:
		replyMode = true
		getRQ := func(k string) perception.RubricQuestion {
			if pr != nil {
				if q, ok := pr.ReplyQuestions[k]; ok {
					return q
				}
			}
			return perception.RubricQuestion{}
		}
		evalQuestions["left"] = buildChoiceQ(getRQ("left"), "How was the conversation left when it went quiet?", map[string]string{"NOTHING": "Closed, no reply expected.", "TALK": "Casual open chatter.", "ASK": "Question or invitation waiting on an answer.", "STUCK": "Urgent problem needing this character."}, false)
		evalQuestions["pull"] = buildChoiceQ(getRQ("pull"), "Who is the sender to this person?", map[string]string{"NONE": "Stranger or someone avoided.", "SOME": "Acquaintance, classmate, or colleague.", "FRIEND": "Friend, teammate, or enjoyed rival.", "COMPELS": "Someone they drop things for."}, false)
		evalQuestions["free"] = buildChoiceQ(getRQ("free"), "Could they use a phone right now?", map[string]string{"NO": "Busy hands, lesson, job, or asleep.", "PEEK": "Quiet desk work or slow shift, can sneak a look.", "YES": "Free right now."}, false)
	default:
		qKey := req.Question
		if qKey == "" {
			qKey = "wake_decision"
		}
		var q perception.RubricQuestion
		if pr != nil {
			q = pr.Questions[qKey]
		}
		evalQuestions[qKey] = buildChoiceQ(
			q,
			"Decide whether the character should ignore, defer, or wake to respond right now.",
			map[string]string{
				"IGNORE": "Not worth reacting to.",
				"DEFER":  "Wait until the current activity ends.",
				"WAKE":   "Respond right now.",
			},
			true,
		)
		if pr != nil && len(pr.LatencyAnchors) > 0 && qKey == "wake_decision" && !req.QueuedReview && req.BrainStatus == "idle" {
			scoreCrit := make([]map[string]any, 0, len(pr.LatencyAnchors))
			for _, a := range pr.LatencyAnchors {
				anchors = append(anchors, a.Minutes)
				scoreCrit = append(scoreCrit, map[string]any{"minutes": a.Minutes, "description": a.Description})
			}
			latDesc := strings.TrimSpace(pr.LatencyDescription)
			if latDesc == "" {
				latDesc = "How soon would they respond?"
			}
			evalQuestions["response_latency"] = map[string]any{
				"type":         "score",
				"instructions": joinRubricInstructions(rubricInstr, latDesc),
				"criteria":     scoreCrit,
			}
		}
		if hasQuietIn && qKey == "wake_decision" && req.CurrentSpeech == nil && req.BrainStatus == "idle" && pr != nil {
			if sfQ, ok := pr.Questions["still_following"]; ok && len(sfQ.Criteria) > 0 {
				evalQuestions["still_following"] = buildChoiceQ(sfQ, "", nil, true)
			}
		}
	}
	var replyFacts *perception.ReplyFacts
	if replyMode {
		about := "text"
		if isSilence {
			about = "silence"
		}
		replyFacts = &perception.ReplyFacts{
			About:   about,
			Habit:   habit,
			Weights: weights,
			Again:   again,
			Counts:  counts,
		}
	}
	if isSilence {
		for _, it := range req.Incoming {
			if it.Silence != nil {
				mins := (s.currentSimMS() - it.Silence.Since) / 60_000
				if mins < 0 {
					mins = 0
				}
				payload["silence"] = map[string]any{"looks": it.Silence.Looks, "minutesSilent": mins}
				break
			}
		}
	}
	payload["brainStatus"] = req.BrainStatus
	pb, _ := json.Marshal(payload)

	if ansMap, ju, route, handled, out := s.callDecisionQuestionsOutcome(dctx, req.AgentID, string(pb), evalQuestions); handled {
		prov := route.Provider
		if prov == "" {
			prov = s.decisionProviderName()
		}
		usedMdl := route.Model
		if usedMdl == "" {
			usedMdl = mdl
		}
		s.recordDecisionUsage(req.AgentID, prov, usedMdl, ju, !out.OK)
		if !out.OK {
			noteDecisionOutcome(req.AgentID, prov, out)
			return perception.DecisionResult{OK: false, Reason: out.Reason}
		}
		decisionFailures.Note(req.AgentID, nil)
		ans := make(map[string]perception.DecisionAnswer, len(ansMap))
		for k := range ansMap {
			if c := jevAnswerChoice(ansMap, k); c != "" {
				ans[k] = perception.DecisionAnswer{Type: "choice", Choice: c}
			} else if rawA, ok := ansMap[k].(map[string]any); ok {
				if sc, sok := rawA["score"].(float64); sok {
					ans[k] = perception.DecisionAnswer{Type: "score", Score: sc}
				}
			}
		}
		return perception.DecisionResult{
			OK:             true,
			Answers:        ans,
			Reply:          replyFacts,
			QuietIn:        quietInConv,
			LatencyAnchors: anchors,
		}
	}

	if s.llm == nil || bURL == "" || mdl == "" {
		return perception.DecisionResult{OK: false, Reason: "decision fallback llm unavailable"}
	}
	var sysBuf strings.Builder
	if rubricInstr != "" && !replyMode {
		sysBuf.WriteString(rubricInstr)
		sysBuf.WriteString("\n\n")
	}
	qb, _ := json.Marshal(evalQuestions)
	fmt.Fprintf(&sysBuf,
		"Evaluate these questions for %s (question=%s, asleep=%v, brain=%s). Reply ONLY with a flat JSON object mapping each question key to its chosen value.\nQuestions: %s",
		s.actorName(req.AgentID), req.Question, asleep, req.BrainStatus, string(qb),
	)
	snap := decisionCB.Snapshot()
	raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
		{Role: "system", Content: sysBuf.String()},
		{Role: "user", Content: string(pb)},
	}, 220)
	if err != nil {
		reason := "unreachable"
		if isDecisionTimeoutErr(err) {
			reason = "timeout"
		} else {
			decisionCB.TripIf(snap, time.Now(), 0)
		}
		if decisionCB.IsCurrent(snap) {
			decisionFailures.Note(req.AgentID, &decisions.RunFailure{Error: err.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: s.decisionProviderName()})
		}
		return perception.DecisionResult{OK: false, Reason: err.Error()}
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(stripCodeFences(raw)), &parsed); err != nil {
		decisionCB.TripIf(snap, time.Now(), 0)
		if decisionCB.IsCurrent(snap) {
			decisionFailures.Note(req.AgentID, &decisions.RunFailure{Error: err.Error(), At: time.Now().UnixMilli(), Reason: "bad_answer", Provider: s.decisionProviderName()})
		}
		return perception.DecisionResult{OK: false, Reason: "invalid json"}
	}
	decisionCB.SuccessIf(snap)
	if decisionCB.IsCurrent(snap) {
		decisionFailures.Note(req.AgentID, nil)
	}
	ans := make(map[string]perception.DecisionAnswer, len(parsed))
	for k, v := range parsed {
		switch tv := v.(type) {
		case string:
			ans[k] = perception.DecisionAnswer{Type: "choice", Choice: strings.ToUpper(strings.TrimSpace(tv))}
		case float64:
			ans[k] = perception.DecisionAnswer{Type: "score", Score: tv}
		}
	}
	return perception.DecisionResult{
		OK:             true,
		Answers:        ans,
		Reply:          replyFacts,
		QuietIn:        quietInConv,
		LatencyAnchors: anchors,
	}
}

// judgeSpeechWithRubric mirrors `judgeSpeech` in kazusa-ref `perception/perception.ts:2425-2495`,
// assembling full context & rubric criteria and preferring the dedicated decision API.
func (s *Server) judgeSpeechWithRubric(charID, chatID, senderID, senderName, text string, simMS int64, fallbackURL, fallbackKey, fallbackMdl string) perception.FloorJudgment {
	if s.perception == nil {
		return perception.FloorNext
	}
	hasRoute := s.hasDecisionRoute()
	dbURL, dKey, dMdl := s.loadDecisionLLMConfig()
	if !hasRoute && (dbURL == "" || dMdl == "") {
		return perception.FloorNext
	}
	var curTask taskman.ActiveTask
	hasTask := s.store != nil && s.store.GetAgentJSON(charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(simMS)
	var csPtr *messaging.CurrentSpeech
	if s.msgSvc != nil {
		if cur, ok := s.msgSvc.CurrentSpeech(charID); ok && cur != nil {
			csPtr = cur
		}
	}
	sk := s.canonicalSendSessionKey(charID, chatID)
	bundle := []perception.PendingItem{{
		SessionKey: sk,
		Sender:     senderID,
		SenderName: senderName,
		Text:       text,
		Timestamp:  simMS,
	}}
	payload, _, _ := s.buildFullDecisionContextForBundle(charID, chatID, bundle, simMS, hasTask, curTask, true, csPtr, nil)
	if payload == nil {
		return perception.FloorNext
	}
	payload["brainStatus"] = "busy_thinking"
	pb, _ := json.Marshal(payload)

	var rubricInstr string
	var floorQ perception.RubricQuestion
	if pr := s.loadPerceptionRubric(charID); pr != nil {
		rubricInstr = pr.Instructions
		floorQ = pr.Questions["floor"]
	}
	desc := strings.TrimSpace(floorQ.Description)
	if desc == "" {
		desc = "You are about to speak while someone else has the floor. Should you cut in now, take the next pause, or wait?"
	}
	crit := floorQ.Criteria
	if len(crit) == 0 {
		crit = map[string]string{
			"CUT_IN": "Speak over them right now because it is urgent or directly contradicts them.",
			"NEXT":   "Take the floor at the very next pause.",
			"WAIT":   "Let them finish and wait until the conversation opens back up.",
		}
	}
	timeoutMS := s.pluginPerceptionConfig().DecisionTimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 30_000
	}
	jctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	if ans, ju, route, handled, out := s.callDecisionQuestionsOutcome(jctx, charID, string(pb), map[string]any{
		"floor": map[string]any{
			"type":         "choice",
			"instructions": joinRubricInstructions(rubricInstr, desc),
			"criteria":     crit,
		},
	}); handled {
		prov := route.Provider
		if prov == "" {
			prov = s.decisionProviderName()
		}
		usedMdl := route.Model
		if usedMdl == "" {
			usedMdl = dMdl
		}
		s.recordDecisionUsage(charID, prov, usedMdl, ju, !out.OK)
		if !out.OK {
			return perception.FloorNext
		}
		switch jevAnswerChoice(ans, "floor") {
		case "CUT_IN":
			return perception.FloorCutIn
		case "WAIT":
			return perception.FloorWait
		default:
			return perception.FloorNext
		}
	}
	return s.perception.JudgeSpeechWithRubric(jctx, s.llm, dbURL, dKey, dMdl, rubricInstr, perception.RubricQuestion{
		Description: desc,
		Criteria:    crit,
	}, string(pb))
}
