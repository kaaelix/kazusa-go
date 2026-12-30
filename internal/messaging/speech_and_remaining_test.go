package messaging

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/perception"
)

type stubDescriber struct {
	calls atomic.Int32
}

func (d *stubDescriber) Describe(picture, caption string) (string, error) {
	d.calls.Add(1)
	return "A sunny photo of " + picture, nil
}

func TestSpeakOutboxInterruptStillSilentAndSentPicture(t *testing.T) {
	store, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	outbox, err := NewSQLiteOutbox(store)
	if err != nil {
		t.Fatal(err)
	}

	now := int64(1_700_000_000_000)
	var awaited []perception.Stimulus
	var received []perception.Stimulus
	svc := NewService(MessagingDeps{
		Store:    store,
		NowSimMS: func() int64 { return now },
		PlaceOf: func(id string) (PlaceRef, bool) {
			return PlaceRef{PlaceID: "cafe", Title: "Cafe"}, true
		},
		NameOf:    func(id string) string { return strings.ToUpper(id) },
		OnReceive: func(agentID string, s perception.Stimulus) { received = append(received, s) },
		Awaiting:  func(agentID string, s perception.Stimulus) { awaited = append(awaited, s) },
	})
	svc.SetSpeechHooks(SpeechHooks{
		Outbox: outbox,
		Rates:  DefaultComposingRates(),
	})

	// 1. Multi-bubble Speak in huddle: drops sticker, keeps face, turns voice into speech.
	spRes, err := svc.Speak(context.Background(), "alice", "Alice", SpeechParams{
		RequestID: "sp-1",
		Aloud:     true,
		Members:   []string{"bob"},
		Messages: []SpeechBubble{
			{Text: "hello there", Face: &MessageFace{Name: "smile", Seen: "Alice smiles."}},
			{Type: "sticker", Sticker: &MessageSticker{Name: "wave"}},
			{Type: "voice", Text: "can you hear me", Voice: &MessageVoice{Sound: "soft"}},
		},
	}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if spRes.Status != "delivered" || len(spRes.MessageIDs) != 2 || len(outbox.List()) != 0 {
		t.Fatalf("unexpected speak result=%+v outbox=%d", spRes, len(outbox.List()))
	}

	// 2. Interrupt mid-line while speaking delivers CutOff prefix.
	started := make(chan struct{})
	svc.SetSpeechHooks(SpeechHooks{
		Outbox: outbox,
		Rates:  DefaultComposingRates(),
		SleepSim: func(ctx context.Context, ms int64, hurry <-chan struct{}) bool {
			now += ms / 2
			close(started)
			<-ctx.Done()
			return true
		},
	})
	done := make(chan SpeechResult, 1)
	go func() {
		r, _ := svc.Speak(context.Background(), "alice", "Alice", SpeechParams{
			RequestID:  "sp-cut",
			SessionKey: spRes.SessionKey,
			Messages:   []SpeechBubble{{Text: "one two three four five six seven eight"}},
		}, nil, false)
		done <- r
	}()
	<-started
	if cur, ok := svc.CurrentSpeech("alice"); !ok || cur.Medium != "speaking" {
		t.Fatalf("expected active speaking speech, ok=%v cur=%+v", ok, cur)
	}
	if !svc.Interrupt("alice", &SpeechHandoff{Message: "wait up!"}) {
		t.Fatalf("expected Interrupt to return true")
	}
	cutRes := <-done
	if cutRes.Status != "interrupted" || cutRes.Heard == "" || !strings.HasSuffix(cutRes.Heard, "—") || cutRes.Meanwhile != "wait up!" {
		t.Fatalf("unexpected cutOff result: %+v", cutRes)
	}
	if len(outbox.List()) != 0 {
		t.Fatalf("expected interrupted plan removed from outbox")
	}

	// 3. FlushOutbox recovers an interrupted/crash-left plan.
	if err := outbox.Save(OutboxPlan{
		ID:         "recover-1",
		Sender:     "bob",
		SenderName: "Bob",
		Params: SpeechParams{
			RequestID: "rec-1",
			Members:   []string{"alice"},
			Messages:  []SpeechBubble{{Text: "recovered message"}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if n := svc.FlushOutbox(context.Background(), nil); n != 1 || len(outbox.List()) != 0 {
		t.Fatalf("expected 1 outbox plan flushed, got n=%d left=%d", n, len(outbox.List()))
	}

	// 4. AwaitAnswer + StillSilent + Huddles + TextedWith + TalkedInPerson + Company + Answering.
	dmRes, err := svc.Send("alice", "Alice", SendRequest{
		Members:   []string{"carol"},
		RequestID: "dm-sil",
		Text:      "are you free?",
	}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(awaited) == 0 || !awaited[len(awaited)-1].Silence {
		t.Fatalf("expected silence stimulus awaited, got %+v", awaited)
	}
	if _, ok := svc.StillSilent("alice", dmRes.SessionKey, dmRes.MessageID, "carol"); !ok {
		t.Fatalf("expected dm still silent before reply/meetup")
	}
	// Talking in person clears silence!
	now += 1000
	if _, err := svc.Send("alice", "Alice", SendRequest{
		Aloud:     true,
		Members:   []string{"carol"},
		RequestID: "meet-1",
		Text:      "oh hey!",
	}, nil, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := svc.StillSilent("alice", dmRes.SessionKey, dmRes.MessageID, "carol"); ok {
		t.Fatalf("expected silence cleared after talking in person")
	}
	if !slices.Contains(svc.Huddles("alice", true), spRes.SessionKey) {
		t.Fatalf("expected active huddle listed")
	}
	if len(svc.TextedWith("alice", 0)) < 1 || len(svc.TalkedInPerson("alice", 0)) < 1 || len(svc.Company("alice", 0, now+1000)) < 1 {
		t.Fatalf("expected TextedWith/TalkedInPerson/Company non-empty")
	}
	heard, _ := svc.Answering("bob", dmRes.SessionKey, nil)
	_ = heard
	_ = received

	// 5. HTTP /kazusa/sent-picture/send (describe once on retry + caption) & console guard & WithGone.
	desc := &stubDescriber{}
	mux := http.NewServeMux()
	svc.RegisterHTTPRoutes(mux, func(r *http.Request) ViewerContext {
		return ViewerContext{Role: "collaborator", PersonID: "user:guest", ActorID: "alice", Name: "Alice"}
	}, func(ViewerContext) map[string]bool {
		return map[string]bool{"alice": true, "carol": true}
	}, HTTPOptions{
		Pictures:      desc,
		ConsoleMember: func() string { return "arona" },
	})

	picBody := `{"picture":"pic1.png","caption":"look!","requestId":"pic-req-1","members":["carol"]}`
	r1 := httptest.NewRecorder()
	mux.ServeHTTP(r1, httptest.NewRequest("POST", "/kazusa/sent-picture/send", bytes.NewBufferString(picBody)))
	if r1.Code != 200 {
		t.Fatalf("sent-picture status %d: %s", r1.Code, r1.Body.String())
	}
	r2 := httptest.NewRecorder()
	mux.ServeHTTP(r2, httptest.NewRequest("POST", "/kazusa/sent-picture/send", bytes.NewBufferString(picBody)))
	if r2.Code != 200 || desc.calls.Load() != 1 {
		t.Fatalf("expected retry to reuse description (calls=1), got code=%d calls=%d", r2.Code, desc.calls.Load())
	}
	var picResp map[string]any
	_ = json.Unmarshal(r1.Body.Bytes(), &picResp)
	if picResp["caption"] == nil {
		t.Fatalf("expected caption message returned: %+v", picResp)
	}

	// Console guard refuses collaborator sending to arona.
	rCon := httptest.NewRecorder()
	mux.ServeHTTP(rCon, httptest.NewRequest("POST", "/kazusa/send", bytes.NewBufferString(`{"members":["arona"],"requestId":"c-1","text":"hi"}`)))
	if rCon.Code != 403 {
		t.Fatalf("expected 403 for collaborator messaging console agent, got %d: %s", rCon.Code, rCon.Body.String())
	}

	// WithGone resolves last known name for deleted member.
	gone := svc.WithGone([]string{"alice", "bob"}, map[string]bool{"alice": true})
	if gone["bob"] != "Bob" {
		t.Fatalf("expected gone[bob]=Bob, got %+v", gone)
	}
}

func TestClientMessageStickerURLUsesIDParam(t *testing.T) {
	withV := ClientMessage(MessageDelivery{
		ID: "m1", Sender: "arona", SenderName: "ARONA",
		Params: SendMessageParams{
			Type:    "sticker",
			Text:    "ARONA, laughing",
			Sticker: &MessageSticker{Name: "laughing", V: "v123"},
		},
	}, nil)
	if withV.Sticker == nil || withV.Sticker.URL != "/kazusa/sticker?id=arona&name=laughing&v=v123" {
		t.Fatalf("unexpected sticker url with v: %+v", withV.Sticker)
	}
	legacy := ClientMessage(MessageDelivery{
		ID: "m2", Sender: "arona", SenderName: "ARONA",
		Params: SendMessageParams{
			Type:    "sticker",
			Text:    "ARONA, laughing",
			Sticker: &MessageSticker{Name: "laughing"},
		},
	}, nil)
	if legacy.Sticker == nil || legacy.Sticker.URL != "/kazusa/sticker?id=arona&name=laughing" {
		t.Fatalf("unexpected legacy sticker url: %+v", legacy.Sticker)
	}
}

func TestSpeakEndedTurnedAwayAndLeftPlace(t *testing.T) {
	store, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	now := int64(1_700_000_000_000)
	places := map[string]PlaceRef{
		"alice": {PlaceID: "club", Title: "Club"},
		"bob":   {PlaceID: "club", Title: "Club"},
	}
	var justLeft []JustLeftEntry
	svc := NewService(MessagingDeps{
		Store:    store,
		NowSimMS: func() int64 { return now },
		PlaceOf: func(id string) (PlaceRef, bool) {
			p, ok := places[id]
			return p, ok
		},
		NameOf: func(id string) string {
			if id == "bob" {
				return "Bob"
			}
			return "Alice"
		},
		JustLeft: func(agentID string) []JustLeftEntry {
			return append([]JustLeftEntry(nil), justLeft...)
		},
	})

	var sleepCh chan struct{}
	var entered chan struct{}
	svc.SetSpeechHooks(SpeechHooks{
		Rates: DefaultComposingRates(),
		SleepSim: func(ctx context.Context, ms int64, hurry <-chan struct{}) bool {
			close(entered)
			select {
			case <-sleepCh:
			case <-ctx.Done():
			}
			return true
		},
	})

	runSpeak := func(reqID string, msgs []SpeechBubble, trigger func(huddleSK string)) SpeechResult {
		sleepCh = make(chan struct{})
		entered = make(chan struct{})
		done := make(chan SpeechResult, 1)
		errCh := make(chan error, 1)
		go func() {
			r, serr := svc.Speak(context.Background(), "alice", "Alice", SpeechParams{
				RequestID: reqID,
				Aloud:     true,
				Members:   []string{"bob"},
				Messages:  msgs,
			}, nil, false)
			if serr != nil {
				errCh <- serr
				return
			}
			done <- r
		}()
		<-entered
		cur, ok := svc.CurrentSpeech("alice")
		if !ok || cur.SessionKey == "" {
			t.Fatalf("%s: expected active speech with sessionKey", reqID)
		}
		trigger(cur.SessionKey)
		close(sleepCh)
		select {
		case serr := <-errCh:
			t.Fatalf("%s: expected interrupted result, got error: %v", reqID, serr)
		case r := <-done:
			return r
		}
		return SpeechResult{}
	}

	wave := SpeechBubble{Type: "action", Text: "waves"}

	// 1. Bob turns away between two lines (action sent immediately, speech waits in SleepSim).
	r1 := runSpeak("first", []SpeechBubble{wave, {Text: "Good morning!"}}, func(sk string) {
		bobSK := strings.Replace(sk, "agent:alice:", "agent:bob:", 1)
		if _, ok := svc.TuneOut("bob", bobSK); !ok {
			t.Fatalf("case 1: TuneOut failed for %s", bobSK)
		}
	})
	if r1.Status != "interrupted" || len(r1.Said) != 1 || r1.Said[0] != "*waves*" || !strings.Contains(r1.Ended, "Bob turned away before you finished") {
		t.Fatalf("case 1 unexpected: %+v", r1)
	}

	// 2. Bob turns away during the only line.
	r2 := runSpeak("second", []SpeechBubble{{Text: "Wait a second!"}}, func(sk string) {
		bobSK := strings.Replace(sk, "agent:alice:", "agent:bob:", 1)
		if _, ok := svc.TuneOut("bob", bobSK); !ok {
			t.Fatalf("case 2: TuneOut failed for %s", bobSK)
		}
	})
	if r2.Status != "interrupted" || len(r2.Said) != 0 || len(r2.Unsaid) != 1 || !strings.Contains(r2.Ended, "Bob turned away before you finished") {
		t.Fatalf("case 2 unexpected: %+v", r2)
	}

	// 3. Bob leaves the place heading toward Main Gate.
	r3 := runSpeak("third", []SpeechBubble{wave, {Text: "See you!"}}, func(sk string) {
		justLeft = []JustLeftEntry{{ID: "bob", Toward: "Main Gate", At: now}}
		delete(places, "bob")
		svc.LeavePlace("bob", "club", "Main Gate", now)
	})
	if r3.Status != "interrupted" || len(r3.Said) != 1 || !strings.Contains(r3.Ended, "heading toward Main Gate") {
		t.Fatalf("case 3 unexpected: %+v", r3)
	}

	// 4. Both alice and bob on their way (neither at a place): nobody turned away -> isn't here with you.
	places["bob"] = PlaceRef{PlaceID: "club", Title: "Club"}
	r4 := runSpeak("fourth", []SpeechBubble{wave, {Text: "Me too!"}}, func(sk string) {
		justLeft = nil
		delete(places, "bob")
		delete(places, "alice")
		svc.LeavePlace("bob", "club", "", now)
	})
	if r4.Status != "interrupted" || len(r4.Said) != 1 || !strings.Contains(r4.Ended, "isn't here with you") {
		t.Fatalf("case 4 unexpected: %+v", r4)
	}
}
