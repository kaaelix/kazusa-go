package memory

import (
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

func TestIndexDBRetrieveAndRichPage(t *testing.T) {
	raw := "---\nname: Sweets Club\nknown:\n  everyone: knows\n---\n\n# Sweets Club\nMeets at [[cafe]].\n\n## Notes\n\n- 2026-12-20 (chat, sure): Loves tarts\n\n## History\n\n- 2026-12-19 (news): Opened branch\n\n## Open threads\n\n- Plan weekend trip\n\n## What they think of me\n\nFriendly rival.\n"
	rp := ParseRichPage(raw, "concepts/sweets.md")
	if len(rp.Notes) != 1 || len(rp.History) != 1 || !rp.History[0].News || len(rp.OpenThreads) != 1 || rp.TheyThinkOfMe != "Friendly rival." {
		t.Fatalf("unexpected rich page: %+v", rp)
	}

	idx, err := OpenIndexDB(filepath.Join(t.TempDir(), "idx.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer idx.Close()
	if err := idx.UpsertPage("world", rp.Page); err != nil {
		t.Fatal(err)
	}

	wm := NewWorldModel([]markdown.Page{
		rp.Page,
		{ID: "cafe", Name: "Cafe", Frontmatter: markdown.Frontmatter{Everyone: markdown.LevelHeardOf}},
	})
	res := Retrieve(wm, idx, RetrieveRequest{AgentID: "kazusa", Stimulus: "tarts", MaxResults: 5})
	if len(res) == 0 || res[0].ID != "sweets" {
		t.Fatalf("expected sweets retrieved via FTS5+graph, got %+v", res)
	}
}
