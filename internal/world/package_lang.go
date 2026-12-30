package world

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// WorldPackageFile is the manifest filename beside `shared/` and `workspaces/`.
const WorldPackageFile = "package.json"

// WorldKazusaManifest holds the `kazusa` section of a world's `package.json`.
type WorldKazusaManifest struct {
	MadeWith             string   `json:"madeWith,omitempty"`
	Title                string   `json:"title,omitempty"`
	Cover                string   `json:"cover,omitempty"`
	Avatar               string   `json:"avatar,omitempty"`
	SystemAgent          string   `json:"systemAgent,omitempty"`
	Language             string   `json:"language,omitempty"`
	DefaultGroup         string   `json:"defaultGroup,omitempty"`
	DefaultGroups        []string `json:"defaultGroups,omitempty"`
	DefaultCharacters    []string `json:"defaultCharacters,omitempty"`
	DefaultUserCharacter string   `json:"defaultUserCharacter,omitempty"`
	DefaultStartDate     string            `json:"defaultStartDate,omitempty"`
	Accent               string            `json:"accent,omitempty"`
	VisitorNote          string            `json:"visitorNote,omitempty"`
	Renames              map[string]string `json:"renames,omitempty"`
}

// WorldPackageManifest mirrors `WorldPackage` in kazusa-ref `world/package.ts`.
type WorldPackageManifest struct {
	Name        string              `json:"name"`
	DisplayName string              `json:"displayName,omitempty"`
	Description string              `json:"description,omitempty"`
	Version     string              `json:"version,omitempty"`
	Author      any                 `json:"author,omitempty"`
	Homepage    string              `json:"homepage,omitempty"`
	Kazusa      WorldKazusaManifest `json:"kazusa"`
}

// WorldCredit mirrors `WorldMeta["package"]` in `world/package.ts`.
type WorldCredit struct {
	Name     string `json:"name"`
	Version  string `json:"version,omitempty"`
	Author   string `json:"author,omitempty"`
	Homepage string `json:"homepage,omitempty"`
}

// ReadWorldPackage mirrors `readWorldPackage` in kazusa-ref `world/package.ts`.
func ReadWorldPackage(dir string) (WorldPackageManifest, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, WorldPackageFile))
	if err != nil {
		return WorldPackageManifest{}, false
	}
	var wp WorldPackageManifest
	if err := json.Unmarshal(raw, &wp); err != nil || wp.Name == "" {
		return WorldPackageManifest{}, false
	}
	return wp, true
}

func extractAuthorName(author any) string {
	switch v := author.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		if n, ok := v["name"].(string); ok {
			return strings.TrimSpace(n)
		}
	}
	return ""
}

// CreditOf mirrors `worldCredit` in kazusa-ref `world/package.ts`.
func CreditOf(dir string) (WorldCredit, bool) {
	wp, ok := ReadWorldPackage(dir)
	if !ok {
		return WorldCredit{}, false
	}
	name := wp.DisplayName
	if name == "" {
		name = wp.Name
	}
	return WorldCredit{
		Name:     name,
		Version:  wp.Version,
		Author:   extractAuthorName(wp.Author),
		Homepage: wp.Homepage,
	}, true
}

// --- world/language.ts ---

var commonLanguages = map[string]string{
	"ar": "Arabic", "bg": "Bulgarian", "bn": "Bengali", "ca": "Catalan",
	"cs": "Czech", "da": "Danish", "de": "German", "el": "Greek",
	"en": "English", "es": "Spanish", "et": "Estonian", "fa": "Persian",
	"fi": "Finnish", "fil": "Filipino", "fr": "French", "he": "Hebrew",
	"hi": "Hindi", "hr": "Croatian", "hu": "Hungarian", "id": "Indonesian",
	"it": "Italian", "ja": "Japanese", "jv": "Javanese", "ko": "Korean",
	"lt": "Lithuanian", "lv": "Latvian", "ms": "Malay", "nb": "Norwegian",
	"nl": "Dutch", "no": "Norwegian", "pl": "Polish", "pt": "Portuguese",
	"ro": "Romanian", "ru": "Russian", "sk": "Slovak", "sl": "Slovenian",
	"sr": "Serbian", "sv": "Swedish", "sw": "Swahili", "ta": "Tamil",
	"te": "Telugu", "th": "Thai", "tl": "Tagalog", "tr": "Turkish",
	"uk": "Ukrainian", "ur": "Urdu", "vi": "Vietnamese", "zh": "Chinese",
	"zh-hans": "Simplified Chinese", "zh-hant": "Traditional Chinese",
	"zh-cn": "Simplified Chinese", "zh-tw": "Traditional Chinese",
	"zh-hk": "Traditional Chinese", "pt-br": "Portuguese", "es-419": "Spanish",
}

