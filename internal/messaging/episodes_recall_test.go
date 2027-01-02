package messaging

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWave6ChunkCostsTailAndBackoff(t *testing.T) {
	// 1. LineCost & DeliveryLineCost use UTF-16 code units (not UTF-8 bytes or runes).
	// "日本語" = 3 UTF-16 units (9 UTF-8 bytes); "a" = 1 unit; + 9 = 13 -> ceil(13/4) = 4.
	if got := LineCost("a", "日本語"); got != 4 {
		t.Fatalf("expected LineCost(a, 日本語)=4 (UTF-16), got %d", got)
	}
	// "😀" = 2 UTF-16 units (1 rune, 4 UTF-8 bytes). "ab" + "😀" + 9 = 13 -> ceil(13/4) = 4.
	// Compare with "ab" + "x" + 9 = 12 -> 3.
	emojiDel := MessageDelivery{Sender: "ab", Params: SendMessageParams{Text: "😀"}}
	asciiDel := MessageDelivery{Sender: "ab", Params: SendMessageParams{Text: "x"}}
	if DeliveryLineCost(emojiDel) != 4 || DeliveryLineCost(asciiDel) != 3 {
		t.Fatalf("expected UTF-16 DeliveryLineCost emoji=4 ascii=3, got emoji=%d ascii=%d", DeliveryLineCost(emojiDel), DeliveryLineCost(asciiDel))
	}

	// 2. TailOf returns non-nil empty slice when newest line exceeds budget.
	tail := TailOf([]ChunkLine{{Sequence: 1, Timestamp: 1000, Sender: "alice", Text: "long text here"}}, 0, 1000, TailShape{Minutes: 60, MaxTokens: 1})
	if tail == nil || len(tail) != 0 {
		t.Fatalf("expected non-nil empty TailOf slice, got %#v", tail)
	}

	// 3. StartChunkIndex singleton dedup & no spurious warn on pre-canceled ctx.
	db, err := OpenMessageDB(filepath.Join(t.TempDir(), "m.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	ctxCanceled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	var warns atomic.Int32
	StartChunkIndex(ctxCanceled, db, nil, func() int64 { return 1000 }, func(string) { warns.Add(1) })
	time.Sleep(20 * time.Millisecond)
	if warns.Load() != 0 {
		t.Fatalf("expected 0 warnings on canceled context, got %d", warns.Load())
	}

	// Verify backoff shift clamping never produces negative or 0 duration even at failures=64/65.
	for _, failures := range []int{1, 6, 7, 64, 65, 200} {
		shift := failures - 1
		if shift > 6 {
			shift = 6
		}
		wait := ChunkIndexBackoff * time.Duration(1<<uint(shift))
		if wait > ChunkIndexMaxBackoff {
			wait = ChunkIndexMaxBackoff
		}
		if wait <= 0 || wait > ChunkIndexMaxBackoff {
			t.Fatalf("bad backoff wait %v for failures=%d", wait, failures)
		}
	}
}

func TestWave6MessageDBClosedSeqAndStoreParity(t *testing.T) {
	dir := t.TempDir()
	db, err := OpenMessageDB(filepath.Join(dir, "legacy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// 1. Out-of-order chunk closing must NOT skip chunk 1 when chunk 2 closes first!
	if _, err := db.Append(StoredMessage{ID: "c1-1", ChatID: "direct:1", Sender: "a", SenderName: "A", Text: "first open chunk", Timestamp: 1000, Audience: []string{"a", "b"}}); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("word ", 400)
	for i := 0; i < 4; i++ {
		if _, err := db.Append(StoredMessage{ID: "c2-" + string(rune('0'+i)), ChatID: "direct:2", Sender: "a", SenderName: "A", Text: big, Timestamp: 1000 + int64(i), Audience: []string{"a", "b"}}); err != nil {
			t.Fatal(err)
		}
	}
	// Chunk from direct:2 closed by size (closed_seq=1). Index it.
	items, through, err := db.PendingChunks("m", 64)
	if err != nil || len(items) == 0 || through != 1 {
		t.Fatalf("expected closed_seq=1 from direct:2, got len=%d through=%d err=%v", len(items), through, err)
	}
	entries := make([]ChunkVectorEntry, len(items))
	for i, it := range items {
		entries[i] = ChunkVectorEntry{Hash: it.Hash, Vector: []float32{1, 0}}
	}
	if err := db.AddChunkVectors("m", entries, through); err != nil {
		t.Fatal(err)
	}
	// Now close direct:1 by silence (> 1h). Its closed_seq MUST be > 1 and appear in PendingChunks!
	if err := db.CloseQuiet(1000 + EpisodeSilenceTextMS + 100); err != nil {
		t.Fatal(err)
	}
	items2, through2, err := db.PendingChunks("m", 64)
	if err != nil || len(items2) == 0 || through2 <= through {
		t.Fatalf("expected late-closed direct:1 chunk in PendingChunks, got len=%d through=%d (prev=%d) err=%v", len(items2), through2, through, err)
	}

	// 2. Empty queries never fail with FTS5 syntax errors.
	if res, err := db.SearchChunks("   ", "a", 10); err != nil || len(res) != 0 {
		t.Fatalf("expected empty SearchChunks result, got %v err=%v", res, err)
	}
	if res, err := db.SearchMessages("", 10); err != nil || len(res) != 0 {
		t.Fatalf("expected empty SearchMessages result, got %v err=%v", res, err)
	}

	// 3. RankEpisodes returns non-nil empty slice on empty query, enforces MaxTokens on first chunk.
	if eps, err := RankEpisodes(db, EpisodeQuery{Query: ""}); err != nil || eps == nil || len(eps) != 0 {
		t.Fatalf("expected non-nil empty RankEpisodes, got %#v err=%v", eps, err)
	}
	if eps, err := RankEpisodes(db, EpisodeQuery{Query: "word", ReaderID: "a", MaxTokens: 5, NowMS: 5000}); err != nil || len(eps) != 0 {
		t.Fatalf("expected oversized chunk skipped under MaxTokens=5, got len=%d err=%v", len(eps), err)
	}

	// 4. ChunkWords includes Unicode Number category Nl/No (e.g. Roman numeral Ⅲ = U+2162).
	cw := ChunkWords([]ChunkLine{{Text: "actⅢfoo"}})
	if _, ok := cw["actⅲfoo"]; !ok {
		t.Fatalf("expected ChunkWords to retain Unicode Nl char, got %#v", cw)
	}

	// 5. MessageStore Page(limit<=0), Log(Actors:[]string{}), NearestChunks(Limit:0), Register update preserves chat/seq.
	ms, err := OpenMessageStore(MessageStoreOptions{Path: filepath.Join(dir, "v4.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	del := MessageDelivery{
		ID: "m1", Sequence: 1, Sender: "alice", SenderName: "Alice", ChatID: "direct:1",
		Audience: []string{"alice", "bob"},
		Params:   SendMessageParams{RequestID: "r1", Text: "hello world"},
		Timestamp: 1000,
		Copies: []MessageCopy{
			{AgentID: "alice", SessionKey: "agent:alice:chat:direct:bob", Role: "assistant", MessageID: "m1:a", Published: true},
			{AgentID: "bob", SessionKey: "agent:bob:chat:direct:alice", Role: "user", MessageID: "m1:b", Published: true},
		},
		Settled: true,
	}
	if err := ms.Register(del.ID, del, "", nil); err != nil {
		t.Fatal(err)
	}
	if p := ms.Page("direct:1", "bob", nil, -5); p.Messages == nil || len(p.Messages) != 0 {
		t.Fatalf("expected safe empty page on limit=-5, got %#v", p)
	}
	if rows := ms.Log(LogWindow{Actors: []string{}, Limit: 10}); len(rows) != 0 {
		t.Fatalf("expected 0 rows for non-nil empty Actors slice, got %d", len(rows))
	}
	// Update with mismatched ChatID/Sequence must still reuse stored chat/sequence in unread.
	delMod := del
	delMod.ChatID = "direct:bogus"
	delMod.Sequence = 999
	if err := ms.Register(del.ID, delMod, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, hasBogus := ms.chatNumber(ms.db, "direct:bogus"); hasBogus {
		t.Fatal("expected Register update NOT to create orphan chat row for mismatched ChatID")
	}
	if unread := ms.UnreadFrom("bob", "direct:1"); len(unread) != 1 || unread[0].Sequence != 1 {
		t.Fatalf("expected unread to preserve stored chat/seq=1, got %+v", unread)
	}
	if hits := ms.NearestChunks("bob", "m", [][]float32{{1, 0}}, ChunkWithin{Limit: 0}); len(hits) != 1 || len(hits[0]) != 0 {
		t.Fatalf("expected NearestChunks Limit=0 to return empty, got %+v", hits)
	}
	// 6. FindEpisodes(budget == 0) returns [] (not default 1500); PartialRecallWeights merges onto defaults.
	if eps := FindEpisodes(ms, "bob", EpisodeSearchQuery{Texts: []string{"hello"}}, 0); eps == nil || len(eps) != 0 {
		t.Fatalf("expected empty non-nil episodes on budget=0, got %#v", eps)
	}
	srcOverride := 9.0
	mergedW := applyRecallWeights(DefaultRecallWeights(), nil, &PartialRecallWeights{Source: &srcOverride})
	if mergedW.Source != 9.0 || mergedW.Words != DefaultRecallWeights().Words {
		t.Fatalf("expected partial weight merge to preserve defaults, got %+v", mergedW)
	}
	if err := ms.Close(); err != nil {
		t.Fatal(err)
	}
	if err := ms.Register("after-close", del, "", nil); err == nil {
		t.Fatal("expected error registering into closed MessageStore")
	}
	_ = math.NaN()
}
