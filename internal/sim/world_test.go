package sim

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestWorldClockPersistAndBroadcast(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "world.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	w := NewWorld(st)
	ch, unsub := w.Subscribe()
	defer unsub()

	run := true
	spd := 5.0
	w.SetClock(&run, &spd)

	select {
	case ev := <-ch:
		if ev.Kind != "clock" {
			t.Fatalf("expected clock event, got %q", ev.Kind)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for clock broadcast")
	}

	w.SyncFromClock(true, 5.0, 1234.5)
	reloaded := NewWorld(st)
	r, sp, simSec := reloaded.State()
	if !r || sp != 5.0 || simSec != 1234.5 {
		t.Fatalf("expected persisted clock (true, 5, 1234.5), got (%v, %v, %v)", r, sp, simSec)
	}
}
