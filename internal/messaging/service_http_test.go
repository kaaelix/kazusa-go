package messaging

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func TestMessagingServiceAndHTTP(t *testing.T) {
	store, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := int64(1_700_000_000_000)
	svc := NewService(MessagingDeps{
		Store:    store,
		NowSimMS: func() int64 { return now },
		PlaceOf: func(id string) (PlaceRef, bool) {
			if id == "alice" || id == "bob" || id == "carol" {
				return PlaceRef{PlaceID: "cafe", Title: "Cafe"}, true
			}
			return PlaceRef{}, false
		},
		NameOf: func(id string) string { return id },
	})

	// 1. Direct send + idempotency + ReadChat + MarkRead.
	res1, err := svc.Send("alice", "Alice", SendRequest{
		Members:   []string{"bob"},
		RequestID: "req-1",
		Text:      "meet at the cafe?",
	}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	resDup, err := svc.Send("alice", "Alice", SendRequest{
		Members:   []string{"bob"},
		RequestID: "req-1",
		Text:      "meet at the cafe?",
	}, nil, false)
	if err != nil || resDup.MessageID != res1.MessageID {
		t.Fatalf("expected idempotent replay, got %+v err=%v", resDup, err)
	}

	bobInbox := svc.Inbox("bob", 0, 0)
	if len(bobInbox) != 1 || bobInbox[0].Unread != 1 {
		t.Fatalf("expected 1 unread in bob inbox, got %+v", bobInbox)
	}
	opened, ok := svc.ReadChat("bob", bobInbox[0].SessionKey)
	if !ok || opened.Unread != 1 || len(opened.Lines) != 1 {
		t.Fatalf("unexpected ReadChat: ok=%v %+v", ok, opened)
	}
	if bobAfter := svc.Inbox("bob", 0, 0); bobAfter[0].Unread != 0 {
		t.Fatalf("expected 0 unread after ReadChat, got %+v", bobAfter)
	}

	// 2. Open group + join + LeaveGroups rollback + PostAsGuest.
	gid, err := svc.CreateOpenGroup("Sweets Club")
	if err != nil {
		t.Fatal(err)
	}
	groupSK := "agent:alice:chat:" + gid
	if _, err := svc.ManageChat("alice", ManageChatParams{Action: "join", SessionKey: groupSK}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ManageChat("alice", ManageChatParams{Action: "add_members", SessionKey: groupSK, Members: []string{"bob"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PostAsGuest(gid, "guest:discord-abc1234567", "Visitor", "hello from discord", "disc-1", ""); err != nil {
		t.Fatal(err)
	}
	settle := svc.LeaveGroups("bob")
	if slices.Contains(svc.MembersOf(gid), "bob") {
		t.Fatalf("expected bob removed from group")
	}
	settle(false)
	if !slices.Contains(svc.MembersOf(gid), "bob") {
		t.Fatalf("expected bob restored on rollback")
	}

	// 3. Huddle lifecycle + TuneOut + RenamePlace + LeavePlace.
	hRes, err := svc.Send("alice", "Alice", SendRequest{
		Aloud:     true,
		Members:   []string{"bob"},
		RequestID: "h-1",
		Text:      "over here!",
	}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if hs := svc.HuddlesAt("cafe"); len(hs) != 1 || len(hs[0].Members) != 2 {
		t.Fatalf("expected 1 huddle of 2 at cafe, got %+v", hs)
	}
	svc.RenamePlace("cafe", "cafe_v2")
	if hs := svc.HuddlesAt("cafe_v2"); len(hs) != 1 {
		t.Fatalf("expected huddle moved to cafe_v2")
	}
	svc.LeavePlace("bob", "cafe_v2", "library", now+1000)
	if hs := svc.HuddlesAt("cafe_v2"); len(hs) != 0 {
		t.Fatalf("expected huddle dissolved when 1 remains, got %+v", hs)
	}
	if !svc.HasChat(hRes.ChatID) {
		t.Fatalf("expected dissolved huddle retained for history")
	}

	// 4. Phone, ChatFacts, Traffic.
	if phone := svc.Phone("alice", now+5000); len(phone) != 1 || phone[0].With != "bob" {
		t.Fatalf("unexpected phone list: %+v", phone)
	}
	if facts := svc.ChatFacts("alice", []string{res1.SessionKey}); len(facts) != 1 || facts[0].MemberCount != 2 {
		t.Fatalf("unexpected chat facts: %+v", facts)
	}
	if tr, ok := svc.Traffic("alice", groupSK, now+5000); !ok || tr.Lines < 1 {
		t.Fatalf("unexpected group traffic: ok=%v %+v", ok, tr)
	}

	// 5. HTTP routes & observer filtering/pagination.
	mux := http.NewServeMux()
	svc.RegisterHTTPRoutes(mux, func(r *http.Request) ViewerContext {
		return ViewerContext{Role: "owner", PersonID: "user:sensei", ActorID: "carol", Name: "Carol"}
	}, nil)

	reqObs := httptest.NewRequest("GET", "/kazusa/observe/chats?type=text&limit=1", nil)
	recObs := httptest.NewRecorder()
	mux.ServeHTTP(recObs, reqObs)
	if recObs.Code != 200 {
		t.Fatalf("observe/chats status %d: %s", recObs.Code, recObs.Body.String())
	}
	var page1 ObservedChatsResponse
	if err := json.Unmarshal(recObs.Body.Bytes(), &page1); err != nil {
		t.Fatal(err)
	}
	if len(page1.Chats) != 1 || !page1.HasMore || page1.NextCursor == "" {
		t.Fatalf("unexpected page1: %+v", page1)
	}

	reqObs2 := httptest.NewRequest("GET", "/kazusa/observe/chats?type=text&limit=10&before="+page1.NextCursor, nil)
	recObs2 := httptest.NewRecorder()
	mux.ServeHTTP(recObs2, reqObs2)
	var page2 ObservedChatsResponse
	_ = json.Unmarshal(recObs2.Body.Bytes(), &page2)
	if len(page2.Chats) != 1 || page2.Chats[0].ID == page1.Chats[0].ID {
		t.Fatalf("unexpected page2: %+v", page2)
	}

	// POST /kazusa/chats/open
	reqOpen := httptest.NewRequest("POST", "/kazusa/chats/open", bytes.NewBufferString(`{"title":"Band Practice"}`))
	recOpen := httptest.NewRecorder()
	mux.ServeHTTP(recOpen, reqOpen)
	if recOpen.Code != 200 {
		t.Fatalf("chats/open status %d: %s", recOpen.Code, recOpen.Body.String())
	}
}
