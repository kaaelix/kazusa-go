package location

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/google/uuid"
)

var reH1Heading = regexp.MustCompile(`(?m)^(\s*# +)(.+?)(\s*)$`)

// WithPosition updates `map: { plane: ..., x: ..., y: ... }` in place frontmatter.
func WithPosition(text string, x, y float64, plane string) (string, error) {
	m := reOpeningFM.FindStringSubmatchIndex(text)
	if m == nil {
		return "", fmt.Errorf("place page has no front matter")
	}
	nl := "\n"
	if strings.Contains(text[m[0]:m[1]], "\r\n") {
		nl = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(text[m[2]:m[3]], "\r\n", "\n"), "\n")
	planePart := ""
	if plane != "" {
		pb, _ := json.Marshal(plane)
		planePart = "plane: " + string(pb) + ", "
	}
	mapLine := fmt.Sprintf("map: { %sx: %g, y: %g }", planePart, x, y)
	found := false
	for i, l := range lines {
		if strings.HasPrefix(l, "map:") {
			lines[i] = mapLine
			found = true
			break
		}
	}
	if !found {
		lines = append(lines, mapLine)
	}
	return "---" + nl + strings.Join(lines, nl) + nl + "---" + nl + text[m[1]:], nil
}

// WithName renames a place in frontmatter and updates its H1 heading when it matched the old name.
func WithName(text, oldName, newName string) (string, error) {
	m := reOpeningFM.FindStringSubmatchIndex(text)
	if m == nil {
		return "", fmt.Errorf("place page has no front matter")
	}
	nl := "\n"
	if strings.Contains(text[m[0]:m[1]], "\r\n") {
		nl = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(text[m[2]:m[3]], "\r\n", "\n"), "\n")
	nb, _ := json.Marshal(newName)
	nameLine := "name: " + string(nb)
	found := false
	for i, l := range lines {
		if strings.HasPrefix(l, "name:") {
			lines[i] = nameLine
			found = true
			break
		}
	}
	if !found {
		lines = append(lines, nameLine)
	}
	body := text[m[1]:]
	if loc := reH1Heading.FindStringSubmatchIndex(body); loc != nil && strings.TrimSpace(body[loc[4]:loc[5]]) == strings.TrimSpace(oldName) {
		body = body[:loc[4]] + newName + body[loc[5]:]
	}
	return "---" + nl + strings.Join(lines, nl) + nl + "---" + nl + body, nil
}

// WritePlaceAtomic writes a place page safely using a temp file and atomic rename.
func WritePlaceAtomic(file, content string) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(filepath.Dir(file), "."+filepath.Base(file)+"."+uuid.NewString()+".tmp")
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
