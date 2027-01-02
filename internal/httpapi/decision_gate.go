package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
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

// loadDecisionLLMConfig resolves the configured decision model (`model_selection.decision`).
// Match `decisions/jev.ts:288-291`: when explicitly `"off"`, returns empty (disables decision calls, never falls back to chat LLM).
func (s *Server) loadDecisionLLMConfig() (baseURL, apiKey, model string) {
	if s.store != nil {
		sel := s.readModelSelection()
		ref := strings.TrimSpace(sel.Decision)
		if strings.EqualFold(ref, "off") {
			return "", "", ""
		}
		if ref != "" {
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

// resolveDecisionRoute resolves a dedicated decision-API route (`decisions.JevRoute`) for
// SystemOne (`/systemone`) and non-Jev `/decisions` endpoints (`FormatGoogle`, `FormatOpenAI`,
// OpenRouter `/decisions`, Fireworks Rune, Venice, DeepInfra, HuggingFace, TypeSafe).
// Returns (route, apiKey, useDecisionsCall, isJevSystemOne).
func (s *Server) resolveDecisionRoute() (decisions.JevRoute, string, bool, bool) {
	if s.store != nil {
		sel := s.readModelSelection()
		ref := strings.TrimSpace(sel.Decision)
		if strings.EqualFold(ref, "off") {
			return decisions.JevRoute{}, "", false, false
		}
		if ref != "" {
			if prov, mdl, ok := strings.Cut(ref, "/"); ok && prov != "" && mdl != "" {
				bURL, key, _ := s.loadLLMConfig(prov)
				trimmed := strings.TrimRight(strings.TrimSpace(bURL), "/")
				lowURL := strings.ToLower(trimmed)
				lowMdl := strings.ToLower(strings.TrimSpace(mdl))
				// Exact match in built-in JevRoutes keeps `/systemone`.
				for _, jr := range decisions.JevRoutes {
					if jr.Ref() == ref {
						return jr, key, false, true
					}
				}
				// Custom /systemone or Jev model (e.g. sera/jev-1.14.0) configured on the user's own proxy/server.
				if strings.HasSuffix(lowURL, "/systemone") {
					return decisions.JevRoute{Provider: prov, Model: mdl, Name: mdl, URL: trimmed, Own: trimmed}, key, false, true
				}
				if strings.Contains(lowMdl, "jev") && trimmed != "" {
					return decisions.JevRoute{Provider: prov, Model: mdl, Name: mdl, URL: trimmed + "/systemone", Own: trimmed}, key, false, true
				}
				// Non-Jev catalog decision endpoint (`google`, `openai` gpt-6-luna, `openrouter` /decisions, `fireworks`, `venice`, etc.).
				if !decisions.IsElsewhere(prov, bURL) {
					root := strings.TrimSuffix(trimmed, "/v1")
					if ep, ok := decisions.EndpointOf(prov, root); ok {
						r := decisions.JevRoute{
							Provider: prov,
							Model:    mdl,
							Name:     mdl,
							URL:      ep.URL,
							Format:   ep.Format,
							Own:      ep.Own,
						}
						return r, key, true, false
					}
				}
			}
		}
	}
	if jevURL, jevKey, jevMdl, isJev := s.resolveJevDecisionEndpoint(); isJev {
		return decisions.JevRoute{
			Provider: s.decisionProviderName(),
			Model:    jevMdl,
			Name:     jevMdl,
			URL:      jevURL,
			Own:      jevURL,
		}, jevKey, false, true
	}
	// When no decision model is explicitly picked, auto-pick a keyed built-in Jev route via `decisions.PickRoute` (`decisions/jev.ts:136-152`).
	if s.store != nil && strings.TrimSpace(s.readModelSelection().Decision) == "" {
		keyConfigured := func(prov string) bool {
			if k, _, _, ok := s.store.GetProviderKey(prov); ok && strings.TrimSpace(k) != "" {
				return true
			}
			return strings.TrimSpace(os.Getenv(strings.ToUpper(prov)+"_API_KEY")) != ""
		}
		anyJevKey := false
		for _, jr := range decisions.JevRoutes {
			if keyConfigured(jr.Provider) {
				anyJevKey = true
				break
			}
		}
		if anyJevKey {
			picked := decisions.PickRoute("", keyConfigured, nil, nil, decisions.JevRoutes)
			_, k, _ := s.loadLLMConfig(picked.Provider)
			if k != "" {
				return picked, k, false, true
			}
		}
	}
	return decisions.JevRoute{}, "", false, false
}

// callDecisionQuestionsOutcome dispatches rubric question batches through `decisions.Call`
// and returns the structured `decisions.Outcome` + resolved `decisions.JevRoute` so callers
// preserve exact error reasons, `circuit-open`/`credentials-unavailable` semantics, and billed provider/model.
func (s *Server) callDecisionQuestionsOutcome(ctx context.Context, agentID, stateText string, questions map[string]any) (map[string]any, jevUsageMeta, decisions.JevRoute, bool, decisions.Outcome) {
	return s.callDecisionQuestionsOutcomeOpts(ctx, agentID, stateText, questions, decisions.CallOptions{})
}

func (s *Server) callDecisionQuestionsOutcomeOpts(ctx context.Context, agentID, stateText string, questions map[string]any, opts decisions.CallOptions) (map[string]any, jevUsageMeta, decisions.JevRoute, bool, decisions.Outcome) {
	route, apiKey, useDecisionsCall, isJev := s.resolveDecisionRoute()
	if !useDecisionsCall && !isJev {
		return nil, jevUsageMeta{}, route, false, decisions.Outcome{}
	}
	if apiKey == "" && route.Own == "" {
		return nil, jevUsageMeta{}, route, true, decisions.Outcome{Reason: "credentials-unavailable"}
	}
	var stateVal any = stateText
	if route.Own == "" {
		trimmedState := strings.TrimSpace(stateText)
		if len(trimmedState) > 0 && (trimmedState[0] == '{' || trimmedState[0] == '[') && json.Valid([]byte(trimmedState)) {
			var obj any
			if json.Unmarshal([]byte(trimmedState), &obj) == nil {
				stateVal = obj
			}
		}
	}
	batch := decisions.Batch{
		State:     stateVal,
		Questions: make(map[string]decisions.Question, len(questions)),
	}
	for k, rawQ := range questions {
		qm, ok := rawQ.(map[string]any)
		if !ok {
			continue
		}
		qType, _ := qm["type"].(string)
		if qType == "" {
			qType = "choice"
		}
		batch.Questions[k] = decisions.Question{
			Type:         qType,
			Instructions: qm["instructions"],
			Criteria:     qm["criteria"],
		}
	}
	callKey := apiKey
	if callKey == "" && route.Own != "" {
		callKey = providers.LocalKey
	}
	out := decisions.CallWithOptions(ctx, jevHTTPClient, route, callKey, batch, decisionCB, opts)
	var ju jevUsageMeta
	if out.Usage != nil {
		ju.InputTokens = out.Usage.InputTokens
		ju.OutputTokens = out.Usage.OutputTokens
		if out.Usage.UpstreamCost != nil {
			ju.Cost = *out.Usage.UpstreamCost
			if out.Usage.Cost != nil {
				ju.Cost += *out.Usage.Cost
			}
			ju.HasCost = true
		} else if out.Usage.Cost != nil {
			ju.Cost = *out.Usage.Cost
			ju.HasCost = true
		}
	}
	if !out.OK {
		return nil, ju, route, true, out
	}
	ansMap := make(map[string]any, len(out.Answers))
	for k, a := range out.Answers {
		switch a.Type {
		case "choice":
			ansMap[k] = map[string]any{"type": "choice", "choice": a.Choice}
		case "score":
			ansMap[k] = map[string]any{"type": "score", "score": a.Score}
		case "boolean", "noul":
			ansMap[k] = map[string]any{"type": "boolean", "noul": a.ProbabilityTrue, "value": a.ProbabilityTrue >= 0.5}
		}
	}
	return ansMap, ju, route, true, out
}

func (s *Server) callDecisionQuestions(ctx context.Context, agentID, stateText string, questions map[string]any) (map[string]any, jevUsageMeta, bool, error) {
	ansMap, ju, _, handled, out := s.callDecisionQuestionsOutcome(ctx, agentID, stateText, questions)
	if !handled || out.OK {
		return ansMap, ju, handled, nil
	}
	errMsg := out.Reason
	if out.Why != "" {
		errMsg += " (" + out.Why + ")"
	}
	return nil, ju, true, fmt.Errorf("decision call failed: %s", errMsg)
}

func (s *Server) callDecisionQuestionsOptional(ctx context.Context, agentID, stateText string, questions map[string]any) (map[string]any, jevUsageMeta, bool, error) {
	ansMap, ju, _, handled, out := s.callDecisionQuestionsOutcomeOpts(ctx, agentID, stateText, questions, decisions.CallOptions{Optional: true})
	if !handled || out.OK {
		return ansMap, ju, handled, nil
	}
	errMsg := out.Reason
	if out.Why != "" {
		errMsg += " (" + out.Why + ")"
	}
	return nil, ju, true, fmt.Errorf("decision call failed: %s", errMsg)
}

func decisionFailureFromOutcome(out decisions.Outcome) (errText, reason string, record bool, clear bool) {
	switch out.Reason {
	case "circuit-open", "cancelled":
		return "", "", false, false
	case "credentials-unavailable":
		return "", "", false, true
	case "deadline":
		return "Decision failed: deadline (timeout)", "timeout", true, false
	case "invalid-response":
		return "Decision failed: invalid-response (bad_answer)", "bad_answer", true, false
	}
	msg := out.Reason
	if out.Why != "" {
		msg += " (" + out.Why + ")"
	}
	reason = "unreachable"
	if out.Why == "timeout" {
		reason = "timeout"
	} else if out.Why == "server_error" {
		reason = "server_error"
	} else if out.Why == "bad_answer" {
		reason = "bad_answer"
	} else if out.Why == "rate_limit" {
		reason = "rate_limit"
	} else if out.Why == "auth" || out.Why == "billing" {
		reason = out.Why
	}
	return "Decision failed: " + msg, reason, true, false
}

func noteDecisionOutcome(agentID, provider string, out decisions.Outcome) {
	if msg, reason, rec, clr := decisionFailureFromOutcome(out); clr {
		decisionFailures.Note(agentID, nil)
	} else if rec {
		decisionFailures.Note(agentID, &decisions.RunFailure{
			Error:    msg,
			At:       time.Now().UnixMilli(),
			Reason:   reason,
			Provider: provider,
		})
	}
}

func joinRubricInstructions(rubricInstr, desc string) string {
	a := strings.TrimSpace(rubricInstr)
	b := strings.TrimSpace(desc)
	if a != "" && b != "" {
		return a + "\n\n" + b
	}
	if a != "" {
		return a
	}
	return b
}

func (s *Server) hasDecisionRoute() bool {
	_, _, useDecisionsCall, isJev := s.resolveDecisionRoute()
	return useDecisionsCall || isJev
}

func groupOrQueueFallback(isGroup bool, curTask *taskman.ActiveTask, simMS int64, asleep, owed bool, reason string) GateVerdict {
	if asleep {
		mins := 5
		if curTask != nil && curTask.EndAtMS > simMS {
			if m := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0)); m > 0 {
				mins = m
			}
		}
		return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Owed: owed, Reason: reason}
	}
	if isGroup {
		mins := 5
		if curTask != nil && curTask.EndAtMS > simMS {
			if m := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0)); m > 0 {
				mins = m
			}
		}
		return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Owed: owed, Reason: reason}
	}
	return GateVerdict{Choice: "QUEUE_NEXT", Owed: owed, Reason: reason}
}

