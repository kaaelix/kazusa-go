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
	"os"
	"path/filepath"
	"strconv"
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

// callDecisionQuestions dispatches ALL rubric question batches (SystemOne `/systemone`,
// Google/OpenAI/OpenRouter `/decisions`, and catalog endpoints) uniformly through `decisions.Call`
// so refusal filtering, `AnswersAll` bounds validation, `takesObjects`, SSRF guard, and
// generation-snapshot circuit breaker (`past()`) apply consistently (`decisions/direct.ts` & `jev.ts`).
func (s *Server) callDecisionQuestions(ctx context.Context, agentID, stateText string, questions map[string]any) (map[string]any, jevUsageMeta, bool, error) {
	route, apiKey, useDecisionsCall, isJev := s.resolveDecisionRoute()
	if !useDecisionsCall && !isJev {
		return nil, jevUsageMeta{}, false, nil
	}
	if apiKey == "" && route.Own == "" {
		return nil, jevUsageMeta{}, true, fmt.Errorf("decision call failed: credentials-unavailable")
	}
	// Convert map[string]any questions to typed decisions.Batch and invoke decisions.Call.
	// Custom/self-hosted proxies (route.Own != "", e.g. sera /v1/systemone) expect `state` as a string
	// (`prefixText.slice`), whereas hosted TypeSafe endpoints accept structured JSON objects.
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
	// Local/custom servers without an API key still get dispatched when route.Own != "".
	callKey := apiKey
	if callKey == "" && route.Own != "" {
		callKey = providers.LocalKey
	}
	out := decisions.Call(ctx, jevHTTPClient, route, callKey, batch, decisionCB)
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
		errMsg := out.Reason
		if out.Why != "" {
			errMsg += " (" + out.Why + ")"
		}
		return nil, ju, true, fmt.Errorf("decision call failed: %s", errMsg)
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
	return ansMap, ju, true, nil
}

// loadPerceptionRubric reads and caches `perception/SKILL.md` by (agentID, path, mtime)
// matching `parsePerceptionSkill` in `context-engine/decision-context.ts:461-485`.
func (s *Server) loadPerceptionRubric(agentID string) *perception.PerceptionRubric {
	st := s.skillTextLoader(agentID)
	if st.CandidateRoots == nil {
		return nil
	}
	for _, root := range st.CandidateRoots() {
		p := filepath.Join(root, "perception", "SKILL.md")
		fi, err := os.Stat(p)
		if err != nil || fi.IsDir() {
			continue
		}
		mt := fi.ModTime().UnixNano()
		s.rubricCacheMu.Lock()
		if hit, ok := s.rubricCache[p]; ok && hit.mtime == mt {
			s.rubricCacheMu.Unlock()
			return hit.rubric.ForAgent(agentID)
		}
		s.rubricCacheMu.Unlock()

		raw, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		if pr, perr := perception.ParsePerceptionRubric(string(raw), ""); perr == nil {
			s.rubricCacheMu.Lock()
			if s.rubricCache == nil {
				s.rubricCache = make(map[string]cachedRubric)
			}
			s.rubricCache[p] = cachedRubric{path: p, mtime: mt, rubric: pr}
			s.rubricCacheMu.Unlock()
			return pr.ForAgent(agentID)
		}
	}
	return nil
}

func parseRetryAfterMS(hdr string) int64 {
	hdr = strings.TrimSpace(hdr)
	if hdr == "" {
		return 0
	}
	if secs, err := strconv.ParseFloat(hdr, 64); err == nil && secs > 0 {
		return int64(secs * 1000)
	}
	if t, err := http.ParseTime(hdr); err == nil {
		if d := time.Until(t); d > 0 {
			return d.Milliseconds()
		}
	}
	return 0
}

type jevHTTPError struct {
	Status       int
	Body         string
	RetryAfterMS int64
}

func (e *jevHTTPError) Error() string {
	return fmt.Sprintf("provider HTTP %d: %s", e.Status, e.Body)
}

