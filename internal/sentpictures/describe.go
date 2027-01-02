package sentpictures

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// DefaultDescribePrompt mirrors the default picture-description prompt used by Kazusa.
const DefaultDescribePrompt = "Describe what is shown in this image concisely and plainly in one or two short sentences. Do not use markdown, headings, or bullet points."

// VisionEndpoint describes an OpenAI-compatible chat/completions endpoint for image description.
type VisionEndpoint struct {
	BaseURL string
	APIKey  string
	Model   string
}

type describeFlight struct {
	done chan struct{}
	desc string
	err  error
}

// Describer generates and caches plain-text image descriptions using a configured vision model.
type Describer struct {
	Dir           string
	Cache         *DescriptionCache
	Resolve       func() (VisionEndpoint, bool)
	Client        *http.Client
	Prompt        string
	CaptionPrompt string
	PromptLoader  func() (prompt, captionPrompt string)
	flightMu      sync.Mutex
	inFlight      map[string]*describeFlight
}

func NewDescriber(dir string, resolve func() (VisionEndpoint, bool)) *Describer {
	return &Describer{
		Dir:      dir,
		Cache:    NewDescriptionCache(),
		Resolve:  resolve,
		Client:   &http.Client{Timeout: 60 * time.Second},
		Prompt:   DefaultDescribePrompt,
		inFlight: make(map[string]*describeFlight),
	}
}

// Describe returns a cached or newly generated plain description for a stored sent picture,
// deduplicating concurrent in-flight vision calls for the same (ref, caption) key.
func (d *Describer) Describe(ctx context.Context, ref Ref, caption string) (string, error) {
	if d == nil {
		return "", errors.New("describer not configured")
	}
	if d.Cache == nil {
		d.Cache = NewDescriptionCache()
	}
	if cached, ok := d.Cache.Get(ref, caption); ok {
		return cached, nil
	}
	flightKey := SentPictureName(ref) + "\x00" + strings.TrimSpace(caption)
	d.flightMu.Lock()
	if d.inFlight == nil {
		d.inFlight = make(map[string]*describeFlight)
	}
	if fl, active := d.inFlight[flightKey]; active {
		d.flightMu.Unlock()
		select {
		case <-fl.done:
			return fl.desc, fl.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	fl := &describeFlight{done: make(chan struct{})}
	d.inFlight[flightKey] = fl
	d.flightMu.Unlock()

	// Detach singleflight context so caller 1 cancelling never breaks caller 2 (`sent-pictures/register.ts:151-189`).
	jobCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	go func() {
		defer cancel()
		desc, err := d.describeUncached(jobCtx, ref, caption)
		fl.desc, fl.err = desc, err
		close(fl.done)
		d.flightMu.Lock()
		delete(d.inFlight, flightKey)
		d.flightMu.Unlock()
	}()
	select {
	case <-fl.done:
		return fl.desc, fl.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (d *Describer) describeUncached(ctx context.Context, ref Ref, caption string) (string, error) {
	if d.Resolve == nil {
		return "", errors.New("no vision model configured")
	}
	ep, ok := d.Resolve()
	if !ok || strings.TrimSpace(ep.BaseURL) == "" || strings.TrimSpace(ep.Model) == "" {
		return "", errors.New("no vision model available")
	}
	data, err := os.ReadFile(SentPictureFile(ref, d.Dir))
	if err != nil {
		return "", err
	}
	mime := SentPictureType(ref)
	if mime == "" {
		return "", errors.New("unsupported sent picture type")
	}
	prompt := d.Prompt
	captionPrompt := d.CaptionPrompt
	if d.PromptLoader != nil {
		if lp, lcp := d.PromptLoader(); strings.TrimSpace(lp) != "" || strings.TrimSpace(lcp) != "" {
			if strings.TrimSpace(lp) != "" {
				prompt = lp
			}
			if strings.TrimSpace(lcp) != "" {
				captionPrompt = lcp
			}
		}
	}
	if strings.TrimSpace(prompt) == "" {
		prompt = DefaultDescribePrompt
	}
	textPrompt := FormatDescribePrompt(prompt, captionPrompt, caption)
	b64 := base64.StdEncoding.EncodeToString(data)

	client := d.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	lowBase := strings.ToLower(ep.BaseURL)
	isAnthropic := strings.Contains(lowBase, "anthropic.com")
	if isAnthropic {
		payload := map[string]any{
			"model":      ep.Model,
			"max_tokens": 512,
			"messages": []map[string]any{{
				"role": "user",
				"content": []map[string]any{
					{"type": "image", "source": map[string]string{"type": "base64", "media_type": mime, "data": b64}},
					{"type": "text", "text": textPrompt},
				},
			}},
		}
		body, err := json.Marshal(payload)
		if err != nil {
			return "", err
		}
		endpoint := strings.TrimRight(ep.BaseURL, "/") + "/messages"
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return "", err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("anthropic-version", "2023-06-01")
		if ep.APIKey != "" {
			req.Header.Set("x-api-key", ep.APIKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", err
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", fmt.Errorf("anthropic vision HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var parsed struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			return "", err
		}
		var parts []string
		for _, c := range parsed.Content {
			if c.Type == "text" && strings.TrimSpace(c.Text) != "" {
				parts = append(parts, c.Text)
			}
		}
		desc := PlainDescription(strings.Join(parts, " "))
		if desc == "" {
			return "", errors.New("anthropic vision model returned empty description")
		}
		d.Cache.Set(ref, caption, desc)
		return desc, nil
	}

	dataURL := "data:" + mime + ";base64," + b64
	payload := map[string]any{
		"model":      ep.Model,
		"max_tokens": 512,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": textPrompt},
					{"type": "image_url", "image_url": map[string]string{"url": dataURL}},
				},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	endpoint := strings.TrimRight(ep.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if ep.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("vision API HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 {
		return "", errors.New("vision API returned no choices")
	}
	var contentText string
	switch c := parsed.Choices[0].Message.Content.(type) {
	case string:
		contentText = c
	case []any:
		var parts []string
		for _, item := range c {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok && strings.TrimSpace(t) != "" {
					parts = append(parts, t)
				}
			}
		}
		contentText = strings.Join(parts, " ")
	}
	desc := PlainDescription(contentText)
	if desc == "" {
		return "", errors.New("vision API returned empty description")
	}
	d.Cache.Set(ref, caption, desc)
	return desc, nil
}
