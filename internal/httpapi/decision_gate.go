package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

type GateVerdict struct {
	Choice       string // "RESPOND" | "DEFER" | "IGNORE" | "STEER" | "QUEUE_NEXT"
	DeferMinutes int
	LatencyScore float64
	DelayMS      int64
	Rests        bool
	ClosesMS     int64
	ClosesHolds  int
	Owed         bool
	TunedOut     bool
	Asleep       bool
	Scores       map[string]string
	Reason       string
}

var jevLatencyAnchors = []float64{0, 1, 5, 20, 60}

var decisionCB = &decisions.CircuitBreaker{}
var decisionFailures = decisions.NewFailureTracker()

func (s *Server) decisionFailureOf(id string) *characters.CharacterFailureInfo {
	if f, ok := decisionFailures.Of(id); ok {
		return &characters.CharacterFailureInfo{
			Error:    f.Error,
			At:       f.At,
			Reason:   f.Reason,
			Provider: f.Provider,
		}
	}
	return nil
}

// loadDecisionLLMConfig resolves the configured decision model (`model_selection.decision`)
// falling back to default LLM config when unset or off (`decisions/jev.ts`).
func (s *Server) loadDecisionLLMConfig() (baseURL, apiKey, model string) {
	if s.store != nil {
		sel := s.readModelSelection()
		if ref := strings.TrimSpace(sel.Decision); ref != "" && ref != "off" {
			if prov, after, ok := strings.Cut(ref, "/"); ok && prov != "" && after != "" {
				pbURL, pKey, _ := s.loadLLMConfig(prov)
				if pbURL != "" {
					return pbURL, pKey, after
				}
			}
		}
	}
	return s.loadLLMConfig("")
}

// resolveJevDecisionEndpoint returns (endpointURL, apiKey, model, ok) when the selected
// decision model targets a TypeSafe System One `/systemone` endpoint (`decisions/jev.ts:63-97`).
func (s *Server) resolveJevDecisionEndpoint() (endpointURL, apiKey, model string, isJev bool) {
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if bURL == "" || mdl == "" {
		return "", "", "", false
	}
	trimmed := strings.TrimRight(strings.TrimSpace(bURL), "/")
	lowURL := strings.ToLower(trimmed)
	lowMdl := strings.ToLower(strings.TrimSpace(mdl))
	if strings.HasSuffix(lowURL, "/systemone") {
		return trimmed, key, mdl, true
	}
	if strings.Contains(lowMdl, "jev") {
		return trimmed + "/systemone", key, mdl, true
	}
	return trimmed, key, mdl, false
}

var jevHTTPClient = &http.Client{Timeout: 90 * time.Second}

type jevUsageMeta struct {
	InputTokens  int
	OutputTokens int
	Cost         float64
	HasCost      bool
}

func parseJevUsage(parsed map[string]any) jevUsageMeta {
	var u jevUsageMeta
	raw, ok := parsed["usage"].(map[string]any)
	if !ok || raw == nil {
		return u
	}
	if v, ok := raw["input_tokens"].(float64); ok {
		u.InputTokens = int(v)
	} else if v, ok := raw["prompt_tokens"].(float64); ok {
		u.InputTokens = int(v)
	}
	if v, ok := raw["output_tokens"].(float64); ok {
		u.OutputTokens = int(v)
	} else if v, ok := raw["completion_tokens"].(float64); ok {
		u.OutputTokens = int(v)
	}
	// Match `billed()` in kazusa-ref `decisions/jev.ts:199-205`.
	if cd, ok := raw["cost_details"].(map[string]any); ok {
		if up, ok := cd["upstream_inference_cost"].(float64); ok {
			u.Cost = up
			if c, ok := raw["cost"].(float64); ok {
				u.Cost += c
			}
			u.HasCost = true
			return u
		}
	}
	if c, ok := raw["cost"].(float64); ok {
		u.Cost = c
		u.HasCost = true
	}
	return u
}

