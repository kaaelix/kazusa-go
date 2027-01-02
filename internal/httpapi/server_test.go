package httpapi

import (
	"bytes"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/bridges"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

func TestWiredFullRoutesIntegration(t *testing.T) {
	dataDir := t.TempDir()
	wsDir := filepath.Join(dataDir, "workspaces")
	wikiDir := filepath.Join(dataDir, "shared", "wiki")
	_ = os.MkdirAll(filepath.Join(wsDir, "kazusa", "portraits"), 0o755)
	_ = os.MkdirAll(wikiDir, 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "kazusa", "portraits", "neutral.png"), []byte{0x89, 'P', 'N', 'G'}, 0o644)

	cfg := config.Config{DataDir: dataDir, Port: "0", MaxConcurrent: 8, DefaultProv: "openrp"}
	st, err := store.Open(filepath.Join(dataDir, "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertCharacter(store.Character{ID: "kazusa", Name: "Kazusa"})

	w := sim.NewWorld(st)
	wm := location.NewWorldMap()
	llm := providers.NewClient(4)
	tts := voices.NewClient("", "")
	stg := stage.NewManager(st)
	tr := perception.NewTraceRing()
	eng := messaging.NewEngine(cfg, st, w, llm, wm, stg, tr, wikiDir)
	d := bridges.NewDiscordBridge(st, w)
	slots := perception.NewBrainSlots(nil)

	srv := NewServer(cfg, st, w, wm, eng, stg, tr, llm, tts, d, wikiDir, wsDir)
	srv.AttachBrainSlots(slots)
	h := srv.Handler()

	// 1. Sent pictures upload
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	req := httptest.NewRequest("POST", "/kazusa/sent-picture/upload", bytes.NewReader(png))
	req.Header.Set("Content-Type", "image/png")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), ".png") {
		t.Fatalf("sent-picture upload failed: %d %s", rec.Code, rec.Body.String())
	}

	_ = os.WriteFile(filepath.Join(filepath.Dir(wikiDir), "stats.json"), []byte(`[{"name":"energy","description":"Wakefulness","on":"character","kind":"number","changedBy":"manual","shown":"self","min":0,"max":10,"initial":5}]`), 0o644)

	// 2. Stats GET + set
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/kazusa/stats", "", 200},
		{"POST", "/kazusa/stats/set", `{"subject":"kazusa","name":"energy","value":7}`, 200},
		{"POST", "/kazusa/stats/set", `{"subject":"kazusa","name":"unknown_stat","value":1}`, 400},
		{"GET", "/kazusa/providers", "", 200},
		{"POST", "/kazusa/providers/pause", `{"enabled":false}`, 200},
		{"GET", "/kazusa/portraits?id=kazusa", "", 200},
		{"GET", "/kazusa/world", "", 200},
		{"GET", "/kazusa/characters", "", 200},
		{"GET", "/kazusa/places", "", 200},
		{"GET", "/kazusa/locations", "", 200},
		{"GET", "/kazusa/chats", "", 200},
		{"GET", "/kazusa/timeline", "", 200},
		{"GET", "/kazusa/desires", "", 200},
		{"GET", "/kazusa/wiki", "", 200},
		{"GET", "/kazusa/models/decision", "", 200},
		{"GET", "/kazusa/context/settings", "", 200},
		{"POST", "/kazusa/context/settings/save", `{"overrides":{"maxConcurrentBrains":4}}`, 200},
		{"GET", "/kazusa/voice/kazusa", "", 200},
		{"POST", "/kazusa/voice/kazusa/style", `{"style":"dry, warm"}`, 200},
		{"POST", "/kazusa/voice/kazusa/pick", `{"provider":"elevenlabs","voice":{"id":"v123","source":"preset"}}`, 200},
		{"DELETE", "/kazusa/voice/kazusa?provider=elevenlabs", "", 200},
	} {
		var rdr *strings.Reader
		if tc.body != "" {
			rdr = strings.NewReader(tc.body)
		} else {
			rdr = strings.NewReader("")
		}
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, rdr))
		if rr.Code != tc.want {
			t.Fatalf("%s %s: expected %d, got %d (%s)", tc.method, tc.path, tc.want, rr.Code, rr.Body.String())
		}
	}
	if slots.Limit(8) != 4 {
		t.Fatalf("expected live BrainSlots updated to 4, got %d", slots.Limit(8))
	}
}
