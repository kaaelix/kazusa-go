package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// ProviderSpec describes an OpenAI-compatible AI provider from the OpenClaw/Kazusa ecosystem.
type ProviderSpec struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	BaseURL      string `json:"baseUrl"`
	DefaultModel string `json:"defaultModel"`
}

// BuiltinCatalog mirrors the providers bundled in apps/kazusa/package.json + packages/client.
var BuiltinCatalog = map[string]ProviderSpec{
	"openrp":     {ID: "openrp", Name: "OpenRP", BaseURL: "https://openrp.ai/api/v1", DefaultModel: "openrp/default"},
	"openai":     {ID: "openai", Name: "OpenAI", BaseURL: "https://api.openai.com/v1", DefaultModel: "gpt-4o-mini"},
	"anthropic":  {ID: "anthropic", Name: "Anthropic", BaseURL: "https://api.anthropic.com/v1", DefaultModel: "claude-sonnet-4-5"},
	"google":     {ID: "google", Name: "Google Gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", DefaultModel: "gemini-2.5-flash"},
	"xai":        {ID: "xai", Name: "xAI", BaseURL: "https://api.x.ai/v1", DefaultModel: "grok-3-mini"},
	"typesafe":   {ID: "typesafe", Name: "TypeSafe (Jev)", BaseURL: "https://api.typesafe.ai/v1", DefaultModel: "jev-1.14.0"},
	"openrouter": {ID: "openrouter", Name: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1", DefaultModel: "deepseek/deepseek-chat"},
	"deepseek":   {ID: "deepseek", Name: "DeepSeek", BaseURL: "https://api.deepseek.com/v1", DefaultModel: "deepseek-chat"},
	"groq":       {ID: "groq", Name: "Groq", BaseURL: "https://api.groq.com/openai/v1", DefaultModel: "llama-3.3-70b-versatile"},
	"mistral":    {ID: "mistral", Name: "Mistral", BaseURL: "https://api.mistral.ai/v1", DefaultModel: "mistral-small-latest"},
	"fireworks":  {ID: "fireworks", Name: "Fireworks", BaseURL: "https://api.fireworks.ai/inference/v1", DefaultModel: "accounts/fireworks/models/llama-v3p3-70b-instruct"},
	"cerebras":   {ID: "cerebras", Name: "Cerebras", BaseURL: "https://api.cerebras.ai/v1", DefaultModel: "llama3.3-70b"},
	"deepinfra":  {ID: "deepinfra", Name: "DeepInfra", BaseURL: "https://api.deepinfra.com/v1/openai", DefaultModel: "meta-llama/Llama-3.3-70B-Instruct"},
	"moonshot":   {ID: "moonshot", Name: "Moonshot", BaseURL: "https://api.moonshot.cn/v1", DefaultModel: "moonshot-v1-8k"},
	"qwen":       {ID: "qwen", Name: "Qwen (DashScope)", BaseURL: "https://dashscope.aliyuncs.com/compatible-mode/v1", DefaultModel: "qwen-plus"},
	"novita":     {ID: "novita", Name: "Novita", BaseURL: "https://api.novita.ai/v3/openai", DefaultModel: "deepseek/deepseek-v3"},
	"chutes":     {ID: "chutes", Name: "Chutes", BaseURL: "https://llm.chutes.ai/v1", DefaultModel: "deepseek-ai/DeepSeek-V3"},
	"venice":     {ID: "venice", Name: "Venice", BaseURL: "https://api.venice.ai/api/v1", DefaultModel: "llama-3.3-70b"},
	"byteplus":   {ID: "byteplus", Name: "BytePlus", BaseURL: "https://ark.ap-southeast.bytepluses.com/api/v3", DefaultModel: "deepseek-v3"},
	"volcengine": {ID: "volcengine", Name: "Volcengine", BaseURL: "https://ark.cn-beijing.volces.com/api/v3", DefaultModel: "deepseek-v3"},
	"zai":        {ID: "zai", Name: "Z.AI", BaseURL: "https://api.z.ai/api/paas/v4", DefaultModel: "glm-4.5"},
	"together":   {ID: "together", Name: "Together", BaseURL: "https://api.together.xyz/v1", DefaultModel: "meta-llama/Llama-3.3-70B-Instruct-Turbo"},
	"ollama":     {ID: "ollama", Name: "Ollama (Local)", BaseURL: "http://127.0.0.1:11434/v1", DefaultModel: "llama3.2"},
	"lmstudio":   {ID: "lmstudio", Name: "LM Studio", BaseURL: "http://127.0.0.1:1234/v1", DefaultModel: "local-model"},
	"huggingface": {ID: "huggingface", Name: "Hugging Face", BaseURL: "https://router.huggingface.co/v1", DefaultModel: "meta-llama/Llama-3.3-70B-Instruct"},
}

type ChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Client handles OpenAI-compatible chat completions across all providers.
// Concurrency is governed solely by `perception.BrainSlots` (`maxConcurrentBrains` 1..200)
// matching `kazusa-ref/src/perception/brain-slots.ts` (never choked by a second hidden semaphore).
type Client struct {
	http *http.Client
}

func NewClient(_ int) *Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 256
	tr.MaxIdleConnsPerHost = 256
	// Keep idle sockets shorter than typical reverse-proxy keep-alive timeouts so POSTs don't hit stale EOF.
	tr.IdleConnTimeout = 15 * time.Second
	return &Client{
		http: &http.Client{
			// Per-request deadlines are governed by ctx (RunLimiter / caller timeout).
			Timeout:   0,
			Transport: tr,
		},
	}
}

