package messaging

import (
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

func TestPR288SinceVisitorNamedChunksOverAndSaid(t *testing.T) {
	store, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer store.Close()

	// 1. Since reads messages in acceptance order across chats.
	for _, d := range []MessageDelivery{
		{ID: "m3", Sequence: 3, Sender: "bob", SenderName: "Bob", ChatID: "group:b", Audience: []string{"bob"}, Params: SendMessageParams{Text: "three"}, Timestamp: 3000},
		{ID: "m1", Sequence: 1, Sender: "alice", SenderName: "Alice", ChatID: "direct:a", Audience: []string{"alice", "bob"}, Params: SendMessageParams{Text: "one"}, Timestamp: 1000},
		{ID: "m2", Sequence: 2, Sender: "carol", SenderName: "Carol", ChatID: "group:b", Audience: []string{"carol"}, Params: SendMessageParams{Text: "two"}, Timestamp: 2000},
	} {
		if err := store.Register(d.ID, d, "", nil); err != nil {
			t.Fatalf("register %s: %v", d.ID, err)
		}
	}
	got := store.Since(0, 2)
	if len(got) != 2 || got[0].ID != "m1" || got[1].ID != "m2" {
		t.Fatalf("Since(0, 2) = %+v", got)
	}
	got2 := store.Since(2, 2)
	if len(got2) != 1 || got2[0].ID != "m3" {
		t.Fatalf("Since(2, 2) = %+v", got2)
	}
	if len(store.Since(3, 2)) != 0 {
		t.Fatalf("expected empty Since(3, 2)")
	}

	// 2. VisitorNamed matches visitor who wrote to participant under current name or guest id.
	vStore, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
	if err != nil {
		t.Fatalf("open vStore: %v", err)
	}
	defer vStore.Close()
	lines := []struct {
		sender, name string
		heard        []string
	}{
		{"guest:1", "Ann", []string{"alice"}},
		{"guest:2", "Ann", []string{"bob"}},
		{"guest:4", "Dee", []string{"alice"}},
		{"guest:5", "Dee", []string{"alice", "bob"}},
		{"guest:4", "Dee", []string{"bob"}},
		{"guest:7", "Eve", []string{"alice"}},
		{"guest:8", "Eve", []string{"alice"}},
		{"guest:3", "Old Name", []string{"alice"}},
		{"guest:3", "New Name", []string{"alice"}},
		{"carol", "Carol", []string{"alice"}},
		{"guest:6", "guest:1", []string{"alice"}},
	}
	for i, l := range lines {
		ts := int64((i + 1) * 1000)
		if l.name == "Eve" {
			ts = 6000
		}
		id := "v" + string(rune('a'+i))
		if err := vStore.Register(
			id,
			MessageDelivery{
				ID:         id,
				Sequence:   int64(i + 1),
				Sender:     l.sender,
				SenderName: l.name,
				ChatID:     "group:a",
				Audience:   l.heard,
				Params:     SendMessageParams{Text: "hi"},
				Timestamp:  ts,
			},
			"", nil,
		); err != nil {
			t.Fatalf("register visitor %d: %v", i, err)
		}
	}
	if sp, ok := vStore.VisitorNamed("alice", "ann"); !ok || sp.ID != "guest:1" || sp.Name != "Ann" {
		t.Fatalf("alice ann = %+v, %v", sp, ok)
	}
	if sp, ok := vStore.VisitorNamed("bob", "Ann"); !ok || sp.ID != "guest:2" {
		t.Fatalf("bob Ann = %+v, %v", sp, ok)
	}
	if sp, ok := vStore.VisitorNamed("alice", "Dee"); !ok || sp.ID != "guest:5" {
		t.Fatalf("alice Dee = %+v, %v", sp, ok)
	}
	if sp, ok := vStore.VisitorNamed("bob", "Dee"); !ok || sp.ID != "guest:4" {
		t.Fatalf("bob Dee = %+v, %v", sp, ok)
	}
	if sp, ok := vStore.VisitorNamed("alice", "Eve"); !ok || sp.ID != "guest:8" {
		t.Fatalf("alice Eve = %+v, %v", sp, ok)
	}
	if sp, ok := vStore.VisitorNamed("alice", "New Name"); !ok || sp.ID != "guest:3" {
		t.Fatalf("alice New Name = %+v, %v", sp, ok)
	}
	if sp, ok := vStore.VisitorNamed("alice", "guest:3"); !ok || sp.Name != "New Name" {
		t.Fatalf("alice guest:3 = %+v, %v", sp, ok)
	}
	if sp, ok := vStore.VisitorNamed("alice", "guest:1"); !ok || sp.ID != "guest:1" {
		t.Fatalf("alice guest:1 = %+v, %v", sp, ok)
	}
	if _, ok := vStore.VisitorNamed("alice", "Old Name"); ok {
		t.Fatalf("expected Old Name not found")
	}
	if _, ok := vStore.VisitorNamed("bob", "New Name"); ok {
		t.Fatalf("expected bob New Name not found")
	}
	if _, ok := vStore.VisitorNamed("alice", "Carol"); ok {
		t.Fatalf("expected Carol not found as visitor")
	}

	// 3. ChunksOver + PageLink.Said brings chunks for stretches alice heard, none for carol.
	eStore, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
	if err != nil {
		t.Fatalf("open eStore: %v", err)
	}
	defer eStore.Close()
	t0 := int64(1_763_632_800_000)
	for i := 0; i < 6; i++ {
		ts := t0 - int64((10-i)*3600_000)
		id := "f" + string(rune('0'+i))
		_ = eStore.Register(id, MessageDelivery{
			ID: id, Sequence: int64(i + 1),
			Sender: "bob", SenderName: "Bob", ChatID: "group:fill",
			Audience: []string{"alice", "bob", "carol"},
			Params:   SendMessageParams{Text: "filler chat line"}, Timestamp: ts,
		}, "", nil)
	}
	_ = eStore.Register("s1", MessageDelivery{
		ID: "s1", Sequence: 7, Sender: "bob", SenderName: "Bob",
		ChatID: "direct:ab", Audience: []string{"alice", "bob"},
		Params: SendMessageParams{Text: "the code is 7391"}, Timestamp: t0 - 30*60_000,
	}, "", nil)
	_ = eStore.Register("s2", MessageDelivery{
		ID: "s2", Sequence: 8, Sender: "bob", SenderName: "Bob",
		ChatID: "direct:ab", Audience: []string{"alice", "bob"},
		Params: SendMessageParams{Text: "hide it in the cake"}, Timestamp: t0 - 3*60_000,
	}, "", nil)
	eStore.CloseQuiet(t0 + 2*3600_000)
	over := eStore.ChunksOver("direct:ab", 7, 8)
	if len(over) == 0 {
		t.Fatalf("expected chunks over direct:ab 7..8")
	}
	zero := 0.0
	w := &RecallWeights{Source: 1}
	q := EpisodeSearchQuery{
		Texts: []string{"how did the heist go"},
		Pages: []PageLink{{
			ID:   "heist",
			Said: []memory.Said{{ChatID: "direct:ab", From: 7, To: 7}, {ChatID: "direct:ab", From: 8, To: 8}},
		}},
		Limits: &EpisodeLimits{Weights: w, Floor: &zero},
	}
	eps := FindEpisodes(eStore, "alice", q, EpisodesTokens)
	if len(eps) == 0 {
		t.Fatalf("expected episodes for alice via PageLink.Said")
	}
	if len(FindEpisodes(eStore, "carol", q, EpisodesTokens)) != 0 {
		t.Fatalf("expected no episodes for carol")
	}
}
