package sentpictures

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDescriberCallsVisionAPIAndCaches(t *testing.T) {
	dir := t.TempDir()
	pngBytes := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	ref, ok, err := KeepSentPicture(pngBytes, "image/png", dir)
	if err != nil || !ok {
		t.Fatalf("KeepSentPicture failed: ok=%v err=%v", ok, err)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/chat/completions" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); auth != "Bearer test-key" {
			t.Errorf("unexpected auth: %q", auth)
		}
		var req map[string]any
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode req: %v", err)
		}
		raw, _ := json.Marshal(req)
		if !strings.Contains(string(raw), "data:image/png;base64,") {
			t.Errorf("expected base64 data URI in request")
		}
		if !strings.Contains(string(raw), "at the cafe") {
			t.Errorf("expected caption in prompt")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"- **Two** friends smiling at a wooden table."}}]}`))
	}))
	defer srv.Close()

	d := NewDescriber(dir, func() (VisionEndpoint, bool) {
		return VisionEndpoint{BaseURL: srv.URL + "/v1", APIKey: "test-key", Model: "gpt-4o-mini"}, true
	})

	desc1, err := d.Describe(context.Background(), ref, "at the cafe")
	if err != nil {
		t.Fatalf("Describe failed: %v", err)
	}
	if desc1 != "Two friends smiling at a wooden table." {
		t.Fatalf("expected stripped plain description, got %q", desc1)
	}
	// Second call must hit cache.
	desc2, err := d.Describe(context.Background(), ref, "at the cafe")
	if err != nil || desc2 != desc1 {
		t.Fatalf("expected cached description, got %q err=%v", desc2, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected exactly 1 HTTP call, got %d", calls.Load())
	}
}
