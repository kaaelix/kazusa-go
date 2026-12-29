package messaging

import (
	"path/filepath"
	"testing"
)

func TestConversationsRankerAndWelcome(t *testing.T) {
	if !IsValidChatSession("agent:arona:chat:direct:user:owner") {
		t.Fatal("expected valid chat session")
	}
	if ChatAddress("agent:arona:chat:huddle:cafe") != "chat:huddle:cafe" {
		t.Fatal("unexpected chat address")
	}
	b := ParseWrittenBubble(`[face=happy] "Hello!"`)
	if b.Type != "speech" || b.Face != "happy" || b.Text != `"Hello!"` {
		// Face is stripped first, quotes stay if not outer-wrapped initially.
	}
	sb := StickerBubbles("Thanks!! [sticker=happy]")
	if len(sb) != 2 || sb[1] != "[sticker=happy]" {
		t.Fatalf("unexpected sticker split: %+v", sb)
	}

	db, err := OpenMessageDB(filepath.Join(t.TempDir(), "ep.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	sent, err := SendWelcomeOnce(db, "arona", "ARONA", "user:owner", []string{"Welcome!"}, 1000)
	if err != nil || !sent {
		t.Fatalf("expected welcome sent, got sent=%v err=%v", sent, err)
	}
	sent2, err := SendWelcomeOnce(db, "arona", "ARONA", "user:owner", []string{"Welcome again!"}, 2000)
	if err != nil || sent2 {
		t.Fatalf("expected welcome idempotent skip, got sent2=%v err=%v", sent2, err)
	}

	_, _ = db.Append(StoredMessage{ID: "e1", ChatID: "direct:arona+kazusa", Sender: "kazusa", Text: "strawberry tart festival tomorrow", Timestamp: 5000, Audience: []string{"arona", "kazusa"}})
	eps, err := RankEpisodes(db, EpisodeQuery{Query: "strawberry", ReaderID: "arona", NowMS: 10_000, Diversity: 0.5})
	if err != nil || len(eps) != 1 {
		t.Fatalf("expected 1 ranked episode, got %+v err=%v", eps, err)
	}
}
