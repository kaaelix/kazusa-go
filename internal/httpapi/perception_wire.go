package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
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
		p.AttachConversations(msgConvAdapter{svc: s.msgSvc})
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
	})
	p.SetDeliver(func(d perception.Delivery) error {
		bURL, key, mdl := s.loadLLMConfig("")
		if s.llm == nil || bURL == "" || mdl == "" {
			return fmt.Errorf("llm unavailable")
		}
		if s.turnQ != nil && s.turnQ.isTurnActive(d.AgentID) {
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

// evaluatePerceptionDecision bridges `PerceptionEngine.Classify` / `DrainState` to our rubric v30 LLM scorer.
func (s *Server) evaluatePerceptionDecision(ctx context.Context, req perception.DecisionRequest) perception.DecisionResult {
	bURL, key, mdl := s.loadLLMConfig("")
	if s.llm == nil || bURL == "" || mdl == "" {
		return perception.DecisionResult{OK: false, Reason: "decision model unavailable"}
	}
	var lines []string
	for _, it := range req.Incoming {
		lines = append(lines, fmt.Sprintf("[%s] %s", it.SenderName, it.Text))
	}
	asleep := req.ActiveTask != nil && req.ActiveTask.Type == string(taskman.CatSleeping)
	dctx, cancel := context.WithTimeout(ctx, time.Duration(perception.DefaultConfig().DecisionTimeoutMS)*time.Millisecond)
	defer cancel()
	raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
		{
			Role: "system",
			Content: fmt.Sprintf(
				"Score incoming stimuli for %s (question=%s, asleep=%v, brain=%s). Reply ONLY with JSON: "+
					`{"need":"NOTHING"|"TALK"|"ASK"|"STUCK","pull":"NONE"|"SOME"|"FRIEND"|"COMPELS","free":"NO"|"PEEK"|"YES","spark":"NO"|"SOME"|"STRONG","duty":"NO"|"YES","action":"STEER"|"QUEUE_NEXT"|"DEFER"|"IGNORE"}`,
				s.actorName(req.AgentID), req.Question, asleep, req.BrainStatus,
			),
		},
		{Role: "user", Content: strings.Join(lines, "\n")},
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
			Habit:   perception.HabitOrdinary,
			Weights: perception.DefaultReplyWeights(),
			Again:   perception.DefaultAgainConfig(),
			Counts:  perception.ReplyCounts{Asleep: asleep},
		},
	}
}
