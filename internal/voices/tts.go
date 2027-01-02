package voices

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
		http:    &http.Client{Timeout: 60 * time.Second},
	}
}

type SpeakRequest struct {
	Provider       string         `json:"provider"` // "speechcpp", "openrp", "elevenlabs", "openai"
	Model          string         `json:"model,omitempty"`
	VoiceID        string         `json:"voiceId"`
	Text           string         `json:"text"`
	ResponseFormat string         `json:"-"`
	ExtraBody      map[string]any `json:"-"`
	Recording      []byte         `json:"-"`
	BaseURL        string         `json:"-"`
	APIKey         string         `json:"-"`
}

func (c *Client) Speak(ctx context.Context, req SpeakRequest) ([]byte, string, error) {
	switch strings.ToLower(req.Provider) {
	case "elevenlabs":
		return c.speakElevenLabs(ctx, req)
	case "google", "gemini":
		return c.speakGemini(ctx, req)
	default:
		return c.speakOpenAIStyle(ctx, req)
	}
}

func (c *Client) speakOpenAIStyle(ctx context.Context, req SpeakRequest) ([]byte, string, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = "tts-1"
	}
	bodyMap := map[string]any{
		"model": model,
		"input": req.Text,
	}
	if req.VoiceID != "" {
		bodyMap["voice"] = req.VoiceID
	}
	if req.ResponseFormat != "" {
		bodyMap["response_format"] = req.ResponseFormat
	}
	if len(req.Recording) > 0 {
		bodyMap["input_references"] = []map[string]any{{
			"type": "input_audio",
			"input_audio": map[string]any{
				"data": base64.StdEncoding.EncodeToString(req.Recording),
			},
		}}
	}
	for k, v := range req.ExtraBody {
		bodyMap[k] = v
	}
	payload, _ := json.Marshal(bodyMap)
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
	if apiKey != "" && apiKey != "local" {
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
		errTxt := string(data)
		if len(errTxt) > 300 {
			errTxt = errTxt[:300]
		}
		return nil, "", fmt.Errorf("tts HTTP %d: %s", resp.StatusCode, strings.TrimSpace(errTxt))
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
	if apiKey == "" {
		return nil, "", fmt.Errorf("elevenlabs API key is required")
	}
	bodyMap := map[string]any{
		"text":     req.Text,
		"model_id": modelID,
	}
	for k, v := range req.ExtraBody {
		bodyMap[k] = v
	}
	payload, _ := json.Marshal(bodyMap)
	endpoint := fmt.Sprintf("https://api.elevenlabs.io/v1/text-to-speech/%s", url.PathEscape(req.VoiceID))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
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
		errTxt := string(data)
		if len(errTxt) > 300 {
			errTxt = errTxt[:300]
		}
		return nil, "", fmt.Errorf("elevenlabs HTTP %d: %s", resp.StatusCode, strings.TrimSpace(errTxt))
	}
	ct := resp.Header.Get("Content-Type")
	if ct == "" {
		ct = "audio/mpeg"
	}
	return data, ct, nil
}

// speakGemini synthesizes speech via Google Gemini native audio `generateContent`
// (`responseModalities: ["AUDIO"]`), wrapping raw 24kHz PCM16 into a valid RIFF WAV.
func (c *Client) speakGemini(ctx context.Context, req SpeakRequest) ([]byte, string, error) {
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = "gemini-2.5-flash-preview-tts"
	}
	voice := strings.TrimSpace(req.VoiceID)
	if voice == "" {
		voice = "Kore"
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		apiKey = c.apiKey
	}
	if apiKey == "" {
		return nil, "", fmt.Errorf("google API key is required for Gemini TTS")
	}
	base := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/")
	if base == "" {
		base = "https://generativelanguage.googleapis.com/v1beta"
	}
	base = strings.TrimSuffix(base, "/openai")
	endpoint := fmt.Sprintf("%s/models/%s:generateContent", base, url.PathEscape(model))
	payload, _ := json.Marshal(map[string]any{
		"contents": []map[string]any{{
			"parts": []map[string]any{{"text": req.Text}},
		}},
		"generationConfig": map[string]any{
			"responseModalities": []string{"AUDIO"},
			"speechConfig": map[string]any{
				"voiceConfig": map[string]any{
					"prebuiltVoiceConfig": map[string]any{
						"voiceName": voice,
					},
				},
			},
		},
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, "", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", apiKey)
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("gemini tts HTTP %d: %s", resp.StatusCode, string(raw))
	}
	var parsed struct {
		Candidates []struct {
			Content struct {
				Parts []struct {
					InlineData *struct {
						MimeType string `json:"mimeType"`
						Data     string `json:"data"`
					} `json:"inlineData"`
				} `json:"parts"`
			} `json:"content"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, "", fmt.Errorf("decode gemini tts response: %w", err)
	}
	for _, cand := range parsed.Candidates {
		for _, p := range cand.Content.Parts {
			if p.InlineData != nil && p.InlineData.Data != "" {
				audioBytes, derr := base64.StdEncoding.DecodeString(p.InlineData.Data)
				if derr != nil {
					return nil, "", fmt.Errorf("decode gemini audio base64: %w", derr)
				}
				if IsWave(audioBytes) {
					return audioBytes, "audio/wav", nil
				}
				mime := strings.ToLower(p.InlineData.MimeType)
				if strings.Contains(mime, "mpeg") || strings.Contains(mime, "mp3") {
					return audioBytes, "audio/mpeg", nil
				}
				if strings.Contains(mime, "ogg") {
					return audioBytes, "audio/ogg", nil
				}
				// Default Gemini audio output is signed 16-bit little-endian mono PCM at 24kHz.
				return wrapPCM16MonoWAV(audioBytes, 24000), "audio/wav", nil
			}
		}
	}
	return nil, "", fmt.Errorf("gemini tts returned no audio data")
}

func wrapPCM16MonoWAV(pcm []byte, sampleRate uint32) []byte {
	const (
		numChannels   = 1
		bitsPerSample = 16
	)
	byteRate := sampleRate * numChannels * (bitsPerSample / 8)
	blockAlign := uint16(numChannels * (bitsPerSample / 8))
	dataLen := uint32(len(pcm))
	out := make([]byte, 44+len(pcm))
	copy(out[0:4], "RIFF")
	binary.LittleEndian.PutUint32(out[4:8], 36+dataLen)
	copy(out[8:12], "WAVE")
	copy(out[12:16], "fmt ")
	binary.LittleEndian.PutUint32(out[16:20], 16)
	binary.LittleEndian.PutUint16(out[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(out[22:24], numChannels)
	binary.LittleEndian.PutUint32(out[24:28], sampleRate)
	binary.LittleEndian.PutUint32(out[28:32], byteRate)
	binary.LittleEndian.PutUint16(out[32:34], blockAlign)
	binary.LittleEndian.PutUint16(out[34:36], bitsPerSample)
	copy(out[36:40], "data")
	binary.LittleEndian.PutUint32(out[40:44], dataLen)
	copy(out[44:], pcm)
	return out
}
