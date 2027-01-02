package markdown

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Said is a stretch of a chat a page comes from (`<chat>#<first>-<last>`).
type Said struct {
	ChatID string `json:"chatId"`
	From   int64  `json:"from"`
	To     int64  `json:"to"`
}

// Speaker identifies who said something by id and display name.
type Speaker struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

const (
	SectionLinked = "Linked stories"
	SectionLately = "Lately"
	SectionOnes   = "The ones I know"
)

var (
	saidPattern  = regexp.MustCompile(`^(.+)#(\d+)-(\d+)$`)
	paragraphSep = regexp.MustCompile(`\r?\n\s*\r?\n`)
)

// SaidIn parses `<chat>#<first>-<last>` entries, skipping unreadable ones.
func SaidIn(listed []string) []Said {
	if len(listed) == 0 {
		return nil
	}
	out := make([]Said, 0, len(listed))
	for _, one := range listed {
		m := saidPattern.FindStringSubmatch(one)
		if len(m) != 4 || m[1] == "" {
			continue
		}
		from, err1 := strconv.ParseInt(m[2], 10, 64)
		to, err2 := strconv.ParseInt(m[3], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out = append(out, Said{ChatID: m[1], From: from, To: to})
	}
	return out
}

// ParagraphsOf splits text on blank lines into trimmed non-empty paragraphs.
func ParagraphsOf(text string) []string {
	parts := paragraphSep.Split(text, -1)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

type Level string

const (
	LevelHeardOf Level = "heard of"
	LevelKnows   Level = "knows"
	LevelClose   Level = "close"
)

var Levels = []Level{LevelHeardOf, LevelKnows, LevelClose}

const EveryoneRef = "everyone"

type GroupRef struct {
	Ref   string `yaml:"ref" json:"ref"`
	Level Level  `yaml:"level" json:"level"`
}

type Note struct {
	Date      string `json:"date"`
	Source    string `json:"source"`
	Certainty string `json:"certainty"`
	Text      string `json:"text"`
}

type HistoryLine struct {
	Date string `json:"date"`
	News bool   `json:"news"`
	Text string `json:"text"`
}

type TieredLinks struct {
	Heard []string `json:"heard,omitempty"`
	Knows []string `json:"knows,omitempty"`
	Close []string `json:"close,omitempty"`
}

type Section struct {
	Title   string   `json:"title"`
	Text    string   `json:"text"`
	KnownBy []string `json:"knownBy,omitempty"`
}

type Way struct {
	By      string  `yaml:"by" json:"by"`
	Minutes float64 `yaml:"minutes" json:"minutes"`
}

type Connection struct {
	To   string `yaml:"to" json:"to"`
	Ways []Way  `yaml:"ways" json:"ways"`
	Note string `yaml:"note,omitempty" json:"note,omitempty"`
}

type MapCoord struct {
	Plane string  `yaml:"plane,omitempty" json:"plane,omitempty"`
	X     float64 `yaml:"x" json:"x"`
	Y     float64 `yaml:"y" json:"y"`
}

type Frontmatter struct {
	Name         string       `yaml:"name"`
	ShortName    string       `yaml:"short_name"`
	Aliases      []string     `yaml:"aliases"`
	Summary      string       `yaml:"summary"`
	Home         string       `yaml:"home"`
	PlaceID      string       `yaml:"place_id"`
	HasPlaceID   bool         `yaml:"-" json:"-"`
	Parent       string       `yaml:"parent"`
	EntryMinutes *float64     `yaml:"entry_minutes"`
	Connections  []Connection `yaml:"connections"`
	Map          *MapCoord    `yaml:"map"`
	Backdrop     string       `yaml:"backdrop"`
	Group        bool         `yaml:"group"`
	Everyone     Level        `yaml:"everyone"`
	Known        []GroupRef   `yaml:"known"`
	In           []GroupRef   `yaml:"in"`
	LegacyGroups []GroupRef   `yaml:"groups"`
	Renown       string       `yaml:"renown"`
	KnownBy      []string     `yaml:"known_by"`
	Relation     string       `yaml:"relation"`
	Friends      *bool        `yaml:"friends"`
	Learned      string       `yaml:"learned"`
	PersonID     string       `yaml:"peer_id"`
	Seen         string       `yaml:"seen"`
	Touched      []string     `yaml:"touched"`
	Said         []string     `yaml:"said"`
	Date         string       `yaml:"date"`
	Strength     *float64     `yaml:"strength"`
}

type Page struct {
	ID            string        `json:"id"`
	Kind          string        `json:"kind"` // "person", "concept", "day", "story"
	RelPath       string        `json:"path"`
	Length        int           `json:"length"`
	Place         bool          `json:"place"`
	Group         bool          `json:"group"`
	Name          string        `json:"name"`
	ShortName     string        `json:"shortName,omitempty"`
	Aliases       []string      `json:"aliases,omitempty"`
	Summary       string        `json:"summary"`
	Lead          string        `json:"lead"`
	Sections      []Section     `json:"sections,omitempty"`
	Notes         []Note        `json:"notes,omitempty"`
	History       []HistoryLine `json:"history,omitempty"`
	OpenThreads   []string      `json:"openThreads,omitempty"`
	TheyThinkOfMe string        `json:"theyThinkOfMe,omitempty"`
	Frontmatter   Frontmatter   `json:"frontmatter"`
	Seen          string        `json:"seen,omitempty"`
	Touched       []string      `json:"touched,omitempty"`
	Said          []Said        `json:"said,omitempty"`
	Date          string        `json:"date,omitempty"`
	Strength      *float64      `json:"strength,omitempty"`
	Links         []string      `json:"links,omitempty"`
	LinksAt       TieredLinks   `json:"linksAt"`
	Problems      []string      `json:"problems,omitempty"`
}

var (
	linkRe      = regexp.MustCompile(`\[\[([^\]|]+)(?:\|[^\]]*)?\]\]`)
	openingRe   = regexp.MustCompile(`(?s)^---\r?\n(.*?)\r?\n---(?:\r?\n|$)`)
	noteRe      = regexp.MustCompile(`^- (\d{4}-\d{2}-\d{2}) \((.+?), (sure|think so|suspect|doubt it)\): (.+)$`)
	historyRe   = regexp.MustCompile(`^- (\d{4}-\d{2}-\d{2})( \(news\))?: (.+)$`)
	knownByRe   = regexp.MustCompile(`(?i)^Known by:\s*(.+)$`)
	h2Re        = regexp.MustCompile(`^## +(.+?)\s*$`)
	fenceRe     = regexp.MustCompile(`^(?:~~~|` + "```" + `)`)
	bulletRe    = regexp.MustCompile(`^[-*]\s+(.+)$`)
	indentRe    = regexp.MustCompile(`^\s+\S`)
	bulletStart = regexp.MustCompile(`^[-*]\s`)
	wsRe        = regexp.MustCompile(`\s+`)
)

var validRenown = map[string]bool{
	"private": true,
	"local":   true,
	"known":   true,
	"famous":  true,
}

var numberFields = []string{"familiarity", "affinity", "trust"}

// LevelOf parses a level string, including editor synonyms ("member", "associate", "close member", "know well").
func LevelOf(v string) (Level, bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "heard of", "associate":
		return LevelHeardOf, true
	case "knows", "member":
		return LevelKnows, true
	case "close", "close member", "know well":
		return LevelClose, true
	default:
		return "", false
	}
}

// PageKind returns "day", "story", "person", or "concept" based on relative path in either wiki layout.
func PageKind(relPath string) string {
	norm := filepath.ToSlash(relPath)
	parts := strings.Split(norm, "/")
	if len(parts) > 0 && parts[0] == "days" {
		return "day"
	}
	if len(parts) > 0 && parts[0] == "stories" {
		return "story"
	}
	if len(parts) > 0 && parts[0] == "characters" {
		return "person"
	}
	if len(parts) > 1 && parts[0] == "entities" && parts[1] == "characters" {
		return "person"
	}
	return "concept"
}

func isOlderPlace(relPath string) bool {
	norm := filepath.ToSlash(relPath)
	return strings.HasPrefix(norm, "entities/places/")
}

// ParsePage parses a World Wiki markdown file with optional YAML frontmatter, matching kazusa-ref memory/page.ts.
func ParsePage(raw string, relPath string) Page {
	normPath := filepath.ToSlash(relPath)
	id := strings.TrimSuffix(filepath.Base(normPath), ".md")
	kind := PageKind(normPath)

	var fm Frontmatter
	var problems []string
	body := raw
	var hasName, hasSummary bool

	if m := openingRe.FindStringSubmatchIndex(raw); m != nil {
		yamlText := raw[m[2]:m[3]]
		body = raw[m[1]:]
		parsedFM, fmProblems, hn, hs := parseFrontmatterYAML(yamlText, kind)
		fm = parsedFM
		hasName, hasSummary = hn, hs
		problems = append(problems, fmProblems...)
	}

	title, lead, sections, notes, history, openThreads, theyThinkOfMe, bodyProblems := parseBodyFull(body)
	problems = append(problems, bodyProblems...)

	name := fm.Name
	if !hasName {
		name = title
		if name == "" {
			name = id
		}
	}

	// Filter unique aliases not equal to name.
	aliasSeen := make(map[string]bool)
	var aliases []string
	for _, a := range fm.Aliases {
		if a == "" || a == name || aliasSeen[a] {
			continue
		}
		aliasSeen[a] = true
		aliases = append(aliases, a)
	}

	summary := fm.Summary
	if !hasSummary {
		summary = FirstSentence(lead)
	}

	// Split `everyone` out of `known`, filter out of `in`.
	var knownFiltered []GroupRef
	for _, g := range fm.Known {
		if strings.ToLower(g.Ref) == EveryoneRef {
			if fm.Everyone == "" {
				fm.Everyone = g.Level
			}
			continue
		}
		knownFiltered = append(knownFiltered, g)
	}
	fm.Known = knownFiltered

	var inFiltered []GroupRef
	for _, g := range fm.In {
		if strings.ToLower(g.Ref) == EveryoneRef {
			continue
		}
		inFiltered = append(inFiltered, g)
	}
	fm.In = inFiltered

	// Tiered links.
	summaryLinks := ExtractLinks(fm.Summary)
	leadLinks := ExtractLinks(lead)
	var connLinks []string
	for _, c := range fm.Connections {
		if c.To != "" {
			connLinks = append(connLinks, c.To)
		}
	}
	knowsLinks := append(append([]string(nil), leadLinks...), connLinks...)
	var closeLinks []string
	for _, s := range sections {
		if len(s.KnownBy) == 0 {
			closeLinks = append(closeLinks, ExtractLinks(s.Text)...)
		}
	}

	allSeen := make(map[string]bool)
	var allLinks []string
	addUnique := func(items []string) {
		for _, item := range items {
			if item != "" && !allSeen[item] {
				allSeen[item] = true
				allLinks = append(allLinks, item)
			}
		}
	}
	addUnique(summaryLinks)
	addUnique(ExtractLinks(body))
	addUnique(connLinks)

	if fm.PersonID == id {
		fm.PersonID = ""
	}
	shortName := ""
	if kind == "person" {
		shortName = fm.ShortName
	}

	storyDate := ""
	var storyStrength *float64
	if kind == "story" {
		storyDate = fm.Date
		storyStrength = fm.Strength
	}

	// Preserve existing fallback when raw has no frontmatter name but place_id is set on a different basename.
	// Note: kazusa-ref uses path.basename(relative, ".md") strictly as page.id.
	return Page{
		ID:            id,
		Kind:          kind,
		RelPath:       normPath,
		Length:        utf8.RuneCountInString(raw),
		Place:         fm.HasPlaceID || isOlderPlace(normPath),
		Group:         fm.Group,
		Name:          name,
		ShortName:     shortName,
		Aliases:       aliases,
		Summary:       summary,
		Lead:          lead,
		Sections:      sections,
		Notes:         notes,
		History:       history,
		OpenThreads:   openThreads,
		TheyThinkOfMe: theyThinkOfMe,
		Frontmatter:   fm,
		Seen:          fm.Seen,
		Touched:       fm.Touched,
		Said:          SaidIn(fm.Said),
		Date:          storyDate,
		Strength:      storyStrength,
		Links:         allLinks,
		LinksAt: TieredLinks{
			Heard: summaryLinks,
			Knows: knowsLinks,
			Close: closeLinks,
		},
		Problems: problems,
	}
}

func parseFrontmatterYAML(yamlText string, kind string) (Frontmatter, []string, bool, bool) {
	var fm Frontmatter
	var problems []string
	var hasName, hasSummary bool
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(yamlText), &doc); err != nil {
		return fm, []string{fmt.Sprintf("front matter is not YAML: %v", err)}, false, false
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return fm, nil, false, false
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return fm, []string{"front matter: expected a YAML mapping"}, false, false
	}

	var issues []string
	numSet := make(map[string]bool)
	for _, nf := range numberFields {
		numSet[nf] = true
	}

	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := root.Content[i]
		valNode := root.Content[i+1]
		key := keyNode.Value

		if numSet[key] {
			problems = append(problems, fmt.Sprintf("`%s` is a number; use `relation` words", key))
			continue
		}

		switch key {
		case "name":
			if s, ok := scalarString(valNode); ok {
				fm.Name = s
				hasName = true
			}
		case "short_name":
			if kind == "person" {
				if s, ok := scalarString(valNode); ok {
					fm.ShortName = strings.TrimSpace(s)
				}
			}
		case "aliases":
			fm.Aliases = parseTextsNode(valNode)
		case "summary":
			if s, ok := scalarString(valNode); ok {
				fm.Summary = s
				hasSummary = true
			}
		case "known":
			refs, bad := parseGroupsNode(valNode, "known")
			fm.Known = refs
			issues = append(issues, bad...)
		case "in":
			refs, bad := parseGroupsNode(valNode, "in")
			fm.In = refs
			issues = append(issues, bad...)
		case "groups":
			refs, bad := parseGroupsNode(valNode, "groups")
			fm.LegacyGroups = refs
			issues = append(issues, bad...)
		case "group":
			var b bool
			if err := valNode.Decode(&b); err == nil {
				fm.Group = b
			}
		case "place_id":
			if valNode.Tag != "!!null" {
				if s, ok := scalarString(valNode); ok {
					fm.PlaceID = s
					fm.HasPlaceID = true
				}
			}
		case "renown":
			if s, ok := scalarString(valNode); ok && validRenown[s] {
				fm.Renown = s
			}
		case "known_by":
			fm.KnownBy = parseTextsNode(valNode)
		case "parent":
			if s, ok := scalarString(valNode); ok {
				fm.Parent = s
			}
		case "home":
			if s, ok := scalarString(valNode); ok {
				fm.Home = s
			}
		case "relation":
			if s, ok := scalarString(valNode); ok {
				fm.Relation = s
			}
		case "friends":
			if valNode.Tag == "!!bool" {
				b := strings.EqualFold(strings.TrimSpace(valNode.Value), "true")
				fm.Friends = &b
			}
		case "learned":
			if s, ok := scalarString(valNode); ok {
				fm.Learned = s
			}
		case "peer_id":
			if s, ok := scalarString(valNode); ok {
				fm.PersonID = s
			}
		case "seen":
			if s, ok := scalarString(valNode); ok {
				fm.Seen = s
			}
		case "touched":
			fm.Touched = parseTextsNode(valNode)
		case "said":
			fm.Said = parseTextsNode(valNode)
		case "date":
			if s, ok := scalarString(valNode); ok {
				fm.Date = s
			}
		case "strength":
			var f float64
			if err := valNode.Decode(&f); err == nil && f >= 0 && f <= 100 {
				fm.Strength = &f
			}
		case "entry_minutes":
			var f float64
			if err := valNode.Decode(&f); err == nil {
				fm.EntryMinutes = &f
			}
		case "backdrop":
			if s, ok := scalarString(valNode); ok {
				fm.Backdrop = s
			}
		case "map":
			var mc MapCoord
			if err := valNode.Decode(&mc); err == nil {
				fm.Map = &mc
			}
		case "connections":
			var conns []Connection
			if err := valNode.Decode(&conns); err == nil {
				fm.Connections = conns
			}
		}
	}

	if len(issues) > 0 {
		problems = append([]string{"front matter: " + strings.Join(issues, "; ")}, problems...)
	}
	return fm, problems, hasName, hasSummary
}

