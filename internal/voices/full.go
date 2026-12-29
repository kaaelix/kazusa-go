package voices

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/editor"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
)

const (
	ElevenLabsID     = "elevenlabs"
	ElevenLabsLibURL = "https://elevenlabs.io/app/voice-library"
	OpenRPID         = "openrp"
	ClonePrefix      = "kazusa-"
)

var (
	reElevenVoiceLink = regexp.MustCompile(`[?&]voiceId=([A-Za-z0-9]{20})\b`)
	reFishVoiceLink   = regexp.MustCompile(`fish\.audio/(?:[\w-]+/)*m/([0-9a-f]{32})\b`)
	reRawVoiceID      = regexp.MustCompile(`^(?:[A-Za-z0-9]{20}|[0-9a-f]{32})$`)
	reCueBrackets     = regexp.MustCompile(`[\[\]<>]`)
	reDashUnderscore  = regexp.MustCompile(`[-_]+`)
)

type VoiceOption struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Language    string `json:"language,omitempty"`
	Description string `json:"description,omitempty"`
	Gender      string `json:"gender,omitempty"`
	Age         string `json:"age,omitempty"`
	Accent      string `json:"accent,omitempty"`
}

type SpeechModel struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Languages []string `json:"languages"`
	Clone     bool     `json:"clone,omitempty"`
}

// VoiceIDIn mirrors `voiceIdIn` in kazusa-ref `voices/elevenlabs.ts`.
func VoiceIDIn(pasted string) (string, bool) {
	t := strings.TrimSpace(pasted)
	if m := reElevenVoiceLink.FindStringSubmatch(t); len(m) == 2 {
		return m[1], true
	}
	if m := reFishVoiceLink.FindStringSubmatch(t); len(m) == 2 {
		return m[1], true
	}
	if reRawVoiceID.MatchString(t) {
		return t, true
	}
	return "", false
}

// LibraryOf mirrors `libraryOf` in `voices/openrp.ts`.
func LibraryOf(model string) string {
	switch strings.Split(model, "/")[0] {
	case "elevenlabs":
		return ElevenLabsLibURL
	case "fish-audio":
		return "https://fish.audio/discovery/"
	default:
		return ""
	}
}

func ElevenLabsSearchURL(query, language string) string {
	q := url.Values{}
	q.Set("page_size", "15")
	q.Set("sort", "cloned_by_count")
	if t := strings.TrimSpace(query); t != "" {
		q.Set("search", t)
	}
	if language != "" {
		q.Set("language", strings.Split(language, "-")[0])
	}
	return "https://api.elevenlabs.io/v1/shared-voices?" + q.Encode()
}

func parseLibraryVoice(raw map[string]any) VoiceOption {
	str := func(m map[string]any, k string) string {
		if m == nil {
			return ""
		}
		if s, ok := m[k].(string); ok {
			return strings.TrimSpace(s)
		}
		return ""
	}
	labels, _ := raw["labels"].(map[string]any)
	var descParts []string
	if d := str(raw, "descriptive"); d != "" {
		descParts = append(descParts, d)
	}
	if u := strings.ReplaceAll(str(raw, "use_case"), "_", " "); u != "" {
		descParts = append(descParts, u)
	}
	if d := str(raw, "description"); d != "" {
		descParts = append(descParts, d)
	}
	desc := strings.Join(descParts, ". ")
	if len(desc) > 300 {
		desc = desc[:300]
	}
	lang := str(raw, "language")
	if lang == "" {
		lang = str(labels, "language")
	}
	gender := str(raw, "gender")
	if gender == "" {
		gender = str(labels, "gender")
	}
	age := str(raw, "age")
	if age == "" {
		age = str(labels, "age")
	}
	accent := str(raw, "accent")
	if accent == "" {
		accent = str(labels, "accent")
	}
	id := str(raw, "voice_id")
	name := str(raw, "name")
	if name == "" {
		name = id
	}
	return VoiceOption{
		ID:          id,
		Name:        name,
		Language:    lang,
		Description: desc,
		Gender:      gender,
		Age:         age,
		Accent:      accent,
	}
}

