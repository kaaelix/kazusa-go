package reposearch

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	skipDirs = map[string]bool{
		"node_modules": true, ".git": true, "dist": true, "build": true, ".next": true,
		"coverage": true, ".turbo": true, ".cache": true, "control-ui-assets": true, "old-worlds": true,
	}
	skipFileRe  = regexp.MustCompile(`^\.env(\..*)?$|\.(pem|key|p12|sqlite\d?|sqlite-(wal|shm)|db|log|lock)$|^\.DS_Store$`)
	secretRe    = regexp.MustCompile(`^\.env(\..*)?$`)
	patchFileRe = regexp.MustCompile(`(?m)^\*\*\* (?:(?:Add|Update|Delete) File|Move to): (.+)$`)
	pathTools   = map[string]bool{"read": true, "write": true, "edit": true, "ls": true, "view_image": true}
)

const (
	maxFileBytes = 2_000_000
	maxLineChars = 240
)

type GuardRefusal struct {
	Result string `json:"result"` // "outside-repository" | "secret-file"
	Path   string `json:"path"`
}

func realish(full string) (string, error) {
	var missing []string
	at := full
	for {
		if _, err := os.Lstat(at); err == nil {
			break
		}
		parent := filepath.Dir(at)
		if parent == at {
			break
		}
		missing = append([]string{filepath.Base(at)}, missing...)
		at = parent
	}
	resolved, err := filepath.EvalSymlinks(at)
	if err != nil {
		return "", err
	}
	for _, m := range missing {
		resolved = filepath.Join(resolved, m)
	}
	return resolved, nil
}

func toolPaths(tool string, params map[string]any) []string {
	if tool == "apply_patch" {
		input, _ := params["input"].(string)
		ms := patchFileRe.FindAllStringSubmatch(input, -1)
		out := make([]string, len(ms))
		for i, m := range ms {
			out[i] = strings.TrimSpace(m[1])
		}
		return out
	}
	if !pathTools[tool] {
		return nil
	}
	var val string
	for _, k := range []string{"path", "file_path", "filePath"} {
		if s, ok := params[k].(string); ok && strings.TrimSpace(s) != "" {
			val = s
			break
		}
	}
	if val == "" {
		if tool == "ls" {
			return []string{"."}
		}
		return nil
	}
	if tool == "view_image" && (strings.HasPrefix(strings.ToLower(val), "http://") || strings.HasPrefix(strings.ToLower(val), "https://") || strings.HasPrefix(strings.ToLower(val), "data:")) {
		return nil
	}
	return []string{val}
}

// Refusal mirrors `refusal` in kazusa-ref `repo-search/guard.ts`.
func Refusal(tool string, params map[string]any, cwd, root string) *GuardRefusal {
	paths := toolPaths(tool, params)
	if len(paths) == 0 {
		return nil
	}
	if strings.TrimSpace(root) == "" {
		return &GuardRefusal{Result: "outside-repository", Path: paths[0]}
	}
	repo, err := filepath.EvalSymlinks(root)
	if err != nil {
		return &GuardRefusal{Result: "outside-repository", Path: paths[0]}
	}
	home, _ := os.UserHomeDir()
	for _, raw := range paths {
		expanded := raw
		if raw == "~" || strings.HasPrefix(raw, "~/") {
			if home == "" {
				return &GuardRefusal{Result: "outside-repository", Path: raw}
			}
			expanded = filepath.Join(home, raw[1:])
		}
		abs := expanded
		if !filepath.IsAbs(expanded) {
			abs = filepath.Join(cwd, expanded)
		}
		full, err := realish(filepath.Clean(abs))
		if err != nil {
			return &GuardRefusal{Result: "outside-repository", Path: raw}
		}
		rel, err := filepath.Rel(repo, full)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
			return &GuardRefusal{Result: "outside-repository", Path: raw}
		}
		if secretRe.MatchString(filepath.Base(full)) {
			return &GuardRefusal{Result: "secret-file", Path: raw}
		}
	}
	return nil
}

