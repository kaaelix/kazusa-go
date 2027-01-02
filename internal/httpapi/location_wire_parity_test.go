package httpapi

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestWave9RemainingGapsParity(t *testing.T) {
	dir := t.TempDir()
	wikiDir := filepath.Join(dir, "shared", "wiki")
	placesDir := filepath.Join(wikiDir, "entities", "places")
	charsDir := filepath.Join(wikiDir, "entities", "characters")
	wsDir := filepath.Join(dir, "workspaces")
	aliceWS := filepath.Join(wsDir, "alice")
	bobWS := filepath.Join(wsDir, "bob")
	_ = os.MkdirAll(placesDir, 0o755)
	_ = os.MkdirAll(charsDir, 0o755)
	_ = os.MkdirAll(filepath.Join(aliceWS, "wiki", "concepts"), 0o755)
	_ = os.MkdirAll(bobWS, 0o755)

	_ = os.WriteFile(filepath.Join(placesDir, "school.md"), []byte("---\nname: School\nplace_id: school\nentry_minutes: 1\nknown: { everyone: knows }\nconnections:\n  - to: cafe\n    ways: [{ by: walk, minutes: 5 }]\n---\n\n# School\n\nMain campus.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(placesDir, "cafe.md"), []byte("---\nname: Cafe\nplace_id: cafe\nentry_minutes: 1\nknown: { everyone: knows }\n---\n\n# Cafe\n\nCozy corner cafe.\n\n## History\n\n- 2026-12-01: The sign was repainted blue.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(placesDir, "library.md"), []byte("---\nname: Library\nplace_id: library\nparent: school\nentry_minutes: 1\nknown: { everyone: knows }\n---\n\n# Library\n\nQuiet stacks.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(charsDir, "alice.md"), []byte("---\nname: Alice\nhome: school\n---\n\n# Alice\n\nQuiet student.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(charsDir, "bob.md"), []byte("---\nname: Bob\nhome: library\n---\n\n# Bob\n\nCheerful.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(aliceWS, "MEMORY.md"), []byte("I promised to stop by Library later.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(aliceWS, "wiki", "concepts", "cafe.md"), []byte("---\nname: Cafe\nplace_id: cafe\nseen: 2026-11-01\n---\n\n# Cafe\n"), 0o644)
	_ = os.WriteFile(filepath.Join(aliceWS, "IDENTITY.md"), []byte("Alice identity.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(aliceWS, "SOUL.md"), []byte("Alice soul.\n"), 0o644)

	st, err := store.Open(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice", Location: "cafe"})
	_ = st.UpsertCharacter(store.Character{ID: "bob", Name: "Bob", Location: "cafe"})

	msgStore, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "m.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer msgStore.Close()
	msgSvc := messaging.NewService(messaging.MessagingDeps{Store: msgStore})

	simMS := int64(1_796_140_800_000) // 2026-12-01
	clk, err := clock.New(clock.Options{
		InitialTime:    simMS,
		HasInitialTime: true,
		StartPaused:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		store:         st,
		world:         sim.NewWorld(st),
		clk:           clk,
		wikiDir:       wikiDir,
		workspacesDir: wsDir,
	}
	srv.AttachMessagingService(msgStore, msgSvc)

	_ = st.SetAgentJSON("alice", "location", location.LocationRecord{PlaceID: "cafe", Since: simMS - 60_000, Noticed: []string{"bob"}})
	_ = st.SetAgentJSON("bob", "location", location.LocationRecord{PlaceID: "cafe", Since: simMS - 60_000})

	// 1. onLocationMoved records departuresSeen for justLeftFor AND does NOT write PlaceStub/familiarity unconditionally.
	_ = os.Remove(filepath.Join(aliceWS, "wiki", "concepts", "school.md"))
	bobMoved := location.LocationRecord{PlaceID: "school", Since: simMS}
	_ = st.SetAgentJSON("bob", "location", bobMoved)
	_ = st.MoveCharacter("bob", "school")
	srv.onLocationMoved("bob", bobMoved, "cafe", simMS)
	if _, err := os.Stat(filepath.Join(bobWS, "wiki", "concepts", "school.md")); err == nil {
		t.Fatalf("expected onLocationMoved NOT to create PlaceStub unconditionally")
	}
	if jl := srv.justLeftFor("alice"); len(jl) != 1 || jl[0].ID != "bob" || jl[0].Toward != "School" {
		t.Fatalf("expected justLeftFor alice to contain bob toward School, got %+v", jl)
	}
	// After 11 minutes, bob expires from justLeftFor.
	if _, err := clk.Advance(11); err != nil {
		t.Fatal(err)
	}
	if jl := srv.justLeftFor("alice"); len(jl) != 0 {
		t.Fatalf("expected justLeftFor expired after 11m, got %+v", jl)
	}
	simNow := clk.Time()

	// 2. whereaboutsForWithLimit scans MEMORY.md and appends unseen place history ("Since you were last here:").
	wb := srv.whereaboutsForWithLimit("alice", "cafe", simNow, 16, "", nil)
	if !strings.Contains(wb, "Since you were last here: The sign was repainted blue.") {
		t.Fatalf("expected unseen history appended in whereabouts, got:\n%s", wb)
	}
	if !strings.Contains(wb, "Library `library`") {
		t.Fatalf("expected MEMORY.md place match in whereabouts, got:\n%s", wb)
	}

	// 3. placeMeant resolves direct place name and falls back cleanly on unmatched name.
	fm := srv.ensureFullMap()
	if got, err := srv.placeMeant(fm, "alice", "School", simMS, false); err != nil || got != "School" {
		t.Fatalf("expected direct place match, got %q err=%v", got, err)
	}

	// 4. readLocationPersonEvidence populates home, identity, soul, whereNow, and passingThrough.
	mi := srv.ensureFullMemoryIndex()
	ev := srv.readLocationPersonEvidence(mi.World(), fm, "alice", simMS, true)
	if ev["home"] != "School `school`" || ev["identity"] != "Alice identity." || ev["soul"] != "Alice soul." || ev["passingThrough"] != true {
		t.Fatalf("unexpected person evidence: %+v", ev)
	}

	// 5. LoadRubric reads metadata.rubricVersion, likelihood, and questions.notice from location-judgment/SKILL.md.
	skillDir := filepath.Join(dir, "shared", "skills", "location-judgment")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: location-judgment\nmetadata:\n  rubricVersion: \"4\"\nrubric:\n  instructions: Judge notice.\n  likelihood:\n    certain: Always seen.\n  questions:\n    notice:\n      description: Do they spot them?\n---\n"), 0o644)
	srv.cfg.DataDir = dir
	rub, ok := srv.skillTextLoader("alice").LoadRubric("location-judgment")
	if !ok || rub.Version != "4" || rub.Likelihood["certain"] != "Always seen." || rub.Questions["notice"] != "Do they spot them?" {
		t.Fatalf("unexpected LoadRubric result: ok=%v %+v", ok, rub)
	}

	// 6. relocateCharactersForWorldChange relocates both stored and home-only characters when a place is removed.
	beforeWorld, err := location.LoadWorld(wikiDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.DeleteAgentState("bob", "location")
	_ = os.Remove(filepath.Join(placesDir, "library.md"))
	afterWorld, err := location.LoadWorld(wikiDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	relocated := srv.relocateCharactersForWorldChange(location.WorldChange{
		Before: beforeWorld,
		After:  afterWorld,
	})
	if len(relocated) != 1 || relocated[0]["id"] != "bob" || relocated[0]["from"] != "library" || relocated[0]["to"] != "school" {
		t.Fatalf("expected bob relocated from library to parent school, got %+v", relocated)
	}
}
