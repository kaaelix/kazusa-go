package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestAuditSecurityAndSavesAndWikiCache(t *testing.T) {
	dir := t.TempDir()
	wikiDir := filepath.Join(dir, "wiki")
	_ = os.MkdirAll(filepath.Join(wikiDir, "places"), 0o755)
	_ = os.WriteFile(filepath.Join(wikiDir, "places", "cafe.md"), []byte("---\nid: cafe\nname: Cafe\n---\nCozy cafe.\n"), 0o644)

	cfg := config.Config{DataDir: dir, OwnerToken: "secret-owner-tok"}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}

	w := sim.NewWorld(st)
	wm := location.NewWorldMap()
	stg := stage.NewManager(st)
	tr := perception.NewTraceRing()
	llm := providers.NewClient(2)
	tts := voices.NewClient("", "")
	srv := NewServer(cfg, st, w, wm, nil, stg, tr, llm, tts, nil, wikiDir, filepath.Join(dir, "workspaces"))
	h := srv.Handler()

	// 1. Visitor cannot call POST /kazusa/sent-picture/describe, and unregistered /kazusa/* fails closed.
	for _, path := range []string{"/kazusa/sent-picture/describe", "/kazusa/unregistered-route"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer secret-owner-tok")
		req.Header.Set("X-Kazusa-Role", "visitor")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s as visitor: expected 403, got %d (%s)", path, rec.Code, rec.Body.String())
		}
	}

	// 2. /api/* rejects raw token without Bearer prefix.
	reqRaw := httptest.NewRequest(http.MethodGet, "/api/saves", nil)
	reqRaw.Header.Set("Authorization", "secret-owner-tok")
	recRaw := httptest.NewRecorder()
	h.ServeHTTP(recRaw, reqRaw)
	if recRaw.Code != http.StatusUnauthorized {
		t.Fatalf("expected /api/saves without Bearer prefix to return 401, got %d", recRaw.Code)
	}

	// 3. Empty saves/ dir returns JSON [] instead of null, and POST /api/saves creates a readable SQLite snapshot.
	_ = os.MkdirAll(filepath.Join(dir, "saves"), 0o755)
	reqList := httptest.NewRequest(http.MethodGet, "/api/saves", nil)
	reqList.Header.Set("Authorization", "Bearer secret-owner-tok")
	recList := httptest.NewRecorder()
	h.ServeHTTP(recList, reqList)
	if !strings.Contains(recList.Body.String(), `"saves":[]`) {
		t.Fatalf("expected empty saves array [], got %s", recList.Body.String())
	}

	reqSave := httptest.NewRequest(http.MethodPost, "/api/saves", bytes.NewBufferString(`{"name":"snap1"}`))
	reqSave.Header.Set("Authorization", "Bearer secret-owner-tok")
	recSave := httptest.NewRecorder()
	h.ServeHTTP(recSave, reqSave)
	if recSave.Code != http.StatusOK {
		t.Fatalf("POST /api/saves failed: %d %s", recSave.Code, recSave.Body.String())
	}
	snapDB, err := store.Open(filepath.Join(dir, "saves", "snap1.sqlite"))
	if err != nil {
		t.Fatalf("saved sqlite snapshot unreadable: %v", err)
	}
	_ = snapDB.Close()

	// 4. POST /api/wiki/page invalidates fullMap and fullMemIdx caches so updated wiki text is visible immediately.
	_ = srv.ensureFullMap()
	mi := srv.ensureFullMemoryIndex()
	_ = mi.World()
	reqWiki := httptest.NewRequest(http.MethodPost, "/api/wiki/page", bytes.NewBufferString(`{"path":"places/cafe.md","content":"---\nid: cafe\nname: Updated Cafe\n---\nFresh sweets.\n"}`))
	reqWiki.Header.Set("Authorization", "Bearer secret-owner-tok")
	recWiki := httptest.NewRecorder()
	h.ServeHTTP(recWiki, reqWiki)
	if recWiki.Code != http.StatusOK {
		t.Fatalf("POST /api/wiki/page failed: %d %s", recWiki.Code, recWiki.Body.String())
	}
	srv.fullMapMu.Lock()
	mapCleared := srv.fullMap == nil
	srv.fullMapMu.Unlock()
	if !mapCleared {
		t.Fatalf("expected handleWikiSave to invalidate fullMap")
	}
	sawUpdated := false
	for _, p := range mi.World().Pages {
		if p.Name == "Updated Cafe" {
			sawUpdated = true
			break
		}
	}
	if !sawUpdated {
		t.Fatalf("expected handleWikiSave to invalidate fullMemIdx so updated wiki body is returned")
	}
}

