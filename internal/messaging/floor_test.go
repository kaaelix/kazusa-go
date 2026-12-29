package messaging

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestFloorPriorityAndCutIn(t *testing.T) {
	f := NewFloors()
	f.CutIn("h1", "a", "pA")
	if facts := f.Contested("h1", "b", "pB"); facts == nil || facts.Turn != "a" {
		t.Fatalf("expected contested turn=a, got %+v", facts)
	}

	gotOrder := make(chan string, 2)
	go func() {
		_ = f.Take(context.Background(), "h1", FloorClaim{AgentID: "b", PlanID: "pB", Choice: FloorWait}, nil)
		gotOrder <- "b-wait"
	}()
	time.Sleep(15 * time.Millisecond)
	go func() {
		_ = f.Take(context.Background(), "h1", FloorClaim{AgentID: "c", PlanID: "pC", Choice: FloorNext}, nil)
		gotOrder <- "c-next"
	}()
	time.Sleep(15 * time.Millisecond)

	// Finishing A's line lets NEXT (c) cut ahead of WAIT (b).
	f.Done("h1", "pA")
	if first := <-gotOrder; first != "c-next" {
		t.Fatalf("expected c-next before b-wait, got %s", first)
	}
	f.EndTurn("h1", "pA")
	f.EndTurn("h1", "pC")
	if second := <-gotOrder; second != "b-wait" {
		t.Fatalf("expected b-wait second, got %s", second)
	}
	f.EndTurn("h1", "pB")
}

type fakeEmbedder struct{}

func (fakeEmbedder) ModelKey() string { return "test/emb" }
func (fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		out[i] = []float32{0.1, 0.2, 0.3}
	}
	return out, nil
}

func TestChunkIndexTailStartAndConversations(t *testing.T) {
	db, err := OpenMessageDB(filepath.Join(t.TempDir(), "ci.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, _ = db.Append(StoredMessage{ID: "m1", ChatID: "huddle:cafe", Sender: "a", Text: "Tart time!", Timestamp: 1000, Audience: []string{"a", "b"}})
	// Silence closes m1 chunk after 15 min.
	n, err := IndexChunks(context.Background(), db, fakeEmbedder{}, 1000+20*60_000, 10)
	if err != nil || n != 1 {
		t.Fatalf("expected 1 chunk embedded, got n=%d err=%v", n, err)
	}
	// Second pass is idempotent (0 new).
	n2, err := IndexChunks(context.Background(), db, fakeEmbedder{}, 1000+25*60_000, 10)
	if err != nil || n2 != 0 {
		t.Fatalf("expected 0 chunks on second pass, got n2=%d err=%v", n2, err)
	}
	// For huddle closed by silence, tailStart does NOT cross silence (stays at LastSequence=1).
	if ts := TailStart(db, "huddle:cafe", 1); ts != 1 {
		t.Fatalf("expected tailStart=1 for silence-closed huddle chunk, got %d", ts)
	}

	hits, err := db.SearchMessages("Tart", 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("expected 1 message FTS hit, got %+v err=%v", hits, err)
	}

	w := Written("[face=happy] *waves*", []string{"happy"}, true)
	if w.Type != "action" || w.Text != "waves" || w.Face != "happy" {
		t.Fatalf("unexpected written bubble: %+v", w)
	}
	if got := HeardAs(w.Type, w.Text, "", "", FaceTag(w.Face)); got != "[face=happy] *waves*" {
		t.Fatalf("unexpected heardAs: %q", got)
	}
	if got := SpokenWords("*sighs* Hello... ...world!"); got != "Hello...world!" {
		t.Fatalf("unexpected spokenWords: %q", got)
	}
	tidied := TidyBubbles([]string{`[face=happy]`, `"Good morning!"`}, true)
	if len(tidied) != 1 || tidied[0] != "[face=happy] Good morning!" {
		t.Fatalf("unexpected tidyBubbles: %+v", tidied)
	}
}
