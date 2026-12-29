package world

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestLoadStarterWiki(t *testing.T) {
	starterWiki := "/root/.gemini/antigravity-cli/scratch/kazusa-ref/apps/kazusa/starter/shared/wiki"
	if _, err := os.Stat(starterWiki); err != nil {
		t.Skip("starter wiki not present")
	}

	dbPath := filepath.Join(t.TempDir(), "test.sqlite")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	wm := location.NewWorldMap()
	pl, ch, err := LoadWikiDir(starterWiki, st, wm)
	if err != nil {
		t.Fatal(err)
	}
	if pl < 1 || ch < 1 {
		t.Fatalf("expected >=1 place and >=1 character, got places=%d chars=%d", pl, ch)
	}

	chars, _ := st.ListCharacters()
	if len(chars) == 0 || chars[0].ID != "arona" {
		t.Fatalf("expected arona loaded, got %+v", chars)
	}
}
