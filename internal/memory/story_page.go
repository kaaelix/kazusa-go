package memory

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

// Linkable is a page a story can link to, with the names it may go by (`memory/story-page.ts`).
type Linkable struct {
	ID    string
	Names []string
}

// StoryTold is a part of a story and what the whole of it comes to by now (`StoryTold`).
type StoryTold struct {
	Title string
	What  string
	Date  string
	Seen  string
	Told  string
}

const (
	storySlugChars = 60
	storySaidKept  = 40
)

var (
	reStoryLinks      = regexp.MustCompile(`\[\[[^\]]*\]\]`)
	reStoryBracket    = regexp.MustCompile(`[[\]|]+`)
	reStorySlugBad    = regexp.MustCompile(`[^a-z0-9]+`)
	reStoryH2         = regexp.MustCompile(`(?m)^## (.+?)[ \t]*$`)
	reStoryAfterParts = regexp.MustCompile(`(?m)^## (?:Linked stories|Notes)[ \t]*$`)
	reVisitorSplit    = regexp.MustCompile(`[|([（【]`)
)

func flatStory(text string) string {
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(text, " "))
}

// foldLatinRune strips common Latin accents without external dependencies.
func foldLatinRune(r rune) rune {
	switch r {
	case 'à', 'á', 'â', 'ã', 'ä', 'å', 'ā', 'ă', 'ą':
		return 'a'
	case 'À', 'Á', 'Â', 'Ã', 'Ä', 'Å', 'Ā', 'Ă', 'Ą':
		return 'a'
	case 'ç', 'ć', 'ĉ', 'ċ', 'č', 'Ç', 'Ć', 'Ĉ', 'Ċ', 'Č':
		return 'c'
	case 'ď', 'đ', 'Ď', 'Đ':
		return 'd'
	case 'è', 'é', 'ê', 'ë', 'ē', 'ĕ', 'ė', 'ę', 'ě', 'È', 'É', 'Ê', 'Ë', 'Ē', 'Ĕ', 'Ė', 'Ę', 'Ě':
		return 'e'
	case 'ì', 'í', 'î', 'ï', 'ĩ', 'ī', 'ĭ', 'į', 'ı', 'Ì', 'Í', 'Î', 'Ï', 'Ĩ', 'Ī', 'Ĭ', 'Į':
		return 'i'
	case 'ñ', 'ń', 'ņ', 'ň', 'Ñ', 'Ń', 'Ņ', 'Ň':
		return 'n'
	case 'ò', 'ó', 'ô', 'õ', 'ö', 'ø', 'ō', 'ŏ', 'ő', 'Ò', 'Ó', 'Ô', 'Õ', 'Ö', 'Ø', 'Ō', 'Ŏ', 'Ő':
		return 'o'
	case 'ù', 'ú', 'û', 'ü', 'ũ', 'ū', 'ŭ', 'ů', 'ű', 'ų', 'Ù', 'Ú', 'Û', 'Ü', 'Ũ', 'Ū', 'Ŭ', 'Ů', 'Ű', 'Ų':
		return 'u'
	case 'ý', 'ÿ', 'ŷ', 'Ý', 'Ÿ', 'Ŷ':
		return 'y'
	case 'š', 'ś', 'ŝ', 'ş', 'Š', 'Ś', 'Ŝ', 'Ş':
		return 's'
	case 'ž', 'ź', 'ż', 'Ž', 'Ź', 'Ż':
		return 'z'
	case 'ł', 'Ł':
		return 'l'
	}
	return unicode.ToLower(r)
}

// StoryID builds a unique story page id (`storyId` in `memory/story-page.ts`).
func StoryID(date, about string, isTaken func(id string) bool) string {
	var b strings.Builder
	for _, r := range about {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		b.WriteRune(foldLatinRune(r))
	}
	slug := reStorySlugBad.ReplaceAllString(b.String(), "-")
	if len(slug) > storySlugChars {
		slug = slug[:storySlugChars]
	}
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "story"
	}
	base := date + "-" + slug
	n := 1
	cand := base
	for isTaken != nil && isTaken(cand) {
		n++
		cand = fmt.Sprintf("%s-%d", base, n)
	}
	return cand
}

