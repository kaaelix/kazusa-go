package recorder

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// OwnCall mirrors `OwnCall` in kazusa-ref `recorder/calls.ts`.
type OwnCall struct {
	Kind     string         `json:"kind"` // "decision" | "embed"
	AgentID  string         `json:"agentId,omitempty"`
	Provider string         `json:"provider,omitempty"`
	Model    string         `json:"model"`
	Extra    map[string]any `json:"extra,omitempty"`
}

var (
	sinkMu    sync.RWMutex
	callSink  func(OwnCall)
	writeSink func(file, text string)
)

func SetCallSink(fn func(OwnCall))          { sinkMu.Lock(); callSink = fn; sinkMu.Unlock() }
func SetWriteSink(fn func(file, text string)) { sinkMu.Lock(); writeSink = fn; sinkMu.Unlock() }

func NoteCall(call OwnCall) {
	sinkMu.RLock()
	fn := callSink
	sinkMu.RUnlock()
	if fn == nil {
		return
	}
	defer func() { _ = recover() }()
	fn(call)
}

func NoteWrite(file, text string) {
	sinkMu.RLock()
	fn := writeSink
	sinkMu.RUnlock()
	if fn == nil {
		return
	}
	defer func() { _ = recover() }()
	fn(file, text)
}

// MemoryRoot mirrors `MemoryRoot` in kazusa-ref `recorder/recorder.ts`.
type MemoryRoot struct {
	Dir   string
	Label string
	Keep  func(relative string) bool
}

// CharacterMemory mirrors `characterMemory` in `recorder/recorder.ts`.
func CharacterMemory(relative string) bool {
	parts := strings.FieldsFunc(relative, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) < 2 || strings.HasPrefix(parts[0], ".") {
		return false
	}
	return (len(parts) == 2 && parts[1] == "MEMORY.md") ||
		(parts[1] == "wiki" && strings.HasSuffix(relative, ".md"))
}

// Markdown mirrors `markdown` in `recorder/recorder.ts`.
func Markdown(relative string) bool {
	if !strings.HasSuffix(relative, ".md") {
		return false
	}
	for _, p := range strings.FieldsFunc(relative, func(r rune) bool { return r == '/' || r == '\\' }) {
		if strings.HasPrefix(p, ".") {
			return false
		}
	}
	return true
}

func sha256Text(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (r *Recorder) ensureMemoryState() {
	if r.memorySeen == nil {
		r.memorySeen = make(map[string]string)
	}
	if r.blobsSeen == nil {
		r.blobsSeen = make(map[string]bool)
	}
}

func (r *Recorder) writeBlobOnce(rel, text string) bool {
	target := filepath.Join(r.dir, rel)
	if _, err := os.Stat(target); err == nil {
		return true
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return false
	}
	tmp := fmt.Sprintf("%s.%d.tmp", target, os.Getpid())
	if err := writeGzipFile(tmp, []byte(text)); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return false
	}
	return true
}

func (r *Recorder) keepTextLocked(name, text string, exists bool, simTime int64) {
	r.ensureMemoryState()
	prevHash, hadPrev := r.memorySeen[name]
	if !exists {
		if !hadPrev {
			return
		}
		delete(r.memorySeen, name)
		line, _ := json.Marshal(map[string]any{
			"wallTime": time.Now().UnixMilli(),
			"simTime":  simTime,
			"path":     name,
			"hash":     nil,
			"deleted":  true,
		})
		appendPlainLine(filepath.Join(r.dir, "memory.jsonl"), append(line, '\n'))
		return
	}
	h := sha256Text(text)
	if hadPrev && prevHash == h {
		return
	}
	if !r.blobsSeen[h] {
		if !r.writeBlobOnce(filepath.Join("memory", h+".md.gz"), text) {
			return
		}
		r.blobsSeen[h] = true
	}
	r.memorySeen[name] = h
	line, _ := json.Marshal(map[string]any{
		"wallTime": time.Now().UnixMilli(),
		"simTime":  simTime,
		"path":     name,
		"hash":     h,
		"bytes":    len(text),
	})
	appendPlainLine(filepath.Join(r.dir, "memory.jsonl"), append(line, '\n'))
}

