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

	"github.com/f1yingbanana/kazusa-go/internal/bridges"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/timeline"
	"github.com/f1yingbanana/kazusa-go/internal/usage"
)

type failingPostTransport struct {
	removed []string
	postErr error
}

func (f *failingPostTransport) Post(string, bridges.OutgoingLine) error { return f.postErr }
func (f *failingPostTransport) Remove(_ string, mid string) error       { f.removed = append(f.removed, mid); return nil }
func (f *failingPostTransport) MarkUndelivered(bridges.IncomingLine, string) {
}
func (f *failingPostTransport) Check(string) bridges.ChannelCheck { return bridges.ChannelCheck{} }

func TestWave11ParitySecurityAndWiring(t *testing.T) {
	dir := t.TempDir()
	wikiDir := filepath.Join(dir, "world", "src", "wiki")
	wsDir := filepath.Join(dir, "world", "agents")
	_ = os.MkdirAll(filepath.Join(wikiDir, "entities"), 0o755)
	_ = os.MkdirAll(wsDir, 0o755)

	st, err := store.Open(filepath.Join(dir, "sim.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}

	// 1. store.SearchMemories escapes LIKE wildcards (`%`, `_`), DeleteCharacter tx, BackupTo atomic.
	if err := st.AppendMemory("alice", "100% real", "met bob_1", 1000); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendMemory("alice", "plain", "nothing special", 2000); err != nil {
		t.Fatal(err)
	}
	hits, err := st.SearchMemories("alice", "100%", 10)
	if err != nil || len(hits) != 1 || hits[0].Topic != "100% real" {
		t.Fatalf("expected literal '%%' match only, got err=%v hits=%+v", err, hits)
	}
	hits2, err := st.SearchMemories("alice", "bob_1", 10)
	if err != nil || len(hits2) != 1 || hits2[0].Content != "met bob_1" {
		t.Fatalf("expected literal '_' match only, got err=%v hits=%+v", err, hits2)
	}
	if err := st.UpsertCharacter(store.Character{ID: "temp", Name: "Temp", Location: "cafe"}); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.DeleteCharacter("temp"); err != nil || !ok {
		t.Fatalf("expected DeleteCharacter ok, got ok=%v err=%v", ok, err)
	}
	backupPath := filepath.Join(dir, "backup.sqlite")
	if err := st.BackupTo(backupPath); err != nil {
		t.Fatalf("BackupTo failed: %v", err)
	}
	if fi, err := os.Stat(backupPath); err != nil || fi.Size() == 0 {
		t.Fatalf("expected non-empty backup file, err=%v fi=%v", err, fi)
	}

	// 2. timeline.JournalKey priority: lines -> tunedOut -> taskId -> messageId.
	if got := timeline.JournalKey(timeline.JournalEvent{
		Kind: "message.sent",
		Payload: map[string]any{
			"lines":     []any{map[string]any{"messageId": "m1"}, map[string]any{"messageId": "m2"}},
			"tunedOut":  "to1",
			"taskId":    "t1",
			"messageId": "m0",
		},
	}); !strings.HasSuffix(got, ":m1,m2") {
		t.Fatalf("expected lines priority in JournalKey, got %q", got)
	}
	if got := timeline.JournalKey(timeline.JournalEvent{
		Kind:    "attention.decided",
		Payload: map[string]any{"tunedOut": "to1", "taskId": "t1", "messageId": "m0"},
	}); !strings.HasSuffix(got, ":to1") {
		t.Fatalf("expected tunedOut priority in JournalKey, got %q", got)
	}

	// 3. timeline.RegisterHTTP fails closed when isOwner == nil.
	tlMux := http.NewServeMux()
	ownerSaw := false
	timeline.RegisterHTTP(tlMux, nil, timeline.Sources{
		OwnerID: "user:owner",
		Ledger: func(timeline.QueryWindow) []timeline.JournalEvent {
			return []timeline.JournalEvent{
				{ID: "e1", Seq: 1, SimTime: 10, Kind: "message.sent", ChatID: "direct:arona", Actors: []string{"user:owner", "arona"}},
			}
		},
	})
	tlReq := httptest.NewRequest(http.MethodGet, "/kazusa/timeline", nil)
	tlRec := httptest.NewRecorder()
	tlMux.ServeHTTP(tlRec, tlReq)
	if tlRec.Code != http.StatusOK {
		t.Fatalf("timeline status=%d body=%s", tlRec.Code, tlRec.Body.String())
	}
	var tlResp struct {
		Events []timeline.JournalEvent `json:"events"`
	}
	_ = json.Unmarshal(tlRec.Body.Bytes(), &tlResp)
	for _, ev := range tlResp.Events {
		if ev.ID == "e1" {
			ownerSaw = true
		}
	}
	if ownerSaw {
		t.Fatalf("expected nil isOwner to fail closed and hide owner-only event")
	}

	// 4. usage clamps negative days to 1 and returns non-nil slices.
	uMux := http.NewServeMux()
	var gotStart, gotEnd string
	usage.RegisterHTTP(uMux, func(start, end string) (usage.SessionsUsageResult, error) {
		gotStart, gotEnd = start, end
		return usage.SessionsUsageResult{StartDate: start, EndDate: end}, nil
	})
	uRec := httptest.NewRecorder()
	uMux.ServeHTTP(uRec, httptest.NewRequest(http.MethodGet, "/kazusa/usage?days=-5", nil))
	if uRec.Code != http.StatusOK || gotStart != gotEnd {
		t.Fatalf("expected negative days clamped to 1 (start==end), got code=%d start=%q end=%q", uRec.Code, gotStart, gotEnd)
	}
	var uResp map[string]any
	_ = json.Unmarshal(uRec.Body.Bytes(), &uResp)
	for _, k := range []string{"byAgent", "byModel", "daily"} {
		if _, ok := uResp[k].([]any); !ok {
			t.Fatalf("expected non-nil array for %s, got %#v", k, uResp[k])
		}
	}

	// 5. recorder nil safety + atomic write without leftover tmp files.
	var nilRec *recorder.Recorder
	nilRec.RecordPromptFull(recorder.PromptRecord{AgentID: "a"})
	nilRec.RecordCall(map[string]any{"model": "m"})
	nilRec.RecordReply(map[string]any{"agentId": "a", "runId": "r", "reply": "ok"})
	recDir := filepath.Join(dir, "rec")
	rec := recorder.New(recDir, true)
	rec.RecordPrompt(100, "alice", "run1", "chat", "sys-prompt-content", "hi")
	rec.Close()
	if matches, _ := filepath.Glob(filepath.Join(recDir, "prompts", "system", "*.tmp")); len(matches) != 0 {
		t.Fatalf("unexpected leftover tmp files: %v", matches)
	}

	// 6. stage.Manager.Forget removes cache and byPerson entries so recreated IDs see fresh defaults.
	sm := stage.NewManager(st)
	if err := sm.SetOnstage("alice", false, 1000); err != nil {
		t.Fatal(err)
	}
	_ = st.DeleteAgentState("alice", "stage")
	sm.Forget("alice")
	if got := sm.Get("alice"); !got.Onstage {
		t.Fatalf("expected Forget to clear cached offstage entry and reload default onstage=true")
	}

	// 7. bridges.CoreBridge.AwaitPosted returns false when transport Post failed.
	ft := &failingPostTransport{postErr: os.ErrPermission}
	br := bridges.NewCoreBridge(bridges.BridgeDeps{
		ChatExists: func(string) bool { return true },
		PersonOf: func(string) *bridges.LinkedPerson {
			return &bridges.LinkedPerson{Person: "user:owner", ActorID: "alice", ActorName: "Alice"}
		},
		PostAsCharacter: func(chatID string, _ bridges.LinkedPerson, text, _ string, _ *bridges.IncomingPicture) (string, error) {
			return "deliv-fail", nil
		},
	})
	br.SetTransport(ft)
	br.SetLinks(map[string]bridges.BridgeLink{"group:g1": {Platform: "discord", ChannelID: "123456789012345678"}})
	br.Outgoing("group:g1", "deliv-fail", bridges.OutgoingLine{Name: "Alice", Text: "hi"})
	if br.AwaitPosted("deliv-fail") {
		t.Fatalf("expected AwaitPosted to return false when transport Post failed")
	}

	// 8. HTTP handler checks: /saves auth, wiki/delete traversal + invalid agent, messages missing chatId, collaborator console 403, phase1 nil guards.
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice", Location: "cafe"})
	_ = st.UpsertCharacter(store.Character{ID: "arona", Name: "Arona", Location: "shittim"})
	_ = st.SetWorldJSON("meta", map[string]any{"userId": "user:owner", "systemAgent": "arona"})
	_ = os.WriteFile(filepath.Join(dir, "world", "package.json"), []byte(`{"kazusa":{"systemAgent":"bob"}}`), 0o644)
	cfg := config.Config{DataDir: dir, OwnerToken: "secret-tok"}
	srv := NewServer(cfg, st, sim.NewWorld(st), location.NewWorldMap(), nil, sm, perception.NewTraceRing(), nil, nil, nil, wikiDir, wsDir)
	srv.memIndex = nil
	srv.worldMap = nil
	h := srv.Handler()

	// /saves requires Bearer token and owner role.
	rNoTok := httptest.NewRecorder()
	h.ServeHTTP(rNoTok, httptest.NewRequest(http.MethodGet, "/saves", nil))
	if rNoTok.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on /saves without token, got %d", rNoTok.Code)
	}
	reqCollabSaves := httptest.NewRequest(http.MethodGet, "/saves", nil)
	reqCollabSaves.Header.Set("Authorization", "Bearer secret-tok")
	reqCollabSaves.Header.Set("X-Kazusa-Role", "collaborator")
	rCollabSaves := httptest.NewRecorder()
	h.ServeHTTP(rCollabSaves, reqCollabSaves)
	if rCollabSaves.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on /saves for collaborator, got %d", rCollabSaves.Code)
	}

	// wiki/delete rejects path traversal and invalid agent.
	doJSON := func(method, path, body, role, person string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer secret-tok")
		if role != "" {
			req.Header.Set("X-Kazusa-Role", role)
		}
		if person != "" {
			req.Header.Set("X-Kazusa-Person", person)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	if r := doJSON(http.MethodPost, "/kazusa/wiki/delete", `{"id":"x","path":"../../secret.md"}`, "owner", ""); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on wiki/delete traversal, got %d body=%s", r.Code, r.Body.String())
	}
	if r := doJSON(http.MethodPost, "/kazusa/wiki/delete", `{"id":"x","agent":"nobody"}`, "owner", ""); r.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on wiki/delete invalid agent, got %d body=%s", r.Code, r.Body.String())
	}

	// GET /kazusa/messages requires chatId.
	if r := doJSON(http.MethodGet, "/kazusa/messages", "", "owner", ""); r.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on GET /kazusa/messages without chatId, got %d body=%s", r.Code, r.Body.String())
	}

	// Collaborator cannot target worn console face `bob` on POST /kazusa/send or /kazusa/chats/manage.
	collabPerson := `{"id":"user:p1","name":"P1"}`
	if r := doJSON(http.MethodPost, "/kazusa/send", `{"members":["bob"],"text":"hi"}`, "collaborator", collabPerson); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on collaborator targeting worn console face in send, got %d body=%s", r.Code, r.Body.String())
	}
	if r := doJSON(http.MethodPost, "/kazusa/chats/manage", `{"chatId":"direct:bob","action":"rename","title":"nope"}`, "collaborator", collabPerson); r.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on collaborator managing worn console chat, got %d body=%s", r.Code, r.Body.String())
	}

	// Phase1 nil guards do not panic.
	ftsRec := httptest.NewRecorder()
	srv.handleMemoryFTSSearch(ftsRec, httptest.NewRequest(http.MethodGet, "/api/memories/search?q=hi", nil))
	if ftsRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on handleMemoryFTSSearch with nil memIndex, got %d", ftsRec.Code)
	}
	placeRec := httptest.NewRecorder()
	pReq := httptest.NewRequest(http.MethodGet, "/api/places/cafe/routes", nil)
	pReq.SetPathValue("id", "cafe")
	srv.handlePlaceRoutes(placeRec, pReq)
	if placeRec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on handlePlaceRoutes with nil worldMap, got %d", placeRec.Code)
	}

	_ = st.UpsertCharacter(store.Character{ID: "charlie", Name: "Charlie", Location: "cafe"})
	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "msg.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	friends := messaging.NewFriendsManager(st, func(_, _ string) bool { return true })
	msgSvc := messaging.NewService(messaging.MessagingDeps{
		Store:    ms,
		Friends:  friends,
		NowSimMS: func() int64 { return 1000 },
		NameOf:   func(id string) string { return id },
	})
	srv.AttachMessagingService(ms, msgSvc)
	// Duplicate POST /kazusa/send returns status=duplicate cleanly without double appending.
	if err := sm.PlayAsPlayer("alice", "user:owner", "Owner", 1000, true); err != nil {
		t.Fatal(err)
	}
	r1 := doJSON(http.MethodPost, "/kazusa/send", `{"requestId":"dup-1","members":["charlie"],"text":"yo"}`, "owner", "")
	if r1.Code != http.StatusOK {
		t.Fatalf("first send failed: %d %s", r1.Code, r1.Body.String())
	}
	r2 := doJSON(http.MethodPost, "/kazusa/send", `{"requestId":"dup-1","members":["charlie"],"text":"yo"}`, "owner", "")
	if r2.Code != http.StatusOK || !strings.Contains(r2.Body.String(), `"status":"delivered"`) {
		t.Fatalf("expected status=delivered on idempotent retry (matching ref messaging.test.ts:1110), got %d %s", r2.Code, r2.Body.String())
	}
	var sentResp, retryResp struct {
		ChatID  string `json:"chatId"`
		Message struct {
			ID string `json:"id"`
		} `json:"message"`
	}
	_ = json.Unmarshal(r1.Body.Bytes(), &sentResp)
	_ = json.Unmarshal(r2.Body.Bytes(), &retryResp)
	if retryResp.Message.ID == "" || retryResp.Message.ID != sentResp.Message.ID {
		t.Fatalf("expected same message id on retry, first=%q retry=%q", sentResp.Message.ID, retryResp.Message.ID)
	}
	if rows, _ := st.RecentMessages(sentResp.ChatID, 10); len(rows) != 1 {
		t.Fatalf("expected single persisted message on duplicate retry, got %d rows", len(rows))
	}

	// 9. Delegated X-Kazusa-Role header is rejected (401) when OwnerToken is empty (`http/helpers.ts:204-213`).
	openSrv := NewServer(config.Config{DataDir: dir, OwnerToken: ""}, st, sim.NewWorld(st), location.NewWorldMap(), nil, sm, perception.NewTraceRing(), nil, nil, nil, wikiDir, wsDir)
	openH := openSrv.Handler()
	for _, path := range []string{"/saves", "/kazusa/general"} {
		spoofReq := httptest.NewRequest(http.MethodGet, path, nil)
		spoofReq.Header.Set("X-Kazusa-Role", "owner")
		spoofRec := httptest.NewRecorder()
		openH.ServeHTTP(spoofRec, spoofReq)
		if spoofRec.Code != http.StatusUnauthorized {
			t.Fatalf("expected 401 on %s with spoofed X-Kazusa-Role and empty OwnerToken, got %d", path, spoofRec.Code)
		}
	}

	// 10. POST /kazusa/general/save validates via world.ApplyGeneral even when package.json is absent.
	noPkgDir := t.TempDir()
	noPkgWiki := filepath.Join(noPkgDir, "world", "src", "wiki")
	_ = os.MkdirAll(noPkgWiki, 0o755)
	noPkgSrv := NewServer(config.Config{DataDir: noPkgDir, OwnerToken: ""}, st, sim.NewWorld(st), location.NewWorldMap(), nil, sm, perception.NewTraceRing(), nil, nil, nil, noPkgWiki, filepath.Join(noPkgDir, "world", "agents"))
	genRec := httptest.NewRecorder()
	genReq := httptest.NewRequest(http.MethodPost, "/kazusa/general/save", bytes.NewBufferString(`{"systemAgent":"ghost-id"}`))
	genReq.Header.Set("Content-Type", "application/json")
	noPkgSrv.Handler().ServeHTTP(genRec, genReq)
	if genRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on general/save with invalid systemAgent and no package.json, got %d body=%s", genRec.Code, genRec.Body.String())
	}

	// 11. GET /kazusa/usage?days=1 does not leak undated legacy usage_stats rows.
	_ = st.RecordUsage("openai", "gpt-test", 100, 50)
	usageRec := httptest.NewRecorder()
	openH.ServeHTTP(usageRec, httptest.NewRequest(http.MethodGet, "/kazusa/usage?days=1", nil))
	if usageRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /kazusa/usage?days=1, got %d body=%s", usageRec.Code, usageRec.Body.String())
	}
	var usageResp struct {
		Totals struct {
			TotalTokens int `json:"totalTokens"`
		} `json:"totals"`
	}
	_ = json.Unmarshal(usageRec.Body.Bytes(), &usageResp)
	if usageResp.Totals.TotalTokens != 0 {
		t.Fatalf("expected undated legacy usage_stats excluded from windowed usage query, got totalTokens=%d", usageResp.Totals.TotalTokens)
	}
}
