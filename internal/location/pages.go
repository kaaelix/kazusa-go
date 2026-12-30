package location

import (
	"regexp"
	"strings"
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

// WithoutLinks mirrors `withoutLinks` in kazusa-ref `location/pages.ts`.
func WithoutLinks(text, id, name string, aliases []string) string {
	refs := map[string]bool{strings.ToLower(id): true}
	for _, a := range aliases {
		refs[strings.ToLower(strings.TrimSpace(a))] = true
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
	headFallback := name
	if strings.ContainsAny(name, `"'\\:#`+"\r\n") {
		headFallback = id
	}
	head := replaceIn(text[:fmEnd], headFallback)
	if fmEnd > 0 {
		// Remove deleted entity references from `known:`/`in:` group maps (`withoutGroups` in `location/pages.ts`).
		esc := regexp.QuoteMeta(id)
		reGrpLine := regexp.MustCompile(`(?m)^[ \t]+"?` + esc + `"?[ \t]*:[ \t]*(?:heard of|knows|close|member)[ \t]*\r?\n?`)
		head = reGrpLine.ReplaceAllString(head, "")
		reGrpFlowFirst := regexp.MustCompile(`(\{\s*)"?` + esc + `"?\s*:\s*(?:heard of|knows|close|member)\s*,\s*`)
		head = reGrpFlowFirst.ReplaceAllString(head, "${1}")
		reGrpFlowRest := regexp.MustCompile(`,\s*"?` + esc + `"?\s*:\s*(?:heard of|knows|close|member)\s*`)
		head = reGrpFlowRest.ReplaceAllString(head, "")
		reGrpFlowOnly := regexp.MustCompile(`(\{\s*)"?` + esc + `"?\s*:\s*(?:heard of|knows|close|member)\s*(\})`)
		head = reGrpFlowOnly.ReplaceAllString(head, "{}")
	}
	return head + replaceIn(text[fmEnd:], name)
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
	reTo := regexp.MustCompile(`^\s*-\s*(?:to:\s*"?` + esc + `"?[ \t]*$|\{\s*to:\s*"?` + esc + `"?\b)`)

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
			}
			continue
		}
		if reTo.MatchString(line) {
			// Skip indented continuation lines belonging to this connection item.
			for i+1 < len(lines) && (strings.HasPrefix(lines[i+1], "    ") || strings.HasPrefix(lines[i+1], "\t")) {
				i++
			}
			continue
		}
		out = append(out, line)
	}
	// If `connections:` lost its last item, turn bare `connections:` into `connections: []`.
	for i := 0; i < len(out); i++ {
		if strings.TrimSpace(out[i]) == "connections:" {
			hasChild := i+1 < len(out) && (strings.HasPrefix(out[i+1], " ") || strings.HasPrefix(out[i+1], "\t"))
			if !hasChild {
				out[i] = "connections: []"
			}
		}
	}
	return "---" + nl + strings.Join(out, nl) + nl + "---" + nl + text[m[1]:]
}