// loadPerceptionRubric reads and caches `perception/SKILL.md` by (agentID, path, mtime),
// deep-merging workspace overrides onto the shipped Kazusa `perception/SKILL.md` (`decision-sources.ts:122-140`).
func (s *Server) loadPerceptionRubric(agentID string) *perception.PerceptionRubric {
	st := s.skillTextLoader(agentID)
	if st.CandidateRoots == nil {
		return nil
	}
	roots := st.CandidateRoots()
	if len(roots) == 0 {
		return nil
	}
	shippedRaw := ""
	shippedPath := filepath.Join(roots[len(roots)-1], "perception", "SKILL.md")
	if b, err := os.ReadFile(shippedPath); err == nil {
		shippedRaw = string(b)
	}
	for _, root := range roots {
		p := filepath.Join(root, "perception", "SKILL.md")
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() {
			continue
		}
		mt := fi.ModTime().UnixNano()
		cacheKey := p
		s.rubricCacheMu.Lock()
		if hit, ok := s.rubricCache[cacheKey]; ok && hit.mtime == mt {
			s.rubricCacheMu.Unlock()
			return hit.rubric.ForAgent(agentID)
		}
		s.rubricCacheMu.Unlock()

		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		pr, perr := perception.ParsePerceptionRubricWithShipped(string(raw), shippedRaw, "", func(replyErr error) {
			log.Printf("Perception %s: override %s reply part can't be read (%v), using shipped reply rubric", agentID, p, replyErr)
		})
		if perr != nil {
			log.Printf("Perception %s: failed to parse %s: %v", agentID, p, perr)
			continue
		}
		s.rubricCacheMu.Lock()
		if s.rubricCache == nil {
			s.rubricCache = make(map[string]cachedRubric)
		}
		s.rubricCache[cacheKey] = cachedRubric{path: cacheKey, mtime: mt, rubric: pr}
		s.rubricCacheMu.Unlock()
		return pr.ForAgent(agentID)
	}
	return nil
}

var jevHTTPClient = &http.Client{Timeout: 90 * time.Second}

type jevUsageMeta struct {
	InputTokens  int
	OutputTokens int
	Cost         float64
	HasCost      bool
}

func (s *Server) recordDecisionUsage(agentID, provider, model string, u jevUsageMeta, failed bool) {
	if s.store == nil {
		return
	}
	// Match `decisions/jev.ts`: only record usage buckets on parsed answered calls.
	if !failed {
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
		_ = s.store.RecordUsageBucket(b)
	}
	recorder.NoteCall(recorder.OwnCall{
		Kind:     "decision",
		AgentID:  agentID,
		Provider: provider,
		Model:    model,
		Extra: map[string]any{
			"inputTokens":  u.InputTokens,
			"outputTokens": u.OutputTokens,
			"cost":         u.Cost,
			"failed":       failed,
		},
	})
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
	return s.decideAttentionAllocation(ctx, charID, chatID, "", senderName, text, simMS, cur, strings.HasPrefix(chatID, "group:") || strings.HasPrefix(chatID, "huddle:"), isPlayerDirect)
}

