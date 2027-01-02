package providers

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// ToolDef describes an OpenAI-compatible function tool schema.
type ToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// ToolCallLog records one executed tool invocation for brain trace visibility.
type ToolCallLog struct {
	Name   string `json:"name"`
	Args   string `json:"args"`
	Result string `json:"result"`
}

// MaxCompactionReserveRatio matches `openclaw/openclaw` `src/agents/agent-compaction-constants.ts`.
const MaxCompactionReserveRatio = 0.25

// ResolveEffectiveCompactionReserveTokens mirrors `resolveEffectiveCompactionReserveTokens`
// in `openclaw/openclaw` `src/agents/agent-compaction-constants.ts`.
func ResolveEffectiveCompactionReserveTokens(contextTokenBudget, reserveTokens int) int {
	if contextTokenBudget < 1 {
		contextTokenBudget = 1
	}
	if reserveTokens < 0 {
		reserveTokens = 0
	}
	maxReserve := int(float64(contextTokenBudget) * MaxCompactionReserveRatio)
	if reserveTokens > maxReserve {
		return maxReserve
	}
	return reserveTokens
}

// CompactionConfig configures OpenClaw-style mid-run safeguard compaction with
// tool-call/tool-result pair preservation (`openclaw/openclaw` `src/agents/compaction.ts`).
type CompactionConfig struct {
	ContextWindowTokens int
	ReserveTokens       int
	OnBeforeCompact     func(tokensBefore int)
	OnAfterCompact      func(tokensBefore, tokensAfter int, summary string)
	OnModelCallStart    func(turn int)
	OnModelCallEnd      func(turn int, promptToks, compToks int, durMS int64, err error)
	// Stream enables `stream: true` SSE requests with index-based tool_calls delta reassembly
	// (falling back seamlessly if a server answers with application/json).
	Stream      bool
	OnTextDelta func(delta string)
	// StopAfterTurn optionally ends the multi-turn tool loop early after a tool round completes.
	StopAfterTurn func(turn int, toolNames []string) bool
}

// ToolResult holds the final assistant reply plus all executed tool calls and token totals.
type ToolResult struct {
	Reply       string        `json:"reply"`
	ToolCalls   []ToolCallLog `json:"toolCalls,omitempty"`
	PromptToks  int           `json:"promptTokens"`
	CompToks    int           `json:"completionTokens"`
	CacheRead   int           `json:"cacheRead,omitempty"`
	CacheWrite  int           `json:"cacheWrite,omitempty"`
	Cost        float64       `json:"cost,omitempty"`
	HasCost     bool          `json:"hasCost,omitempty"`
	Compactions int           `json:"compactions,omitempty"`
}

type toolCallWire struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// ChatWithTools executes an OpenAI-compatible multi-turn tool-calling loop
// (up to maxTurns iterations) against baseURL using model.
func (c *Client) ChatWithTools(
	ctx context.Context,
	baseURL, apiKey, model string,
	messages []ChatMessage,
	tools []ToolDef,
	execTool func(ctx context.Context, name string, argsJSON string) (string, error),
	maxTokens int,
	maxTurns int,
) (ToolResult, error) {
	return c.ChatWithToolsThinking(ctx, baseURL, apiKey, model, messages, tools, execTool, maxTokens, maxTurns, "")
}

// ChatWithToolsThinking executes an OpenAI-compatible tool-calling loop with optional
// thinking/reasoning level (`low`/`medium`/`high`/`minimal`/`off`) matching `models/http.ts`.
func (c *Client) ChatWithToolsThinking(
	ctx context.Context,
	baseURL, apiKey, model string,
	messages []ChatMessage,
	tools []ToolDef,
	execTool func(ctx context.Context, name string, argsJSON string) (string, error),
	maxTokens int,
	maxTurns int,
	thinkingLevel string,
) (ToolResult, error) {
	return c.ChatWithToolsCompacting(ctx, baseURL, apiKey, model, messages, tools, execTool, maxTokens, maxTurns, thinkingLevel, CompactionConfig{})
}

