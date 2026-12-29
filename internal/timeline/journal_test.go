package timeline

import "testing"

func TestWithJournalSeqDeterministic(t *testing.T) {
	ev := JournalEvent{
		SimTime: 1200,
		Kind:    "message",
		Actors:  []string{"arona"},
		Payload: map[string]any{"messageId": "m1"},
	}
	a := WithJournalSeq(ev)
	b := WithJournalSeq(ev)
	if a.Seq != b.Seq || a.Seq < 1200000 || a.Seq >= 1201000 {
		t.Fatalf("unexpected seq: %d vs %d", a.Seq, b.Seq)
	}
}
