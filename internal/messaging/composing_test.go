package messaging

import (
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestComposingAndCutOff(t *testing.T) {
	rates := DefaultComposingRates()
	ms := ComposingMs("hello world", false, MediumSpeaking, rates)
	if ms <= 300 {
		t.Fatalf("expected >300ms for speaking hello world, got %d", ms)
	}
	if got := ComposingMs("", true, MediumTyping, rates); got != 1500 {
		t.Fatalf("expected 1500ms sticker pick time, got %d", got)
	}
	if got := CutOff("hello world!", 0.5, rates); got != "hello—" {
		t.Fatalf("expected 'hello—', got %q", got)
	}
}

func TestCompanyInAndFormat(t *testing.T) {
	lines := []CompanyLine{
		{Sender: "a", ChatID: "h1", Timestamp: 1},
		{Sender: "b", ChatID: "h1", Timestamp: 2},
		{Sender: "a", ChatID: "d1", Timestamp: 3},
	}
	chats := map[string]CompanyChat{
		"h1": {Kind: "huddle", Members: []string{"a", "b"}},
		"d1": {Kind: "direct", Members: []string{"a", "c"}},
	}
	comp := CompanyIn("a", lines, func(id string) (CompanyChat, bool) {
		c, ok := chats[id]
		return c, ok
	})
	if got := FormatCompany(comp); got != "b (in person), c (by text)" {
		t.Fatalf("unexpected company format: %q", got)
	}
}

func TestFriendsWorkflow(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "f.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	fm := NewFriendsManager(st, nil)
	if ch, err := fm.Add("kazusa", "reisa"); err != nil || ch != FriendAskedChange {
		t.Fatalf("expected asked, got %s err=%v", ch, err)
	}
	if fm.CanText("kazusa", "reisa") {
		t.Fatal("should not text before accepted")
	}
	if ch, err := fm.Add("reisa", "kazusa"); err != nil || ch != FriendAccepted {
		t.Fatalf("expected accepted, got %s err=%v", ch, err)
	}
	if !fm.CanText("kazusa", "reisa") {
		t.Fatal("should text after accepted")
	}
}