// ChatWithToolsCompacting runs OpenClaw's multi-turn tool loop with safeguard mid-run
// compaction when active tool turns exceed `ContextWindowTokens - reserveTokens`.
type toolCallIDContextKey struct{}

// WithToolCallID attaches the provider tool_call id to ctx for downstream hooks & activity tracking.
func WithToolCallID(ctx context.Context, id string) context.Context {
	if id == "" {
		return ctx
	}
	return context.WithValue(ctx, toolCallIDContextKey{}, id)
}

// ToolCallIDFromContext retrieves the active provider tool_call id from ctx, if any.
func ToolCallIDFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if v, ok := ctx.Value(toolCallIDContextKey{}).(string); ok {
		return v
	}
	return ""
}

func (c *Client) ChatWithToolsCompacting(
	ctx context.Context,
	baseURL, apiKey, model string,
	messages []ChatMessage,
	tools []ToolDef,
	execTool func(ctx context.Context, name string, argsJSON string) (string, error),
	maxTokens int,
	maxTurns int,
	thinkingLevel string,
	compact CompactionConfig,
) (ToolResult, error) {
	if maxTokens <= 0 {
		maxTokens = 768
	}
	if maxTurns <= 0 {
		maxTurns = 4
	}
	endpoint := appendEndpointPath(baseURL, "/chat/completions")
	anthropic := isAnthropicBaseURL(baseURL)
	if anthropic {
		endpoint = appendEndpointPath(baseURL, "/messages")
	}

	convo := make([]map[string]any, 0, len(messages)+maxTurns*2)
	for _, m := range messages {
		convo = append(convo, map[string]any{"role": m.Role, "content": m.Content})
	}
	prefixLen := len(convo)
	wireTools := make([]map[string]any, 0, len(tools))
	for _, t := range tools {
		wireTools = append(wireTools, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        t.Name,
				"description": t.Description,
				"parameters":  t.Parameters,
			},
		})
	}

	var out ToolResult
	for turn := 0; turn < maxTurns; turn++ {
		if turn > 0 && compact.ContextWindowTokens > 0 && len(convo) > prefixLen+2 {
			reserve := compact.ReserveTokens
			if reserve <= 0 {
				reserve = maxTokens * 3
				if reserve < 2048 {
					reserve = 2048
				}
			}
			effReserve := ResolveEffectiveCompactionReserveTokens(compact.ContextWindowTokens, reserve)
			threshold := compact.ContextWindowTokens - effReserve
			if threshold < 2048 {
				threshold = 2048
			}
			if tokBefore := estimateConvoTokens(convo); tokBefore > threshold {
				if nextConvo, summary, pTok, cTok, did := c.compactConvoToolSafe(ctx, baseURL, apiKey, model, convo, prefixLen, compact, tokBefore); did {
					convo = nextConvo
					out.PromptToks += pTok
					out.CompToks += cTok
					out.Compactions++
					if compact.OnAfterCompact != nil {
						compact.OnAfterCompact(tokBefore, estimateConvoTokens(convo), summary)
					}
				}
			}
		}

		if err := ctx.Err(); err != nil {
			return out, err
		}

		var statusCode int
		var raw []byte
		var err error
		var streamedChoices []openAIChoiceWire
		var streamedUsage usageWire
		usedStream := false
		overflowRetried := false
		var callStart time.Time
		for {
			if anthropic {
				body, merr := buildAnthropicToolPayload(model, convo, tools, execTool != nil, maxTokens, thinkingLevel, compact.Stream)
				if merr != nil {
					return out, merr
				}
				if compact.OnModelCallStart != nil && !overflowRetried {
					compact.OnModelCallStart(turn)
				}
				callStart = time.Now()
				headers := map[string]string{"anthropic-version": "2023-06-01"}
				if apiKey != "" {
					headers["x-api-key"] = apiKey
				}
				if compact.Stream {
					acc := newAnthropicStreamAcc(compact.OnTextDelta)
					statusCode, raw, usedStream, err = c.doPostSSEWithHeaders(ctx, endpoint, headers, body, acc.onEvent)
					if usedStream {
						streamedChoices, streamedUsage = acc.finish()
					}
				} else {
					statusCode, raw, err = c.doPostJSONWithHeaders(ctx, endpoint, headers, body)
				}
			} else {
				payload := map[string]any{
					"model":    model,
					"messages": convo,
				}
				setMaxTokensField(payload, model, maxTokens)
				if tl := strings.ToLower(strings.TrimSpace(thinkingLevel)); tl != "" && tl != "off" && tl != "none" {
					payload["reasoning_effort"] = tl
				}
				if len(wireTools) > 0 && execTool != nil {
					payload["tools"] = wireTools
					payload["tool_choice"] = "auto"
				}
				if compact.Stream {
					payload["stream"] = true
					payload["stream_options"] = map[string]any{"include_usage": true}
				}
				body, merr := json.Marshal(payload)
				if merr != nil {
					return out, merr
				}
				if compact.OnModelCallStart != nil && !overflowRetried {
					compact.OnModelCallStart(turn)
				}
				callStart = time.Now()
				if compact.Stream {
					headers := map[string]string{}
					if apiKey != "" {
						headers["Authorization"] = "Bearer " + apiKey
					}
					acc := newOpenAIStreamAcc(compact.OnTextDelta)
					statusCode, raw, usedStream, err = c.doPostSSEWithHeaders(ctx, endpoint, headers, body, acc.onEvent)
					if usedStream {
						streamedChoices, streamedUsage = acc.finish()
					}
				} else {
					statusCode, raw, err = c.doPostJSONWithRetry(ctx, endpoint, apiKey, body)
				}
			}
			if err != nil {
				if compact.OnModelCallEnd != nil {
					compact.OnModelCallEnd(turn, 0, 0, time.Since(callStart).Milliseconds(), err)
				}
				return out, err
			}
			if statusCode >= 400 && statusCode < 500 && !overflowRetried && isContextOverflowBody(raw) && len(convo) > prefixLen+2 {
				overflowRetried = true
				tokBefore := estimateConvoTokens(convo)
				if nextConvo, summary, pTok, cTok, did := c.compactConvoToolSafe(ctx, baseURL, apiKey, model, convo, prefixLen, compact, tokBefore); did {
					convo = nextConvo
					out.PromptToks += pTok
					out.CompToks += cTok
					out.Compactions++
					if compact.OnAfterCompact != nil {
						compact.OnAfterCompact(tokBefore, estimateConvoTokens(convo), summary)
					}
					continue
				}
			}
			break
		}
		if statusCode >= 400 {
			herr := fmt.Errorf("provider HTTP %d: %s", statusCode, sanitizeProviderErrBody(raw, apiKey))
			if compact.OnModelCallEnd != nil {
				compact.OnModelCallEnd(turn, 0, 0, time.Since(callStart).Milliseconds(), herr)
			}
			return out, herr
		}

		var parsed struct {
			Choices []openAIChoiceWire `json:"choices"`
			Usage   usageWire          `json:"usage"`
		}
		if usedStream {
			parsed.Choices = streamedChoices
			parsed.Usage = streamedUsage
		} else if anthropic {
			var uerr error
			parsed.Choices, parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens, parsed.Usage.CacheReadInputTokens, parsed.Usage.CacheCreationInputTokens, uerr = parseAnthropicToolResponse(raw)
			if uerr != nil {
				if compact.OnModelCallEnd != nil {
					compact.OnModelCallEnd(turn, 0, 0, time.Since(callStart).Milliseconds(), uerr)
				}
				return out, uerr
			}
		} else if err := json.Unmarshal(raw, &parsed); err != nil {
			uerr := fmt.Errorf("decode response: %w", err)
			if compact.OnModelCallEnd != nil {
				compact.OnModelCallEnd(turn, 0, 0, time.Since(callStart).Milliseconds(), uerr)
			}
			return out, uerr
		}
		out.PromptToks += parsed.Usage.PromptTokens
		out.CompToks += parsed.Usage.CompletionTokens
		if parsed.Usage.PromptTokensDetails != nil && parsed.Usage.PromptTokensDetails.CachedTokens > 0 {
			out.CacheRead += parsed.Usage.PromptTokensDetails.CachedTokens
		} else if parsed.Usage.CacheReadInputTokens > 0 {
			out.CacheRead += parsed.Usage.CacheReadInputTokens
		}
		if parsed.Usage.CacheCreationInputTokens > 0 {
			out.CacheWrite += parsed.Usage.CacheCreationInputTokens
		}
		if parsed.Usage.Cost != nil {
			out.Cost += *parsed.Usage.Cost
			out.HasCost = true
		} else if parsed.Usage.CostDetails != nil && parsed.Usage.CostDetails.UpstreamInferenceCost != nil {
			out.Cost += *parsed.Usage.CostDetails.UpstreamInferenceCost
			out.HasCost = true
		}
		if len(parsed.Choices) == 0 {
			eerr := fmt.Errorf("provider returned empty choices")
			if compact.OnModelCallEnd != nil {
				compact.OnModelCallEnd(turn, parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens, time.Since(callStart).Milliseconds(), eerr)
			}
			return out, eerr
		}
		if compact.OnModelCallEnd != nil {
			compact.OnModelCallEnd(turn, parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens, time.Since(callStart).Milliseconds(), nil)
		}
		msg := parsed.Choices[0].Message
		text := ""
		if msg.Content != nil {
			text = *msg.Content
		}
		if len(msg.ToolCalls) == 0 || execTool == nil {
			out.Reply = text
			return out, nil
		}

		// Sanitize tool_calls: ensure unique non-empty ID, type="function", and valid JSON arguments.
		normalizedCalls := make([]toolCallWire, len(msg.ToolCalls))
		invalidArgs := make([]bool, len(msg.ToolCalls))
		for i, tc := range msg.ToolCalls {
			if strings.TrimSpace(tc.ID) == "" {
				tc.ID = fmt.Sprintf("call_%d_%d", turn, i)
			}
			if strings.TrimSpace(tc.Type) == "" {
				tc.Type = "function"
			}
			args := strings.TrimSpace(tc.Function.Arguments)
			if args == "" {
				tc.Function.Arguments = "{}"
			} else if !json.Valid([]byte(args)) {
				invalidArgs[i] = true
				tc.Function.Arguments = "{}"
			}
			normalizedCalls[i] = tc
		}

		// Record assistant tool_calls turn and execute each tool.
		var contentVal any = text
		if text == "" {
			contentVal = nil
		}
		convo = append(convo, map[string]any{
			"role":       "assistant",
			"content":    contentVal,
			"tool_calls": normalizedCalls,
		})
		turnToolNames := make([]string, 0, len(normalizedCalls))
		for i, tc := range normalizedCalls {
			turnToolNames = append(turnToolNames, tc.Function.Name)
			var res string
			if invalidArgs[i] {
				res = "error: malformed JSON arguments from model"
			} else {
				callCtx := WithToolCallID(ctx, tc.ID)
				var terr error
				res, terr = execTool(callCtx, tc.Function.Name, tc.Function.Arguments)
				if terr != nil {
					res = "error: " + terr.Error()
				}
			}
			out.ToolCalls = append(out.ToolCalls, ToolCallLog{
				Name:   tc.Function.Name,
				Args:   tc.Function.Arguments,
				Result: res,
			})
			convo = append(convo, map[string]any{
				"role":         "tool",
				"tool_call_id": tc.ID,
				"content":      res,
			})
		}
		if compact.StopAfterTurn != nil && compact.StopAfterTurn(turn, turnToolNames) {
			return out, nil
		}
	}
	return out, nil
}

