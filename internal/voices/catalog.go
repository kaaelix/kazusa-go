package voices

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// VoiceModelOption matches `VoiceModelOptionSchema` in `@kazusa/client` (`packages/client/src/index.ts:1329-1350`).
type VoiceModelOption struct {
	Ref               string   `json:"ref"`
	Provider          string   `json:"provider"`
	Name              string   `json:"name"`
	Available         bool     `json:"available"`
	UnavailableReason string   `json:"unavailableReason,omitempty"`
	Languages         []string `json:"languages,omitempty"`
	Presets           bool     `json:"presets"`
	Clone             bool     `json:"clone"`
	Describe          bool     `json:"describe"`
	Library           string   `json:"library,omitempty"`
	KeptAs            string   `json:"keptAs,omitempty"`
}

// FetchElevenLabsModels mirrors `elevenLabsModels` in `kazusa-ref/src/voices/elevenlabs.ts:50-64`.
func FetchElevenLabsModels(ctx context.Context, apiKey string, client *http.Client) ([]SpeechModel, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("elevenlabs API key required")
	}
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.elevenlabs.io/v1/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("xi-api-key", apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ElevenLabs answered %d", resp.StatusCode)
	}
	var raw []map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	out := make([]SpeechModel, 0, len(raw))
	for _, m := range raw {
		if can, _ := m["can_do_text_to_speech"].(bool); !can {
			continue
		}
		id, _ := m["model_id"].(string)
		if id == "" {
			continue
		}
		name, _ := m["name"].(string)
		if name == "" {
			name = id
		}
		langs := make([]string, 0)
		if rawLangs, ok := m["languages"].([]any); ok {
			for _, rl := range rawLangs {
				if lm, ok := rl.(map[string]any); ok {
					if lid, ok := lm["language_id"].(string); ok && lid != "" {
						langs = append(langs, lid)
					}
				}
			}
		}
		out = append(out, SpeechModel{ID: id, Name: name, Languages: langs})
	}
	return out, nil
}