// LinkTo formats a wikilink `[[id|label]]` sanitizing brackets/pipes (`linkTo`).
func LinkTo(id, label string) string {
	cleaned := flatStory(reStoryBracket.ReplaceAllString(label, " "))
	return "[[" + id + "|" + cleaned + "]]"
}

func isStoryLetter(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_'
}

func isStoryLatinStart(s string) bool {
	for _, r := range s {
		return unicode.In(r, unicode.Latin)
	}
	return false
}

func nameAt(text, name string, taken [][2]int) int {
	if utf8.RuneCountInString(name) <= 1 {
		return -1
	}
	latin := isStoryLatinStart(name)
	offset := 0
	for offset <= len(text) {
		idx := strings.Index(text[offset:], name)
		if idx < 0 {
			return -1
		}
		at := offset + idx
		end := at + len(name)
		bad := false
		if latin {
			if at > 0 {
				prev, _ := utf8.DecodeLastRuneInString(text[:at])
				if isStoryLetter(prev) || prev == '-' {
					bad = true
				}
			}
			if !bad && end < len(text) {
				next, _ := utf8.DecodeRuneInString(text[end:])
				if isStoryLetter(next) {
					bad = true
				}
			}
		}
		if !bad {
			for _, span := range taken {
				if at >= span[0] && at < span[1] {
					bad = true
					break
				}
			}
		}
		if !bad {
			return at
		}
		_, sz := utf8.DecodeRuneInString(text[at:])
		offset = at + sz
	}
	return -1
}

// HasName reports whether any name appears as a whole word in text (`hasName`).
func HasName(text string, names []string) bool {
	for _, name := range names {
		if nameAt(text, name, nil) >= 0 {
			return true
		}
	}
	return false
}

