package memory

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"gopkg.in/yaml.v3"
)

// PageSpot identifies where a page lives for form editing (`memory/form.ts`).
type PageSpot struct {
	ID       string
	Kind     string // "person" | "concept" | "day"
	Personal bool
}

// FormGroupEntry mirrors one `{ ref, level }` entry in `known` / `in`.
type FormGroupEntry struct {
	Ref   string         `json:"ref"`
	Level markdown.Level `json:"level"`
}

// FormRoute mirrors one connection route entry on a place page.
type FormRoute struct {
	To   string         `json:"to" yaml:"to"`
	Ways []markdown.Way `json:"ways" yaml:"ways"`
	Note string         `json:"note,omitempty" yaml:"note,omitempty"`
}

// FormOtherField represents an author-owned frontmatter field not managed by the form.
type FormOtherField struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// WikiPageFormFields mirrors `WikiPageFormFields` in kazusa-ref `memory/form.ts`.
type WikiPageFormFields struct {
	Name         string           `json:"name,omitempty"`
	Aliases      []string         `json:"aliases"`
	Summary      string           `json:"summary,omitempty"`
	Groups       []FormGroupEntry `json:"groups"`
	In           []FormGroupEntry `json:"in,omitempty"`
	Group        bool             `json:"group,omitempty"`
	Home         string           `json:"home,omitempty"`
	Relation     string           `json:"relation,omitempty"`
	Place        bool             `json:"place,omitempty"`
	Parent       string           `json:"parent,omitempty"`
	Backdrop     string           `json:"backdrop,omitempty"`
	EntryMinutes *float64         `json:"entryMinutes,omitempty"`
	Connections  []FormRoute      `json:"connections,omitempty"`
}

// WikiPageForm mirrors `WikiPageForm` in kazusa-ref `memory/form.ts`.
type WikiPageForm struct {
	Fields WikiPageFormFields `json:"fields"`
	Kept   []string           `json:"kept"`
	Other  []FormOtherField   `json:"other"`
	Lead   string             `json:"lead"`
	Close  string             `json:"close"`
	Only   string             `json:"only"`
}

var (
	formPlaceFields = map[string]bool{
		"place_id":      true,
		"parent":        true,
		"backdrop":      true,
		"entry_minutes": true,
		"connections":   true,
		"map":           true,
	}
	formKeptKeys = map[string]bool{
		"seen":     true,
		"touched":  true,
		"said":     true,
		"date":     true,
		"strength": true,
		"peer_id":  true,
		"friends":  true,
		"learned":  true,
		"groups":   true,
		"renown":   true,
		"known_by": true,
	}
	reFormFence   = regexp.MustCompile(`^(?:` + "```" + `|~~~)`)
	reFormH2      = regexp.MustCompile(`^## +(.+?)\s*$`)
	reFormH1      = regexp.MustCompile(`(?m)^\s*# +(.+?)\s*$`)
	reFormKnownBy = regexp.MustCompile(`(?i)^Known by:\s*(.+)$`)
	reFormBlank   = regexp.MustCompile(`\r?\n\s*\r?\n`)
	reFormWS      = regexp.MustCompile(`\s+`)
	reFormSlug    = regexp.MustCompile(`[_-]+`)
)

const (
	untitledClose = "About"
	untitledOnly  = "Inner voice"
)

func formKeys(spot PageSpot) []string {
	if spot.Personal {
		return []string{"name", "aliases", "summary", "relation"}
	}
	common := []string{"name", "aliases", "summary", "known"}
	if spot.Kind == "person" {
		return append(common, "in", "home")
	}
	if spot.Kind == "concept" {
		return append(common, "group", "place_id", "parent", "backdrop", "entry_minutes", "connections", "map")
	}
	return []string{"name", "summary"}
}

func containsKey(list []string, k string) bool {
	for _, s := range list {
		if s == k {
			return true
		}
	}
	return false
}

func hasOwnVoice(spot PageSpot) bool {
	return spot.Kind == "person" && !spot.Personal
}

