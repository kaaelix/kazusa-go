package voices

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

// Client calls external TTS APIs (Irodori-TTS, OpenRP Voice, or ElevenLabs)
// without holding audio models in local RAM.
type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

func NewClient(baseURL, apiKey string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		http:    &http.Client{Timeout: 30 * time.Second},
	}
}

type SpeakRequest struct {
	Provider string `json:"provider"` // "irodori", "openrp", "elevenlabs", "openai", "speech-cpp"
	Model    string `json:"model,omitempty"`
	VoiceID  string `json:"voiceId"`
	Text     string `json:"text"`
	BaseURL  string `json:"-"`
	APIKey   string `json:"-"`
}

func (c *Client) Speak(ctx context.Context, req SpeakRequest) ([]byte, string, error) {
	switch strings.ToLower(req.Provider) {
	case "elevenlabs":
		return c.speakElevenLabs(ctx, req)
	default:
		return c.speakOpenAIStyle(ctx, req)
	}
}

func (c *Client) speakOpenAIStyle(ctx context.Context, req SpeakRequest) ([]byte, string, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = "tts-1"
	}
	payload, _ := json.Marshal(map[string]any{
		"model": model,
		"input": req.Text,
		"voice": req.VoiceID,
	})
	base := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if base == "" {
		base = c.baseURL
	}
	endpoint := base + "/v1/audio/speech"
	if strings.HasSuffix(base, "/v1") {
		endpoint = base + "/audio/speech"
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		apiKey = c.apiKey
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("tts HTTP %d: %s", resp.StatusCode, string(data))
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "audio/mpeg"
	}
	return data, ct, nil
}

func (c *Client) speakElevenLabs(ctx context.Context, req SpeakRequest) ([]byte, string, error) {
	if req.VoiceID == "" {
		return nil, "", fmt.Errorf("voiceId is required for elevenlabs")
	}
	modelID := strings.TrimSpace(req.Model)
	if modelID == "" {
		modelID = "eleven_multilingual_v2"
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		apiKey = c.apiKey
	}
	payload, _ := json.Marshal(map[string]any{
		"text":     req.Text,
		"model_id": modelID,
	})
	url := fmt.Sprintf("https://api.elevenlabs.io/v1/text-to-speech/%s", req.VoiceID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("xi-api-key", apiKey)
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("elevenlabs HTTP %d: %s", resp.StatusCode, string(data))
	}
	return data, "audio/mpeg", nil
}
