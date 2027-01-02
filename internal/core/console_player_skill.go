package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// --- state-dir.ts ---

func ExpandUserPath(rawPath string, getenv func(string) string) string {
	trimmed := strings.TrimSpace(rawPath)
	if !strings.HasPrefix(trimmed, "~") {
		return trimmed
	}
	if len(trimmed) > 1 && trimmed[1] != '/' && trimmed[1] != '\\' {
		return trimmed
	}
	home := ""
	if getenv != nil {
		if h := getenv("HOME"); h != "" {
			home = h
		} else if h := getenv("USERPROFILE"); h != "" {
			home = h
		}
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return home + trimmed[1:]
}

func ResolveUserPath(rawPath, baseDir string, getenv func(string) string) string {
	p := ExpandUserPath(rawPath, getenv)
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	if baseDir == "" {
		baseDir, _ = os.Getwd()
	}
	return filepath.Clean(filepath.Join(baseDir, p))
}

func ResolveStateDir(getenv func(string) string, homedir string) string {
	if getenv != nil {
		if custom := strings.TrimSpace(getenv("OPENCLAW_STATE_DIR")); custom != "" {
			return ResolveUserPath(custom, "", getenv)
		}
	}
	if homedir == "" {
		homedir, _ = os.UserHomeDir()
	}
	return filepath.Join(homedir, ".openclaw")
}

// --- console.ts ---

var reDirectChatSession = regexp.MustCompile(`^agent:[^:]+:chat:direct:(.+)$`)

// ConsoleIDs mirrors `ConsoleIds` in kazusa-ref `console.ts`.
type ConsoleIDs struct {
	Agent  string
	Member string
}

// BrainFor mirrors `brainFor` in kazusa-ref `console.ts`.
func BrainFor(ids ConsoleIDs, member, sessionKey string) string {
	if ids.Agent == "" || member != ids.Member {
		return member
	}
	m := reDirectChatSession.FindStringSubmatch(sessionKey)
	if len(m) == 2 && IsUser(m[1]) {
		return ids.Agent
	}
	return member
}

// SpeaksAs mirrors `speaksAs` in kazusa-ref `console.ts`.
func SpeaksAs(ids ConsoleIDs, agentID string) string {
	if ids.Agent != "" && agentID == ids.Agent && ids.Member != "" {
		return ids.Member
	}
	return agentID
}

// IsConsoleChat mirrors `isConsoleChat` in kazusa-ref `console.ts`.
func IsConsoleChat(ids ConsoleIDs, members []string) bool {
	if ids.Member == "" || len(members) != 2 {
		return false
	}
	hasMember, hasUser := false, false
	for _, m := range members {
		if m == ids.Member {
			hasMember = true
		}
		if IsUser(m) {
			hasUser = true
		}
	}
	return hasMember && hasUser
}

// CastOf mirrors `castOf` in kazusa-ref `console.ts`.
func CastOf(allAgentIDs []string, consoleAgentID string) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range allAgentIDs {
		if id == "" || id == consoleAgentID || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

type faceCacheEntry struct {
	sig  string
	face string
}

var (
	faceCacheMu sync.Mutex
	faceCache   = map[string]faceCacheEntry{}
)

// ReadFace mirrors `readFace` in kazusa-ref `console.ts`.
func ReadFace(worldDir string) string {
	file := filepath.Join(worldDir, "package.json")
	info, err := os.Stat(file)
	if err != nil {
		return ""
	}
	sig := fmt.Sprintf("%d:%d", info.ModTime().UnixMilli(), info.Size())
	faceCacheMu.Lock()
	if kept, ok := faceCache[file]; ok && kept.sig == sig {
		faceCacheMu.Unlock()
		return kept.face
	}
	faceCacheMu.Unlock()

	face := ""
	if raw, err := os.ReadFile(file); err == nil {
		var pkg struct {
			Kazusa struct {
				SystemAgent string `json:"systemAgent"`
			} `json:"kazusa"`
		}
		if json.Unmarshal(raw, &pkg) == nil {
			face = pkg.Kazusa.SystemAgent
		}
	}
	faceCacheMu.Lock()
	faceCache[file] = faceCacheEntry{sig: sig, face: face}
	faceCacheMu.Unlock()
	return face
}

// --- player.ts ---

var ErrWatching = errors.New("You're watching. Play as someone to do that.")

type Person struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Actor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type Viewer struct {
	Role   string // "owner" | "collaborator" | "visitor"
	Person Person
}

// Player mirrors `Player` in kazusa-ref `player.ts`.
type Player struct {
	Person     Person
	Playing    func() *Actor
	PlayingNow func() string
}

func (p Player) ActorIn(members []string) *Actor {
	for _, m := range members {
		if m == p.Person.ID {
			cp := Actor{ID: p.Person.ID, Name: p.Person.Name}
			return &cp
		}
	}
	if p.Playing != nil {
		return p.Playing()
	}
	return nil
}

func (p Player) Owns(audience []string) bool {
	played := ""
	if p.PlayingNow != nil {
		played = p.PlayingNow()
	}
	for _, a := range audience {
		if a == p.Person.ID || (played != "" && a == played) {
			return true
		}
	}
	return false
}

// Players mirrors `Players` in kazusa-ref `player.ts`.
type Players struct {
	Operator      Operator
	Owner         Player
	PlayingByID   func(personID string) string
	CharacterName func(agentID string) string
}

func (ps *Players) playerOf(person Person) Player {
	return Player{
		Person: person,
		Playing: func() *Actor {
			if ps.PlayingByID == nil {
				return nil
			}
			id := ps.PlayingByID(person.ID)
			if id == "" {
				return nil
			}
			name := id
			if ps.CharacterName != nil {
				if n := ps.CharacterName(id); n != "" {
					name = n
				}
			}
			return &Actor{ID: id, Name: name}
		},
		PlayingNow: func() string {
			if ps.PlayingByID == nil {
				return ""
			}
			return ps.PlayingByID(person.ID)
		},
	}
}

func (ps *Players) Of(viewer Viewer) (Player, error) {
	if viewer.Role == "owner" {
		return ps.Owner, nil
	}
	if viewer.Role == "visitor" || viewer.Person.ID == ps.Operator.ID {
		return Player{}, errors.New("Nobody plays here as that.")
	}
	return ps.playerOf(viewer.Person), nil
}

// --- skill-text.ts ---

var (
	reSkillSection = regexp.MustCompile(`^## +(.+?) *$`)
	reSkillBlock   = regexp.MustCompile("^\\s*(?:[-*+] |\\d+[.)] |#|>|\\||<|```|~~~)")
	reSkillFence   = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
	reSkillIndent  = regexp.MustCompile(`^(?: {4}|\t)`)
	reSkillSlot    = regexp.MustCompile(`^\s*\{\w+\}\s*$`)
	reSkillAboveNo = regexp.MustCompile(`^\s*(?:#|\|)`)
	reSkillHardBrk = regexp.MustCompile(`(?: {2}|\\)$`)
	rePlaceholder  = regexp.MustCompile(`\{(\w+)\}`)
)

// UnwrapLines mirrors `unwrapLines` in kazusa-ref `skill-text.ts`.
func UnwrapLines(text string) string {
	var out []string
	fenceChar := byte(0)
	fenceLen := 0
	literal := false
	for _, line := range strings.Split(text, "\n") {
		fm := reSkillFence.FindStringSubmatch(line)
		if fenceLen > 0 {
			if len(fm) == 3 && fm[1][0] == fenceChar && len(fm[1]) >= fenceLen && strings.TrimSpace(fm[2]) == "" {
				fenceLen = 0
				fenceChar = 0
			}
			out = append(out, line)
			literal = true
			continue
		}
		if len(fm) == 3 {
			fenceChar = fm[1][0]
			fenceLen = len(fm[1])
			out = append(out, line)
			literal = true
			continue
		}
		hasAbove := len(out) > 0
		above := ""
		if hasAbove {
			above = out[len(out)-1]
		}
		if reSkillIndent.MatchString(line) && (!hasAbove || strings.TrimSpace(above) == "" || literal) {
			out = append(out, line)
			literal = true
			continue
		}
		joins := !literal &&
			hasAbove &&
			strings.TrimSpace(above) != "" &&
			strings.TrimSpace(line) != "" &&
			!reSkillBlock.MatchString(line) &&
			!reSkillSlot.MatchString(line) &&
			!reSkillSlot.MatchString(above) &&
			!reSkillAboveNo.MatchString(above) &&
			!reSkillHardBrk.MatchString(above)
		if joins {
			out[len(out)-1] = strings.TrimRight(above, " \t") + " " + strings.TrimLeft(line, " \t")
		} else {
			out = append(out, line)
		}
		literal = literal && strings.TrimSpace(line) == ""
	}
	return strings.Join(out, "\n")
}

// SkillSections mirrors `skillSections` in kazusa-ref `skill-text.ts`.
func SkillSections(body string) map[string]string {
	sections := map[string]string{}
	name := ""
	hasName := false
	var lines []string
	closeSec := func() {
		if hasName {
			sections[name] = UnwrapLines(strings.TrimSpace(strings.Join(lines, "\n")))
		}
	}
	for _, line := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if m := reSkillSection.FindStringSubmatch(line); len(m) == 2 {
			closeSec()
			name = m[1]
			hasName = true
			lines = nil
		} else {
			lines = append(lines, line)
		}
	}
	closeSec()
	return sections
}

type cachedSkillEntry struct {
	mtimeNS  int64
	size     int64
	raw      string
	body     string
	sections map[string]string
}

var (
	skillFileCacheMu    sync.RWMutex
	skillFileCache      = map[string]cachedSkillEntry{}
	skillCacheClearers  []func()
	reSkillFrontmatter  = regexp.MustCompile(`(?s)^\s*---[^\S\n]*\n(.*?)\n(?:---|\.\.\.)[^\S\n]*(?:\n|$)`)
)

// RegisterSkillCacheClearer hooks secondary skill caches (like contextengine.SkillLoader)
// into ClearSkillCaches so watchers and RefreshSkills invalidate everything together.
func RegisterSkillCacheClearer(fn func()) {
	if fn == nil {
		return
	}
	skillFileCacheMu.Lock()
	skillCacheClearers = append(skillCacheClearers, fn)
	skillFileCacheMu.Unlock()
}

// ClearSkillCaches drops all cached skill files (mirrors `clearSkillCaches` in `skill-loader.ts`).
func ClearSkillCaches() {
	skillFileCacheMu.Lock()
	skillFileCache = map[string]cachedSkillEntry{}
	clearers := append([]func(){}, skillCacheClearers...)
	skillFileCacheMu.Unlock()
	for _, fn := range clearers {
		fn()
	}
}

// IsSafeSkillName rejects empty strings, path separators, and traversal segments.
func IsSafeSkillName(skill string) bool {
	return skill != "" && !strings.Contains(skill, "..") && !strings.ContainsAny(skill, "/\\")
}

// SplitSkillFrontmatter splits SKILL.md frontmatter (`---` or `...` anchored to line end/EOF)
// matching `context-engine/skill-loader.ts:35-36`.
func SplitSkillFrontmatter(raw string) (fmYAML, body string, hasFM bool) {
	norm := strings.TrimPrefix(raw, "\uFEFF")
	norm = strings.ReplaceAll(norm, "\r\n", "\n")
	idx := reSkillFrontmatter.FindStringSubmatchIndex(norm)
	if idx == nil {
		return "", norm, false
	}
	return norm[idx[2]:idx[3]], norm[idx[1]:], true
}

func stripSkillFrontmatter(raw string) string {
	_, body, _ := SplitSkillFrontmatter(raw)
	return strings.TrimSpace(body)
}

// readCachedSkillFile caches raw text, stripped body, and parsed `## section` map
// keyed by (path, mtime, size) — matching `skill-loader.ts:74-93` & `skill-text.ts:137-141`.
func readCachedSkillFile(path string) (cachedSkillEntry, bool) {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return cachedSkillEntry{}, false
	}
	mt := fi.ModTime().UnixNano()
	sz := fi.Size()

	skillFileCacheMu.RLock()
	e, ok := skillFileCache[path]
	skillFileCacheMu.RUnlock()
	if ok && e.mtimeNS == mt && e.size == sz {
		return e, true
	}

	rawBytes, err := os.ReadFile(path)
	if err != nil {
		return cachedSkillEntry{}, false
	}
	raw := string(rawBytes)
	body := stripSkillFrontmatter(raw)
	entry := cachedSkillEntry{
		mtimeNS:  mt,
		size:     sz,
		raw:      raw,
		body:     body,
		sections: SkillSections(body),
	}
	skillFileCacheMu.Lock()
	skillFileCache[path] = entry
	skillFileCacheMu.Unlock()
	return entry, true
}

