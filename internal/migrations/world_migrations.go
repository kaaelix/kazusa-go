package migrations

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/editor"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

// StatMap mirrors the `toward` portion of StatRecord used by migration 0082-play-as.
type StatToward map[string]map[string]any

// LocPos mirrors LocationRecord fields moved by migration 0082-play-as.
type LocPos struct {
	PlaceID string
	Since   int64
}

type PlayAsDeps struct {
	OperatorID      string
	WorldWiki       string
	OwnWikis        func() []string
	IsAgent         func(id string) bool
	Stats           map[string]StatToward
	Locations       map[string]LocPos
	Familiarity     map[string]memory.FamiliarityRecord
	SaveStats       func(agentID string, toward StatToward) error
	SaveLocation    func(agentID string, pos LocPos) error
	SaveFamiliarity func(agentID string, rec memory.FamiliarityRecord) error
	OldChats        func() int
	Playing         func() string
	Play            func(id string) error
}

// CharacterOf finds the character page corresponding to `operator` (user:<x>),
// matching kazusa-ref `migrations/0082-play-as.ts`.
func CharacterOf(worldWiki, operator string) string {
	named := strings.TrimPrefix(operator, "user:")
	if _, err := os.Stat(filepath.Join(worldWiki, "characters", named+".md")); err == nil {
		return named
	}
	dir := filepath.Join(worldWiki, "characters")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	claimRe := regexp.MustCompile(`(?m)^character_id:\s*["']?` + regexp.QuoteMeta(operator) + `["']?\s*$`)
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err == nil && claimRe.Match(b) {
			return strings.TrimSuffix(e.Name(), ".md")
		}
	}
	return ""
}

func mergeUses(a, b memory.Uses) memory.Uses {
	later, earlier := a, b
	if b.Since > a.Since {
		later, earlier = b, a
	}
	recent := append(append([]int64(nil), earlier.Recent...), later.Recent...)
	sort.Slice(recent, func(i, j int) bool { return recent[i] < recent[j] })
	first := a.First
	if b.First < first {
		first = b.First
	}
	return memory.Uses{
		Recent: recent,
		Count:  a.Count + b.Count,
		First:  first,
		Since:  later.Since,
	}
}

func rewriteWikis(roots []string, oldID, newID string) int {
	esc := regexp.QuoteMeta(oldID)
	peerRe := regexp.MustCompile(`(?m)^peer_id:\s*["']?` + esc + `["']?\s*\r?\n`)
	claimRe := regexp.MustCompile(`(?m)^character_id:\s*["']?` + esc + `["']?\s*\r?\n`)
	linkRe := regexp.MustCompile(`\[\[` + esc + `(\]\]|\|)`)
	changed := 0
	for _, root := range roots {
		_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			orig := string(b)
			next := peerRe.ReplaceAllString(orig, "")
			next = claimRe.ReplaceAllString(next, "")
			next = linkRe.ReplaceAllString(next, "[["+newID+"$1")
			if next != orig {
				if err := editor.WriteWhole(p, []byte(next)); err == nil {
					changed++
				}
			}
			return nil
		})
	}
	return changed
}

