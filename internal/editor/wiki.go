package editor

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

type WikiEntry struct {
	RelPath string `json:"path"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Kind    string `json:"kind"`
	Summary string `json:"summary"`
}

func safeWikiPath(wikiDir, relPath string) (string, error) {
	if wikiDir == "" {
		return "", fmt.Errorf("wikiDir not configured")
	}
	clean := filepath.Clean(filepath.FromSlash(relPath))
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) || !strings.HasSuffix(clean, ".md") {
		return "", fmt.Errorf("invalid wiki path: %s", relPath)
	}
	absBase, err := filepath.Abs(wikiDir)
	if err != nil {
		return "", err
	}
	absTarget := filepath.Join(absBase, clean)
	if !strings.HasPrefix(absTarget, absBase+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes wiki root")
	}
	return absTarget, nil
}

func ListPages(wikiDir string) ([]WikiEntry, error) {
	if wikiDir == "" {
		return nil, nil
	}
	var out []WikiEntry
	err := filepath.WalkDir(wikiDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return err
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return nil
		}
		rel, _ := filepath.Rel(wikiDir, path)
		p := markdown.ParsePage(string(raw), rel)
		out = append(out, WikiEntry{
			RelPath: filepath.ToSlash(rel),
			ID:      p.ID,
			Name:    p.Name,
			Kind:    p.Kind,
			Summary: p.Summary,
		})
		return nil
	})
	return out, err
}

func ReadPage(wikiDir, relPath string) (string, markdown.Page, error) {
	target, err := safeWikiPath(wikiDir, relPath)
	if err != nil {
		return "", markdown.Page{}, err
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		return "", markdown.Page{}, err
	}
	text := string(raw)
	return text, markdown.ParsePage(text, relPath), nil
}

func SavePage(wikiDir, relPath, content string) (markdown.Page, error) {
	target, err := safeWikiPath(wikiDir, relPath)
	if err != nil {
		return markdown.Page{}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return markdown.Page{}, err
	}
	if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
		return markdown.Page{}, err
	}
	return markdown.ParsePage(content, relPath), nil
}

func SearchPages(wikiDir, query string, limit int) ([]WikiEntry, error) {
	if limit <= 0 {
		limit = 20
	}
	q := strings.ToLower(strings.TrimSpace(query))
	all, err := ListPages(wikiDir)
	if err != nil || q == "" {
		return all, err
	}
	var matched []WikiEntry
	for _, e := range all {
		if strings.Contains(strings.ToLower(e.Name+" "+e.ID+" "+e.Summary+" "+e.RelPath), q) {
			matched = append(matched, e)
			if len(matched) >= limit {
				break
			}
		}
	}
	return matched, nil
}