func asStringList(v any) []string {
	var out []string
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			if t := strings.TrimSpace(fmt.Sprintf("%v", item)); t != "" {
				out = append(out, t)
			}
		}
	case string:
		for _, part := range strings.Split(x, ",") {
			if t := strings.TrimSpace(part); t != "" {
				out = append(out, t)
			}
		}
	}
	if out == nil {
		return []string{}
	}
	return out
}

func asTextVal(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case int, int64, float64:
		return strings.TrimSpace(fmt.Sprintf("%v", x))
	}
	return ""
}

func parseFormLevel(v any) markdown.Level {
	if s, ok := v.(string); ok {
		l := strings.ToLower(strings.TrimSpace(s))
		switch l {
		case "heard of", "associate":
			return markdown.LevelHeardOf
		case "knows", "member":
			return markdown.LevelKnows
		case "close", "close member", "know well":
			return markdown.LevelClose
		}
	}
	return markdown.LevelKnows
}

func formGroupsOf(v any) []FormGroupEntry {
	if m, ok := v.(map[string]any); ok {
		out := make([]FormGroupEntry, 0, len(m))
		for ref, how := range m {
			r := strings.TrimSpace(ref)
			if strings.EqualFold(r, markdown.EveryoneRef) {
				r = markdown.EveryoneRef
			}
			out = append(out, FormGroupEntry{Ref: r, Level: parseFormLevel(how)})
		}
		return out
	}
	list := asStringList(v)
	out := make([]FormGroupEntry, len(list))
	for i, r := range list {
		out[i] = FormGroupEntry{Ref: r, Level: markdown.LevelKnows}
	}
	return out
}

func formRoutesOf(v any) []FormRoute {
	list, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []FormRoute
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		to, _ := m["to"].(string)
		to = strings.TrimSpace(to)
		rawWays, _ := m["ways"].([]any)
		var ways []markdown.Way
		for _, rw := range rawWays {
			wm, ok := rw.(map[string]any)
			if !ok {
				continue
			}
			by, _ := wm["by"].(string)
			by = strings.TrimSpace(by)
			var mins float64
			var okM bool
			switch mv := wm["minutes"].(type) {
			case int:
				mins, okM = float64(mv), true
			case int64:
				mins, okM = float64(mv), true
			case float64:
				mins, okM = mv, true
			}
			if by != "" && okM && mins >= 0 {
				ways = append(ways, markdown.Way{By: by, Minutes: mins})
			}
		}
		if to == "" || len(ways) == 0 {
			continue
		}
		note, _ := m["note"].(string)
		out = append(out, FormRoute{To: to, Ways: ways, Note: strings.TrimSpace(note)})
	}
	return out
}

func displayFormValue(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if list, ok := v.([]any); ok {
		parts := make([]string, len(list))
		for i, item := range list {
			parts[i] = displayFormValue(item)
		}
		return strings.Join(parts, ", ")
	}
	b, _ := yaml.Marshal(v)
	return strings.TrimSpace(string(b))
}

func formFrontOf(text string) (map[string]any, int) {
	loc := reOpeningFM.FindStringSubmatchIndex(text)
	if loc == nil {
		return map[string]any{}, 0
	}
	if loc[2] < 0 || loc[3] < 0 {
		return map[string]any{}, loc[1]
	}
	var m map[string]any
	if err := yaml.Unmarshal([]byte(text[loc[2]:loc[3]]), &m); err != nil || m == nil {
		return map[string]any{}, loc[1]
	}
	return m, loc[1]
}

type formTopic struct {
	title string
	text  string
}