// SpokenByCharacters mirrors `spokenByCharacters` in kazusa-ref `world/language.ts`.
func SpokenByCharacters(dir string) string {
	wp, ok := ReadWorldPackage(dir)
	if !ok || wp.Kazusa.Language == "" {
		return ""
	}
	code := strings.TrimSpace(wp.Kazusa.Language)
	low := strings.ToLower(strings.ReplaceAll(code, "_", "-"))
	if name, ok := commonLanguages[low]; ok {
		return name
	}
	if base, _, hasSub := strings.Cut(low, "-"); hasSub {
		if name, ok := commonLanguages[base]; ok {
			return name
		}
	}
	return code
}

// --- world/general.ts ---

var worldPictureTypes = map[string]string{
	".avif": "image/avif",
	".jpeg": "image/jpeg",
	".jpg":  "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
}

// WorldPicture mirrors `worldPicture` in kazusa-ref `world/general.ts`.
func WorldPicture(dir string, wp WorldPackageManifest, kind string) (file, contentType string, ok bool) {
	named := ""
	switch kind {
	case "cover":
		named = wp.Kazusa.Cover
	case "avatar":
		named = wp.Kazusa.Avatar
	default:
		return "", "", false
	}
	if named == "" {
		return "", "", false
	}
	ct, ok := worldPictureTypes[strings.ToLower(filepath.Ext(named))]
	if !ok {
		return "", "", false
	}
	rootReal, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", false
	}
	fileReal, err := filepath.EvalSymlinks(filepath.Join(dir, named))
	if err != nil {
		return "", "", false
	}
	rel, err := filepath.Rel(rootReal, fileReal)
	if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", "", false
	}
	info, err := os.Stat(fileReal)
	if err != nil || info.IsDir() {
		return "", "", false
	}
	return fileReal, ct, true
}

// GeneralSettings mirrors `GeneralSettings` in kazusa-ref `world/general.ts`.
type GeneralSettings struct {
	DisplayName          string            `json:"displayName"`
	Description          string            `json:"description"`
	Version              string            `json:"version,omitempty"`
	SystemAgent          *string           `json:"systemAgent"`
	Language             *string           `json:"language"`
	DefaultUserCharacter *string           `json:"defaultUserCharacter"`
	DefaultGroups        []string          `json:"defaultGroups"`
	DefaultCharacters    []string          `json:"defaultCharacters"`
	DefaultStartDate     *string           `json:"defaultStartDate"`
	Pictures             map[string]string `json:"pictures"`
}

// GeneralOf mirrors `generalOf` in kazusa-ref `world/general.ts`.
func GeneralOf(wp WorldPackageManifest, cast []string, dir string) GeneralSettings {
	inCast := func(id string) *string {
		if id == "" {
			return nil
		}
		for _, c := range cast {
			if c == id {
				cp := id
				return &cp
			}
		}
		return nil
	}
	var lang *string
	if wp.Kazusa.Language != "" {
		cp := wp.Kazusa.Language
		lang = &cp
	}
	seenGrp := map[string]bool{}
	groups := []string{}
	addGrp := func(g string) {
		if g != "" && !seenGrp[g] {
			seenGrp[g] = true
			groups = append(groups, g)
		}
	}
	addGrp(wp.Kazusa.DefaultGroup)
	for _, g := range wp.Kazusa.DefaultGroups {
		addGrp(g)
	}
	chars := []string{}
	for _, id := range wp.Kazusa.DefaultCharacters {
		if inCast(id) != nil {
			chars = append(chars, id)
		}
	}
	pics := map[string]string{}
	if dir != "" {
		for _, kind := range []string{"cover", "avatar"} {
			if f, _, ok := WorldPicture(dir, wp, kind); ok {
				if info, err := os.Stat(f); err == nil {
					pics[kind] = fmt.Sprintf("%d", info.ModTime().UnixMilli())
				}
			}
		}
	}
	name := wp.DisplayName
	if name == "" {
		name = wp.Name
	}
	var startDate *string
	if wp.Kazusa.DefaultStartDate != "" {
		cp := wp.Kazusa.DefaultStartDate
		startDate = &cp
	}
	return GeneralSettings{
		DisplayName:          name,
		Description:          wp.Description,
		Version:              wp.Version,
		SystemAgent:          inCast(wp.Kazusa.SystemAgent),
		Language:             lang,
		DefaultUserCharacter: inCast(wp.Kazusa.DefaultUserCharacter),
		DefaultGroups:        groups,
		DefaultCharacters:    chars,
		DefaultStartDate:     startDate,
		Pictures:             pics,
	}
}