func TestTimelineUsesSingleStoreLogQuery(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()

	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "v4.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	svc := messaging.NewService(messaging.MessagingDeps{
		Store:  ms,
		NameOf: func(id string) string { return id },
	})
	if err := ms.Register("m1", messaging.MessageDelivery{
		ID:         "m1",
		Sequence:   1,
		Sender:     "user:owner",
		SenderName: "Sensei",
		ChatID:     "direct:kazusa",
		Audience:   []string{"user:owner", "kazusa"},
		Timestamp:  1_700_000_000_000,
		Params:     messaging.SendMessageParams{RequestID: "r1", Text: "Hello Kazusa", Type: "speech"},
	}, "direct:kazusa", nil); err != nil {
		t.Fatal(err)
	}

	w := sim.NewWorld(st)
	srv := NewServer(cfg, st, w, location.NewWorldMap(), nil, stage.NewManager(st), perception.NewTraceRing(), providers.NewClient(1), voices.NewClient("", ""), nil, "", "")
	srv.AttachMessagingService(ms, svc)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/kazusa/timeline?limit=10", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /kazusa/timeline failed: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Events []struct {
			Kind    string         `json:"kind"`
			Payload map[string]any `json:"payload"`
		} `json:"events"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, ev := range resp.Events {
		if ev.Kind == "message.sent" && ev.Payload["preview"] == "Hello Kazusa" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected timeline event from msgStore.Log, got %s", rec.Body.String())
	}
}

func TestWorldCapabilitiesMatchDomainSchema(t *testing.T) {
	// Exact 21 keys from kazusa-ref/packages/client/src/index.ts:500-522 (DomainSchema, incl. #280 simulation).
	allowed := map[string]bool{
		"clock": true, "characters": true, "status": true, "chats": true, "observe": true,
		"timeline": true, "places": true, "location": true, "relationships": true, "attention": true,
		"desires": true, "stage": true, "models": true, "simulation": true, "general": true,
		"wiki": true, "brain": true, "usage": true, "context": true, "scene": true, "stats": true,
	}
	for k := range defaultCapabilities {
		if !allowed[k] {
			t.Fatalf("unrecognized capability key %q not in kazusa-ref DomainSchema", k)
		}
	}
}

func TestSimulationSettingsHTTPParity(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir, OwnerToken: "tok"}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	srv := NewServer(cfg, st, sim.NewWorld(st), location.NewWorldMap(), nil, stage.NewManager(st), perception.NewTraceRing(), providers.NewClient(1), voices.NewClient("", ""), nil, "", "")
	h := srv.Handler()

	// Visitor refused on manage-only simulation settings route.
	reqVis := httptest.NewRequest(http.MethodGet, "/kazusa/simulation/settings", nil)
	reqVis.Header.Set("Authorization", "Bearer tok")
	reqVis.Header.Set("X-Kazusa-Role", "visitor")
	recVis := httptest.NewRecorder()
	h.ServeHTTP(recVis, reqVis)
	if recVis.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for visitor on simulation/settings, got %d", recVis.Code)
	}

	// Owner reads defaults and saves overrides.
	reqSave := httptest.NewRequest(http.MethodPost, "/kazusa/simulation/settings/save", strings.NewReader(`{"overrides":{"slowAfterHours":4,"slowTurnMinutes":60,"minActivityMinutes":15}}`))
	reqSave.Header.Set("Authorization", "Bearer tok")
	recSave := httptest.NewRecorder()
	h.ServeHTTP(recSave, reqSave)
	if recSave.Code != http.StatusOK || !strings.Contains(recSave.Body.String(), `"slowTurnMinutes":60`) {
		t.Fatalf("expected 200 with updated settings, got %d %s", recSave.Code, recSave.Body.String())
	}
}

func TestFriendsParityHTTPAndPrivacy(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{DataDir: dir}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.SetWorldJSON("meta", map[string]any{"userId": "user:owner", "userName": "Sensei", "systemAgent": "arona"})
	_ = st.UpsertCharacter(store.Character{ID: "kazusa", Name: "Kazusa"})
	_ = st.UpsertCharacter(store.Character{ID: "airi", Name: "Airi"})
	_ = st.UpsertCharacter(store.Character{ID: "arona", Name: "Arona"})

	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "v4.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	friends := messaging.NewFriendsManager(st, nil)
	var woken []string
	svc := messaging.NewService(messaging.MessagingDeps{
		Store:    ms,
		Friends:  friends,
		NameOf:   func(id string) string { return id },
		NowSimMS: func() int64 { return 1_700_000_000_000 },
		OnReceive: func(agentID string, _ perception.Stimulus) {
			woken = append(woken, agentID)
		},
	})
	stg := stage.NewManager(st)
	srv := NewServer(cfg, st, sim.NewWorld(st), location.NewWorldMap(), nil, stg, perception.NewTraceRing(), providers.NewClient(1), voices.NewClient("", ""), nil, "", "")
	srv.friends = friends
	srv.AttachMessagingService(ms, svc)
	h := srv.Handler()

	// 1. GET /kazusa/friends excludes console agent (arona) and returns empty for console agent itself.
	recF := httptest.NewRecorder()
	h.ServeHTTP(recF, httptest.NewRequest(http.MethodGet, "/kazusa/friends?character=arona", nil))
	if recF.Code != http.StatusOK || !strings.Contains(recF.Body.String(), `"friends":[]`) {
		t.Fatalf("expected empty list for console agent, got %d %s", recF.Code, recF.Body.String())
	}

	// 2. Owner who is only watching gets 409 on POST /kazusa/friends/manage.
	recWatch := httptest.NewRecorder()
	h.ServeHTTP(recWatch, httptest.NewRequest(http.MethodPost, "/kazusa/friends/manage", strings.NewReader(`{"action":"add","who":"airi"}`)))
	if recWatch.Code != http.StatusConflict {
		t.Fatalf("expected 409 when watching, got %d %s", recWatch.Code, recWatch.Body.String())
	}

	// 3. Playing kazusa -> add airi sends shared notice into messaging_v4.sqlite and wakes airi!
	_ = stg.PlayAsPlayer("kazusa", "user:owner", "Sensei", 1_700_000_000_000, false)
	recAdd := httptest.NewRecorder()
	h.ServeHTTP(recAdd, httptest.NewRequest(http.MethodPost, "/kazusa/friends/manage", strings.NewReader(`{"action":"add","who":"airi","message":"Want parfait?"}`)))
	if recAdd.Code != http.StatusOK || !strings.Contains(recAdd.Body.String(), `"change":"asked"`) {
		t.Fatalf("expected asked, got %d %s", recAdd.Code, recAdd.Body.String())
	}
	if len(woken) != 1 || woken[0] != "airi" {
		t.Fatalf("expected airi woken on friend request, got %v", woken)
	}
	rows := ms.Log(messaging.LogWindow{Limit: 10})
	if len(rows) != 1 || !strings.Contains(rows[0].Params.Text, `sends a friend request: "Want parfait?"`) {
		t.Fatalf("expected friend request stored in messaging_v4.sqlite, got %+v", rows)
	}

	// 4. Airi accepts -> both become friends; then kazusa deletes airi -> PRIVATE notice ONLY to kazusa, airi NOT woken!
	if ch, err := svc.ManageFriend("airi", messaging.ManageFriendInput{Action: "add", Who: "kazusa"}, srv.castRosterMap()); err != nil || ch != messaging.FriendAccepted {
		t.Fatalf("expected accepted, got %q err=%v", ch, err)
	}
	woken = nil
	recDel := httptest.NewRecorder()
	h.ServeHTTP(recDel, httptest.NewRequest(http.MethodPost, "/kazusa/friends/manage", strings.NewReader(`{"action":"delete","who":"airi"}`)))
	if recDel.Code != http.StatusOK || !strings.Contains(recDel.Body.String(), `"change":"deleted"`) {
		t.Fatalf("expected deleted, got %d %s", recDel.Code, recDel.Body.String())
	}
	if len(woken) != 0 {
		t.Fatalf("unfriend must NOT wake or notify the deleted character, got woken=%v", woken)
	}
	allRows := ms.Log(messaging.LogWindow{Limit: 10})
	if len(allRows) != 3 || len(allRows[0].Audience) != 1 || allRows[0].Audience[0] != "kazusa" {
		t.Fatalf("expected delete notice private to kazusa only, got %+v", allRows[0])
	}
}

func TestWikiLintRespectsPersonalHeldPages(t *testing.T) {
	dir := t.TempDir()
	wikiDir := filepath.Join(dir, "shared", "wiki")
	wsDir := filepath.Join(dir, "workspaces")
	_ = os.MkdirAll(filepath.Join(wikiDir, "concepts"), 0o755)
	_ = os.MkdirAll(filepath.Join(wikiDir, "characters"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "rin", "wiki", "concepts"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "arona", "wiki", "concepts"), 0o755)

	// Upgraded world (a page uses `known:`): secret_held has personal page under rin (non-system),
	// secret_arona_only is held only by system agent arona (must still warn).
	_ = os.WriteFile(filepath.Join(wikiDir, "characters", "rin.md"), []byte("---\nname: Rin\nsummary: GSC acting president.\n---\nRin.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wikiDir, "concepts", "public_rule.md"), []byte("---\nname: Public Rule\nsummary: Known by Rin.\nknown:\n  rin: full\n---\nKnown.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wikiDir, "concepts", "secret_held.md"), []byte("---\nname: Secret Held\nsummary: Held personally by Rin.\nknown: {}\n---\nSecret.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wikiDir, "concepts", "secret_arona_only.md"), []byte("---\nname: Secret Arona Only\nsummary: Only in ARONA notes.\nknown: {}\n---\nSecret.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "rin", "wiki", "concepts", "secret_held.md"), []byte("---\nname: Secret Held\nsummary: My private notes.\n---\nNotes.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "arona", "wiki", "concepts", "secret_arona_only.md"), []byte("---\nname: Secret Arona Only\nsummary: System notes.\n---\nNotes.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"kazusa":{"systemAgent":"arona"}}`), 0o644)

	cfg := config.Config{DataDir: dir}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "rin", Name: "Rin"})
	_ = st.UpsertCharacter(store.Character{ID: "arona", Name: "ARONA"})

	srv := NewServer(cfg, st, sim.NewWorld(st), location.NewWorldMap(), nil, stage.NewManager(st), perception.NewTraceRing(), providers.NewClient(1), voices.NewClient("", ""), nil, wikiDir, wsDir)
	h := srv.Handler()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/kazusa/wiki/lint", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /kazusa/wiki/lint failed: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if strings.Contains(body, "secret_held") {
		t.Fatalf("expected no warning for secret_held (held personally by rin), got %s", body)
	}
	if !strings.Contains(body, "secret_arona_only") || !strings.Contains(body, "nobody knows it") {
		t.Fatalf("expected nobody knows it warning for secret_arona_only, got %s", body)
	}
}

