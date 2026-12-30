package worldupdate

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type Owner string

const (
	OwnerWorld    Owner = "world"
	OwnerPersonal Owner = "personal"
)

type MergePolicy struct {
	Owner  Owner
	Layout string // "keep" | "reset"
}

type Part struct {
	Key   string
	Value string
	Raw   string
}

type Doc struct {
	Front []Part
	Body  []Part
}

type PartConflict struct {
	Part     string `json:"part"`
	Base     string `json:"base,omitempty"`
	Template string `json:"template,omitempty"`
	Live     string `json:"live,omitempty"`
}

type MergeResult struct {
	Text       string         `json:"text"`
	Conflicts  []PartConflict `json:"conflicts"`
	KeptTheirs int            `json:"keptTheirs"`
}

var (
	reFMBlock   = regexp.MustCompile(`^---\r?\n([\s\S]*?)\r?\n---[ \t]*(?:\r?\n|$)`)
	reFMKeyLine = regexp.MustCompile(`^([A-Za-z_][\w-]*):`)
	reSpaces    = regexp.MustCompile(`\s+`)
	unionParts  = map[string]bool{"section:notes": true, "section:history": true}
)

func collapseSpaces(s string) string {
	return strings.TrimSpace(reSpaces.ReplaceAllString(s, " "))
}

func yamlKeyValue(raw string) string {
	var parsed any
	if err := yaml.Unmarshal([]byte(raw), &parsed); err != nil {
		return collapseSpaces(raw)
	}
	b, err := json.Marshal(parsed)
	if err != nil {
		return collapseSpaces(raw)
	}
	return string(b)
}

// ParseDoc mirrors `parseDoc` in kazusa-ref `world-update/parts.ts:41-99` 1:1.
func ParseDoc(text string) Doc {
	norm := strings.ReplaceAll(text, "\r\n", "\n")
	var doc Doc
	bodyText := norm
	if m := reFMBlock.FindStringSubmatchIndex(norm); m != nil {
		fm := norm[m[2]:m[3]]
		type fmGroup struct {
			key   string
			lines []string
		}
		var groups []fmGroup
		for _, line := range strings.Split(fm, "\n") {
			if km := reFMKeyLine.FindStringSubmatch(line); km != nil {
				groups = append(groups, fmGroup{key: km[1], lines: []string{line}})
			} else if len(groups) == 0 {
				groups = append(groups, fmGroup{key: "", lines: []string{line}})
			} else {
				groups[len(groups)-1].lines = append(groups[len(groups)-1].lines, line)
			}
		}
		for _, g := range groups {
			raw := strings.TrimRight(strings.Join(g.lines, "\n"), " \t\n")
			if strings.TrimSpace(raw) == "" {
				continue
			}
			doc.Front = append(doc.Front, Part{
				Key:   "fm:" + g.key,
				Raw:   raw,
				Value: yamlKeyValue(raw),
			})
		}
		bodyText = norm[m[1]:]
	}

	lines := strings.Split(bodyText, "\n")
	idx := 0
	for idx < len(lines) && strings.TrimSpace(lines[idx]) == "" {
		idx++
	}
	if idx < len(lines) && strings.HasPrefix(lines[idx], "# ") {
		doc.Body = append(doc.Body, Part{
			Key:   "title",
			Raw:   lines[idx],
			Value: collapseSpaces(lines[idx]),
		})
		idx++
	}
	seen := make(map[string]int)
	curKey := "lead"
	var curBuf []string
	flush := func() {
		raw := strings.TrimSpace(strings.Join(curBuf, "\n"))
		if raw != "" {
			doc.Body = append(doc.Body, Part{Key: curKey, Value: collapseSpaces(raw), Raw: raw})
		}
		curBuf = nil
	}
	for ; idx < len(lines); idx++ {
		l := lines[idx]
		if strings.HasPrefix(l, "## ") && len(strings.TrimSpace(l[3:])) > 0 {
			flush()
			title := strings.ToLower(collapseSpaces(l[3:]))
			seen[title]++
			key := "section:" + title
			if seen[title] > 1 {
				key = fmt.Sprintf("%s#%d", key, seen[title])
			}
			curKey = key
			curBuf = append(curBuf, l)
		} else {
			curBuf = append(curBuf, l)
		}
	}
	flush()
	return doc
}

func RenderDoc(doc Doc) string {
	var b strings.Builder
	if len(doc.Front) > 0 {
		b.WriteString("---\n")
		for _, p := range doc.Front {
			b.WriteString(p.Raw)
			b.WriteByte('\n')
		}
		if len(doc.Body) > 0 {
			b.WriteString("---\n\n")
		} else {
			b.WriteString("---\n")
			return b.String()
		}
	}
	for i, p := range doc.Body {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(p.Raw)
	}
	b.WriteByte('\n')
	return b.String()
}

func sectionBulletLines(p Part) (header string, items []string) {
	lines := strings.Split(p.Raw, "\n")
	if len(lines) > 0 && strings.HasPrefix(lines[0], "## ") {
		header = lines[0]
		lines = lines[1:]
	}
	for _, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			items = append(items, t)
		}
	}
	return header, items
}

