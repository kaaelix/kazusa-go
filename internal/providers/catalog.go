package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"strconv"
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
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	low := strings.ToLower(err.Error())
	return strings.Contains(low, "eof") ||
		strings.Contains(low, "connection reset by peer") ||
		strings.Contains(low, "broken pipe") ||
		strings.Contains(low, "use of closed network connection")
}

func isRetryableHTTPStatus(code int) bool {
	return code == http.StatusTooManyRequests ||
		code == http.StatusInternalServerError ||
		code == http.StatusBadGateway ||
		code == http.StatusServiceUnavailable ||
		code == http.StatusGatewayTimeout ||
		code == 529
}

func retryDelayWithHeader(base time.Duration, resp *http.Response) time.Duration {
	if resp != nil {
		if ra := strings.TrimSpace(resp.Header.Get("Retry-After")); ra != "" {
			if secs, err := strconv.ParseFloat(ra, 64); err == nil && secs >= 0 {
				d := time.Duration(secs * float64(time.Second))
				if d > 10*time.Second {
					d = 10 * time.Second
				}
				return d
			}
			if t, err := http.ParseTime(ra); err == nil {
				d := time.Until(t)
				if d < 0 {
					return 0
				}
				if d > 10*time.Second {
					d = 10 * time.Second
				}
				return d
			}
		}
	}
	// +/- 25% jitter to prevent thundering herd on concurrent retries.
	jitter := 0.75 + rand.Float64()*0.5
	return time.Duration(float64(base) * jitter)
}

func sanitizeProviderErrBody(raw []byte, apiKey string) string {
	s := strings.TrimSpace(string(raw))
	if apiKey != "" && len(apiKey) >= 6 {
		s = strings.ReplaceAll(s, apiKey, "[redacted]")
	}
	if r := []rune(s); len(r) > 400 {
		s = string(r[:400]) + "…"
	}
	return s
}

func appendEndpointPath(baseURL, suffix string) string {
	trimmed := strings.TrimSpace(baseURL)
	basePart, query, hasQ := strings.Cut(trimmed, "?")
	basePart = strings.TrimRight(basePart, "/")
	if !strings.HasSuffix(basePart, suffix) {
		basePart += suffix
	}
	if hasQ {
		return basePart + "?" + query
	}
	return basePart
}

func isAnthropicBaseURL(baseURL string) bool {
	return strings.Contains(strings.ToLower(baseURL), "api.anthropic.com")
}

func (c *Client) doPostJSONWithHeaders(ctx context.Context, endpoint string, headers map[string]string, body []byte) (int, []byte, error) {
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
		for k, v := range headers {
			if v != "" {
				req.Header.Set(k, v)
			}
		}
		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = err
			if attempt < len(backoffs) && isRetryableTransportErr(ctx, err) {
				select {
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				case <-time.After(retryDelayWithHeader(backoffs[attempt], nil)):
					continue
				}
			}
			return 0, nil, err
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if rerr != nil {
			lastErr = rerr
			if attempt < len(backoffs) && isRetryableTransportErr(ctx, rerr) {
				select {
				case <-ctx.Done():
					return 0, nil, ctx.Err()
				case <-time.After(retryDelayWithHeader(backoffs[attempt], nil)):
					continue
				}
			}
			return 0, nil, rerr
		}
		lastStatus, lastRaw, lastErr = resp.StatusCode, raw, nil
		if attempt < len(backoffs) && isRetryableHTTPStatus(resp.StatusCode) {
			delay := retryDelayWithHeader(backoffs[attempt], resp)
			select {
			case <-ctx.Done():
				return 0, nil, ctx.Err()
			case <-time.After(delay):
				continue
			}
		}
		return resp.StatusCode, raw, nil
	}
	return lastStatus, lastRaw, lastErr
}

func (c *Client) doPostJSONWithRetry(ctx context.Context, endpoint, apiKey string, body []byte) (int, []byte, error) {
	headers := map[string]string{}
	if apiKey != "" {
		headers["Authorization"] = "Bearer " + apiKey
	}
	return c.doPostJSONWithHeaders(ctx, endpoint, headers, body)
}

// doPostSSEWithHeaders posts a streaming request (`Accept: text/event-stream`).
// If the server replies with `text/event-stream` and status < 400, it streams every
// `event`/`data` frame to onEvent and returns (status, nil, true, err).
// If the server replies with JSON (or an HTTP error), it reads the body and returns
// (status, raw, false, err) so callers can decode JSON or handle errors seamlessly.
func (c *Client) doPostSSEWithHeaders(
	ctx context.Context,
	endpoint string,
	headers map[string]string,
	body []byte,
	onEvent func(eventType, data string),
) (int, []byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return 0, nil, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	for k, v := range headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, false, err
	}
	defer resp.Body.Close()
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	if resp.StatusCode >= 400 || !strings.Contains(ct, "text/event-stream") {
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		return resp.StatusCode, raw, false, rerr
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 2<<20)
	curEvent := ""
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			curEvent = ""
			return
		}
		payload := strings.Join(dataLines, "\n")
		ev := curEvent
		curEvent = ""
		dataLines = dataLines[:0]
		if payload != "" && onEvent != nil {
			onEvent(ev, payload)
		}
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(line[len("event:"):])
			continue
		}
		if strings.HasPrefix(line, "data:") {
			dataLines = append(dataLines, strings.TrimSpace(line[len("data:"):]))
		}
	}
	flush()
	if err := sc.Err(); err != nil {
		return resp.StatusCode, nil, true, err
	}
	return resp.StatusCode, nil, true, nil
}