// SkillText resolves `skill#section` placeholders across candidate root directories.
type SkillText struct {
	CandidateRoots func() []string
}

// LoadBody reads `<skill>/SKILL.md` from the highest-priority candidate root
// (workspace -> world shared/skills -> engine shared/skills), strips YAML
// frontmatter, and returns the markdown body.
func (st SkillText) LoadBody(skill string) (string, bool) {
	if skill == "" || strings.Contains(skill, "..") || strings.ContainsAny(skill, "/\\") {
		return "", false
	}
	for _, root := range st.CandidateRoots() {
		if e, ok := readCachedSkillFile(filepath.Join(root, skill, "SKILL.md")); ok {
			body := UnwrapLines(e.body)
			return body, body != ""
		}
	}
	return "", false
}

// LoadRaw reads the raw text of `<skill>/SKILL.md` from the highest-priority root.
func (st SkillText) LoadRaw(skill string) (string, bool) {
	if skill == "" || strings.Contains(skill, "..") || strings.ContainsAny(skill, "/\\") {
		return "", false
	}
	for _, root := range st.CandidateRoots() {
		if e, ok := readCachedSkillFile(filepath.Join(root, skill, "SKILL.md")); ok {
			return e.raw, true
		}
	}
	return "", false
}

// SkillRubric holds the parsed YAML frontmatter rubric of skills like `perception` and `location-judgment`.
type SkillRubric struct {
	Version      string
	Instructions string
	Likelihood   map[string]string
	Questions    map[string]string
}

