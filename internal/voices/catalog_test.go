package voices

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClipCacheAndPreSynthesizeAsync(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("FAKE-MP3-BYTES"))
	}))
	defer srv.Close()

	cc := NewClipCache(t.TempDir())
	tts := NewClient(srv.URL, "k")
	cc.PreSynthesizeAsync(tts, "openai", "gpt-4o-mini-tts", "alloy", "Good morning Sensei!")

	key := ClipKey("openai", "gpt-4o-mini-tts", "alloy", "Good morning Sensei!")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if data, ct, ok := cc.Get(key); ok {
			if string(data) != "FAKE-MP3-BYTES" || ct != "audio/mpeg" {
				t.Fatalf("unexpected cached clip: %q (%s)", string(data), ct)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for background pre-synthesis clip")
}

func TestCatalogCacheTTL(t *testing.T) {
	cache := NewCatalogCache(time.Minute)
	calls := 0
	fetch := func() ([]VoiceModelOption, error) {
		calls++
		return []VoiceModelOption{{Ref: "elevenlabs/eleven_v3", Provider: "elevenlabs", Name: "Eleven v3", Available: true, Presets: true}}, nil
	}
	first := cache.GetOrFetch("el", fetch)
	second := cache.GetOrFetch("el", fetch)
	if calls != 1 || len(first) != 1 || len(second) != 1 {
		t.Fatalf("expected 1 cached fetch, got calls=%d len=%d/%d", calls, len(first), len(second))
	}
}

func TestClipCacheEviction(t *testing.T) {
	cc := NewClipCache(t.TempDir())
	cc.maxFiles = 2
	cc.maxBytes = 1024

	cc.Put("clip-a", "audio/mpeg", []byte("aaaa"))
	time.Sleep(15 * time.Millisecond)
	cc.Put("clip-b", "audio/mpeg", []byte("bbbb"))
	time.Sleep(15 * time.Millisecond)
	cc.Put("clip-c", "audio/mpeg", []byte("cccc"))

	if _, _, ok := cc.Get("clip-a"); ok {
		t.Fatalf("expected oldest clip-a evicted when maxFiles=2")
	}
	if _, _, ok := cc.Get("clip-b"); !ok {
		t.Fatalf("expected clip-b retained")
	}
	if _, _, ok := cc.Get("clip-c"); !ok {
		t.Fatalf("expected clip-c retained")
	}
}

func TestAddSpeechCppVoiceAndReadRecordingInfo(t *testing.T) {
	var gotName string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/speech/voices" || r.Method != http.MethodPost {
			w.WriteHeader(404)
			return
		}
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			w.WriteHeader(400)
			return
		}
		gotName = r.FormValue("name")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"voice_id":"clone_abc123","name":"` + gotName + `"}`))
	}))
	defer srv.Close()

	ws := t.TempDir()
	// Minimal valid 44-byte PCM WAV header + 16000 bytes (0.5s at 16kHz 16-bit mono).
	wav := make([]byte, 44+16000)
	copy(wav[0:4], "RIFF")
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	wav[16] = 16
	wav[20] = 1
	wav[22] = 1
	wav[24] = 0x80
	wav[25] = 0x3e // 16000 Hz
	wav[28] = 0x00
	wav[29] = 0x7d // byteRate 32000
	wav[32] = 2
	wav[34] = 16
	copy(wav[36:40], "data")
	wav[40] = 0x80
	wav[41] = 0x3e

	if err := SaveRecording(ws, wav, RecordingMeta{Source: "recording", File: "ref.wav"}); err != nil {
		t.Fatal(err)
	}
	raw, meta, sec, saved, ok := ReadRecordingInfo(ws)
	if !ok || len(raw) != len(wav) || meta.File != "ref.wav" || sec <= 0 || saved == "" {
		t.Fatalf("unexpected ReadRecordingInfo: ok=%v len=%d meta=%+v sec=%v saved=%q", ok, len(raw), meta, sec, saved)
	}
	sid, err := AddSpeechCppVoice(context.Background(), srv.URL, "kazusa-alice-1", raw, "k", srv.Client())
	if err != nil {
		t.Fatalf("AddSpeechCppVoice failed: %v", err)
	}
	if gotName != "kazusa-alice-1" || sid != "clone_abc123" {
		t.Fatalf("expected multipart name kazusa-alice-1 & sid clone_abc123, got %q / %q", gotName, sid)
	}
}

func TestReadAndLoadSpeechCppAndActingDirections(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/speech/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"catalog":{"models":[{"name":"Aratako/Irodori-TTS-v5-Small-MF","task":"synthesis","languages":["ja"],"voice_files":true,"files":[{"fetched":true}]}]},
				"synthesis":{"held":{"name":"Aratako/Irodori-TTS-v5-Small-MF","model":{"name":"irodori-v5","languages":["ja"],"voice_recordings":true,"voices":[{"name":"none"},{"name":"female_bright","language":"ja"}],"options":[{"name":"seed"},{"name":"voice_caption"}]}}}
			}`))
		case "/speech/load":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"progress\"}\n\ndata: {\"type\":\"loaded\"}\n\n"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	cats, held, err := ReadSpeechCpp(context.Background(), srv.URL, "", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	if len(cats) != 1 || !cats[0].Clone || len(cats[0].Languages) != 1 || cats[0].Languages[0] != "ja" {
		t.Fatalf("unexpected catalog: %+v", cats)
	}
	if held == nil || held.ID != "irodori-v5" || len(held.Voices) != 1 || held.Voices[0].ID != "female_bright" || len(held.Options) != 2 {
		t.Fatalf("unexpected held model: %+v", held)
	}
	if prob := SpeechCppProblem(context.Background(), srv.URL, "", srv.Client()); prob != "" {
		t.Fatalf("expected no problem, got %q", prob)
	}
	if err := LoadSpeechCppModel(context.Background(), srv.URL, "Aratako/Irodori-TTS-v5-Small-MF", "", srv.Client()); err != nil {
		t.Fatalf("LoadSpeechCppModel failed: %v", err)
	}
	dir := ActingDirections(func(ref string) (string, bool) {
		if ref == "voice-acting#eleven_v" {
			return "use [softly]", true
		}
		return "", false
	}, "elevenlabs/eleven_v4_turbo")
	if dir != "use [softly]" {
		t.Fatalf("unexpected ActingDirections: %q", dir)
	}
	if got := LanguageDisplayName("ja"); got != "Japanese" {
		t.Fatalf("expected Japanese, got %q", got)
	}
}

