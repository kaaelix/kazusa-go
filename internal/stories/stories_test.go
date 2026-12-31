package stories

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
)

type memMarkStore struct {
	m map[string]Mark
}

func (s *memMarkStore) Lookup(k string) (Mark, bool, error) {
	v, ok := s.m[k]
	return v, ok, nil
}
func (s *memMarkStore) Register(k string, v Mark) error {
	s.m[k] = v
	return nil
}
func (s *memMarkStore) Entries() ([]MarkEntry, error) {
	var out []MarkEntry
	for k, v := range s.m {
		out = append(out, MarkEntry{Key: k, Value: v})
	}
	return out, nil
}

func TestStoriesCoreParsingAndMath(t *testing.T) {
	if got := NumbersIn("3-5, 9, 2, 5-6", 7); len(got) != 5 || got[0] != 2 || got[4] != 6 {
		t.Fatalf("NumbersIn = %v", got)
	}
	if got := SameName("The Glowing Puddings!"); got != "glowing pudding" {
		t.Fatalf("SameName = %q", got)
	}
	if !WasNamed("Cherry Cola", "we drank a cherry colas bottle") {
		t.Fatalf("expected WasNamed match")
	}
	if s := StrengthOf(Answers{"body": 0, "stake": 0, "hurt": 0, "rare": 0, "known": 0, "tell": 0}, 0); s != 0 {
		t.Fatalf("min strength = %v", s)
	}
	if s := StrengthOf(Answers{"body": 4, "stake": 4, "hurt": 4, "rare": 4, "known": 4, "tell": 4}, 10); s != 100 {
		t.Fatalf("max strength = %v", s)
	}

	reply := `STORY: new
BLOCKS: 1-2
TITLE: **The Great Library Lock-in**
SHORT: We got locked inside the library after closing.
TOLD:
## Ignored Heading
We stayed past eight looking for the atlas and found the door bolted.
LEARNED: Never ignore the closing bell in the archive.
===
PAGE: new
NAME: "Glow Pudding (new)"
BLOCKS: 2
IS: A neon custard sold behind the station.
ONES:
- Mint Glow: tasted like toothpaste and froze my tongue
NOW: weird snack. Funny once, never again.
===
LATELY: Tired from late shifts, still laughing about the lock-in.
STATES: {"own": {"mood": "amused"}}`

	ans, err := AnswerIn(reply, AnswerCounts{Stories: 1, Pages: 1, Blocks: 3})
	if err != nil {
		t.Fatalf("AnswerIn err: %v", err)
	}
	if len(ans.Stories) != 1 || ans.Stories[0].Title != "The Library Lock-in" {
		t.Fatalf("unexpected story: %+v", ans.Stories)
	}
	if ans.Stories[0].Learned == "" || len(ans.Pages) != 1 || ans.Pages[0].Name != "Glow Pudding" || len(ans.Pages[0].Each) != 1 {
		t.Fatalf("unexpected parsed answer: %+v", ans)
	}
	if _, err := AnswerIn("STORY: new\nBLOCKS: 1\nTITLE: cut off\nTOLD: half", AnswerCounts{Blocks: 1}); !IsUnreadableAnswer(err) {
		t.Fatalf("expected UnreadableAnswer when LATELY missing, got %v", err)
	}

	// Config JSON parsing for "everyone" vs explicit array
	var cfg StoriesConfig
	if err := json.Unmarshal([]byte(`{"characters":"everyone","lookAfterChars":15000}`), &cfg); err != nil || !cfg.Characters.Everyone {
		t.Fatalf("config everyone parse failed: %+v %v", cfg, err)
	}
	if err := json.Unmarshal([]byte(`{"characters":["kazusa"]}`), &cfg); err != nil || cfg.Characters.Everyone || len(cfg.Characters.IDs) != 1 {
		t.Fatalf("config array parse failed: %+v %v", cfg, err)
	}
}

