package stage

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestStageFullAbsenceAndHandBack(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "stage-full.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(st)
	mgr.Configure(StageConfig{DefaultOnstage: false, Cast: []string{"kazusa"}})
	if !mgr.IsOnstage("kazusa") || mgr.IsOnstage("arona") {
		t.Fatal("expected only cast member onstage by default")
	}
	if !mgr.Untouched() {
		t.Fatal("expected untouched initially")
	}

	p := &Person{ID: "user:alice", Name: "Alice"}
	if _, _, err := mgr.Set("arona", false, 100, p); err == nil {
		t.Fatal("expected error playing offstage character")
	}
	if _, _, err := mgr.Set("arona", true, 100, p); err != nil {
		t.Fatalf("unexpected error bringing onstage played: %v", err)
	}
	if got, ok := mgr.Playing("user:alice"); !ok || got != "arona" {
		t.Fatalf("expected alice playing arona, got %s %v", got, ok)
	}
	if _, _, err := mgr.SetPlayer("kazusa", p, 200); err == nil {
		t.Fatal("expected error claiming second character for same person")
	}
	if _, _, err := mgr.Set("arona", false, 300, nil); err == nil {
		t.Fatal("expected error taking played character offstage")
	}
	if !mgr.PresentAt("arona", 100) || mgr.PresentAt("arona", 50) {
		t.Fatal("unexpected PresentAt result")
	}

	// Absence countdown + idempotent close.
	leftCh := make(chan string, 1)
	abs := NewAbsence(func(person string) { leftCh <- person }, 20*time.Millisecond)
	defer abs.Close()
	if !abs.IsGone("user:alice") {
		t.Fatal("expected gone before Here")
	}
	close1 := abs.Here("user:alice")
	close2 := abs.Here("user:alice")
	close1()
	close1() // idempotent
	if abs.IsGone("user:alice") {
		t.Fatal("expected still here with second page open")
	}
	close2()
	select {
	case who := <-leftCh:
		if who != "user:alice" {
			t.Fatalf("expected user:alice left, got %s", who)
		}
	case <-time.After(time.Second):
		t.Fatal("expected Absence callback after close")
	}

	// HandBack: idle wake when nothing said or moved; lookBack with formatted lines when said.
	woke := false
	HandBack(HandBackDeps{
		IdleWake: func(id string) { woke = id == "arona" },
	}, "arona", 1000)
	if !woke {
		t.Fatal("expected IdleWake when quiet and unmoved")
	}
	var gotLines string
	HandBack(HandBackDeps{
		MessageLog: func(afterMS int64, limit int, actors []string) []PlayedMessage {
			return []PlayedMessage{{
				Sender:    "arona",
				ByPlayer:  true,
				Timestamp: 2000,
				Audience:  []string{"arona", "kazusa"},
				Text:      "hey there",
			}}
		},
		NameOf:   func(id string) string { return "Kazusa" },
		LookBack: func(id, lines string) { gotLines = lines },
	}, "arona", 1000)
	if !strings.Contains(gotLines, "Kazusa `kazusa`: hey there") {
		t.Fatalf("unexpected handback lines: %q", gotLines)
	}
}
