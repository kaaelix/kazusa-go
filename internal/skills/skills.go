package skills

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/core"
	"gopkg.in/yaml.v3"
)

const MaxGroupedSkillScanDepth = 6

var CharacterSkillsRe = regexp.MustCompile(`^[^\\/]+[\\/](?:\.agents[\\/])?skills(?:[\\/]|$)`)

type SkillCopy struct {
	Owner       string `json:"owner"`
	File        string `json:"file"`
	Description string `json:"description"`
}

type SkillMeta struct {
	Name                   string `yaml:"name"`
	Description            string `yaml:"description"`
	DisableModelInvocation bool   `yaml:"disable-model-invocation"`
}

func EngineSkills(extra ...string) map[string]bool {
	out := map[string]bool{
		"task-lifecycle":      true,
		"perception":          true,
		"location-judgment":    true,
		"voice-judgment":       true,
		"story-memory":         true,
		"story-judgment":       true,
		"kazusa-tools":         true,
		"kazusa-results":      true,
		"kazusa-deliveries":   true,
		"picture-description": true,
		"voice-translation":   true,
		"voice-acting":        true,
		"roleplay-conventions": true,
	}
	for _, e := range extra {
		if e != "" {
			out[e] = true
		}
	}
	return out
}

func collectSkills(dir string, depth int, add func(name string, copy SkillCopy)) {
	skillFile := filepath.Join(dir, "SKILL.md")
	if fi, err := os.Stat(skillFile); err == nil {
		if fi.IsDir() {
			return
		}
		b, rerr := os.ReadFile(skillFile)
		if rerr != nil {
			return
		}
		var fm SkillMeta
		if fmYAML, _, hasFM := core.SplitSkillFrontmatter(string(b)); hasFM {
			_ = yaml.Unmarshal([]byte(fmYAML), &fm)
		}
		if !fm.DisableModelInvocation {
			name := fm.Name
			if name == "" {
				name = filepath.Base(dir)
			}
			add(name, SkillCopy{File: skillFile, Description: fm.Description})
		}
		return
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}
	if depth >= MaxGroupedSkillScanDepth {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
			collectSkills(filepath.Join(dir, e.Name()), depth+1, add)
		}
	}
}

// CharacterSkills discovers readable world and per-character skills (`skills/character-skills.ts`).
func CharacterSkills(extraDirs []string, agentIDs []string, engine map[string]bool, workspaceOf func(string) string) map[string][]SkillCopy {
	out := make(map[string][]SkillCopy)
	addFor := func(owner string) func(string, SkillCopy) {
		return func(name string, c SkillCopy) {
			if engine[name] {
				return
			}
			c.Owner = owner
			out[name] = append(out[name], c)
		}
	}
	for _, d := range extraDirs {
		expanded := core.ExpandUserPath(d, os.Getenv)
		if expanded != "" && !filepath.IsAbs(expanded) {
			if abs, err := filepath.Abs(expanded); err == nil {
				expanded = abs
			}
		}
		collectSkills(expanded, 0, addFor("world"))
	}
	sorted := append([]string(nil), agentIDs...)
	sort.Strings(sorted)
	for _, id := range sorted {
		ws := workspaceOf(id)
		if ws == "" {
			continue
		}
		for _, sub := range []string{"skills", filepath.Join(".agents", "skills")} {
			collectSkills(filepath.Join(ws, sub), 0, addFor(id))
		}
	}
	return out
}

// SkillRevision returns a 12-hex SHA-256 hash over skill file paths and descriptions (`skills/character-skills.ts`).
func SkillRevision(name string, copies []SkillCopy, cwd string) string {
	lines := make([]string, len(copies))
	for i, c := range copies {
		rel, err := filepath.Rel(cwd, c.File)
		if err != nil {
			rel = c.File
		}
		lines[i] = rel + "\t" + name + "\t" + c.Description
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:12]
}