// FindRepoRoot climbs upward looking for package.json with name == "kazusa".
func FindRepoRoot(start string) string {
	dir, err := filepath.Abs(start)
	if err != nil {
		return ""
	}
	for {
		pkgPath := filepath.Join(dir, "package.json")
		if b, err := os.ReadFile(pkgPath); err == nil {
			var pkg struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(b, &pkg) == nil && pkg.Name == "kazusa" {
				return dir
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

type GrepOptions struct {
	Pattern    string
	IgnoreCase *bool
	Path       string
	Glob       string
	MaxResults int
}

type GrepMatch struct {
	File string `json:"file"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type GrepResult struct {
	Matches []GrepMatch `json:"matches"`
	Total   int         `json:"total"`
	Files   int         `json:"files"`
}

func globToRegexp(glob string) *regexp.Regexp {
	var b strings.Builder
	b.WriteByte('^')
	runes := []rune(glob)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if c == '*' && i+1 < len(runes) && runes[i+1] == '*' {
			b.WriteString(".*")
			i++
			if i+1 < len(runes) && runes[i+1] == '/' {
				i++
			}
		} else if c == '*' {
			b.WriteString("[^/]*")
		} else if c == '?' {
			b.WriteString("[^/]")
		} else {
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteByte('$')
	return regexp.MustCompile(b.String())
}

// GrepRepo mirrors `grepRepo` in kazusa-ref `repo-search/search.ts`.
func GrepRepo(root, from string, opts GrepOptions) (GrepResult, error) {
	sub := opts.Path
	if sub == "" {
		sub = "."
	}
	start := sub
	if !filepath.IsAbs(start) {
		start = filepath.Join(from, sub)
	}
	start = filepath.Clean(start)
	relRoot, err := filepath.Rel(root, start)
	if err != nil || relRoot == ".." || strings.HasPrefix(relRoot, ".."+string(os.PathSeparator)) || filepath.IsAbs(relRoot) {
		return GrepResult{}, fmt.Errorf("path must stay inside the Kazusa repository.")
	}
	info, err := os.Stat(start)
	if err != nil {
		return GrepResult{}, fmt.Errorf("Nothing at %s.", opts.Path)
	}
	prefix := "(?i)"
	if opts.IgnoreCase != nil && !*opts.IgnoreCase {
		prefix = ""
	}
	re, err := regexp.Compile(prefix + opts.Pattern)
	if err != nil {
		re = regexp.MustCompile(prefix + regexp.QuoteMeta(opts.Pattern))
	}
	var globRe *regexp.Regexp
	hasSlash := strings.Contains(opts.Glob, "/")
	if opts.Glob != "" {
		globRe = globToRegexp(opts.Glob)
	}
	limit := opts.MaxResults
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}

	var files []string
	if !info.IsDir() {
		if !skipFileRe.MatchString(filepath.Base(start)) {
			r, _ := filepath.Rel(from, start)
			files = append(files, filepath.ToSlash(r))
		}
	} else {
		_ = filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				if skipDirs[d.Name()] {
					return filepath.SkipDir
				}
				return nil
			}
			if skipFileRe.MatchString(d.Name()) {
				return nil
			}
			r, _ := filepath.Rel(from, p)
			files = append(files, filepath.ToSlash(r))
			return nil
		})
	}
	sort.Strings(files)

	var filtered []string
	for _, f := range files {
		if globRe == nil {
			filtered = append(filtered, f)
			continue
		}
		target := f
		if !hasSlash {
			target = filepath.Base(f)
		}
		if globRe.MatchString(target) {
			filtered = append(filtered, f)
		}
	}

	res := GrepResult{Files: len(filtered)}
	for _, f := range filtered {
		full := filepath.Join(from, filepath.FromSlash(f))
		fi, err := os.Stat(full)
		if err != nil || fi.Size() > maxFileBytes {
			continue
		}
		data, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		probe := data
		if len(probe) > 8000 {
			probe = probe[:8000]
		}
		if bytes.IndexByte(probe, 0) >= 0 {
			continue
		}
		for i, line := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			sample := line
			if r := []rune(sample); len(r) > 2000 {
				sample = string(r[:2000])
			}
			if !re.MatchString(sample) {
				continue
			}
			res.Total++
			if len(res.Matches) < limit {
				txt := strings.TrimSpace(line)
				if r := []rune(txt); len(r) > maxLineChars {
					txt = string(r[:maxLineChars])
				}
				res.Matches = append(res.Matches, GrepMatch{File: f, Line: i + 1, Text: txt})
			}
		}
	}
	return res, nil
}
