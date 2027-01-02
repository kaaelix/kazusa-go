package contextengine

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/core"
	"gopkg.in/yaml.v3"
)

type SkillFrontmatter struct {
	Name                   string         `yaml:"name"`
	Description            string         `yaml:"description"`
	UserInvocable          bool           `yaml:"user-invocable"`
	DisableModelInvocation bool           `yaml:"disable-model-invocation"`
	Homepage               string         `yaml:"homepage"`
	CommandDispatch        string         `yaml:"command-dispatch"`
	CommandTool            string         `yaml:"command-tool"`
	CommandArgMode         string         `yaml:"command-arg-mode"`
	Metadata               map[string]any `yaml:"metadata"`
	Rubric                 map[string]any `yaml:"rubric"`
}

type SkillDocument struct {
	Frontmatter *SkillFrontmatter
	Body        string
}

// ParseSkillMarkdown parses `SKILL.md` YAML frontmatter (`---` or `...` closing delimiter)
// and unwraps prose-wrapped body lines (`context-engine/skill-loader.ts:35-62`).
func ParseSkillMarkdown(raw string) SkillDocument {
	fmYAML, bodyRaw, hasFM := core.SplitSkillFrontmatter(raw)
	body := core.UnwrapLines(strings.TrimSpace(bodyRaw))
	if !hasFM {
		return SkillDocument{Body: body}
	}
	var fm SkillFrontmatter
	if err := yaml.Unmarshal([]byte(fmYAML), &fm); err != nil {
		return SkillDocument{Body: body}
	}
	if fm.CommandDispatch != "" && fm.CommandDispatch != "tool" {
		return SkillDocument{Body: body}
	}
	if fm.CommandArgMode != "" && fm.CommandArgMode != "raw" {
		return SkillDocument{Body: body}
	}
	return SkillDocument{
		Frontmatter: &fm,
		Body:        body,
	}
}

type cachedSkillDoc struct {
	mtimeNS int64
	size    int64
	doc     SkillDocument
}

// SkillLoader resolves `<name>/SKILL.md` in priority order:
// 1. Character workspace/skills
// 2. World shared/skills
// 3. Builtin default skills dir
type SkillLoader struct {
	WorldDir    string
	DefaultsDir string
	WorkspaceOf func(agentID string) string

	mu    sync.RWMutex
	cache map[string]cachedSkillDoc
}

func NewSkillLoader(worldDir, defaultsDir string, workspaceOf func(string) string) *SkillLoader {
	l := &SkillLoader{
		WorldDir:    worldDir,
		DefaultsDir: defaultsDir,
		WorkspaceOf: workspaceOf,
		cache:       make(map[string]cachedSkillDoc),
	}
	core.RegisterSkillCacheClearer(l.ClearCache)
	return l
}

func (l *SkillLoader) ClearCache() {
	l.mu.Lock()
	l.cache = make(map[string]cachedSkillDoc)
	l.mu.Unlock()
}

func (l *SkillLoader) CandidateRoots(agentID string) []string {
	var roots []string
	seen := make(map[string]bool)
	add := func(r string) {
		if r != "" && !seen[r] {
			seen[r] = true
			roots = append(roots, r)
		}
	}
	if agentID != "" && l.WorkspaceOf != nil {
		if ws := l.WorkspaceOf(agentID); ws != "" {
			add(filepath.Join(ws, "skills"))
		}
	}
	add(l.WorldDir)
	add(l.DefaultsDir)
	return roots
}

func (l *SkillLoader) Load(name, agentID string) (SkillDocument, error) {
	if !core.IsSafeSkillName(name) {
		return SkillDocument{}, fmt.Errorf("invalid skill name %q", name)
	}
	roots := l.CandidateRoots(agentID)
	for _, root := range roots {
		file := filepath.Join(root, name, "SKILL.md")
		fi, err := os.Stat(file)
		if err != nil || fi.IsDir() {
			continue
		}
		mt := fi.ModTime().UnixNano()
		sz := fi.Size()
		l.mu.RLock()
		hit, cached := l.cache[file]
		l.mu.RUnlock()
		if cached && hit.mtimeNS == mt && hit.size == sz {
			return hit.doc, nil
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		parsed := ParseSkillMarkdown(string(raw))
		l.mu.Lock()
		l.cache[file] = cachedSkillDoc{mtimeNS: mt, size: sz, doc: parsed}
		l.mu.Unlock()
		return parsed, nil
	}
	return SkillDocument{}, fmt.Errorf("skill %q not found in %v", name, roots)
}