// decideAttentionAllocation evaluates `attention_allocation` (`IGNORE` | `STEER` | `QUEUE_NEXT` | `DEFER`)
// matching kazusa-ref `perception/perception.ts:2057,2154-2162` whenever a stimulus arrives while
// the character is mid-thought (`cur == nil`) or mid-speech (`cur != nil`).
func (s *Server) decideAttentionAllocation(ctx context.Context, charID, chatID, senderID, senderName, text string, simMS int64, cur *messaging.CurrentSpeech, isGroup bool, isPlayerDirect bool) GateVerdict {
	hasRoute := s.hasDecisionRoute()
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if (!hasRoute && (s.llm == nil || bURL == "" || mdl == "")) || !decisionCB.Allow(time.Now()) {
		return GateVerdict{Choice: "QUEUE_NEXT", Reason: "attention_allocation unavailable; queue after turn"}
	}
	dctx, cancel := context.WithTimeout(ctx, time.Duration(s.pluginPerceptionConfig().DecisionTimeoutMS)*time.Millisecond)
	defer cancel()

	var curTask taskman.ActiveTask
	hasTask := s.store != nil && s.store.GetAgentJSON(charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(simMS)
	asleep := hasTask && curTask.Type == taskman.CatSleeping
	payload, _, _ := s.buildFullDecisionContext(charID, chatID, senderID, senderName, text, simMS, hasTask, curTask)
	if payload == nil {
		payload = map[string]any{
			"brainStatus":    "busy_thinking",
			"incomingBundle": fmt.Sprintf("[%s] %s", senderName, text),
		}
	} else {
		payload["brainStatus"] = "busy_thinking"
	}
	if cur != nil {
		payload["currentSpeech"] = map[string]any{
			"medium": cur.Medium,
			"state":  cur.State,
			"said":   cur.Said,
			"unsaid": cur.Unsaid,
		}
	}
	pb, _ := json.Marshal(payload)

	pr := s.loadPerceptionRubric(charID)
	rubricInstr := ""
	if pr != nil {
		rubricInstr = pr.Instructions
	} else {
		rubricInstr = s.skillTextLoader(charID).RubricInstructions("perception")
	}
	qDesc := "The character is mid-thought or mid-sentence. Do they let this incoming bundle pass, interrupt themselves, check right after, or defer?"
	qCrit := map[string]string{
		"IGNORE":     "Keep their attention where it is: this line is not meant for them, or asks again for an answer they already gave.",
		"STEER":      "Needs attention right now, even dropping currentSpeech.unsaid, because it is urgent, directly contradicts or invalidates what you are about to say, or says it first.",
		"QUEUE_NEXT": "Finish your current thought or message first, then take this up right after.",
		"DEFER":      "Leave it until the ongoing activity finishes.",
	}
	if pr != nil {
		if q, ok := pr.Questions["attention_allocation"]; ok && len(q.Criteria) > 0 {
			qDesc = q.Description
			qCrit = q.Criteria
		}
	}
	deferMins := 5
	if hasTask && curTask.EndAtMS > simMS {
		deferMins = int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
		if deferMins < 1 {
			deferMins = 1
		}
	}
	normalizeChoice := func(ch, reason string) (GateVerdict, bool) {
		c := strings.ToUpper(strings.TrimSpace(ch))
		switch c {
		case "STEER":
			return GateVerdict{Choice: "STEER", Asleep: asleep, Reason: reason}, true
		case "IGNORE":
			return GateVerdict{Choice: "IGNORE", Asleep: asleep, Reason: reason}, true
		case "DEFER":
			return GateVerdict{Choice: "DEFER", DeferMinutes: deferMins, Asleep: asleep, Reason: reason}, true
		case "QUEUE_NEXT":
			return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: reason}, true
		default:
			return GateVerdict{}, false
		}
	}

	if ans, ju, route, handled, out := s.callDecisionQuestionsOutcome(dctx, charID, string(pb), map[string]any{
		"attention_allocation": map[string]any{
			"type":         "choice",
			"instructions": joinRubricInstructions(rubricInstr, qDesc),
			"criteria":     qCrit,
		},
	}); handled {
		_, _ = isGroup, isPlayerDirect
		prov := route.Provider
		if prov == "" {
			prov = s.decisionProviderName()
		}
		usedMdl := route.Model
		if usedMdl == "" {
			usedMdl = mdl
		}
		s.recordDecisionUsage(charID, prov, usedMdl, ju, !out.OK)
		if !out.OK {
			noteDecisionOutcome(charID, prov, out)
			return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: "attention_allocation decision failed: " + out.Reason}
		}
		decisionFailures.Note(charID, nil)
		if v, ok := normalizeChoice(jevAnswerChoice(ans, "attention_allocation"), "attention_allocation"); ok {
			return v
		}
		return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: "attention_allocation invalid choice"}
	}

	if s.llm == nil || bURL == "" || mdl == "" {
		return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: "attention_allocation fallback unavailable"}
	}
	var sysBuf strings.Builder
	sysBuf.WriteString(joinRubricInstructions(rubricInstr, qDesc))
	sysBuf.WriteString("\nCriteria:\n")
	for k, desc := range qCrit {
		fmt.Fprintf(&sysBuf, "- %s: %s\n", k, desc)
	}
	sysBuf.WriteString(`Reply ONLY with compact JSON: {"choice":"IGNORE"|"STEER"|"QUEUE_NEXT"|"DEFER","reason":"..."}.`)
	snap := decisionCB.Snapshot()
	raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
		{Role: "system", Content: sysBuf.String()},
		{Role: "user", Content: string(pb)},
	}, 100)
	if err != nil {
		reason := "unreachable"
		if isDecisionTimeoutErr(err) {
			reason = "timeout"
		} else {
			decisionCB.TripIf(snap, time.Now(), 0)
		}
		if decisionCB.IsCurrent(snap) {
			decisionFailures.Note(charID, &decisions.RunFailure{Error: err.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: s.decisionProviderName()})
		}
		return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: "attention_allocation call failed: " + err.Error()}
	}
	clean := stripCodeFences(raw)
	var parsed struct {
		Choice string `json:"choice"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(clean), &parsed) == nil {
		if v, ok := normalizeChoice(parsed.Choice, parsed.Reason); ok {
			decisionCB.SuccessIf(snap)
			if decisionCB.IsCurrent(snap) {
				decisionFailures.Note(charID, nil)
			}
			return v
		}
	}
	decisionCB.TripIf(snap, time.Now(), 0)
	if decisionCB.IsCurrent(snap) {
		decisionFailures.Note(charID, &decisions.RunFailure{Error: fmt.Sprintf("bad attention_allocation answer: %q", clean), At: time.Now().UnixMilli(), Reason: "bad_answer", Provider: s.decisionProviderName()})
	}
	return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: "fallback QUEUE_NEXT"}
}

// silenceVerdict represents the outcome of evaluating an unanswered DM (`perception/perception.ts:2218-2235`).
type silenceVerdict struct {
	Action string // "LEAVE_IT" | "WAIT" | "LOOK"
	LookAt int64
	Scores map[string]string
}

// decideSilence scores `left`, `pull`, and `free` for a character's own unanswered DM
// using `perception/SKILL.md` + `perception.Patience`.
func (s *Server) decideSilence(ctx context.Context, charID, chatID, lastText string, sinceMS, simMS int64, looks int) silenceVerdict {
	hasRoute := s.hasDecisionRoute()
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if (!hasRoute && (s.llm == nil || bURL == "" || mdl == "")) || !decisionCB.Allow(time.Now()) {
		return silenceVerdict{Action: "LEAVE_IT"}
	}
	var curTask taskman.ActiveTask
	hasTask := s.store != nil && s.store.GetAgentJSON(charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(simMS)
	asleep := hasTask && curTask.Type == taskman.CatSleeping

	otherID := ""
	if s.msgSvc != nil {
		for _, m := range s.msgSvc.MembersOf(chatID) {
			if m != charID {
				otherID = m
				break
			}
		}
	}
	payload, _, _ := s.buildFullDecisionContext(charID, chatID, otherID, s.actorName(otherID), lastText, simMS, hasTask, curTask)
	if payload == nil {
		return silenceVerdict{Action: "LEAVE_IT"}
	}
	payload["silence"] = map[string]any{
		"looks":         looks,
		"minutesSilent": math.Round((math.Max(0, float64(simMS-sinceMS))/60_000.0)*10) / 10,
	}
	pb, _ := json.Marshal(payload)

	dctx, cancel := context.WithTimeout(ctx, time.Duration(s.pluginPerceptionConfig().DecisionTimeoutMS)*time.Millisecond)
	defer cancel()
	pr := s.loadPerceptionRubric(charID)
	buildQ := func(k, fallbackDesc string, fallbackCrit map[string]string) map[string]any {
		desc, crit := fallbackDesc, fallbackCrit
		if pr != nil {
			if q, ok := pr.ReplyQuestions[k]; ok && len(q.Criteria) > 0 {
				desc, crit = q.Description, q.Criteria
			}
		}
		return map[string]any{"type": "choice", "instructions": desc, "criteria": crit}
	}
	questions := map[string]any{
		"left": buildQ("left", "This person wrote the last text in this private chat and nobody has answered it. What do those texts leave open?", map[string]string{
			"NOTHING": "Closed the chat or asked for nothing.",
			"TALK":    "A joke, tease, boast, comeback, reaction, or remark.",
			"ASK":     "A real question, request, invitation, or sincere feeling waiting for a reply.",
			"STUCK":   "Cannot go on without an answer right now.",
		}),
		"pull": buildQ("pull", "Who is the other person to this character?", map[string]string{
			"NONE":    "Stranger or someone avoided.",
			"SOME":    "Acquaintance, classmate, or colleague.",
			"FRIEND":  "Friend, teammate, or enjoyed rival.",
			"COMPELS": "Someone they drop things for.",
		}),
		"free": buildQ("free", "Could they use a phone right now?", map[string]string{
			"NO":   "Busy hands, lesson, job, or asleep.",
			"PEEK": "Quiet desk work or slow shift, can sneak a look.",
			"YES":  "Free right now.",
		}),
	}
	scores := map[string]string{}
	if ans, ju, route, handled, out := s.callDecisionQuestionsOutcome(dctx, charID, string(pb), questions); handled {
		prov := route.Provider
		if prov == "" {
			prov = s.decisionProviderName()
		}
		usedMdl := route.Model
		if usedMdl == "" {
			usedMdl = mdl
		}
		s.recordDecisionUsage(charID, prov, usedMdl, ju, !out.OK)
		if !out.OK {
			noteDecisionOutcome(charID, prov, out)
			return silenceVerdict{Action: "LEAVE_IT"}
		}
		decisionFailures.Note(charID, nil)
		for _, k := range []string{"left", "pull", "free"} {
			if c := jevAnswerChoice(ans, k); c != "" {
				scores[k] = c
			}
		}
	} else {
		if s.llm == nil || bURL == "" || mdl == "" {
			return silenceVerdict{Action: "LEAVE_IT"}
		}
		var sysBuf strings.Builder
		sysBuf.WriteString("This character sent the last text in a private chat and got no reply.\n")
		for _, k := range []string{"left", "pull", "free"} {
			qm := questions[k].(map[string]any)
			fmt.Fprintf(&sysBuf, "\n%s: %s\n", k, qm["instructions"])
			for ck, cv := range qm["criteria"].(map[string]string) {
				fmt.Fprintf(&sysBuf, "- %s: %s\n", ck, cv)
			}
		}
		sysBuf.WriteString(`Reply ONLY with JSON: {"left":"NOTHING"|"TALK"|"ASK"|"STUCK","pull":"NONE"|"SOME"|"FRIEND"|"COMPELS","free":"NO"|"PEEK"|"YES"}.`)
		snap := decisionCB.Snapshot()
		raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
			{Role: "system", Content: sysBuf.String()},
			{Role: "user", Content: string(pb)},
		}, 90)
		if err != nil {
			reason := "unreachable"
			if isDecisionTimeoutErr(err) {
				reason = "timeout"
			} else {
				decisionCB.TripIf(snap, time.Now(), 0)
			}
			if decisionCB.IsCurrent(snap) {
				decisionFailures.Note(charID, &decisions.RunFailure{Error: err.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: s.decisionProviderName()})
			}
			return silenceVerdict{Action: "LEAVE_IT"}
		}
		var parsed struct {
			Left string `json:"left"`
			Pull string `json:"pull"`
			Free string `json:"free"`
		}
		if json.Unmarshal([]byte(stripCodeFences(raw)), &parsed) != nil {
			decisionCB.TripIf(snap, time.Now(), 0)
			if decisionCB.IsCurrent(snap) {
				decisionFailures.Note(charID, &decisions.RunFailure{Error: "invalid silence JSON", At: time.Now().UnixMilli(), Reason: "bad_answer", Provider: s.decisionProviderName()})
			}
			return silenceVerdict{Action: "LEAVE_IT"}
		}
		scores["left"] = strings.ToUpper(strings.TrimSpace(parsed.Left))
		scores["pull"] = strings.ToUpper(strings.TrimSpace(parsed.Pull))
		scores["free"] = strings.ToUpper(strings.TrimSpace(parsed.Free))
		habit := perception.HabitOrdinary
		again := perception.DefaultAgainConfig()
		if pr != nil {
			habit = pr.Habit
			if len(pr.Again.Minutes) > 0 {
				again = pr.Again
			}
		}
		if _, ok := perception.Patience(scores, habit, again, looks); !ok {
			decisionCB.TripIf(snap, time.Now(), 0)
			if decisionCB.IsCurrent(snap) {
				decisionFailures.Note(charID, &decisions.RunFailure{Error: "invalid silence rubric answer", At: time.Now().UnixMilli(), Reason: "bad_answer", Provider: s.decisionProviderName()})
			}
			return silenceVerdict{Action: "LEAVE_IT", Scores: scores}
		}
		decisionCB.SuccessIf(snap)
		if decisionCB.IsCurrent(snap) {
			decisionFailures.Note(charID, nil)
		}
	}

	habit := perception.HabitOrdinary
	again := perception.DefaultAgainConfig()
	if pr != nil {
		habit = pr.Habit
		if len(pr.Again.Minutes) > 0 {
			again = pr.Again
		}
	}
	mins, ok := perception.Patience(scores, habit, again, looks)
	if !ok {
		return silenceVerdict{Action: "LEAVE_IT", Scores: scores}
	}
	busyHands := scores["free"] == "NO" || asleep
	due := sinceMS + int64(math.Round(mins*60_000))
	lookAt := due
	if busyHands {
		over := simMS + perception.FirstSilenceMS
		if hasTask && curTask.EndAtMS > simMS {
			over = curTask.EndAtMS
		}
		if over > lookAt {
			lookAt = over
		}
	}
	if lookAt > simMS {
		return silenceVerdict{Action: "WAIT", LookAt: lookAt, Scores: scores}
	}
	return silenceVerdict{Action: "LOOK", LookAt: simMS, Scores: scores}
}

// weighRubricScores deterministically converts rubric v30 question scores into a GateVerdict
// using `perception.WeighReply` (1:1 port of `kazusa-ref/src/perception/perception.ts:2199-2278`).
func weighRubricScores(scores map[string]string, counts perception.ReplyCounts, curTask *taskman.ActiveTask, nowMS int64, isGroup bool, tuneOut bool) GateVerdict {
	return weighRubricScoresWith(scores, counts, curTask, nowMS, isGroup, tuneOut, perception.HabitOrdinary, perception.DefaultReplyWeights())
}

func weighRubricScoresWith(scores map[string]string, counts perception.ReplyCounts, curTask *taskman.ActiveTask, nowMS int64, isGroup bool, tuneOut bool, habit perception.Habit, w perception.ReplyWeights) GateVerdict {
	real := scores["need"] == "ASK" || scores["need"] == "STUCK"

	// Matches reply-score.ts:192-198: sleeping characters defer texts until morning/wake (never woken by texts).
	rv, ok := perception.WeighReply(scores, habit, counts, w)
	owed := real || (counts.Player && scores["need"] != "NOTHING") || (counts.Outsider && counts.Group != nil && counts.Group.Named && ok && rv.When != "rest")
	if !ok {
		fb := groupOrQueueFallback(isGroup, curTask, nowMS, counts.Asleep, owed, "rubric fallback")
		fb.TunedOut = isGroup && tuneOut
		fb.Scores = scores
		return fb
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

// buildFullDecisionContext assembles rich decision state matching `context-engine/decision-context.ts:138-307`
// (recentChannelContext, conversations, phone.openChats, personalWiki, quietIn, currentActivity, structured incomingBundle).
func (s *Server) buildFullDecisionContext(charID, chatID, senderID, senderName, text string, simMS int64, hasTask bool, curTask taskman.ActiveTask) (map[string]any, perception.ReplyCounts, bool) {
	sk := s.canonicalSendSessionKey(charID, chatID)
	bundle := []perception.PendingItem{{
		SessionKey: sk,
		Sender:     senderID,
		SenderName: senderName,
		Text:       text,
		Timestamp:  simMS,
	}}
	return s.buildFullDecisionContextForBundle(charID, chatID, bundle, simMS, hasTask, curTask, false, nil, nil)
}

func (s *Server) buildFullDecisionContextForBundle(
	charID, chatID string,
	bundle []perception.PendingItem,
	simMS int64,
	hasTask bool,
	curTask taskman.ActiveTask,
	hasSpeech bool,
	curSpeech *messaging.CurrentSpeech,
	queuedReviewOverride *bool,
) (map[string]any, perception.ReplyCounts, bool) {
	var files contextengine.CharacterFiles
	shortName := ""
	var aliases []string
	if s.wikiDir != "" {
		if card, ok := characters.ReadCharacterCard(s.wikiDir, charID); ok {
			files = contextengine.ReadCharacterFiles(s.safeWorkspaceDir(charID), card.Text)
		}
		if mi := s.ensureFullMemoryIndex(); mi != nil {
			if pg, ok := mi.World().Pages[charID]; ok {
				shortName = pg.ShortName
				aliases = pg.Aliases
			}
		}
	}
	brainStatus := "idle"
	if s.turnQ != nil && s.turnQ.isTurnActive(charID) {
		brainStatus = "busy_thinking"
	}
	primarySK := s.canonicalSendSessionKey(charID, chatID)
	if primarySK == "" && len(bundle) > 0 {
		primarySK = bundle[0].SessionKey
	}
	isHuddle := strings.HasPrefix(chatID, "huddle:") || strings.Contains(primarySK, ":chat:huddle:")
	isGroup := strings.HasPrefix(chatID, "group:") || strings.Contains(primarySK, ":chat:group:")
	isDirect := strings.HasPrefix(chatID, "direct:") || strings.Contains(primarySK, ":chat:direct:")
	chatKind := "direct"
	if isHuddle {
		chatKind = "huddle"
	} else if isGroup {
		chatKind = "group"
	}
	isOutsiderID := func(id string) bool {
		return strings.HasPrefix(id, "user:") || strings.HasPrefix(id, "guest:")
	}
	scoresReply := brainStatus == "idle" && !hasSpeech && primarySK != "" && (isDirect || isGroup) && len(bundle) > 0
	if scoresReply {
		for _, it := range bundle {
			if it.SessionKey != primarySK || it.Deadline != nil || it.Idle {
				scoresReply = false
				break
			}
		}
	}

	names := contextengine.NamesOf(charID, s.actorName(charID), shortName, aliases)
	ctxCfg := s.pluginContextConfig()
	decBudget := contextengine.DefaultDecisionBudget()
	if ctxCfg.DecisionMaxTokens > 0 {
		decBudget.DecisionMaxTokens = ctxCfg.DecisionMaxTokens
	}
	if ctxCfg.DecisionIdentityMaxTokens > 0 {
		decBudget.DecisionIdentityMaxTokens = ctxCfg.DecisionIdentityMaxTokens
	}
	if ctxCfg.DecisionSoulMaxTokens > 0 {
		decBudget.DecisionSoulMaxTokens = ctxCfg.DecisionSoulMaxTokens
	}
	if ctxCfg.DecisionMemoryMaxTokens > 0 {
		decBudget.DecisionMemoryMaxTokens = ctxCfg.DecisionMemoryMaxTokens
	}
	if ctxCfg.DecisionHistoryMaxTokens > 0 {
		decBudget.DecisionHistoryMaxTokens = ctxCfg.DecisionHistoryMaxTokens
	}
	if ctxCfg.DecisionWikiMaxTokens > 0 {
		decBudget.DecisionWikiMaxTokens = ctxCfg.DecisionWikiMaxTokens
	}
	if ctxCfg.DecisionBrainMaxTokens > 0 {
		decBudget.DecisionBrainMaxTokens = ctxCfg.DecisionBrainMaxTokens
	}
	if ctxCfg.DecisionStimulusMaxTokens > 0 {
		decBudget.DecisionStimulusMaxTokens = ctxCfg.DecisionStimulusMaxTokens
	}
	budget := decBudget.DecisionMaxTokens - 512
	if budget < 256 {
		budget = 256
	}
	stimCap := decBudget.DecisionStimulusMaxTokens
	if q := budget / 4 / max(1, len(bundle)); q < stimCap {
		stimCap = q
	}
	shortTermHours := ctxCfg.DecisionShortTermHours
	if shortTermHours <= 0 {
		shortTermHours = 4
	}
	channelCtxWindowMS := int64(shortTermHours) * 3_600_000
	minutesAgoInt := func(ts int64) int {
		if simMS <= ts {
			return 0
		}
		return int(math.Round(float64(simMS-ts) / 60_000.0))
	}

	var recentCtx []string
	var personalWiki []string
	var conversations []map[string]any
	var quietIn map[string]any
	var phoneObj map[string]any

	counts := perception.ReplyCounts{
		Asleep: hasTask && curTask.Type == taskman.CatSleeping,
	}

	var factsBySK = make(map[string]messaging.ChatFacts)
	var allPending []perception.PendingItem
	var currentAttention string
	queuedReview := false
	if s.store != nil {
		ps := perception.LoadPerceptionState(s.store, charID)
		if ps.Active != nil && strings.TrimSpace(ps.Active.Message) != "" {
			currentAttention = ps.Active.Message
		}
		allPending = ps.Pending
		if len(ps.Deliveries) > 0 {
			queuedReview = true
		}
	}
	if queuedReviewOverride != nil {
		queuedReview = *queuedReviewOverride
	}

	evidence := make([]perception.PendingItem, 0, len(bundle)+len(allPending))
	evidence = append(evidence, bundle...)
	evidence = append(evidence, allPending...)

	if s.msgSvc != nil {
		seenKeys := make(map[string]bool)
		var sessionKeys []string
		for _, it := range bundle {
			if it.SessionKey != "" && !seenKeys[it.SessionKey] {
				seenKeys[it.SessionKey] = true
				sessionKeys = append(sessionKeys, it.SessionKey)
			}
		}
		if primarySK != "" && !seenKeys[primarySK] {
			seenKeys[primarySK] = true
			sessionKeys = append(sessionKeys, primarySK)
		}
		chatFactsList := s.msgSvc.ChatFacts(charID, sessionKeys)
		for _, cf := range chatFactsList {
			factsBySK[cf.SessionKey] = cf
			var title any
			if cf.Title != "" {
				title = contextengine.TruncateText(cf.Title, 32)
			}
			var lastSpoke any
			if cf.LastSpokeAt != nil {
				lastSpoke = minutesAgoInt(*cf.LastSpokeAt)
			}
			var waiting any
			if cf.WaitingSince != nil {
				waiting = minutesAgoInt(*cf.WaitingSince)
			}
			conversations = append(conversations, map[string]any{
				"channel":                contextengine.FormatSessionHeader(cf.SessionKey),
				"kind":                   cf.Kind,
				"title":                  title,
				"members":                cf.MemberCount,
				"youLastSpokeMinutesAgo": lastSpoke,
				"unansweredMessages":     cf.Unanswered,
				"waitingMinutes":         waiting,
			})
			if cf.SessionKey == primarySK && cf.LastSpokeAt != nil && simMS >= *cf.LastSpokeAt {
				counts.HasAgo = true
				counts.Ago = float64(simMS-*cf.LastSpokeAt) / 60_000.0
			}
		}

		// quietIn (`decision-context.ts:565-587`): only when idle, not speech, huddle, memberCount >= 2.
		if brainStatus == "idle" && !hasSpeech {
			for _, cf := range chatFactsList {
				if cf.Kind != "huddle" || cf.MemberCount < 2 {
					continue
				}
				matched := false
				for _, it := range bundle {
					if it.SessionKey == cf.SessionKey {
						matched = true
						break
					}
				}
				if !matched {
					continue
				}
				var since *int64
				if cf.LastSpokeAt == nil && cf.JoinedAt == nil {
					since = cf.WaitingSince
				} else {
					best := int64(math.MinInt64)
					if cf.LastSpokeAt != nil && *cf.LastSpokeAt > best {
						best = *cf.LastSpokeAt
					}
					if cf.JoinedAt != nil && *cf.JoinedAt > best {
						best = *cf.JoinedAt
					}
					if best != math.MinInt64 {
						v := best
						since = &v
					}
				}
				if since == nil {
					continue
				}
				floorMins := func(from int64) int {
					if simMS <= from {
						return 0
					}
					return int(math.Floor(float64(simMS-from) / 60_000.0))
				}
				quietIn = map[string]any{
					"conversation": contextengine.FormatSessionHeader(cf.SessionKey),
					"quietMinutes": floorMins(*since),
				}
				if cf.JoinedAt != nil && *cf.JoinedAt > 0 {
					quietIn["minutesIn"] = floorMins(*cf.JoinedAt)
				}
				break
			}
		}

		// phone.openChats (`messaging.ts:3255-3284` + `decision-context.ts:282-296`): 1h window, no user: chats, no 8-cap.
		openChats := s.msgSvc.Phone(charID, simMS)
		live := 0
		dmExchangeMsgs := 0
		for _, oc := range openChats {
			if oc.SessionKey != primarySK && simMS-oc.LastAt < 10*60_000 {
				live++
			}
			if oc.SessionKey == primarySK {
				dmExchangeMsgs = oc.Messages
			}
		}
		counts.Live = live
		if scoresReply && len(openChats) > 0 {
			items := make([]map[string]any, 0, len(openChats))
			for _, oc := range openChats {
				lastFrom := oc.With
				if !oc.LastFromThem {
					lastFrom = "you"
				}
				items = append(items, map[string]any{
					"with":                        oc.With,
					"thisIsTheChatWithTheNewText": oc.SessionKey == primarySK,
					"textsSoFar":                  oc.Messages,
					"bothHaveWritten":             oc.BothWrote,
					"lastTextFrom":                lastFrom,
					"minutesSinceLastText":        minutesAgoInt(oc.LastAt),
					"newestText":                  contextengine.TruncateText(oc.Newest, 64),
				})
			}
			phoneObj = map[string]any{"openChats": items}
		}

		// Group traffic (`messaging.ts:3235-3252`) or DM 20m exchange (`EXCHANGE_GAP_MS`).
		if isGroup {
			if tr, ok := s.msgSvc.Traffic(charID, primarySK, simMS); ok && tr != nil {
				counts.Texts = tr.Lines
				counts.Group = &perception.GroupCounts{Mine: tr.Mine}
			} else {
				counts.Group = &perception.GroupCounts{}
			}
		} else if isDirect {
			if dmExchangeMsgs > 0 {
				counts.Texts = dmExchangeMsgs
			} else if chatID != "" {
				hist := s.msgSvc.GetChatHistory(chatID, charID, nil, 100)
				msgs := hist.Messages
				if len(msgs) > 0 {
					count := 0
					var prevTS int64
					for i := len(msgs) - 1; i >= 0; i-- {
						ts := msgs[i].Timestamp
						if ts == 0 && msgs[i].CreatedAt != nil {
							ts = *msgs[i].CreatedAt
						}
						if prevTS > 0 && ts > 0 && prevTS-ts > messaging.ExchangeGapMS {
							break
						}
						count++
						if ts > 0 {
							prevTS = ts
						}
					}
					counts.Texts = count
				}
			}
		}

		// Recent channel context grouped by `### <header>` with incoming/pending excluded.
		var groups []string
		if chatID != "" {
			hist := s.msgSvc.GetChatHistory(chatID, charID, nil, 100)
			var lines []string
			for _, m := range hist.Messages {
				ts := m.Timestamp
				if ts == 0 && m.CreatedAt != nil {
					ts = *m.CreatedAt
				}
				if ts <= 0 || simMS-ts > channelCtxWindowMS {
					continue
				}
				trimmed := strings.TrimSpace(m.Text)
				isEv := false
				if trimmed != "" {
					for _, ev := range evidence {
						if ev.SessionKey == primarySK && strings.Contains(ev.Text, trimmed) && ev.Timestamp <= ts && (ev.Sender == "" || ev.Sender == m.SenderID) {
							isEv = true
							break
						}
					}
				}
				if isEv {
					continue
				}
				lines = append(lines, fmt.Sprintf("\n[%s] %s: %s", contextengine.FormatSimTime(ts), m.SenderName, m.Text))
			}
			if len(lines) > 60 {
				lines = lines[len(lines)-60:]
			}
			if len(lines) > 0 {
				groups = append(groups, "### "+contextengine.FormatSessionHeader(primarySK)+strings.Join(lines, ""))
			}
		}
		if s.ledger != nil {
			var taskLines []string
			for _, lr := range s.ledger.ReadRows(charID, "tasks", simMS-channelCtxWindowMS, 12) {
				if strings.TrimSpace(lr.Text) != "" {
					taskLines = append(taskLines, fmt.Sprintf("\n[%s] (activity) %s", contextengine.FormatSimTime(lr.Timestamp), lr.Text))
				}
			}
			if len(taskLines) > 0 {
				groups = append(groups, "### tasks"+strings.Join(taskLines, ""))
			}
		}
		recentCtx = groups
	} else if isGroup {
		counts.Group = &perception.GroupCounts{}
	}

	// Build structured incomingBundle & evaluate `addressesYou` / `outsider` across the whole bundle.
	structuredIncoming := make([]map[string]any, 0, len(bundle))
	var namingOutsider, anyOutsider bool
	anyNamed := false
	for _, it := range bundle {
		sk := it.SessionKey
		if sk == "" {
			sk = primarySK
		}
		cf, hasCF := factsBySK[sk]
		itKind := chatKind
		memberCount := 2
		if hasCF {
			itKind = cf.Kind
			memberCount = cf.MemberCount
		} else if s.msgSvc != nil && chatID != "" {
			if ms := s.msgSvc.MembersOf(chatID); len(ms) > 0 {
				memberCount = len(ms)
			}
		}
		outsider := isOutsiderID(it.Sender)
		addrMembers := memberCount
		if itKind == "group" && outsider && addrMembers <= 2 {
			// Match decision-context.ts:666-673: outsiders force group memberCount > PAIR.
			addrMembers = 3
		}
		addr := contextengine.AddressesThem(it.Text, itKind, addrMembers, names)
		if addr {
			anyNamed = true
			if outsider {
				namingOutsider = true
			}
		}
		if outsider {
			anyOutsider = true
		}
		kindLabel := "message"
		if it.Deadline != nil {
			kindLabel = "task_deadline"
		}
		senderLabel := it.Sender
		if senderLabel == "" {
			senderLabel = it.SenderName
		}
		ts := it.Timestamp
		if ts == 0 {
			ts = simMS
		}
		entry := map[string]any{
			"kind":    kindLabel,
			"sender":  senderLabel,
			"channel": contextengine.FormatSessionHeader(sk),
			"time":    contextengine.FormatSimTime(ts),
			"text":    contextengine.TruncateText(it.Text, stimCap),
		}
		if hasCF {
			entry["addressesYou"] = addr
			if cf.UnansweredBy != nil {
				n := cf.UnansweredBy[it.Sender]
				if n < 1 {
					n = 1
				}
				entry["linesFromThemSinceYouSpoke"] = n
			}
		} else {
			entry["addressesYou"] = addr
		}
		structuredIncoming = append(structuredIncoming, entry)
	}
	if anyNamed {
		counts.Outsider = namingOutsider
	} else {
		counts.Outsider = anyOutsider
	}
	if counts.Group != nil {
		counts.Group.Named = anyNamed
	}

	// Structured pendingQueue (last 16 items, `decision-context.ts:267`).
	var structuredPending []map[string]any
	startIdx := 0
	if len(allPending) > 16 {
		startIdx = len(allPending) - 16
	}
	for _, p := range allPending[startIdx:] {
		if strings.TrimSpace(p.Text) == "" {
			continue
		}
		kindLabel := "message"
		if p.Deadline != nil {
			kindLabel = "task_deadline"
		}
		senderLabel := p.Sender
		if senderLabel == "" {
			senderLabel = p.SenderName
		}
		ts := p.Timestamp
		if ts == 0 {
			ts = simMS
		}
		structuredPending = append(structuredPending, map[string]any{
			"kind":    kindLabel,
			"sender":  senderLabel,
			"channel": contextengine.FormatSessionHeader(p.SessionKey),
			"time":    contextengine.FormatSimTime(ts),
			"text":    contextengine.TruncateText(p.Text, stimCap),
		})
	}

	// Match decision-sources.ts:160: recall wiki when idle OR on floor (`speech`) decisions.
	if brainStatus == "idle" || hasSpeech {
		limit := ctxCfg.DecisionWikiMaxArticles
		if limit <= 0 {
			limit = 4
		}
		var seedText []string
		seedSet := make(map[string]bool)
		var seeds []string
		for _, it := range bundle {
			if strings.TrimSpace(it.Text) != "" {
				seedText = append(seedText, it.Text)
			}
			if it.Sender != "" && !seedSet[it.Sender] {
				seedSet[it.Sender] = true
				seeds = append(seeds, it.Sender)
			}
		}
		personalWiki = s.recollectForDecision(charID, strings.Join(seedText, "\n"), seeds, simMS, limit)
	}
	var curAct map[string]any
	if hasTask {
		counts.HasMinLeft = true
		counts.MinutesLeft = math.Max(0, float64(curTask.EndAtMS-simMS)/60_000.0)
		curAct = map[string]any{
			"type":             contextengine.TruncateText(string(curTask.Type), 64),
			"description":      contextengine.TruncateText(curTask.Description, 256),
			"elapsedMinutes":   int(math.Round(math.Max(0, float64(simMS-curTask.StartedAtMS)/60_000.0))),
			"remainingMinutes": int(math.Round(math.Max(0, float64(curTask.EndAtMS-simMS)/60_000.0))),
		}
	}
	var csMap map[string]any
	if curSpeech != nil {
		var chat any
		if curSpeech.SessionKey != "" {
			chat = contextengine.FormatSessionHeader(curSpeech.SessionKey)
		}
		said := make([]string, 0, len(curSpeech.Said))
		for _, t := range curSpeech.Said {
			said = append(said, contextengine.TruncateText(t, 256))
		}
		unsaid := make([]string, 0, len(curSpeech.Unsaid))
		for _, t := range curSpeech.Unsaid {
			unsaid = append(unsaid, contextengine.TruncateText(t, 256))
		}
		csMap = map[string]any{
			"chat":   chat,
			"said":   said,
			"unsaid": unsaid,
		}
		if curSpeech.Medium != "" {
			csMap["medium"] = curSpeech.Medium
		}
		if curSpeech.State != "" {
			csMap["state"] = curSpeech.State
		}
	}
	payload, err := contextengine.AssembleDecisionContext(contextengine.DecisionContextRequest{
		AgentID:              charID,
		SimTimeMS:            simMS,
		BrainStatus:          brainStatus,
		Files:                files,
		CurrentAttention:     currentAttention,
		StructuredPending:    structuredPending,
		QueuedReview:         queuedReview,
		RecentChannelContext: recentCtx,
		PersonalWiki:         personalWiki,
		Conversations:        conversations,
		Phone:                phoneObj,
		QuietIn:              quietIn,
		CurrentActivity:      curAct,
		CurrentSpeech:        csMap,
		StructuredIncoming:   structuredIncoming,
		Config:               decBudget,
	})
	if err != nil {
		return nil, counts, quietIn != nil
	}
	return payload, counts, quietIn != nil
}

