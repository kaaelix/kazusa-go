package memory

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

const (
	MoreWordsMin     = 12
	MaxPassages      = 3
	MaxFocusNotes    = 3
	MaxStories       = 2
	MaxWholeStories  = 1
	RecallEntryWords = 120
	PassageFloor     = 0.45
)

var (
	renderMonths    = []string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
	reRenderWS      = regexp.MustCompile(`\s+`)
	reToldBy        = regexp.MustCompile(`^told by (.+)$`)
	reOverheard     = regexp.MustCompile(`^overheard (.+)$`)
	reStripSpeaker  = regexp.MustCompile(`^[^:]*:\s*`)
)

// RenderOptions configures `RenderOnYourMind`.
type RenderOptions struct {
	MaxTokens int
	Estimate  func(text string) int
	NameOf    func(id string) string
	Focus     *Focus
	Whole     map[string]bool
	More      func(entity RenderEntityInput, words int) string
}

// Focus specifies the sim timestamp for focused `On your mind` rendering.
type Focus struct {
	Now int64
}

// RenderEntityInput mirrors `Entity` for `memory/render.ts`.
type RenderEntityInput struct {
	ID        string
	Personal  *markdown.Page
	World     *markdown.Page
	Knowledge Knowledge
	Signals   []RetrievalSignal
	Score     float64
	Matched   bool
	Groups    []string
	History   []markdown.HistoryLine
	Reached   []string
	Passages  []ScoredPassage
	Recalled  *float64
}

// ScoredPassage represents a retrieved wiki passage with its relevance score.
type ScoredPassage struct {
	Text  string
	Score float64
}

// EntityPart mirrors `EntityPart` in kazusa-ref `memory/render.ts`.
type EntityPart struct {
	Kind    string
	Text    string
	Passage string
	Date    string
}

func flattenRender(s string) string {
	return strings.TrimSpace(reRenderWS.ReplaceAllString(s, " "))
}

func shortRenderDate(date string) string {
	parts := strings.Split(date, "-")
	if len(parts) < 3 {
		return date
	}
	m, err := strconv.Atoi(parts[1])
	d, err2 := strconv.Atoi(parts[2])
	if err != nil || err2 != nil || m < 1 || m > 12 {
		return date
	}
	return fmt.Sprintf("%s %d", renderMonths[m-1], d)
}

// ShortDate formats `YYYY-MM-DD` as `Nov 22`.
func ShortDate(date string) string {
	return shortRenderDate(date)
}

func entityLabel(e RenderEntityInput) string {
	p := e.Personal
	if p == nil {
		p = e.World
	}
	if p != nil && p.Kind == "story" {
		if p.Date != "" {
			return fmt.Sprintf("%s (%s)", p.Name, shortRenderDate(p.Date))
		}
		return p.Name
	}
	name := ""
	id := e.ID
	if e.World != nil && e.World.Name != "" {
		name = e.World.Name
	} else if p != nil {
		name = p.Name
	}
	if p != nil && p.Frontmatter.PersonID != "" {
		id = p.Frontmatter.PersonID
	} else if e.World != nil && e.World.Frontmatter.PersonID != "" {
		id = e.World.Frontmatter.PersonID
	}
	return fmt.Sprintf("%s `%s`", name, id)
}

func paragraphsIn(page *markdown.Page, text string) (string, []string) {
	if page == nil || page.Kind != "story" {
		return text, nil
	}
	ps := markdown.ParagraphsOf(text)
	if len(ps) == 0 {
		return "", nil
	}
	return ps[0], ps[1:]
}

func nameOrID(nameOf func(string) string, id string) string {
	if nameOf != nil {
		if n := nameOf(id); n != "" {
			return n
		}
	}
	return id
}

