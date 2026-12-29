package recorder

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	tmp := target + ".tmp"
	writeGzipFile(tmp, []byte(text))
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

// WatchMemory takes a baseline snapshot of all matching memory files under each root.
func (r *Recorder) WatchMemory(roots []MemoryRoot, simTime int64) {
	if !r.enabled || r.dir == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.watchedRoots) > 0 {
		return
	}
	_ = os.MkdirAll(filepath.Join(r.dir, "memory"), 0o755)
	for _, root := range roots {
		fi, err := os.Stat(root.Dir)
		if err != nil || !fi.IsDir() {
			continue
		}
		r.watchedRoots = append(r.watchedRoots, root)
		_ = filepath.WalkDir(root.Dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(root.Dir, path)
			if err != nil || strings.HasPrefix(d.Name(), ".") {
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
			r.keepTextLocked(name, string(raw), true, simTime)
			return nil
		})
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
