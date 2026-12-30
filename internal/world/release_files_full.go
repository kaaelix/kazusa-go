package world

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
)

const MaxFrontLength = 4 * 1024

var reOpeningFMWorld = regexp.MustCompile(`^---\r?\n([\s\S]*?)\r?\n---(?:\r?\n|$)`)

// LimitSpec mirrors `Limit` in kazusa-ref `world/release-files.ts`.
type LimitSpec struct {
	Files *int64 `json:"files,omitempty"`
	Bytes *int64 `json:"bytes,omitempty"`
	Each  *int64 `json:"each,omitempty"`
}

// ReleaseLimits mirrors `RELEASE_LIMITS` in `world/release-files.ts`.
type ReleaseLimits struct {
	All      LimitSpec `json:"all,omitempty"`
	Page     LimitSpec `json:"page,omitempty"`
	Memory   LimitSpec `json:"memory,omitempty"`
	Settings LimitSpec `json:"settings,omitempty"`
	Picture  LimitSpec `json:"picture,omitempty"`
	Voice    LimitSpec `json:"voice,omitempty"`
}

// OverLimit mirrors `OverLimit` in `world/release-files.ts`.
type OverLimit struct {
	Of   string `json:"of"`
	Unit string `json:"unit"` // "files" | "bytes"
	Most int64  `json:"most"`
}

// CommittedFile mirrors `CommittedFile` in `world/release-files.ts`.
type CommittedFile struct {
	Path  string `json:"path"`
	Mode  string `json:"mode"`
	Blob  string `json:"blob"`
	Bytes int64  `json:"bytes"`
}

// HasLongFront mirrors `hasLongFront` in `world/release-files.ts`.
func HasLongFront(raw string) bool {
	m := reOpeningFMWorld.FindStringSubmatch(raw)
	return len(m) == 2 && len(m[1]) > MaxFrontLength
}

func (l ReleaseLimits) forKind(kind string) LimitSpec {
	switch kind {
	case "all":
		return l.All
	case "page":
		return l.Page
	case "memory":
		return l.Memory
	case "settings":
		return l.Settings
	case "picture":
		return l.Picture
	case "voice":
		return l.Voice
	default:
		return LimitSpec{}
	}
}

// IsTooBig mirrors `isTooBig` in `world/release-files.ts`.
func IsTooBig(rule ReleaseRule, nBytes int64, limits ReleaseLimits) bool {
	if limits.All.Each != nil && nBytes > *limits.All.Each {
		return true
	}
	spec := limits.forKind(rule.Kind)
	return spec.Each != nil && nBytes > *spec.Each
}

// FindOverLimit mirrors `overLimit` in `world/release-files.ts`.
func FindOverLimit(files []CommittedFile, limits ReleaseLimits) *OverLimit {
	type counts struct {
		files int64
		bytes int64
	}
	byKind := map[string]*counts{"all": {}}
	for _, f := range files {
		kind := "other"
		if r, ok := LookupReleaseRule(f.Path); ok {
			kind = r.Kind
		}
		if byKind[kind] == nil {
			byKind[kind] = &counts{}
		}
		byKind["all"].files++
		byKind["all"].bytes += f.Bytes
		byKind[kind].files++
		byKind[kind].bytes += f.Bytes
	}
	for _, of := range []string{"all", "page", "memory", "settings", "picture", "voice"} {
		spec := limits.forKind(of)
		c := byKind[of]
		if c == nil {
			c = &counts{}
		}
		if spec.Files != nil && c.files > *spec.Files {
			return &OverLimit{Of: of, Unit: "files", Most: *spec.Files}
		}
		if spec.Bytes != nil && c.bytes > *spec.Bytes {
			return &OverLimit{Of: of, Unit: "bytes", Most: *spec.Bytes}
		}
	}
	return nil
}