func (c *Client) chatCompletionWithUsage(ctx context.Context, baseURL, apiKey, model string, messages []ChatMessage, maxTokens int) (string, int, int, error) {
	if err := ctx.Err(); err != nil {
		return "", 0, 0, err
	}
	if maxTokens <= 0 {
		maxTokens = 1024
	}
	if isAnthropicBaseURL(baseURL) {
		var sysParts []string
		msgs := make([]map[string]any, 0, len(messages))
		for _, m := range messages {
			if m.Role == "system" {
				if strings.TrimSpace(m.Content) != "" {
					sysParts = append(sysParts, m.Content)
				}
				continue
			}
			role := m.Role
			if role != "assistant" {
				role = "user"
			}
			msgs = append(msgs, map[string]any{"role": role, "content": m.Content})
		}
		payload := map[string]any{
			"model":      model,
			"max_tokens": maxTokens,
			"messages":   msgs,
		}
		if len(sysParts) > 0 {
			payload["system"] = strings.Join(sysParts, "\n\n")
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return "", 0, 0, err
		}
		endpoint := appendEndpointPath(baseURL, "/messages")
		headers := map[string]string{"anthropic-version": "2023-06-01"}
		if apiKey != "" {
			headers["x-api-key"] = apiKey
		}
		statusCode, raw, err := c.doPostJSONWithHeaders(ctx, endpoint, headers, body)
		if err != nil {
			return "", 0, 0, err
		}
		if statusCode >= 400 {
			return "", 0, 0, fmt.Errorf("provider HTTP %d: %s", statusCode, sanitizeProviderErrBody(raw, apiKey))
		}
		var ap struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Usage struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal(raw, &ap); err != nil {
			return "", 0, 0, fmt.Errorf("decode response: %w", err)
		}
		var sb strings.Builder
		for _, blk := range ap.Content {
			if blk.Type == "text" {
				sb.WriteString(blk.Text)
			}
		}
		return sb.String(), ap.Usage.InputTokens, ap.Usage.OutputTokens, nil
	}
	payload := map[string]any{
		"model":    model,
		"messages": messages,
	}
	setMaxTokensField(payload, model, maxTokens)
	body, err := json.Marshal(payload)
	if err != nil {
		return "", 0, 0, err
	}

	endpoint := appendEndpointPath(baseURL, "/chat/completions")
	statusCode, raw, err := c.doPostJSONWithRetry(ctx, endpoint, apiKey, body)
	if err != nil {
		return "", 0, 0, err
	}
	if statusCode >= 400 {
		return "", 0, 0, fmt.Errorf("provider HTTP %d: %s", statusCode, sanitizeProviderErrBody(raw, apiKey))
	}

	var parsed struct {
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", 0, 0, fmt.Errorf("decode response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens, fmt.Errorf("empty choices from provider")
	}
	txt := ""
	if parsed.Choices[0].Message.Content != nil {
		txt = *parsed.Choices[0].Message.Content
	}
	return txt, parsed.Usage.PromptTokens, parsed.Usage.CompletionTokens, nil
}

func setMaxTokensField(payload map[string]any, model string, maxTokens int) {
	low := strings.ToLower(strings.TrimSpace(model))
	if strings.HasPrefix(low, "o1") || strings.HasPrefix(low, "o3") || strings.HasPrefix(low, "o4") || strings.HasPrefix(low, "gpt-5") || strings.Contains(low, "/o1") || strings.Contains(low, "/o3") || strings.Contains(low, "/o4") || strings.Contains(low, "/gpt-5") {
		payload["max_completion_tokens"] = maxTokens
		return
	}
	payload["max_tokens"] = maxTokens
}

func (c *Client) ChatCompletion(ctx context.Context, baseURL, apiKey, model string, messages []ChatMessage, maxTokens int) (string, error) {
	txt, _, _, err := c.chatCompletionWithUsage(ctx, baseURL, apiKey, model, messages, maxTokens)
	return txt, err
}

// ChatCompletionNoReasoning mirrors kazusa-ref `llm.complete({ reasoning: "off" })`,
// disabling provider reasoning where supported and falling back cleanly if the endpoint rejects the field.
func (c *Client) ChatCompletionNoReasoning(ctx context.Context, baseURL, apiKey, model string, messages []ChatMessage, maxTokens int) (string, error) {
	if strings.Contains(strings.ToLower(baseURL), "api.anthropic.com") {
		txt, _, _, err := c.chatCompletionWithUsage(ctx, baseURL, apiKey, model, messages, maxTokens)
		return txt, err
	}
	payload := map[string]any{
		"model":    model,
		"messages": messages,
	}
	setMaxTokensField(payload, model, maxTokens)
	if strings.Contains(strings.ToLower(baseURL), "openrouter.ai") {
		payload["reasoning"] = map[string]any{"enabled": false}
	} else {
		payload["reasoning_effort"] = "none"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint := appendEndpointPath(baseURL, "/chat/completions")
	statusCode, raw, err := c.doPostJSONWithRetry(ctx, endpoint, apiKey, body)
	if err == nil && statusCode == 400 {
		// Retry once without reasoning hint for endpoints that reject unknown reasoning fields.
		txt, _, _, rErr := c.chatCompletionWithUsage(ctx, baseURL, apiKey, model, messages, maxTokens)
		return txt, rErr
	}
	if err != nil {
		return "", err
	}
	if statusCode >= 400 {
		return "", fmt.Errorf("provider HTTP %d: %s", statusCode, sanitizeProviderErrBody(raw, apiKey))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content *string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", fmt.Errorf("decode response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return "", fmt.Errorf("empty choices from provider")
	}
	if parsed.Choices[0].Message.Content == nil {
		return "", nil
	}
	return *parsed.Choices[0].Message.Content, nil
}