// GeneralChange mirrors `GeneralSettingsSavePayload`.
type GeneralChange struct {
	DisplayName          *string
	Description          *string
	SystemAgent          *string // empty string clears
	HasSystemAgent       bool
	Language             *string
	HasLanguage          bool
	DefaultUserCharacter *string
	HasDefaultUserChar   bool
	DefaultGroups        []string
	HasDefaultGroups     bool
	DefaultCharacters    []string
	HasDefaultCharacters bool
	DefaultStartDate     *string
	HasDefaultStartDate  bool
}

// ApplyGeneral mirrors `applyGeneral` in kazusa-ref `world/general.ts`.
func ApplyGeneral(raw map[string]any, change GeneralChange, cast []string, playing string, played []string) (map[string]any, error) {
	inCast := func(id string) error {
		for _, c := range cast {
			if c == id {
				return nil
			}
		}
		return fmt.Errorf("Character not found: %s", id)
	}
	next := make(map[string]any, len(raw)+1)
	for k, v := range raw {
		next[k] = v
	}
	kazusa := map[string]any{}
	if km, ok := raw["kazusa"].(map[string]any); ok {
		for k, v := range km {
			kazusa[k] = v
		}
	}
	next["kazusa"] = kazusa

	if change.DisplayName != nil {
		next["displayName"] = strings.TrimSpace(*change.DisplayName)
	}
	if change.Description != nil {
		if d := strings.TrimSpace(*change.Description); d == "" {
			delete(next, "description")
		} else {
			next["description"] = d
		}
	}
	if change.HasSystemAgent {
		if change.SystemAgent == nil || *change.SystemAgent == "" {
			delete(kazusa, "systemAgent")
		} else {
			if err := inCast(*change.SystemAgent); err != nil {
				return nil, err
			}
			kazusa["systemAgent"] = *change.SystemAgent
		}
	}
	if change.HasLanguage {
		if change.Language == nil || *change.Language == "" {
			delete(kazusa, "language")
		} else {
			kazusa["language"] = *change.Language
		}
	}
	if change.HasDefaultUserChar {
		if change.DefaultUserCharacter == nil || *change.DefaultUserCharacter == "" {
			delete(kazusa, "defaultUserCharacter")
		} else {
			if err := inCast(*change.DefaultUserCharacter); err != nil {
				return nil, err
			}
			kazusa["defaultUserCharacter"] = *change.DefaultUserCharacter
		}
	}
	if change.HasDefaultGroups {
		delete(kazusa, "defaultGroup")
		if len(change.DefaultGroups) == 0 {
			delete(kazusa, "defaultGroups")
		} else {
			kazusa["defaultGroups"] = change.DefaultGroups
		}
	}
	if change.HasDefaultCharacters {
		for _, id := range change.DefaultCharacters {
			if err := inCast(id); err != nil {
				return nil, err
			}
		}
		kazusa["defaultCharacters"] = change.DefaultCharacters
	}
	if change.HasDefaultStartDate {
		if change.DefaultStartDate == nil || *change.DefaultStartDate == "" {
			delete(kazusa, "defaultStartDate")
		} else {
			kazusa["defaultStartDate"] = *change.DefaultStartDate
		}
	}
	if face, ok := kazusa["systemAgent"].(string); ok && face != "" {
		if playing != "" && face == playing {
			return nil, errors.New("You're already playing as them. Play someone else, or nobody, to make them the console operator.")
		}
		for _, p := range played {
			if p == face {
				return nil, errors.New("Someone is playing them. End their play first to make them the console operator.")
			}
		}
		if def, _ := kazusa["defaultUserCharacter"].(string); def == face {
			return nil, errors.New("A new game plays them, so they can't be the console operator too.")
		}
	}
	return next, nil
}

