package stage

import (
	"path/filepath"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestStageAndPlayAs(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "stage.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}

	mgr := NewManager(st)
	if !mgr.IsAIControlled("arona") {
		t.Fatal("expected arona AI-controlled by default")
	}
	if err := mgr.PlayAs("arona", "owner", 1000); err != nil {
		t.Fatal(err)
	}
	if mgr.IsAIControlled("arona") {
		t.Fatal("expected arona player-controlled during PlayAs")
	}
	if err := mgr.ReleasePlayer("arona", 2000); err != nil {
		t.Fatal(err)
	}
	if !mgr.IsAIControlled("arona") {
		t.Fatal("expected arona AI-controlled after ReleasePlayer")
	}
}