// FetchOpenRPSpeechModels mirrors `openRpSpeechModels` in `kazusa-ref/src/voices/openrp.ts:33-65`.
func FetchOpenRPSpeechModels(ctx context.Context, client *http.Client) ([]SpeechModel, error) {
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://openrp.ai/api/v1/models", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("OpenRP answered %d", resp.StatusCode)
	}
	var parsed struct {
		Data []struct {
			ID           string `json:"id"`
			Name         string `json:"name"`
			Architecture struct {
				InputModalities  []string `json:"input_modalities"`
				OutputModalities []string `json:"output_modalities"`
			} `json:"architecture"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	has := func(ss []string, want string) bool {
		for _, s := range ss {
			if s == want {
				return true
			}
		}
		return false
	}
	out := make([]SpeechModel, 0)
	for _, row := range parsed.Data {
		if row.ID == "" || !has(row.Architecture.OutputModalities, "audio") {
			continue
		}
		name := row.Name
		if name == "" {
			name = row.ID
		}
		out = append(out, SpeechModel{
			ID:        row.ID,
			Name:      name,
			Languages: []string{},
			Clone:     has(row.Architecture.InputModalities, "audio"),
		})
	}
	return out, nil
}

// SpeechCppModel mirrors `CatalogModel` in `kazusa-ref/src/voices/speech-cpp.ts:16-22`.
type SpeechCppModel struct {
	Name      string   `json:"name"`
	Languages []string `json:"languages"`
	Clone     bool     `json:"clone"`
}

// FetchSpeechCppModels queries a configured local/remote `speech.cpp` server.
func FetchSpeechCppModels(ctx context.Context, address, apiKey string, client *http.Client) ([]SpeechCppModel, error) {
	base := strings.TrimRight(strings.TrimSpace(address), "/")
	base = strings.TrimSuffix(base, "/v1")
	if base == "" {
		return nil, fmt.Errorf("speechcpp address required")
	}
	if client == nil {
		client = &http.Client{Timeout: 4 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/speech/models", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("speechcpp answered %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var parsed struct {
		Catalog struct {
			Models []struct {
				Name       string   `json:"name"`
				Task       string   `json:"task"`
				Languages  []string `json:"languages"`
				VoiceFiles bool     `json:"voice_files"`
				Files      []struct {
					Fetched bool `json:"fetched"`
				} `json:"files"`
			} `json:"models"`
		} `json:"catalog"`
		Models []struct {
			Name      string   `json:"name"`
			Fetched   bool     `json:"fetched"`
			Languages []string `json:"languages"`
			Clone     bool     `json:"clone"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([]SpeechCppModel, 0, len(parsed.Catalog.Models)+len(parsed.Models))
	for _, m := range parsed.Catalog.Models {
		if m.Name == "" || (m.Task != "" && m.Task != "synthesis") {
			continue
		}
		if len(m.Files) > 0 {
			fetched := false
			for _, f := range m.Files {
				if f.Fetched {
					fetched = true
					break
				}
			}
			if !fetched {
				continue
			}
		}
		langs := m.Languages
		if langs == nil {
			langs = []string{}
		}
		out = append(out, SpeechCppModel{Name: m.Name, Languages: langs, Clone: m.VoiceFiles})
	}
	if len(out) == 0 {
		for _, m := range parsed.Models {
			if m.Name == "" {
				continue
			}
			langs := m.Languages
			if langs == nil {
				langs = []string{}
			}
			out = append(out, SpeechCppModel{Name: m.Name, Languages: langs, Clone: m.Clone})
		}
	}
	return out, nil
}

// FetchElevenLabsVoices lists the account's voices from ElevenLabs `/v1/voices` (`voices/elevenlabs.ts`).
func FetchElevenLabsVoices(ctx context.Context, apiKey string, client *http.Client) ([]VoiceOption, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("elevenlabs API key required")
	}
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.elevenlabs.io/v1/voices", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("xi-api-key", apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ElevenLabs /v1/voices answered %d", resp.StatusCode)
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var parsed struct {
		Voices []struct {
			VoiceID     string            `json:"voice_id"`
			Name        string            `json:"name"`
			Description string            `json:"description"`
			Labels      map[string]string `json:"labels"`
		} `json:"voices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([]VoiceOption, 0, len(parsed.Voices))
	for _, v := range parsed.Voices {
		if strings.TrimSpace(v.VoiceID) == "" {
			continue
		}
		name := strings.TrimSpace(v.Name)
		if name == "" {
			name = v.VoiceID
		}
		out = append(out, VoiceOption{
			ID:          v.VoiceID,
			Name:        name,
			Language:    strings.TrimSpace(v.Labels["language"]),
			Description: strings.TrimSpace(v.Description),
			Gender:      strings.TrimSpace(v.Labels["gender"]),
			Age:         strings.TrimSpace(v.Labels["age"]),
			Accent:      strings.TrimSpace(v.Labels["accent"]),
		})
	}
	return out, nil
}

// AddSpeechCppVoice uploads a character's `reference.wav` to speech.cpp `POST /speech/voices`
// matching kazusa-ref `voices/speech-cpp.ts:200-227`. Returns the voice identifier the server
// expects on `/v1/audio/speech` (`voice_id`/`id` if returned in JSON, else `voiceName`).
func AddSpeechCppVoice(ctx context.Context, address, voiceName string, wav []byte, apiKey string, client *http.Client) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(address), "/")
	base = strings.TrimSuffix(base, "/v1")
	if base == "" || voiceName == "" || len(wav) == 0 {
		return "", fmt.Errorf("speechcpp address, voiceName, and wav required")
	}
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("task", "synthesis")
	_ = mw.WriteField("name", voiceName)
	partHeader := make(textproto.MIMEHeader)
	partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s.wav"`, voiceName))
	partHeader.Set("Content-Type", "audio/wav")
	fw, err := mw.CreatePart(partHeader)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(wav); err != nil {
		return "", err
	}
	if err := mw.Close(); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/speech/voices", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if apiKey != "" && apiKey != "local" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var parsed struct {
			VoiceID string `json:"voice_id"`
			ID      string `json:"id"`
		}
		if json.Unmarshal(body, &parsed) == nil {
			if vid := strings.TrimSpace(parsed.VoiceID); vid != "" {
				return vid, nil
			}
			if vid := strings.TrimSpace(parsed.ID); vid != "" {
				return vid, nil
			}
		}
		return voiceName, nil
	}
	if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(body), "is already a voice") {
		return voiceName, nil
	}
	errTxt := strings.TrimSpace(string(body))
	if len(errTxt) > 300 {
		errTxt = errTxt[:300]
	}
	return "", fmt.Errorf("speech.cpp refused the recording (%d): %s", resp.StatusCode, errTxt)
}

