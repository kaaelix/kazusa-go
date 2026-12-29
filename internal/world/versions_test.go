package world

import "testing"

func TestVersionsAndNextVersion(t *testing.T) {
	if !IsValidWorldVersion("1.2.3") || IsValidWorldVersion("1.2") {
		t.Fatal("world version regex check failed")
	}
	if NewerKazusa("0.12.0-3-g5a32cac", "0.11.9") != "0.12.0" {
		t.Fatal("expected newer kazusa 0.12.0")
	}
	if got := NextVersion("1.2.3", []string{"shared/wiki/a.md"}, []string{"shared/wiki/a.md", "shared/wiki/b.md"}); got != "1.3.0" {
		t.Fatalf("expected minor bump 1.3.0, got %s", got)
	}
	if got := NextVersion("1.2.3", []string{"shared/wiki/a.md"}, []string{}); got != "2.0.0" {
		t.Fatalf("expected major bump 2.0.0, got %s", got)
	}
	if got := NextVersion("1.2.3", []string{"shared/wiki/a.md"}, []string{"shared/wiki/a.md"}); got != "1.2.4" {
		t.Fatalf("expected patch bump 1.2.4, got %s", got)
	}
}
