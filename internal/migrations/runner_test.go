package migrations

import (
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestRunMigrationsIdempotent(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "m.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	calls := 0
	list := []Migration{
		{ID: "0002-second", Run: func() (string, error) { calls++; return "second", nil }},
		{ID: "0001-first", Run: func() (string, error) { calls++; return "first", nil }},
	}
	if err := Run(st, list); err != nil {
		t.Fatal(err)
	}
	if err := Run(st, list); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("expected 2 total calls (idempotent), got %d", calls)
	}
}