func renderNoteLine(n markdown.Note, nameOf func(string) string) string {
	how := n.Source
	if m := reToldBy.FindStringSubmatch(n.Source); len(m) == 2 {
		how = nameOrID(nameOf, m[1]) + " told you"
	} else if m := reOverheard.FindStringSubmatch(n.Source); len(m) == 2 {
		how = "you overheard " + nameOrID(nameOf, m[1])
	} else {
		switch n.Source {
		case "seen it":
			how = "you saw"
		case "read it":
			how = "you read"
		case "my guess":
			how = "your guess"
		case "always known":
			how = "you've long known"
		}
	}
	hedge := ""
	if n.Certainty != "" && n.Certainty != "sure" {
		hedge = " (" + n.Certainty + ")"
	}
	return fmt.Sprintf("  - %s, %s: %s%s", shortRenderDate(n.Date), how, n.Text, hedge)
}

func depthAtLeast(d Depth, min Depth) bool {
	return depthOrder[d] >= depthOrder[min]
}

// RenderEntity mirrors `renderEntity` in kazusa-ref `memory/render.ts`.
func RenderEntity(e RenderEntityInput, nameOf func(string) string, shown map[string]bool) string {
	keep := func(text string) bool { return shown == nil || shown[text] }
	flat := func(text string) string {
		return flattenRender(markdown.PlainLinks(text, func(id string) string { return nameOrID(nameOf, id) }))
	}
	own := e.Personal
	canon := e.World
	rel := ""
	if own != nil && own.Frontmatter.Relation != "" {
		rel = " (" + own.Frontmatter.Relation + ")"
	}
	familiar := depthAtLeast(e.Knowledge.Depth, DepthFamiliar)
	summaryRaw := ""
	if canon != nil {
		summaryRaw = canon.Summary
	} else if own != nil {
		summaryRaw = own.Summary
	}
	summaryText := flat(summaryRaw)
	summary := ""
	if summaryText != "" && keep(summaryText) {
		summary = summaryText
	}
	lead := ""
	if canon != nil && familiar {
		l := flat(canon.Lead)
		if keep(l) {
			lead = l
		}
	}
	world := ""
	if canon != nil {
		if lead != "" && strings.Contains(lead, summary) {
			world = lead
		} else if summary != "" && lead != "" {
			world = summary + " " + lead
		} else if summary != "" {
			world = summary
		} else {
			world = lead
		}
	}
	ownView := ""
	if own != nil {
		raw := own.Lead
		if raw == "" {
			raw = own.Summary
		}
		ownView = flat(raw)
	}
	mine := ""
	if keep(ownView) {
		mine = ownView
	}
	view := world
	if view == "" {
		view = mine
	}
	if view == "" && canon == nil {
		view = summary
	}
	through := ""
	if e.Knowledge.Through != "" {
		through = nameOrID(nameOf, e.Knowledge.Through)
	}
	thing := "it"
	if canon != nil && canon.Kind == "person" {
		thing = "them"
	}
	hedge := ""
	if own == nil {
		if e.Knowledge.Depth == DepthHeardOf {
			if through != "" {
				hedge = fmt.Sprintf(" (you've only heard of %s, through %s)", thing, through)
			} else {
				hedge = fmt.Sprintf(" (you've only heard of %s)", thing)
			}
		} else if through != "" {
			hedge = fmt.Sprintf(" (through %s)", through)
		}
	}
	head := entityLabel(e) + rel + ":"
	if view != "" {
		head += " " + view
	}
	head += hedge
	if len(e.Groups) > 0 && (shown == nil || summary != "") {
		gn := make([]string, len(e.Groups))
		for i, id := range e.Groups {
			gn[i] = nameOrID(nameOf, id)
		}
		head += " In: " + strings.Join(gn, ", ") + "."
	}
	if world != "" && mine != "" && mine != world {
		head += " Your view: " + mine
	}
	if own != nil && own.TheyThinkOfMe != "" {
		if g := flat(own.TheyThinkOfMe); keep(g) {
			head += " You guess they think: " + g
		}
	}
	if own != nil {
		var threads []string
		for _, t := range own.OpenThreads {
			ft := flat(t)
			if keep(ft) {
				threads = append(threads, ft)
			}
		}
		if len(threads) > 0 {
			head += " Unfinished: " + strings.Join(threads, "; ")
		}
	}
	lines := []string{head}
	if own != nil {
		notes := append([]markdown.Note(nil), own.Notes...)
		sort.SliceStable(notes, func(i, j int) bool { return notes[i].Date > notes[j].Date })
		for _, n := range notes {
			ft := flat(n.Text)
			if keep(ft) {
				nc := n
				nc.Text = ft
				lines = append(lines, renderNoteLine(nc, nameOf))
			}
		}
	}
	for _, h := range e.History {
		ft := flat(h.Text)
		if keep(ft) {
			news := ""
			if h.News {
				news = ", the news"
			}
			lines = append(lines, fmt.Sprintf("  - %s%s: %s", shortRenderDate(h.Date), news, ft))
		}
	}
	if e.Knowledge.Depth == DepthIntimate && canon != nil {
		for _, sec := range canon.Sections {
			if len(sec.KnownBy) > 0 {
				continue
			}
			line := sec.Title + ": " + flat(sec.Text)
			if keep(line) {
				lines = append(lines, line)
			}
		}
		for _, n := range canon.Notes {
			ft := flat(n.Text)
			if keep(ft) {
				nc := n
				nc.Text = ft
				lines = append(lines, renderNoteLine(nc, nameOf))
			}
		}
		var open []string
		for _, t := range canon.OpenThreads {
			ft := flat(t)
			if keep(ft) {
				open = append(open, ft)
			}
		}
		if len(open) > 0 {
			lines = append(lines, strings.Join(open, "; "))
		}
	}
	if own != nil {
		for _, sec := range own.Sections {
			first, rest := paragraphsIn(own, sec.Text)
			line := sec.Title + ": " + flat(first)
			if keep(line) {
				lines = append(lines, line)
			}
			for _, r := range rest {
				fr := flat(r)
				if keep(fr) {
					lines = append(lines, fr)
				}
			}
		}
	}
	return strings.Join(lines, "\n")
}

