package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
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
			} else if strings.HasPrefix(item.ID, "sight:") {
				parts := strings.Split(item.ID, ":")
				if len(parts) < 3 {
					return "", false
				}
				kind, subjID = "cross", parts[2]
			} else {
				return item.Text, true
			}
			if s.stage != nil && (!s.stage.IsOnstage(agentID) || !s.stage.IsOnstage(subjID)) {
				return "", false
			}
			at := item.Timestamp
			if at <= 0 {
				at = s.currentSimMS()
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
			if kind == "meet" && betweenID != "" {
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
			judgment := s.judgeSightingNotice(agentID, present, obsPlace, kind, inGroupHuddle, at)
			if !judgment.Happens {
				return "", false
			}
			if !obsPassing && !subjPassing {
				seen := make(map[string]bool, len(obsLoc.Noticed))
				for _, nid := range obsLoc.Noticed {
					seen[nid] = true
				}
				for _, pid := range present {
					if !seen[pid] {
						seen[pid] = true
						obsLoc.Noticed = append(obsLoc.Noticed, pid)
					}
				}
				_ = s.store.SetAgentJSON(agentID, "location", obsLoc)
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
			// Release ps.Active, ps.CurrentRunID, and BrainSlot instead of leaking them.
			p.Ended(d.AgentID, d.ID, false)
			return nil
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

// judgeSightingNotice mirrors `location/judgment.ts:62-138` (`location-judgment` `notice` rubric + `SeededRoll`).
func (s *Server) judgeSightingNotice(observerID string, others []string, placeID, moment string, talkingTogether bool, simMS int64) location.Judgment {
	seed := []any{observerID, placeID, moment, strings.Join(others, ","), simMS / 60_000}
	cfg := s.pluginLocationConfig()
	fbWord := location.Likelihood(cfg.FallbackLikelihood["notice"])
	if fbWord == "" {
		fbWord = location.LikelihoodUnlikely
	}
	fallbackRoll := func(note string) location.Judgment {
		return location.DecideJudgment(fbWord, location.DefaultLikelihoodProbabilities, seed, "fallback", note)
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
	othersState := make([]map[string]any, 0, len(others))
	for _, oid := range others {
		_, them, yours, hasYours := s.buildAcquaintance(wm, personal, observerID, oid)
		if hasYours {
			them["whatTheObserverKnowsOfThem"] = yours
		}
		othersState = append(othersState, them)
	}
	obsBrief, _, _, _ := s.buildAcquaintance(wm, personal, observerID, observerID)
	stateObj := map[string]any{
		"simulationTime":  contextengine.FormatSimTime(simMS),
		"place":           placeID,
		"moment":          moment,
		"observer":        obsBrief,
		"others":          othersState,
		"talkingTogether": talkingTogether,
	}
	stateBytes, _ := json.Marshal(stateObj)
	rubric := s.skillTextLoader(observerID).RubricInstructions("location-judgment")
	if rubric == "" {
		rubric = "Judge how likely the observer notices the other person(s) here in this moment."
	}
	jctx, cancel := context.WithTimeout(context.Background(), time.Duration(cfg.JudgmentTimeoutMS)*time.Millisecond)
	defer cancel()
	word := location.LikelihoodUnlikely
	if ans, ju, handled, err := s.callDecisionQuestions(jctx, observerID, string(stateBytes), map[string]any{
		"notice": map[string]any{
			"type":         "choice",
			"instructions": rubric,
			"criteria": map[string]string{
				"certain":   "Bound to see each other immediately.",
				"likely":    "Good chance of noticing them.",
				"even":      "Could go either way.",
				"unlikely":  "Easy to miss in passing or busy space.",
				"no chance": "No realistic chance of noticing them.",
			},
		},
	}); handled {
		s.recordDecisionUsage(observerID, s.decisionProviderName(), mdl, ju, err != nil)
		if err != nil {
			return fallbackRoll(err.Error())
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
		case "no chance", "no_chance":
			word = location.LikelihoodNoChance
		default:
			return fallbackRoll("unusable answer")
		}
	} else if s.llm != nil && bURL != "" && mdl != "" {
		raw, err := s.llm.ChatCompletion(jctx, bURL, key, mdl, []providers.ChatMessage{
			{Role: "system", Content: rubric + "\n\nReply ONLY with one label: certain, likely, even, unlikely, or no chance."},
			{Role: "user", Content: string(stateBytes)},
		}, 24)
		if err != nil {
			return fallbackRoll(err.Error())
		}
		low := strings.ToLower(strings.TrimSpace(raw))
		switch {
		case strings.Contains(low, "no chance"):
			word = location.LikelihoodNoChance
		case strings.Contains(low, "unlikely"):
			word = location.LikelihoodUnlikely
		case strings.Contains(low, "certain"):
			word = location.LikelihoodCertain
		case strings.Contains(low, "even"):
			word = location.LikelihoodEven
		case strings.Contains(low, "likely"):
			word = location.LikelihoodLikely
		default:
			return fallbackRoll("unusable answer")
		}
	} else {
		return fallbackRoll("no decision runtime")
	}
	return location.DecideJudgment(word, location.DefaultLikelihoodProbabilities, seed, "model", "")
}

// evaluatePerceptionDecision bridges `PerceptionEngine.Classify` / `DrainState` to our rubric v30 decision gate.
func (s *Server) evaluatePerceptionDecision(ctx context.Context, req perception.DecisionRequest) perception.DecisionResult {
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if s.llm == nil || bURL == "" || mdl == "" {
		return perception.DecisionResult{OK: false, Reason: "decision model off or unavailable"}
	}
	var curTask taskman.ActiveTask
	hasTask := s.store != nil && s.store.GetAgentJSON(req.AgentID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(s.currentSimMS())
	firstSender, firstName, firstText := "", "", ""
	chatID := ""
	if len(req.Incoming) > 0 {
		firstSender = req.Incoming[0].Sender
		firstName = req.Incoming[0].SenderName
		firstText = req.Incoming[0].Text
		if _, after, ok := strings.Cut(req.Incoming[0].SessionKey, ":chat:"); ok {
			chatID = after
		}
	}
	payload, counts, _ := s.buildFullDecisionContext(req.AgentID, chatID, firstSender, firstName, firstText, s.currentSimMS(), hasTask, curTask)
	pb, _ := json.Marshal(payload)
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

	// Prefer dedicated decision API route (`decisions.Call`) before chat-LLM JSON fallback.
	evalQuestions := map[string]any{
		"need":  map[string]any{"type": "choice", "instructions": "How much does the new text need from them?", "criteria": map[string]string{"NOTHING": "Closing/ack/repeat.", "TALK": "Casual remark.", "ASK": "Question/request.", "STUCK": "Urgent."}},
		"pull":  map[string]any{"type": "choice", "instructions": "Who is the sender?", "criteria": map[string]string{"NONE": "Stranger.", "SOME": "Acquaintance.", "FRIEND": "Friend.", "COMPELS": "Someone they drop things for."}},
		"free":  map[string]any{"type": "choice", "instructions": "Could they use a phone?", "criteria": map[string]string{"NO": "Busy/asleep.", "PEEK": "Can sneak a look.", "YES": "Free."}},
		"spark": map[string]any{"type": "choice", "instructions": "Does it touch something they care about?", "criteria": map[string]string{"NO": "Nothing special.", "SOME": "Liked topic.", "STRONG": "Great love/fear/sore spot."}},
	}
	if ansMap, ju, handled, jerr := s.callDecisionQuestions(dctx, req.AgentID, string(pb), evalQuestions); handled {
		s.recordDecisionUsage(req.AgentID, s.decisionProviderName(), mdl, ju, jerr != nil)
		if jerr != nil {
			return perception.DecisionResult{OK: false, Reason: jerr.Error()}
		}
		ans := make(map[string]perception.DecisionAnswer, len(ansMap))
		for k := range ansMap {
			if c := jevAnswerChoice(ansMap, k); c != "" {
				ans[k] = perception.DecisionAnswer{Type: "choice", Choice: c}
			}
		}
		return perception.DecisionResult{
			OK:      true,
			Answers: ans,
			Reply: &perception.ReplyFacts{
				Habit:   habit,
				Weights: weights,
				Again:   again,
				Counts:  counts,
			},
		}
	}

	raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
		{
			Role: "system",
			Content: fmt.Sprintf(
				"Score incoming stimuli for %s (question=%s, asleep=%v, brain=%s). Reply ONLY with JSON: "+
					`{"need":"NOTHING"|"TALK"|"ASK"|"STUCK","pull":"NONE"|"SOME"|"FRIEND"|"COMPELS","free":"NO"|"PEEK"|"YES","spark":"NO"|"SOME"|"STRONG","duty":"NO"|"YES","action":"STEER"|"QUEUE_NEXT"|"DEFER"|"IGNORE"}`,
				s.actorName(req.AgentID), req.Question, asleep, req.BrainStatus,
			),
		},
		{Role: "user", Content: string(pb)},
	}, 160)
	if err != nil {
		return perception.DecisionResult{OK: false, Reason: err.Error()}
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(stripCodeFences(raw)), &parsed); err != nil {
		return perception.DecisionResult{OK: false, Reason: "invalid json"}
	}
	ans := make(map[string]perception.DecisionAnswer, len(parsed))
	for k, v := range parsed {
		ans[k] = perception.DecisionAnswer{Type: "choice", Choice: strings.ToUpper(strings.TrimSpace(v))}
	}
	return perception.DecisionResult{
		OK:      true,
		Answers: ans,
		Reply: &perception.ReplyFacts{
			Habit:   habit,
			Weights: weights,
			Again:   again,
			Counts:  counts,
		},
	}
}
