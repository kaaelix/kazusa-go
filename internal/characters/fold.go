package characters

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"gopkg.in/yaml.v3"
)

// FoldKind is a page's kind as the fold reads it (`characters/fold.ts`).
type FoldKind string

const (
	FoldKindPerson  FoldKind = "person"
	FoldKindPlace   FoldKind = "place"
	FoldKindConcept FoldKind = "concept"
	FoldKindDay     FoldKind = "day"
)

// Card holds a character's IDENTITY.md and SOUL.md texts when present.
type Card struct {
	Identity string
	Soul     string
}

// CardFiles lists the two legacy files a character's card was split across.
var CardFiles = []string{"IDENTITY.md", "SOUL.md"}

var placeFields = []string{
	"parent",
	"backdrop",
	"place_id",
	"entry_minutes",
	"connections",
	"map",
}

var commonReadFields = []string{
	"name",
	"aliases",
	"summary",
	"groups",
	"renown",
	"known_by",
	"known",
	"group",
}

func readFieldsFor(kind FoldKind) []string {
	switch kind {
	case FoldKindPerson:
		return []string{"home", "in"}
	case FoldKindPlace, FoldKindConcept:
		return placeFields
	default:
		return nil
	}
}

var droppedFields = map[string]bool{
	"pageType":           true,
	"entityType":         true,
	"conceptType":        true,
	"id":                 true,
	"wiki_id":            true,
	"character_id":       true,
	"agent_id":           true,
	"is_simulated_agent": true,
	"avatar":             true,
	"avatarUrl":          true,
}

var (
	reFoldOpening    = regexp.MustCompile(`^---\r?\n([\s\S]*?)\r?\n---(?:\r?\n|$)`)
	reH2Opened       = regexp.MustCompile(`^## +(.+?)\s*$`)
	reFenceMarker    = regexp.MustCompile("^(```|~~~)")
	reTrailingParen  = regexp.MustCompile(`\s*\(([^)]*)\)\s*$`)
	reParenCapture   = regexp.MustCompile(`\(([^)]+)\)\s*$`)
	reMultiWS        = regexp.MustCompile(`\s+`)
	reBlankParaSplit = regexp.MustCompile(`\n\s*\n`)
	reKeySep         = regexp.MustCompile(`[_-]+`)
)

// SplitResult mirrors the return value of `split` in `characters/fold.ts`.
type SplitResult struct {
	Front      map[string]any
	FrontNodes map[string]*yaml.Node
	Keys       []string // original YAML key order
	Body       string
	Broken     string
}

// Split separates front matter and body. Broken front matter reads as empty and is kept in Broken.
func Split(text string) SplitResult {
	m := reFoldOpening.FindStringSubmatchIndex(text)
	if m == nil {
		return SplitResult{Front: map[string]any{}, FrontNodes: map[string]*yaml.Node{}, Body: text}
	}
	rawBlock := text[m[0]:m[1]]
	rawYAML := text[m[2]:m[3]]
	body := text[m[1]:]

	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(rawYAML), &doc); err != nil {
		return SplitResult{Front: map[string]any{}, FrontNodes: map[string]*yaml.Node{}, Body: body, Broken: rawBlock}
	}
	// Empty / null YAML document counts as empty map.
	if len(doc.Content) == 0 || doc.Content[0].Tag == "!!null" {
		return SplitResult{Front: map[string]any{}, FrontNodes: map[string]*yaml.Node{}, Body: body}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return SplitResult{Front: map[string]any{}, FrontNodes: map[string]*yaml.Node{}, Body: body, Broken: rawBlock}
	}
	front := make(map[string]any, len(root.Content)/2)
	nodes := make(map[string]*yaml.Node, len(root.Content)/2)
	keys := make([]string, 0, len(root.Content)/2)
	for i := 0; i+1 < len(root.Content); i += 2 {
		k := root.Content[i].Value
		var v any
		if err := root.Content[i+1].Decode(&v); err != nil {
			return SplitResult{Front: map[string]any{}, FrontNodes: map[string]*yaml.Node{}, Body: body, Broken: rawBlock}
		}
		if _, exists := front[k]; !exists {
			keys = append(keys, k)
		}
		front[k] = v
		nodes[k] = root.Content[i+1]
	}
	return SplitResult{Front: front, FrontNodes: nodes, Keys: keys, Body: body}
}

