package messaging

import (
	"fmt"
	"path/filepath"
	"testing"
)

func TestMessageDBFTS5ChunksAndFaces(t *testing.T) {
	db, err := OpenMessageDB(filepath.Join(t.TempDir(), "messages.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Append(StoredMessage{
		ID: "m1", ChatID: "huddle:cafe", Sender: "kazusa", SenderName: "Kazusa",
		Text: "These strawberry tarts are amazing!", Timestamp: 1000, Audience: []string{"kazusa", "reisa"},
	})
	if err != nil {
		t.Fatal(err)
	}
	// 20 minutes later -> huddle silence (15 min) closes first chunk!
	_, err = db.Append(StoredMessage{
		ID: "m2", ChatID: "huddle:cafe", Sender: "reisa", SenderName: "Reisa",
		Text: "Challenge accepted!", Timestamp: 1000 + 20*60_000, Audience: []string{"kazusa", "reisa"},
	})
	if err != nil {
		t.Fatal(err)
	}

	closed, err := db.LastClosed("huddle:cafe")
	if err != nil || closed == nil || closed.Closed != "silence" {
		t.Fatalf("expected silence-closed chunk, got %+v err=%v", closed, err)
	}

	found, err := db.SearchChunks("strawberry", "reisa", 5)
	if err != nil || len(found) != 1 || found[0].Chunk.ChatID != "huddle:cafe" {
		t.Fatalf("expected FTS5 chunk hit for reisa, got %+v err=%v", found, err)
	}
	blocked, err := db.SearchChunks("strawberry", "stranger", 5)
	if err != nil || len(blocked) != 0 {
		t.Fatalf("expected audience filter to block stranger, got %+v", blocked)
	}

	stats, err := db.ConversationStatsFor("huddle:cafe", "kazusa")
	if err != nil || stats.Unanswered != 1 || stats.UnansweredBy["reisa"] != 1 {
		t.Fatalf("unexpected stats: %+v err=%v", stats, err)
	}

	faced := SayFaces([]struct {
		Text string
		Type string
		Face string
	}{
		{Text: "Hi", Face: "happy"},
		{Text: "Again", Face: "happy"},
		{Text: "Whoa", Face: "shocked"},
	}, "")
	if faced[0].Face.Seen == "" || faced[1].Face.Seen != "" || faced[2].Face.Seen == "" {
		t.Fatalf("unexpected face tags: %+v", faced)
	}
	_ = fmt.Sprintf("%+v", faced)
}
