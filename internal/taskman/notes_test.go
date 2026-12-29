package taskman

import "testing"

func TestNoteFromClosingTextAndWithin(t *testing.T) {
	if _, ok := NoteFromClosingText("NO_REPLY"); ok {
		t.Fatal("expected NO_REPLY dropped")
	}
	if _, ok := NoteFromClosingText("[face=happy] hi"); ok {
		t.Fatal("expected unsaid speech markup rejected")
	}
	note, ok := NoteFromClosingText("Finished reading at the cafe. NO_REPLY")
	if !ok || note != "Finished reading at the cafe." {
		t.Fatalf("unexpected note: %q ok=%v", note, ok)
	}
	kept := NotesWithin([]TurnNote{
		{RunID: "1", Text: "first"},
		{RunID: "2", Text: "second"},
		{RunID: "3", Text: "third"},
	}, 2, func(TurnNote) int { return 1 })
	if len(kept) != 2 || kept[0].RunID != "1" || kept[1].RunID != "3" {
		t.Fatalf("expected first+newest notes, got %+v", kept)
	}
}
