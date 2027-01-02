package voices

import (
	"bufio"
	"bytes"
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
	"strconv"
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
	if dr := []rune(desc); len(dr) > 300 {
		desc = string(dr[:300])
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
		sizeU := binary.LittleEndian.Uint32(data[offset+4 : offset+8])
		if id == "data" {
			avail := uint64(len(data) - offset - 8)
			if uint64(sizeU) < avail {
				avail = uint64(sizeU)
			}
			return float64(avail) / float64(rate)
		}
		step := uint64(8) + uint64(sizeU) + uint64(sizeU%2)
		if uint64(offset)+step > uint64(len(data)) {
			break
		}
		offset += int(step)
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
		ver = strconv.FormatInt(fi.ModTime().UnixMilli(), 36)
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

func parseHeldModel(name, id string, raw any) *HeldModel {
	info, _ := raw.(map[string]any)
	if info == nil {
		return nil
	}
	var langs []string
	if ls, ok := info["languages"].([]any); ok {
		for _, v := range ls {
			if s, ok := v.(string); ok && s != "" {
				langs = append(langs, s)
			}
		}
	}
	var voiceOpts []VoiceOption
	if vs, ok := info["voices"].([]any); ok {
		for _, rv := range vs {
			vm, _ := rv.(map[string]any)
			vn, _ := vm["name"].(string)
			if vn == "" || vn == "none" {
				continue
			}
			vo := VoiceOption{ID: vn, Name: vn}
			if l, ok := vm["language"].(string); ok && l != "" {
				vo.Language = l
			}
			if d, ok := vm["description"].(string); ok && d != "" {
				vo.Description = d
			}
			voiceOpts = append(voiceOpts, vo)
		}
	}
	var opts []string
	if osList, ok := info["options"].([]any); ok {
		for _, ro := range osList {
			if om, ok := ro.(map[string]any); ok {
				if on, ok := om["name"].(string); ok && on != "" {
					opts = append(opts, on)
				}
			}
		}
	}
	clone, _ := info["voice_recordings"].(bool)
	return &HeldModel{
		Name:      name,
		ID:        id,
		Languages: langs,
		Voices:    voiceOpts,
		Clone:     clone,
		Options:   opts,
	}
}

func ReadSpeechCpp(ctx context.Context, addr, key string, client *http.Client) ([]CatalogModel, *HeldModel, error) {
	base := strings.TrimRight(strings.TrimSpace(addr), "/")
	base = strings.TrimSuffix(base, "/v1")
	if base == "" {
		return nil, nil, fmt.Errorf("speechcpp address required")
	}
	if client == nil {
		client = &http.Client{Timeout: 4 * time.Second}
	}
	fetchJSON := func(u string) (map[string]any, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		if key != "" && key != "local" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, fmt.Errorf("%d from %s", resp.StatusCode, u)
		}
		var out map[string]any
		if err := json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(&out); err != nil {
			return nil, err
		}
		return out, nil
	}
	if own, err := fetchJSON(base + "/speech/models"); err == nil {
		cats := make([]CatalogModel, 0)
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
					if name == "" {
						continue
					}
					clone, _ := m["voice_files"].(bool)
					langs := make([]string, 0)
					if ls, ok := m["languages"].([]any); ok {
						for _, lv := range ls {
							if s, ok := lv.(string); ok && s != "" {
								langs = append(langs, s)
							}
						}
					}
					cats = append(cats, CatalogModel{Name: name, Languages: langs, Clone: clone})
				}
			}
		}
		var held *HeldModel
		if syn, ok := own["synthesis"].(map[string]any); ok {
			if h, ok := syn["held"].(map[string]any); ok {
				hName, _ := h["name"].(string)
				info, _ := h["model"].(map[string]any)
				infoName, _ := info["name"].(string)
				if hName != "" && infoName != "" {
					held = parseHeldModel(hName, infoName, info)
				}
			}
		}
		return cats, held, nil
	}
	// Fallback matching speech-cpp.ts:141-151: server exposing only `/v1/models` with `speech.task == "synthesis"`.
	listed, err := fetchJSON(base + "/v1/models")
	if err != nil {
		return nil, nil, err
	}
	if data, ok := listed["data"].([]any); ok {
		for _, item := range data {
			entry, _ := item.(map[string]any)
			sp, _ := entry["speech"].(map[string]any)
			if sp == nil || sp["task"] != "synthesis" {
				continue
			}
			id, _ := entry["id"].(string)
			if id == "" {
				continue
			}
			held := parseHeldModel(id, id, sp)
			return []CatalogModel{{Name: id, Languages: held.Languages, Clone: held.Clone}}, held, nil
		}
	}
	return nil, nil, nil
}

// LoadSpeechCppModel mirrors `loadModel` in kazusa-ref `voices/speech-cpp.ts:155-197`.
func LoadSpeechCppModel(ctx context.Context, addr, name, key string, client *http.Client) error {
	base := strings.TrimRight(strings.TrimSpace(addr), "/")
	base = strings.TrimSuffix(base, "/v1")
	if base == "" || name == "" {
		return fmt.Errorf("speechcpp address and model name required")
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	body, _ := json.Marshal(map[string]string{"model": name})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/speech/load", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" && key != "local" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("speech.cpp couldn't load %s (%d): %s", name, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	sc := bufio.NewScanner(io.LimitReader(resp.Body, 4<<20))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var dataLines []string
	flush := func() (done bool, ferr error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = nil
		var ev struct {
			Type  string `json:"type"`
			Error any    `json:"error"`
		}
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return false, nil
		}
		if ev.Type == "loaded" {
			return true, nil
		}
		if ev.Type == "error" {
			return true, fmt.Errorf("speech.cpp couldn't load %s: %v", name, ev.Error)
		}
		return false, nil
	}
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r")
		if line == "" {
			if done, ferr := flush(); done {
				return ferr
			}
			continue
		}
		if strings.HasPrefix(line, "data: ") {
			dataLines = append(dataLines, strings.TrimPrefix(line, "data: "))
		}
	}
	if done, ferr := flush(); done {
		return ferr
	}
	return fmt.Errorf("speech.cpp stopped loading %s before it finished.", name)
}

// SpeechCppProblem mirrors `speechCppProblem` in kazusa-ref `voices/register.ts:197-214`.
func SpeechCppProblem(ctx context.Context, addr, key string, client *http.Client) string {
	norm, err := NormalizeSpeechCppAddress(addr)
	if err != nil {
		return err.Error()
	}
	shown := strings.TrimPrefix(strings.TrimPrefix(norm, "https://"), "http://")
	models, _, rerr := ReadSpeechCpp(ctx, norm, key, client)
	if rerr != nil {
		return fmt.Sprintf("Nothing answers at %s. Is speech.cpp running there?", shown)
	}
	if len(models) == 0 {
		return fmt.Sprintf("speech.cpp at %s has no model that speaks.", shown)
	}
	return ""
}

// ActingDirections mirrors `actingDirections` in kazusa-ref `voices/register.ts:284-294`.
func ActingDirections(maybe func(ref string) (string, bool), ref string) string {
	if maybe == nil || ref == "" {
		return ""
	}
	name := strings.ToLower(ref[strings.LastIndex(ref, "/")+1:])
	for end := len(name); end > 0; end-- {
		if found, ok := maybe("voice-acting#" + name[:end]); ok && strings.TrimSpace(found) != "" {
			return found
		}
	}
	return ""
}
