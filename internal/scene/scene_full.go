package scene

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/core"
)

var (
	clockTimeRe  = regexp.MustCompile(`^(?:[01]\d|2[0-3]):[0-5]\d$`)
	RestingMoods = []string{"neutral", "calm", "content", "happy"}
)

func isPictureName(name string) bool {
	return core.IsPictureName(name)
}

type SceneTimeBand struct {
	Name string `json:"name"`
	From string `json:"from"`
}

// ValidateSceneTimes validates and sorts scene times-of-day (`scene/config.ts`).
func ValidateSceneTimes(times []SceneTimeBand) ([]SceneTimeBand, error) {
	if times == nil {
		return []SceneTimeBand{
			{Name: "day", From: "06:00"},
			{Name: "dusk", From: "17:00"},
			{Name: "night", From: "19:00"},
		}, nil
	}
	if len(times) == 0 {
		return nil, fmt.Errorf("times must contain at least one time of day")
	}
	seenName := make(map[string]bool)
	seenFrom := make(map[string]bool)
	for _, t := range times {
		if !isPictureName(t.Name) {
			return nil, fmt.Errorf("invalid time name %q", t.Name)
		}
		if !clockTimeRe.MatchString(t.From) {
			return nil, fmt.Errorf("invalid clock time %q", t.From)
		}
		if seenName[t.Name] {
			return nil, fmt.Errorf("each time of day needs its own name")
		}
		if seenFrom[t.From] {
			return nil, fmt.Errorf("each time of day needs its own from")
		}
		seenName[t.Name] = true
		seenFrom[t.From] = true
	}
	sorted := append([]SceneTimeBand(nil), times...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].From < sorted[j].From })
	return sorted, nil
}

type BackdropFile struct {
	Name        string `json:"name"`
	File        string `json:"file"`
	ContentType string `json:"contentType"`
	Version     string `json:"version"`
	State       string `json:"state,omitempty"`
	Time        string `json:"time"`
}

type BackdropSet struct {
	Files  map[string]BackdropFile
	Order  []string
	States map[string]string
}

var sceneImgTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".webp": "image/webp", ".gif": "image/gif", ".avif": "image/avif",
}

// ValidateSceneTimesStrict decodes raw JSON rejecting unknown keys and empty arrays (`scene/config.ts`).
func ValidateSceneTimesStrict(raw []byte) ([]SceneTimeBand, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var doc struct {
		Times []SceneTimeBand `json:"times"`
	}
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return ValidateSceneTimes(doc.Times)
}

func splitPrefix(name string, declared map[string]string) (prefix, rest string) {
	// Longest-prefix-first matching (`picture-names.ts:7-23`): requires non-empty key and non-empty rest.
	best := ""
	for k := range declared {
		if k != "" && strings.HasPrefix(name, k+"-") && len(name) > len(k)+1 && (len(k) > len(best) || (len(k) == len(best) && k < best)) {
			best = k
		}
	}
	if best != "" {
		return best, name[len(best)+1:]
	}
	return "", name
}

func BackdropsBeside(wikiDir string) string {
	return filepath.Join(filepath.Dir(wikiDir), "backdrops")
}

func readBackdropStates(manifestPath string) map[string]string {
	b, err := os.ReadFile(manifestPath)
	if err != nil {
		return map[string]string{}
	}
	var root struct {
		States map[string]string `json:"states"`
	}
	if err := json.Unmarshal(b, &root); err != nil {
		return map[string]string{}
	}
	for k, v := range root.States {
		if k == "" || strings.TrimSpace(v) == "" {
			return map[string]string{}
		}
	}
	if root.States == nil {
		return map[string]string{}
	}
	return root.States
}

// ReadBackdropSet reads `<libraryDir>/<set>` with optional `backdrops.json` states (`scene/backdrops.ts`).
func ReadBackdropSet(libraryDir, setName string) (BackdropSet, bool) {
	if !isPictureName(setName) {
		return BackdropSet{}, false
	}
	dir := filepath.Join(libraryDir, setName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return BackdropSet{}, false
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	states := readBackdropStates(filepath.Join(dir, "backdrops.json"))
	set := BackdropSet{
		Files:  make(map[string]BackdropFile),
		States: make(map[string]string),
	}
	seen := make(map[string]bool)
	for _, entryName := range names {
		rawExt := filepath.Ext(entryName)
		ext := strings.ToLower(rawExt)
		ct, ok := sceneImgTypes[ext]
		if !ok {
			continue
		}
		name := entryName[:len(entryName)-len(rawExt)]
		if !isPictureName(name) || seen[name] {
			continue
		}
		full := filepath.Join(dir, entryName)
		// Follow symlinks for mtime (`pictures.ts:70-76`).
		fi, err := os.Stat(full)
		if err != nil {
			continue
		}
		seen[name] = true
		prefix, rest := splitPrefix(name, states)
		if prefix != "" {
			set.States[prefix] = states[prefix]
		}
		set.Files[name] = BackdropFile{
			Name:        name,
			File:        full,
			ContentType: ct,
			Version:     strconv.FormatInt(fi.ModTime().UnixMilli(), 36),
			State:       prefix,
			Time:        rest,
		}
		set.Order = append(set.Order, name)
	}
	if len(set.Order) == 0 {
		return BackdropSet{}, false
	}
	// Match `byFileName` (`pictures.ts:97,108`): `gym-happy.webp` before `gym.webp`.
	sort.Slice(set.Order, func(i, j int) bool { return set.Order[i]+"." < set.Order[j]+"." })
	return set, true
}

func BackdropURL(setName string, f BackdropFile) string {
	q := url.Values{}
	q.Set("set", setName)
	q.Set("name", f.Name)
	q.Set("v", f.Version)
	return "/kazusa/backdrop?" + q.Encode()
}

type PortraitItem struct {
	Name        string `json:"name"`
	File        string `json:"file"`
	ContentType string `json:"contentType"`
	Version     string `json:"version"`
	Outfit      string `json:"outfit,omitempty"`
	Mood        string `json:"mood"`
}

// RestingPortrait chooses the best resting portrait from `RestingMoods`, falling back to first usual-outfit portrait (`scene/portraits.ts`).
func RestingPortrait(portraits []PortraitItem) (PortraitItem, bool) {
	var usual []PortraitItem
	for _, p := range portraits {
		if p.Outfit == "" {
			usual = append(usual, p)
		}
	}
	if len(usual) == 0 {
		return PortraitItem{}, false
	}
	for _, mood := range RestingMoods {
		for _, p := range usual {
			if p.Mood == mood {
				return p, true
			}
		}
	}
	return usual[0], true
}
