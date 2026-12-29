package memory

import (
	"io/fs"
	"os"
	"path/filepath"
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
			if !strings.Contains(text, alwaysKnownValue) {
				return nil
			}
			id, ok := parseAlwaysKnownFrontmatter(text)
			if !ok {
				return nil
			}
			if id == "" {
				id = strings.TrimSuffix(d.Name(), ".md")
			}
			if id != "" {
				ids[id] = true
			}
			return nil
		})
		return ids
	}

	return func(agentID, other string) bool {
		if agentID == "" || other == "" || agentID == other {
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
	}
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
