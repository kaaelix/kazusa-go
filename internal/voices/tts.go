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
	Provider string `json:"provider"` // "irodori", "openrp", "elevenlabs"
	VoiceID  string `json:"voiceId"`
	Text     string `json:"text"`
}

func (c *Client) Speak(ctx context.Context, req SpeakRequest) ([]byte, string, error) {
	switch strings.ToLower(req.Provider) {
	case "elevenlabs":
		return c.speakElevenLabs(ctx, req.VoiceID, req.Text)
	default:
		return c.speakOpenAIStyle(ctx, req.VoiceID, req.Text)
	}
}

func (c *Client) speakOpenAIStyle(ctx context.Context, voiceID, text string) ([]byte, string, error) {
	payload, _ := json.Marshal(map[string]any{
		"input": text,
		"voice": voiceID,
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/audio/speech", bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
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

func (c *Client) speakElevenLabs(ctx context.Context, voiceID, text string) ([]byte, string, error) {
	if voiceID == "" {
		return nil, "", fmt.Errorf("voiceId is required for elevenlabs")
	}
	payload, _ := json.Marshal(map[string]any{
		"text":     text,
		"model_id": "eleven_multilingual_v2",
	})
	url := fmt.Sprintf("https://api.elevenlabs.io/v1/text-to-speech/%s", voiceID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("xi-api-key", c.apiKey)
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