func estimateConvoTokens(convo []map[string]any) int {
	chars := 0
	for _, m := range convo {
		if s, ok := m["content"].(string); ok {
			chars += len(s)
		}
		if tcs, ok := m["tool_calls"].([]toolCallWire); ok {
			for _, tc := range tcs {
				chars += len(tc.Function.Name) + len(tc.Function.Arguments) + 24
			}
		}
		chars += 16
	}
	return (chars + 3) / 4
}

// findToolSafeSplitIndex finds the split boundary in convo[prefixLen:] closest to
// keeping the newest tail while NEVER severing an assistant tool_calls entry from
// its subsequent tool result entries (matching OpenClaw `src/agents/compaction.ts`).
func findToolSafeSplitIndex(convo []map[string]any, prefixLen int) int {
	n := len(convo)
	if n <= prefixLen+2 {
		return -1
	}
	// Find valid group boundaries (start of each assistant/user message after prefixLen).
	var boundaries []int
	for i := prefixLen; i < n; i++ {
		role, _ := convo[i]["role"].(string)
		if role != "tool" {
			boundaries = append(boundaries, i)
		}
	}
	if len(boundaries) < 2 {
		return -1
	}
	// Keep the last 1-2 complete tool groups; compact everything before that boundary.
	keepIdx := boundaries[len(boundaries)-1]
	if len(boundaries) >= 3 {
		keepIdx = boundaries[len(boundaries)-2]
	}
	if keepIdx <= prefixLen {
		return -1
	}
	return keepIdx
}