func formTopicsOf(md string) (head string, topics []formTopic) {
	type block struct {
		title string
		lines []string
	}
	blocks := []block{{}}
	fenced := false
	for _, line := range strings.Split(strings.ReplaceAll(md, "\r\n", "\n"), "\n") {
		if reFormFence.MatchString(line) {
			fenced = !fenced
		}
		if !fenced {
			if m := reFormH2.FindStringSubmatch(line); len(m) == 2 {
				blocks = append(blocks, block{title: m[1]})
				continue
			}
		}
		last := &blocks[len(blocks)-1]
		last.lines = append(last.lines, line)
	}
	head = strings.TrimSpace(strings.Join(blocks[0].lines, "\n"))
	for _, b := range blocks[1:] {
		topics = append(topics, formTopic{title: b.title, text: strings.TrimSpace(strings.Join(b.lines, "\n"))})
	}
	return head, topics
}

func formFieldOf(topics []formTopic, untitled string) string {
	parts := make([]string, len(topics))
	for i, t := range topics {
		if i == 0 && t.title == untitled {
			parts[i] = t.text
		} else if t.text != "" {
			parts[i] = "## " + t.title + "\n\n" + t.text
		} else {
			parts[i] = "## " + t.title
		}
	}
	return strings.Join(parts, "\n\n")
}

func formTopicsFrom(field, untitled string) []formTopic {
	head, topics := formTopicsOf(field)
	if head != "" {
		return append([]formTopic{{title: untitled, text: head}}, topics...)
	}
	return topics
}

func aliasesAfter(was, now WikiPageFormFields) []string {
	var aliases []string
	for _, a := range now.Aliases {
		if t := strings.TrimSpace(a); t != "" {
			aliases = append(aliases, t)
		}
	}
	old := strings.TrimSpace(was.Name)
	name := strings.TrimSpace(now.Name)
	if old != "" && name != "" {
		known := strings.EqualFold(name, old)
		for _, a := range aliases {
			if strings.EqualFold(a, old) {
				known = true
				break
			}
		}
		if !known {
			aliases = append(aliases, old)
		}
	}
	return aliases
}

// SplitPage mirrors `splitPage` in kazusa-ref `memory/form.ts`.
func SplitPage(text string, spot PageSpot) WikiPageForm {
	front, bodyStart := formFrontOf(text)
	keys := formKeys(spot)
	fields := WikiPageFormFields{
		Aliases: asStringList(front["aliases"]),
		Groups:  []FormGroupEntry{},
	}
	if containsKey(keys, "known") {
		fields.Groups = formGroupsOf(front["known"])
	}
	if containsKey(keys, "in") {
		fields.In = formGroupsOf(front["in"])
	}
	if containsKey(keys, "group") {
		b, _ := front["group"].(bool)
		fields.Group = b
	}
	if containsKey(keys, "place_id") {
		_, fields.Place = front["place_id"]
	}
	for _, k := range keys {
		switch k {
		case "name":
			fields.Name = asTextVal(front["name"])
		case "summary":
			fields.Summary = asTextVal(front["summary"])
		case "home":
			fields.Home = asTextVal(front["home"])
		case "parent":
			fields.Parent = asTextVal(front["parent"])
		case "backdrop":
			fields.Backdrop = asTextVal(front["backdrop"])
		case "relation":
			fields.Relation = asTextVal(front["relation"])
		case "entry_minutes":
			switch mv := front["entry_minutes"].(type) {
			case int:
				f := float64(mv)
				fields.EntryMinutes = &f
			case int64:
				f := float64(mv)
				fields.EntryMinutes = &f
			case float64:
				f := mv
				fields.EntryMinutes = &f
			}
		case "connections":
			fields.Connections = formRoutesOf(front["connections"])
		}
	}
	kept := make([]string, 0)
	other := make([]FormOtherField, 0)
	for k, v := range front {
		if formKeptKeys[k] || (k == "short_name" && spot.Kind == "person") || (k == "map" && containsKey(keys, k)) {
			kept = append(kept, k)
		} else if !containsKey(keys, k) {
			other = append(other, FormOtherField{Key: k, Value: displayFormValue(v)})
		}
	}

	body := text[bodyStart:]
	opening := strings.Split(body, "\n## ")[0]
	if loc := reFormH1.FindStringSubmatchIndex(opening); loc != nil {
		if fields.Name == "" {
			fields.Name = opening[loc[2]:loc[3]]
		}
		body = body[:loc[0]] + body[loc[1]:]
	}
	head, topics := formTopicsOf(body)
	var closeTopics, onlyTopics []formTopic
	for _, t := range topics {
		parts := reFormBlank.Split(t.text, -1)
		first := ""
		if len(parts) > 0 {
			first = reFormWS.ReplaceAllString(strings.TrimSpace(parts[0]), " ")
		}
		var who []string
		if m := reFormKnownBy.FindStringSubmatch(first); len(m) == 2 {
			for _, w := range strings.Split(m[1], ",") {
				if id := strings.TrimSpace(w); id != "" {
					who = append(who, id)
				}
			}
		}
		if hasOwnVoice(spot) && len(who) == 1 && who[0] == spot.ID {
			rest := ""
			if len(parts) > 1 {
				rest = strings.TrimSpace(strings.Join(parts[1:], "\n\n"))
			}
			onlyTopics = append(onlyTopics, formTopic{title: t.title, text: rest})
		} else {
			closeTopics = append(closeTopics, t)
		}
	}
	return WikiPageForm{
		Fields: fields,
		Kept:   kept,
		Other:  other,
		Lead:   head,
		Close:  formFieldOf(closeTopics, untitledClose),
		Only:   formFieldOf(onlyTopics, untitledOnly),
	}
}

