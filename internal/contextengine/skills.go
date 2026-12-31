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
// and unwraps prose-wrapped body lines (`context-engine/skill-loader.ts`).
func ParseSkillMarkdown(raw string) SkillDocument {
	norm := strings.TrimPrefix(raw, "\uFEFF")
	norm = strings.ReplaceAll(norm, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return SkillDocument{Body: core.UnwrapLines(strings.TrimSpace(norm))}
	}
	rest := norm[4:]
	end := strings.Index(rest, "\n---\n")
	delimLen := 5
	if dot := strings.Index(rest, "\n...\n"); dot >= 0 && (end < 0 || dot < end) {
		end = dot
	}
	if end < 0 {
		return SkillDocument{Body: core.UnwrapLines(strings.TrimSpace(norm))}
	}
	var fm SkillFrontmatter
	body := core.UnwrapLines(strings.TrimSpace(rest[end+delimLen:]))
	if err := yaml.Unmarshal([]byte(rest[:end]), &fm); err != nil {
		return SkillDocument{Body: body}
	}
	return SkillDocument{
		Frontmatter: &fm,
		Body:        body,
	}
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
	cache map[string]*SkillDocument
}

func NewSkillLoader(worldDir, defaultsDir string, workspaceOf func(string) string) *SkillLoader {
	return &SkillLoader{
		WorldDir:    worldDir,
		DefaultsDir: defaultsDir,
		WorkspaceOf: workspaceOf,
		cache:       make(map[string]*SkillDocument),
	}
}

func (l *SkillLoader) ClearCache() {
	l.mu.Lock()
	l.cache = make(map[string]*SkillDocument)
	l.mu.Unlock()
}

func (l *SkillLoader) CandidateRoots(agentID string) []string {
	var roots []string
	if agentID != "" && l.WorkspaceOf != nil {
		if ws := l.WorkspaceOf(agentID); ws != "" {
			roots = append(roots, filepath.Join(ws, "skills"))
		}
	}
	if l.WorldDir != "" {
		roots = append(roots, l.WorldDir)
	}
	if l.DefaultsDir != "" {
		roots = append(roots, l.DefaultsDir)
	}
	return roots
}

func (l *SkillLoader) Load(name, agentID string) (SkillDocument, error) {
	for _, root := range l.CandidateRoots(agentID) {
		file := filepath.Join(root, name, "SKILL.md")
		l.mu.RLock()
		doc, cached := l.cache[file]
		l.mu.RUnlock()
		if cached {
			if doc != nil {
				return *doc, nil
			}
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			l.mu.Lock()
			l.cache[file] = nil
			l.mu.Unlock()
			continue
		}
		parsed := ParseSkillMarkdown(string(raw))
		l.mu.Lock()
		l.cache[file] = &parsed
		l.mu.Unlock()
		return parsed, nil
	}
	return SkillDocument{}, fmt.Errorf("skill %q not found", name)
}
