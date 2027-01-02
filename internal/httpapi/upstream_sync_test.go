package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/timeline"
)

func TestUpstream291To295Parity(t *testing.T) {
	dir := t.TempDir()

	// #291: models/ready gate + clock starts paused & LoadedSave clears stale hold.
	done := models.ModelsLoading()
	if models.ModelsReady() {
		t.Fatal("expected models unready during loading")
	}
	called := false
	models.OnceModelsReady(func() { called = true })
	if called {
		t.Fatal("expected waiter held until models ready")
	}
	done()
	if !models.ModelsReady() || !called {
		t.Fatal("expected models ready and waiter invoked")
	}
	stClock, err := store.Open(filepath.Join(dir, "clock.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer stClock.Close()
	_ = stClock.MigrateSimTables()
	cStore := sqliteClockStore{st: stClock}
	_ = cStore.Save(clock.PersistedRecord{SimTime: 1000, Speed: 0, Hold: &clock.Hold{Provider: "openai", Problem: "key"}})
	clk, err := clock.New(clock.Options{Store: cStore, StartPaused: true, LoadedSave: false})
	if err != nil {
		t.Fatal(err)
	}
	if err := clk.Init(); err != nil {
		t.Fatal(err)
	}
	if snap := clk.Now(); snap.Speed != 0 || snap.Hold == nil {
		t.Fatalf("expected paused with preserved hold when LoadedSave=false, got %+v", snap)
	}
	clkLoaded, err := clock.New(clock.Options{Store: cStore, StartPaused: true, LoadedSave: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := clkLoaded.Init(); err != nil {
		t.Fatal(err)
	}
	if snap := clkLoaded.Now(); snap.Speed != 0 || snap.Hold != nil {
		t.Fatalf("expected paused with cleared hold when LoadedSave=true, got %+v", snap)
	}

	// #292: NearestStory & WithNearestStory guarantee a slot when >= StorySought (0.55).
	nearScore := 0.62
	farScore := 0.30
	storyNear := memory.RenderEntityInput{ID: "story-near", Personal: &markdown.Page{ID: "story-near", Kind: "story"}, Recalled: &nearScore}
	storyFar := memory.RenderEntityInput{ID: "story-far", Personal: &markdown.Page{ID: "story-far", Kind: "story"}, Recalled: &farScore}
	e1 := memory.RenderEntityInput{ID: "p1"}
	e2 := memory.RenderEntityInput{ID: "p2"}
	got := memory.WithNearestStory([]memory.RenderEntityInput{e1, e2, storyNear}, []memory.RenderEntityInput{e1, e2})
	if len(got) != 2 || got[1].ID != "story-near" {
		t.Fatalf("expected story-near to take last slot, got %+v", got)
	}
	gotFar := memory.WithNearestStory([]memory.RenderEntityInput{e1, e2, storyFar}, []memory.RenderEntityInput{e1, e2})
	if len(gotFar) != 2 || gotFar[1].ID != "p2" {
		t.Fatalf("expected story-far below 0.55 not to replace slot, got %+v", gotFar)
	}

	// #293: TimelineKindOf & GET /kazusa/timeline?kinds=message.spoken vs message.texted.
	if got := timeline.TimelineKindOf(timeline.JournalEvent{Kind: "message.sent", ChatID: "huddle:h1"}); got != "message.spoken" {
		t.Fatalf("expected message.spoken, got %q", got)
	}
	if got := timeline.TimelineKindOf(timeline.JournalEvent{Kind: "message.sent", ChatID: "direct:bob"}); got != "message.texted" {
		t.Fatalf("expected message.texted, got %q", got)
	}
	var seenSaid string
	tlMux := http.NewServeMux()
	timeline.RegisterHTTP(tlMux, func(*http.Request) bool { return true }, timeline.Sources{
		Messages: func(w timeline.QueryWindow) []timeline.JournalEvent {
			seenSaid = w.Said
			return []timeline.JournalEvent{
				{ID: "s1", SimTime: 20, Kind: "message.sent", ChatID: "huddle:h1", Actors: []string{"alice"}},
				{ID: "t1", SimTime: 10, Kind: "message.sent", ChatID: "direct:bob", Actors: []string{"alice"}},
			}
		},
	})
	tlRec := httptest.NewRecorder()
	tlMux.ServeHTTP(tlRec, httptest.NewRequest(http.MethodGet, "/kazusa/timeline?kinds=message.spoken", nil))
	if seenSaid != "spoken" || !strings.Contains(tlRec.Body.String(), `"huddle:h1"`) || strings.Contains(tlRec.Body.String(), `"direct:bob"`) {
		t.Fatalf("expected only spoken message with said=spoken, seenSaid=%q body=%s", seenSaid, tlRec.Body.String())
	}
	legacyRec := httptest.NewRecorder()
	tlMux.ServeHTTP(legacyRec, httptest.NewRequest(http.MethodGet, "/kazusa/timeline?kinds=message.sent", nil))
	if !strings.Contains(legacyRec.Body.String(), `"events":[]`) {
		t.Fatalf("expected legacy kinds=message.sent to return empty events (#293), got %s", legacyRec.Body.String())
	}

	// #294: Starting friends frontmatter (`friends: true/false`), ListOf fields, and POST /kazusa/friends/start.
	wikiDir := filepath.Join(dir, "world", "src", "wiki")
	wsDir := filepath.Join(dir, "world", "workspaces")
	_ = os.MkdirAll(filepath.Join(wsDir, "alice", "wiki", "entities"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "bob", "wiki", "entities"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "alice", "wiki", "entities", "bob.md"), []byte("---\nname: Bob\nlearned: always known\n---\n"), 0o644)
	_ = os.WriteFile(filepath.Join(wsDir, "bob", "wiki", "entities", "alice.md"), []byte("---\nname: Alice\nlearned: always known\n---\n"), 0o644)

	are, setStart, _ := memory.NewStartingFriends(wsDir)
	if !are("alice", "bob") {
		t.Fatal("expected mutual always-known pair to start as friends")
	}
	if err := setStart("alice", "bob", false); err != nil {
		t.Fatal(err)
	}
	if are("alice", "bob") {
		t.Fatal("expected explicit friends: false to override always known")
	}

	st, err := store.Open(filepath.Join(dir, "sim.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice", Location: "cafe"})
	_ = st.UpsertCharacter(store.Character{ID: "bob", Name: "Bob", Location: "cafe"})
	friends := messaging.NewFriendsManager(st, are)
	friends.SetStarter(setStart)
	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "msg.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	msgSvc := messaging.NewService(messaging.MessagingDeps{Store: ms, Friends: friends, NowSimMS: func() int64 { return 1000 }})
	srv := NewServer(config.Config{DataDir: dir}, st, sim.NewWorld(st), location.NewWorldMap(), nil, stage.NewManager(st), perception.NewTraceRing(), nil, nil, nil, wikiDir, wsDir)
	srv.AttachMessagingService(ms, msgSvc)
	srv.AttachPhase1Engines(nil, friends, nil, nil)
	h := srv.Handler()

	fsRec := httptest.NewRecorder()
	fsReq := httptest.NewRequest(http.MethodPost, "/kazusa/friends/start", bytes.NewBufferString(`{"pair":["alice","bob"],"friends":true}`))
	fsReq.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(fsRec, fsReq)
	if fsRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on POST /kazusa/friends/start, got %d %s", fsRec.Code, fsRec.Body.String())
	}
	flRec := httptest.NewRecorder()
	h.ServeHTTP(flRec, httptest.NewRequest(http.MethodGet, "/kazusa/friends?character=alice", nil))
	var fl messaging.FriendList
	_ = json.Unmarshal(flRec.Body.Bytes(), &fl)
	if len(fl.Starting) != 1 || fl.Starting[0] != "bob" || fl.Settled == nil || fl.Ended == nil {
		t.Fatalf("expected bob in starting with non-nil settled/ended, got %+v", fl)
	}

	// #293 MessageStore.Log Said filter (huddle vs direct).
	_, _ = msgSvc.Send("alice", "Alice", messaging.SendRequest{RequestID: "d1", SessionKey: "agent:alice:chat:direct:bob", Text: "text line"}, map[string]bool{"alice": true, "bob": true}, false)
	spokenLogs := ms.Log(messaging.LogWindow{Limit: 10, Said: "spoken"})
	textedLogs := ms.Log(messaging.LogWindow{Limit: 10, Said: "texted"})
	if len(spokenLogs) != 0 || len(textedLogs) != 1 {
		t.Fatalf("expected 0 spoken and 1 texted log, got spoken=%d texted=%d", len(spokenLogs), len(textedLogs))
	}

	// #295: voice-tools reminder emitted after voice-anchor for normal characters, omitted for console.
	_ = os.MkdirAll(filepath.Join(wikiDir, "characters"), 0o755)
	_ = os.WriteFile(filepath.Join(wikiDir, "characters", "alice.md"), []byte("---\nname: Alice\n---\n# Alice\n\nA quiet student.\n\n## Voice\nKnown by: alice\n\nSoft and direct.\n"), 0o644)
	_, msgs, _, _, _ := srv.assembleKazusaContext(
		context.Background(), "alice", "alice", "alice", "direct:bob", "hi", 1000, false, false,
		worldPackageMeta{UserID: "user:sensei", UserName: "Sensei"}, core.ConsoleIDs{Agent: "arona", Member: "arona"},
	)
	joined := ""
	for _, m := range msgs {
		joined += m.Content + "\n"
	}
	if !strings.Contains(joined, "You speak, text and act only through tool calls.") {
		t.Fatalf("expected #295 voice-tools reminder in messages for normal character, got:\n%s", joined)
	}
	_, opMsgs, _, _, _ := srv.assembleKazusaContext(
		context.Background(), "arona", "arona", "arona", "direct:user:sensei", "hi", 1000, true, true,
		worldPackageMeta{UserID: "user:sensei", UserName: "Sensei"}, core.ConsoleIDs{Agent: "arona", Member: "arona"},
	)
	opJoined := ""
	for _, m := range opMsgs {
		opJoined += m.Content + "\n"
	}
	if strings.Contains(opJoined, "You speak, text and act only through tool calls.") {
		t.Fatalf("expected #295 voice-tools reminder omitted for console, got:\n%s", opJoined)
	}
}