// ComposePage mirrors `composePage` in kazusa-ref `memory/form.ts`.
func ComposePage(original string, form WikiPageForm, moveOther bool, spot PageSpot) string {
	was := SplitPage(original, spot)
	front, bodyStart := formFrontOf(original)
	fields := form.Fields
	out := map[string]any{}
	put := func(k string, v any) {
		switch x := v.(type) {
		case nil:
			return
		case string:
			if x == "" {
				return
			}
		case []string:
			if len(x) == 0 {
				return
			}
		case []FormRoute:
			if len(x) == 0 {
				return
			}
		case map[string]string:
			if len(x) == 0 {
				return
			}
		}
		out[k] = v
	}
	rowsOf := func(list []FormGroupEntry) map[string]string {
		m := map[string]string{}
		for _, g := range list {
			if r := strings.TrimSpace(g.Ref); r != "" {
				m[r] = string(g.Level)
			}
		}
		return m
	}
	for _, k := range formKeys(spot) {
		switch k {
		case "name":
			put("name", strings.TrimSpace(fields.Name))
		case "aliases":
			put("aliases", aliasesAfter(was.Fields, fields))
		case "summary":
			put("summary", strings.TrimSpace(fields.Summary))
		case "known":
			put("known", rowsOf(fields.Groups))
		case "in":
			var filtered []FormGroupEntry
			for _, g := range fields.In {
				if !strings.EqualFold(g.Ref, markdown.EveryoneRef) {
					filtered = append(filtered, g)
				}
			}
			put("in", rowsOf(filtered))
		case "group":
			if fields.Group {
				out["group"] = true
			}
		case "home":
			put("home", strings.TrimSpace(fields.Home))
		case "relation":
			put("relation", strings.TrimSpace(fields.Relation))
		}
		if fields.Place && formPlaceFields[k] {
			switch k {
			case "place_id":
				pid := asTextVal(front["place_id"])
				if pid == "" {
					pid = spot.ID
				}
				put("place_id", pid)
			case "parent":
				put("parent", strings.TrimSpace(fields.Parent))
			case "backdrop":
				put("backdrop", strings.TrimSpace(fields.Backdrop))
			case "entry_minutes":
				if fields.EntryMinutes != nil {
					out["entry_minutes"] = *fields.EntryMinutes
				}
			case "connections":
				var clean []FormRoute
				for _, rt := range fields.Connections {
					to := strings.TrimSpace(rt.To)
					if to == "" || len(rt.Ways) == 0 {
						continue
					}
					clean = append(clean, FormRoute{
						To:   to,
						Ways: rt.Ways,
						Note: strings.TrimSpace(rt.Note),
					})
				}
				if len(clean) > 0 {
					put("connections", clean)
				}
			case "map":
				if mv, ok := front["map"]; ok {
					put("map", mv)
				}
			}
		}
	}
	for _, k := range was.Kept {
		if k == "map" {
			continue
		}
		if k == "short_name" && strings.TrimSpace(fields.Name) != strings.TrimSpace(was.Fields.Name) {
			continue
		}
		out[k] = front[k]
	}
	if !moveOther {
		for _, o := range was.Other {
			out[o.Key] = front[o.Key]
		}
	}

	closeTopics := formTopicsFrom(form.Close, untitledClose)
	if moveOther && len(was.Other) > 0 {
		var facts []string
		for _, o := range was.Other {
			label := reFormSlug.ReplaceAllString(o.Key, " ")
			if label != "" {
				r := []rune(label)
				r[0] = unicode.ToUpper(r[0])
				label = string(r)
			}
			facts = append(facts, fmt.Sprintf("- %s: %s", label, o.Value))
		}
		idx := -1
		for i, t := range closeTopics {
			if t.title == "Details" {
				idx = i
				break
			}
		}
		if idx >= 0 {
			if closeTopics[idx].text != "" {
				closeTopics[idx].text += "\n" + strings.Join(facts, "\n")
			} else {
				closeTopics[idx].text = strings.Join(facts, "\n")
			}
		} else {
			closeTopics = append(closeTopics, formTopic{title: "Details", text: strings.Join(facts, "\n")})
		}
	}
	var onlyTopics []formTopic
	if hasOwnVoice(spot) {
		for _, t := range formTopicsFrom(form.Only, untitledOnly) {
			txt := "Known by: " + spot.ID
			if t.text != "" {
				txt += "\n\n" + t.text
			}
			onlyTopics = append(onlyTopics, formTopic{title: t.title, text: txt})
		}
	}

	head := ""
	if len(out) > 0 {
		b, _ := yaml.Marshal(out)
		head = "---\n" + string(b) + "---\n\n"
	}
	name := strings.TrimSpace(fields.Name)
	if name == "" {
		name = "Untitled"
	}
	opening := strings.Split(original[bodyStart:], "\n## ")[0]
	written := ""
	if m := reFormH1.FindStringSubmatch(opening); len(m) == 2 {
		written = m[1]
	}
	heading := name
	if written != "" && name == strings.TrimSpace(was.Fields.Name) {
		heading = written
	}
	parts := []string{"# " + heading}
	if strings.TrimSpace(form.Lead) != "" {
		parts = append(parts, strings.TrimSpace(form.Lead))
	}
	for _, t := range append(closeTopics, onlyTopics...) {
		title := strings.TrimSpace(t.title)
		if title == "" {
			title = "Untitled"
		}
		if strings.TrimSpace(t.text) != "" {
			parts = append(parts, "## "+title+"\n\n"+strings.TrimSpace(t.text))
		} else {
			parts = append(parts, "## "+title)
		}
	}
	return head + strings.Join(parts, "\n\n") + "\n"
}

// WithMembership mirrors `withMembership` in kazusa-ref `memory/form.ts`.
func WithMembership(text, group string, names []string, level markdown.Level) string {
	front, bodyStart := formFrontOf(text)
	body := text[bodyStart:]
	said := map[string]bool{}
	for _, n := range names {
		said[strings.ToLower(n)] = true
	}
	groups := map[string]string{}
	for _, g := range formGroupsOf(front["in"]) {
		if !said[strings.ToLower(g.Ref)] {
			groups[g.Ref] = string(g.Level)
		}
	}
	if level != "" {
		groups[group] = string(level)
	}
	out := map[string]any{}
	for k, v := range front {
		if k == "in" {
			continue
		}
		out[k] = v
	}
	if len(groups) > 0 {
		out["in"] = groups
	}
	b, _ := yaml.Marshal(out)
	sep := "\n"
	if strings.HasPrefix(body, "\n") {
		sep = ""
	}
	return "---\n" + string(b) + "---\n" + sep + body
}