// ReadRecordingInfo returns a character's saved `reference.wav` bytes and metadata for `VoiceResponseSchema`.
func ReadRecordingInfo(ws string) (data []byte, meta RecordingMeta, seconds float64, savedISO string, ok bool) {
	refPath := voiceRefPath(ws)
	fi, err := os.Stat(refPath)
	if err != nil {
		return nil, RecordingMeta{}, 0, "", false
	}
	raw, err := os.ReadFile(refPath)
	if err != nil || len(raw) == 0 {
		return nil, RecordingMeta{}, 0, "", false
	}
	vf, _ := ReadVoiceProfile(ws)
	if vf.Recording != nil {
		meta = *vf.Recording
	}
	if meta.Source == "" {
		meta.Source = "recording"
	}
	sec := math.Round(WaveSeconds(raw)*10) / 10
	return raw, meta, sec, fi.ModTime().UTC().Format(time.RFC3339), true
}

// OpenAIVoices returns the built-in OpenAI TTS preset voice list (`voices/register.ts:652`).
func OpenAIVoices() []VoiceOption {
	names := []string{"alloy", "ash", "ballad", "coral", "echo", "fable", "nova", "onyx", "sage", "shimmer", "verse"}
	out := make([]VoiceOption, len(names))
	for i, n := range names {
		out[i] = VoiceOption{ID: n, Name: n}
	}
	return out
}

// GeminiVoices returns Google Gemini native TTS prebuilt voice presets.
func GeminiVoices() []VoiceOption {
	names := []string{
		"Zephyr", "Puck", "Charon", "Kore", "Fenrir", "Leda", "Orus", "Aoede",
		"Callirrhoe", "Autonoe", "Enceladus", "Iapetus", "Umbriel", "Algieba",
		"Despina", "Erinome", "Algenib", "Rasalgethi", "Laomedeia", "Achernar",
		"Alnilam", "Schedar", "Gacrux", "Pulcherrima", "Achird", "Zubenelgenubi",
		"Vindemiatrix", "Sadachbia", "Sadaltager", "Sulafat",
	}
	out := make([]VoiceOption, len(names))
	for i, n := range names {
		out[i] = VoiceOption{ID: n, Name: n}
	}
	return out
}

// FetchOpenRPVoice mirrors `openRpVoice` in kazusa-ref `voices/openrp.ts:71-82`.
func FetchOpenRPVoice(ctx context.Context, model, id string, client *http.Client) (*VoiceOption, error) {
	if strings.TrimSpace(id) == "" {
		return nil, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	u := fmt.Sprintf("https://openrp.ai/api/v1/audio/voices/%s?model=%s", url.PathEscape(id), url.QueryEscape(model))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, nil
	}
	var parsed struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&parsed); err != nil {
		return nil, err
	}
	name := strings.TrimSpace(parsed.Name)
	if name == "" {
		name = id
	}
	return &VoiceOption{ID: id, Name: name}, nil
}

// CatalogCache caches remote voice model listings for 10 minutes (`VOICE_LIST_MS` in `voices/register.ts:115`).
type CatalogCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]catalogCacheEntry
}

type catalogCacheEntry struct {
	at      time.Time
	options []VoiceModelOption
}

func NewCatalogCache(ttl time.Duration) *CatalogCache {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	return &CatalogCache{ttl: ttl, entries: make(map[string]catalogCacheEntry)}
}

func (c *CatalogCache) GetOrFetch(key string, fetch func() ([]VoiceModelOption, error)) []VoiceModelOption {
	c.mu.Lock()
	if e, ok := c.entries[key]; ok && time.Since(e.at) < c.ttl {
		out := append([]VoiceModelOption(nil), e.options...)
		c.mu.Unlock()
		return out
	}
	c.mu.Unlock()
	opts, err := fetch()
	if err != nil {
		return nil
	}
	c.mu.Lock()
	c.entries[key] = catalogCacheEntry{at: time.Now(), options: opts}
	c.mu.Unlock()
	return append([]VoiceModelOption(nil), opts...)
}

const (
	defaultClipCacheMaxBytes int64 = 256 << 20 // 256 MiB
	defaultClipCacheMaxFiles       = 2000
)

// ClipCache stores synthesized voice clips on disk under `<stateDir>/kazusa/voice-clips`
// (`voices/register.ts:140-141`) and supports background pre-synthesis (`voices.follow()`).
type ClipCache struct {
	dir      string
	maxBytes int64
	maxFiles int
	mu       sync.Mutex
	inFlight map[string]struct{}
}

func NewClipCache(dataDir string) *ClipCache {
	return &ClipCache{
		dir:      filepath.Join(dataDir, ".state", "kazusa", "voice-clips"),
		maxBytes: defaultClipCacheMaxBytes,
		maxFiles: defaultClipCacheMaxFiles,
		inFlight: make(map[string]struct{}),
	}
}

func ClipKey(provider, model, voiceID, text string) string {
	// Full 64-hex SHA-256 matching `voices/register.ts:131-138`.
	keyBytes, _ := json.Marshal([]string{provider, model, voiceID, strings.TrimSpace(text)})
	h := sha256.Sum256(keyBytes)
	return hex.EncodeToString(h[:])
}

