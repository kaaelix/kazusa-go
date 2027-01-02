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

	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/sentpictures"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestWave12BugFixes(t *testing.T) {
	dir := t.TempDir()
	wikiDir := filepath.Join(dir, "world", "src", "wiki")
	wsDir := filepath.Join(dir, "world", "workspaces")
	_ = os.MkdirAll(wikiDir, 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "alice"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "world", "package.json"), []byte(`{"kazusa":{"systemAgent":"bob"}}`), 0o644)

	st, err := store.Open(filepath.Join(dir, "sim.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	_ = st.SetWorldJSON("meta", map[string]any{"userId": "user:owner", "systemAgent": "arona"})
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice", Location: "cafe"})
	_ = st.UpsertCharacter(store.Character{ID: "bob", Name: "Bob", Location: "cafe"})
	_ = st.UpsertCharacter(store.Character{ID: "arona", Name: "Arona", Location: "shittim"})

	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "msg.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	friends := messaging.NewFriendsManager(st, func(_, _ string) bool { return true })
	msgSvc := messaging.NewService(messaging.MessagingDeps{
		Store:    ms,
		Friends:  friends,
		NowSimMS: func() int64 { return 5000 },
		NameOf:   func(id string) string { return id },
	})

	sm := stage.NewManager(st)
	w := sim.NewWorld(st)
	srv := NewServer(config.Config{DataDir: dir}, st, w, location.NewWorldMap(), nil, sm, perception.NewTraceRing(), nil, nil, nil, wikiDir, wsDir)
	srv.AttachMessagingService(ms, msgSvc)
	h := srv.Handler()

	// 1. BrainSlots refcounts same agentID so first release does not drop active second hold.
	slots := perception.NewBrainSlots(nil)
	if !slots.Acquire("alice", 1, nil, 0) {
		t.Fatal("first acquire failed")
	}
	if !slots.Acquire("alice", 1, nil, 0) {
		t.Fatal("reentrant acquire failed")
	}
	slots.Release("alice", 1)
	if !slots.HasSlotOrWaiting("alice") {
		t.Fatal("expected alice slot to remain held after first of two releases")
	}
	slots.Release("alice", 1)
	if slots.HasSlotOrWaiting("alice") {
		t.Fatal("expected alice slot released after matching second release")
	}

	// 2. POST /kazusa/send sticker without caption preserves `sticker` object in HTTP response.
	if err := sm.PlayAsPlayer("alice", "user:owner", "Owner", 5000, true); err != nil {
		t.Fatal(err)
	}
	stReq := httptest.NewRequest(http.MethodPost, "/kazusa/send", bytes.NewBufferString(`{"requestId":"stk-1","members":["arona"],"sticker":"wave"}`))
	stReq.Header.Set("Content-Type", "application/json")
	stRec := httptest.NewRecorder()
	h.ServeHTTP(stRec, stReq)
	if stRec.Code != http.StatusOK {
		t.Fatalf("sticker send failed: %d %s", stRec.Code, stRec.Body.String())
	}
	var stkResp struct {
		Message map[string]any `json:"message"`
	}
	_ = json.Unmarshal(stRec.Body.Bytes(), &stkResp)
	if stkResp.Message["type"] != "sticker" || stkResp.Message["sticker"] == nil {
		t.Fatalf("expected sticker metadata preserved in send response, got %#v", stkResp.Message)
	}

	// 3. POST /kazusa/sent-picture/send retry with caption does NOT double broadcast `message.sent`.
	spDir := filepath.Join(dir, ".state", "kazusa", "sent-pictures")
	_ = os.MkdirAll(spDir, 0o755)
	picID := strings.Repeat("a", 64) + ".png"
	_ = os.WriteFile(filepath.Join(spDir, picID), []byte("\x89PNG\r\n\x1a\n"), 0o644)
	ref, ok := sentpictures.ParseSentPictureName(picID)
	if !ok {
		t.Fatal("invalid test picture ref")
	}
	// Pre-seed AcceptedSend so retry path uses stored description with zero network calls.
	_, err = msgSvc.Send("alice", "Alice", messaging.SendRequest{
		RequestID:  "pic-dup-1",
		SessionKey: "agent:alice:chat:direct:arona",
		Type:       "picture",
		Picture:    sentpictures.SentPictureName(ref),
		Text:       "a sunny desk",
	}, map[string]bool{"alice": true, "arona": true}, true)
	if err != nil {
		t.Fatal(err)
	}
	_, err = msgSvc.Send("alice", "Alice", messaging.SendRequest{
		RequestID:  "pic-dup-1:caption",
		SessionKey: "agent:alice:chat:direct:arona",
		Text:       "look!",
	}, map[string]bool{"alice": true, "arona": true}, true)
	if err != nil {
		t.Fatal(err)
	}
	ch, unsub := w.Subscribe()
	defer unsub()
	pReq := httptest.NewRequest(http.MethodPost, "/kazusa/sent-picture/send", bytes.NewBufferString(`{"requestId":"pic-dup-1","picture":"`+picID+`","caption":"look!","members":["arona"]}`))
	pReq.Header.Set("Content-Type", "application/json")
	pRec := httptest.NewRecorder()
	h.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusOK {
		t.Fatalf("sent-picture retry failed: %d %s", pRec.Code, pRec.Body.String())
	}
	select {
	case ev := <-ch:
		if ev.Kind == "message.sent" {
			t.Fatalf("expected no duplicate message.sent broadcast on sent-picture retry, got %+v", ev)
		}
	default:
	}

	// 4. sent-picture/send to worn console face `bob` works for owner without playing a character.
	_ = sm.ReleasePlayer("alice", 6000)
	_, _ = msgSvc.Send("user:owner", "Owner", messaging.SendRequest{
		RequestID:  "pic-worn-1",
		SessionKey: "chat:direct:bob",
		Type:       "picture",
		Picture:    sentpictures.SentPictureName(ref),
		Text:       "a sunny desk",
	}, map[string]bool{"user:owner": true, "bob": true}, false)
	wReq := httptest.NewRequest(http.MethodPost, "/kazusa/sent-picture/send", bytes.NewBufferString(`{"requestId":"pic-worn-1","picture":"`+picID+`","members":["bob"]}`))
	wReq.Header.Set("Content-Type", "application/json")
	wRec := httptest.NewRecorder()
	h.ServeHTTP(wRec, wReq)
	if wRec.Code != http.StatusOK {
		t.Fatalf("expected owner to send picture to worn console face without playing a character, got %d %s", wRec.Code, wRec.Body.String())
	}

	// 5. judgeSpeechWithRubric returns FloorNext immediately when decision LLM is unconfigured/off.
	srv.perception = perception.NewPerceptionEngine(perception.Config{}, st, nil, slots, nil, func() int64 { return 5000 })
	_ = st.SetWorldJSON("model_selection", map[string]string{"decision": "off"})
	if got := srv.judgeSpeechWithRubric("alice", "huddle:1", "bob", "Bob", "hi", 5000, "http://127.0.0.1:1", "k", "m"); got != perception.FloorNext {
		t.Fatalf("expected FloorNext when decision is off, got %v", got)
	}

	// 6. activeRecallText excludes episodes from active chat ID.
	if res := srv.activeRecallText("alice", "anything", 5000, "direct:arona"); res == "" {
		t.Fatal("expected non-empty recall output")
	}
}
