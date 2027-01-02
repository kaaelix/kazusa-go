package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestWave5PureHelpersParity(t *testing.T) {
	// 1. DeliveryLineCost uses Sender ID, not SenderName.
	shortID := MessageDelivery{Sender: "a", SenderName: "Very Long Display Name", Params: SendMessageParams{Text: "hi"}}
	longID := MessageDelivery{Sender: "abcdefghijklmnopqrstuvwxyz", SenderName: "A", Params: SendMessageParams{Text: "hi"}}
	if DeliveryLineCost(longID) <= DeliveryLineCost(shortID) {
		t.Fatalf("expected DeliveryLineCost to use Sender ID, got short=%d long=%d", DeliveryLineCost(shortID), DeliveryLineCost(longID))
	}

	// 2. SpokenWords: sound cues vs normal emphasis, emoji rows, preserved text symbols, flags & BMP emoji.
	if got := SpokenWords("I *smile* and *sigh* today"); got != "I smile and today" {
		t.Fatalf("unexpected SpokenWords emphasis/sound result: %q", got)
	}
	if got := SpokenWords("hello 😀!"); got != "hello!" {
		t.Fatalf("expected dangling space before punctuation stripped, got %q", got)
	}
	if got := SpokenWords("la ♪ ♡ ✓ ✦ ✿ 🇯🇵 ⭐"); got != "la ♪ ♡ ✓ ✦ ✿" {
		t.Fatalf("unexpected SpokenWords symbol/flag/BMP result: %q", got)
	}
	if got := SpokenWords("a *한숨* b *ため息* c *深い溜息*"); got != "a b c 深い溜息" {
		t.Fatalf("unexpected CJK SOUND_MADE result: %q", got)
	}

	// 3. FaceLines splits adjacent tags without splitting pre-existing newlines.
	gotLines := FaceLines("hi\nthere [face=happy][face=sad]")
	if len(gotLines) != 3 || gotLines[0] != "hi\nthere" || gotLines[1] != "[face=happy]" || gotLines[2] != "[face=sad]" {
		t.Fatalf("unexpected FaceLines: %#v", gotLines)
	}

	// 4. ParseChatSession 512-char limit, ChatAddress anchored prefix, MessagingID no HTML escape.
	tooLong := "agent:alice:chat:group:" + strings.Repeat("a", 500)
	if _, err := ParseChatSession(tooLong); err == nil {
		t.Fatal("expected ParseChatSession to reject >512 char key")
	}
	if got := ChatAddress("foo:chat:direct:bob"); got != "foo:chat:direct:bob" {
		t.Fatalf("expected ChatAddress not to strip non-agent prefix, got %q", got)
	}
	if got := ChatAddress("agent:alice:chat:direct:bob"); got != "chat:direct:bob" {
		t.Fatalf("unexpected ChatAddress: %q", got)
	}
	if raw := MessagingID([]string{"a<b&c>d"}); raw == "" {
		t.Fatal("unexpected empty MessagingID")
	}

	// 5. ConversationID("direct", ...) matches CanonicalConversationID.
	canon, err := CanonicalConversationID("alice", "agent:alice:chat:direct:bob")
	if err != nil {
		t.Fatal(err)
	}
	if got := ConversationID("direct", []string{"bob", "alice"}); got != canon {
		t.Fatalf("ConversationID mismatch: got=%q want=%q", got, canon)
	}

	// 6. Floors.Contested detects self-contention across plans with non-nil empty Speaking.
	fl := NewFloors()
	fl.CutIn("huddle:1", "alice", "plan-1")
	facts := fl.Contested("huddle:1", "alice", "plan-2")
	if facts == nil || facts.Speaking == nil || len(facts.Speaking) != 0 {
		t.Fatalf("expected non-nil contested facts with empty non-nil Speaking, got %#v", facts)
	}

	// 7. SayingOf(NaN) returns "".
	if got := SayingOf("hello", math.NaN(), DefaultComposingRates()); got != "" {
		t.Fatalf("expected SayingOf(NaN) == empty, got %q", got)
	}

	// 8. CompanyIn keeps latest non-empty name.
	comp := CompanyIn("alice", []CompanyLine{
		{ChatID: "direct:1", Sender: "bob", SenderName: "Old Bob", Timestamp: 100},
		{ChatID: "direct:1", Sender: "bob", SenderName: "New Bob", Timestamp: 200},
		{ChatID: "direct:1", Sender: "alice", SenderName: "Alice", Timestamp: 300},
	}, func(id string) (CompanyChat, bool) {
		return CompanyChat{Kind: "direct", Members: []string{"alice", "bob"}}, true
	})
	if len(comp) != 1 || comp[0].Name != "New Bob" {
		t.Fatalf("expected latest sender name New Bob, got %#v", comp)
	}

	// 9. MakeChatSummary sets direct title to peer ID when chat.Title is empty.
	sum := MakeChatSummary(ChatConversation{ID: "direct:1", Kind: "direct", Members: []string{"alice", "bob"}}, "alice")
	if sum.Title != "bob" {
		t.Fatalf("expected direct chat summary title=bob, got %q", sum.Title)
	}

	// 10. ClientMessage escapes Picture ID and omits dangling Type without media field.
	cm := ClientMessage(MessageDelivery{
		ID:     "m1",
		Sender: "alice",
		Params: SendMessageParams{Type: "picture", Picture: "a b&c.png"},
	}, nil)
	if cm.Picture == nil || cm.Picture.URL != "/kazusa/sent-picture?id=a+b%26c.png" {
		t.Fatalf("unexpected escaped picture URL: %#v", cm.Picture)
	}
	cmEmpty := ClientMessage(MessageDelivery{
		ID:     "m2",
		Sender: "alice",
		Params: SendMessageParams{Type: "sticker"},
	}, nil)
	if cmEmpty.Type != "" {
		t.Fatalf("expected dangling sticker type omitted, got %q", cmEmpty.Type)
	}
}

