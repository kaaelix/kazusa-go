package core_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/core"
)

func TestTurnTrackerAndPictures(t *testing.T) {
	tt := core.NewTurnTracker()
	tt.BeginTurn("kazusa")
	if !tt.ChooseActivity("kazusa", "c1") || !tt.ChooseActivity("kazusa", "c1") || tt.ChooseActivity("kazusa", "c2") {
		t.Fatal("unexpected ChooseActivity semantics")
	}
	tt.RejectActivityChoice("kazusa", "c1")
	if !tt.ChooseActivity("kazusa", "c2") {
		t.Fatal("expected c2 allowed after reject")
	}
	if tt.MeansToLeave("kazusa", "grp1") || !tt.MeansToLeave("kazusa", "grp1") {
		t.Fatal("expected second leave call to confirm")
	}

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "happy.webp"), []byte("w"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "Bad Name.png"), []byte("p"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "note.txt"), []byte("t"), 0o644)
	pics, ok := core.ReadPictures(dir)
	if !ok || len(pics) != 1 || pics[0].Name != "happy" {
		t.Fatalf("unexpected pictures: %+v ok=%v", pics, ok)
	}
}

func TestConsolePlayerStateDirAndSkillText(t *testing.T) {
	if got := core.ResolveStateDir(func(k string) string { return "" }, "/home/u"); got != "/home/u/.openclaw" {
		t.Fatalf("unexpected state dir: %q", got)
	}
	ids := core.ConsoleIDs{Agent: "arona", Member: "kazusa"}
	if core.BrainFor(ids, "kazusa", "agent:kazusa:chat:direct:user:sensei") != "arona" {
		t.Fatal("expected operator DM routed to console agent")
	}
	if core.BrainFor(ids, "kazusa", "agent:kazusa:chat:direct:yoshimi") != "kazusa" {
		t.Fatal("expected peer DM routed to character")
	}
	if core.SpeaksAs(ids, "arona") != "kazusa" {
		t.Fatal("expected console speaking as member")
	}

	ps := core.Players{
		Operator:    core.Operator{ID: "user:sensei", Name: "Sensei"},
		Owner:       core.Player{Person: core.Person{ID: "user:sensei", Name: "Sensei"}},
		PlayingByID: func(string) string { return "kazusa" },
	}
	if _, err := ps.Of(core.Viewer{Role: "collaborator", Person: core.Person{ID: "user:sensei"}}); err == nil {
		t.Fatal("expected collaborator claiming owner id rejected")
	}

	root := t.TempDir()
	sk := filepath.Join(root, "kazusa-results")
	_ = os.MkdirAll(sk, 0o755)
	_ = os.WriteFile(filepath.Join(sk, "SKILL.md"), []byte("---\nname: test\n---\n## greet\nHello {name},\nwelcome back!\n"), 0o644)
	st := core.SkillText{CandidateRoots: func() []string { return []string{root} }}
	txt, ok, err := st.Maybe("kazusa-results#greet", map[string]any{"name": "Kazusa"})
	if err != nil || !ok || !strings.Contains(txt, "Hello Kazusa, welcome back!") {
		t.Fatalf("unexpected skill text: %q ok=%v err=%v", txt, ok, err)
	}
}