func (r *Recorder) rescanLocked(simTime int64) {
	r.ensureMemoryState()
	seenNow := make(map[string]bool)
	for _, root := range r.watchedRoots {
		fi, err := os.Stat(root.Dir)
		if err != nil || !fi.IsDir() {
			continue
		}
		_ = filepath.WalkDir(root.Dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if path != root.Dir && strings.HasPrefix(d.Name(), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root.Dir, path)
			if err != nil {
				return nil
			}
			if root.Keep != nil && !root.Keep(rel) {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			name := root.Label + "/" + filepath.ToSlash(rel)
			seenNow[name] = true
			r.keepTextLocked(name, string(raw), true, simTime)
			return nil
		})
	}
	// Detect external deletions since previous scan.
	var gone []string
	for name := range r.memorySeen {
		if !seenNow[name] {
			gone = append(gone, name)
		}
	}
	for _, name := range gone {
		r.keepTextLocked(name, "", false, simTime)
	}
}

// WatchMemory takes a baseline snapshot of all matching memory files under each root.
func (r *Recorder) WatchMemory(roots []MemoryRoot, simTime int64) {
	r.WatchMemoryWithClock(roots, func() int64 { return simTime })
}

// WatchMemoryWithClock snapshots all watched memory roots and polls periodically until Close().
func (r *Recorder) WatchMemoryWithClock(roots []MemoryRoot, simTimeFn func() int64) {
	if !r.enabled || r.dir == "" {
		return
	}
	if simTimeFn == nil {
		simTimeFn = func() int64 { return time.Now().UnixMilli() }
	}
	r.mu.Lock()
	if len(r.watchedRoots) > 0 || r.closed {
		r.mu.Unlock()
		return
	}
	_ = os.MkdirAll(filepath.Join(r.dir, "memory"), 0o755)
	for _, root := range roots {
		fi, err := os.Stat(root.Dir)
		if err != nil || !fi.IsDir() {
			continue
		}
		r.watchedRoots = append(r.watchedRoots, root)
	}
	r.simTimeFn = simTimeFn
	r.rescanLocked(simTimeFn())
	if len(r.watchedRoots) == 0 {
		r.mu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	r.stopCh = stopCh
	r.mu.Unlock()

	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ticker.C:
				r.mu.Lock()
				if r.closed {
					r.mu.Unlock()
					return
				}
				fn := r.simTimeFn
				simT := int64(0)
				if fn != nil {
					simT = fn()
				}
				r.rescanLocked(simT)
				r.mu.Unlock()
			}
		}
	}()
}

// Close stops memory watchers and flushes any final pending memory changes (`recorder.ts:288-299`).
func (r *Recorder) Close() {
	if r == nil || !r.enabled {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	if r.stopCh != nil {
		close(r.stopCh)
		r.stopCh = nil
	}
	if len(r.watchedRoots) > 0 && r.dir != "" {
		simT := int64(0)
		if r.simTimeFn != nil {
			simT = r.simTimeFn()
		}
		r.rescanLocked(simT)
	}
}

// Written records a memory file Kazusa just wrote under one of the watched roots.
func (r *Recorder) Written(file, text string, simTime int64) {
	if !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, root := range r.watchedRoots {
		rel, err := filepath.Rel(root.Dir, file)
		if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		if root.Keep == nil || root.Keep(rel) {
			name := root.Label + "/" + filepath.ToSlash(rel)
			r.keepTextLocked(name, text, true, simTime)
		}
		return
	}
}

// Deleted records a memory file removal under a watched root.
func (r *Recorder) Deleted(file string, simTime int64) {
	if !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, root := range r.watchedRoots {
		rel, err := filepath.Rel(root.Dir, file)
		if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		name := root.Label + "/" + filepath.ToSlash(rel)
		r.keepTextLocked(name, "", false, simTime)
		return
	}
}