// EntityParts mirrors `entityParts` in kazusa-ref `memory/render.ts`.
func EntityParts(e RenderEntityInput, nameOf func(string) string) []EntityPart {
	flat := func(text string) string {
		return flattenRender(markdown.PlainLinks(text, func(id string) string { return nameOrID(nameOf, id) }))
	}
	own := e.Personal
	canon := e.World
	familiar := depthAtLeast(e.Knowledge.Depth, DepthFamiliar)
	rel := ""
	if own != nil && own.Frontmatter.Relation != "" {
		rel = " (" + own.Frontmatter.Relation + ")"
	}
	parts := []EntityPart{{Kind: "name", Text: entityLabel(e) + rel}}
	summaryRaw := ""
	if canon != nil {
		summaryRaw = canon.Summary
	} else if own != nil {
		summaryRaw = own.Summary
	}
	summary := flat(summaryRaw)
	lead := ""
	if canon != nil && familiar {
		lead = flat(canon.Lead)
	}
	mine := ""
	mineRaw := ""
	if own != nil {
		mineRaw = own.Lead
		if mineRaw == "" {
			mineRaw = own.Summary
		}
		mine = flat(mineRaw)
	}
	if summary != "" {
		parts = append(parts, EntityPart{Kind: "summary", Text: summary, Passage: summaryRaw})
	}
	if lead != "" && lead != summary {
		parts = append(parts, EntityPart{Kind: "lead", Text: lead, Passage: canon.Lead})
	}
	if mine != "" && mine != summary && mine != lead {
		parts = append(parts, EntityPart{Kind: "view", Text: mine, Passage: mineRaw})
	}
	if own != nil && own.TheyThinkOfMe != "" {
		parts = append(parts, EntityPart{Kind: "guess", Text: flat(own.TheyThinkOfMe), Passage: own.TheyThinkOfMe})
	}
	if own != nil {
		for _, t := range own.OpenThreads {
			parts = append(parts, EntityPart{Kind: "thread", Text: flat(t), Passage: t})
		}
		for _, n := range own.Notes {
			parts = append(parts, EntityPart{Kind: "note", Text: flat(n.Text), Passage: n.Text, Date: n.Date})
		}
	}
	for _, h := range e.History {
		parts = append(parts, EntityPart{Kind: "history", Text: flat(h.Text), Passage: h.Text, Date: h.Date})
	}
	if e.Knowledge.Depth == DepthIntimate && canon != nil {
		for _, sec := range canon.Sections {
			if len(sec.KnownBy) == 0 {
				parts = append(parts, EntityPart{Kind: "section", Text: sec.Title + ": " + flat(sec.Text)})
			}
		}
		for _, n := range canon.Notes {
			parts = append(parts, EntityPart{Kind: "note", Text: flat(n.Text), Passage: n.Text, Date: n.Date})
		}
		for _, t := range canon.OpenThreads {
			parts = append(parts, EntityPart{Kind: "thread", Text: flat(t), Passage: t})
		}
	}
	if own != nil {
		for _, sec := range own.Sections {
			first, rest := paragraphsIn(own, sec.Text)
			parts = append(parts, EntityPart{Kind: "section", Text: sec.Title + ": " + flat(first)})
			for _, r := range rest {
				parts = append(parts, EntityPart{Kind: "account", Text: flat(r)})
			}
		}
	}
	return parts
}

