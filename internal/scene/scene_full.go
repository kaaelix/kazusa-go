package scene

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var (
	pictureNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	clockTimeRe   = regexp.MustCompile(`^(?:[01]\d|2[0-3]):[0-5]\d$`)
	RestingMoods  = []string{"neutral", "calm", "content", "happy"}
)

type SceneTimeBand struct {
	Name string `json:"name"`
	From string `json:"from"`
}

// ValidateSceneTimes validates and sorts scene times-of-day (`scene/config.ts`).
func ValidateSceneTimes(times []SceneTimeBand) ([]SceneTimeBand, error) {
	if len(times) == 0 {
		return []SceneTimeBand{
			{Name: "day", From: "06:00"},
			{Name: "dusk", From: "17:00"},
			{Name: "night", From: "19:00"},
		}, nil
	}
	seenName := make(map[string]bool)
	seenFrom := make(map[string]bool)
	for _, t := range times {
		if !pictureNameRe.MatchString(t.Name) {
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

func splitPrefix(name string, declared map[string]string) (prefix, rest string) {
	// Longest-prefix-first matching (`scene/backdrops.ts`) so overlapping prefixes are deterministic.
	best := ""
	for k := range declared {
		if strings.HasPrefix(name, k+"-") && (len(k) > len(best) || (len(k) == len(best) && k < best)) {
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

// ReadBackdropSet reads `<libraryDir>/<set>` with optional `backdrops.json` states (`scene/backdrops.ts`).
func ReadBackdropSet(libraryDir, setName string) (BackdropSet, bool) {
	if !pictureNameRe.MatchString(setName) {
		return BackdropSet{}, false
	}
	dir := filepath.Join(libraryDir, setName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return BackdropSet{}, false
	}
	var manifest struct {
		States map[string]string `json:"states"`
	}
	if b, err := os.ReadFile(filepath.Join(dir, "backdrops.json")); err == nil {
		_ = json.Unmarshal(b, &manifest)
	}
	set := BackdropSet{
		Files:  make(map[string]BackdropFile),
		States: make(map[string]string),
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(e.Name()))
		ct, ok := sceneImgTypes[ext]
		if !ok {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ext)
		if !pictureNameRe.MatchString(name) {
			continue
		}
		prefix, rest := splitPrefix(name, manifest.States)
		if prefix != "" {
			set.States[prefix] = manifest.States[prefix]
		}
		set.Files[name] = BackdropFile{
			Name:        name,
			File:        filepath.Join(dir, e.Name()),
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
	sort.Strings(set.Order)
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