// FoldSection represents one `##` section of a Markdown body.
type FoldSection struct {
	Title string
	Text  string
}

// SectionsResult mirrors `Sections` in `characters/fold.ts`.
type SectionsResult struct {
	HasHeading bool
	Heading    string
	Lead       string
	Sections   []FoldSection
}

// SectionsOf parses a body into its H1 heading, lead text, and `##` sections, leaving code fences whole.
func SectionsOf(body string) SectionsResult {
	type block struct {
		title string
		lines []string
	}
	blocks := []block{{}}
	hasHeading := false
	heading := ""
	fenced := false

	norm := strings.ReplaceAll(body, "\r\n", "\n")
	for _, line := range strings.Split(norm, "\n") {
		if reFenceMarker.MatchString(line) {
			fenced = !fenced
		}
		if !fenced && !hasHeading && len(blocks) == 1 && strings.HasPrefix(line, "# ") {
			hasHeading = true
			heading = strings.TrimSpace(line[2:])
			continue
		}
		if !fenced {
			if m := reH2Opened.FindStringSubmatch(line); len(m) == 2 {
				blocks = append(blocks, block{title: m[1]})
				continue
			}
		}
		blocks[len(blocks)-1].lines = append(blocks[len(blocks)-1].lines, line)
	}

	lead := strings.TrimSpace(strings.Join(blocks[0].lines, "\n"))
	secs := make([]FoldSection, 0, len(blocks)-1)
	for _, b := range blocks[1:] {
		secs = append(secs, FoldSection{
			Title: b.title,
			Text:  strings.TrimSpace(strings.Join(b.lines, "\n")),
		})
	}
	return SectionsResult{
		HasHeading: hasHeading,
		Heading:    heading,
		Lead:       lead,
		Sections:   secs,
	}
}

func toStringList(value any) []string {
	switch v := value.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		parts := strings.Split(v, ",")
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			if s := strings.TrimSpace(p); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func asText(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return v
	case map[string]any, []any, []string:
		b, err := yaml.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return strings.TrimSpace(string(b))
	default:
		return fmt.Sprint(v)
	}
}

func displayValue(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = displayValue(item)
		}
		return strings.Join(parts, ", ")
	case []string:
		return strings.Join(v, ", ")
	default:
		b, err := yaml.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return strings.TrimSpace(string(b))
	}
}

func formatFieldLabel(key string) string {
	words := reKeySep.ReplaceAllString(key, " ")
	runes := []rune(words)
	if len(runes) == 0 {
		return ""
	}
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func containsStr(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}

func flatWS(words string) string {
	return strings.TrimSpace(reMultiWS.ReplaceAllString(words, " "))
}

type kvEntry struct {
	key string
	val any
}

func writeYAMLKey(key string) string {
	b, _ := json.Marshal(key)
	// Use plain unquoted key for simple identifiers.
	plain := key != ""
	for i := 0; i < len(key) && plain; i++ {
		c := key[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-'
		if !ok {
			plain = false
		}
	}
	if plain {
		return key
	}
	return string(b)
}

func formatYAMLScalarNoWrap(s string) string {
	if s == "" || strings.ContainsAny(s, "\n\r\t:#{}[]&*!|>'\"%@`") || strings.TrimSpace(s) != s {
		b, _ := json.Marshal(s)
		return string(b)
	}
	switch strings.ToLower(s) {
	case "true", "false", "null", "yes", "no", "on", "off", "~":
		b, _ := json.Marshal(s)
		return string(b)
	}
	return s
}

func writeYAMLNodeNoWrap(sb *strings.Builder, n *yaml.Node, indent int) {
	if n == nil {
		sb.WriteString("null")
		return
	}
	pad := strings.Repeat("  ", indent)
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) > 0 {
			writeYAMLNodeNoWrap(sb, n.Content[0], indent)
		} else {
			sb.WriteString("null")
		}
	case yaml.ScalarNode:
		if n.Tag == "!!null" {
			sb.WriteString("null")
		} else if n.Tag == "!!bool" || n.Tag == "!!int" || n.Tag == "!!float" {
			sb.WriteString(n.Value)
		} else {
			sb.WriteString(formatYAMLScalarNoWrap(n.Value))
		}
	case yaml.SequenceNode:
		if len(n.Content) == 0 {
			sb.WriteString("[]")
			return
		}
		for _, el := range n.Content {
			sb.WriteByte('\n')
			sb.WriteString(pad)
			sb.WriteString("- ")
			writeYAMLNodeNoWrap(sb, el, indent+1)
		}
	case yaml.MappingNode:
		if len(n.Content) == 0 {
			sb.WriteString("{}")
			return
		}
		for i := 0; i+1 < len(n.Content); i += 2 {
			sb.WriteByte('\n')
			sb.WriteString(pad)
			sb.WriteString(writeYAMLKey(n.Content[i].Value))
			sb.WriteString(":")
			v := n.Content[i+1]
			if v.Kind == yaml.MappingNode || v.Kind == yaml.SequenceNode {
				var sub strings.Builder
				writeYAMLNodeNoWrap(&sub, v, indent+1)
				s := sub.String()
				if strings.HasPrefix(s, "\n") {
					sb.WriteString(s)
				} else {
					sb.WriteByte(' ')
					sb.WriteString(s)
				}
			} else {
				sb.WriteByte(' ')
				writeYAMLNodeNoWrap(sb, v, indent+1)
			}
		}
	default:
		sb.WriteString(formatYAMLScalarNoWrap(n.Value))
	}
}