// PlayAsMigration mirrors `playAsMigration` in kazusa-ref `migrations/0082-play-as.ts`.
func PlayAsMigration(deps PlayAsDeps) Migration {
	return Migration{
		ID: "0082-play-as",
		Run: func() (string, error) {
			old := deps.OperatorID
			id := CharacterOf(deps.WorldWiki, old)
			if id == "" {
				return "", nil
			}
			var done []string

			held := 0
			for agentID, toward := range deps.Stats {
				oldMap, ok := toward[old]
				if !ok {
					continue
				}
				merged := make(map[string]any, len(oldMap))
				for k, v := range oldMap {
					merged[k] = v
				}
				for k, v := range toward[id] {
					merged[k] = v
				}
				delete(toward, old)
				toward[id] = merged
				if deps.SaveStats != nil {
					if err := deps.SaveStats(agentID, toward); err != nil {
						return "", err
					}
				}
				held++
			}
			if held > 0 {
				done = append(done, fmt.Sprintf("states %d hold toward them", held))
			}

			where, hadWhere := deps.Locations[old]
			if hadWhere {
				if _, exists := deps.Locations[id]; !exists {
					deps.Locations[id] = where
					if deps.SaveLocation != nil {
						if err := deps.SaveLocation(id, where); err != nil {
							return "", err
						}
					}
					done = append(done, "where they were")
				}
			}

			familiar := 0
			for agentID, rec := range deps.Familiarity {
				uses, ok := rec[old]
				if !ok {
					continue
				}
				delete(rec, old)
				if existing, has := rec[id]; has {
					rec[id] = mergeUses(existing, uses)
				} else {
					rec[id] = uses
				}
				if deps.SaveFamiliarity != nil {
					if err := deps.SaveFamiliarity(agentID, rec); err != nil {
						return "", err
					}
				}
				familiar++
			}
			if familiar > 0 {
				done = append(done, fmt.Sprintf("%d who know them", familiar))
			}

			oldChats := 0
			if deps.OldChats != nil {
				oldChats = deps.OldChats()
			}
			played := hadWhere || oldChats > 0
			if played && deps.IsAgent != nil && deps.IsAgent(id) && (deps.Playing == nil || deps.Playing() == "") && deps.Play != nil {
				if err := deps.Play(id); err != nil {
					return "", err
				}
				done = append(done, "the person plays "+id)
			}

			roots := []string{deps.WorldWiki}
			if deps.OwnWikis != nil {
				roots = append(roots, deps.OwnWikis()...)
			}
			if pages := rewriteWikis(roots, old, id); pages > 0 {
				done = append(done, fmt.Sprintf("%d wiki pages", pages))
			}
			if len(done) == 0 {
				return "", nil
			}
			return fmt.Sprintf("%s is %s: %s", old, id, strings.Join(done, ", ")), nil
		},
	}
}

// OldConsoleFiles lists workspace files removed once ARONA lives in the world (`0151-arona-in-world.ts`).
var OldConsoleFiles = []string{"IDENTITY.md", "SOUL.md", "USER.md", ".agents"}

type AronaInWorldDeps struct {
	Face        func() string
	WorkspaceOf func(id string) string
	HasPage     func(id string) bool
	KeepModel   func(id string) (bool, error)
}

// AronaInWorldMigration mirrors `aronaInWorldMigration` in kazusa-ref `migrations/0151-arona-in-world.ts`.
func AronaInWorldMigration(deps AronaInWorldDeps) Migration {
	return Migration{
		ID: "0151-arona-in-world",
		Run: func() (string, error) {
			if deps.Face == nil {
				return "", nil
			}
			id := deps.Face()
			if id == "" {
				return "", nil
			}
			kept := false
			if deps.KeepModel != nil {
				var err error
				if kept, err = deps.KeepModel(id); err != nil {
					return "", err
				}
			}
			var gone []string
			if deps.HasPage != nil && deps.HasPage(id) && deps.WorkspaceOf != nil {
				ws := deps.WorkspaceOf(id)
				for _, name := range OldConsoleFiles {
					p := filepath.Join(ws, name)
					if _, err := os.Stat(p); err == nil {
						if err := os.RemoveAll(p); err != nil {
							return "", err
						}
						gone = append(gone, name)
					}
				}
			}
			var did []string
			if len(gone) > 0 {
				did = append(did, "their "+strings.Join(gone, ", ")+" went")
			}
			if kept {
				did = append(did, "the console keeps their model")
			}
			if len(did) == 0 {
				return "", nil
			}
			return fmt.Sprintf("%s lives in the world: %s", id, strings.Join(did, "; ")), nil
		},
	}
}