func (s *Server) recordDecisionUsage(agentID, provider, model string, u jevUsageMeta, failed bool) {
	if s.store == nil {
		return
	}
	b := store.UsageBucket{
		Date:         time.Now().UTC().Format("2006-01-02"),
		AgentID:      agentID,
		Provider:     provider,
		Model:        model,
		Kind:         "decision",
		Calls:        1,
		InputTokens:  u.InputTokens,
		OutputTokens: u.OutputTokens,
		Cost:         u.Cost,
	}
	if !u.HasCost {
		b.Unpriced = 1
	}
	if failed {
		b.Errors = 1
	}
	_ = s.store.RecordUsageBucket(b)
}

func callJevEvaluate(ctx context.Context, endpointURL, apiKey, model, stateText string, questions map[string]any) (map[string]any, jevUsageMeta, error) {
	// Standard multi-question TypeSafe SystemOne `/v1/systemone` format (`decisions/formats.ts:109-125`).
	bodyMap := map[string]any{
		"model":     model,
		"state":     stateText,
		"questions": questions,
	}
	rawBody, err := json.Marshal(bodyMap)
	if err != nil {
		return nil, jevUsageMeta{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpointURL, bytes.NewReader(rawBody))
	if err != nil {
		return nil, jevUsageMeta{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := jevHTTPClient.Do(req)
	if err != nil {
		return nil, jevUsageMeta{}, err
	}
	defer resp.Body.Close()
	raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if rerr != nil {
		return nil, jevUsageMeta{}, rerr
	}
	if resp.StatusCode >= 400 {
		return nil, jevUsageMeta{}, fmt.Errorf("provider HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, jevUsageMeta{}, fmt.Errorf("decode systemone response: %w", err)
	}
	u := parseJevUsage(parsed)
	if ans, ok := parsed["answers"].(map[string]any); ok {
		return ans, u, nil
	}
	if res, ok := parsed["result"].(map[string]any); ok {
		if ans, ok := res["answers"].(map[string]any); ok {
			return ans, u, nil
		}
	}
	return parsed, u, nil
}

func jevAnswerChoice(answers map[string]any, key string) string {
	v, ok := answers[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.ToUpper(strings.TrimSpace(s))
	}
	if m, ok := v.(map[string]any); ok {
		if c, ok := m["choice"].(string); ok {
			return strings.ToUpper(strings.TrimSpace(c))
		}
		if val, ok := m["value"].(string); ok {
			return strings.ToUpper(strings.TrimSpace(val))
		}
	}
	return ""
}

func jevAnswerBool(answers map[string]any, key string) bool {
	v, ok := answers[key]
	if !ok || v == nil {
		return false
	}
	if b, ok := v.(bool); ok {
		return b
	}
	if m, ok := v.(map[string]any); ok {
		if b, ok := m["value"].(bool); ok {
			return b
		}
		if n, ok := m["noul"].(float64); ok {
			return n >= 0.5
		}
		if c, ok := m["choice"].(string); ok {
			return strings.EqualFold(strings.TrimSpace(c), "YES") || strings.EqualFold(strings.TrimSpace(c), "TRUE")
		}
	}
	return false
}

func isDecisionTimeoutErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "deadline exceeded") || strings.Contains(low, "client.timeout") || strings.Contains(low, "timed out")
}

func (s *Server) decisionProviderName() string {
	if s.store != nil {
		sel := s.readModelSelection()
		if ref := strings.TrimSpace(sel.Decision); ref != "" && ref != "off" {
			if prov, _, ok := strings.Cut(ref, "/"); ok && prov != "" {
				return prov
			}
		}
	}
	if s.cfg.DefaultProv != "" {
		return s.cfg.DefaultProv
	}
	return "custom"
}

// decideSteer evaluates `STEER` vs `QUEUE_NEXT` when a stimulus arrives while the character
// is actively speaking/typing (`perception/SKILL.md:17` & `perception/perception.ts:2157-2160`).
func (s *Server) decideSteer(ctx context.Context, charID, chatID, senderName, text string, simMS int64, cur *messaging.CurrentSpeech, isPlayerDirect bool) GateVerdict {
	if isPlayerDirect {
		return GateVerdict{Choice: "STEER", Owed: true, Reason: "direct player interruption"}
	}
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if s.llm == nil || bURL == "" || mdl == "" || !decisionCB.Allow(time.Now()) {
		return GateVerdict{Choice: "QUEUE_NEXT", Reason: "steer gate unavailable; finish current speech first"}
	}
	dctx, cancel := context.WithTimeout(ctx, time.Duration(perception.DefaultConfig().DecisionTimeoutMS)*time.Millisecond)
	defer cancel()
	rubric := s.skillTextLoader(charID).RubricInstructions("perception")
	var sysBuf strings.Builder
	if rubric != "" {
		sysBuf.WriteString(rubric)
		sysBuf.WriteString("\n\n")
	}
	fmt.Fprintf(&sysBuf,
		"Compare incomingBundle with currentSpeech for %s. currentSpeech.said is already delivered; currentSpeech.unsaid is planned. "+
			"Normally finish typing or speaking before taking up another line (QUEUE_NEXT). Choose STEER ONLY for an urgent pivot, a direct contradiction or cancellation, or someone already saying what was planned. "+
			"Reply ONLY with compact JSON: {\"choice\":\"QUEUE_NEXT\"|\"STEER\",\"reason\":\"...\"}.",
		s.actorName(charID),
	)
	payload := map[string]any{
		"incomingBundle": fmt.Sprintf("[%s] %s", senderName, text),
		"currentSpeech": map[string]any{
			"medium": cur.Medium,
			"state":  cur.State,
			"said":   cur.Said,
			"unsaid": cur.Unsaid,
		},
	}
	pb, _ := json.Marshal(payload)
	if jevURL, jevKey, jevMdl, isJev := s.resolveJevDecisionEndpoint(); isJev {
		ans, ju, jerr := callJevEvaluate(dctx, jevURL, jevKey, jevMdl, string(pb), map[string]any{
			"choice": map[string]any{
				"type":         "choice",
				"instructions": "Compare incomingBundle with currentSpeech. Normally finish speaking first (QUEUE_NEXT); choose STEER only for urgent pivot, contradiction, cancellation, or duplicate.",
				"criteria": map[string]string{
					"QUEUE_NEXT": "Finish current speech before taking up the new message.",
					"STEER":      "Urgent pivot, direct contradiction/cancellation, or someone already said what was planned.",
				},
			},
		})
		s.recordDecisionUsage(charID, s.decisionProviderName(), jevMdl, ju, jerr != nil)
		if jerr != nil {
			if !isDecisionTimeoutErr(jerr) {
				decisionCB.Trip(time.Now(), 0)
			}
			return GateVerdict{Choice: "QUEUE_NEXT", Reason: "steer jev call failed: " + jerr.Error()}
		}
		decisionCB.Success()
		if jevAnswerChoice(ans, "choice") == "STEER" {
			return GateVerdict{Choice: "STEER", Reason: "jev: STEER"}
		}
		return GateVerdict{Choice: "QUEUE_NEXT", Reason: "jev: QUEUE_NEXT"}
	}
	raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
		{Role: "system", Content: sysBuf.String()},
		{Role: "user", Content: string(pb)},
	}, 100)
	if err != nil {
		if !isDecisionTimeoutErr(err) {
			decisionCB.Trip(time.Now(), 0)
		}
		return GateVerdict{Choice: "QUEUE_NEXT", Reason: "steer call failed: " + err.Error()}
	}
	decisionCB.Success()
	clean := stripCodeFences(raw)
	var parsed struct {
		Choice string `json:"choice"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(clean), &parsed) == nil && strings.EqualFold(strings.TrimSpace(parsed.Choice), "STEER") {
		return GateVerdict{Choice: "STEER", Reason: parsed.Reason}
	}
	return GateVerdict{Choice: "QUEUE_NEXT", Reason: parsed.Reason}
}

// weighRubricScores deterministically converts rubric v30 question scores into a GateVerdict
// using `perception.WeighReply` (1:1 port of `kazusa-ref/src/perception/perception.ts:2199-2278`).
func weighRubricScores(scores map[string]string, counts perception.ReplyCounts, curTask *taskman.ActiveTask, nowMS int64, isGroup bool, tuneOut bool) GateVerdict {
	w := perception.DefaultReplyWeights()
	real := scores["need"] == "ASK" || scores["need"] == "STUCK"
	owed := real || (counts.Player && scores["need"] != "NOTHING")

	// Matches reply-score.ts:192-198: sleeping characters defer texts until morning/wake (never woken by texts).
	rv, ok := perception.WeighReply(scores, perception.HabitOrdinary, counts, w)
	if !ok {
		return GateVerdict{
			Choice:   "RESPOND",
			Owed:     owed,
			Asleep:   counts.Asleep,
			TunedOut: isGroup && tuneOut,
			Scores:   scores,
			Reason:   "rubric fallback",
		}
	}
	switch rv.When {
	case "rest":
		v := GateVerdict{
			Choice:   "IGNORE",
			Rests:    true,
			Owed:     owed,
			Asleep:   counts.Asleep,
			TunedOut: isGroup && tuneOut,
			Scores:   scores,
			Reason:   "rubric: REST",
		}
		// Matches perception.ts:2254-2261: nothing from a person, nothing real, and no desk they hold is shut.
		if !real && !counts.Player && !counts.Outsider && scores["duty"] != "YES" {
			v.ClosesMS = int64(w.Closed * 60_000)
			v.ClosesHolds = w.Holds
		}
		return v
	case "break":
		// Matches perception.ts:2266-2269: wait until current task ends (or wake/morning if asleep).
		if curTask != nil && curTask.ID != "" && curTask.EndAtMS > nowMS {
			mins := int(math.Ceil(float64(curTask.EndAtMS-nowMS) / 60_000.0))
			if mins < 1 {
				mins = 1
			}
			return GateVerdict{
				Choice:       "DEFER",
				DeferMinutes: mins,
				Owed:         owed,
				Asleep:       counts.Asleep,
				TunedOut:     isGroup && tuneOut,
				Scores:       scores,
				Reason:       "rubric: BREAK (wait for current activity)",
			}
		}
		return GateVerdict{
			Choice:   "RESPOND",
			Owed:     owed,
			Asleep:   counts.Asleep,
			TunedOut: isGroup && tuneOut,
			Scores:   scores,
			Reason:   "rubric: BREAK (free now)",
		}
	default: // "now" or "later"
		return GateVerdict{
			Choice:   "RESPOND",
			DelayMS:  int64(math.Round(rv.Minutes * 60_000)),
			Owed:     owed,
			Asleep:   counts.Asleep,
			TunedOut: isGroup && tuneOut,
			Scores:   scores,
			Reason:   "rubric: " + strings.ToUpper(rv.When),
		}
	}
}

// decideIncoming runs Kazusa's Jev-rubric v30 attention/decision gate using
// contextengine.AssembleDecisionContext, decisions.CircuitBreaker, perception.WeighReply,
// asleep gating, STEER/QUEUE_NEXT during active speech, LetGo/MarkLetGo, TuneOut, and decisions.sqlite.
func (s *Server) decideIncoming(ctx context.Context, charID, chatID, senderName, text string, simMS int64, isGroup bool, isPlayerDirect bool) GateVerdict {
	// If character is actively speaking/typing right now, judge STEER vs QUEUE_NEXT first.
	if s.msgSvc != nil {
		if cur, ok := s.msgSvc.CurrentSpeech(charID); ok && cur != nil {
			return s.decideSteer(ctx, charID, chatID, senderName, text, simMS, cur, isPlayerDirect)
		}
	}

	var curTask taskman.ActiveTask
	hasTask := s.store != nil && s.store.GetAgentJSON(charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(simMS)
	asleep := hasTask && curTask.Type == taskman.CatSleeping

	// Direct messages from the human player are owed & answered immediately when awake,
	// but deferred until morning/wake when the character is asleep (`reply-score.ts:192-198`).
	if isPlayerDirect {
		if asleep {
			mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
			if mins < 1 {
				mins = 5
			}
			return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Owed: true, Reason: "asleep (deferred until wake)"}
		}
		return GateVerdict{Choice: "RESPOND", Owed: true, Reason: "direct player message"}
	}

	var taskPtr *taskman.ActiveTask
	if hasTask {
		taskPtr = &curTask
	}

	bURL, key, mdl := s.loadDecisionLLMConfig()
	if s.llm == nil || bURL == "" || mdl == "" || !decisionCB.Allow(time.Now()) {
		if asleep {
			// While asleep without decision model, defer routine messages until wake rather than waking blindly.
			mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
			if mins < 1 {
				mins = 5
			}
			return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Reason: "asleep (decision gate unavailable)"}
		}
		return GateVerdict{Choice: "RESPOND", Reason: "decision gate bypassed (unavailable/circuit open)"}
	}

	var files contextengine.CharacterFiles
	if s.wikiDir != "" {
		if card, ok := characters.ReadCharacterCard(s.wikiDir, charID); ok {
			files = contextengine.ReadCharacterFiles(s.safeWorkspaceDir(charID), card.Text)
		}
	}
	brainStatus := "idle"
	if s.turnQ != nil && s.turnQ.isTurnActive(charID) {
		brainStatus = "busy"
	}
	payload, err := contextengine.AssembleDecisionContext(contextengine.DecisionContextRequest{
		AgentID:        charID,
		SimTimeMS:      simMS,
		BrainStatus:    brainStatus,
		Files:          files,
		IncomingBundle: []string{fmt.Sprintf("[%s] %s", senderName, text)},
		Config:         contextengine.DefaultDecisionBudget(),
	})
	if err != nil {
		return GateVerdict{Choice: "RESPOND", Reason: "budget fallback"}
	}
	if hasTask {
		payload["currentActivity"] = map[string]any{
			"type":        string(curTask.Type),
			"description": curTask.Description,
			"asleep":      asleep,
			"minutesLeft": math.Max(0, float64(curTask.EndAtMS-simMS)/60_000.0),
		}
	}
	pb, _ := json.Marshal(payload)

	dctx, cancel := context.WithTimeout(ctx, time.Duration(perception.DefaultConfig().DecisionTimeoutMS)*time.Millisecond)
	defer cancel()
	rubric := s.skillTextLoader(charID).RubricInstructions("perception")
	var sysBuf strings.Builder
	if rubric != "" {
		sysBuf.WriteString(rubric)
		sysBuf.WriteString("\n\n")
	}
	fmt.Fprintf(&sysBuf,
		"Score this incoming message for %s (group=%v, asleep=%v, brain=%s) using the perception rubric questions. "+
			"Reply ONLY with compact JSON: "+
			"{\"need\":\"NOTHING\"|\"TALK\"|\"ASK\"|\"STUCK\",\"pull\":\"NONE\"|\"SOME\"|\"FRIEND\"|\"COMPELS\",\"free\":\"NO\"|\"PEEK\"|\"YES\",\"spark\":\"NO\"|\"SOME\"|\"STRONG\",\"duty\":\"NO\"|\"YES\",\"tune_out\":false,\"reason\":\"...\"} "+
			"(need: NOTHING=closing/ack/goodbye/sticker/repeat, TALK=joke/remark/casual, ASK=open question/request/invite, STUCK=urgent/emergency/can't go on without them; "+
			"pull: relationship to sender; free: NO=busy hands/lesson/job/asleep, PEEK=desk work/slow shift, YES=free; spark: touches something they care about; duty: YES only if on the job for this group).",
		s.actorName(charID), isGroup, asleep, brainStatus,
	)
	scores := map[string]string{
		"need":  "TALK",
		"pull":  "FRIEND",
		"free":  "YES",
		"spark": "NO",
		"duty":  "NO",
	}
	tuneOut := false
	reasonText := ""
	if jevURL, jevKey, jevMdl, isJev := s.resolveJevDecisionEndpoint(); isJev {
		ans, ju, jerr := callJevEvaluate(dctx, jevURL, jevKey, jevMdl, string(pb), map[string]any{
			"need": map[string]any{
				"type":         "choice",
				"instructions": "Does the incoming message need a reply from this character?",
				"criteria": map[string]string{
					"NOTHING": "Closing, ack, goodbye, sticker, or repeat needing no reply.",
					"TALK":    "Casual remark, joke, or chatter.",
					"ASK":     "Open question, request, or invitation.",
					"STUCK":   "Urgent/emergency where they cannot go on without this character.",
				},
			},
			"pull": map[string]any{
				"type":         "choice",
				"instructions": "Relationship pull to the sender.",
				"criteria": map[string]string{
					"NONE":    "Stranger or no pull.",
					"SOME":    "Acquaintance or mild pull.",
					"FRIEND":  "Close friend or clubmate.",
					"COMPELS": "Someone they deeply care about or owe immediate attention.",
				},
			},
			"free": map[string]any{
				"type":         "choice",
				"instructions": "How free is the character right now?",
				"criteria": map[string]string{
					"NO":   "Busy hands, lesson, job, or asleep.",
					"PEEK": "Desk work or slow shift, can glance briefly.",
					"YES":  "Free right now.",
				},
			},
			"spark": map[string]any{
				"type":         "choice",
				"instructions": "Does this touch something the character cares strongly about?",
				"criteria": map[string]string{
					"NO":     "Routine.",
					"SOME":   "Mildly interesting.",
					"STRONG": "Directly hits their passion, goal, or worry.",
				},
			},
			"duty": map[string]any{
				"type":         "choice",
				"instructions": "Is the character on duty for this group?",
				"criteria": map[string]string{
					"NO":  "Not on duty.",
					"YES": "On duty for this group.",
				},
			},
			"tune_out": map[string]any{
				"type":         "noul",
				"instructions": "Should they tune out of this group chatter for now?",
			},
		})
		s.recordDecisionUsage(charID, s.decisionProviderName(), jevMdl, ju, jerr != nil)
		if jerr != nil {
			reason := "unreachable"
			if isDecisionTimeoutErr(jerr) {
				reason = "timeout"
			} else if strings.Contains(jerr.Error(), "provider HTTP 5") {
				reason = "server_error"
				// Pass retryAfterMS=0 so FailuresToOpen=3 applies instead of tripping on a single transient error.
				decisionCB.Trip(time.Now(), 0)
			} else {
				decisionCB.Trip(time.Now(), 0)
			}
			prov := s.decisionProviderName()
			decisionFailures.Note(charID, &decisions.RunFailure{Error: jerr.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: prov})
			if asleep {
				mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
				if mins < 1 {
					mins = 5
				}
				return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Reason: "asleep (jev decision call failed)"}
			}
			return GateVerdict{Choice: "RESPOND", Reason: "jev decision call failed: " + jerr.Error()}
		}
		decisionCB.Success()
		decisionFailures.Note(charID, nil)
		for _, k := range []string{"need", "pull", "free", "spark", "duty"} {
			if c := jevAnswerChoice(ans, k); c != "" {
				scores[k] = c
			}
		}
		tuneOut = jevAnswerBool(ans, "tune_out")
	} else {
		raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
			{Role: "system", Content: sysBuf.String()},
			{Role: "user", Content: string(pb)},
		}, 180)
		if err != nil {
			reason := "unreachable"
			if isDecisionTimeoutErr(err) {
				// Match decisions/direct.ts:148-152: slow answers do not trip the circuit breaker.
				reason = "timeout"
			} else if strings.Contains(err.Error(), "provider HTTP 5") {
				reason = "server_error"
				decisionCB.Trip(time.Now(), 0)
			} else {
				decisionCB.Trip(time.Now(), 0)
			}
			prov := s.decisionProviderName()
			decisionFailures.Note(charID, &decisions.RunFailure{Error: err.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: prov})
			if asleep {
				mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
				if mins < 1 {
					mins = 5
				}
				return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Reason: "asleep (decision call failed)"}
			}
			return GateVerdict{Choice: "RESPOND", Reason: "decision call failed: " + err.Error()}
		}
		clean := stripCodeFences(raw)
		var parsed struct {
			Need    string `json:"need"`
			Pull    string `json:"pull"`
			Free    string `json:"free"`
			Spark   string `json:"spark"`
			Duty    string `json:"duty"`
			TuneOut bool   `json:"tune_out"`
			Reason  string `json:"reason"`
		}
		uerr := json.Unmarshal([]byte(clean), &parsed)
		validNeed := map[string]bool{"NOTHING": true, "TALK": true, "ASK": true, "STUCK": true}
		validPull := map[string]bool{"NONE": true, "SOME": true, "FRIEND": true, "COMPELS": true}
		validFree := map[string]bool{"NO": true, "PEEK": true, "YES": true}
		validSpark := map[string]bool{"NO": true, "SOME": true, "STRONG": true}
		validDuty := map[string]bool{"NO": true, "YES": true}
		nNeed := strings.ToUpper(strings.TrimSpace(parsed.Need))
		nPull := strings.ToUpper(strings.TrimSpace(parsed.Pull))
		nFree := strings.ToUpper(strings.TrimSpace(parsed.Free))
		nSpark := strings.ToUpper(strings.TrimSpace(parsed.Spark))
		nDuty := strings.ToUpper(strings.TrimSpace(parsed.Duty))
		if uerr != nil || !validNeed[nNeed] || !validPull[nPull] || !validFree[nFree] || !validSpark[nSpark] || !validDuty[nDuty] {
			prov := s.decisionProviderName()
			decisionFailures.Note(charID, &decisions.RunFailure{
				Error:    fmt.Sprintf("bad decision JSON answer: %q", clean),
				At:       time.Now().UnixMilli(),
				Reason:   "bad_answer",
				Provider: prov,
			})
			if asleep {
				mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
				if mins < 1 {
					mins = 5
				}
				return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Reason: "asleep (invalid decision JSON)"}
			}
			return GateVerdict{Choice: "RESPOND", Reason: "invalid decision JSON"}
		}
		decisionCB.Success()
		decisionFailures.Note(charID, nil)
		scores["need"] = nNeed
		scores["pull"] = nPull
		scores["free"] = nFree
		scores["spark"] = nSpark
		scores["duty"] = nDuty
		tuneOut = parsed.TuneOut
		reasonText = parsed.Reason
	}

	counts := perception.ReplyCounts{
		Asleep: asleep,
		Player: isPlayerDirect,
	}
	if s.msgSvc != nil {
		// Populate real recent exchange counts (`Texts`, `Live`, `Ago`, `Group.Mine`) matching `perception/reply-score.ts`.
		const exchangeWindowMS = int64(30 * 60_000)
		hist := s.msgSvc.GetChatHistory(chatID, charID, nil, 30)
		ownInChat := 0
		var lastMsgMS int64
		for _, m := range hist.Messages {
			ts := m.Timestamp
			if ts == 0 && m.CreatedAt != nil {
				ts = *m.CreatedAt
			}
			if ts > 0 && simMS-ts <= exchangeWindowMS {
				counts.Texts++
				if m.SenderID == charID {
					ownInChat++
				}
			}
			if ts > lastMsgMS {
				lastMsgMS = ts
			}
		}
		if lastMsgMS > 0 && simMS > lastMsgMS {
			counts.Ago = float64(simMS-lastMsgMS) / 60_000.0
		}
		live := 0
		for _, ch := range s.msgSvc.ListChats(charID, "") {
			cid := messaging.ClientChat(ch, charID).ID
			if cid == "" || cid == chatID || ch.Kind == "huddle" {
				continue
			}
			h := s.msgSvc.GetChatHistory(cid, charID, nil, 1)
			if len(h.Messages) > 0 {
				ts := h.Messages[0].Timestamp
				if ts == 0 && h.Messages[0].CreatedAt != nil {
					ts = *h.Messages[0].CreatedAt
				}
				if ts > 0 && simMS-ts <= exchangeWindowMS {
					live++
				}
			}
		}
		counts.Live = live
		if isGroup {
			names := contextengine.NamesOf(charID, s.actorName(charID), "", nil)
			chatKind := "group"
			if strings.HasPrefix(chatID, "huddle:") {
				chatKind = "huddle"
			}
			memberCount := 3
			if ms := s.msgSvc.MembersOf(chatID); len(ms) > 0 {
				memberCount = len(ms)
			}
			counts.Group = &perception.GroupCounts{
				Named: contextengine.AddressesThem(text, chatKind, memberCount, names),
				Mine:  ownInChat,
			}
		}
	} else if isGroup {
		names := contextengine.NamesOf(charID, s.actorName(charID), "", nil)
		chatKind := "group"
		if strings.HasPrefix(chatID, "huddle:") {
			chatKind = "huddle"
		}
		counts.Group = &perception.GroupCounts{
			Named: contextengine.AddressesThem(text, chatKind, 3, names),
		}
	}
	if hasTask {
		counts.HasMinLeft = true
		counts.MinutesLeft = math.Max(0, float64(curTask.EndAtMS-simMS)/60_000.0)
	}

	verdict := weighRubricScores(scores, counts, taskPtr, simMS, isGroup, tuneOut)
	if reasonText != "" {
		verdict.Reason = reasonText + " (" + verdict.Reason + ")"
	}

	// Enforce LetGo cooldown when conversation naturally rests, and TuneOut ONLY on huddles when not responding.
	sk := s.canonicalSendSessionKey(charID, chatID)
	if verdict.Rests && !verdict.Owed && verdict.ClosesMS > 0 && s.perception != nil {
		s.perception.MarkLetGo(charID, sk, verdict.ClosesMS, verdict.ClosesHolds)
	}
	if verdict.TunedOut && verdict.Choice != "RESPOND" && strings.HasPrefix(chatID, "huddle:") && s.msgSvc != nil {
		s.msgSvc.TuneOut(charID, sk)
	}

	outcome := ""
	switch verdict.Choice {
	case "IGNORE":
		outcome = "ignored"
	case "DEFER":
		outcome = "deferred"
	}
	tuned := ""
	if verdict.TunedOut {
		tuned = chatID
	}
	if s.decDB != nil {
		_ = s.decDB.Record(charID, perception.DecisionRecord{
			SimTime:  simMS,
			WallTime: time.Now().UnixMilli(),
			Outcome:  outcome,
			TunedOut: tuned,
		})
	}
	return verdict
}

func stripCodeFences(raw string) string {
	clean := strings.TrimSpace(raw)
	clean = strings.TrimPrefix(clean, "```json")
	clean = strings.TrimPrefix(clean, "```")
	clean = strings.TrimSuffix(clean, "```")
	return strings.TrimSpace(clean)
}