func isNonTrippingDecisionErr(err error) bool {
	if err == nil {
		return true
	}
	if isDecisionTimeoutErr(err) {
		return true
	}
	if he, ok := err.(*jevHTTPError); ok {
		return he.Status == 400 || he.Status == 413 || he.Status == 422
	}
	return false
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

func callJevEvaluate(ctx context.Context, endpointURL, apiKey, model, stateText string, questions map[string]any) (map[string]any, jevUsageMeta, error) {
	// Standard multi-question TypeSafe SystemOne `/v1/systemone` format (`decisions/formats.ts:109-125`):
	// send `state` as a JSON object when valid JSON, never double-encoding it as a string.
	var stateVal any = stateText
	trimmedState := strings.TrimSpace(stateText)
	if len(trimmedState) > 0 && (trimmedState[0] == '{' || trimmedState[0] == '[') && json.Valid([]byte(trimmedState)) {
		stateVal = json.RawMessage(trimmedState)
	}
	bodyMap := map[string]any{
		"model":     model,
		"state":     stateVal,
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
		return nil, jevUsageMeta{}, &jevHTTPError{
			Status:       resp.StatusCode,
			Body:         strings.TrimSpace(string(raw)),
			RetryAfterMS: parseRetryAfterMS(resp.Header.Get("Retry-After")),
		}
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
	return s.decideAttentionAllocation(ctx, charID, chatID, "", senderName, text, simMS, cur, strings.HasPrefix(chatID, "group:") || strings.HasPrefix(chatID, "huddle:"), isPlayerDirect)
}

// decideAttentionAllocation evaluates `attention_allocation` (`IGNORE` | `STEER` | `QUEUE_NEXT` | `DEFER`)
// matching kazusa-ref `perception/perception.ts:2057,2154-2162` whenever a stimulus arrives while
// the character is mid-thought (`cur == nil`) or mid-speech (`cur != nil`).
func (s *Server) decideAttentionAllocation(ctx context.Context, charID, chatID, senderID, senderName, text string, simMS int64, cur *messaging.CurrentSpeech, isGroup bool, isPlayerDirect bool) GateVerdict {
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if s.llm == nil || bURL == "" || mdl == "" || !decisionCB.Allow(time.Now()) {
		if cur != nil && isPlayerDirect {
			return GateVerdict{Choice: "STEER", Owed: true, Reason: "direct player interruption (decision unavailable)"}
		}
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
	normalizeChoice := func(ch, reason string) GateVerdict {
		c := strings.ToUpper(strings.TrimSpace(ch))
		switch c {
		case "STEER":
			if cur == nil {
				return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: "mid-thought STEER -> QUEUE_NEXT (" + reason + ")"}
			}
			return GateVerdict{Choice: "STEER", Asleep: asleep, Reason: reason}
		case "IGNORE":
			return GateVerdict{Choice: "IGNORE", Asleep: asleep, Reason: reason}
		case "DEFER":
			return GateVerdict{Choice: "DEFER", DeferMinutes: deferMins, Asleep: asleep, Reason: reason}
		default:
			return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: reason}
		}
	}

	if ans, ju, handled, jerr := s.callDecisionQuestions(dctx, charID, string(pb), map[string]any{
		"attention_allocation": map[string]any{
			"type":         "choice",
			"instructions": rubricInstr + "\n\n" + qDesc,
			"criteria":     qCrit,
		},
	}); handled {
		_, _, _, _ = bURL, key, mdl, isGroup
		s.recordDecisionUsage(charID, s.decisionProviderName(), mdl, ju, jerr != nil)
		if jerr != nil {
			// decisions.Call already tripped decisionCB with generation snapshot + Retry-After.
			decisionFailures.Note(charID, &decisions.RunFailure{
				Error:    "Decision failed: " + jerr.Error(),
				At:       time.Now().UnixMilli(),
				Reason:   "transport",
				Provider: s.decisionProviderName(),
			})
			return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: "attention_allocation decision failed: " + jerr.Error()}
		}
		decisionCB.Success()
		decisionFailures.Note(charID, nil)
		return normalizeChoice(jevAnswerChoice(ans, "attention_allocation"), "attention_allocation")
	}

	var sysBuf strings.Builder
	if rubricInstr != "" {
		sysBuf.WriteString(rubricInstr)
		sysBuf.WriteString("\n\n")
	}
	fmt.Fprintf(&sysBuf,
		"%s Reply ONLY with compact JSON: {\"choice\":\"IGNORE\"|\"STEER\"|\"QUEUE_NEXT\"|\"DEFER\",\"reason\":\"...\"}.",
		qDesc,
	)
	raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
		{Role: "system", Content: sysBuf.String()},
		{Role: "user", Content: string(pb)},
	}, 100)
	if err != nil {
		if !isDecisionTimeoutErr(err) {
			decisionCB.Trip(time.Now(), 0)
		}
		return GateVerdict{Choice: "QUEUE_NEXT", Asleep: asleep, Reason: "attention_allocation call failed: " + err.Error()}
	}
	decisionCB.Success()
	clean := stripCodeFences(raw)
	var parsed struct {
		Choice string `json:"choice"`
		Reason string `json:"reason"`
	}
	if json.Unmarshal([]byte(clean), &parsed) == nil {
		return normalizeChoice(parsed.Choice, parsed.Reason)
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
	bURL, key, mdl := s.loadDecisionLLMConfig()
	if s.llm == nil || bURL == "" || mdl == "" || !decisionCB.Allow(time.Now()) {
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
	scores := map[string]string{"left": "NOTHING", "pull": "FRIEND", "free": "YES"}
	if ans, ju, handled, jerr := s.callDecisionQuestions(dctx, charID, string(pb), questions); handled {
		s.recordDecisionUsage(charID, s.decisionProviderName(), mdl, ju, jerr != nil)
		if jerr != nil {
			decisionFailures.Note(charID, &decisions.RunFailure{
				Error:    "Decision failed: " + jerr.Error(),
				At:       time.Now().UnixMilli(),
				Reason:   "transport",
				Provider: s.decisionProviderName(),
			})
			return silenceVerdict{Action: "LEAVE_IT"}
		}
		decisionCB.Success()
		decisionFailures.Note(charID, nil)
		for _, k := range []string{"left", "pull", "free"} {
			if c := jevAnswerChoice(ans, k); c != "" {
				scores[k] = c
			}
		}
	} else {
		sys := "This character sent the last text in a private chat and got no reply. Score ONLY with JSON: {\"left\":\"NOTHING\"|\"TALK\"|\"ASK\"|\"STUCK\",\"pull\":\"NONE\"|\"SOME\"|\"FRIEND\"|\"COMPELS\",\"free\":\"NO\"|\"PEEK\"|\"YES\"}."
		raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
			{Role: "system", Content: sys},
			{Role: "user", Content: string(pb)},
		}, 90)
		if err != nil {
			return silenceVerdict{Action: "LEAVE_IT"}
		}
		var parsed struct {
			Left string `json:"left"`
			Pull string `json:"pull"`
			Free string `json:"free"`
		}
		if json.Unmarshal([]byte(stripCodeFences(raw)), &parsed) != nil {
			return silenceVerdict{Action: "LEAVE_IT"}
		}
		scores["left"] = strings.ToUpper(strings.TrimSpace(parsed.Left))
		scores["pull"] = strings.ToUpper(strings.TrimSpace(parsed.Pull))
		scores["free"] = strings.ToUpper(strings.TrimSpace(parsed.Free))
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
	owed := real || (counts.Player && scores["need"] != "NOTHING")

	// Matches reply-score.ts:192-198: sleeping characters defer texts until morning/wake (never woken by texts).
	rv, ok := perception.WeighReply(scores, habit, counts, w)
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

// buildFullDecisionContext assembles rich decision state matching `context-engine/decision-context.ts:138-307`
// (recentChannelContext, conversations, phone.openChats, personalWiki, quietIn, currentActivity, structured incomingBundle).
func (s *Server) buildFullDecisionContext(charID, chatID, senderID, senderName, text string, simMS int64, hasTask bool, curTask taskman.ActiveTask) (map[string]any, perception.ReplyCounts, bool) {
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
	isHuddle := strings.HasPrefix(chatID, "huddle:")
	isGroup := strings.HasPrefix(chatID, "group:") || isHuddle
	chatKind := "direct"
	if isHuddle {
		chatKind = "huddle"
	} else if isGroup {
		chatKind = "group"
	}
	memberCount := 2
	if s.msgSvc != nil {
		if ms := s.msgSvc.MembersOf(chatID); len(ms) > 0 {
			memberCount = len(ms)
		}
	}
	names := contextengine.NamesOf(charID, s.actorName(charID), shortName, aliases)
	addressesYou := contextengine.AddressesThem(text, chatKind, memberCount, names)

	var recentCtx []string
	var personalWiki []string
	var conversations []map[string]any
	var openChats []map[string]any
	var quietIn map[string]any
	linesSinceYouSpoke := 0

	const groupTextWindowMS = int64(60 * 60_000)
	const recentWindowMS = int64(10 * 60_000)
	const channelCtxWindowMS = int64(4 * 3_600_000)

	counts := perception.ReplyCounts{
		Asleep: hasTask && curTask.Type == taskman.CatSleeping,
	}
	if s.msgSvc != nil {
		hist := s.msgSvc.GetChatHistory(chatID, charID, nil, 60)
		var lastSpokeAt int64
		var firstInChat int64
		for _, m := range hist.Messages {
			ts := m.Timestamp
			if ts == 0 && m.CreatedAt != nil {
				ts = *m.CreatedAt
			}
			if firstInChat == 0 || (ts > 0 && ts < firstInChat) {
				firstInChat = ts
			}
			if ts > 0 && simMS-ts <= channelCtxWindowMS {
				recentCtx = append(recentCtx, fmt.Sprintf("[%s] %s: %s", contextengine.FormatSimTime(ts), m.SenderName, m.Text))
			}
			if m.SenderID == charID && ts > lastSpokeAt {
				lastSpokeAt = ts
			}
		}
		if len(recentCtx) > 60 {
			recentCtx = recentCtx[len(recentCtx)-60:]
		}
		ownIn10m := 0
		for _, m := range hist.Messages {
			ts := m.Timestamp
			if ts == 0 && m.CreatedAt != nil {
				ts = *m.CreatedAt
			}
			if ts > lastSpokeAt && m.SenderID != charID {
				linesSinceYouSpoke++
			}
			winMS := groupTextWindowMS
			if !isGroup {
				winMS = int64(30 * 60_000)
			}
			if ts > 0 && simMS-ts <= winMS {
				counts.Texts++
			}
			if ts > 0 && simMS-ts <= recentWindowMS && m.SenderID == charID {
				ownIn10m++
			}
		}
		if lastSpokeAt > 0 && simMS >= lastSpokeAt {
			counts.HasAgo = true
			counts.Ago = float64(simMS-lastSpokeAt) / 60_000.0
		}
		if isHuddle && firstInChat > 0 && simMS >= firstInChat {
			quietMin := 0.0
			if lastSpokeAt > 0 {
				quietMin = float64(simMS-lastSpokeAt) / 60_000.0
			} else {
				quietMin = float64(simMS-firstInChat) / 60_000.0
			}
			quietIn = map[string]any{
				"conversation": chatID,
				"quietMinutes": math.Round(quietMin*10) / 10,
				"minutesIn":    math.Round((float64(simMS-firstInChat)/60_000.0)*10) / 10,
			}
		}
		live := 0
		for _, ch := range s.msgSvc.ListChats(charID, "") {
			cc := messaging.ClientChat(ch, charID)
			cid := cc.ID
			if cid == "" {
				continue
			}
			h := s.msgSvc.GetChatHistory(cid, charID, nil, 10)
			var lastTS, ownLast int64
			var lastFrom, newestText string
			sawSelf, sawOther := false, false
			unanswered := 0
			for _, hm := range h.Messages {
				hts := hm.Timestamp
				if hts == 0 && hm.CreatedAt != nil {
					hts = *hm.CreatedAt
				}
				if hts > lastTS {
					lastTS = hts
					lastFrom = hm.SenderName
					newestText = hm.Text
				}
				if hm.SenderID == charID {
					sawSelf = true
					if hts > ownLast {
						ownLast = hts
					}
				} else {
					sawOther = true
				}
			}
			for _, hm := range h.Messages {
				hts := hm.Timestamp
				if hts == 0 && hm.CreatedAt != nil {
					hts = *hm.CreatedAt
				}
				if hm.SenderID != charID && hts > ownLast {
					unanswered++
				}
			}
			if cid == chatID {
				var waitSince int64
				for _, hm := range h.Messages {
					hts := hm.Timestamp
					if hts == 0 && hm.CreatedAt != nil {
						hts = *hm.CreatedAt
					}
					if hm.SenderID != charID && hts > ownLast && (waitSince == 0 || hts < waitSince) {
						waitSince = hts
					}
				}
				conv := map[string]any{
					"channel":            cid,
					"kind":               ch.Kind,
					"title":              cc.Name,
					"members":            len(ch.Members),
					"unansweredMessages": unanswered,
					"waitingMinutes":     nil,
				}
				if ownLast > 0 && simMS >= ownLast {
					conv["youLastSpokeMinutesAgo"] = math.Round((float64(simMS-ownLast)/60_000.0)*10) / 10
				} else {
					conv["youLastSpokeMinutesAgo"] = nil
				}
				if waitSince > 0 && simMS >= waitSince {
					conv["waitingMinutes"] = math.Round((float64(simMS-waitSince)/60_000.0)*10) / 10
				}
				conversations = append(conversations, conv)
			}
			if ch.Kind == "direct" && cid != chatID && lastTS > 0 && simMS-lastTS <= recentWindowMS {
				live++
			}
			if ch.Kind == "direct" && lastTS > 0 && simMS-lastTS <= 24*3_600_000 && len(openChats) < 8 {
				openChats = append(openChats, map[string]any{
					"with":                        cc.Name,
					"thisIsTheChatWithTheNewText": cid == chatID,
					"textsSoFar":                  len(h.Messages),
					"bothHaveWritten":             sawSelf && sawOther,
					"lastTextFrom":                lastFrom,
					"minutesSinceLastText":        math.Round((math.Max(0, float64(simMS-lastTS))/60_000.0)*10) / 10,
					"newestText":                  newestText,
				})
			}
		}
		counts.Live = live
		if isGroup {
			counts.Group = &perception.GroupCounts{
				Named: addressesYou,
				Mine:  ownIn10m,
			}
		}
	} else if isGroup {
		counts.Group = &perception.GroupCounts{Named: addressesYou}
	}
	// Match identity.ts:isOutsider + decision-context.ts: `user:` and `guest:` senders are outsiders.
	if strings.HasPrefix(senderID, "user:") || strings.HasPrefix(senderID, "guest:") {
		counts.Outsider = true
	}
	// Match decision-sources.ts:165-168,219-239 + memory/register.ts:1082-1086:
	// skip recollection during mid-turn busy_thinking decisions, and use wiki-only
	// `recollections` (not full 2-pass episode scan + embeddings) when idle.
	if brainStatus == "idle" {
		limit := s.pluginContextConfig().DecisionWikiMaxArticles
		if limit <= 0 {
			limit = 5
		}
		var seeds []string
		if senderID != "" {
			seeds = []string{senderID}
		}
		personalWiki = s.recollectForDecision(charID, text, seeds, simMS, limit)
	}
	var curAct map[string]any
	if hasTask {
		counts.HasMinLeft = true
		counts.MinutesLeft = math.Max(0, float64(curTask.EndAtMS-simMS)/60_000.0)
		curAct = map[string]any{
			"type":             string(curTask.Type),
			"description":      curTask.Description,
			"elapsedMinutes":   math.Round((math.Max(0, float64(simMS-curTask.StartedAtMS))/60_000.0)*10) / 10,
			"remainingMinutes": math.Round((math.Max(0, float64(curTask.EndAtMS-simMS))/60_000.0)*10) / 10,
		}
	}
	var phoneObj map[string]any
	if len(openChats) > 0 {
		phoneObj = map[string]any{"openChats": openChats}
	}
	// Include recent `:tasks` ledger activity in decision context (`context-engine/decision-sources.ts`).
	if s.ledger != nil {
		for _, lr := range s.ledger.ReadRows(charID, "tasks", simMS-4*3_600_000, 12) {
			if strings.TrimSpace(lr.Text) != "" {
				recentCtx = append(recentCtx, fmt.Sprintf("[%s] (activity) %s", contextengine.FormatSimTime(lr.Timestamp), lr.Text))
			}
		}
	}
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
	var currentAttention string
	var pendingQueue []string
	queuedReview := false
	if s.store != nil {
		ps := perception.LoadPerceptionState(s.store, charID)
		if ps.Active != nil && strings.TrimSpace(ps.Active.Message) != "" {
			currentAttention = ps.Active.Message
		}
		for _, p := range ps.Pending {
			if strings.TrimSpace(p.Text) != "" {
				pendingQueue = append(pendingQueue, p.Text)
			}
		}
		if len(ps.Deliveries) > 0 {
			queuedReview = true
		}
	}
	payload, err := contextengine.AssembleDecisionContext(contextengine.DecisionContextRequest{
		AgentID:              charID,
		SimTimeMS:            simMS,
		BrainStatus:          brainStatus,
		Files:                files,
		CurrentAttention:     currentAttention,
		PendingQueue:         pendingQueue,
		QueuedReview:         queuedReview,
		RecentChannelContext: recentCtx,
		PersonalWiki:         personalWiki,
		Conversations:        conversations,
		Phone:                phoneObj,
		QuietIn:              quietIn,
		CurrentActivity:      curAct,
		StructuredIncoming: []map[string]any{{
			"kind":                       chatKind,
			"channel":                    chatID,
			"time":                       contextengine.FormatSimTime(simMS),
			"sender":                     senderName,
			"text":                       text,
			"addressesYou":               addressesYou,
			"linesFromThemSinceYouSpoke": linesSinceYouSpoke,
		}},
		Config: decBudget,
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

	bURL, key, mdl := s.loadDecisionLLMConfig()
	if s.llm == nil || bURL == "" || mdl == "" || !decisionCB.Allow(time.Now()) {
		if asleep {
			mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
			if mins < 1 {
				mins = 5
			}
			return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Owed: isPlayerDirect, Reason: "asleep (decision gate off/unavailable)"}
		}
		return GateVerdict{Choice: "RESPOND", Owed: isPlayerDirect, Reason: "decision gate bypassed (off/unavailable/circuit open)"}
	}

	payload, counts, hasQuietIn := s.buildFullDecisionContext(charID, chatID, senderID, senderName, text, simMS, hasTask, curTask)
	if payload == nil {
		return GateVerdict{Choice: "RESPOND", Owed: isPlayerDirect, Reason: "budget fallback"}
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

	// Branch 1: In-person Huddles use `wake_decision` + `still_following` (delayMs = 0), never phone-text rubric (`decision-context.ts:487-586`).
	if isHuddle {
		jevQuestions := map[string]any{
			"wake_decision": map[string]any{
				"type":         "choice",
				"instructions": rubricInstr + "\n\nThe character is not thinking right now. Do they stay silent, react before their activity ends, or leave it for later?",
				"criteria": map[string]string{
					"IGNORE": "Let it pass: talk not meant for them, a repeat, or something already answered.",
					"WAKE":   "They react now: someone speaking to them, a line that is part of what they are doing, personal interest, an emotional response, or urgency.",
					"DEFER":  "Leave until current activity ends.",
				},
			},
		}
		if pr != nil {
			if q, ok := pr.Questions["wake_decision"]; ok && len(q.Criteria) > 0 {
				jevQuestions["wake_decision"] = map[string]any{
					"type":         "choice",
					"instructions": rubricInstr + "\n\n" + q.Description,
					"criteria":     q.Criteria,
				}
			}
		}
		if hasQuietIn {
			sf := map[string]any{
				"type":         "choice",
				"instructions": rubricInstr + "\n\nThey have been quiet in quietIn.conversation. Are they still following it?",
				"criteria": map[string]string{
					"FOLLOWING": "They still want to listen or take part.",
					"TUNED_OUT": "They are done with it: bored, tired, occupied, or talk goes in circles.",
				},
			}
			if pr != nil {
				if q, ok := pr.Questions["still_following"]; ok && len(q.Criteria) > 0 {
					sf = map[string]any{
						"type":         "choice",
						"instructions": rubricInstr + "\n\n" + q.Description,
						"criteria":     q.Criteria,
					}
				}
			}
			jevQuestions["still_following"] = sf
		}
		wakeChoice := "WAKE"
		tunedOut := false
		if ans, ju, handled, jerr := s.callDecisionQuestions(dctx, charID, string(pb), jevQuestions); handled {
			s.recordDecisionUsage(charID, s.decisionProviderName(), mdl, ju, jerr != nil)
			if jerr != nil {
				decisionFailures.Note(charID, &decisions.RunFailure{
					Error:    "Decision failed: " + jerr.Error(),
					At:       time.Now().UnixMilli(),
					Reason:   "transport",
					Provider: s.decisionProviderName(),
				})
				return GateVerdict{Choice: "RESPOND", Owed: byPlayer, Reason: "huddle decision failed: " + jerr.Error()}
			}
			decisionCB.Success()
			decisionFailures.Note(charID, nil)
			if c := jevAnswerChoice(ans, "wake_decision"); c != "" {
				wakeChoice = c
			}
			if hasQuietIn && jevAnswerChoice(ans, "still_following") == "TUNED_OUT" {
				tunedOut = true
			}
		} else {
			sys := rubricInstr + "\n\nFor this in-person huddle, reply ONLY with JSON: {\"wake_decision\":\"IGNORE\"|\"WAKE\"|\"DEFER\",\"still_following\":\"FOLLOWING\"|\"TUNED_OUT\"}."
			raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
				{Role: "system", Content: sys},
				{Role: "user", Content: string(pb)},
			}, 80)
			if err != nil {
				return GateVerdict{Choice: "RESPOND", Owed: byPlayer, Reason: "huddle decision failed"}
			}
			var parsed struct {
				WakeDecision   string `json:"wake_decision"`
				StillFollowing string `json:"still_following"`
			}
			if json.Unmarshal([]byte(stripCodeFences(raw)), &parsed) == nil {
				if c := strings.ToUpper(strings.TrimSpace(parsed.WakeDecision)); c == "IGNORE" || c == "WAKE" || c == "DEFER" {
					wakeChoice = c
				}
				if hasQuietIn && strings.EqualFold(strings.TrimSpace(parsed.StillFollowing), "TUNED_OUT") {
					tunedOut = true
				}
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
		default:
			return GateVerdict{Choice: "RESPOND", DelayMS: 0, Owed: byPlayer, Asleep: asleep, Reason: "huddle: WAKE"}
		}
	}

	// Branch 2: Phone texts (`direct:` / `group:`) use `perception/SKILL.md` reply/group rubric + `WeighReply`.
	scores := map[string]string{"need": "TALK", "pull": "FRIEND", "free": "YES", "spark": "NO", "duty": "NO"}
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
	if ans, ju, handled, jerr := s.callDecisionQuestions(dctx, charID, string(pb), phoneQuestions); handled {
		s.recordDecisionUsage(charID, s.decisionProviderName(), mdl, ju, jerr != nil)
		if jerr != nil {
			// decisions.Call already tripped decisionCB with generation snapshot + Retry-After.
			reason := "unreachable"
			if isDecisionTimeoutErr(jerr) {
				reason = "timeout"
			} else if strings.Contains(jerr.Error(), "provider HTTP 5") {
				reason = "server_error"
			}
			prov := s.decisionProviderName()
			decisionFailures.Note(charID, &decisions.RunFailure{Error: jerr.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: prov})
			if asleep {
				mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
				if mins < 1 {
					mins = 5
				}
				return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Owed: isPlayerDirect, Reason: "asleep (decision call failed)"}
			}
			return GateVerdict{Choice: "RESPOND", Owed: isPlayerDirect, Reason: "decision call failed: " + jerr.Error()}
		}
		decisionCB.Success()
		decisionFailures.Note(charID, nil)
		for _, k := range []string{"need", "pull", "free", "spark", "duty"} {
			if c := jevAnswerChoice(ans, k); c != "" {
				scores[k] = c
			}
		}
	} else {
		var sysBuf strings.Builder
		if rubricInstr != "" {
			sysBuf.WriteString(rubricInstr)
			sysBuf.WriteString("\n\n")
		}
		fmt.Fprintf(&sysBuf,
			"Score this incoming phone text for %s (group=%v, asleep=%v) using the perception rubric. "+
				"Reply ONLY with compact JSON: "+
				"{\"need\":\"NOTHING\"|\"TALK\"|\"ASK\"|\"STUCK\",\"pull\":\"NONE\"|\"SOME\"|\"FRIEND\"|\"COMPELS\",\"free\":\"NO\"|\"PEEK\"|\"YES\",\"spark\":\"NO\"|\"SOME\"|\"STRONG\",\"duty\":\"NO\"|\"YES\",\"reason\":\"...\"}.",
			s.actorName(charID), isGroup, asleep,
		)
		raw, err := s.llm.ChatCompletion(dctx, bURL, key, mdl, []providers.ChatMessage{
			{Role: "system", Content: sysBuf.String()},
			{Role: "user", Content: string(pb)},
		}, 180)
		if err != nil {
			reason := "unreachable"
			if isDecisionTimeoutErr(err) {
				reason = "timeout"
			} else {
				decisionCB.Trip(time.Now(), 0)
			}
			decisionFailures.Note(charID, &decisions.RunFailure{Error: err.Error(), At: time.Now().UnixMilli(), Reason: reason, Provider: s.decisionProviderName()})
			if asleep {
				mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
				if mins < 1 {
					mins = 5
				}
				return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Owed: isPlayerDirect, Reason: "asleep (decision call failed)"}
			}
			return GateVerdict{Choice: "RESPOND", Owed: isPlayerDirect, Reason: "decision call failed: " + err.Error()}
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
		if uerr != nil || !validNeed[nNeed] || !validPull[nPull] || !validFree[nFree] || !validSpark[nSpark] || !validDuty[nDuty] {
			decisionFailures.Note(charID, &decisions.RunFailure{Error: fmt.Sprintf("bad decision JSON answer: %q", clean), At: time.Now().UnixMilli(), Reason: "bad_answer", Provider: s.decisionProviderName()})
			if asleep {
				mins := int(math.Ceil(float64(curTask.EndAtMS-simMS) / 60_000.0))
				if mins < 1 {
					mins = 5
				}
				return GateVerdict{Choice: "DEFER", DeferMinutes: mins, Asleep: true, Owed: isPlayerDirect, Reason: "asleep (invalid decision JSON)"}
			}
			return GateVerdict{Choice: "RESPOND", Owed: isPlayerDirect, Reason: "invalid decision JSON"}
		}
		decisionCB.Success()
		decisionFailures.Note(charID, nil)
		scores["need"] = nNeed
		scores["pull"] = nPull
		scores["free"] = nFree
		scores["spark"] = nSpark
		scores["duty"] = nDuty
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