// SearchElevenLabs mirrors `searchElevenLabs` in kazusa-ref `voices/elevenlabs.ts:134-147`.
func SearchElevenLabs(ctx context.Context, apiKey, query, language string, client *http.Client) ([]VoiceOption, error) {
	if strings.TrimSpace(apiKey) == "" {
		return nil, fmt.Errorf("elevenlabs API key is required")
	}
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ElevenLabsSearchURL(query, language), nil)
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
		msg := string(body)
		if len(msg) > 200 {
			msg = msg[:200]
		}
		return nil, fmt.Errorf("ElevenLabs answered %d: %s", resp.StatusCode, msg)
	}
	var parsed struct {
		Voices []map[string]any `json:"voices"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	out := make([]VoiceOption, 0, len(parsed.Voices))
	for _, v := range parsed.Voices {
		out = append(out, parseLibraryVoice(v))
	}
	return out, nil
}

// ElevenLabsVoice mirrors `elevenLabsVoice` in kazusa-ref `voices/elevenlabs.ts:110-128`.
func ElevenLabsVoice(ctx context.Context, apiKey, id string, client *http.Client) (*VoiceOption, error) {
	if strings.TrimSpace(apiKey) == "" || strings.TrimSpace(id) == "" {
		return nil, nil
	}
	if client == nil {
		client = &http.Client{Timeout: 8 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.elevenlabs.io/v1/voices/"+url.PathEscape(id), nil)
	if err == nil {
		req.Header.Set("xi-api-key", apiKey)
		if resp, err := client.Do(req); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var raw map[string]any
				if json.NewDecoder(resp.Body).Decode(&raw) == nil && raw != nil {
					v := parseLibraryVoice(raw)
					return &v, nil
				}
			}
		}
	}
	found, err := SearchElevenLabs(ctx, apiKey, id, "", client)
	if err != nil {
		return nil, err
	}
	for _, v := range found {
		if v.ID == id {
			vc := v
			return &vc, nil
		}
	}
	return nil, nil
}

// WaveSeconds mirrors `waveSeconds` in `voices/profiles.ts`.
func WaveSeconds(data []byte) float64 {
	if len(data) < 32 {
		return 0
	}
	rate := binary.LittleEndian.Uint32(data[28:32])
	if rate == 0 {
		return 0
	}
	offset := 12
	for offset+8 <= len(data) {
		id := string(data[offset : offset+4])
		size := int(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		if id == "data" {
			avail := len(data) - offset - 8
			if size < avail {
				avail = size
			}
			return float64(avail) / float64(rate)
		}
		offset += 8 + size + (size % 2)
	}
	return 0
}

func IsWave(data []byte) bool {
	return len(data) > 44 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WAVE"
}

type CharacterVoice struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Source      string `json:"source"` // "preset" | "recording" | "description"
	Description string `json:"description,omitempty"`
}

type RecordingMeta struct {
	Source      string `json:"source"` // "recording" | "description"
	Description string `json:"description,omitempty"`
	File        string `json:"file,omitempty"`
}

type VoiceFile struct {
	Style     string                    `json:"style,omitempty"`
	Recording *RecordingMeta            `json:"recording,omitempty"`
	Voices    map[string]CharacterVoice `json:"voices"`
}

func CloneName(characterID, version string) string {
	return ClonePrefix + characterID + "-" + version
}

func voiceSettingsPath(ws string) string { return filepath.Join(ws, "voice", "voice.json") }
func voiceRefPath(ws string) string      { return filepath.Join(ws, "voice", "reference.wav") }

func ReadVoiceProfile(ws string) (VoiceFile, string) {
	vf := VoiceFile{Voices: make(map[string]CharacterVoice)}
	if raw, err := os.ReadFile(voiceSettingsPath(ws)); err == nil {
		_ = json.Unmarshal(raw, &vf)
		if vf.Voices == nil {
			vf.Voices = make(map[string]CharacterVoice)
		}
	}
	ver := ""
	if fi, err := os.Stat(voiceRefPath(ws)); err == nil {
		ver = strings.ReplaceAll(time.UnixMilli(fi.ModTime().UnixMilli()).Format("20060102150405.000"), ".", "")
	}
	return vf, ver
}

func WriteVoiceProfile(ws string, vf VoiceFile) error {
	if vf.Voices == nil {
		vf.Voices = make(map[string]CharacterVoice)
	}
	b, err := json.MarshalIndent(vf, "", "  ")
	if err != nil {
		return err
	}
	return editor.WriteWhole(voiceSettingsPath(ws), append(b, '\n'))
}

func VoiceFor(vf VoiceFile, recVersion, kept string, clone bool, charID string) (CharacterVoice, bool) {
	if v, ok := vf.Voices[kept]; ok {
		return v, true
	}
	if !clone || recVersion == "" {
		return CharacterVoice{}, false
	}
	desc := ""
	src := "recording"
	if vf.Recording != nil {
		src = vf.Recording.Source
		desc = vf.Recording.Description
	}
	return CharacterVoice{ID: CloneName(charID, recVersion), Source: src, Description: desc}, true
}

func SaveRecording(ws string, wav []byte, meta RecordingMeta) error {
	if err := editor.WriteWhole(voiceRefPath(ws), wav); err != nil {
		return err
	}
	vf, _ := ReadVoiceProfile(ws)
	vf.Recording = &meta
	return WriteVoiceProfile(ws, vf)
}

func PickVoice(ws, kept string, v CharacterVoice) error {
	vf, _ := ReadVoiceProfile(ws)
	vf.Voices[kept] = v
	return WriteVoiceProfile(ws, vf)
}

func ForgetVoice(ws, kept string) error {
	vf, _ := ReadVoiceProfile(ws)
	delete(vf.Voices, kept)
	return WriteVoiceProfile(ws, vf)
}

func SaveVoiceStyle(ws, style string) error {
	vf, _ := ReadVoiceProfile(ws)
	vf.Style = strings.TrimSpace(style)
	return WriteVoiceProfile(ws, vf)
}

func DeleteRecording(ws string) error {
	_ = os.Remove(voiceRefPath(ws))
	vf, _ := ReadVoiceProfile(ws)
	vf.Recording = nil
	return WriteVoiceProfile(ws, vf)
}

func RemoveVoice(ws, kept string, clone bool) error {
	vf, _ := ReadVoiceProfile(ws)
	if _, ok := vf.Voices[kept]; ok {
		return ForgetVoice(ws, kept)
	}
	if clone {
		return DeleteRecording(ws)
	}
	return nil
}

// SpeakingCue mirrors `speakingCue` in kazusa-ref `voices/profiles.ts`.
func SpeakingCue(style, voiceSource, mood string, angle bool) string {
	var parts []string
	if voiceSource == "preset" {
		if s := strings.TrimSpace(reCueBrackets.ReplaceAllString(style, "")); s != "" {
			parts = append(parts, s)
		}
	}
	if mood != "" {
		m := strings.TrimSpace(reCueBrackets.ReplaceAllString(reDashUnderscore.ReplaceAllString(mood, " "), ""))
		if m != "" {
			parts = append(parts, m)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	words := strings.Join(parts, ", ")
	if angle {
		return "<" + words + ">"
	}
	return "[" + words + "]"
}

// SpeechCpp types & helpers (`voices/speech-cpp.ts`).
type CatalogModel struct {
	Name      string   `json:"name"`
	Languages []string `json:"languages"`
	Clone     bool     `json:"clone"`
}

type HeldModel struct {
	Name      string        `json:"name"`
	ID        string        `json:"id"`
	Languages []string      `json:"languages"`
	Voices    []VoiceOption `json:"voices"`
	Clone     bool          `json:"clone"`
	Options   []string      `json:"options"`
}

func NormalizeSpeechCppAddress(raw string) (string, error) {
	norm, err := providers.NormalizeProviderAddress(raw)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(norm, "/v1"), nil
}

func TakenOptions(model HeldModel, wanted map[string]any) map[string]any {
	allowed := make(map[string]bool, len(model.Options))
	for _, o := range model.Options {
		allowed[o] = true
	}
	out := make(map[string]any)
	for k, v := range wanted {
		if v != nil && allowed[k] {
			out[k] = v
		}
	}
	return out
}

func ReadSpeechCpp(ctx context.Context, addr, key string, client *http.Client) ([]CatalogModel, *HeldModel, error) {
	if client == nil {
		client = &http.Client{Timeout: 4 * time.Second}
	}
	fetchJSON := func(u string) (map[string]any, bool) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, false
		}
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, false
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, false
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			return nil, false
		}
		return out, true
	}
	if own, ok := fetchJSON(addr + "/speech/models"); ok {
		var cats []CatalogModel
		if cat, ok := own["catalog"].(map[string]any); ok {
			if ms, ok := cat["models"].([]any); ok {
				for _, r := range ms {
					m, _ := r.(map[string]any)
					if m["task"] != "synthesis" {
						continue
					}
					files, _ := m["files"].([]any)
					fetched := false
					for _, f := range files {
						if fm, ok := f.(map[string]any); ok && fm["fetched"] == true {
							fetched = true
							break
						}
					}
					if !fetched {
						continue
					}
					name, _ := m["name"].(string)
					clone, _ := m["voice_files"].(bool)
					cats = append(cats, CatalogModel{Name: name, Clone: clone})
				}
			}
		}
		return cats, nil, nil
	}
	return nil, nil, os.ErrNotExist
}
