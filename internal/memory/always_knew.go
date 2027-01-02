package memory

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	alwaysKnownValue = "always known"
	alwaysKnownTTL   = 60 * time.Second
)

type alwaysKnownCache struct {
	ids   map[string]bool
	until time.Time
}

// NewAlwaysKnew returns a knownFromStart predicate matching kazusa-ref
// `memory/register.ts` (`alwaysKnew`): true when `agentID`'s personal wiki
// contains a page for `other` with frontmatter `learned: always known`.
func NewAlwaysKnew(workspacesDir string) func(agentID, other string) bool {
	fn, _ := NewAlwaysKnewWithClear(workspacesDir)
	return fn
}

// NewAlwaysKnewWithClear returns both the predicate and a cache invalidation func.
func NewAlwaysKnewWithClear(workspacesDir string) (func(agentID, other string) bool, func()) {
	var mu sync.Mutex
	cache := make(map[string]alwaysKnownCache)

	load := func(agentID string) map[string]bool {
		ids := make(map[string]bool)
		if workspacesDir == "" || agentID == "" || strings.Contains(agentID, "/") || strings.Contains(agentID, "..") {
			return ids
		}
		wikiRoot := filepath.Join(workspacesDir, agentID, "wiki")
		_ = filepath.WalkDir(wikiRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
				return nil
			}
			raw, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			text := string(raw)
			if !strings.Contains(strings.ToLower(text), alwaysKnownValue) {
				return nil
			}
			if _, ok := parseAlwaysKnownFrontmatter(text); !ok {
				return nil
			}
			// Match page.ts:359: page.id is derived solely from filename stem.
			id := strings.TrimSuffix(d.Name(), ".md")
			if id != "" {
				ids[id] = true
			}
			return nil
		})
		return ids
	}

	clearFn := func() {
		mu.Lock()
		cache = make(map[string]alwaysKnownCache)
		mu.Unlock()
	}

	return func(agentID, other string) bool {
		if agentID == "" || other == "" {
			return false
		}
		now := time.Now()
		mu.Lock()
		ent, ok := cache[agentID]
		if !ok || now.After(ent.until) {
			mu.Unlock()
			ids := load(agentID)
			mu.Lock()
			cache[agentID] = alwaysKnownCache{ids: ids, until: now.Add(alwaysKnownTTL)}
			ent = cache[agentID]
		}
		res := ent.ids[other]
		mu.Unlock()
		return res
	}, clearFn
}

func parseAlwaysKnownFrontmatter(raw string) (string, bool) {
	if !strings.HasPrefix(raw, "---") {
		return "", false
	}
	end := strings.Index(raw[3:], "\n---")
	if end < 0 {
		return "", false
	}
	fm := raw[3 : 3+end]
	var id string
	learnedOK := false
	for _, line := range strings.Split(fm, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		if strings.EqualFold(key, "id") {
			id = val
		} else if strings.EqualFold(key, "learned") && strings.EqualFold(val, alwaysKnownValue) {
			learnedOK = true
		}
	}
	return id, learnedOK
}

// friendPageState holds what one character's wiki says about another:
// "true" / "false" (explicit `friends:`), "known" (`learned: always known`), or "".
type friendPagesCache struct {
	states map[string]string
	until  time.Time
}

// NewStartingFriends mirrors `startingFriends` in kazusa-ref `memory/register.ts:1055-1080` (#294).
func NewStartingFriends(workspacesDir string) (are func(a, b string) bool, set func(a, b string, friends bool) error, clear func()) {
	var mu sync.Mutex
	cache := make(map[string]friendPagesCache)

	load := func(agentID string) map[string]string {
		states := make(map[string]string)
		if workspacesDir == "" || agentID == "" || strings.Contains(agentID, "/") || strings.Contains(agentID, "..") {
			return states
		}
		wikiRoot := filepath.Join(workspacesDir, agentID, "wiki")
		_ = filepath.WalkDir(wikiRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
				return nil
			}
			raw, rerr := os.ReadFile(path)
			if rerr != nil {
				return nil
			}
			state := parseFriendPageState(string(raw))
			if state == "" {
				return nil
			}
			id := strings.TrimSuffix(d.Name(), ".md")
			if id != "" {
				states[id] = state
			}
			return nil
		})
		return states
	}

	stateOf := func(agentID, other string) string {
		if agentID == "" || other == "" {
			return ""
		}
		now := time.Now()
		mu.Lock()
		ent, ok := cache[agentID]
		if !ok || now.After(ent.until) {
			mu.Unlock()
			states := load(agentID)
			mu.Lock()
			cache[agentID] = friendPagesCache{states: states, until: now.Add(alwaysKnownTTL)}
			ent = cache[agentID]
		}
		res := ent.states[other]
		mu.Unlock()
		return res
	}

	clear = func() {
		mu.Lock()
		cache = make(map[string]friendPagesCache)
		mu.Unlock()
	}

	are = func(a, b string) bool {
		sa, sb := stateOf(a, b), stateOf(b, a)
		if sa == "false" || sb == "false" {
			return false
		}
		return sa == "true" || sb == "true" || (sa == "known" && sb == "known")
	}

	set = func(a, b string, friends bool) error {
		var files []string
		for _, pair := range [][2]string{{a, b}, {b, a}} {
			agentID, other := pair[0], pair[1]
			if workspacesDir == "" || agentID == "" || other == "" || strings.ContainsAny(agentID, "/\\") || strings.Contains(agentID, "..") || strings.ContainsAny(other, "/\\") || strings.Contains(other, "..") {
				continue
			}
			ws := filepath.Join(workspacesDir, agentID)
			for _, sub := range []string{ws, filepath.Join(ws, "start")} {
				wikiRoot := filepath.Join(sub, "wiki")
				for _, rel := range []string{
					filepath.Join("entities", other+".md"),
					filepath.Join("people", other+".md"),
				} {
					p := filepath.Join(wikiRoot, rel)
					if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
						files = append(files, p)
						break
					}
				}
			}
		}
		if len(files) == 0 {
			return errors.New("They don't know each other.")
		}
		val := strconv.FormatBool(friends)
		for _, file := range files {
			raw, err := os.ReadFile(file)
			if err != nil {
				return err
			}
			next := WithField(string(raw), "friends", val)
			tmp := file + ".tmp"
			if err := os.WriteFile(tmp, []byte(next), 0o644); err != nil {
				return err
			}
			if err := os.Rename(tmp, file); err != nil {
				_ = os.Remove(tmp)
				return err
			}
		}
		clear()
		return nil
	}

	return are, set, clear
}

func parseFriendPageState(raw string) string {
	if !strings.HasPrefix(raw, "---") {
		return ""
	}
	end := strings.Index(raw[3:], "\n---")
	if end < 0 {
		return ""
	}
	fm := raw[3 : 3+end]
	learnedOK := false
	for _, line := range strings.Split(fm, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.Trim(strings.TrimSpace(v), `"'`)
		if strings.EqualFold(key, "friends") {
			if strings.EqualFold(val, "true") {
				return "true"
			}
			if strings.EqualFold(val, "false") {
				return "false"
			}
		} else if strings.EqualFold(key, "learned") && strings.EqualFold(val, alwaysKnownValue) {
			learnedOK = true
		}
	}
	if learnedOK {
		return "known"
	}
	return ""
}
