package core

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// --- turn.ts ---

const MaxLookups = 2

var LookupNames = map[string]bool{
	"recall":     true,
	"list_chats": true,
}

// Turn mirrors `Turn` in kazusa-ref `turn.ts`.
type Turn struct {
	Lookups     map[string]int
	Activity    string
	HasActivity bool
	Leaving     map[string]bool
}

// TurnTracker manages per-agent active brain turns matching `turn.ts`.
type TurnTracker struct {
	mu    sync.Mutex
	turns map[string]*Turn
}

func NewTurnTracker() *TurnTracker {
	return &TurnTracker{turns: make(map[string]*Turn)}
}

func (t *TurnTracker) BeginTurn(agentID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.turns[agentID] = &Turn{Lookups: map[string]int{}}
}

func (t *TurnTracker) TurnOf(agentID string) *Turn {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur, ok := t.turns[agentID]
	if !ok {
		cur = &Turn{Lookups: map[string]int{}}
		t.turns[agentID] = cur
	}
	return cur
}

// ChooseActivity mirrors `chooseActivity` in kazusa-ref `turn.ts`.
func (t *TurnTracker) ChooseActivity(agentID, callID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur, ok := t.turns[agentID]
	if !ok {
		cur = &Turn{Lookups: map[string]int{}}
		t.turns[agentID] = cur
	}
	if cur.HasActivity {
		return callID != "" && cur.Activity == callID
	}
	cur.Activity = callID
	cur.HasActivity = true
	return true
}

// RejectActivityChoice mirrors `rejectActivityChoice` in kazusa-ref `turn.ts`.
func (t *TurnTracker) RejectActivityChoice(agentID, callID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur := t.turns[agentID]
	if cur != nil && callID != "" && cur.Activity == callID {
		cur.Activity = ""
		cur.HasActivity = false
	}
}

// ReopenActivityChoice mirrors `reopenActivityChoice` in kazusa-ref `turn.ts`.
func (t *TurnTracker) ReopenActivityChoice(agentID string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if cur := t.turns[agentID]; cur != nil {
		cur.Activity = ""
		cur.HasActivity = false
	}
}

// MeansToLeave mirrors `meansToLeave` in kazusa-ref `turn.ts`.
func (t *TurnTracker) MeansToLeave(agentID, chatID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	cur, ok := t.turns[agentID]
	if !ok {
		cur = &Turn{Lookups: map[string]int{}}
		t.turns[agentID] = cur
	}
	if cur.Leaving == nil {
		cur.Leaving = map[string]bool{}
	}
	if cur.Leaving[chatID] {
		delete(cur.Leaving, chatID)
		return true
	}
	cur.Leaving[chatID] = true
	return false
}

// --- pictures.ts ---

var rePictureName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

var RasterTypes = map[string]string{
	"webp": "image/webp",
	"png":  "image/png",
	"gif":  "image/gif",
	"jpg":  "image/jpeg",
	"jpeg": "image/jpeg",
	"avif": "image/avif",
}

// IsPictureName mirrors `PICTURE_NAME` in kazusa-ref `pictures.ts`.
func IsPictureName(name string) bool {
	return len(name) <= 64 && rePictureName.MatchString(name)
}

func RasterTypeOf(file string) (string, bool) {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(file)), ".")
	ct, ok := RasterTypes[ext]
	return ct, ok
}

// PictureBehind follows symlinks and verifies the resolved target is a regular raster image.
func PictureBehind(file string) (realPath string, size int64, ok bool) {
	real, err := filepath.EvalSymlinks(file)
	if err != nil {
		return "", 0, false
	}
	if _, isRaster := RasterTypeOf(real); !isRaster {
		return "", 0, false
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() {
		return "", 0, false
	}
	return real, info.Size(), true
}

// PictureVersion returns mtime in base36 (`pictureVersion` in `pictures.ts`).
func PictureVersion(mtimeMS int64) string {
	return strconv.FormatInt(mtimeMS, 36)
}

// PictureEntry describes a raster picture discovered in a directory.
type PictureEntry struct {
	Name        string
	File        string
	ContentType string
	ModifiedMS  int64
}

// ReadPictures mirrors `readPictures` in kazusa-ref `pictures.ts`.
func ReadPictures(dir string) ([]PictureEntry, bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	sort.Strings(names)
	seen := map[string]bool{}
	var out []PictureEntry
	for _, entry := range names {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(entry)), ".")
		if ext == "" {
			continue
		}
		ct, ok := RasterTypes[ext]
		if !ok {
			continue
		}
		name := entry[:len(entry)-(len(ext)+1)]
		if !IsPictureName(name) || seen[name] {
			continue
		}
		full := filepath.Join(dir, entry)
		info, err := os.Stat(full)
		if err != nil {
			continue
		}
		seen[name] = true
		out = append(out, PictureEntry{
			Name:        name,
			File:        full,
			ContentType: ct,
			ModifiedMS:  info.ModTime().UnixMilli(),
		})
	}
	return out, true
}