func isContextOverflowBody(raw []byte) bool {
	low := strings.ToLower(string(raw))
	return strings.Contains(low, "context_length_exceeded") ||
		strings.Contains(low, "context length") ||
		strings.Contains(low, "maximum context") ||
		strings.Contains(low, "prompt is too long") ||
		strings.Contains(low, "token limit") ||
		strings.Contains(low, "too many tokens")
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "…"
}

type usageWire struct {
	PromptTokens             int `json:"prompt_tokens"`
	CompletionTokens         int `json:"completion_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	PromptTokensDetails      *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	Cost        *float64 `json:"cost"`
	CostDetails *struct {
		UpstreamInferenceCost *float64 `json:"upstream_inference_cost"`
	} `json:"cost_details"`
}

type streamToolCallAcc struct {
	id   string
	typ  string
	name string
	args strings.Builder
}

type openAIStreamAcc struct {
	onDelta func(string)
	text    strings.Builder
	calls   map[int]*streamToolCallAcc
	order   []int
	usage   usageWire
	hasAny  bool
}

func newOpenAIStreamAcc(onDelta func(string)) *openAIStreamAcc {
	return &openAIStreamAcc{onDelta: onDelta, calls: make(map[int]*streamToolCallAcc)}
}

func (a *openAIStreamAcc) onEvent(_, data string) {
	if data == "[DONE]" {
		return
	}
	var chunk struct {
		Choices []struct {
			Delta struct {
				Content   *string `json:"content"`
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
		Usage *usageWire `json:"usage"`
	}
	if json.Unmarshal([]byte(data), &chunk) != nil {
		return
	}
	if chunk.Usage != nil {
		a.usage = *chunk.Usage
	}
	for _, ch := range chunk.Choices {
		a.hasAny = true
		if ch.Delta.Content != nil && *ch.Delta.Content != "" {
			a.text.WriteString(*ch.Delta.Content)
			if a.onDelta != nil {
				a.onDelta(*ch.Delta.Content)
			}
		}
		for _, tc := range ch.Delta.ToolCalls {
			acc := a.calls[tc.Index]
			if acc == nil {
				acc = &streamToolCallAcc{typ: "function"}
				a.calls[tc.Index] = acc
				a.order = append(a.order, tc.Index)
			}
			if tc.ID != "" {
				acc.id = tc.ID
			}
			if tc.Type != "" {
				acc.typ = tc.Type
			}
			if tc.Function.Name != "" {
				acc.name += tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				acc.args.WriteString(tc.Function.Arguments)
			}
		}
	}
}

func (a *openAIStreamAcc) finish() ([]openAIChoiceWire, usageWire) {
	if !a.hasAny {
		return nil, a.usage
	}
	tcs := make([]toolCallWire, 0, len(a.order))
	for _, idx := range a.order {
		c := a.calls[idx]
		var tc toolCallWire
		tc.ID = c.id
		tc.Type = c.typ
		tc.Function.Name = c.name
		tc.Function.Arguments = c.args.String()
		tcs = append(tcs, tc)
	}
	txt := a.text.String()
	var ch openAIChoiceWire
	ch.Message.Role = "assistant"
	ch.Message.Content = &txt
	ch.Message.ToolCalls = tcs
	return []openAIChoiceWire{ch}, a.usage
}

type anthropicStreamAcc struct {
	onDelta func(string)
	text    strings.Builder
	calls   map[int]*streamToolCallAcc
	order   []int
	usage   usageWire
	hasAny  bool
}

func newAnthropicStreamAcc(onDelta func(string)) *anthropicStreamAcc {
	return &anthropicStreamAcc{onDelta: onDelta, calls: make(map[int]*streamToolCallAcc)}
}

func (a *anthropicStreamAcc) onEvent(eventType, data string) {
	var msg map[string]any
	if json.Unmarshal([]byte(data), &msg) != nil {
		return
	}
	if eventType == "" {
		eventType, _ = msg["type"].(string)
	}
	switch eventType {
	case "message_start":
		a.hasAny = true
		if m, ok := msg["message"].(map[string]any); ok {
			if u, ok := m["usage"].(map[string]any); ok {
				if v, ok := u["input_tokens"].(float64); ok {
					a.usage.PromptTokens = int(v)
				}
				if v, ok := u["cache_read_input_tokens"].(float64); ok {
					a.usage.CacheReadInputTokens = int(v)
				}
				if v, ok := u["cache_creation_input_tokens"].(float64); ok {
					a.usage.CacheCreationInputTokens = int(v)
				}
			}
		}
	case "content_block_start":
		a.hasAny = true
		idxF, _ := msg["index"].(float64)
		idx := int(idxF)
		if cb, ok := msg["content_block"].(map[string]any); ok {
			if cb["type"] == "tool_use" {
				acc := &streamToolCallAcc{typ: "function"}
				acc.id, _ = cb["id"].(string)
				acc.name, _ = cb["name"].(string)
				a.calls[idx] = acc
				a.order = append(a.order, idx)
			}
		}
	case "content_block_delta":
		a.hasAny = true
		idxF, _ := msg["index"].(float64)
		idx := int(idxF)
		if d, ok := msg["delta"].(map[string]any); ok {
			switch d["type"] {
			case "text_delta":
				if s, ok := d["text"].(string); ok && s != "" {
					a.text.WriteString(s)
					if a.onDelta != nil {
						a.onDelta(s)
					}
				}
			case "input_json_delta":
				if s, ok := d["partial_json"].(string); ok && s != "" {
					if acc := a.calls[idx]; acc != nil {
						acc.args.WriteString(s)
					}
				}
			}
		}
	case "message_delta":
		if u, ok := msg["usage"].(map[string]any); ok {
			if v, ok := u["output_tokens"].(float64); ok {
				a.usage.CompletionTokens = int(v)
			}
		}
	}
}

func (a *anthropicStreamAcc) finish() ([]openAIChoiceWire, usageWire) {
	if !a.hasAny {
		return nil, a.usage
	}
	tcs := make([]toolCallWire, 0, len(a.order))
	for _, idx := range a.order {
		c := a.calls[idx]
		var tc toolCallWire
		tc.ID = c.id
		tc.Type = c.typ
		tc.Function.Name = c.name
		if c.args.Len() > 0 {
			tc.Function.Arguments = c.args.String()
		} else {
			tc.Function.Arguments = "{}"
		}
		tcs = append(tcs, tc)
	}
	txt := a.text.String()
	var ch openAIChoiceWire
	ch.Message.Role = "assistant"
	ch.Message.Content = &txt
	ch.Message.ToolCalls = tcs
	return []openAIChoiceWire{ch}, a.usage
}

func buildAnthropicToolPayload(model string, convo []map[string]any, tools []ToolDef, includeTools bool, maxTokens int, thinkingLevel string, stream bool) ([]byte, error) {
	var sysParts []string
	msgs := make([]map[string]any, 0, len(convo))
	for _, m := range convo {
		role, _ := m["role"].(string)
		switch role {
		case "system":
			if s, ok := m["content"].(string); ok && strings.TrimSpace(s) != "" {
				sysParts = append(sysParts, s)
			}
		case "user":
			s, _ := m["content"].(string)
			msgs = append(msgs, map[string]any{"role": "user", "content": s})
		case "assistant":
			var blocks []map[string]any
			if s, ok := m["content"].(string); ok && s != "" {
				blocks = append(blocks, map[string]any{"type": "text", "text": s})
			}
			if tcs, ok := m["tool_calls"].([]toolCallWire); ok {
				for _, tc := range tcs {
					var inp any
					if json.Unmarshal([]byte(tc.Function.Arguments), &inp) != nil || inp == nil {
						inp = map[string]any{}
					}
					blocks = append(blocks, map[string]any{
						"type":  "tool_use",
						"id":    tc.ID,
						"name":  tc.Function.Name,
						"input": inp,
					})
				}
			}
			if len(blocks) > 0 {
				msgs = append(msgs, map[string]any{"role": "assistant", "content": blocks})
			}
		case "tool":
			id, _ := m["tool_call_id"].(string)
			res, _ := m["content"].(string)
			blk := map[string]any{
				"type":        "tool_result",
				"tool_use_id": id,
				"content":     res,
			}
			if strings.HasPrefix(res, "error: ") {
				blk["is_error"] = true
			}
			if len(msgs) > 0 && msgs[len(msgs)-1]["role"] == "user" {
				if arr, ok := msgs[len(msgs)-1]["content"].([]map[string]any); ok {
					msgs[len(msgs)-1]["content"] = append(arr, blk)
					continue
				}
			}
			msgs = append(msgs, map[string]any{"role": "user", "content": []map[string]any{blk}})
		}
	}
	payload := map[string]any{
		"model":      model,
		"max_tokens": maxTokens,
		"messages":   msgs,
	}
	if len(sysParts) > 0 {
		payload["system"] = strings.Join(sysParts, "\n\n")
	}
	if includeTools && len(tools) > 0 {
		at := make([]map[string]any, 0, len(tools))
		for _, t := range tools {
			at = append(at, map[string]any{
				"name":         t.Name,
				"description":  t.Description,
				"input_schema": t.Parameters,
			})
		}
		payload["tools"] = at
	}
	if stream {
		payload["stream"] = true
	}
	_ = thinkingLevel
	return json.Marshal(payload)
}

type openAIChoiceWire struct {
	Message struct {
		Role      string         `json:"role"`
		Content   *string        `json:"content"`
		ToolCalls []toolCallWire `json:"tool_calls"`
	} `json:"message"`
}

func parseAnthropicToolResponse(raw []byte) ([]openAIChoiceWire, int, int, int, int, error) {
	var ap struct {
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		Usage struct {
			InputTokens              int `json:"input_tokens"`
			OutputTokens             int `json:"output_tokens"`
			CacheReadInputTokens     int `json:"cache_read_input_tokens"`
			CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &ap); err != nil {
		return nil, 0, 0, 0, 0, fmt.Errorf("decode anthropic response: %w", err)
	}
	var sb strings.Builder
	var tcs []toolCallWire
	for _, blk := range ap.Content {
		switch blk.Type {
		case "text":
			sb.WriteString(blk.Text)
		case "tool_use":
			args := "{}"
			if len(blk.Input) > 0 {
				args = string(blk.Input)
			}
			var tc toolCallWire
			tc.ID = blk.ID
			tc.Type = "function"
			tc.Function.Name = blk.Name
			tc.Function.Arguments = args
			tcs = append(tcs, tc)
		}
	}
	txt := sb.String()
	var ch openAIChoiceWire
	ch.Message.Role = "assistant"
	ch.Message.Content = &txt
	ch.Message.ToolCalls = tcs
	return []openAIChoiceWire{ch}, ap.Usage.InputTokens, ap.Usage.OutputTokens, ap.Usage.CacheReadInputTokens, ap.Usage.CacheCreationInputTokens, nil
}

func (c *Client) compactConvoToolSafe(
	ctx context.Context,
	baseURL, apiKey, model string,
	convo []map[string]any,
	prefixLen int,
	cfg CompactionConfig,
	tokBefore int,
) ([]map[string]any, string, int, int, bool) {
	splitIdx := findToolSafeSplitIndex(convo, prefixLen)
	if splitIdx < 0 {
		return convo, "", 0, 0, false
	}
	if cfg.OnBeforeCompact != nil {
		cfg.OnBeforeCompact(tokBefore)
	}
	dropped := convo[prefixLen:splitIdx]
	var digest strings.Builder
	for _, m := range dropped {
		role, _ := m["role"].(string)
		switch role {
		case "assistant":
			if s, ok := m["content"].(string); ok && strings.TrimSpace(s) != "" {
				fmt.Fprintf(&digest, "- Assistant: %s\n", truncateRunes(strings.TrimSpace(s), 220))
			}
			if tcs, ok := m["tool_calls"].([]toolCallWire); ok {
				for _, tc := range tcs {
					fmt.Fprintf(&digest, "- Tool call %s(%s)\n", tc.Function.Name, truncateRunes(strings.TrimSpace(tc.Function.Arguments), 160))
				}
			}
		case "tool":
			res, _ := m["content"].(string)
			fmt.Fprintf(&digest, "  -> result: %s\n", truncateRunes(strings.TrimSpace(res), 240))
		}
	}
	summary := truncateRunes(strings.TrimSpace(digest.String()), 3000)
	var pTok, cTok int
	// Best-effort LLM compaction summary (falling back to deterministic tool digest).
	if baseURL != "" && model != "" && summary != "" {
		if llmSum, pt, ct, err := c.chatCompletionWithUsage(ctx, baseURL, apiKey, model, []ChatMessage{
			{Role: "system", Content: "Summarize the completed tool steps concisely in bullet points, preserving exact IDs, file paths, facts, and outcomes needed to continue the task."},
			{Role: "user", Content: summary},
		}, 384); err == nil && strings.TrimSpace(llmSum) != "" {
			summary = strings.TrimSpace(llmSum)
			pTok, cTok = pt, ct
		}
	}
	next := make([]map[string]any, 0, prefixLen+1+(len(convo)-splitIdx))
	next = append(next, convo[:prefixLen]...)
	next = append(next, map[string]any{
		"role":    "user",
		"content": "[Compaction Summary of Earlier Steps in This Run]\n" + summary,
	})
	next = append(next, convo[splitIdx:]...)
	return next, summary, pTok, cTok, true
}