var clipFormats = []struct {
	ext string
	ct  string
}{
	{".wav", "audio/wav"},
	{".mp3", "audio/mpeg"},
	{".opus", "audio/opus"},
	{".ogg", "audio/ogg"},
	{".flac", "audio/flac"},
	{".aac", "audio/aac"},
}

func (cc *ClipCache) Get(key string) ([]byte, string, bool) {
	if cc == nil || key == "" {
		return nil, "", false
	}
	cc.mu.Lock()
	defer cc.mu.Unlock()
	for _, f := range clipFormats {
		p := filepath.Join(cc.dir, key+f.ext)
		if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
			return b, f.ct, true
		}
	}
	return nil, "", false
}

func (cc *ClipCache) Put(key, contentType string, data []byte) {
	if cc == nil || key == "" || len(data) == 0 {
		return
	}
	ext := ".wav"
	low := strings.ToLower(contentType)
	switch {
	case strings.Contains(low, "mpeg"), strings.Contains(low, "mp3"):
		ext = ".mp3"
	case strings.Contains(low, "opus"):
		ext = ".opus"
	case strings.Contains(low, "ogg"):
		ext = ".ogg"
	case strings.Contains(low, "flac"):
		ext = ".flac"
	case strings.Contains(low, "aac"):
		ext = ".aac"
	}
	cc.mu.Lock()
	_ = os.MkdirAll(cc.dir, 0o755)
	target := filepath.Join(cc.dir, key+ext)
	tmp := target + fmt.Sprintf(".%d.tmp", time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err == nil {
		if err := os.Rename(tmp, target); err != nil {
			_ = os.Remove(tmp)
		} else {
			for _, f := range clipFormats {
				if f.ext != ext {
					_ = os.Remove(filepath.Join(cc.dir, key+f.ext))
				}
			}
		}
	}
	cc.mu.Unlock()
	cc.prune()
}

func (cc *ClipCache) prune() {
	maxBytes := cc.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultClipCacheMaxBytes
	}
	maxFiles := cc.maxFiles
	if maxFiles <= 0 {
		maxFiles = defaultClipCacheMaxFiles
	}
	cc.mu.Lock()
	defer cc.mu.Unlock()
	entries, err := os.ReadDir(cc.dir)
	if err != nil {
		return
	}
	type clipFile struct {
		path  string
		size  int64
		mtime time.Time
	}
	files := make([]clipFile, 0, len(entries))
	var total int64
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, clipFile{
			path:  filepath.Join(cc.dir, e.Name()),
			size:  info.Size(),
			mtime: info.ModTime(),
		})
		total += info.Size()
	}
	if len(files) <= maxFiles && total <= maxBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool {
		return files[i].mtime.Before(files[j].mtime)
	})
	for i := 0; i < len(files) && (len(files)-i > maxFiles || total > maxBytes); i++ {
		if err := os.Remove(files[i].path); err == nil {
			total -= files[i].size
		}
	}
}

// PreSynthesizeAsync mirrors `voices.follow()` background clip pre-synthesis in `voices/register.ts`.
func (cc *ClipCache) PreSynthesizeAsync(tts *Client, provider, model, voiceID, text string) {
	cc.PreSynthesizeWithCredsAsync(tts, provider, model, voiceID, text, "", "")
}

// PreSynthesizeWithCredsAsync synthesizes a voice clip using dynamically resolved provider credentials.
func (cc *ClipCache) PreSynthesizeWithCredsAsync(tts *Client, provider, model, voiceID, text, baseURL, apiKey string) {
	if cc == nil || tts == nil || strings.TrimSpace(text) == "" || strings.TrimSpace(voiceID) == "" {
		return
	}
	key := ClipKey(provider, model, voiceID, text)
	if _, _, ok := cc.Get(key); ok {
		return
	}
	cc.mu.Lock()
	if _, busy := cc.inFlight[key]; busy {
		cc.mu.Unlock()
		return
	}
	cc.inFlight[key] = struct{}{}
	cc.mu.Unlock()

	go func() {
		defer func() {
			cc.mu.Lock()
			delete(cc.inFlight, key)
			cc.mu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		audio, ct, err := tts.Speak(ctx, SpeakRequest{
			Provider: provider,
			Model:    model,
			VoiceID:  voiceID,
			Text:     text,
			BaseURL:  baseURL,
			APIKey:   apiKey,
		})
		if err == nil && len(audio) > 0 {
			cc.Put(key, ct, audio)
		}
	}()
}