// LoadRubric extracts `metadata.rubricVersion`, `rubric.instructions`, `rubric.likelihood`,
// and `rubric.questions.<id>.description` from `<skill>/SKILL.md`.
func (st SkillText) LoadRubric(skill string) (SkillRubric, bool) {
	raw, ok := st.LoadRaw(skill)
	if !ok {
		return SkillRubric{}, false
	}
	fmYAML, _, hasFM := SplitSkillFrontmatter(raw)
	if !hasFM {
		return SkillRubric{}, false
	}
	var doc struct {
		Metadata struct {
			RubricVersion any `yaml:"rubricVersion"`
		} `yaml:"metadata"`
		Rubric struct {
			Instructions string            `yaml:"instructions"`
			Likelihood   map[string]string `yaml:"likelihood"`
			Questions    map[string]struct {
				Description string `yaml:"description"`
			} `yaml:"questions"`
		} `yaml:"rubric"`
	}
	if err := yaml.Unmarshal([]byte(fmYAML), &doc); err != nil {
		return SkillRubric{}, false
	}
	out := SkillRubric{
		Instructions: strings.TrimSpace(doc.Rubric.Instructions),
		Likelihood:   make(map[string]string, len(doc.Rubric.Likelihood)),
		Questions:    make(map[string]string, len(doc.Rubric.Questions)),
	}
	if doc.Metadata.RubricVersion != nil {
		out.Version = strings.TrimSpace(fmt.Sprintf("%v", doc.Metadata.RubricVersion))
	}
	for k, v := range doc.Rubric.Likelihood {
		out.Likelihood[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(v)
	}
	for k, q := range doc.Rubric.Questions {
		if d := strings.TrimSpace(q.Description); d != "" {
			out.Questions[strings.TrimSpace(k)] = d
		}
	}
	return out, true
}

// RubricInstructions extracts the YAML frontmatter `rubric.instructions` block
// from skills like `perception` and `location-judgment` via proper YAML parsing.
func (st SkillText) RubricInstructions(skill string) string {
	r, ok := st.LoadRubric(skill)
	if !ok {
		return ""
	}
	return r.Instructions
}

func (st SkillText) Maybe(ref string, values map[string]any) (string, bool, error) {
	skill, section, ok := strings.Cut(ref, "#")
	if !ok || skill == "" || section == "" {
		return "", false, fmt.Errorf(`Skill text needs "skill#section": %s`, ref)
	}
	if !IsSafeSkillName(skill) {
		return "", false, nil
	}
	for _, root := range st.CandidateRoots() {
		e, foundFile := readCachedSkillFile(filepath.Join(root, skill, "SKILL.md"))
		if !foundFile {
			continue
		}
		txt, found := e.sections[section]
		if !found {
			continue
		}
		rendered := rePlaceholder.ReplaceAllStringFunc(txt, func(whole string) string {
			m := rePlaceholder.FindStringSubmatch(whole)
			if v, exists := values[m[1]]; exists {
				return fmt.Sprintf("%v", v)
			}
			return whole
		})
		return strings.TrimSpace(rendered), true, nil
	}
	return "", false, nil
}

var validationOnlyKeys = map[string]bool{
	"$schema": true, "pattern": true, "minLength": true, "maxLength": true,
}

// DescribeTool mirrors `describeTool` in kazusa-ref `skill-text.ts`:
// enriches tool description and parameter descriptions from `kazusa-tools#<name>` / `<name>.<field>`,
// recursing into `properties`, `items`, `anyOf`, and `oneOf`.
func (st SkillText) DescribeTool(name, fallbackDesc string, params map[string]any, values map[string]any) (string, map[string]any) {
	return st.DescribeToolWithAfter(name, fallbackDesc, params, values, nil)
}

// DescribeToolWithAfter adds `after` per-field suffix wording matching `skill-text.ts:218,243-247`.
func (st SkillText) DescribeToolWithAfter(name, fallbackDesc string, params map[string]any, values map[string]any, after map[string]string) (string, map[string]any) {
	desc := fallbackDesc
	if d, ok, err := st.Maybe("kazusa-tools#"+name, values); err == nil && ok {
		desc = d
	}
	if params == nil {
		return desc, nil
	}
	var walk func(node map[string]any, at string) map[string]any
	walk = func(node map[string]any, at string) map[string]any {
		out := make(map[string]any, len(node))
		for k, v := range node {
			if validationOnlyKeys[k] {
				continue
			}
			out[k] = v
		}
		if items, ok := node["items"].(map[string]any); ok {
			out["items"] = walk(items, at)
		}
		for _, unionKey := range []string{"anyOf", "oneOf"} {
			if arr, ok := node[unionKey].([]any); ok {
				next := make([]any, len(arr))
				for i, el := range arr {
					if em, ok := el.(map[string]any); ok {
						next[i] = walk(em, at)
					} else {
						next[i] = el
					}
				}
				out[unionKey] = next
			}
		}
		if props, ok := node["properties"].(map[string]any); ok {
			nextProps := make(map[string]any, len(props))
			for fk, fv := range props {
				fm, ok := fv.(map[string]any)
				if !ok {
					nextProps[fk] = fv
					continue
				}
				ref := at + "." + fk
				described := walk(fm, ref)
				vmap := make(map[string]any, len(values)+1)
				for vk, vv := range values {
					vmap[vk] = vv
				}
				if curDesc, ok := described["description"].(string); ok {
					vmap["data"] = curDesc
				} else {
					vmap["data"] = ""
				}
				if own, found, err := st.Maybe("kazusa-tools#"+ref, vmap); err == nil && found {
					suffix := ""
					if after != nil {
						suffix = after[fk]
					}
					described["description"] = own + suffix
				} else {
					delete(described, "description")
				}
				nextProps[fk] = described
			}
			out["properties"] = nextProps
		}
		return out
	}
	return desc, walk(params, name)
}
