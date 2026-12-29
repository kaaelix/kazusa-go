package voices

import (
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