func TestIsConsoleTurnSeparatesOperatorAndInWorldArona(t *testing.T) {
	dir := t.TempDir()
	wikiDir := filepath.Join(dir, "shared", "wiki")
	_ = os.MkdirAll(wikiDir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"kazusa":{"systemAgent":"arona","config":{"user":{"id":"user:sensei","name":"Sensei"}}}}`), 0o644)

	cfg := config.Config{DataDir: dir}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()

	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "v4.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	svc := messaging.NewService(messaging.MessagingDeps{Store: ms, NameOf: func(id string) string { return id }})
	// Register a canonical hashed direct chat between arona and user:sensei.
	canonID, _ := messaging.CanonicalConversationID("arona", "agent:arona:chat:direct:user:sensei")
	_ = ms.Register("m-op", messaging.MessageDelivery{
		ID: "m-op", Sequence: 1, Sender: "user:sensei", SenderName: "Sensei",
		ChatID: canonID, Audience: []string{"arona", "user:sensei"}, Timestamp: 1_700_000_000_000,
		Params: messaging.SendMessageParams{RequestID: "r-op", Text: "Hi ARONA", Type: "speech"},
	}, canonID, nil)

	srv := NewServer(cfg, st, sim.NewWorld(st), location.NewWorldMap(), nil, stage.NewManager(st), perception.NewTraceRing(), providers.NewClient(1), voices.NewClient("", ""), nil, wikiDir, filepath.Join(dir, "workspaces"))
	srv.AttachMessagingService(ms, svc)

	if !srv.isConsoleTurn("arona", "direct:user:sensei", "") {
		t.Fatalf("expected arona + direct:user:sensei to be console turn")
	}
	if !srv.isConsoleTurn("arona", canonID, "") {
		t.Fatalf("expected arona + canonical operator chat %q to be console turn", canonID)
	}
	if srv.isConsoleTurn("arona", "huddle:dvmmwivi8q", "agent:arona:chat:huddle:dvmmwivi8q") {
		t.Fatalf("expected arona + in-person huddle with Plana to be in-world turn, not console")
	}
	if srv.isConsoleTurn("arona", "tasks:arona", "") {
		t.Fatalf("expected arona + tasks to be in-world turn, not console")
	}
	if srv.isConsoleTurn("plana", "direct:user:sensei", "") {
		t.Fatalf("expected non-console character plana to never be console turn")
	}
}

func TestVoiceSpeakSingleflightAndPreSynthCacheHit(t *testing.T) {
	var ttsCalls atomic.Int32
	ttsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/speech/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"catalog":{"models":[{"name":"m1","task":"synthesis","languages":["en"],"voice_files":true,"files":[{"fetched":true}]}]}}`))
		case "/speech/load":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"type\":\"loaded\"}\n\n"))
		case "/speech/voices":
			w.WriteHeader(200)
		case "/v1/audio/speech":
			ttsCalls.Add(1)
			time.Sleep(80 * time.Millisecond)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write([]byte("RIFFFAKEWAVEBYTES"))
		default:
			w.WriteHeader(404)
		}
	}))
	defer ttsSrv.Close()

	dir := t.TempDir()
	wsDir := filepath.Join(dir, "workspaces")
	aliceWS := filepath.Join(wsDir, "alice")
	_ = os.MkdirAll(aliceWS, 0o755)
	wav := make([]byte, 64)
	copy(wav[0:4], "RIFF")
	copy(wav[8:12], "WAVE")
	if err := voices.SaveRecording(aliceWS, wav, voices.RecordingMeta{Source: "recording"}); err != nil {
		t.Fatal(err)
	}

	cfg := config.Config{DataDir: dir}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice"})
	_ = st.SetWorldJSON("provider_addresses", map[string]string{"speechcpp": ttsSrv.URL})
	_ = st.SetWorldJSON("model_selection", map[string]string{"voice": "speechcpp/m1"})

	srv := NewServer(cfg, st, sim.NewWorld(st), location.NewWorldMap(), nil, stage.NewManager(st), perception.NewTraceRing(), providers.NewClient(1), voices.NewClient("", ""), nil, "", wsDir)
	h := srv.Handler()

	// Fire 2 concurrent POST /kazusa/voice/speak calls -> singleflight must execute TTS only ONCE.
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/voice/speak", strings.NewReader(`{"id":"alice","text":"Hello Sensei!"}`)))
			if rec.Code != http.StatusOK || rec.Body.String() != "RIFFFAKEWAVEBYTES" {
				t.Errorf("unexpected speak resp: %d %q", rec.Code, rec.Body.String())
			}
		}()
	}
	wg.Wait()
	if got := ttsCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight to deduplicate concurrent TTS calls to 1, got %d", got)
	}

	// Third call hits shared ClipCache -> still 1 TTS call total.
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/kazusa/voice/speak", strings.NewReader(`{"id":"alice","text":"Hello Sensei!"}`)))
	if rec3.Code != http.StatusOK || ttsCalls.Load() != 1 {
		t.Fatalf("expected cached hit on 3rd call (calls=1), got code=%d calls=%d", rec3.Code, ttsCalls.Load())
	}
}