func isPartReached(part EntityPart, e RenderEntityInput, nameOf func(string) string) bool {
	if len(e.Reached) == 0 {
		return false
	}
	if part.Kind == "view" && e.Personal != nil {
		key := strings.Join(append(append([]string{e.Personal.Name}, e.Personal.Aliases...), e.Personal.Summary), " · ")
		for _, r := range e.Reached {
			if r == key {
				return true
			}
		}
	}
	if part.Passage != "" {
		for _, r := range e.Reached {
			if r == part.Passage || (part.Kind == "summary" && strings.Contains(r, part.Passage)) {
				return true
			}
		}
		return false
	}
	if part.Kind == "section" {
		for _, r := range e.Reached {
			stripped := reStripSpeaker.ReplaceAllString(r, "")
			words := flattenRender(markdown.PlainLinks(stripped, func(id string) string { return nameOrID(nameOf, id) }))
			if len([]rune(words)) >= 12 && strings.Contains(part.Text, words) {
				return true
			}
		}
	}
	return false
}

func IsRecentDay(e RenderEntityInput, f Focus) bool {
	if e.Personal == nil || e.Personal.Kind != "day" {
		return false
	}
	cutoff := time.UnixMilli(f.Now - 86_400_000).UTC().Format("2006-01-02")
	return e.ID >= cutoff
}

// InFocus mirrors `inFocus` in kazusa-ref `memory/render.ts`.
func InFocus(e RenderEntityInput, nameOf func(string) string, f Focus) map[string]bool {
	front := false
	for _, s := range e.Signals {
		if s == SigSeed || s == SigMention {
			front = true
			break
		}
	}
	parts := EntityParts(e, nameOf)
	out := map[string]bool{}
	if e.Personal != nil && e.Personal.Kind == "day" {
		recent := IsRecentDay(e, f)
		for _, p := range parts {
			if recent || p.Kind == "name" || p.Kind == "summary" {
				out[p.Text] = true
			}
		}
		return out
	}
	if e.Personal != nil && e.Personal.Kind == "story" && (front || (e.Recalled != nil && *e.Recalled >= PassageFloor)) {
		for _, p := range parts {
			if p.Kind != "account" && (p.Kind != "section" || strings.HasPrefix(p.Text, markdown.SectionLinked+":")) {
				out[p.Text] = true
			}
		}
		return out
	}
	var reachedNotes []EntityPart
	for _, p := range parts {
		if p.Kind == "note" && isPartReached(p, e, nameOf) {
			reachedNotes = append(reachedNotes, p)
		}
	}
	sort.SliceStable(reachedNotes, func(i, j int) bool { return reachedNotes[i].Date > reachedNotes[j].Date })
	if len(reachedNotes) > MaxFocusNotes {
		reachedNotes = reachedNotes[:MaxFocusNotes]
	}
	noteSet := map[string]bool{}
	for _, n := range reachedNotes {
		noteSet[n.Text] = true
	}
	for _, p := range parts {
		if p.Kind == "name" ||
			noteSet[p.Text] ||
			(p.Kind == "thread" && isPartReached(p, e, nameOf)) ||
			(front && (p.Kind == "summary" ||
				(p.Kind == "section" && strings.HasPrefix(p.Text, markdown.SectionLately+":")) ||
				(p.Kind == "section" && strings.HasPrefix(p.Text, SectionLearned+":")) ||
				p.Kind == "thread" ||
				p.Kind == "guess")) {
			out[p.Text] = true
		}
	}
	return out
}

