package memory

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

func TestWave7WritesAndFormParity(t *testing.T) {
	// Orphaned plan bullets at EOF must be captured and cleaned by WithoutPlansBefore.
	raw := "---\nname: Test\n---\n\n# Test\n\n## Plans recorded for 2026-11-01\n\n- Meet at noon\n- Bring tea\n"
	plans := PlansOn(raw, "2026-11-01")
	if !reflect.DeepEqual(plans, []string{"Meet at noon", "Bring tea"}) {
		t.Fatalf("unexpected plans: %+v", plans)
	}
	if empty := PlansOn(raw, "2026-12-01"); empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}
	stripped := WithoutPlansBefore(raw, "2026-12-01")
	if strings.Contains(stripped, "Meet at noon") || strings.Contains(stripped, "Bring tea") {
		t.Fatalf("expected EOF plan bullets stripped, got:\n%s", stripped)
	}

	// NewPage / StoryText use marshalNoEscape (no \u003c / \u003e / \u0026 escaping).
	pg := NewPage("A < B & C", "2026-12-01")
	if strings.Contains(pg, `\u003c`) || strings.Contains(pg, `\u0026`) {
		t.Fatalf("expected unescaped HTML chars in NewPage, got:\n%s", pg)
	}
	st := StoryText(StoryTold{
		Title: "Tea < & > Talk",
		What:  "We talked about tea.",
		Told:  "We talked about tea.",
		Date:  "2026-12-01",
		Seen:  "2026-12-01",
	}, []Linkable{{ID: "a&b", Names: []string{"A & B"}}})
	if strings.Contains(st, `\u003c`) || strings.Contains(st, `\u0026`) {
		t.Fatalf("expected unescaped HTML chars in StoryText, got:\n%s", st)
	}

	// formFrontOf must handle empty frontmatter without panicking.
	split := SplitPage("---\n---\n\n# Empty\n", PageSpot{ID: "empty", Kind: "concept"})
	if split.Kept == nil || split.Other == nil {
		t.Fatalf("expected non-nil kept/other slices, got %#v", split)
	}

	// ApplyOperation propagates non-ErrNotExist error (e.g. path is a directory).
	dir := t.TempDir()
	badPath := filepath.Join(dir, "isdir.md")
	if err := os.Mkdir(badPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ApplyOperation(badPath, func(current string, exists bool) string { return current }); err == nil {
		t.Fatal("expected ApplyOperation error when target path is a directory")
	}

	// Config rejects NaN values.
	cfg := DefaultMemoryConfig()
	cfg.Familiarity.Decay = math.NaN()
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected Validate error for NaN decay")
	}
}