// AvailableUpdateInfo mirrors `WorldMeta["update"]` in kazusa-ref `world/package.ts`.
type AvailableUpdateInfo struct {
	Commit    string   `json:"commit"`
	Date      string   `json:"date"`
	Version   string   `json:"version,omitempty"`
	Notes     string   `json:"notes,omitempty"`
	URL       string   `json:"url,omitempty"`
	MadeWith  string   `json:"madeWith,omitempty"`
	Changes   []string `json:"changes"`
	Explained string   `json:"explained,omitempty"`
}

// AvailableUpdateCache caches repo signature checks up to 5 minutes (`world/package.ts`).
type AvailableUpdateCache struct {
	mu      sync.Mutex
	entries map[string]struct {
		sig string
		at  time.Time
		val *AvailableUpdateInfo
	}
}

var defaultUpdateCache = &AvailableUpdateCache{}

// AvailableUpdate returns the newest downloaded-but-unapplied release for `live`, cached up to 5m
// (`availableUpdate` in kazusa-ref `world/package.ts:55-64`).
func AvailableUpdate(live string) *AvailableUpdateInfo {
	return defaultUpdateCache.Get(live)
}

func (c *AvailableUpdateCache) Get(live string) *AvailableUpdateInfo {
	if live == "" {
		return nil
	}
	sig := RepoSignature(live)
	now := time.Now()
	c.mu.Lock()
	if c.entries == nil {
		c.entries = make(map[string]struct {
			sig string
			at  time.Time
			val *AvailableUpdateInfo
		})
	}
	if hit, ok := c.entries[live]; ok && hit.sig == sig && now.Sub(hit.at) < 5*time.Minute {
		c.mu.Unlock()
		return hit.val
	}
	c.mu.Unlock()

	var upd *AvailableUpdateInfo
	if g, ok := FindGit(live); ok {
		if rel := DownloadedRelease(g, live); rel != nil {
			upd = &AvailableUpdateInfo{
				Commit:  rel.Commit,
				Date:    rel.Date,
				Version: rel.Version,
				Notes:   rel.Notes,
				URL:     rel.URL,
			}
			if raw, err := g.RunRepoGit(live, "show", rel.Commit+":"+WorldPackageFile); err == nil {
				var wp WorldPackageManifest
				if json.Unmarshal(raw, &wp) == nil && wp.Kazusa.MadeWith != "" {
					upd.MadeWith = wp.Kazusa.MadeWith
				}
			}
			if head := CommitOf(g, live, PlayBranch); head != "" {
				ch := IncludesChanged(g, live, head, rel.Commit)
				if ch == nil {
					ch = []string{}
				}
				upd.Changes = ch
			} else {
				upd.Changes = []string{}
			}
			upd.Explained = ExplainedAt(g, live, rel.Commit)
		}
	}
	c.mu.Lock()
	c.entries[live] = struct {
		sig string
		at  time.Time
		val *AvailableUpdateInfo
	}{sig: sig, at: now, val: upd}
	c.mu.Unlock()
	return upd
}

func RepoSignature(live string) string {
	files := []string{
		WorldPackageFile,
		".git/config",
		".git/HEAD",
		".git/packed-refs",
		".git/refs/tags",
		".git/refs/heads",
		".git/refs/heads/play",
	}
	parts := make([]string, len(files))
	for i, f := range files {
		if info, err := os.Stat(filepath.Join(live, f)); err == nil {
			parts[i] = fmt.Sprintf("%d:%d", info.ModTime().UnixMilli(), info.Size())
		} else {
			parts[i] = "-"
		}
	}
	return strings.Join(parts, "|")
}
