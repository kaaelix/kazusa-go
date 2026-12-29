package markdown

import (
	"strings"

	"gopkg.in/yaml.v3"
)

// ReadFrontmatter mirrors `readFrontmatter` in kazusa-ref `markdown/frontmatter.ts`.
// Parses YAML frontmatter into T (falling back to zero-value T on missing/invalid YAML)
// and returns the trimmed body verbatim.
func ReadFrontmatter[T any](text string) (T, string, error) {
	var data T
	m := openingRe.FindStringSubmatchIndex(text)
	if m == nil {
		return data, strings.TrimSpace(text), nil
	}
	rawYAML := text[m[2]:m[3]]
	body := strings.TrimSpace(text[m[1]:])
	if err := yaml.Unmarshal([]byte(rawYAML), &data); err != nil {
		var zero T
		return zero, body, nil
	}
	return data, body, nil
}
