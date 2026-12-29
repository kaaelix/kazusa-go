package messaging

import (
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func testDelivery(seq int64, sender, chatID string, audience []string, minute int64, params SendMessageParams, unread ...string) MessageDelivery {
	t0, _ := time.Parse(time.RFC3339, "2026-11-20T09:00:00Z")
	at := t0.UnixMilli() + minute*60_000
	unreadSet := make(map[string]bool, len(unread))
	for _, u := range unread {
		unreadSet[u] = true
	}
	copies := make([]MessageCopy, len(audience))
	for i, agentID := range audience {
		sk := fmt.Sprintf("agent:%s:chat:%s", agentID, chatID)
		if strings.HasPrefix(chatID, "direct:") {
			other := ""
			for _, o := range audience {
				if o != agentID {
					other = o
					break
				}
			}
			sk = fmt.Sprintf("agent:%s:chat:direct:%s", agentID, other)
		}
		role := "user"
		if agentID == sender {
			role = "assistant"
		}
		var readAt *int64
		if agentID != sender && !unreadSet[agentID] {
			r := at + 1
			readAt = &r
		}
		copies[i] = MessageCopy{
			AgentID:    agentID,
			SessionKey: sk,
			Role:       role,
			MessageID:  fmt.Sprintf("x%d:%s", seq, agentID),
			Published:  true,
			Notified:   true,
			ReadAt:     readAt,
		}
	}
	if params.RequestID == "" {
		params.RequestID = fmt.Sprintf("r%d", seq)
	}
	return MessageDelivery{
		ID:         fmt.Sprintf("m%d", seq),
		Sequence:   seq,
		Sender:     sender,
		SenderName: strings.ToUpper(sender),
		ChatID:     chatID,
		Audience:   audience,
		Params:     params,
		Timestamp:  at,
		Copies:     copies,
	}
}

func episodeTexts(s *MessageStore, agentID, text string) [][]string {
	eps := FindEpisodes(s, agentID, EpisodeSearchQuery{Texts: []string{text}}, EpisodesTokens)
	out := make([][]string, len(eps))
	for i, ep := range eps {
		lines := make([]string, len(ep.Lines))
		for j, l := range ep.Lines {
			lines[j] = l.Text
		}
		out[i] = lines
	}
	return out
}

func TestMessageStoreAndEpisodesParity(t *testing.T) {
	t.Run("searches words as they were heard", func(t *testing.T) {
		s, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		m1 := testDelivery(1, "bob", "huddle:h", []string{"alice", "bob"}, 0, SendMessageParams{Text: "waves the lantern", Type: "action"})
		m2 := testDelivery(2, "bob", "huddle:h", []string{"alice", "bob"}, 1, SendMessageParams{Text: "fine", Face: &MessageFace{Name: "glum", Seen: "Bob scowls."}})
		if err := s.Register(m1.ID, m1, "plaza", nil); err != nil {
			t.Fatal(err)
		}
		if err := s.Register(m2.ID, m2, "plaza", nil); err != nil {
			t.Fatal(err)
		}
		if got := s.Find("alice", `"lantern"`, nil, SearchWithin{Limit: 5}); len(got) != 1 || got[0].Message.ID != "m1" {
			t.Fatalf("expected m1 for lantern, got %+v", got)
		}
		if got := s.Find("alice", `"scowl"`, nil, SearchWithin{Limit: 5}); len(got) != 1 || got[0].Message.ID != "m2" {
			t.Fatalf("expected m2 for scowl, got %+v", got)
		}
		want := [][]string{{"*waves the lantern*", "Bob scowls. fine"}}
		if got := episodeTexts(s, "alice", "the lantern"); !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("never reaches past audience or unread", func(t *testing.T) {
		s, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		before := []string{"alice", "bob"}
		after := []string{"alice", "carol"}
		msgs := []MessageDelivery{
			testDelivery(1, "alice", "group:g", before, 0, SendMessageParams{Text: "the vault code is seven"}),
			testDelivery(2, "bob", "group:g", before, 1, SendMessageParams{Text: "seven, got it, the vault"}),
			testDelivery(3, "alice", "group:g", after, 120, SendMessageParams{Text: "the vault code changed to nine"}),
			testDelivery(4, "carol", "group:g", after, 121, SendMessageParams{Text: "nine for the vault, noted"}),
			testDelivery(5, "carol", "group:g", after, 122, SendMessageParams{Text: "the vault is open now"}, "alice"),
		}
		for _, m := range msgs {
			if err := s.Register(m.ID, m, "", nil); err != nil {
				t.Fatal(err)
			}
		}
		bob := flattenTexts(episodeTexts(s, "bob", "vault code"))
		if !slices.Contains(bob, "the vault code is seven") || strings.Contains(strings.Join(bob, " "), "nine") {
			t.Fatalf("bob leaked future messages: %v", bob)
		}
		carol := flattenTexts(episodeTexts(s, "carol", "vault code"))
		if !slices.Contains(carol, "nine for the vault, noted") || strings.Contains(strings.Join(carol, " "), "seven") {
			t.Fatalf("carol leaked past messages: %v", carol)
		}
		alice := flattenTexts(episodeTexts(s, "alice", "vault open"))
		if slices.Contains(alice, "the vault is open now") {
			t.Fatalf("alice leaked unread message: %v", alice)
		}
		if got := s.Find("alice", `"open"`, nil, SearchWithin{Limit: 5}); len(got) != 0 {
			t.Fatalf("expected unread filtered from Find, got %+v", got)
		}
		sent := s.SentBy("alice", []string{"carol"}, SearchWithin{Limit: 5})
		if len(sent) != 1 || sent[0].Params.Text != "nine for the vault, noted" {
			t.Fatalf("unexpected SentBy: %+v", sent)
		}
	})

	t.Run("never surfaces empty huddle and respects hidden lines before limit", func(t *testing.T) {
		s, err := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		solo1 := testDelivery(1, "alice", "huddle:solo", []string{"alice"}, 0, SendMessageParams{Text: "the sandwiches for the picnic"})
		solo2 := testDelivery(2, "alice", "huddle:solo", []string{"alice"}, 1, SendMessageParams{Text: "sandwiches, sandwiches, la la"})
		real1 := testDelivery(3, "alice", "huddle:h", []string{"alice", "bob"}, 40, SendMessageParams{Text: "sandwiches for the picnic?"})
		real2 := testDelivery(4, "bob", "huddle:h", []string{"alice", "bob"}, 41, SendMessageParams{Text: "yes please"})
		for _, m := range []MessageDelivery{solo1, solo2, real1, real2} {
			_ = s.Register(m.ID, m, "", nil)
		}
		want := [][]string{{"sandwiches for the picnic?", "yes please"}}
		if got := episodeTexts(s, "alice", "picnic sandwiches"); !reflect.DeepEqual(got, want) {
			t.Fatalf("got %v, want %v", got, want)
		}

		// Hidden lines excluded before limit.
		s2, _ := OpenMessageStore(MessageStoreOptions{Path: ":memory:"})
		defer s2.Close()
		asked := testDelivery(1, "bob", "direct:ab", []string{"alice", "bob"}, 0, SendMessageParams{Text: "will you mind my kite over the long weekend?"})
		_ = s2.Register(asked.ID, asked, "", nil)
		var hideIDs []string
		for i := 0; i < 50; i++ {
			tm := testDelivery(int64(2+i), "bob", "direct:ab", []string{"alice", "bob"}, int64(900+i), SendMessageParams{Text: "kite!"})
			hideIDs = append(hideIDs, tm.ID)
			_ = s2.Register(tm.ID, tm, "", nil)
		}
		eps := FindEpisodes(s2, "alice", EpisodeSearchQuery{
			Texts:  []string{"kite"},
			Hidden: &HiddenLines{IDs: hideIDs},
		}, EpisodesTokens)
		if len(eps) != 1 || eps[0].Lines[0].Text != "will you mind my kite over the long weekend?" {
			t.Fatalf("unexpected hidden-filtered episodes: %+v", eps)
		}
	})

	t.Run("typo spelling, silence close, conversation stats, slim roundtrip, and vectors", func(t *testing.T) {
		dbFile := filepath.Join(t.TempDir(), "messages.sqlite")
		nowMS := int64(1_700_000_000_000)
		s, err := OpenMessageStore(MessageStoreOptions{
			Path: dbFile,
			Now:  func() int64 { return nowMS },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()

		m1 := testDelivery(1, "bob", "direct:ab", []string{"alice", "bob"}, 0, SendMessageParams{Text: "dancing under the eclipse tonight"})
		m2 := testDelivery(2, "alice", "direct:ab", []string{"alice", "bob"}, 2, SendMessageParams{Text: "see you there"})
		m3 := testDelivery(3, "bob", "direct:ab", []string{"alice", "bob"}, 5, SendMessageParams{Text: "bring lantern"}, "alice")
		for _, m := range []MessageDelivery{m1, m2, m3} {
			if err := s.Register(m.ID, m, "", nil); err != nil {
				t.Fatal(err)
			}
		}

		// Slim encode/decode roundtrip preserves settled & sessionKey.
		got1, ok := s.Lookup("m1")
		if !ok || !got1.Settled || got1.Copies[0].SessionKey != "agent:alice:chat:direct:bob" {
			t.Fatalf("unexpected slim lookup: ok=%v %+v", ok, got1)
		}

		// Conversation & UnansweredBursts & Exchange.
		conv := s.Conversation("alice", "direct:ab", nil)
		if conv.Unanswered != 1 || conv.UnansweredBy["bob"] != 1 {
			t.Fatalf("unexpected conversation: %+v", conv)
		}
		if s.UnansweredBursts("bob", "direct:ab", 60_000) != 1 {
			t.Fatalf("expected 1 unanswered burst")
		}
		ex := s.Exchange("alice", "direct:ab", 10*60_000)
		if ex == nil || ex.Messages != 3 || !ex.Answered || !ex.Heard {
			t.Fatalf("unexpected exchange: %+v", ex)
		}

		// Typo tolerance finds "dancing" from "dancng".
		sp := s.Spell("dancng")
		if hits := s.Find("alice", "", &sp, SearchWithin{Limit: 5}); len(hits) != 1 || hits[0].Message.ID != "m1" {
			t.Fatalf("typo search failed: spelled=%+v hits=%+v", sp, hits)
		}

		// CloseQuiet + PendingChunks + AddChunkVectors + NearestChunks.
		closed := s.CloseQuiet(m3.Timestamp + 2*3_600_000)
		if closed != 1 {
			t.Fatalf("expected 1 closed chunk, got %d", closed)
		}
		pend := s.PendingChunks("test-model", 10)
		if len(pend.Texts) != 1 || pend.Through != 1 {
			t.Fatalf("unexpected pending chunks: %+v", pend)
		}
		vec := []float32{1, 0, 0}
		if err := s.AddChunkVectors("test-model", []ChunkVectorEntry{{Hash: pend.Texts[0].Hash, Vector: vec}}, pend.Through); err != nil {
			t.Fatal(err)
		}
		st := s.ChunkIndexState("test-model")
		if st.Closed != 1 || st.EmbeddedThrough != 1 || st.OldestPendingAt != nil {
			t.Fatalf("unexpected index state: %+v", st)
		}
		near := s.NearestChunks("alice", "test-model", [][]float32{{1, 0, 0}}, ChunkWithin{Limit: 5})
		if len(near) != 1 || len(near[0]) != 1 || near[0][0].Score < 0.99 {
			t.Fatalf("unexpected nearest chunks: %+v", near)
		}

		// Around & Log & CompanyOf & Together & LastName.
		nb := s.Around("alice", "m2", "direct:ab", 2, 5)
		if len(nb.Before) != 1 || nb.Before[0].ID != "m1" || len(nb.After) != 0 {
			t.Fatalf("unexpected around (unread excluded): %+v", nb)
		}
		if !s.Together("alice", "bob", "direct:ab", 0) {
			t.Fatalf("expected alice & bob together")
		}
		if comp := s.CompanyOf("alice"); !slices.Equal(comp, []string{"bob"}) {
			t.Fatalf("unexpected company: %v", comp)
		}
		if name, ok := s.LastName("bob"); !ok || name != "BOB" {
			t.Fatalf("unexpected lastName: %q %v", name, ok)
		}
		logRows := s.Log(LogWindow{Limit: 2, Actors: []string{"alice"}})
		if len(logRows) != 2 || logRows[0].ID != "m3" {
			t.Fatalf("unexpected log: %+v", logRows)
		}
	})
}

func flattenTexts(in [][]string) []string {
	var out []string
	for _, grp := range in {
		out = append(out, grp...)
	}
	return out
}