func TestParseVoiceJudgmentRubric(t *testing.T) {
	raw := `---
name: voice-judgment
metadata:
  rubricVersion: "8"
weights:
  limit: 0.55
  them: { ABOVE: 0, DISTANT: 0, JUNIOR: 1, CLOSE: 1 }
  news: { ONE_LINE: 0, NOTHING: 0, LIVELY: 0.7, STORY: 1 }
  still: { FREE: 0, AWKWARD: 0.4, HARD: 0.8 }
  moving: { FREE: 0.8, AWKWARD: 0.9, HARD: 1 }
  around: { HUSH: 0, SOME: 0.7, FINE: 1 }
rubric:
  instructions: "Judge narrowly."
  questions:
    them:
      description: "Who is people.{person}?"
      criteria: { ABOVE: "a", DISTANT: "d", JUNIOR: "j", CLOSE: "c" }
    news:
      description: "What news?"
      criteria: { ONE_LINE: "o", NOTHING: "n", LIVELY: "l", STORY: "s" }
    typing:
      description: "How hard?"
      criteria: { FREE: "f", AWKWARD: "a", HARD: "h" }
    around:
      description: "Anyone near?"
      criteria: { HUSH: "h", SOME: "s", FINE: "f" }
---
body`
	r, err := ParseVoiceJudgmentRubric(raw)
	if err != nil {
		t.Fatalf("ParseVoiceJudgmentRubric failed: %v", err)
	}
	if r.Version != "8" || r.Weights.Limit != 0.55 {
		t.Fatalf("unexpected parsed rubric: %+v", r)
	}
	qs, err := r.BuildQuestions([]string{"a", "b"})
	if err != nil {
		t.Fatalf("BuildQuestions failed: %v", err)
	}
	if len(qs) != 5 || qs["them_a"] == nil || qs["them_b"] == nil || qs["news"] == nil {
		t.Fatalf("unexpected questions: %+v", qs)
	}
}