// decideIncoming runs Kazusa's Jev-rubric v30 attention/decision gate using
// contextengine.AssembleDecisionContext, perception/SKILL.md YAML rubric + habits + weights,
// separate huddle (`wake_decision` + `still_following`) vs phone (`need/pull/free/spark[/duty]`) scoring,
// asleep gating, STEER/QUEUE_NEXT during active speech, LetGo/MarkLetGo, and TuneOut.
func (s *Server) decideIncoming(ctx context.Context, charID, chatID, senderID, senderName, text string, simMS int64, isGroup bool, byPlayer bool) GateVerdict {
	isHuddle := strings.HasPrefix(chatID, "huddle:")
	isPlayerDirect := byPlayer && !isGroup
	// If character is actively speaking/typing right now, judge STEER vs QUEUE_NEXT first.
	if s.msgSvc != nil {
		if cur, ok := s.msgSvc.CurrentSpeech(charID); ok && cur != nil {
			return s.decideSteer(ctx, charID, chatID, senderName, text, simMS, cur, isPlayerDirect)
		}
	}

	var curTask taskman.ActiveTask
	hasTask := s.store != nil && s.store.GetAgentJSON(charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(simMS)
	asleep := hasTask && curTask.Type == taskman.CatSleeping
	var taskPtr *taskman.ActiveTask
	if hasTask {
		taskPtr = &curTask
	}

	hasRoute := s.hasDecisionRoute()
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if (!hasRoute && (s.llm == nil || bURL == "" || mdl == "")) || !decisionCB.Allow(time.Now()) {
		return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "decision gate unavailable/off/circuit open")
	}

	payload, counts, hasQuietIn := s.buildFullDecisionContext(charID, chatID, senderID, senderName, text, simMS, hasTask, curTask)
	if payload == nil {
		return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "budget fallback")
	}
	counts.Player = byPlayer
	pb, _ := json.Marshal(payload)

	dctx, cancel := context.WithTimeout(ctx, time.Duration(s.pluginPerceptionConfig().DecisionTimeoutMS)*time.Millisecond)
	defer cancel()
	pr := s.loadPerceptionRubric(charID)
	rubricInstr := ""
	if pr != nil {
		rubricInstr = pr.Instructions
	} else {
		rubricInstr = s.skillTextLoader(charID).RubricInstructions("perception")
	}

	// Branch 1: In-person Huddles use `wake_decision` + `response_latency` + `still_following` (never phone-text rubric).
	if isHuddle {
		wakeDesc := "The character is not thinking right now. Do they stay silent, react before their activity ends, or leave it for later?"
		wakeCrit := map[string]string{
			"IGNORE": "Let it pass: talk not meant for them, a repeat, or something already answered.",
			"WAKE":   "They react now: someone speaking to them, a line that is part of what they are doing, personal interest, an emotional response, or urgency.",
			"DEFER":  "Leave until current activity ends.",
		}
		if pr != nil {
			if q, ok := pr.Questions["wake_decision"]; ok && len(q.Criteria) > 0 {
				wakeDesc, wakeCrit = q.Description, q.Criteria
			}
		}
		jevQuestions := map[string]any{
			"wake_decision": map[string]any{
				"type":         "choice",
				"instructions": joinRubricInstructions(rubricInstr, wakeDesc),
				"criteria":     wakeCrit,
			},
		}
		queuedReview, _ := payload["queuedReview"].(bool)
		var anchors []float64
		if !queuedReview && pr != nil && len(pr.LatencyAnchors) > 0 {
			scoreCrit := make([]map[string]any, 0, len(pr.LatencyAnchors))
			for _, a := range pr.LatencyAnchors {
				anchors = append(anchors, a.Minutes)
				scoreCrit = append(scoreCrit, map[string]any{"minutes": a.Minutes, "description": a.Description})
			}
			latDesc := strings.TrimSpace(pr.LatencyDescription)
			if latDesc == "" {
				latDesc = "How soon would they respond?"
			}
			jevQuestions["response_latency"] = map[string]any{
				"type":         "score",
				"instructions": joinRubricInstructions(rubricInstr, latDesc),
				"criteria":     scoreCrit,
			}
		}
		askStillFollowing := false
		if hasQuietIn {
			if pr != nil {
				if q, ok := pr.Questions["still_following"]; ok && len(q.Criteria) > 0 {
					askStillFollowing = true
					jevQuestions["still_following"] = map[string]any{
						"type":         "choice",
						"instructions": joinRubricInstructions(rubricInstr, q.Description),
						"criteria":     q.Criteria,
					}
				}
			}
		}
		wakeChoice := ""
		tunedOut := false
		var delayMS int64
		if ans, ju, route, handled, out := s.callDecisionQuestionsOutcome(dctx, charID, string(pb), jevQuestions); handled {
			prov := route.Provider
			if prov == "" {
				prov = s.decisionProviderName()
			}
			usedMdl := route.Model
			if usedMdl == "" {
				usedMdl = mdl
			}
			s.recordDecisionUsage(charID, prov, usedMdl, ju, !out.OK)
			if !out.OK {
				noteDecisionOutcome(charID, prov, out)
				return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "huddle decision failed: "+out.Reason)
			}
			decisionFailures.Note(charID, nil)
			wakeChoice = jevAnswerChoice(ans, "wake_decision")
			if len(anchors) > 0 && wakeChoice == "WAKE" {
				if rm, ok := ans["response_latency"].(map[string]any); ok {
					if sc, ok := rm["score"].(float64); ok {
						delayMS = perception.LatencyMS(sc, anchors, nil)
					}
				}
			}
			if askStillFollowing && jevAnswerChoice(ans, "still_following") == "TUNED_OUT" {
				tunedOut = true
			}
		} else {
			if s.llm == nil || bURL == "" || mdl == "" {
				return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "huddle decision fallback unavailable")
			}
			var sysBuf strings.Builder
			sysBuf.WriteString(joinRubricInstructions(rubricInstr, wakeDesc))
			sysBuf.WriteString("\nCriteria:\n")
			for ck, cv := range wakeCrit {
				fmt.Fprintf(&sysBuf, "- %s: %s\n", ck, cv)
			}
			sysBuf.WriteString(`Reply ONLY with JSON: {"wake_decision":"IGNORE"|"WAKE"|"DEFER","still_following":"FOLLOWING"|"TUNED_OUT"}.`)
			snap := decisionCB.Snapshot()
			raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
				{Role: "system", Content: sysBuf.String()},
				{Role: "user", Content: string(pb)},
			}, 80)
			if err != nil {
				reason := "unreachable"
				if isDecisionTimeoutErr(err) {
					reason = "timeout"
				} else {
					decisionCB.TripIf(snap, time.Now(), 0)
				}
				if decisionCB.IsCurrent(snap) {
					decisionFailures.Note(charID, &decisions.RunFailure{Error: err.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: s.decisionProviderName()})
				}
				return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "huddle decision failed: "+err.Error())
			}
			var parsed struct {
				WakeDecision   string `json:"wake_decision"`
				StillFollowing string `json:"still_following"`
			}
			if json.Unmarshal([]byte(stripCodeFences(raw)), &parsed) != nil {
				decisionCB.TripIf(snap, time.Now(), 0)
				if decisionCB.IsCurrent(snap) {
					decisionFailures.Note(charID, &decisions.RunFailure{Error: "invalid huddle JSON", At: time.Now().UnixMilli(), Reason: "bad_answer", Provider: s.decisionProviderName()})
				}
				return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "huddle decision invalid JSON")
			}
			c := strings.ToUpper(strings.TrimSpace(parsed.WakeDecision))
			if c != "IGNORE" && c != "WAKE" && c != "DEFER" {
				decisionCB.TripIf(snap, time.Now(), 0)
				if decisionCB.IsCurrent(snap) {
					decisionFailures.Note(charID, &decisions.RunFailure{Error: fmt.Sprintf("invalid wake_decision %q", c), At: time.Now().UnixMilli(), Reason: "bad_answer", Provider: s.decisionProviderName()})
				}
				return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "huddle decision invalid choice")
			}
			decisionCB.SuccessIf(snap)
			if decisionCB.IsCurrent(snap) {
				decisionFailures.Note(charID, nil)
			}
			wakeChoice = c
			if askStillFollowing && strings.EqualFold(strings.TrimSpace(parsed.StillFollowing), "TUNED_OUT") {
				tunedOut = true
			}
		}
		sk := s.canonicalSendSessionKey(charID, chatID)
		if tunedOut && wakeChoice != "WAKE" && s.msgSvc != nil {
			s.msgSvc.TuneOut(charID, sk)
		}
		switch wakeChoice {
		case "IGNORE":
			return GateVerdict{Choice: "IGNORE", TunedOut: tunedOut, Asleep: asleep, Reason: "huddle: IGNORE"}
		case "DEFER":
			mins := 5
			if hasTask && curTask.EndAtMS > simMS {
				mins = int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
			}
			return GateVerdict{Choice: "DEFER", DeferMinutes: mins, TunedOut: tunedOut, Asleep: asleep, Reason: "huddle: DEFER"}
		case "WAKE":
			return GateVerdict{Choice: "RESPOND", DelayMS: delayMS, Owed: byPlayer, Asleep: asleep, Reason: "huddle: WAKE"}
		default:
			return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "huddle decision unusable")
		}
	}

	// Branch 2: Phone texts (`direct:` / `group:`) use `perception/SKILL.md` reply/group rubric + `WeighReply`.
	scores := map[string]string{"need": "", "pull": "", "free": "", "spark": "", "duty": "NO"}
	reasonText := ""
	buildPhoneQ := func(key, fallbackDesc string, fallbackCrit map[string]string) map[string]any {
		desc, crit := fallbackDesc, fallbackCrit
		if pr != nil {
			if isGroup {
				if q, ok := pr.GroupQuestions[key]; ok && len(q.Criteria) > 0 {
					desc, crit = q.Description, q.Criteria
				} else if q, ok := pr.ReplyQuestions[key]; ok && len(q.Criteria) > 0 {
					desc, crit = q.Description, q.Criteria
				}
			} else if q, ok := pr.ReplyQuestions[key]; ok && len(q.Criteria) > 0 {
				desc, crit = q.Description, q.Criteria
			}
		}
		return map[string]any{"type": "choice", "instructions": desc, "criteria": crit}
	}
	phoneQuestions := map[string]any{
		"need": buildPhoneQ("need", "How much does the new text need from them?", map[string]string{
			"NOTHING": "Closing, ack, goodbye, sticker, or repeat needing no reply.",
			"TALK":    "Casual remark, joke, or chatter.",
			"ASK":     "Open question, request, or invitation.",
			"STUCK":   "Urgent/emergency where they cannot go on without this character.",
		}),
		"pull": buildPhoneQ("pull", "Who is the sender to this person?", map[string]string{
			"NONE":    "Stranger or someone avoided.",
			"SOME":    "Acquaintance, classmate, or colleague.",
			"FRIEND":  "Friend, teammate, or enjoyed rival.",
			"COMPELS": "Someone they drop things for.",
		}),
		"free": buildPhoneQ("free", "Could they use a phone right now?", map[string]string{
			"NO":   "Busy hands, lesson, job, or asleep.",
			"PEEK": "Quiet desk work or slow shift, can sneak a look.",
			"YES":  "Free right now.",
		}),
		"spark": buildPhoneQ("spark", "Does the new text touch something this person cares about?", map[string]string{
			"NO":     "Nothing special to them.",
			"SOME":   "A running joke, hobby, food, or liked topic.",
			"STRONG": "One of their great loves, fears, hopes, or sore spots.",
		}),
	}
	if isGroup {
		phoneQuestions["duty"] = buildPhoneQ("duty", "Are they on the job this group chat is part of right now?", map[string]string{
			"NO":  "Not on duty for this group.",
			"YES": "Staffing, working a shift, or on duty for this group.",
		})
	}
	if ans, ju, route, handled, out := s.callDecisionQuestionsOutcome(dctx, charID, string(pb), phoneQuestions); handled {
		prov := route.Provider
		if prov == "" {
			prov = s.decisionProviderName()
		}
		usedMdl := route.Model
		if usedMdl == "" {
			usedMdl = mdl
		}
		s.recordDecisionUsage(charID, prov, usedMdl, ju, !out.OK)
		if !out.OK {
			noteDecisionOutcome(charID, prov, out)
			return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "decision call failed: "+out.Reason)
		}
		decisionFailures.Note(charID, nil)
		for _, k := range []string{"need", "pull", "free", "spark", "duty"} {
			if c := jevAnswerChoice(ans, k); c != "" {
				scores[k] = c
			}
		}
	} else {
		if s.llm == nil || bURL == "" || mdl == "" {
			return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "decision fallback unavailable")
		}
		var sysBuf strings.Builder
		fmt.Fprintf(&sysBuf, "Score this incoming phone text for %s (group=%v, asleep=%v).\n", s.actorName(charID), isGroup, asleep)
		qKeys := []string{"need", "pull", "free", "spark"}
		if isGroup {
			qKeys = append(qKeys, "duty")
		}
		for _, k := range qKeys {
			qm := phoneQuestions[k].(map[string]any)
			fmt.Fprintf(&sysBuf, "\n%s: %s\n", k, qm["instructions"])
			for ck, cv := range qm["criteria"].(map[string]string) {
				fmt.Fprintf(&sysBuf, "- %s: %s\n", ck, cv)
			}
		}
		if isGroup {
			sysBuf.WriteString(`Reply ONLY with compact JSON: {"need":"NOTHING"|"TALK"|"ASK"|"STUCK","pull":"NONE"|"SOME"|"FRIEND"|"COMPELS","free":"NO"|"PEEK"|"YES","spark":"NO"|"SOME"|"STRONG","duty":"NO"|"YES","reason":"..."}.`)
		} else {
			sysBuf.WriteString(`Reply ONLY with compact JSON: {"need":"NOTHING"|"TALK"|"ASK"|"STUCK","pull":"NONE"|"SOME"|"FRIEND"|"COMPELS","free":"NO"|"PEEK"|"YES","spark":"NO"|"SOME"|"STRONG","reason":"..."}.`)
		}
		snap := decisionCB.Snapshot()
		raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
			{Role: "system", Content: sysBuf.String()},
			{Role: "user", Content: string(pb)},
		}, 180)
		if err != nil {
			reason := "unreachable"
			if isDecisionTimeoutErr(err) {
				reason = "timeout"
			} else {
				decisionCB.TripIf(snap, time.Now(), 0)
			}
			if decisionCB.IsCurrent(snap) {
				decisionFailures.Note(charID, &decisions.RunFailure{Error: err.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: s.decisionProviderName()})
			}
			return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "decision call failed: "+err.Error())
		}
		clean := stripCodeFences(raw)
		var parsed struct {
			Need   string `json:"need"`
			Pull   string `json:"pull"`
			Free   string `json:"free"`
			Spark  string `json:"spark"`
			Duty   string `json:"duty"`
			Reason string `json:"reason"`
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
		dutyBad := isGroup && !validDuty[nDuty]
		if uerr != nil || !validNeed[nNeed] || !validPull[nPull] || !validFree[nFree] || !validSpark[nSpark] || dutyBad {
			decisionCB.TripIf(snap, time.Now(), 0)
			if decisionCB.IsCurrent(snap) {
				decisionFailures.Note(charID, &decisions.RunFailure{Error: fmt.Sprintf("bad decision JSON answer: %q", clean), At: time.Now().UnixMilli(), Reason: "bad_answer", Provider: s.decisionProviderName()})
			}
			return groupOrQueueFallback(isGroup, taskPtr, simMS, asleep, isPlayerDirect, "invalid decision JSON")
		}
		decisionCB.SuccessIf(snap)
		if decisionCB.IsCurrent(snap) {
			decisionFailures.Note(charID, nil)
		}
		scores["need"] = nNeed
		scores["pull"] = nPull
		scores["free"] = nFree
		scores["spark"] = nSpark
		if isGroup {
			scores["duty"] = nDuty
		} else {
			scores["duty"] = "NO"
		}
		reasonText = parsed.Reason
	}

	habit := perception.HabitOrdinary
	weights := perception.DefaultReplyWeights()
	if pr != nil {
		habit = pr.Habit
		weights = pr.Weights
	}
	verdict := weighRubricScoresWith(scores, counts, taskPtr, simMS, isGroup, false, habit, weights)
	if reasonText != "" {
		verdict.Reason = reasonText + " (" + verdict.Reason + ")"
	}
	sk := s.canonicalSendSessionKey(charID, chatID)
	if verdict.Rests && !verdict.Owed && verdict.ClosesMS > 0 && s.perception != nil {
		s.perception.MarkLetGo(charID, sk, verdict.ClosesMS, verdict.ClosesHolds)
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
