package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func setupWavesRegressionServer(t *testing.T) (*Server, http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	worldDir := filepath.Join(dir, "world")
	wikiDir := filepath.Join(worldDir, "shared", "wiki")
	wsDir := filepath.Join(worldDir, "workspaces")
	for _, d := range []string{
		filepath.Join(wikiDir, "entities", "characters"),
		filepath.Join(wikiDir, "entities", "concepts"),
		filepath.Join(wsDir, "alice"),
		filepath.Join(wsDir, "bob"),
		filepath.Join(wsDir, "arona"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pkgJSON := `{"name":"test-world","kazusa":{"title":"Test World","systemAgent":"arona","defaultCharacters":["alice"]}}`
	if err := os.WriteFile(filepath.Join(worldDir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	aliceCard := "---\nid: alice\nkind: person\nname: Alice\n---\n\n# Alice\n\nA student.\n"
	if err := os.WriteFile(filepath.Join(wikiDir, "entities", "characters", "alice.md"), []byte(aliceCard), 0o644); err != nil {
		t.Fatal(err)
	}
	noteCard := "---\nid: secret-note\nkind: concept\nname: Secret Note\n---\n\n# Secret Note\n\nOriginal text.\n"
	if err := os.WriteFile(filepath.Join(wikiDir, "entities", "concepts", "secret-note.md"), []byte(noteCard), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dir, "kazusa.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice", Location: "cafe"})
	_ = st.UpsertCharacter(store.Character{ID: "bob", Name: "Bob", Location: "cafe"})
	_ = st.UpsertCharacter(store.Character{ID: "arona", Name: "Arona", Location: ""})

	w := sim.NewWorld(st)
	clk, err := clock.New(clock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = clk.Close() })
	stg := stage.NewManager(st)
	_ = stg.SetOnstage("alice", true, 1000)
	_ = stg.SetOnstage("bob", false, 1000)
	_ = stg.SetOnstage("arona", true, 1000)

	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "msg.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ms.Close() })
	friends := messaging.NewFriendsManager(st, func(_, _ string) bool { return true })
	msgSvc := messaging.NewService(messaging.MessagingDeps{
		Store:    ms,
		Friends:  friends,
		NowSimMS: func() int64 { return 1000 },
		NameOf:   func(id string) string { return id },
	})

	cfg := config.Config{OwnerToken: "owner-secret-token"}
	srv := NewServer(cfg, st, w, nil, nil, nil, nil, nil, nil, nil, wikiDir, wsDir)
	srv.clk = clk
	srv.stage = stg
	srv.friends = friends
	srv.AttachMessagingService(ms, msgSvc)
	return srv, srv.Handler(), dir
}

func doReq(t *testing.T, h http.Handler, method, path string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		switch v := body.(type) {
		case []byte:
			buf.Write(v)
		default:
			if err := json.NewEncoder(&buf).Encode(v); err != nil {
				t.Fatal(err)
			}
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	if body != nil {
		if _, isBytes := body.([]byte); !isBytes {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWaves123AuthPrivacyAndPlayAsParity(t *testing.T) {
	srv, h, _ := setupWavesRegressionServer(t)
	ownerH := map[string]string{"Authorization": "Bearer owner-secret-token"}
	collabH := map[string]string{
		"Authorization":   "Bearer owner-secret-token",
		"X-Kazusa-Role":   "collaborator",
		"X-Kazusa-Person": `{"id":"user:collab-1","name":"Collab 1"}`,
	}
	collab2H := map[string]string{
		"Authorization":   "Bearer owner-secret-token",
		"X-Kazusa-Role":   "collaborator",
		"X-Kazusa-Person": `{"id":"user:collab-2","name":"Collab 2"}`,
	}
	visitorH := map[string]string{
		"Authorization": "Bearer owner-secret-token",
		"X-Kazusa-Role": "visitor",
	}

	// 1. Non-owner refused access to systemAgent (arona) across brain/trace, wiki/character, wiki/page, wiki/source.
	for _, p := range []string{
		"/kazusa/brain/trace?id=arona",
		"/kazusa/wiki/character?id=arona",
		"/kazusa/wiki/page?id=alice&agent=arona",
		"/kazusa/wiki/source?id=alice&agent=arona",
	} {
		rec := doReq(t, h, "GET", p, nil, visitorH)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for visitor on %s, got %d body=%s", p, rec.Code, rec.Body.String())
		}
	}
	// Owner allowed on systemAgent.
	if rec := doReq(t, h, "GET", "/kazusa/brain/trace?id=arona", nil, ownerH); rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for owner on brain/trace?id=arona, got %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. SSE privacy translation strips clock.hold and systemAgent status for non-owner viewers.
	_, _ = srv.clk.SetHold(clock.Hold{Provider: "openai", Problem: "key", At: 1000})
	clockEv := sim.StreamEvent{Kind: "clock.hold"}
	ownerFrames := srv.translateSimEventForViewer(clockEv, "owner", "user:owner")
	visitorFrames := srv.translateSimEventForViewer(clockEv, "visitor", "")
	if len(ownerFrames) != 1 || len(visitorFrames) != 1 {
		t.Fatalf("expected 1 clock frame each")
	}
	if oc, _ := ownerFrames[0]["clock"].(map[string]any); oc["hold"] == nil {
		t.Fatalf("owner should retain clock.hold, got %+v", oc)
	}
	if vc, _ := visitorFrames[0]["clock"].(map[string]any); vc["hold"] != nil {
		t.Fatalf("visitor must have clock.hold stripped, got %+v", vc)
	}
	sysEv := sim.StreamEvent{Kind: "status", Actors: []string{"arona"}}
	if vf := srv.translateSimEventForViewer(sysEv, "visitor", ""); len(vf) != 0 {
		t.Fatalf("visitor must not see systemAgent status event, got %+v", vf)
	}

	// 3. PlayAs brings offstage bob onstage for collab-1, rejects hijack by collab-2 with 400,
	//    and returns bob back offstage when collab-1 releases.
	if rec := doReq(t, h, "POST", "/kazusa/player", map[string]any{"characterId": "bob"}, collabH); rec.Code != http.StatusOK {
		t.Fatalf("collab-1 play bob failed: %d %s", rec.Code, rec.Body.String())
	}
	if !srv.stage.Get("bob").Onstage || srv.stage.Get("bob").PlayedBy != "user:collab-1" {
		t.Fatalf("expected bob onstage & played by user:collab-1, got %+v", srv.stage.Get("bob"))
	}
	if rec := doReq(t, h, "POST", "/kazusa/player", map[string]any{"characterId": "bob"}, collab2H); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 hijack rejection for collab-2, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/kazusa/player", map[string]any{"characterId": nil}, collabH); rec.Code != http.StatusOK {
		t.Fatalf("collab-1 release failed: %d %s", rec.Code, rec.Body.String())
	}
	if srv.stage.Get("bob").Onstage {
		t.Fatalf("expected collaborator-brought-on bob to return offstage after release, got %+v", srv.stage.Get("bob"))
	}

	// 4. POST /kazusa/model (ref:null) & /thinking (level:null) clear overrides + 404/409 parity; /memory/consolidate accepts "agent".
	_ = srv.store.SaveProviderKey("openai", "sk-test", "https://api.openai.com/v1", "gpt-4o-mini")
	if rec := doReq(t, h, "POST", "/kazusa/model", map[string]any{"ref": "openai/nonexistent-model"}, ownerH); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown model ref, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/kazusa/model", map[string]any{"ref": "openai/gpt-4o-mini", "agentId": "ghost-agent"}, ownerH); rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown agentId, got %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/kazusa/model", map[string]any{"ref": "openai/gpt-4o-mini"}, ownerH); rec.Code != http.StatusOK {
		t.Fatalf("set model failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/kazusa/model", map[string]any{"ref": nil}, ownerH); rec.Code != http.StatusOK {
		t.Fatalf("clear model failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/kazusa/thinking", map[string]any{"level": "ultra-invalid"}, ownerH); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid thinking level, got %d %s", rec.Code, rec.Body.String())
	}
	// gpt-4o-mini has no provider-reported thinkingLevels (heuristic fallback removed), so "low" -> 409.
	if rec := doReq(t, h, "POST", "/kazusa/thinking", map[string]any{"level": "low"}, ownerH); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for model without reported thinkingLevels, got %d %s", rec.Code, rec.Body.String())
	}
	// Register a custom model that advertises thinkingLevels ["off","low","high"] -> 200 on "low" & null clear.
	_ = srv.store.SetWorldJSON("custom_providers", []providers.CustomProvider{{
		ID:      "custom-1",
		Label:   "Thinking Test",
		Address: "http://127.0.0.1:9999/v1",
		Models: []providers.CustomModel{{
			ID:     "think-1",
			Name:   "Think 1",
			Use:    "chat",
			Reasoning: true,
			ThinkingLevels: []models.ThinkingOption{
				{ID: "off", Label: "Off"},
				{ID: "low", Label: "Low"},
				{ID: "high", Label: "High"},
			},
			ThinkingDefault: "low",
		}},
	}})
	if rec := doReq(t, h, "POST", "/kazusa/model", map[string]any{"ref": "custom-1/think-1"}, ownerH); rec.Code != http.StatusOK {
		t.Fatalf("select custom thinking model failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/kazusa/thinking", map[string]any{"level": "low"}, ownerH); rec.Code != http.StatusOK {
		t.Fatalf("set thinking failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/kazusa/thinking", map[string]any{"level": nil}, ownerH); rec.Code != http.StatusOK {
		t.Fatalf("clear thinking failed: %d %s", rec.Code, rec.Body.String())
	}

	// 5. Wave 3 validation guards: friends, wiki/page, wiki/reach, wiki/delete, picture/upload, voice/record, voice/speak.
	if rec := doReq(t, h, "GET", "/kazusa/friends", nil, ownerH); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on GET /kazusa/friends without character, got %d", rec.Code)
	}
	if rec := doReq(t, h, "GET", "/kazusa/wiki/page", nil, ownerH); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on GET /kazusa/wiki/page without id, got %d", rec.Code)
	}
	if rec := doReq(t, h, "GET", "/kazusa/wiki/reach", nil, ownerH); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on GET /kazusa/wiki/reach without id, got %d", rec.Code)
	}
	// Stale base hash on wiki/delete -> 409 Conflict.
	if rec := doReq(t, h, "POST", "/kazusa/wiki/delete", map[string]any{"id": "secret-note", "base": "stale-hash"}, ownerH); rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale hash wiki/delete, got %d %s", rec.Code, rec.Body.String())
	}
	// Deleting active cast character's world person page -> 400 Bad Request.
	if rec := doReq(t, h, "POST", "/kazusa/wiki/delete", map[string]any{"id": "alice"}, ownerH); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 deleting active cast character page, got %d %s", rec.Code, rec.Body.String())
	}
	// GIF rejected on general/picture/upload -> 400.
	gifHeader := []byte("GIF89a\x01\x00\x01\x00\x00\x00\x00;")
	if rec := doReq(t, h, "POST", "/kazusa/general/picture/upload?kind=cover", gifHeader, map[string]string{
		"Authorization": "Bearer owner-secret-token",
		"Content-Type":  "image/gif",
	}); rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 rejecting GIF on general/picture/upload, got %d %s", rec.Code, rec.Body.String())
	}
	// Non-WAV rejected on voice/record -> 415.
	if rec := doReq(t, h, "POST", "/kazusa/voice/record?id=alice", []byte("not-a-wav"), ownerH); rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("expected 415 on non-WAV voice/record, got %d %s", rec.Code, rec.Body.String())
	}
	// Visitor blocked on voice/speak when voice_settings.when defaults to "players" -> 403.
	if rec := doReq(t, h, "POST", "/kazusa/voice/speak", map[string]any{"id": "alice", "text": "hello"}, visitorH); rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for visitor on voice/speak when players-only, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(srv.loadWorldMeta().SystemAgent, "arona") {
		t.Fatalf("expected systemAgent=arona")
	}

	// 6. Gap 1: Associative recall (`recollectOnYourMind`) surfaces personal & world wiki pages.
	personalWikiDir := filepath.Join(srv.workspacesDir, "alice", "wiki", "concepts")
	if err := os.MkdirAll(personalWikiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	personalNote := "---\nname: Secret Note\n---\n\n# Secret Note\n\nAlice's private memory about the secret note.\n\n## Notes\n\n- 2026-12-28 (seen it, sure): Hidden beneath the cafe counter.\n"
	if err := os.WriteFile(filepath.Join(personalWikiDir, "secret-note.md"), []byte(personalNote), 0o644); err != nil {
		t.Fatal(err)
	}
	oym := srv.recollectOnYourMind("alice", "Did you see the Secret Note at the cafe?", "", "cafe", nil, 1798500000000, 1500)
	if !strings.Contains(oym, "Secret Note") || !strings.Contains(oym, "Hidden beneath the cafe counter") {
		t.Fatalf("expected recollectOnYourMind to surface Secret Note + personal note, got: %q", oym)
	}

	// 7. Gap 2a: GET /kazusa/wiki/page?id=secret-note&agent=alice returns world, personal, AND knowledge depth.
	recPage := doReq(t, h, "GET", "/kazusa/wiki/page?id=secret-note&agent=alice", nil, ownerH)
	if recPage.Code != http.StatusOK {
		t.Fatalf("GET /kazusa/wiki/page failed: %d %s", recPage.Code, recPage.Body.String())
	}
	var pageResp map[string]any
	if err := json.Unmarshal(recPage.Body.Bytes(), &pageResp); err != nil {
		t.Fatal(err)
	}
	if pageResp["world"] == nil || pageResp["personal"] == nil || pageResp["knowledge"] == nil {
		t.Fatalf("expected world, personal, and knowledge in wiki/page response, got %s", recPage.Body.String())
	}

	// 8. Gap 2b: POST /kazusa/wiki/delete on a place page removes it and relocates characters stationed there.
	placesDir := filepath.Join(srv.wikiDir, "entities", "places")
	if err := os.MkdirAll(placesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cafeMD := "---\nname: Cafe\nplace_id: cafe\nparent: town\n---\n\n# Cafe\n\nA small cafe.\n"
	townMD := "---\nname: Town\nplace_id: town\n---\n\n# Town\n\nMain town square.\n"
	if err := os.WriteFile(filepath.Join(placesDir, "cafe.md"), []byte(cafeMD), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(placesDir, "town.md"), []byte(townMD), 0o644); err != nil {
		t.Fatal(err)
	}
	srv.invalidateFullMemoryIndex()
	recDelPlace := doReq(t, h, "POST", "/kazusa/wiki/delete", map[string]any{"id": "cafe"}, ownerH)
	if recDelPlace.Code != http.StatusOK {
		t.Fatalf("deleting place cafe failed: %d %s", recDelPlace.Code, recDelPlace.Body.String())
	}
	var delPlaceResp struct {
		Relocated []struct {
			ID   string `json:"id"`
			From string `json:"from"`
			To   string `json:"to"`
		} `json:"relocated"`
	}
	if err := json.Unmarshal(recDelPlace.Body.Bytes(), &delPlaceResp); err != nil {
		t.Fatal(err)
	}
	if len(delPlaceResp.Relocated) == 0 || delPlaceResp.Relocated[0].To != "town" {
		t.Fatalf("expected characters at deleted cafe to relocate to parent town, got %s", recDelPlace.Body.String())
	}

	// 9. Gap 3: GET /kazusa/voice/cast returns real voiced character IDs and respects visitor permissions.
	if rec := doReq(t, h, "POST", "/kazusa/models/voice/select", map[string]any{"ref": "elevenlabs/eleven_v3"}, ownerH); rec.Code != http.StatusOK {
		t.Fatalf("models/voice/select failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(t, h, "POST", "/kazusa/voice/pick", map[string]any{
		"id": "alice", "provider": "elevenlabs", "voice": map[string]any{"id": "21m00Tcm4TlvDq8ikWAM", "name": "Rachel", "source": "preset"},
	}, ownerH); rec.Code != http.StatusOK {
		t.Fatalf("voice/pick failed: %d %s", rec.Code, rec.Body.String())
	}
	recCastOwner := doReq(t, h, "GET", "/kazusa/voice/cast", nil, ownerH)
	if recCastOwner.Code != http.StatusOK || !strings.Contains(recCastOwner.Body.String(), `"alice"`) {
		t.Fatalf("expected owner voice/cast to include alice, got %d %s", recCastOwner.Code, recCastOwner.Body.String())
	}
	recCastVisitor := doReq(t, h, "GET", "/kazusa/voice/cast", nil, visitorH)
	if recCastVisitor.Code != http.StatusOK || strings.Contains(recCastVisitor.Body.String(), `"alice"`) {
		t.Fatalf("expected visitor voice/cast to be empty when players-only, got %d %s", recCastVisitor.Code, recCastVisitor.Body.String())
	}
}