// VisitorNames returns the name variants a visitor goes by (`visitorNames` in `memory/story-page.ts`).
func VisitorNames(name string) []string {
	parts := reVisitorSplit.Split(name, 2)
	short := strings.TrimRightFunc(parts[0], func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	seen := make(map[string]bool)
	out := make([]string, 0)
	add := func(s string) {
		if utf8.RuneCountInString(s) <= 1 {
			return
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
		r, sz := utf8.DecodeRuneInString(s)
		up := string(unicode.ToUpper(r)) + s[sz:]
		if !seen[up] {
			seen[up] = true
			out = append(out, up)
		}
	}
	add(name)
	add(short)
	return out
}

// WithLinks converts the first mention of each page in text into a wikilink (`withLinks`).
func WithLinks(text string, pages []Linkable) string {
	linked := text
	done := make(map[string]bool)
	type pair struct {
		id   string
		name string
	}
	var called []pair
	for _, p := range pages {
		for _, n := range p.Names {
			called = append(called, pair{id: p.ID, name: n})
		}
	}
	sort.SliceStable(called, func(i, j int) bool {
		return utf8.RuneCountInString(called[i].name) > utf8.RuneCountInString(called[j].name)
	})
	for _, c := range called {
		if done[c.id] {
			continue
		}
		locs := reStoryLinks.FindAllStringIndex(linked, -1)
		taken := make([][2]int, len(locs))
		for i, loc := range locs {
			taken[i] = [2]int{loc[0], loc[1]}
		}
		at := nameAt(linked, c.name, taken)
		if at < 0 {
			continue
		}
		linked = linked[:at] + LinkTo(c.id, c.name) + linked[at+len(c.name):]
		done[c.id] = true
	}
	return linked
}

func storyParagraphs(text string) string {
	ps := markdown.ParagraphsOf(text)
	for i, p := range ps {
		ps[i] = flatStory(p)
	}
	return strings.Join(ps, "\n\n")
}

func storyPartOf(story StoryTold, touched []Linkable, before string) string {
	day := ShortDate(story.Date)
	matches := reStoryH2.FindAllStringSubmatch(before, -1)
	last := ""
	if len(matches) > 0 {
		last = matches[len(matches)-1][1]
	}
	prefix := ""
	if last != day {
		prefix = "## " + day + "\n\n"
	}
	return prefix + WithLinks(storyParagraphs(story.Told), touched)
}

func storyStanding(raw string, story StoryTold, touched []Linkable) string {
	parsed := markdown.ParsePage(raw, "stories/story.md")
	seenSet := make(map[string]bool)
	var all []string
	for _, id := range parsed.Touched {
		if !seenSet[id] {
			seenSet[id] = true
			all = append(all, id)
		}
	}
	for _, t := range touched {
		if !seenSet[t.ID] {
			seenSet[t.ID] = true
			all = append(all, t.ID)
		}
	}
	if all == nil {
		all = []string{}
	}
	touchedJSON := marshalNoEscape(all)
	out := WithLead(raw, WithLinks(flatStory(story.What), touched))
	out = WithField(out, "seen", story.Seen)
	out = WithField(out, "touched", touchedJSON)
	return out
}

// StoryText renders a brand-new story wiki page (`storyText` in `memory/story-page.ts`).
func StoryText(story StoryTold, touched []Linkable) string {
	title := flatStory(story.Title)
	titleJSON := marshalNoEscape(title)
	raw := strings.Join([]string{
		"---",
		"name: " + titleJSON,
		"date: " + story.Date,
		"---",
		"",
		"# " + title,
		"",
		storyPartOf(story, touched, ""),
		"",
	}, "\n")
	return storyStanding(raw, story, touched)
}

// WithPart appends the next part to an existing story page (`withPart` in `memory/story-page.ts`).
func WithPart(raw string, story StoryTold, touched []Linkable) string {
	loc := reStoryAfterParts.FindStringIndex(raw)
	before := raw
	if loc != nil {
		before = raw[:loc[0]]
	}
	part := storyPartOf(story, touched, before)
	var updated string
	if loc == nil {
		updated = strings.TrimRight(raw, " \t\r\n") + "\n\n" + part + "\n"
	} else {
		updated = raw[:loc[0]] + part + "\n\n" + raw[loc[0]:]
	}
	return storyStanding(updated, story, touched)
}

// WithStrength records a story's strength, never lowering an existing higher value (`withStrength`).
func WithStrength(raw string, strength float64) string {
	parsed := markdown.ParsePage(raw, "stories/story.md")
	cur := 0.0
	if parsed.Strength != nil {
		cur = *parsed.Strength
	}
	best := math.Max(strength, cur)
	return WithField(raw, "strength", strconv.FormatFloat(best, 'f', -1, 64))
}

// WithStory links two stories under `## Linked stories`, once (`withStory`).
func WithStory(raw, how string, other StoryRef) string {
	links := strings.TrimSpace(SectionOf(raw, markdown.SectionLinked))
	if strings.Contains(links, "[["+other.ID+"|") {
		return raw
	}
	body := links + "\n- " + how + " " + LinkTo(other.ID, other.Name)
	return WithSection(raw, markdown.SectionLinked, strings.TrimSpace(body))
}

// WithSaid merges chat stretches into frontmatter `said`, ordered by `from`, keeping latest 40 (`withSaid`).
func WithSaid(raw string, more []Said) string {
	if len(more) == 0 {
		return raw
	}
	parsed := markdown.ParsePage(raw, "stories/story.md")
	all := make(map[string]Said)
	for _, one := range append(append([]Said(nil), parsed.Said...), more...) {
		key := fmt.Sprintf("%s#%d-%d", one.ChatID, one.From, one.To)
		all[key] = one
	}
	type entry struct {
		key  string
		said Said
	}
	list := make([]entry, 0, len(all))
	for k, s := range all {
		list = append(list, entry{key: k, said: s})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].said.From != list[j].said.From {
			return list[i].said.From < list[j].said.From
		}
		return list[i].key < list[j].key
	})
	if len(list) > storySaidKept {
		list = list[len(list)-storySaidKept:]
	}
	latest := make([]string, len(list))
	for i, e := range list {
		latest[i] = e.key
	}
	encoded := marshalNoEscape(latest)
	return WithField(raw, "said", encoded)
}

// CallNamesOf returns all names a character answers to, mirroring `namesOf` in `decision-context.ts`.
func CallNamesOf(id string, page *markdown.Page) []string {
	raw := []string{id}
	if page != nil {
		if page.Name != "" {
			raw = append(raw, page.Name)
		}
		raw = append(raw, page.Aliases...)
		if page.ShortName != "" {
			raw = append(raw, page.ShortName)
		} else if fields := strings.Fields(page.Name); len(fields) > 0 && utf8.RuneCountInString(fields[0]) >= 3 {
			raw = append(raw, fields[0])
		}
	}
	seen := make(map[string]bool)
	var out []string
	for _, n := range raw {
		t := strings.TrimSpace(n)
		if t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}
