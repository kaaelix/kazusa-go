package skills

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// SkillRoot mirrors `SkillRoot` in kazusa-ref `skills/watch.ts:4-8`:
// a directory to watch and a regex matching relative skill paths beneath it.
type SkillRoot struct {
	Dir    string
	Skills *regexp.Regexp
}

// SkillsFolder mirrors `skillsFolder` in kazusa-ref `skills/watch.ts:14-20`:
// watches the parent directory so the skills folder itself may be created or removed at runtime.
func SkillsFolder(dir string) SkillRoot {
	clean := filepath.Clean(dir)
	name := regexp.QuoteMeta(filepath.Base(clean))
	return SkillRoot{
		Dir:    filepath.Dir(clean),
		Skills: regexp.MustCompile(`^` + name + `(?:[\\/]|$)`),
	}
}

const DefaultSettleMS = 300 * time.Millisecond

type watchCell struct {
	key      string
	stopCh   chan struct{}
	doneCh   chan struct{}
	mu       sync.Mutex
	onChange func()
}

var (
	watchMu   sync.Mutex
	activeWch *watchCell
)

func snapshotRoots(roots []SkillRoot, warn func(string)) map[string]string {
	snap := make(map[string]string)
	charPat := CharacterSkillsRe.String()
	for _, r := range roots {
		if r.Dir == "" {
			continue
		}
		if fi, err := os.Stat(r.Dir); err != nil {
			if warn != nil && !os.IsNotExist(err) {
				warn(fmt.Sprintf("skills watch stat %s: %v", r.Dir, err))
			}
			continue
		} else if !fi.IsDir() {
			continue
		}
		isCharRoot := r.Skills != nil && r.Skills.String() == charPat
		if err := filepath.WalkDir(r.Dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if warn != nil {
					warn(fmt.Sprintf("skills watch walk %s: %v", p, err))
				}
				return nil
			}
			if p == r.Dir {
				return nil
			}
			rel, rerr := filepath.Rel(r.Dir, p)
			if rerr != nil {
				return nil
			}
			slash := filepath.ToSlash(rel)
			if d.IsDir() {
				// Skip hidden non-.agents dirs and irrelevant workspace subtrees (wiki, portraits, stickers, voice).
				base := d.Name()
				if strings.HasPrefix(base, ".") && base != ".agents" {
					return filepath.SkipDir
				}
				// Allow descending into character workspace root (depth 1) or `.agents` (depth 2) or matching skill dirs.
				depth := strings.Count(slash, "/")
				if r.Skills != nil && !r.Skills.MatchString(slash) {
					if isCharRoot && (depth == 0 || (depth == 1 && base == ".agents")) {
						return nil
					}
					return filepath.SkipDir
				}
				return nil
			}
			if r.Skills != nil && !r.Skills.MatchString(slash) {
				return nil
			}
			if info, ierr := d.Info(); ierr == nil {
				snap[r.Dir+"\x00"+slash] = fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
			} else if warn != nil {
				warn(fmt.Sprintf("skills watch info %s: %v", p, ierr))
			}
			return nil
		}); err != nil && warn != nil {
			warn(fmt.Sprintf("skills watch walkdir %s: %v", r.Dir, err))
		}
	}
	return snap
}

func snapshotsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// WatchSkills mirrors `watchSkills` in kazusa-ref `skills/watch.ts:48-84`:
// watches the given SkillRoots, coalesces bursts of edits with `settle` debounce (default 300ms),
// and invokes `onChange` without exhausting Linux inotify limits on large casts.
func WatchSkills(roots []SkillRoot, onChange func(), warn func(string), settle time.Duration) {
	if settle <= 0 {
		settle = DefaultSettleMS
	}
	seen := make(map[string]SkillRoot, len(roots))
	var keyParts []string
	for _, r := range roots {
		if r.Dir == "" {
			continue
		}
		pat := ""
		if r.Skills != nil {
			pat = r.Skills.String()
		}
		k := r.Dir + "\x00" + pat
		if _, ok := seen[k]; !ok {
			seen[k] = r
			keyParts = append(keyParts, k)
		}
	}
	sort.Strings(keyParts)
	key := strings.Join(keyParts, "\n")

	watchMu.Lock()
	if activeWch != nil && activeWch.key == key {
		activeWch.mu.Lock()
		activeWch.onChange = onChange
		activeWch.mu.Unlock()
		watchMu.Unlock()
		return
	}
	old := activeWch
	activeWch = nil
	watchMu.Unlock()
	if old != nil {
		close(old.stopCh)
		<-old.doneCh
	}

	deduped := make([]SkillRoot, 0, len(keyParts))
	for _, k := range keyParts {
		deduped = append(deduped, seen[k])
	}
	cell := &watchCell{
		key:      key,
		stopCh:   make(chan struct{}),
		doneCh:   make(chan struct{}),
		onChange: onChange,
	}
	watchMu.Lock()
	activeWch = cell
	watchMu.Unlock()

	pollInterval := 500 * time.Millisecond
	if settle < pollInterval {
		pollInterval = settle
		if pollInterval < 50*time.Millisecond {
			pollInterval = 50 * time.Millisecond
		}
	}

	go func() {
		defer close(cell.doneCh)
		prev := snapshotRoots(deduped, warn)
		var settleTimer *time.Timer
		var settleC <-chan time.Time
		ticker := time.NewTicker(pollInterval)
		defer ticker.Stop()
		defer func() {
			if settleTimer != nil {
				settleTimer.Stop()
			}
		}()
		for {
			select {
			case <-cell.stopCh:
				return
			case <-ticker.C:
				cur := snapshotRoots(deduped, warn)
				if !snapshotsEqual(prev, cur) {
					prev = cur
					if settleTimer == nil {
						settleTimer = time.NewTimer(settle)
					} else {
						if !settleTimer.Stop() {
							select {
							case <-settleTimer.C:
							default:
							}
						}
						settleTimer.Reset(settle)
					}
					settleC = settleTimer.C
				}
			case <-settleC:
				settleC = nil
				cell.mu.Lock()
				cb := cell.onChange
				cell.mu.Unlock()
				if cb != nil {
					cb()
				}
			}
		}
	}()
}

// StopWatchingSkills mirrors `stopWatchingSkills` in kazusa-ref `skills/watch.ts:87-94`.
func StopWatchingSkills() {
	watchMu.Lock()
	old := activeWch
	activeWch = nil
	watchMu.Unlock()
	if old != nil {
		close(old.stopCh)
		<-old.doneCh
	}
}