func heldWords(full, shown string) int {
	left := map[string]int{}
	for _, w := range strings.Fields(shown) {
		left[w]++
	}
	held := 0
	for _, w := range strings.Fields(full) {
		if left[w] > 0 {
			left[w]--
		} else {
			held++
		}
	}
	return held
}

// RenderOnYourMind mirrors `renderOnYourMind` in kazusa-ref `memory/render.ts`.
func RenderOnYourMind(entities []RenderEntityInput, opts RenderOptions) (text string, ids []string) {
	if opts.Estimate == nil {
		opts.Estimate = func(s string) int { return int(math.Ceil(float64(len([]rune(s))) / 4.0)) }
	}
	var parts []string
	remaining := opts.MaxTokens
	passagesLeft := MaxPassages
	recentDayLeft := 1
	olderDayLeft := 1
	storiesLeft := MaxStories
	wholeLeft := MaxWholeStories
	for _, e := range entities {
		if opts.Focus != nil && e.Personal != nil && e.Personal.Kind == "day" {
			if IsRecentDay(e, *opts.Focus) {
				if recentDayLeft <= 0 {
					continue
				}
				recentDayLeft--
			} else {
				if olderDayLeft <= 0 {
					continue
				}
				olderDayLeft--
			}
		}
		isStory := e.Personal != nil && e.Personal.Kind == "story"
		if opts.Focus != nil && isStory && storiesLeft <= 0 {
			continue
		}
		var shown map[string]bool
		if opts.Focus != nil {
			shown = InFocus(e, opts.NameOf, *opts.Focus)
		}
		rendered := RenderEntity(e, opts.NameOf, shown)
		passage := ""
		if shown != nil && passagesLeft > 0 && !isStory && (e.Personal == nil || e.Personal.Kind != "day") {
			for _, cand := range e.Passages {
				if cand.Score < PassageFloor {
					continue
				}
				fp := flattenRender(markdown.PlainLinks(cand.Text, func(id string) string { return nameOrID(opts.NameOf, id) }))
				if !strings.Contains(rendered, fp) {
					passage = fp
					break
				}
			}
		}
		if shown != nil && len(shown) <= 1 && passage == "" {
			continue
		}
		mentioned := false
		for _, sig := range e.Signals {
			if sig == SigMention {
				mentioned = true
				break
			}
		}
		if shown != nil && isStory && wholeLeft > 0 && (opts.Whole[e.ID] || mentioned) {
			whole := RenderEntity(e, opts.NameOf, nil)
			cost := opts.Estimate(whole)
			if len(parts) > 0 {
				cost += opts.Estimate("\n")
			}
			if cost <= remaining {
				parts = append(parts, whole)
				ids = append(ids, e.ID)
				remaining -= cost
				storiesLeft--
				wholeLeft--
				continue
			}
		}
		entry := rendered
		if passage != "" {
			entry = rendered + "\n  " + passage
		}
		if shown != nil && opts.More != nil {
			held := heldWords(RenderEntity(e, opts.NameOf, nil), entry)
			if held >= MoreWordsMin {
				if more := opts.More(e, held); more != "" {
					if idx := strings.IndexByte(entry, '\n'); idx >= 0 {
						entry = entry[:idx] + " " + more + entry[idx:]
					} else {
						entry += " " + more
					}
				}
			}
		}
		cost := opts.Estimate(entry)
		if len(parts) > 0 {
			cost += opts.Estimate("\n")
		}
		if cost > remaining {
			continue
		}
		parts = append(parts, entry)
		ids = append(ids, e.ID)
		remaining -= cost
		if passage != "" {
			passagesLeft--
		}
		if isStory {
			storiesLeft--
		}
	}
	return strings.Join(parts, "\n"), ids
}