func unionMerge(base, tmpl, live *Part) *Part {
	if live == nil {
		return tmpl
	}
	if tmpl == nil {
		return live
	}
	oldSet := make(map[string]bool)
	if base != nil {
		_, bl := sectionBulletLines(*base)
		for _, l := range bl {
			oldSet[l] = true
		}
	}
	header, mine := sectionBulletLines(*live)
	mineSet := make(map[string]bool, len(mine))
	for _, l := range mine {
		mineSet[l] = true
	}
	_, theirLines := sectionBulletLines(*tmpl)
	var added []string
	for _, l := range theirLines {
		if !oldSet[l] && !mineSet[l] {
			added = append(added, l)
		}
	}
	if len(added) == 0 {
		return live
	}
	all := append(added, mine...)
	raw := strings.Join(all, "\n")
	if header != "" {
		raw = header + "\n\n" + raw
	}
	return &Part{Key: live.Key, Value: raw, Raw: raw}
}

func mergeParts(base, tmpl, live []Part, policy MergePolicy, conflicts *[]PartConflict, keptTheirs *int) []Part {
	toMap := func(ps []Part) map[string]*Part {
		m := make(map[string]*Part, len(ps))
		for i := range ps {
			m[ps[i].Key] = &ps[i]
		}
		return m
	}
	bm, tm, lm := toMap(base), toMap(tmpl), toMap(live)
	// Matches kazusa-ref `world-update/merge.ts:63-75`: creator's order, with each
	// play-only part spliced right after the part it follows in live (or at index 0).
	keys := make([]string, 0, len(tmpl)+len(live))
	for _, p := range tmpl {
		keys = append(keys, p.Key)
	}
	prev := ""
	hasPrev := false
	for _, p := range live {
		if _, inTmpl := tm[p.Key]; !inTmpl {
			idx := 0
			if hasPrev {
				for i, k := range keys {
					if k == prev {
						idx = i + 1
						break
					}
				}
			}
			keys = append(keys, "")
			copy(keys[idx+1:], keys[idx:])
			keys[idx] = p.Key
		}
		prev = p.Key
		hasPrev = true
	}

	same := func(a, b *Part) bool {
		if a == nil && b == nil {
			return true
		}
		if a == nil || b == nil {
			return false
		}
		return a.Value == b.Value
	}

	var out []Part
	for _, k := range keys {
		bp, tp, lp := bm[k], tm[k], lm[k]
		var chosen *Part
		switch {
		case unionParts[k]:
			chosen = unionMerge(bp, tp, lp)
		case k == "fm:map" && policy.Owner == OwnerWorld:
			if policy.Layout == "reset" || same(lp, bp) {
				chosen = tp
			} else if lp != nil {
				chosen = lp
			} else {
				chosen = tp
			}
		case k == "fm:name" && policy.Owner == OwnerPersonal:
			if tp != nil {
				chosen = tp
			} else {
				chosen = lp
			}
		case same(lp, bp):
			chosen = tp
		case same(tp, bp) || same(tp, lp):
			chosen = lp
		case policy.Owner == OwnerPersonal && strings.HasPrefix(k, "fm:"):
			chosen = lp
			*keptTheirs++
		default:
			if lp != nil {
				chosen = lp
			} else {
				chosen = tp
			}
			c := PartConflict{Part: k}
			if bp != nil {
				c.Base = bp.Raw
			}
			if tp != nil {
				c.Template = tp.Raw
			}
			if lp != nil {
				c.Live = lp.Raw
			}
			*conflicts = append(*conflicts, c)
		}
		if chosen != nil {
			out = append(out, *chosen)
		}
	}
	return out
}

// MergeMarkdown is a 1:1 port of `mergeMarkdown` in kazusa-ref `world-update/merge.ts`.
func MergeMarkdown(base *string, tmpl, live string, policy MergePolicy) MergeResult {
	var bd Doc
	if base != nil {
		bd = ParseDoc(*base)
	}
	td, ld := ParseDoc(tmpl), ParseDoc(live)
	var conflicts []PartConflict
	kept := 0
	front := mergeParts(bd.Front, td.Front, ld.Front, policy, &conflicts, &kept)
	body := mergeParts(bd.Body, td.Body, ld.Body, policy, &conflicts, &kept)
	return MergeResult{
		Text:       RenderDoc(Doc{Front: front, Body: body}),
		Conflicts:  conflicts,
		KeptTheirs: kept,
	}
}

// SameMarkdown mirrors `sameMarkdown` in kazusa-ref `world-update/merge.ts`.
func SameMarkdown(a, b string, ignore ...string) bool {
	ign := make(map[string]bool, len(ignore))
	for _, k := range ignore {
		ign[k] = true
	}
	sig := func(text string) string {
		doc := ParseDoc(text)
		var parts []string
		for _, p := range append(append([]Part(nil), doc.Front...), doc.Body...) {
			if !ign[p.Key] {
				parts = append(parts, p.Key+"="+p.Value)
			}
		}
		return strings.Join(parts, "\n")
	}
	return sig(a) == sig(b)
}