func isRetryableTransportErr(ctx context.Context, err error) bool {
	if err == nil || ctx.Err() != nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "eof") ||
		strings.Contains(low, "connection reset by peer") ||
		strings.Contains(low, "broken pipe") ||
		strings.Contains(low, "use of closed network connection")
}

func isRetryableHTTPStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

func (c *Client) doPostJSONWithRetry(ctx context.Context, endpoint, apiKey string, body []byte) (int, []byte, error) {
	backoffs := []time.Duration{500 * time.Millisecond, 1500 * time.Millisecond}
	var lastStatus int
	var lastRaw []byte
	var lastErr error
	for attempt := 0; attempt <= len(backoffs); attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = err
			if attempt < len(backoffs) && isRetryableTransportErr(ctx, err) {
				select {
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				case <-time.After(backoffs[attempt]):
					continue
				}
			}
			return 0, nil, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			if attempt < len(backoffs) && isRetryableTransportErr(ctx, rerr) {
				select {
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				case <-time.After(backoffs[attempt]):
					continue
				}
			}
			return 0, nil, rerr
		}
		lastStatus, lastRaw, lastErr = resp.StatusCode, raw, nil
		if attempt < len(backoffs) && isRetryableHTTPStatus(resp.StatusCode) {
			select {
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			case <-time.After(backoffs[attempt]):
				continue
			}
		}
		return resp.StatusCode, raw, nil
	}
	return lastStatus, lastRaw, lastErr
}

func (c *Client) ChatCompletion(ctx context.Context, baseURL, apiKey, model string, messages []ChatMessage, maxTokens int) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	if maxTokens <= 0 {
		maxTokens = 1024
	}
	payload := map[string]any{
		"model":      model,
		"messages":   messages,
		"max_tokens": maxTokens,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}

	trimmed := strings.TrimRight(baseURL, "/")
	endpoint := trimmed
	if !strings.HasSuffix(trimmed, "/chat/completions") {
		endpoint = trimmed + "/chat/completions"
	}
	statusCode, raw, err := c.doPostJSONWithRetry(ctx, endpoint, apiKey, body)
	if err != nil {
		return "", err
	}
	if statusCode >= 400 {
		return "", fmt.Errorf("provider HTTP %d: %s", statusCode, string(raw))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("empty choices from provider")
	}
	return parsed.Choices[0].Message.Content, nil
}