// RenderRoster mirrors `renderRoster` in kazusa-ref `memory/render.ts`.
func RenderRoster(pages []markdown.Page, limit int, worldName func(id string) string, scores map[string]float64, exclude map[string]bool) string {
	var people []markdown.Page
	for _, p := range pages {
		personKey := p.Frontmatter.PersonID
		if personKey == "" {
			personKey = p.ID
		}
		if p.Kind != "person" || strings.HasPrefix(personKey, "guest:") || exclude[p.ID] {
			continue
		}
		if p.Frontmatter.PersonID != "" && exclude[p.Frontmatter.PersonID] {
			continue
		}
		people = append(people, p)
	}
	scoreOf := func(id string) float64 {
		if v, ok := scores[id]; ok {
			return v
		}
		return math.Inf(-1)
	}
	sort.Slice(people, func(i, j int) bool {
		si, sj := scoreOf(people[i].ID), scoreOf(people[j].ID)
		if si != sj {
			return si > sj
		}
		return people[i].ID < people[j].ID
	})
	if limit <= 0 {
		return ""
	}
	if len(people) > limit {
		people = people[:limit]
	}
	out := make([]string, len(people))
	for i, p := range people {
		name := p.Name
		if worldName != nil {
			if wn := worldName(p.ID); wn != "" {
				name = wn
			}
		}
		id := p.ID
		if p.Frontmatter.PersonID != "" {
			id = p.Frontmatter.PersonID
		}
		rel := ""
		if p.Frontmatter.Relation != "" {
			rel = " (" + p.Frontmatter.Relation + ")"
		}
		out[i] = fmt.Sprintf("%s `%s`%s", name, id, rel)
	}
	return strings.Join(out, "; ")
}

// RecallEntry mirrors `recallEntry` in kazusa-ref `memory/render.ts`.
func RecallEntry(e RenderEntityInput, nameOf func(string) string, query string, more func(words int) string, isSought ...bool) string {
	whole := RenderEntity(e, nameOf, nil)
	page := e.World
	if page == nil {
		page = e.Personal
	}
	asked := strings.ToLower(query)
	named := len(isSought) > 0 && isSought[0]
	names := []string{e.ID}
	if page != nil {
		names = append(names, page.Name)
		names = append(names, page.Aliases...)
	}
	for _, n := range names {
		if len([]rune(n)) > 1 && strings.Contains(asked, strings.ToLower(n)) {
			named = true
			break
		}
	}
	if named {
		return whole
	}
	count := 0
	var kept []string
	for _, line := range strings.Split(whole, "\n") {
		words := strings.Fields(line)
		if count+len(words) > RecallEntryWords {
			if len(kept) == 0 {
				kept = append(kept, strings.Join(words[:RecallEntryWords], " "))
			}
			break
		}
		kept = append(kept, line)
		count += len(words)
	}
	shown := strings.Join(kept, "\n")
	held := heldWords(whole, shown)
	if held < MoreWordsMin {
		return whole
	}
	marker := ""
	if more != nil {
		marker = more(held)
	}
	if marker == "" {
		return shown
	}
	if idx := strings.IndexByte(shown, '\n'); idx >= 0 {
		return shown[:idx] + " " + marker + shown[idx:]
	}
	return shown + " " + marker
}
