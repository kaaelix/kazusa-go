package messaging

import "testing"

func TestChunksAndEpisodes(t *testing.T) {
	if MediumOf("huddle:cafe") != ChatMediumInPerson || SilenceOf(ChatMediumInPerson) != 15*60_000 {
		t.Fatal("unexpected huddle medium or silence")
	}
	lines := []ChunkLine{
		{Sequence: 1, Timestamp: 1000, Sender: "a", Text: "old line"},
		{Sequence: 2, Timestamp: 90_000, Sender: "b", Text: "recent line one"},
		{Sequence: 3, Timestamp: 95_000, Sender: "a", Text: "recent line two"},
	}
	tail := TailOf(lines, 1, 100_000, TailShape{Minutes: 1, MaxTokens: 100})
	if len(tail) != 2 || tail[0].Sequence != 2 || tail[1].Sequence != 3 {
		t.Fatalf("unexpected tail: %+v", tail)
	}
	w1 := ChunkWords(lines[:2])
	w2 := ChunkWords(lines[1:])
	if sim := WordSimilarity(w1, w2); sim <= 0 || sim >= 1 {
		t.Fatalf("unexpected jaccard similarity: %v", sim)
	}
	mean, spread, ok := CurveOf([]float64{2, 4})
	if !ok || mean != 3 || spread != 1 {
		t.Fatalf("unexpected curve: mean=%v spread=%v ok=%v", mean, spread, ok)
	}
}
