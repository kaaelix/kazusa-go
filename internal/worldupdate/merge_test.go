package worldupdate

import (
	"strings"
	"testing"
)

func TestMergeMarkdown(t *testing.T) {
	base := "---\nname: Cafe\nmap: { x: 0, y: 0 }\n---\n\n# Cafe\nOld lead.\n\n## Notes\n\n- Old note\n"
	tmpl := "---\nname: Cafe\nmap: { x: 10, y: 20 }\n---\n\n# Cafe\nNew lead.\n\n## Notes\n\n- Old note\n- Creator note\n"
	live := "---\nname: Cafe\nmap: { x: 5, y: 5 }\n---\n\n# Cafe\nOld lead.\n\n## Notes\n\n- Old note\n- Play note\n"

	res := MergeMarkdown(&base, tmpl, live, MergePolicy{Owner: OwnerWorld, Layout: "keep"})
	if len(res.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts, got %+v", res.Conflicts)
	}
	if !strings.Contains(res.Text, "x: 5, y: 5") {
		t.Fatalf("expected live map layout kept:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "New lead.") {
		t.Fatalf("expected creator lead update taken:\n%s", res.Text)
	}
	if !strings.Contains(res.Text, "Creator note") || !strings.Contains(res.Text, "Play note") {
		t.Fatalf("expected union notes:\n%s", res.Text)
	}
}