func scalarString(n *yaml.Node) (string, bool) {
	if n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!null" || n.Tag == "!!bool" {
		return "", false
	}
	return n.Value, true
}

func parseTextsNode(n *yaml.Node) []string {
	if n == nil || n.Tag == "!!null" {
		return nil
	}
	var out []string
	switch n.Kind {
	case yaml.SequenceNode:
		for _, item := range n.Content {
			if s, ok := scalarString(item); ok {
				out = append(out, strings.TrimSpace(s))
			}
		}
	case yaml.ScalarNode:
		for _, part := range strings.Split(n.Value, ",") {
			out = append(out, strings.TrimSpace(part))
		}
	}
	return out
}

func parseGroupsNode(n *yaml.Node, field string) ([]GroupRef, []string) {
	if n == nil || n.Tag == "!!null" {
		return nil, nil
	}
	var out []GroupRef
	var issues []string
	switch n.Kind {
	case yaml.SequenceNode:
		for _, item := range n.Content {
			if item.Kind == yaml.MappingNode {
				issues = append(issues, fmt.Sprintf("%s must be strings or a mapping", field))
			} else if s, ok := scalarString(item); ok {
				if ref := strings.TrimSpace(s); ref != "" {
					out = append(out, GroupRef{Ref: ref, Level: LevelKnows})
				}
			}
		}
	case yaml.ScalarNode:
		for _, part := range strings.Split(n.Value, ",") {
			if ref := strings.TrimSpace(part); ref != "" {
				out = append(out, GroupRef{Ref: ref, Level: LevelKnows})
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(n.Content); i += 2 {
			ref := strings.TrimSpace(n.Content[i].Value)
			valNode := n.Content[i+1]
			valStr, ok := scalarString(valNode)
			if !ok {
				issues = append(issues, fmt.Sprintf("%s.%s: invalid level", field, ref))
				continue
			}
			lvl, ok := LevelOf(valStr)
			if !ok {
				issues = append(issues, fmt.Sprintf("%s.%s: invalid level %q", field, ref, valStr))
				continue
			}
			if ref != "" {
				out = append(out, GroupRef{Ref: ref, Level: lvl})
			}
		}
	default:
		issues = append(issues, fmt.Sprintf("%s: invalid format", field))
	}
	return out, issues
}

func bulletLines(body string) []string {
	var lines []string
	for _, rawLine := range strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n") {
		if strings.TrimSpace(rawLine) == "" {
			continue
		}
		if len(lines) > 0 && indentRe.MatchString(rawLine) && bulletStart.MatchString(lines[len(lines)-1]) {
			lines[len(lines)-1] = lines[len(lines)-1] + " " + strings.TrimSpace(rawLine)
		} else {
			lines = append(lines, strings.TrimSpace(rawLine))
		}
	}
	return lines
}

func listItems(body string) []string {
	var out []string
	for _, line := range bulletLines(body) {
		if m := bulletRe.FindStringSubmatch(line); len(m) == 2 {
			if item := strings.TrimSpace(m[1]); item != "" {
				out = append(out, item)
			}
		}
	}
	return out
}

func sectionOf(title, body string) Section {
	// Split on first blank line paragraph boundary.
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	parts := paragraphSep.Split(normalized, -1)
	first := ""
	if len(parts) > 0 {
		first = parts[0]
	}
	flat := strings.TrimSpace(wsRe.ReplaceAllString(first, " "))
	if m := knownByRe.FindStringSubmatch(flat); len(m) == 2 {
		var who []string
		for _, w := range strings.Split(m[1], ",") {
			if id := strings.TrimSpace(w); id != "" {
				who = append(who, id)
			}
		}
		rest := ""
		if len(parts) > 1 {
			rest = strings.TrimSpace(strings.Join(parts[1:], "\n\n"))
		}
		return Section{
			Title:   title,
			Text:    rest,
			KnownBy: who,
		}
	}
	return Section{
		Title: title,
		Text:  body,
	}
}

type rawBlock struct {
	hasHeading bool
	heading    string
	body       string
}

func parseBodyFull(body string) (
	h1 string,
	lead string,
	sections []Section,
	notes []Note,
	history []HistoryLine,
	openThreads []string,
	theyThinkOfMe string,
	problems []string,
) {
	lines := strings.Split(strings.ReplaceAll(body, "\r\n", "\n"), "\n")
	var blocks []rawBlock
	var cur []string
	hasHeading := false
	curHeading := ""
	fenced := false
	hasTitle := false

	flush := func() {
		blocks = append(blocks, rawBlock{
			hasHeading: hasHeading,
			heading:    curHeading,
			body:       strings.TrimSpace(strings.Join(cur, "\n")),
		})
		cur = nil
	}

	for _, line := range lines {
		if fenceRe.MatchString(line) {
			fenced = !fenced
		}
		if !fenced && !hasTitle && !hasHeading && strings.HasPrefix(line, "# ") {
			h1 = strings.TrimSpace(line[2:])
			hasTitle = true
			continue
		}
		if !fenced {
			if m := h2Re.FindStringSubmatch(line); len(m) == 2 {
				flush()
				hasHeading = true
				curHeading = m[1]
				continue
			}
		}
		cur = append(cur, line)
	}
	flush()

	for _, b := range blocks {
		if !b.hasHeading {
			lead = b.body
			continue
		}
		switch strings.ToLower(b.heading) {
		case "notes":
			for _, line := range bulletLines(b.body) {
				if m := noteRe.FindStringSubmatch(line); len(m) == 5 {
					notes = append(notes, Note{
						Date:      m[1],
						Source:    m[2],
						Certainty: m[3],
						Text:      m[4],
					})
				} else {
					snippet := strings.TrimSpace(line)
					if sr := []rune(snippet); len(sr) > 80 {
						snippet = string(sr[:80])
					}
					problems = append(problems, "malformed note: "+snippet)
				}
			}
		case "history":
			bl := bulletLines(b.body)
			hasDated := false
			for _, line := range bl {
				if historyRe.MatchString(line) {
					hasDated = true
					break
				}
			}
			if !hasDated {
				sections = append(sections, sectionOf(b.heading, b.body))
				break
			}
			for _, line := range bl {
				if m := historyRe.FindStringSubmatch(line); len(m) == 4 {
					history = append(history, HistoryLine{
						Date: m[1],
						News: m[2] != "",
						Text: m[3],
					})
				} else {
					snippet := strings.TrimSpace(line)
					if sr := []rune(snippet); len(sr) > 80 {
						snippet = string(sr[:80])
					}
					problems = append(problems, "malformed history: "+snippet)
				}
			}
		case "open threads":
			openThreads = listItems(b.body)
		case "what they think of me":
			theyThinkOfMe = strings.TrimSpace(wsRe.ReplaceAllString(b.body, " "))
		default:
			sections = append(sections, sectionOf(b.heading, b.body))
		}
	}
	return
}

func FirstSentence(text string) string {
	flat := strings.TrimSpace(wsRe.ReplaceAllString(text, " "))
	if flat == "" {
		return ""
	}
	runes := []rune(flat)
	for i := 1; i < len(runes); i++ {
		r := runes[i]
		if (r == '.' || r == '!' || r == '?' || r == '。' || r == '！' || r == '？') &&
			(i+1 == len(runes) || runes[i+1] == ' ' || runes[i+1] == '\t' || runes[i+1] == '\n') {
			return string(runes[:i+1])
		}
	}
	return flat
}

func ExtractLinks(text string) []string {
	matches := linkRe.FindAllStringSubmatch(text, -1)
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		id := strings.TrimSpace(m[1])
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

// PlainLinks replaces [[id|words]] with words, and [[id]] with nameFn(id).
func PlainLinks(text string, nameFn func(string) string) string {
	if nameFn == nil {
		nameFn = func(id string) string { return id }
	}
	return linkRe.ReplaceAllStringFunc(text, func(match string) string {
		inner := match[2 : len(match)-2]
		if id, words, ok := strings.Cut(inner, "|"); ok {
			if w := strings.TrimSpace(words); w != "" {
				return w
			}
			return nameFn(strings.TrimSpace(id))
		}
		return nameFn(strings.TrimSpace(inner))
	})
}