func TestWave5ServiceAndHTTPParity(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ms, err := OpenMessageStore(MessageStoreOptions{Path: filepath.Join(dir, "msg.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()

	now := int64(1000)
	friends := NewFriendsManager(st, func(_, _ string) bool { return false })
	var gotMu sync.Mutex
	var gotOneToOne []bool
	svc := NewService(MessagingDeps{
		Store:    ms,
		Friends:  friends,
		NowSimMS: func() int64 { return now },
		NameOf:   func(id string) string { return id },
		PlaceOf:  func(string) (PlaceRef, bool) { return PlaceRef{PlaceID: "room-a", Title: "Room A"}, true },
		OnReceive: func(_ string, s perception.Stimulus) {
			gotMu.Lock()
			gotOneToOne = append(gotOneToOne, s.OneToOne)
			gotMu.Unlock()
		},
	})

	// 1. FriendsManager.ListOf returns non-nil empty slices.
	fl := friends.ListOf("alice", []string{"bob"})
	if fl.Friends == nil || fl.Incoming == nil || fl.Outgoing == nil {
		t.Fatalf("expected non-nil empty slices in FriendList, got %#v", fl)
	}

	// 2. ManageFriend rejects "remove" alias and >200 char message.
	roster := map[string]bool{"alice": true, "bob": true, "carol": true}
	if _, err := svc.ManageFriend("alice", ManageFriendInput{Action: "remove", Who: "bob"}, roster); err == nil {
		t.Fatal("expected ManageFriend to reject 'remove' alias")
	}
	if _, err := svc.ManageFriend("alice", ManageFriendInput{Action: "add", Who: "bob", Message: strings.Repeat("x", 201)}, roster); err == nil {
		t.Fatal("expected ManageFriend to reject >200 char message")
	}

	// 3. Un-friended Send returns *NotFriendsError.
	_, err = svc.Send("alice", "Alice", SendRequest{
		SessionKey: "agent:alice:chat:direct:bob",
		RequestID:  "nf-1",
		Text:       "hi",
	}, roster, false)
	var nf *NotFriendsError
	if !errors.As(err, &nf) {
		t.Fatalf("expected *NotFriendsError, got %T: %v", err, err)
	}

	// Make all three friends.
	for _, pair := range [][2]string{{"alice", "bob"}, {"alice", "carol"}, {"bob", "carol"}} {
		_, _ = svc.ManageFriend(pair[0], ManageFriendInput{Action: "add", Who: pair[1]}, roster)
		_, _ = svc.ManageFriend(pair[1], ManageFriendInput{Action: "add", Who: pair[0]}, roster)
	}

	// 4. Send idempotency: same payload succeeds, different payload errors.
	r1, err := svc.Send("alice", "Alice", SendRequest{
		SessionKey: "agent:alice:chat:direct:bob",
		RequestID:  "dup-1",
		Text:       "hello",
	}, roster, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Send("alice", "Alice", SendRequest{
		SessionKey: "agent:alice:chat:direct:bob",
		RequestID:  "dup-1",
		Text:       "hello",
	}, roster, false); err != nil {
		t.Fatalf("identical retry should succeed: %v", err)
	}
	if _, err := svc.Send("alice", "Alice", SendRequest{
		SessionKey: "agent:alice:chat:direct:bob",
		RequestID:  "dup-1",
		Text:       "different",
	}, roster, false); err == nil {
		t.Fatal("expected payload collision error on reused RequestID")
	}

	// 5. RecentLines preserves ChatLine.ID.
	lines := svc.RecentLines("alice", []string{r1.SessionKey}, now+1000, nil, TailShape{Minutes: 60, MaxTokens: 500})
	foundID := false
	for _, l := range lines {
		if l.ID == r1.MessageID {
			foundID = true
		}
	}
	if !foundID {
		t.Fatalf("expected RecentLines to include message ID %q, got %+v", r1.MessageID, lines)
	}

	// 6. Concurrent MarkRead on a group message preserves BOTH recipients' ReadAt timestamps.
	grp, err := svc.CreateGroup("alice", []string{"bob", "carol"}, "Club", roster)
	if err != nil {
		t.Fatal(err)
	}
	gMsg, err := svc.Send("alice", "Alice", SendRequest{
		SessionKey: grp.SessionKey,
		RequestID:  "grp-1",
		Text:       "Everyone read this",
	}, roster, false)
	if err != nil {
		t.Fatal(err)
	}
	bobSK := "agent:bob:" + ChatAddress(grp.SessionKey)
	carolSK := "agent:carol:" + ChatAddress(grp.SessionKey)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		svc.MarkRead("bob", []string{perception.StimulusKeySHA256(bobSK, gMsg.MessageID)}, []string{bobSK})
	}()
	go func() {
		defer wg.Done()
		svc.MarkRead("carol", []string{perception.StimulusKeySHA256(carolSK, gMsg.MessageID)}, []string{carolSK})
	}()
	wg.Wait()
	del, ok := ms.Lookup(gMsg.MessageID)
	if !ok {
		t.Fatal("expected group message in store")
	}
	readCount := 0
	for _, c := range del.Copies {
		if (c.AgentID == "bob" || c.AgentID == "carol") && c.ReadAt != nil {
			readCount++
		}
	}
	if readCount != 2 {
		t.Fatalf("expected both bob and carol ReadAt preserved, got %+v", del.Copies)
	}

	// 7. ManageChat rename uses plain double quotes.
	if _, err := svc.ManageChat("alice", ManageChatParams{Action: "rename", SessionKey: grp.SessionKey, Title: " Café "}, roster); err != nil {
		t.Fatal(err)
	}
	gCID, _ := CanonicalConversationID("alice", grp.SessionKey)
	page := ms.Page(gCID, "alice", nil, 10).Messages
	foundRename := false
	for _, sd := range page {
		if strings.Contains(sd.Value.Params.Text, `renames the chat to " Café "`) {
			foundRename = true
		}
	}
	if !foundRename {
		t.Fatalf("expected plain quoted rename text, got %+v", page)
	}

	// 8. TuneOut uses kazusa-deliveries#tuned-out-aside wording.
	hRes, err := svc.Speak(context.Background(), "alice", "Alice", SpeechParams{
		RequestID: "h-1", Members: []string{"bob"}, Aloud: true, Messages: []SpeechBubble{{Text: "Hey"}},
	}, roster, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.TuneOut("bob", "agent:bob:"+ChatAddress(hRes.SessionKey)); !ok {
		t.Fatal("expected TuneOut to succeed")
	}
	hCID, _ := CanonicalConversationID("alice", hRes.SessionKey)
	hPage := ms.Page(hCID, "alice", nil, 10).Messages
	foundAside := false
	for _, sd := range hPage {
		if strings.Contains(sd.Value.Params.Text, "lets the talk drop and turns back to other things") {
			foundAside = true
		}
	}
	if !foundAside {
		t.Fatalf("expected tuned-out-aside wording, got %+v", hPage)
	}

	// 9. HTTP route guards: friends/manage rejects "remove", typing rejects unknown "mode", watching -> 409.
	mux := http.NewServeMux()
	svc.RegisterHTTPRoutes(mux, func(r *http.Request) ViewerContext {
		if r.Header.Get("X-Watch") == "1" {
			return ViewerContext{Role: "visitor"}
		}
		return ViewerContext{Role: "owner", ActorID: "alice", Name: "Alice", PersonID: "user:sensei"}
	}, func(ViewerContext) map[string]bool { return roster }, HTTPOptions{SkipSSE: true})

	w1 := httptest.NewRecorder()
	mux.ServeHTTP(w1, httptest.NewRequest(http.MethodPost, "/kazusa/friends/manage", strings.NewReader(`{"action":"remove","who":"bob"}`)))
	if w1.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on action=remove, got %d %s", w1.Code, w1.Body.String())
	}
	w2 := httptest.NewRecorder()
	mux.ServeHTTP(w2, httptest.NewRequest(http.MethodPost, "/kazusa/typing", strings.NewReader(`{"sessionKey":"`+r1.SessionKey+`","isTyping":true,"mode":"speaking"}`)))
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on unknown mode field in /typing, got %d %s", w2.Code, w2.Body.String())
	}
	req3 := httptest.NewRequest(http.MethodPost, "/kazusa/chats/manage", strings.NewReader(`{}`))
	req3.Header.Set("X-Watch", "1")
	w3 := httptest.NewRecorder()
	mux.ServeHTTP(w3, req3)
	if w3.Code != http.StatusConflict {
		t.Fatalf("expected 409 for watching-only mutation, got %d %s", w3.Code, w3.Body.String())
	}

	// Suppress unused json import check via encoding round-trip on FriendList.
	if b, err := json.Marshal(fl); err != nil || string(b) != `{"friends":[],"incoming":[],"outgoing":[],"starting":[],"settled":[],"ended":[]}` {
		t.Fatalf("expected empty JSON arrays in FriendList, got %s err=%v", string(b), err)
	}

	// 10. Newly closed honest gaps:
	// (a) Grapheme cluster segmentation for ZWJ emoji, flags, skin-tone modifiers, and combining marks.
	clusters := splitGraphemes("👨‍👩‍👧‍👦👍🏽🇯🇵e\u0301a")
	if len(clusters) != 5 {
		t.Fatalf("expected 5 grapheme clusters, got %d: %#v", len(clusters), clusters)
	}
	if utf16Len("😀") != 2 || truncateUTF16("a😀b", 2) != "a" {
		t.Fatalf("unexpected UTF-16 length/truncation behavior")
	}
	// (b) Send rejects empty RequestID.
	if _, err := svc.Send("alice", "Alice", SendRequest{SessionKey: r1.SessionKey, Text: "no id"}, roster, false); err == nil {
		t.Fatal("expected empty RequestID rejected")
	}
	// (c) PostAsGuest triggers OnReceive with SenderName & Outsider=true.
	var guestGot *perception.Stimulus
	svc2 := NewService(MessagingDeps{
		Store:    ms,
		Friends:  friends,
		NowSimMS: func() int64 { return now },
		NameOf:   func(id string) string { return id },
		OnReceive: func(agentID string, s perception.Stimulus) {
			if agentID == "alice" && s.Outsider {
				cp := s
				guestGot = &cp
			}
		},
	})
	if _, err := svc2.PostAsGuest(grp.SessionKey[len("agent:alice:chat:"):], "guest:ext1", "Ext Visitor", "hi from guest", "g-1", ""); err != nil {
		t.Fatal(err)
	}
	if guestGot == nil || guestGot.SenderName != "Ext Visitor" || !guestGot.Outsider {
		t.Fatalf("expected PostAsGuest to trigger OnReceive with SenderName & Outsider=true, got %+v", guestGot)
	}
	// (d) SpeechHooks.Speaking fires true -> false on paced Speak.
	var speakingSeq []bool
	svc2.SetSpeechHooks(SpeechHooks{
		Speaking: func(_ string, sp bool) { speakingSeq = append(speakingSeq, sp) },
		SleepSim: func(_ context.Context, _ int64, _ <-chan struct{}) bool { return true },
	})
	if _, err := svc2.Speak(context.Background(), "alice", "Alice", SpeechParams{
		RequestID: "spk-hook-1", SessionKey: r1.SessionKey, Messages: []SpeechBubble{{Text: "Hi"}},
	}, roster, false); err != nil {
		t.Fatal(err)
	}
	if len(speakingSeq) != 2 || !speakingSeq[0] || speakingSeq[1] {
		t.Fatalf("expected Speaking hook [true false], got %v", speakingSeq)
	}
	// (e) POST /kazusa/send rejects privileged media fields and unknown keys.
	wFor := httptest.NewRecorder()
	mux.ServeHTTP(wFor, httptest.NewRequest(http.MethodPost, "/kazusa/send", strings.NewReader(`{"requestId":"x1","members":["bob"],"text":"hi","picture":"forged.png"}`)))
	if wFor.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on forged picture field in /send, got %d %s", wFor.Code, wFor.Body.String())
	}
	wNoID := httptest.NewRecorder()
	mux.ServeHTTP(wNoID, httptest.NewRequest(http.MethodPost, "/kazusa/send", strings.NewReader(`{"members":["bob"],"text":"hi"}`)))
	if wNoID.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on missing requestId in /send, got %d %s", wNoID.Code, wNoID.Body.String())
	}

	// 11. Added Wave 5 service helpers + remaining HTTP validation guards.
	if _, ok := svc.ChatOf(r1.ChatID); !ok {
		t.Fatalf("expected ChatOf to find %q", r1.ChatID)
	}
	if svc.ShownFace(r1.ChatID, "alice") != "" {
		t.Fatalf("expected empty initial ShownFace")
	}
	svc.ClearTyping("alice", r1.SessionKey)
	if fList := svc.FriendsOf("alice", []string{"bob"}); len(fList.Friends) != 1 || fList.Friends[0] != "bob" {
		t.Fatalf("unexpected FriendsOf: %+v", fList)
	}
	if logs := svc.MessageLog(LogWindow{Limit: 5}); len(logs) == 0 {
		t.Fatal("expected non-empty MessageLog")
	}
	if page := ObservedPage([]ObservedConversation{{Chat: ChatConversation{ID: "g1"}}}, "malformed-cursor", 10); len(page.Chats) != 0 {
		t.Fatalf("expected empty page on malformed cursor, got %+v", page)
	}
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/kazusa/messages?chatId=g1&before=bad", ""},
		{http.MethodGet, "/kazusa/messages?chatId=g1&limit=999", ""},
		{http.MethodGet, "/kazusa/observe/chats?type=bogus", ""},
		{http.MethodGet, "/kazusa/observe/chats?kind=bogus", ""},
		{http.MethodGet, "/kazusa/observe/chats?limit=999", ""},
		{http.MethodGet, "/kazusa/observe/messages?chatId=g1&limit=0", ""},
		{http.MethodPost, "/kazusa/chats/open", `{"title":"` + strings.Repeat("a", 161) + `"}`},
		{http.MethodPost, "/kazusa/chats/settings", `{"chatId":"","joinable":true}`},
		{http.MethodPost, "/kazusa/chats/manage", `{"action":"bogus","sessionKey":"` + grp.SessionKey + `"}`},
	} {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body)))
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s %s %s: expected 400, got %d %s", tc.method, tc.path, tc.body, w.Code, w.Body.String())
		}
	}
}
