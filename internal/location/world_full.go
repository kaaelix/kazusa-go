package location

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
	"gopkg.in/yaml.v3"
)

// WorldFull mirrors `World` in kazusa-ref `location/world.ts`.
type WorldFull struct {
	Map       *FullWorldMap
	Homes     map[string]string
	Files     map[string]string
	Problems  []MapProblem
	Backdrops map[string]bool
	Version   string
}

var (
	reNameInFM = regexp.MustCompile(`(?m)^name:\s*["']?(.+?)["']?\s*$`)
	reMapFile  = regexp.MustCompile(`^(concepts|characters|entities[\\/](places|characters))[\\/]`)
)

// IsMapFile mirrors `isMapFile` in kazusa-ref `location/world.ts`.
func IsMapFile(file string) bool {
	return reMapFile.MatchString(file)
}

func markdownFilesInDir(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out
}

// LoadWorld mirrors `loadWorld` in kazusa-ref `location/world.ts`.
func LoadWorld(wikiDir string, backdrops map[string]bool) (*WorldFull, error) {
	var backdropsKey string
	var backdropsDir string
	var problems []MapProblem
	files := map[string]string{}
	var places []Place
	names := map[string]string{}
	hasher := sha256.New()

	nameIn := func(file, text string) {
		m := reOpeningFM.FindStringSubmatch(text)
		if len(m) < 2 {
			return
		}
		if nm := reNameInFM.FindStringSubmatch(m[1]); len(nm) == 2 {
			names[strings.TrimSuffix(file, ".md")] = nm[1]
		}
	}
	read := func(dir, file string) (string, error) {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			return "", err
		}
		text := string(raw)
		hasher.Write([]byte(dir + "/" + file + "\x00" + text + "\x00"))
		return text, nil
	}

	for _, dir := range wikilayout.PlaceDirs(wikiDir) {
		for _, file := range markdownFilesInDir(dir) {
			text, rErr := read(dir, file)
			if rErr != nil {
				return nil, fmt.Errorf("read place file %s: %w", filepath.Join(dir, file), rErr)
			}
			nameIn(file, text)
			if !wikilayout.HasPlace(text) {
				continue
			}
			p, err := ParsePlace(text)
			if err != nil {
				problems = append(problems, MapProblem{
					Place:   strings.TrimSuffix(file, ".md"),
					Message: fmt.Sprintf("left off the map, its front matter doesn't parse: %v", err),
				})
				continue
			}
			places = append(places, p)
			files[file] = p.ID
		}
	}
	if len(places) == 0 && len(problems) > 0 {
		var lines []string
		for _, pr := range problems {
			lines = append(lines, pr.Place+": "+pr.Message)
		}
		return nil, fmt.Errorf("No place page loads:\n- %s", strings.Join(lines, "\n- "))
	}
	if len(places) == 0 {
		return nil, nil
	}

	backdropsDir = scene.BackdropsBeside(wikiDir)
	lib := scene.ReadBackdrops(backdropsDir)
	backdropsKey = lib.Key
	if backdrops == nil {
		backdrops = make(map[string]bool, len(lib.Sets))
		for name := range lib.Sets {
			backdrops[name] = true
		}
	}
	hasher.Write([]byte(backdropsDir + "\x00" + backdropsKey + "\x00"))
	built := BuildMap(places, backdrops)
	problems = append(problems, built.Problems...)
	homes := map[string]string{}
	castDir := wikilayout.CharactersDir(wikiDir)
	for _, file := range markdownFilesInDir(castDir) {
		text, rErr := read(castDir, file)
		if rErr != nil {
			return nil, fmt.Errorf("read character file %s: %w", filepath.Join(castDir, file), rErr)
		}
		nameIn(file, text)
		m := reOpeningFM.FindStringSubmatch(text)
		if len(m) < 2 {
			continue
		}
		var fm struct {
			CharacterID *string `yaml:"character_id"`
			Home        *string `yaml:"home"`
		}
		if err := yaml.Unmarshal([]byte(m[1]), &fm); err != nil || fm.Home == nil {
			continue
		}
		id := strings.TrimSuffix(file, ".md")
		if fm.CharacterID != nil {
			id = *fm.CharacterID
		}
		if _, ok := built.Places[*fm.Home]; !ok {
			problems = append(problems, MapProblem{
				Message: fmt.Sprintf("%s's home %s isn't on the map, so they have none for now", id, *fm.Home),
			})
			continue
		}
		homes[id] = *fm.Home
	}
	for id, p := range built.Places {
		names[id] = p.Name
	}
	built.Names = names

	return &WorldFull{
		Map:       built,
		Homes:     homes,
		Files:     files,
		Problems:  problems,
		Backdrops: backdrops,
		Version:   hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

// RenamesBetween detects place ids renamed between two world snapshots.
func RenamesBetween(before, after *WorldFull, pending map[string]string) map[string]string {
	renames := map[string]string{}
	if before == nil || after == nil || before.Map == nil || after.Map == nil {
		return renames
	}
	gone := func(id string) bool { _, ok := after.Map.Places[id]; return !ok }
	added := func(id string) bool {
		_, inAfter := after.Map.Places[id]
		_, inBefore := before.Map.Places[id]
		return inAfter && !inBefore
	}
	for from, to := range pending {
		if gone(from) && !gone(to) {
			renames[from] = to
		}
	}
	for file, from := range before.Files {
		if to, ok := after.Files[file]; ok && to != from && gone(from) && added(to) {
			renames[from] = to
		}
	}
	return renames
}

// LintFinding mirrors the finding shape returned by `lintMap` in `location/world.ts`.
type LintFinding struct {
	Level   string `json:"level"`
	Page    string `json:"page"`
	Message string `json:"message"`
}

// LintMap mirrors `lintMap` in kazusa-ref `location/world.ts`.
func LintMap(wikiDir string) []LintFinding {
	w, err := LoadWorld(wikiDir, nil)
	if err != nil {
		return []LintFinding{{Level: "error", Page: "world/map", Message: err.Error()}}
	}
	if w == nil {
		return []LintFinding{}
	}
	out := make([]LintFinding, len(w.Problems))
	for i, p := range w.Problems {
		page := "world/map"
		if p.Place != "" {
			page = "world/" + p.Place
		}
		out[i] = LintFinding{Level: "error", Page: page, Message: p.Message}
	}
	return out
}

// WorldChange mirrors `WorldChange` in kazusa-ref `location/world.ts`.
type WorldChange struct {
	Before  *WorldFull
	After   *WorldFull
	Renames map[string]string
}

// WorldHandlers receives warnings and reload notifications from `SharedWorld`.
type WorldHandlers struct {
	Warn     func(message string)
	OnChange func(change WorldChange)
}

// SharedWorld mirrors `sharedWorld` in kazusa-ref `location/world.ts`.
type SharedWorld struct {
	mu          sync.Mutex
	reloadMu    sync.Mutex
	wg          sync.WaitGroup
	wikiDir     string
	world       *WorldFull
	handlers    WorldHandlers
	pending     map[string]string
	logged      string
	lastErr     string
	lastStatFP  string
	initialized bool
	stopCh      chan struct{}
	closed      bool
}

// worldStatFingerprint computes a fast metadata-only (mtime + size) fingerprint of
// place pages, character pages, and backdrop sets so background polling skips full
// file reads, YAML parsing, and graph rebuilds when nothing on disk changed.
func worldStatFingerprint(wikiDir string) string {
	h := sha256.New()
	writeDirMDs := func(dir string) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		fmt.Fprintf(h, "d:%s\n", dir)
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			if info, err := e.Info(); err == nil {
				fmt.Fprintf(h, "f:%s:%d:%d\n", e.Name(), info.ModTime().UnixNano(), info.Size())
			}
		}
	}
	for _, dir := range wikilayout.PlaceDirs(wikiDir) {
		writeDirMDs(dir)
	}
	writeDirMDs(wikilayout.CharactersDir(wikiDir))
	bdDir := scene.BackdropsBeside(wikiDir)
	if bdEntries, err := os.ReadDir(bdDir); err == nil {
		sort.Slice(bdEntries, func(i, j int) bool { return bdEntries[i].Name() < bdEntries[j].Name() })
		fmt.Fprintf(h, "b:%s\n", bdDir)
		for _, e := range bdEntries {
			if !e.IsDir() {
				continue
			}
			subDir := filepath.Join(bdDir, e.Name())
			subEntries, serr := os.ReadDir(subDir)
			if serr != nil {
				continue
			}
			sort.Slice(subEntries, func(i, j int) bool { return subEntries[i].Name() < subEntries[j].Name() })
			fmt.Fprintf(h, "bs:%s\n", e.Name())
			for _, se := range subEntries {
				if se.IsDir() {
					continue
				}
				if info, ierr := se.Info(); ierr == nil {
					fmt.Fprintf(h, "bf:%s:%d:%d\n", se.Name(), info.ModTime().UnixNano(), info.Size())
				}
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// OpenSharedWorld loads the world immediately and optionally polls for on-disk changes.
func OpenSharedWorld(wikiDir string, handlers WorldHandlers, pollInterval time.Duration) *SharedWorld {
	sw := &SharedWorld{
		wikiDir:  wikiDir,
		handlers: handlers,
		pending:  map[string]string{},
		stopCh:   make(chan struct{}),
	}
	sw.Reload()
	if pollInterval > 0 {
		sw.wg.Add(1)
		go func() {
			defer sw.wg.Done()
			t := time.NewTicker(pollInterval)
			defer t.Stop()
			for {
				select {
				case <-sw.stopCh:
					return
				case <-t.C:
					sw.pollReload()
				}
			}
		}()
	}
	return sw
}

// pollReload checks a lightweight metadata fingerprint before triggering a full LoadWorld.
func (sw *SharedWorld) pollReload() {
	fp := worldStatFingerprint(sw.wikiDir)
	sw.mu.Lock()
	unchanged := sw.initialized && fp == sw.lastStatFP
	sw.mu.Unlock()
	if unchanged {
		return
	}
	sw.reloadWithFP(fp)
}

// Close stops background polling and waits for any in-flight poll to exit.
func (sw *SharedWorld) Close() {
	sw.mu.Lock()
	if !sw.closed {
		sw.closed = true
		close(sw.stopCh)
	}
	sw.mu.Unlock()
	sw.wg.Wait()
}

// Current returns the currently loaded world snapshot.
func (sw *SharedWorld) Current() *WorldFull {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.world
}

// ExpectRename announces a pending rename `from -> to` and returns an undo function.
func (sw *SharedWorld) ExpectRename(from, to string) func() {
	sw.mu.Lock()
	sw.pending[from] = to
	sw.mu.Unlock()
	return func() {
		sw.mu.Lock()
		if sw.pending[from] == to {
			delete(sw.pending, from)
		}
		sw.mu.Unlock()
	}
}

// Reload rereads the wiki directory, keeping the previous map on fatal parse errors.
func (sw *SharedWorld) Reload() {
	sw.reloadWithFP(worldStatFingerprint(sw.wikiDir))
}

func (sw *SharedWorld) reloadWithFP(statFP string) {
	sw.reloadMu.Lock()
	defer sw.reloadMu.Unlock()
	sw.mu.Lock()
	before := sw.world
	handlers := sw.handlers
	sw.mu.Unlock()

	after, err := LoadWorld(sw.wikiDir, nil)
	if err != nil {
		msg := err.Error()
		sw.mu.Lock()
		shouldWarn := msg != sw.lastErr
		sw.lastErr = msg
		sw.lastStatFP = statFP
		sw.initialized = true
		sw.mu.Unlock()
		if shouldWarn && handlers.Warn != nil {
			handlers.Warn(fmt.Sprintf("Location: keeping the current map, the new one doesn't load: %v", err))
		}
		return
	}

	var probLines []string
	if after != nil {
		for _, p := range after.Problems {
			who := p.Place
			if who == "" {
				who = "map"
			}
			probLines = append(probLines, who+": "+p.Message)
		}
	}
	joined := strings.Join(probLines, "\n- ")

	sw.mu.Lock()
	sw.world = after
	sw.lastStatFP = statFP
	sw.initialized = true
	sw.lastErr = ""
	shouldWarn := joined != "" && joined != sw.logged
	sw.logged = joined
	renames := RenamesBetween(before, after, sw.pending)
	for from, to := range renames {
		if sw.pending[from] == to {
			delete(sw.pending, from)
		}
	}
	changed := (before == nil && after != nil) || (before != nil && after == nil) ||
		(before != nil && after != nil && before.Version != after.Version) || len(renames) > 0
	sw.mu.Unlock()

	if shouldWarn && handlers.Warn != nil {
		handlers.Warn("Location: the map works around:\n- " + joined)
	}
	if changed && handlers.OnChange != nil {
		handlers.OnChange(WorldChange{Before: before, After: after, Renames: renames})
	}
}