func TestWave7IndexVectorsAndEmbedParity(t *testing.T) {
	tmp := t.TempDir()
	worldDir := filepath.Join(tmp, "world")
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(worldDir, "concepts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worldDir, "concepts", "cake.md"), []byte(
		"---\nname: Cake\nknown:\n  everyone: knows\n---\n\n# Cake\nSweet sponge cake.\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	mi, err := NewMemoryIndex(MemoryIndexOptions{
		WorldDir:     worldDir,
		Model:        "test-model",
		WorkspaceDir: func(id string) string { return filepath.Join(wsDir, id) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mi.Close()
	mi.World()

	// AddVectors must reject non-finite floats.
	if err := mi.AddVectors([][2]any{{"Sweet sponge cake.", []float32{float32(math.NaN()), 0}}}, "test-model"); err == nil {
		t.Fatal("expected AddVectors error for NaN vector")
	}
	if err := mi.AddVectors([][2]any{{"Sweet sponge cake.", []float32{1, 0}}}, "test-model"); err != nil {
		t.Fatalf("unexpected AddVectors error: %v", err)
	}

	// EmbedQueries skips stopword-only queries.
	called := 0
	emb := &BatchEmbedder{
		Vectors: "test-model",
		Embed: func(_ context.Context, texts []string, _ time.Duration) ([][]float32, error) {
			called += len(texts)
			out := make([][]float32, len(texts))
			for i := range texts {
				out[i] = []float32{1, 0}
			}
			return out, nil
		},
	}
	vecs := EmbedQueries(context.Background(), emb, []string{"the and of", "cake"}, nil)
	if len(vecs) != 2 || len(vecs[0]) != 0 || len(vecs[1]) != 2 || called != 1 {
		t.Fatalf("unexpected EmbedQueries result: called=%d vecs=%+v", called, vecs)
	}

	// EmbedPending must not advance embedded count when backend returns mismatched length.
	store := &fakePendingStore{model: "test-model", pending: []string{"one", "two"}}
	badEmb := &BatchEmbedder{
		Vectors: "test-model",
		Embed: func(_ context.Context, texts []string, _ time.Duration) ([][]float32, error) {
			return [][]float32{{1, 0}}, nil // wrong length
		},
	}
	n, _ := EmbedPending(context.Background(), store, badEmb, []string{"kazusa"})
	if n != 0 || store.added != 0 {
		t.Fatalf("expected 0 embedded on length mismatch, got n=%d added=%d", n, store.added)
	}
}

type fakePendingStore struct {
	model   string
	pending []string
	added   int
}

func (f *fakePendingStore) VectorsModel() string { return f.model }
func (f *fakePendingStore) ChunkGeneration() int { return 1 }
func (f *fakePendingStore) Unembedded(_ []string) []string {
	return f.pending
}
func (f *fakePendingStore) AddVectors(entries [][2]any, _ string) error {
	f.added += len(entries)
	return nil
}

func TestWave7RetrieveAlwaysKnewLintAuditEval(t *testing.T) {
	// AlwaysKnewWithClear uses filename stem ID and clears on callback.
	ws := t.TempDir()
	kDir := filepath.Join(ws, "kazusa", "wiki", "characters")
	if err := os.MkdirAll(kDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kDir, "natsu.md"), []byte("---\nname: Natsu\nlearned: ALWAYS KNOWN\n---\n\n# Natsu\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	knows, clearCache := NewAlwaysKnewWithClear(ws)
	if !knows("kazusa", "natsu") {
		t.Fatal("expected case-insensitive always known match on filename stem ID")
	}
	if err := os.Remove(filepath.Join(kDir, "natsu.md")); err != nil {
		t.Fatal(err)
	}
	if !knows("kazusa", "natsu") {
		t.Fatal("expected cached value before clear")
	}
	clearCache()
	if knows("kazusa", "natsu") {
		t.Fatal("expected cache invalidated after clear")
	}

	// RenderRoster returns empty string when limit <= 0.
	if got := RenderRoster([]markdown.Page{{ID: "a", Kind: "person", Name: "Alice"}}, 0, nil, nil, nil); got != "" {
		t.Fatalf("expected empty roster for limit=0, got %q", got)
	}

	// LintWorld skips empty Ref in known/in and returns non-nil slice.
	wm := NewWorldModel([]markdown.Page{{
		ID:          "place-1",
		Kind:        "place",
		Name:        "Cafe",
		Frontmatter: markdown.Frontmatter{Known: []markdown.GroupRef{{Ref: "", Level: markdown.LevelKnows}}},
	}})
	if findings := LintWorld(wm); findings == nil {
		t.Fatal("expected non-nil LintWorld slice")
	} else {
		for _, f := range findings {
			if strings.Contains(f.Message, `""`) {
				t.Fatalf("unexpected finding for empty Ref: %+v", f)
			}
		}
	}

	// AuditWorld returns non-nil empty slices.
	rep := AuditWorld(NewWorldModel(nil), nil, nil, "")
	if rep.KnowNobody == nil || rep.KnowNoPlaces == nil || rep.SocialGroups == nil || rep.AgentsWithoutCard == nil || rep.KnownByNobody == nil {
		t.Fatalf("expected non-nil AuditWorld slices: %#v", rep)
	}

	// RetrieveFull SigFamiliarity re-ranks retrieved pages without pulling unretrieved ones,
	// and SigGraph runs even when Associations=false.
	tmp := t.TempDir()
	worldDir := filepath.Join(tmp, "world")
	wsDir := filepath.Join(tmp, "ws")
	if err := os.MkdirAll(filepath.Join(worldDir, "characters"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(worldDir, "places"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worldDir, "characters", "alice.md"), []byte(
		"---\nname: Alice\nknown:\n  everyone: knows\n---\n\n# Alice\nHangs out at [[cafe]].\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worldDir, "places", "cafe.md"), []byte(
		"---\nname: Cafe\nknown:\n  everyone: knows\n---\n\n# Cafe\nA warm cafe.\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worldDir, "places", "unmentioned.md"), []byte(
		"---\nname: Unmentioned\nknown:\n  everyone: knows\n---\n\n# Unmentioned\nFar away.\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	mi, err := NewMemoryIndex(MemoryIndexOptions{
		WorldDir:     worldDir,
		WorkspaceDir: func(id string) string { return filepath.Join(wsDir, id) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mi.Close()
	assocFalse := false
	ents := RetrieveFull(mi, FullRetrievalRequest{
		AgentID:      "kazusa",
		Stimulus:     "Have you seen Alice?",
		Associations: &assocFalse,
		Familiarity:  map[string]float64{"unmentioned": 99, "alice": 5},
		Now:          1796140800000,
	})
	foundCafe := false
	for _, e := range ents {
		if e.ID == "unmentioned" {
			t.Fatalf("SigFamiliarity must not pull unretrieved page 'unmentioned': %+v", ents)
		}
		if e.ID == "cafe" {
			foundCafe = true
		}
	}
	if !foundCafe {
		t.Fatalf("expected 1-hop SigGraph to pull 'cafe' even when Associations=false, got %+v", ents)
	}

	// Eval RunCaseFull checks Depth and MaxFull.
	res := RunCaseFull(mi, RetrievalCase{
		Agent:   "kazusa",
		Text:    "Have you seen Alice?",
		Now:     1796140800000,
		Depth:   map[string]Depth{"alice": DepthIntimate},
		MaxFull: intPtr(0),
	})
	if len(res.Failures) < 2 {
		t.Fatalf("expected Depth and MaxFull failures, got %+v", res.Failures)
	}
}

func intPtr(v int) *int { return &v }
