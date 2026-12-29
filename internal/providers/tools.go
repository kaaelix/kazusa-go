package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
	trimmed := strings.TrimRight(baseURL, "/")
	endpoint := trimmed
	if !strings.HasSuffix(trimmed, "/chat/completions") {
		endpoint = trimmed + "/chat/completions"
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
				if nextConvo, summary, did := c.compactConvoToolSafe(ctx, baseURL, apiKey, model, convo, prefixLen, compact, tokBefore); did {
					convo = nextConvo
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

		payload := map[string]any{
			"model":      model,
			"messages":   convo,
			"max_tokens": maxTokens,
		}
		if tl := strings.ToLower(strings.TrimSpace(thinkingLevel)); tl != "" && tl != "off" && tl != "none" {
			payload["reasoning_effort"] = tl
		}
		if len(wireTools) > 0 && execTool != nil {
			payload["tools"] = wireTools
			payload["tool_choice"] = "auto"
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return out, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return out, err
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		if compact.OnModelCallStart != nil {
			compact.OnModelCallStart(turn)
		}
		callStart := time.Now()
		resp, err := c.http.Do(req)
		if err != nil {
			if compact.OnModelCallEnd != nil {
				compact.OnModelCallEnd(turn, 0, 0, time.Since(callStart).Milliseconds(), err)
			}
			return out, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			if compact.OnModelCallEnd != nil {
				compact.OnModelCallEnd(turn, 0, 0, time.Since(callStart).Milliseconds(), rerr)
			}
			return out, rerr
		}
		if resp.StatusCode >= 400 {
			herr := fmt.Errorf("provider HTTP %d: %s", resp.StatusCode, string(raw))
			if compact.OnModelCallEnd != nil {
				compact.OnModelCallEnd(turn, 0, 0, time.Since(callStart).Milliseconds(), herr)
			}
			return out, herr
		}

		var parsed struct {
			Choices []struct {
				Message struct {
					Role      string         `json:"role"`
					Content   *string        `json:"content"`
					ToolCalls []toolCallWire `json:"tool_calls"`
				} `json:"message"`
			} `json:"choices"`
			Usage struct {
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
			} `json:"usage"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			uerr := fmt.Errorf("decode response: %w", err)
			if compact.OnModelCallEnd != nil {
				compact.OnModelCallEnd(turn, 0, 0, time.Since(callStart).Milliseconds(), uerr)
			}
			return out, uerr
		}
		if compact.OnModelCallEnd != nil {
			compact.OnModelCallEnd(turn, parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens, time.Since(callStart).Milliseconds(), nil)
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
		if parsed.Usage.CostDetails != nil && parsed.Usage.CostDetails.UpstreamInferenceCost != nil {
			c := *parsed.Usage.CostDetails.UpstreamInferenceCost
			if parsed.Usage.Cost != nil {
				c += *parsed.Usage.Cost
			}
			out.Cost += c
			out.HasCost = true
		} else if parsed.Usage.Cost != nil {
			out.Cost += *parsed.Usage.Cost
			out.HasCost = true
		}
		if len(parsed.Choices) == 0 {
			return out, fmt.Errorf("provider returned empty choices")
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

		// Record assistant tool_calls turn and execute each tool.
		var contentVal any = text
		if text == "" {
			contentVal = nil
		}
		convo = append(convo, map[string]any{
			"role":       "assistant",
			"content":    contentVal,
			"tool_calls": msg.ToolCalls,
		})
		for _, tc := range msg.ToolCalls {
			res, terr := execTool(ctx, tc.Function.Name, tc.Function.Arguments)
			if terr != nil {
				res = "error: " + terr.Error()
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

func (c *Client) compactConvoToolSafe(
	ctx context.Context,
	baseURL, apiKey, model string,
	convo []map[string]any,
	prefixLen int,
	cfg CompactionConfig,
	tokBefore int,
) ([]map[string]any, string, bool) {
	splitIdx := findToolSafeSplitIndex(convo, prefixLen)
	if splitIdx < 0 {
		return convo, "", false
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
				txt := strings.TrimSpace(s)
				if len(txt) > 220 {
					txt = txt[:220] + "…"
				}
				fmt.Fprintf(&digest, "- Assistant: %s\n", txt)
			}
			if tcs, ok := m["tool_calls"].([]toolCallWire); ok {
				for _, tc := range tcs {
					args := strings.TrimSpace(tc.Function.Arguments)
					if len(args) > 160 {
						args = args[:160] + "…"
					}
					fmt.Fprintf(&digest, "- Tool call %s(%s)\n", tc.Function.Name, args)
				}
			}
		case "tool":
			res, _ := m["content"].(string)
			res = strings.TrimSpace(res)
			if len(res) > 240 {
				res = res[:240] + "…"
			}
			fmt.Fprintf(&digest, "  -> result: %s\n", res)
		}
	}
	summary := strings.TrimSpace(digest.String())
	if len(summary) > 3000 {
		summary = summary[:3000] + "\n…"
	}
	// Best-effort LLM compaction summary (falling back to deterministic tool digest).
	if baseURL != "" && model != "" && summary != "" {
		if llmSum, err := c.ChatCompletion(ctx, baseURL, apiKey, model, []ChatMessage{
			{Role: "system", Content: "Summarize the completed tool steps concisely in bullet points, preserving exact IDs, file paths, facts, and outcomes needed to continue the task."},
			{Role: "user", Content: summary},
		}, 384); err == nil && strings.TrimSpace(llmSum) != "" {
			summary = strings.TrimSpace(llmSum)
		}
	}
	next := make([]map[string]any, 0, prefixLen+1+(len(convo)-splitIdx))
	next = append(next, convo[:prefixLen]...)
	next = append(next, map[string]any{
		"role":    "user",
		"content": "[Compaction Summary of Earlier Steps in This Run]\n" + summary,
	})
	next = append(next, convo[splitIdx:]...)
	return next, summary, true
}
