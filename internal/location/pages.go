package location

import (
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

var rePlaceID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
var reOpeningFM = regexp.MustCompile(`^---\r?\n([\s\S]*?)\r?\n---(?:\r?\n|$)`)
var reWikiLink = regexp.MustCompile(`\[\[([^\[\]|]+)(?:\|([^\[\]]*))?\]\]`)

func IsValidPlaceID(id string) bool {
	return rePlaceID.MatchString(id)
}

// RenamedText mirrors `renamedText` in kazusa-ref `location/pages.ts`: renames ids across frontmatter, links, and group refs.
func RenamedText(text string, renames map[string]string) string {
	next := text
	for from, to := range renames {
		esc := regexp.QuoteMeta(from)
		reField := regexp.MustCompile(`(?m)^(\s*(?:-\s+)?(?:place_id|parent|home|to):\s*)"?` + esc + `"?[ \t]*$`)
		next = reField.ReplaceAllString(next, "${1}"+to)

		reFlow := regexp.MustCompile(`(\{\s*to:\s*)"?` + esc + `"?(\s*,)`)
		next = reFlow.ReplaceAllString(next, "${1}"+to+"${2}")

		reEntity := regexp.MustCompile(`\bentity\.place\.` + esc + `\b`)
		next = reEntity.ReplaceAllString(next, "entity.place."+to)

		reLink := regexp.MustCompile(`\[\[` + esc + `(\s*(?:\|[^\]]*)?\]\])`)
		next = reLink.ReplaceAllString(next, "[["+to+"${1}")

		reGrpLine := regexp.MustCompile(`(?m)^(\s+)"?` + esc + `"?(\s*:\s*(?:heard of|knows|close|member)\s*)$`)
		next = reGrpLine.ReplaceAllString(next, "${1}"+to+"${2}")

		reGrpFlow := regexp.MustCompile(`([{,]\s*)"?` + esc + `"?(\s*:\s*(?:heard of|knows|close|member)\s*[,}])`)
		next = reGrpFlow.ReplaceAllString(next, "${1}"+to+"${2}")
	}
	return next
}

// withoutGroups removes `refs` (lowercased) from top-level `known` and `in` frontmatter fields
// using YAML parsing (`withoutGroups` in kazusa-ref `location/pages.ts:84-131`).
// Fields left empty are removed so they don't read as null. Unrelated lines are preserved.
func withoutGroups(opening string, refs map[string]bool) string {
	if opening == "" || len(refs) == 0 {
		return opening
	}
	m := reOpeningFM.FindStringSubmatchIndex(opening)
	if m == nil {
		return opening
	}
	yamlRaw := opening[m[2]:m[3]]
	// Fast path: skip full YAML parse unless an escape sequence or ref substring is present.
	lower := strings.ToLower(yamlRaw)
	if !strings.Contains(yamlRaw, "\\") {
		hit := false
		for ref := range refs {
			if ref != "" && strings.Contains(lower, ref) {
				hit = true
				break
			}
		}
		if !hit {
			return opening
		}
	}
	var parsed any
	if err := yaml.Unmarshal([]byte(yamlRaw), &parsed); err != nil {
		return opening
	}
	topMap, ok := parsed.(map[string]any)
	if !ok {
		return opening
	}
	nl := "\n"
	if strings.Contains(opening[m[0]:m[1]], "\r\n") {
		nl = "\r\n"
	}
	front := strings.Split(strings.ReplaceAll(yamlRaw, "\r\n", "\n"), "\n")
	changed := false
	reTopField := regexp.MustCompile(`^(known|in):(?:\s|$)`)
	reContinuation := regexp.MustCompile(`^(\s+\S|-(\s|$))`)
	gone := func(v string) bool {
		return refs[strings.ToLower(strings.TrimSpace(v))]
	}
	// Scan top-level keys from bottom to top so earlier line indices remain stable.
	for i := len(front) - 1; i >= 0; i-- {
		sub := reTopField.FindStringSubmatch(front[i])
		if len(sub) < 2 {
			continue
		}
		key := sub[1]
		val, exists := topMap[key]
		if !exists {
			continue
		}
		var kept any
		all, left := 0, 0
		switch typed := val.(type) {
		case string:
			parts := strings.Split(typed, ",")
			var rest []string
			for _, p := range parts {
				if !gone(p) {
					rest = append(rest, p)
				}
			}
			all, left = len(parts), len(rest)
			kept = strings.TrimSpace(strings.Join(rest, ","))
		case []any:
			var rest []any
			for _, item := range typed {
				if !gone(strings.TrimSpace(fmtYAMLItem(item))) {
					rest = append(rest, item)
				}
			}
			all, left = len(typed), len(rest)
			kept = rest
		case map[string]any:
			rest := make(map[string]any, len(typed))
			for k, v := range typed {
				if !gone(k) {
					rest[k] = v
				}
			}
			all, left = len(typed), len(rest)
			kept = rest
		default:
			continue
		}
		if left == all {
			continue
		}
		end := i + 1
		for end < len(front) && reContinuation.MatchString(front[end]) {
			end++
		}
		var repl []string
		if left > 0 {
			b, err := yaml.Marshal(map[string]any{key: kept})
			if err != nil {
				return opening
			}
			repl = strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		}
		nextFront := make([]string, 0, len(front)-(end-i)+len(repl))
		nextFront = append(nextFront, front[:i]...)
		nextFront = append(nextFront, repl...)
		nextFront = append(nextFront, front[end:]...)
		front = nextFront
		changed = true
	}
	if !changed {
		return opening
	}
	// Strip trailing blank lines introduced when the last field is removed.
	for len(front) > 0 && strings.TrimSpace(front[len(front)-1]) == "" {
		front = front[:len(front)-1]
	}
	if len(front) == 0 {
		// `---` twice with nothing between reads as text (`pages.ts:129`).
		return ""
	}
	nextYAML := strings.Join(front, "\n")
	var check any
	if err := yaml.Unmarshal([]byte(nextYAML), &check); err != nil {
		return opening
	}
	if _, ok := check.(map[string]any); !ok {
		return opening
	}
	return opening[:m[2]] + strings.Join(front, nl) + opening[m[3]:]
}

func fmtYAMLItem(v any) string {
	switch s := v.(type) {
	case string:
		return s
	default:
		b, err := yaml.Marshal(v)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
}

// WithoutLinks mirrors `withoutLinks` in kazusa-ref `location/pages.ts:138-163`.
func WithoutLinks(text, id, name string, aliases []string) string {
	refs := map[string]bool{strings.ToLower(id): true}
	for _, a := range aliases {
		if trimmed := strings.ToLower(strings.TrimSpace(a)); trimmed != "" {
			refs[trimmed] = true
		}
	}
	replaceIn := func(part, fallback string) string {
		return reWikiLink.ReplaceAllStringFunc(part, func(full string) string {
			sub := reWikiLink.FindStringSubmatch(full)
			if len(sub) < 2 {
				return full
			}
			ref := strings.ToLower(strings.TrimSpace(sub[1]))
			if !refs[ref] {
				return full
			}
			if len(sub) >= 3 && strings.TrimSpace(sub[2]) != "" {
				return strings.TrimSpace(sub[2])
			}
			return fallback
		})
	}
	fmEnd := 0
	if loc := reOpeningFM.FindStringIndex(text); loc != nil {
		fmEnd = loc[1]
	}
	// `everyone` in `known`/`in` is the whole world, whatever a page is called (`pages.ts:155-156`).
	groups := make(map[string]bool, len(refs))
	for ref := range refs {
		if ref != "everyone" {
			groups[ref] = true
		}
	}
	head := text[:fmEnd]
	if fmEnd > 0 {
		head = withoutGroups(head, groups)
	}
	headFallback := name
	if strings.ContainsAny(name, `"'\\:#`+"\r\n") {
		headFallback = id
	}
	return replaceIn(head, headFallback) + replaceIn(text[fmEnd:], name)
}

// WithoutPlace reparents child places/homes and drops connections pointing to removed place `id`.
func WithoutPlace(text, id, parent string) string {
	m := reOpeningFM.FindStringSubmatchIndex(text)
	if m == nil {
		return text
	}
	nl := "\n"
	if strings.Contains(text[m[0]:m[1]], "\r\n") {
		nl = "\r\n"
	}
	lines := strings.Split(strings.ReplaceAll(text[m[2]:m[3]], "\r\n", "\n"), "\n")
	esc := regexp.QuoteMeta(id)
	reParent := regexp.MustCompile(`^parent:\s*"?` + esc + `"?[ \t]*$`)
	reHome := regexp.MustCompile(`^home:\s*"?` + esc + `"?[ \t]*$`)
	reToBlock := regexp.MustCompile(`^(\s*)-\s*to:\s*"?` + esc + `"?[ \t]*$`)
	reToFlow := regexp.MustCompile(`^\s*-\s*\{\s*to:\s*"?` + esc + `"?\s*,`)

	var out []string
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if reParent.MatchString(line) {
			if parent != "" {
				out = append(out, "parent: "+parent)
			}
			continue
		}
		if reHome.MatchString(line) {
			if parent != "" {
				out = append(out, "home: "+parent)
			} else {
				out = append(out, line)
			}
			continue
		}
		if reToFlow.MatchString(line) {
			continue
		}
		if mBlk := reToBlock.FindStringSubmatch(line); len(mBlk) == 2 {
			baseIndent := len(mBlk[1])
			// Skip subsequent non-blank lines indented strictly more than `- to:`.
			for i+1 < len(lines) {
				nxt := lines[i+1]
				if strings.TrimSpace(nxt) == "" {
					i++
					continue
				}
				if len(nxt)-len(strings.TrimLeft(nxt, " \t")) > baseIndent {
					i++
					continue
				}
				break
			}
			continue
		}
		out = append(out, line)
	}
	// If top-level `connections:` lost its last item, turn bare `connections:` into `connections: []`.
	for i := 0; i < len(out); i++ {
		trimmedRight := strings.TrimRight(out[i], " \t")
		if trimmedRight == "connections:" {
			hasChild := i+1 < len(out) && strings.HasPrefix(strings.TrimLeft(out[i+1], " \t"), "-") && len(out[i+1]) > len(strings.TrimLeft(out[i+1], " \t"))
			if !hasChild {
				out[i] = "connections: []"
			}
		}
	}
	return "---" + nl + strings.Join(out, nl) + nl + "---" + nl + text[m[1]:]
}