func marshalOrderedMap(entries []kvEntry) string {
	var sb strings.Builder
	for _, e := range entries {
		var valNode yaml.Node
		if yn, ok := e.val.(*yaml.Node); ok {
			valNode = *yn
		} else if yn, ok := e.val.(yaml.Node); ok {
			valNode = yn
		} else if err := valNode.Encode(e.val); err != nil {
			valNode = yaml.Node{Kind: yaml.ScalarNode, Value: fmt.Sprint(e.val)}
		}
		sb.WriteString(writeYAMLKey(e.key))
		sb.WriteString(":")
		if valNode.Kind == yaml.MappingNode || valNode.Kind == yaml.SequenceNode {
			var sub strings.Builder
			writeYAMLNodeNoWrap(&sub, &valNode, 1)
			s := sub.String()
			if strings.HasPrefix(s, "\n") {
				sb.WriteString(s)
			} else {
				sb.WriteByte(' ')
				sb.WriteString(s)
			}
		} else {
			sb.WriteByte(' ')
			writeYAMLNodeNoWrap(&sb, &valNode, 1)
		}
		sb.WriteByte('\n')
	}
	return sb.String()
}

// ConvertPage is a complete 100% port of `convertPage` in kazusa-ref `characters/fold.ts`.
func ConvertPage(text string, kind FoldKind, id string, card Card) string {
	sp := Split(text)
	page := SectionsOf(sp.Body)

	var identity *SplitResult
	var identityBody *SectionsResult
	if card.Identity != "" {
		res := Split(card.Identity)
		identity = &res
		sec := SectionsOf(res.Body)
		identityBody = &sec
	}

	var soul *SectionsResult
	if card.Soul != "" {
		res := Split(card.Soul)
		sec := SectionsOf(res.Body)
		soul = &sec
	}

	// Merge identity front matter under page front matter (preserving insertion order).
	fields := make(map[string]any)
	var fieldOrder []string
	if identity != nil {
		for _, k := range identity.Keys {
			if _, exists := fields[k]; !exists {
				fieldOrder = append(fieldOrder, k)
			}
			fields[k] = identity.Front[k]
		}
	}
	for _, k := range sp.Keys {
		if _, exists := fields[k]; !exists {
			fieldOrder = append(fieldOrder, k)
		}
		fields[k] = sp.Front[k]
	}

	var outEntries []kvEntry
	setOut := func(k string, v any) {
		outEntries = append(outEntries, kvEntry{key: k, val: v})
	}

	// Name resolution: name -> title -> page.heading -> identity.heading -> id
	var nameVal any
	switch {
	case fields["name"] != nil:
		nameVal = fields["name"]
	case fields["title"] != nil:
		nameVal = fields["title"]
	case page.HasHeading:
		nameVal = page.Heading
	case identityBody != nil && identityBody.HasHeading:
		nameVal = identityBody.Heading
	default:
		nameVal = id
	}
	outName := strings.TrimSpace(asText(nameVal))
	setOut("name", outName)

	// Aliases: aliases + handle + full_name (stripped) + nativeName (in parens)
	var aliasCandidates []string
	aliasCandidates = append(aliasCandidates, toStringList(fields["aliases"])...)
	aliasCandidates = append(aliasCandidates, toStringList(fields["handle"])...)
	if fn, ok := fields["full_name"].(string); ok {
		stripped := strings.TrimSpace(reTrailingParen.ReplaceAllString(fn, ""))
		if stripped != "" {
			aliasCandidates = append(aliasCandidates, stripped)
		}
		if pm := reParenCapture.FindStringSubmatch(fn); len(pm) == 2 {
			if nat := strings.TrimSpace(pm[1]); nat != "" {
				aliasCandidates = append(aliasCandidates, nat)
			}
		}
	}
	seenAlias := make(map[string]bool)
	var aliases []string
	for _, a := range aliasCandidates {
		if a == "" || a == outName || seenAlias[a] {
			continue
		}
		seenAlias[a] = true
		aliases = append(aliases, a)
	}
	if len(aliases) > 0 {
		setOut("aliases", aliases)
	}

	if fields["summary"] != nil {
		if s := strings.TrimSpace(asText(fields["summary"])); s != "" {
			setOut("summary", s)
		}
	}

	// Groups: preserve order (existing groups -> club:close -> school:member -> community:member)
	type grpEntry struct {
		ref string
		how string // "" if unspecified
	}
	var groups []grpEntry
	hasGroup := func(ref string) bool {
		for _, g := range groups {
			if g.ref == ref {
				return true
			}
		}
		return false
	}
	addGroup := func(raw any, how string) {
		ref := strings.TrimSpace(asText(raw))
		if ref == "" || hasGroup(ref) {
			return
		}
		groups = append(groups, grpEntry{ref: ref, how: how})
	}

	_, pageHasGroups := sp.FrontNodes["groups"]
	if gnode, ok := sp.FrontNodes["groups"]; ok && gnode.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(gnode.Content); i += 2 {
			addGroup(gnode.Content[i].Value, gnode.Content[i+1].Value)
		}
	} else if !pageHasGroups && identity != nil && identity.FrontNodes["groups"] != nil && identity.FrontNodes["groups"].Kind == yaml.MappingNode {
		gn := identity.FrontNodes["groups"]
		for i := 0; i+1 < len(gn.Content); i += 2 {
			addGroup(gn.Content[i].Value, gn.Content[i+1].Value)
		}
	} else if gmap, ok := fields["groups"].(map[string]any); ok {
		gkeys := make([]string, 0, len(gmap))
		for k := range gmap {
			gkeys = append(gkeys, k)
		}
		sort.Strings(gkeys)
		for _, ref := range gkeys {
			addGroup(ref, fmt.Sprint(gmap[ref]))
		}
	} else {
		for _, ref := range toStringList(fields["groups"]) {
			addGroup(ref, "")
		}
	}
	if kind == FoldKindPerson {
		for _, ref := range toStringList(fields["club"]) {
			addGroup(ref, "close")
		}
		for _, ref := range toStringList(fields["school"]) {
			addGroup(ref, "member")
		}
	}
	for _, ref := range toStringList(fields["community"]) {
		addGroup(ref, "member")
	}

	if len(groups) > 0 {
		anyHow := false
		for _, g := range groups {
			if g.how != "" {
				anyHow = true
				break
			}
		}
		if anyHow {
			node := &yaml.Node{Kind: yaml.MappingNode}
			for _, g := range groups {
				h := g.how
				if h == "" {
					h = "member"
				}
				node.Content = append(node.Content,
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: g.ref},
					&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: h},
				)
			}
			setOut("groups", node)
		} else {
			refs := make([]string, len(groups))
			for i, g := range groups {
				refs[i] = g.ref
			}
			setOut("groups", refs)
		}
	}

	if fields["renown"] != nil && fields["renown"] != "" {
		setOut("renown", fields["renown"])
	}
	if kb := toStringList(fields["known_by"]); len(kb) > 0 {
		setOut("known_by", kb)
	}
	kindFields := readFieldsFor(kind)
	for _, k := range kindFields {
		if v, ok := fields[k]; ok && v != nil {
			setOut(k, v)
		}
	}

	handled := make(map[string]bool)
	for _, k := range commonReadFields {
		handled[k] = true
	}
	for _, k := range kindFields {
		handled[k] = true
	}
	for _, k := range []string{"title", "full_name", "handle", "community"} {
		handled[k] = true
	}
	if kind == FoldKindPerson {
		handled["club"] = true
		handled["school"] = true
	}

	var unread []kvEntry
	for _, k := range fieldOrder {
		if handled[k] || droppedFields[k] {
			continue
		}
		v := fields[k]
		if v == nil || v == "" {
			continue
		}
		unread = append(unread, kvEntry{key: k, val: v})
	}

	old := false
	for _, k := range fieldOrder {
		if !containsStr(commonReadFields, k) && !containsStr(kindFields, k) {
			old = true
			break
		}
	}
	if !old && identityBody == nil && soul == nil {
		return text
	}

	titles := make(map[string]bool)
	for _, sec := range page.Sections {
		titles[sec.Title] = true
	}
	var added []string
	holds := flatWS(sp.Body)
	addSection := func(title, words, check string) {
		if strings.TrimSpace(words) == "" {
			return
		}
		chk := flatWS(check)
		if r := []rune(chk); len(r) > 120 {
			chk = string(r[:120])
		}
		if chk != "" && strings.Contains(holds, chk) {
			return
		}
		heading := title
		for n := 2; titles[heading]; n++ {
			heading = fmt.Sprintf("%s (%d)", title, n)
		}
		titles[heading] = true
		added = append(added, "## "+heading+"\n\n"+strings.TrimSpace(words))
	}

	leadToInsert := ""
	if page.Lead == "" && identityBody != nil && identityBody.Lead != "" {
		leadToInsert = identityBody.Lead
	}
	if identityBody != nil {
		if page.Lead != "" && identityBody.Lead != "" {
			var missing []string
			for _, para := range reBlankParaSplit.Split(identityBody.Lead, -1) {
				if p := strings.TrimSpace(para); p != "" && !strings.Contains(holds, flatWS(p)) {
					missing = append(missing, para)
				}
			}
			if len(missing) > 0 {
				bodyText := strings.Join(missing, "\n\n")
				addSection("About", bodyText, bodyText)
			}
		}
		for _, sec := range identityBody.Sections {
			addSection(sec.Title, sec.Text, sec.Text)
		}
	}
	if soul != nil {
		own := func(w string) string { return "Known by: " + id + "\n\n" + w }
		if soul.Lead != "" {
			addSection("Inner voice", own(soul.Lead), soul.Lead)
		}
		for _, sec := range soul.Sections {
			title := sec.Title
			if titles[title] {
				title = title + " (inside)"
			}
			addSection(title, own(sec.Text), sec.Text)
		}
	}
	if len(unread) > 0 {
		lines := make([]string, len(unread))
		for i, u := range unread {
			lines[i] = fmt.Sprintf("- %s: %s", formatFieldLabel(u.key), displayValue(u.val))
		}
		details := strings.Join(lines, "\n")
		addSection("Details", details, details)
	}

	ownBody := strings.TrimLeftFunc(sp.Body, unicode.IsSpace)
	if !page.HasHeading {
		ownBody = "# " + outName + "\n\n" + ownBody
	}
	if leadToInsert != "" {
		hIdx := strings.Index(ownBody, "# ")
		end := len(ownBody)
		if hIdx >= 0 {
			if nl := strings.IndexByte(ownBody[hIdx:], '\n'); nl >= 0 {
				end = hIdx + nl + 1
			}
		}
		ownBody = ownBody[:end] + "\n" + leadToInsert + "\n" + ownBody[end:]
	}

	tail := ""
	if len(added) > 0 {
		tail = "\n\n" + strings.Join(added, "\n\n")
	}

	var opening string
	if sp.Broken != "" {
		opening = strings.TrimRight(sp.Broken, " \t\r\n") + "\n"
	} else {
		opening = "---\n" + marshalOrderedMap(outEntries) + "---\n"
	}
	return opening + "\n" + strings.TrimRight(ownBody, " \t\r\n") + tail + "\n"
}

// FoldKindFromPath mirrors `foldKind` in kazusa-ref `characters/fold.ts`.
func FoldKindFromPath(relative string) FoldKind {
	norm := strings.ReplaceAll(relative, `\`, "/")
	parts := strings.Split(norm, "/")
	first := ""
	second := ""
	if len(parts) > 0 {
		first = parts[0]
	}
	if len(parts) > 1 {
		second = parts[1]
	}
	switch {
	case first == "days":
		return FoldKindDay
	case first == "characters":
		return FoldKindPerson
	case first == "entities" && second == "places":
		return FoldKindPlace
	case first == "entities" && second == "characters":
		return FoldKindPerson
	default:
		return FoldKindConcept
	}
}
