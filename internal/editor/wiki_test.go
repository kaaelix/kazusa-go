package editor

import "testing"

func TestSaveReadAndSearchWiki(t *testing.T) {
	dir := t.TempDir()
	_, err := SavePage(dir, "concepts/cafe.md", "---\nname: Cafe\nplace_id: cafe\n---\n# Cafe\nA cozy spot.")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadPage(dir, "../escape.md"); err == nil {
		t.Fatal("expected path traversal error")
	}
	res, err := SearchPages(dir, "cozy", 10)
	if err != nil || len(res) != 1 || res[0].ID != "cafe" {
		t.Fatalf("unexpected search results: %+v err=%v", res, err)
	}
}