func TestStoriesEndToEndListenAndLookBack(t *testing.T) {
	tmp := t.TempDir()
	worldDir := filepath.Join(tmp, "world")
	wsDir := filepath.Join(tmp, "workspaces", "alice")
	_ = os.MkdirAll(filepath.Join(worldDir, "characters"), 0o755)
	_ = os.MkdirAll(filepath.Join(wsDir, "wiki"), 0o755)
	_ = os.WriteFile(filepath.Join(worldDir, "characters", "alice.md"), []byte("---\nname: Alice\n---\n# Alice\nQuiet archivist.\n"), 0o644)
	_ = os.WriteFile(filepath.Join(worldDir, "characters", "bob.md"), []byte("---\nname: Bob\n---\n# Bob\nLoud baker.\n"), 0o644)

	idx, err := memory.NewMemoryIndex(memory.MemoryIndexOptions{
		WorldDir:     worldDir,
		WorkspaceDir: func(id string) string { return filepath.Join(tmp, "workspaces", id) },
	})
	if err != nil {
		t.Fatalf("NewMemoryIndex: %v", err)
	}
	defer idx.Close()

	store, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: ":memory:"})
	if err != nil {
		t.Fatalf("OpenMessageStore: %v", err)
	}
	defer store.Close()

	t0 := int64(1_763_632_800_000)
	now := t0
	marks := &memMarkStore{m: map[string]Mark{everyoneMarkKey: {Through: 0, At: t0}}}
	heard := NothingHeard()
	life := memory.NewOwnLife(memory.OwnLifeDeps{
		Index:       idx,
		WorkspaceOf: func(id string) string { return filepath.Join(tmp, "workspaces", id) },
		Write: func(_ string, file string, change func(string, bool) string) error {
			return memory.ApplyOperation(file, change)
		},
		Slug: func(s string) string { return strings.ToLower(strings.ReplaceAll(s, " ", "_")) },
		Now:  func() int64 { return now },
	})

	_ = store.Register("m1", messaging.MessageDelivery{
		ID: "m1", Sequence: 1, Sender: "bob", SenderName: "Bob", ChatID: "huddle:h1",
		Audience: []string{"alice", "bob"}, Params: messaging.SendMessageParams{Text: "We got locked in the library!"}, Timestamp: t0,
	}, "", nil)
	_ = store.Register("m2", messaging.MessageDelivery{
		ID: "m2", Sequence: 2, Sender: "alice", SenderName: "Alice", ChatID: "huddle:h1",
		Audience: []string{"alice", "bob"}, Params: messaging.SendMessageParams{Text: "Grab the spare key from the desk, Bob!"}, Timestamp: t0 + 60_000,
	}, "", nil)

	// Advance 25 hours so lines are settled & due.
	now = t0 + 25*3_600_000

	rubricDoc := contextengine.ParseSkillMarkdown(`---
name: story-judgment
metadata:
  rubricVersion: "2"
rubric:
  instructions: "Judge {me} story {story}"
  questions:
    body: { description: "body", levels: ["0","1","2","3","4"] }
    stake: { description: "stake", levels: ["0","1","2","3","4"] }
    hurt: { description: "hurt", levels: ["0","1","2","3","4"] }
    rare: { description: "rare", levels: ["0","1","2","3","4"] }
    known: { description: "known", levels: ["0","1","2","3","4"] }
    tell: { description: "tell", levels: ["0","1","2","3","4"] }
  belongs: "Does {name} belong on {page}?"
---
# Story Judgment`)

	deps := LookDeps{
		ListenDeps: ListenDeps{
			Heard:      heard,
			Marks:      marks,
			Messages:   store,
			Characters: func() map[string]bool { return map[string]bool{"alice": true} },
			NameOf:     func(id string) string { return id },
			NamesOf:    func(id string) []string { return []string{id} },
			PlaceName:  func(id string) string { return id },
			Now:        func() int64 { return now },
		},
		Config: DefaultStoriesConfig(),
		Text:   func(ref string, _ map[string]string, _ string) string { return ref },
		Ask: func(_ context.Context, _ string, _ int) (string, error) {
			return `STORY: new
BLOCKS: 1
TITLE: locked in the library
SHORT: Bob and I got locked in the library and used the spare key.
TOLD: Bob noticed the bolt first and I grabbed the spare key off the desk.
LEARNED: Always check the library door before eight.
===
PAGE: new
NAME: Bob
BLOCKS: 1
NOW: library buddy. Calm under pressure when we got locked in.
===
LATELY: Relieved we got out without calling security.`, nil
		},
		Decide: func(_ context.Context, _ string, _ decisions.Batch, _ string) (map[string]decisions.Answer, error) {
			return map[string]decisions.Answer{
				"body_a":  {Type: "score", Score: 2},
				"stake_a": {Type: "score", Score: 2},
				"hurt_a":  {Type: "score", Score: 1},
				"rare_a":  {Type: "score", Score: 3},
				"known_a": {Type: "score", Score: 1},
				"tell_a":  {Type: "score", Score: 3},
			}, nil
		},
		Rubric: func(_ string) (contextengine.SkillDocument, error) { return rubricDoc, nil },
		Life:   life,
		Looks:  NoLooks(),
	}

	if err := Listen(deps.ListenDeps); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	if dueList := Due(deps); len(dueList) != 1 || dueList[0] != "alice" {
		t.Fatalf("Due = %v", dueList)
	}
	if err := LookBack(context.Background(), deps, "alice"); err != nil {
		t.Fatalf("LookBack: %v", err)
	}
	stories := life.Stories("alice", 10)
	if len(stories) != 1 || stories[0].Title != "locked in the library" {
		t.Fatalf("expected 1 written story, got %+v", stories)
	}
	personal := idx.Personal("alice")
	var storyPage markdown.Page
	for _, p := range personal {
		if p.Kind == "story" {
			storyPage = p
		}
	}
	if storyPage.Strength == nil || *storyPage.Strength <= 0 {
		t.Fatalf("expected positive judged strength on story page: %+v", storyPage)
	}
	if marks.m["alice"].Through != 2 {
		t.Fatalf("expected alice mark through=2, got %+v", marks.m["alice"])
	}
	memRaw, err := os.ReadFile(filepath.Join(wsDir, "MEMORY.md"))
	if err != nil || !strings.Contains(string(memRaw), "Relieved we got out") || !strings.Contains(string(memRaw), "What I learned") {
		t.Fatalf("unexpected MEMORY.md: %s (err=%v)", string(memRaw), err)
	}
}
