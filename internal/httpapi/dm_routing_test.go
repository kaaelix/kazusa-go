package httpapi

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

// TestDMRoutingReadReceiptAndDeferredWake verifies 1:1 parity with kazusa-ref:
// 1. SpeechResult.ChatID carries the canonical direct chat ID (`messaging/messaging.ts:3475-3490`).
// 2. Recipient's canonicalSendSessionKey resolves to `agent:<peer>:chat:direct:<sender>` (not `<peer>` itself).
// 3. markStimuliRead marks receipts as read (`messaging/register.ts:587-597`, `perception/perception.ts:2739`).
// 4. Persisted DEFER stimuli survive restart and drain when the blocking task finishes (`perception/perception.ts:1881-1891`).
func TestDMRoutingReadReceiptAndDeferredWake(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.sqlite"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatalf("migrate sim tables: %v", err)
	}
	_ = st.UpsertCharacter(store.Character{ID: "yoshimi", Name: "Yoshimi"})
	_ = st.UpsertCharacter(store.Character{ID: "natsu", Name: "Natsu"})

	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "msg.sqlite")})
	if err != nil {
		t.Fatalf("open msg store: %v", err)
	}
	defer ms.Close()

	nowMS := int64(1_798_500_000_000)
	friends := messaging.NewFriendsManager(st, func(_, _ string) bool { return true })
	svc := messaging.NewService(messaging.MessagingDeps{
		Store:    ms,
		Friends:  friends,
		NowSimMS: func() int64 { return nowMS },
		NameOf: func(id string) string {
			if id == "yoshimi" {
				return "Yoshimi"
			}
			if id == "natsu" {
				return "Natsu"
			}
			return id
		},
	})
	w := sim.NewWorld(st)
	srv := NewServer(config.Config{DefaultProv: "test", DefaultBaseURL: "http://127.0.0.1:0", DefaultModel: "test-model"}, st, w, nil, nil, nil, nil, nil, nil, nil, "", "")
	srv.AttachMessagingService(ms, svc)

	// 1. Yoshimi texts Natsu via Speak (exact character_turn.go path)
	roster := map[string]bool{"yoshimi": true, "natsu": true}
	sres, err := svc.Speak(context.Background(), "yoshimi", "Yoshimi", messaging.SpeechParams{
		RequestID:  "req-dm-1",
		SessionKey: "agent:yoshimi:chat:direct:natsu",
		Messages:   []messaging.SpeechBubble{{Text: "Natsu. Where are you.", Type: "speech"}},
	}, roster, true)
	if err != nil {
		t.Fatalf("Speak failed: %v", err)
	}
	if sres.ChatID == "" || sres.ChatID == "direct:natsu" {
		t.Fatalf("expected canonical hashed direct chatId, got %q", sres.ChatID)
	}
	if len(sres.MessageIDs) != 1 {
		t.Fatalf("expected 1 messageId, got %v", sres.MessageIDs)
	}

	// 2. Natsu's sessionKey must point at Yoshimi (NOT Natsu, NOT user:owner)
	natsuSK := srv.canonicalSendSessionKey("natsu", sres.ChatID)
	if natsuSK != "agent:natsu:chat:direct:yoshimi" {
		t.Fatalf("expected agent:natsu:chat:direct:yoshimi, got %q", natsuSK)
	}
	hdr := formatIncomingDeliveryLine("yoshimi", "Yoshimi", natsuSK, "Natsu. Where are you.", nowMS)
	if !containsAll(hdr, "(chat:direct:yoshimi)", "Yoshimi `yoshimi`", "Natsu. Where are you.") {
		t.Fatalf("unexpected delivery header: %q", hdr)
	}

	// 3. Before MarkRead, receipt has ReadAt == nil; after markStimuliRead, ReadAt is set!
	histBefore := svc.ObserveChatHistory(sres.ChatID, nil, 5)
	if len(histBefore.Messages) != 1 || len(histBefore.Messages[0].Receipts) != 1 {
		t.Fatalf("expected 1 message with 1 receipt, got %+v", histBefore.Messages)
	}
	if histBefore.Messages[0].Receipts[0].ReadAt != nil {
		t.Fatalf("expected unread receipt before markStimuliRead")
	}

	nowMS += 5_000
	srv.markStimuliRead("natsu", natsuSK, sres.MessageIDs)
	histAfter := svc.ObserveChatHistory(sres.ChatID, nil, 5)
	if histAfter.Messages[0].Receipts[0].ReadAt == nil || *histAfter.Messages[0].Receipts[0].ReadAt != nowMS {
		t.Fatalf("expected ReadAt=%d after markStimuliRead, got %+v", nowMS, histAfter.Messages[0].Receipts[0].ReadAt)
	}

	// 4. Persisted DEFER stimulus survives and drains when blocking task finishes.
	srv.saveDeferredStimulus("natsu", persistedDeferredStimulus{
		ChatID:      sres.ChatID,
		SessionKey:  natsuSK,
		DeliveryIDs: sres.MessageIDs,
		SenderID:    "yoshimi",
		SenderName:  "Yoshimi",
		Text:        "Natsu. Where are you.",
		SimMS:       nowMS,
		DueSimMS:    nowMS + 30*60_000,
		TaskID:      "task-walk-1",
	})
	var stored []persistedDeferredStimulus
	if !st.GetAgentJSON("natsu", "deferred_stimuli", &stored) || len(stored) != 1 {
		t.Fatalf("expected 1 persisted deferred stimulus, got %+v", stored)
	}
	// Draining with a non-matching task before dueSimMS keeps it queued.
	srv.drainDeferredStimuliFor("natsu", "other-task")
	stored = nil
	if !st.GetAgentJSON("natsu", "deferred_stimuli", &stored) || len(stored) != 1 {
		t.Fatalf("expected stimulus to remain queued before task finish, got %+v", stored)
	}
	// Draining when task-walk-1 finishes clears it from store and enqueues it.
	srv.drainDeferredStimuliFor("natsu", "task-walk-1")
	stored = nil
	st.GetAgentJSON("natsu", "deferred_stimuli", &stored)
	if len(stored) != 0 {
		t.Fatalf("expected deferred stimulus to be drained on task finish, got %+v", stored)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
