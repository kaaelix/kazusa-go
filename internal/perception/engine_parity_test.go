package perception_test

import (
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/perception"
)

func TestPerceptionParityHelpers(t *testing.T) {
	items := []perception.PendingItem{
		{ID: "1", SessionKey: "agent:k:chat:group:g", Sender: "a", Text: "first"},
		{ID: "2", SessionKey: "agent:k:chat:direct:u", Sender: "user:u", Text: "player", ByPlayer: true},
		{ID: "3", SessionKey: "agent:k:chat:group:g", Sender: "b", Text: "steer", Action: "STEER"},
	}
	picked := perception.BatchUrgentFirst(items, 2, 1000)
	if len(picked) != 2 || picked[0].ID != "2" || picked[1].ID != "3" {
		t.Fatalf("expected [2,3] preserving order, got %+v", picked)
	}

	look := perception.NextSilenceLook(perception.PendingItem{
		ID: "m1", SessionKey: "agent:k:chat:direct:u", Sender: "user:u", Text: "hi",
		Silence: &perception.SilenceMeta{MessageID: "m1", Looks: 1, Since: 10},
	}, 1000)
	if look.ID != "silence:m1:2" || !look.Foreseen || look.Timestamp != 1000+perception.FirstSilenceMS {
		t.Fatalf("unexpected next look: %+v", look)
	}

	rec := perception.WorthKeeping("k", "IGNORE", "", items, nil, 100, 200, nil)
	if rec == nil || rec.Outcome != "ignored" || len(rec.Lines) != 3 {
		t.Fatalf("unexpected worthKeeping: %+v", rec)
	}

	huddles := []perception.PendingItem{
		{ID: "h1", SessionKey: "agent:k:chat:huddle:r", Timestamp: 100},
		{ID: "h2", SessionKey: "agent:k:chat:huddle:r", Timestamp: 5000},
	}
	moot := perception.MootChatter(huddles, map[string]bool{}, 5000, 1000)
	if len(moot) != 1 || moot[0].ID != "h1" {
		t.Fatalf("expected only h1 moot, got %+v", moot)
	}
}