// FilesOfCommit mirrors `filesOf` in `world/release-files.ts`.
func FilesOfCommit(git GitBinary, repoDir, commit string, within []string) ([]CommittedFile, error) {
	args := append([]string{"ls-tree", "-r", "-l", "-z", commit, "--"}, within...)
	raw, err := git.RunRepoGit(repoDir, args...)
	if err != nil {
		return nil, err
	}
	var out []CommittedFile
	for _, entry := range bytes.Split(raw, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		s := string(entry)
		tab := strings.IndexByte(s, '\t')
		if tab < 0 {
			continue
		}
		fields := strings.Fields(s[:tab])
		if len(fields) < 4 {
			continue
		}
		size, _ := strconv.ParseInt(fields[3], 10, 64)
		out = append(out, CommittedFile{
			Path:  s[tab+1:],
			Mode:  fields[0],
			Blob:  fields[2],
			Bytes: size,
		})
	}
	return out, nil
}

// IncludesChanged mirrors `includesChanged` in `world/release-files.ts`.
func IncludesChanged(git GitBinary, repoDir, from, to string) []string {
	pluginsOf := func(commit string) (any, []string) {
		raw, err := git.RunRepoGit(repoDir, "show", commit+":package.json")
		if err != nil {
			return nil, nil
		}
		var doc struct {
			Kazusa struct {
				Plugins any `json:"plugins"`
			} `json:"kazusa"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			return nil, nil
		}
		var paths []string
		if pm, ok := doc.Kazusa.Plugins.(map[string]any); ok {
			if lm, ok := pm["load"].(map[string]any); ok {
				if list, ok := lm["paths"].([]any); ok {
					for _, item := range list {
						if s, ok := item.(string); ok {
							paths = append(paths, filepath.ToSlash(filepath.Clean(strings.TrimSpace(s)))+"/")
						}
					}
				}
			}
		}
		return doc.Kazusa.Plugins, paths
	}
	pFrom, fFrom := pluginsOf(from)
	pTo, fTo := pluginsOf(to)
	rawDiff, err := git.RunRepoGit(repoDir, "diff", "--name-only", "--no-renames", "-z", from, to, "--", "shared", "workspaces")
	if err != nil {
		return nil
	}
	var files []string
	for _, b := range bytes.Split(rawDiff, []byte{0}) {
		if len(b) > 0 {
			files = append(files, string(b))
		}
	}
	folders := append(fFrom, fTo...)
	hasPluginChange := !reflect.DeepEqual(pFrom, pTo)
	if !hasPluginChange {
		for _, f := range files {
			for _, folder := range folders {
				if strings.HasPrefix(f, folder) {
					hasPluginChange = true
					break
				}
			}
			if hasPluginChange {
				break
			}
		}
	}
	return IncludesOf(files, hasPluginChange)
}

// ValidateSettingsJSON validates release settings files (`package.json`, `stickers.json`,
// `portraits.json`, `voice.json`, `backdrops.json`).
func ValidateSettingsJSON(relPath, raw string) (map[string]any, bool) {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil || m == nil {
		return nil, false
	}
	switch {
	case relPath == "package.json":
		if _, ok := m["name"].(string); !ok {
			return nil, false
		}
		if _, ok := m["displayName"].(string); !ok {
			return nil, false
		}
		if _, ok := m["version"].(string); !ok {
			return nil, false
		}
		if priv, ok := m["private"].(bool); !ok || !priv {
			return nil, false
		}
		repo, ok := m["repository"].(map[string]any)
		if !ok || repo["type"] != "git" {
			return nil, false
		}
		kaz, ok := m["kazusa"].(map[string]any)
		if !ok {
			return nil, false
		}
		if cfg, ok := kaz["config"].(map[string]any); ok {
			if u, ok := cfg["user"].(map[string]any); ok {
				if id, ok := u["id"].(string); !ok || !IsPlayerID(id) {
					return nil, false
				}
			}
		}
		if plugins, ok := kaz["plugins"].(map[string]any); ok {
			if entries, ok := plugins["entries"].(map[string]any); ok {
				for id := range entries {
					if IsKazusa(id) {
						return nil, false
					}
				}
			}
			if load, ok := plugins["load"].(map[string]any); ok {
				if paths, ok := load["paths"].([]any); ok {
					for _, p := range paths {
						if ps, ok := p.(string); !ok || !IsPluginFolder(ps) {
							return nil, false
						}
					}
				}
			}
		}
		return m, true
	case strings.HasSuffix(relPath, "/voice.json"):
		clean := map[string]any{}
		if v, ok := m["style"].(string); ok {
			clean["style"] = v
		}
		if rec, ok := m["recording"].(map[string]any); ok {
			src, _ := rec["source"].(string)
			if src == "recording" || src == "description" {
				rc := map[string]any{"source": src}
				if d, ok := rec["description"].(string); ok {
					rc["description"] = d
				}
				clean["recording"] = rc
			} else {
				return nil, false
			}
		}
		filtered := map[string]any{}
		if voices, ok := m["voices"].(map[string]any); ok {
			for k, v := range voices {
				if vm, ok := v.(map[string]any); ok && vm["source"] == "preset" {
					if id, hasID := vm["id"].(string); hasID {
						p := map[string]any{"id": id, "source": "preset"}
						if nm, ok := vm["name"].(string); ok {
							p["name"] = nm
						}
						if desc, ok := vm["description"].(string); ok {
							p["description"] = desc
						}
						filtered[k] = p
					}
				}
			}
		}
		clean["voices"] = filtered
		return clean, true
	case strings.HasSuffix(relPath, "/stickers.json"):
		clean := map[string]any{}
		if outfitsRaw, exists := m["outfits"]; exists {
			om, ok := outfitsRaw.(map[string]any)
			if !ok {
				return nil, false
			}
			outfits := map[string]any{}
			for k, v := range om {
				s, ok := v.(string)
				if !ok {
					return nil, false
				}
				outfits[k] = s
			}
			clean["outfits"] = outfits
		}
		if stRaw, exists := m["stickers"]; exists {
			sm, ok := stRaw.(map[string]any)
			if !ok {
				return nil, false
			}
			stickers := map[string]any{}
			for k, v := range sm {
				vm, ok := v.(map[string]any)
				if !ok {
					return nil, false
				}
				entry := map[string]any{}
				if lk, ok := vm["look"]; ok {
					s, ok := lk.(string)
					if !ok {
						return nil, false
					}
					entry["look"] = s
				}
				if hid, ok := vm["hidden"]; ok {
					b, ok := hid.(bool)
					if !ok {
						return nil, false
					}
					entry["hidden"] = b
				}
				if cutRaw, ok := vm["cut"]; ok {
					cm, ok := cutRaw.(map[string]any)
					if !ok {
						return nil, false
					}
					port, ok := cm["portrait"].(string)
					sq, okSq := numTuple(cm["square"], 3)
					if !ok || !okSq {
						return nil, false
					}
					entry["cut"] = map[string]any{"portrait": port, "square": sq}
				}
				stickers[k] = entry
			}
			clean["stickers"] = stickers
		}
		return clean, true
	case strings.HasSuffix(relPath, "/portraits.json"):
		clean := map[string]any{}
		if szRaw, exists := m["size"]; exists {
			sz, ok := numTuple(szRaw, 2)
			if !ok {
				return nil, false
			}
			clean["size"] = sz
		}
		if eyeRaw, exists := m["eyeline"]; exists {
			f, ok := eyeRaw.(float64)
			if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, false
			}
			clean["eyeline"] = f
		}
		if plRaw, exists := m["placement"]; exists {
			pm, ok := plRaw.(map[string]any)
			if !ok {
				return nil, false
			}
			placement := map[string]any{}
			for k, v := range pm {
				vm, ok := v.(map[string]any)
				if !ok {
					return nil, false
				}
				entry := map[string]any{}
				for _, nk := range []string{"centre", "floor", "eyes", "scale"} {
					if nv, has := vm[nk]; has {
						f, ok := nv.(float64)
						if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
							return nil, false
						}
						entry[nk] = f
					}
				}
				if off, has := vm["offset"]; has {
					t, ok := numTuple(off, 2)
					if !ok {
						return nil, false
					}
					entry["offset"] = t
				}
				if stk, has := vm["sticker"]; has {
					t, ok := numTuple(stk, 3)
					if !ok {
						return nil, false
					}
					entry["sticker"] = t
				}
				placement[k] = entry
			}
			clean["placement"] = placement
		}
		if paRaw, exists := m["patches"]; exists {
			pm, ok := paRaw.(map[string]any)
			if !ok {
				return nil, false
			}
			patches := map[string]any{}
			for k, v := range pm {
				vm, ok := v.(map[string]any)
				if !ok {
					return nil, false
				}
				on, ok := vm["on"].(string)
				if !ok {
					return nil, false
				}
				entry := map[string]any{"on": on}
				if at, has := vm["at"]; has {
					t, ok := numTuple(at, 2)
					if !ok {
						return nil, false
					}
					entry["at"] = t
				}
				patches[k] = entry
			}
			clean["patches"] = patches
		}
		return clean, true
	case strings.HasSuffix(relPath, "/backdrops.json"):
		clean := map[string]any{}
		if stRaw, exists := m["states"]; exists {
			sm, ok := stRaw.(map[string]any)
			if !ok {
				return nil, false
			}
			states := map[string]any{}
			for k, v := range sm {
				s, ok := v.(string)
				if !ok {
					return nil, false
				}
				states[k] = s
			}
			clean["states"] = states
		}
		return clean, true
	}
	return nil, false
}

func numTuple(v any, n int) ([]float64, bool) {
	arr, ok := v.([]any)
	if !ok || len(arr) != n {
		return nil, false
	}
	out := make([]float64, n)
	for i, item := range arr {
		f, ok := item.(float64)
		if !ok || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		out[i] = f
	}
	return out, true
}

// ReleasedSettings mirrors `releasedSettings` in kazusa-ref `world/release-files.ts`:
// returns the canonical settings JSON published for `relPath` (stripping unsent/unknown keys).
func ReleasedSettings(relPath, raw string) (string, bool) {
	rule, ok := LookupReleaseRule(relPath)
	if !ok || rule.Kind != "settings" {
		return "", false
	}
	clean, ok := ValidateSettingsJSON(relPath, raw)
	if !ok {
		return "", false
	}
	b, err := json.MarshalIndent(clean, "", "  ")
	if err != nil {
		return "", false
	}
	return string(b) + "\n", true
}

// CheckReleased mirrors `checkReleased` in `world/release-files.ts`.
func CheckReleased(git GitBinary, repoDir, commit string) error {
	files, err := FilesOfCommit(git, repoDir, commit, nil)
	if err != nil {
		return err
	}
	hasPkg := false
	for _, f := range files {
		if f.Path == "package.json" {
			hasPkg = true
		}
		if f.Mode != "100644" {
			return fmt.Errorf("This world can't be used: %s isn't something a world may have.", f.Path)
		}
		rule, ok := LookupReleaseRule(f.Path)
		if !ok {
			return fmt.Errorf("This world can't be used: %s isn't something a world may have.", f.Path)
		}
		if rule.Kind != "settings" {
			continue
		}
		raw, err := git.RunRepoGit(repoDir, "cat-file", "blob", f.Blob)
		if err != nil {
			return fmt.Errorf("This world can't be used: %s has settings a world may not have.", f.Path)
		}
		if _, ok := ValidateSettingsJSON(f.Path, string(raw)); !ok {
			return fmt.Errorf("This world can't be used: %s has settings a world may not have.", f.Path)
		}
	}
	if !hasPkg {
		return fmt.Errorf("This world can't be used: it has no package.json.")
	}
	_ = math.IsNaN
	return nil
}
