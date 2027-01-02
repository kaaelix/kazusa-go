package memory

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

// OwnLife mirrors `OwnLife` in kazusa-ref `memory/own-life.ts`.
type OwnLife interface {
	Self(agentID string) SelfProfile
	Stories(agentID string, most int) []ToldStory
	ToldThrough(agentID string) int64
	Wiki(agentID string, people []Speaker, words string) WikiSnapshot
	Find(agentID, name string) (WikiEntry, bool)
	Keep(agentID string, look KeepLook)
}

type SelfProfile struct {
	Card   string
	Lately string
}

type ToldStory struct {
	ID    string
	Title string
	What  string
	Told  string
	Seen  string
	Said  []Said
}

type OneItem struct {
	Name string
	Text string
}

type WikiEntry struct {
	ID       string
	Name     string
	Person   bool
	PersonID string
	Known    bool
	Is       string
	Whole    bool
	Each     []OneItem
	Text     string
}

type WikiSnapshot struct {
	Pages   []WikiEntry
	Unknown []Speaker
}

type PageChange struct {
	ID     string
	Person *Speaker
	Name   string
	Whole  bool
	Is     string
	Now    string
	Thinks string
	Each   []OneItem
	Said   []Said
}

type StoryPart struct {
	Page         string
	Title        string
	What         string
	Told         string
	Date         string
	Seen         string
	Strength     *float64
	Learned      string
	CameFromID   string
	CameFromIdx  *int
	Places       []string
	Said         []Said
}

type KeepLook struct {
	Lately  string
	Cast    []Speaker
	Pages   []PageChange
	Stories []StoryPart
}

type OwnLifeDeps struct {
	Index       *MemoryIndex
	WorkspaceOf func(agentID string) string
	Write       func(agentID, file string, change func(raw string, exists bool) string) error
	Slug        func(name string) string
	Embed       func(agentID string)
	Now         func() int64
	Warn        func(msg string)
}

const (
	ownLifeCardChars    = 6_000
	ownLifeViewChars    = 900
	ownLifeSummaryChars = 150
	ownLifeOnesShown    = 12
	ownLifeNotesShown   = 3
	ownLifeWorldThings  = 8
	ownLifeOwnThings    = 25
	ownLifeNameWords    = 4
	ownLifeRelWords     = 4
)

var (
	reOwnWordRun     = regexp.MustCompile(`[\p{L}\p{N}]+`)
	reOneLine        = regexp.MustCompile(`^- ([^:]+): (.+)$`)
	reRelationPrefix = regexp.MustCompile(`^([^.:;,—–\n]{2,40})[.:;,—–]\s+([\s\S]+)$`)
	reOpenThreadsH2  = regexp.MustCompile(`(?im)^## Open threads[ \t]*$`)
	reInnerHeading   = regexp.MustCompile(`(?i)^(?:Inner|Voice|In (?:his|her|their) own)\b`)
	reLeadingArticle = regexp.MustCompile(`^(?:the|an?) `)
)

func ownKey(name string) string {
	return strings.Join(reOwnWordRun.FindAllString(strings.ToLower(name), -1), " ")
}

func runsOf(text string) map[string]int {
	words := reOwnWordRun.FindAllString(strings.ToLower(text), -1)
	runs := make(map[string]int)
	for i := 0; i < len(words); i++ {
		for n := 1; n <= ownLifeNameWords && i+n <= len(words); n++ {
			run := strings.Join(words[i:i+n], " ")
			runs[run]++
		}
	}
	return runs
}

func eachOn(page *markdown.Page) []OneItem {
	if page == nil {
		return nil
	}
	body := ""
	for _, s := range page.Sections {
		if s.Title == markdown.SectionOnes {
			body = s.Text
			break
		}
	}
	if body == "" {
		return nil
	}
	var out []OneItem
	for _, line := range strings.Split(body, "\n") {
		if m := reOneLine.FindStringSubmatch(strings.TrimSpace(line)); len(m) == 3 && m[1] != "" {
			out = append(out, OneItem{Name: m[1], Text: m[2]})
		}
	}
	return out
}

func withEach(raw string, more []OneItem) string {
	if len(more) == 0 {
		return raw
	}
	var lines []string
	for _, line := range strings.Split(strings.TrimSpace(SectionOf(raw, markdown.SectionOnes)), "\n") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	for _, item := range more {
		nk := ownKey(item.Name)
		at := -1
		for i, line := range lines {
			m := reOneLine.FindStringSubmatch(line)
			if len(m) == 3 && m[1] != "" {
				if m[1] == item.Name || (nk != "" && ownKey(m[1]) == nk) {
					at = i
					break
				}
			}
		}
		if at < 0 {
			lines = append(lines, "- "+item.Name+": "+item.Text)
		} else {
			had := reOneLine.FindStringSubmatch(lines[at])[1]
			lines[at] = "- " + had + ": " + item.Text
		}
	}
	parsed := markdown.ParsePage(raw, "concepts/x.md")
	aliasSet := make(map[string]bool)
	var aliases []string
	for _, a := range parsed.Aliases {
		if !aliasSet[a] {
			aliasSet[a] = true
			aliases = append(aliases, a)
		}
	}
	for _, line := range lines {
		if m := reOneLine.FindStringSubmatch(line); len(m) == 3 && !aliasSet[m[1]] {
			aliasSet[m[1]] = true
			aliases = append(aliases, m[1])
		}
	}
	if aliases == nil {
		aliases = []string{}
	}
	aliasJSON := marshalNoEscape(aliases)
	return WithField(WithSection(raw, markdown.SectionOnes, strings.Join(lines, "\n")), "aliases", aliasJSON)
}

func withNow(raw, now string, person, whole bool) string {
	if now == "" {
		return raw
	}
	relation := ""
	rest := now
	if m := reRelationPrefix.FindStringSubmatch(now); len(m) == 3 {
		if person && len(strings.Split(m[1], " ")) <= ownLifeRelWords {
			relation = m[1]
			rest = m[2]
		}
	}
	next := WithSection(raw, markdown.SectionLately, rest)
	settled := next
	if whole && reOpenThreadsH2.MatchString(next) {
		settled = WithSection(next, "Open threads", "")
	}
	if relation != "" {
		relJSON := marshalNoEscape(relation)
		return WithField(settled, "relation", relJSON)
	}
	return settled
}

func sliceRunes(s string, max int) string {
	if utf8.RuneCountInString(s) <= max {
		return s
	}
	return string([]rune(s)[:max])
}

func isGuestID(id string) bool { return strings.HasPrefix(id, "guest:") }
func isUserID(id string) bool  { return strings.HasPrefix(id, "user:") }

type ownLifeImpl struct {
	deps OwnLifeDeps
}

// NewOwnLife constructs an OwnLife service matching `createOwnLife` in `memory/own-life.ts`.
func NewOwnLife(deps OwnLifeDeps) OwnLife {
	return &ownLifeImpl{deps: deps}
}

func (o *ownLifeImpl) wikiOf(agentID string) string {
	return filepath.Join(o.deps.WorkspaceOf(agentID), "wiki")
}

func (o *ownLifeImpl) memoryOf(agentID string) string {
	return filepath.Join(o.deps.WorkspaceOf(agentID), "MEMORY.md")
}

func (o *ownLifeImpl) nameOf(id string) string {
	if p, ok := o.deps.Index.World().Pages[id]; ok && p.Name != "" {
		return p.Name
	}
	return id
}

func (o *ownLifeImpl) plain(text string) string {
	return flatStory(markdown.PlainLinks(text, o.nameOf))
}

func (o *ownLifeImpl) entryOf(agentID, id, personID string, personal map[string]markdown.Page) (WikiEntry, bool) {
	world := o.deps.Index.World()
	canon, hasCanon := world.Pages[id]
	own, hasOwn := personal[id]
	var page markdown.Page
	switch {
	case hasCanon:
		page = canon
	case hasOwn:
		page = own
	default:
		return WikiEntry{}, false
	}
	if page.Kind == "story" || page.Kind == "day" {
		return WikiEntry{}, false
	}
	section := func(wanted string) string {
		if !hasOwn {
			return ""
		}
		for _, s := range own.Sections {
			if s.Title == wanted {
				return s.Text
			}
		}
		return ""
	}
	var nowParts []string
	if hasOwn && own.Frontmatter.Relation != "" {
		nowParts = append(nowParts, own.Frontmatter.Relation+".")
	}
	if lat := section(markdown.SectionLately); lat != "" {
		nowParts = append(nowParts, lat)
	}
	nowStr := strings.Join(nowParts, " ")

	var standParts []string
	if hasOwn && own.Lead != "" {
		standParts = append(standParts, own.Lead)
	}
	if nowStr != "" {
		standParts = append(standParts, "Now: "+nowStr)
	}
	if hasOwn && len(own.OpenThreads) > 0 {
		standParts = append(standParts, "Open: "+strings.Join(own.OpenThreads, "; "))
	}
	standing := strings.Join(standParts, " ")

	var viewParts []string
	if standing != "" {
		viewParts = append(viewParts, standing)
	}
	if hasOwn && own.TheyThinkOfMe != "" {
		viewParts = append(viewParts, "What they think of you: "+own.TheyThinkOfMe)
	}
	for _, l := range LessonsIn(section(SectionLearned)) {
		viewParts = append(viewParts, "Learned: "+l.Text)
	}
	if hasOwn && len(own.Notes) > 0 {
		notes := append([]markdown.Note(nil), own.Notes...)
		sort.SliceStable(notes, func(i, j int) bool { return notes[i].Date > notes[j].Date })
		if len(notes) > ownLifeNotesShown {
			notes = notes[:ownLifeNotesShown]
		}
		for _, n := range notes {
			viewParts = append(viewParts, "Noted: "+n.Text)
		}
	}
	view := strings.Join(viewParts, " ")

	var ownPtr *markdown.Page
	if hasOwn {
		cp := own
		ownPtr = &cp
	}
	each := eachOn(ownPtr)
	everybody := ""
	if hasCanon {
		if view != "" {
			if !hasOwn || own.Lead == "" {
				everybody = canon.Summary
			}
		} else {
			everybody = "Nothing of your own yet. Everybody knows: " + canon.Summary
		}
	}

	resolvedPersonID := personID
	if resolvedPersonID == "" {
		resolvedPersonID = page.Frontmatter.PersonID
	}
	visitorTag := ""
	if personID != "" && isGuestID(personID) {
		visitorTag = " (visitor)"
	}
	scopeTag := "yours"
	if hasCanon {
		scopeTag = "known"
	}
	var descParts []string
	if pv := sliceRunes(o.plain(view), ownLifeViewChars); pv != "" {
		descParts = append(descParts, pv)
	}
	if everybody != "" {
		if pe := sliceRunes(o.plain(everybody), ownLifeSummaryChars); pe != "" {
			descParts = append(descParts, pe)
		}
	}
	textLines := []string{
		fmt.Sprintf("%s%s (%s): %s", page.Name, visitorTag, scopeTag, strings.Join(descParts, " ")),
	}
	startIdx := 0
	if len(each) > ownLifeOnesShown {
		startIdx = len(each) - ownLifeOnesShown
	}
	for _, it := range each[startIdx:] {
		textLines = append(textLines, fmt.Sprintf("   - %s: %s", it.Name, o.plain(it.Text)))
	}
	ownLead := ""
	if hasOwn {
		ownLead = o.plain(own.Lead)
	}
	return WikiEntry{
		ID:       id,
		Name:     page.Name,
		Person:   page.Kind == "person",
		PersonID: resolvedPersonID,
		Known:    hasCanon,
		Is:       ownLead,
		Whole:    utf8.RuneCountInString(o.plain(standing)) <= ownLifeViewChars,
		Each:     each,
		Text:     strings.Join(textLines, "\n"),
	}, true
}

func (o *ownLifeImpl) ownThings(agentID string) []markdown.Page {
	worldPages := o.deps.Index.World().Pages
	var out []markdown.Page
	for _, p := range o.deps.Index.Personal(agentID) {
		if p.Kind == "concept" {
			if _, inWorld := worldPages[p.ID]; !inWorld {
				out = append(out, p)
			}
		}
	}
	return out
}

func (o *ownLifeImpl) storyPages(agentID string) []markdown.Page {
	var out []markdown.Page
	for _, p := range o.deps.Index.Personal(agentID) {
		if p.Kind == "story" {
			out = append(out, p)
		}
	}
	return out
}

func dayOfStory(p markdown.Page) string {
	d := p.Seen
	if d == "" {
		d = p.Date
	}
	if len(d) >= 10 {
		return ShortDate(d[:10])
	}
	return ""
}

func lastSaidSeq(p markdown.Page) int64 {
	var maxSeq int64
	for _, s := range p.Said {
		if s.To > maxSeq {
			maxSeq = s.To
		}
	}
	return maxSeq
}

func (o *ownLifeImpl) touchedBy(agentID, words string, cast []Speaker) []Linkable {
	world := o.deps.Index.World()
	personal := o.deps.Index.Personal(agentID)
	sight := SightOf(o.deps.Index, FullRetrievalRequest{AgentID: agentID, Now: o.deps.Now()})
	touched := make(map[string]Linkable)
	var order []string
	addTouched := func(l Linkable) {
		if _, exists := touched[l.ID]; !exists {
			order = append(order, l.ID)
		}
		touched[l.ID] = l
	}
	isCharacter := func(called string) bool {
		lc := strings.ToLower(called)
		for _, p := range world.Pages {
			if p.Kind != "person" {
				continue
			}
			cp := p
			for _, n := range CallNamesOf(p.ID, &cp) {
				if strings.ToLower(n) == lc {
					return true
				}
			}
		}
		return false
	}
	for _, sp := range cast {
		pageID := PageIDOf(sp.ID)
		if !isGuestID(sp.ID) {
			continue
		}
		if _, ok := personal[pageID]; !ok {
			continue
		}
		names := VisitorNames(sp.Name)
		charClash := false
		for _, n := range names {
			if isCharacter(n) {
				charClash = true
				break
			}
		}
		if HasName(words, names) && !charClash {
			addTouched(Linkable{ID: pageID, Names: names})
		}
	}
	cands := make([]markdown.Page, 0, len(sight.Candidates))
	for _, p := range sight.Candidates {
		cands = append(cands, p)
	}
	for _, id := range MentionsIn(words, cands, "recall") {
		page := sight.Candidates[id]
		if id == agentID || page.Kind == "story" {
			continue
		}
		if _, ok := touched[id]; ok {
			continue
		}
		var names []string
		if page.Kind == "person" {
			cp := page
			names = CallNamesOf(id, &cp)
		} else {
			names = PageNames(page)
		}
		if _, inWorld := world.Pages[id]; page.Kind != "person" || inWorld {
			addTouched(Linkable{ID: id, Names: names})
		} else {
			var own []string
			for _, n := range names {
				if !isCharacter(n) {
					own = append(own, n)
				}
			}
			if HasName(words, own) {
				addTouched(Linkable{ID: id, Names: own})
			}
		}
	}
	out := make([]Linkable, 0, len(order))
	for _, id := range order {
		out = append(out, touched[id])
	}
	return out
}

func (o *ownLifeImpl) writePage(agentID, id string, kind WikiKind, change func(raw string, exists bool) string) error {
	wiki := o.wikiOf(agentID)
	src := ReadSource(wiki, id, kind)
	return o.deps.Write(agentID, filepath.Join(wiki, filepath.FromSlash(src.Path)), change)
}

func (o *ownLifeImpl) keepPage(agentID string, pc PageChange) error {
	if pc.Person != nil && isUserID(pc.Person.ID) {
		return nil
	}
	id := pc.ID
	if id == "" {
		if pc.Person != nil {
			id = PageIDOf(pc.Person.ID)
		} else {
			id = o.deps.Slug(pc.Name)
		}
	}
	if id == "" {
		return nil
	}
	worldPage, inWorld := o.deps.Index.World().Pages[id]
	personalPage, hasPersonal := o.deps.Index.Personal(agentID)[id]
	kind := WikiKindConcept
	if hasPersonal {
		kind = WikiKind(personalPage.Kind)
	} else if inWorld {
		kind = WikiKind(worldPage.Kind)
	} else if pc.Person != nil {
		kind = WikiKindPerson
	}
	return o.writePage(agentID, id, kind, func(raw string, exists bool) string {
		next := raw
		if !exists {
			pageName := pc.Name
			if inWorld && worldPage.Name != "" {
				pageName = worldPage.Name
			}
			guestID := ""
			if pc.Person != nil && isGuestID(pc.Person.ID) {
				guestID = pc.Person.ID
			}
			next = NewPage(pageName, "seen it", guestID)
		}
		if pc.Is != "" && !inWorld && (pc.Whole || !hasPersonal || personalPage.Lead == "") {
			next = WithLead(next, pc.Is)
		}
		next = withNow(next, pc.Now, pc.Person != nil, pc.Whole)
		if pc.Thinks != "" {
			next = WithSection(next, "What they think of me", pc.Thinks)
		}
		if !inWorld {
			next = withEach(next, pc.Each)
		}
		return WithSaid(next, pc.Said)
	})
}

func (o *ownLifeImpl) learn(agentID string, sp StoryPart, story StoryRef, cast []Speaker) error {
	if sp.Learned == "" {
		return nil
	}
	lesson := Lesson{Date: sp.Seen, Text: sp.Learned}
	personal := o.deps.Index.Personal(agentID)
	about := ""
	for _, t := range o.touchedBy(agentID, sp.Learned, cast) {
		if _, ok := personal[t.ID]; ok {
			about = t.ID
			break
		}
	}
	if about != "" {
		return o.writePage(agentID, about, WikiKind(personal[about].Kind), func(raw string, _ bool) string {
			return WithLesson(raw, lesson, []StoryRef{story})
		})
	}
	return o.deps.Write(agentID, o.memoryOf(agentID), func(raw string, _ bool) string {
		return WithLesson(raw, lesson, []StoryRef{story})
	})
}

func (o *ownLifeImpl) keepStory(agentID string, sp StoryPart, cast []Speaker, ids []string) (string, error) {
	personal := o.deps.Index.Personal(agentID)
	worldPages := o.deps.Index.World().Pages
	touched := o.touchedBy(agentID, strings.Join([]string{sp.Title, sp.What, sp.Told}, "\n"), cast)
	touchedSet := make(map[string]bool, len(touched))
	for _, t := range touched {
		touchedSet[t.ID] = true
	}
	for _, place := range sp.Places {
		if _, inWorld := worldPages[place]; inWorld && !touchedSet[place] {
			touchedSet[place] = true
			touched = append(touched, Linkable{ID: place})
		}
	}
	id := sp.Page
	if id == "" {
		id = StoryID(sp.Date, sp.Title, func(taken string) bool {
			_, ok := personal[taken]
			return ok
		})
	}
	fromID := sp.CameFromID
	if fromID == "" && sp.CameFromIdx != nil && *sp.CameFromIdx >= 0 && *sp.CameFromIdx < len(ids) {
		fromID = ids[*sp.CameFromIdx]
	}
	cause, hasCause := personal[fromID]
	if fromID == "" {
		hasCause = false
	}
	told := StoryTold{
		Title: sp.Title,
		What:  sp.What,
		Date:  sp.Date,
		Seen:  sp.Seen,
		Told:  sp.Told,
	}
	if err := o.writePage(agentID, id, WikiKindStory, func(raw string, exists bool) string {
		var next string
		if sp.Page != "" && exists && raw != "" {
			next = WithPart(raw, told, touched)
		} else {
			next = StoryText(told, touched)
		}
		if sp.Strength != nil {
			next = WithStrength(next, *sp.Strength)
		}
		next = WithSaid(next, sp.Said)
		if hasCause {
			next = WithStory(next, "came out of", StoryRef{ID: cause.ID, Name: cause.Name})
		}
		return next
	}); err != nil {
		return "", err
	}
	if hasCause {
		if cerr := o.writePage(agentID, cause.ID, WikiKindStory, func(raw string, _ bool) string {
			return WithStory(raw, "led to", StoryRef{ID: id, Name: sp.Title})
		}); cerr != nil && o.deps.Warn != nil {
			o.deps.Warn(fmt.Sprintf("Memory: %s did not link cause story %s -> %s: %v", agentID, cause.ID, id, cerr))
		}
	}
	if err := o.learn(agentID, sp, StoryRef{ID: id, Name: sp.Title}, cast); err != nil {
		return id, err
	}
	return id, nil
}

func (o *ownLifeImpl) Self(agentID string) SelfProfile {
	page, hasPage := o.deps.Index.World().Pages[agentID]
	var parts, inner []markdown.Section
	if hasPage {
		for _, s := range page.Sections {
			if s.Title == "Profile" {
				continue
			}
			parts = append(parts, s)
			if reInnerHeading.MatchString(s.Title) {
				inner = append(inner, s)
			}
		}
	}
	chosen := parts
	if len(inner) > 0 {
		chosen = inner
	}
	var cardParts []string
	if hasPage && page.Lead != "" {
		cardParts = append(cardParts, page.Lead)
	}
	for _, s := range chosen {
		cardParts = append(cardParts, "## "+s.Title+"\n\n"+s.Text)
	}
	card := sliceRunes(markdown.PlainLinks(strings.Join(cardParts, "\n\n"), o.nameOf), ownLifeCardChars)

	memoryRaw := ""
	if b, err := os.ReadFile(o.memoryOf(agentID)); err == nil {
		memoryRaw = string(b)
	}
	var latelyParts []string
	if lat := o.plain(SectionOf(memoryRaw, markdown.SectionLately)); lat != "" {
		latelyParts = append(latelyParts, lat)
	}
	for _, l := range LessonsIn(SectionOf(memoryRaw, SectionLearned)) {
		latelyParts = append(latelyParts, "Learned: "+l.Text)
	}
	return SelfProfile{
		Card:   card,
		Lately: strings.Join(latelyParts, "\n"),
	}
}

func (o *ownLifeImpl) Stories(agentID string, most int) []ToldStory {
	pages := o.storyPages(agentID)
	sort.Slice(pages, func(i, j int) bool {
		li, lj := lastSaidSeq(pages[i]), lastSaidSeq(pages[j])
		if li != lj {
			return li < lj
		}
		return pages[i].ID < pages[j].ID
	})
	if most > 0 && len(pages) > most {
		pages = pages[len(pages)-most:]
	}
	out := make([]ToldStory, len(pages))
	for i, p := range pages {
		var toldParts []string
		for _, s := range p.Sections {
			if s.Title != markdown.SectionLinked {
				toldParts = append(toldParts, markdown.PlainLinks(s.Text, o.nameOf))
			}
		}
		out[i] = ToldStory{
			ID:    p.ID,
			Title: p.Name,
			What:  o.plain(p.Lead),
			Told:  strings.Join(toldParts, "\n\n"),
			Seen:  dayOfStory(p),
			Said:  p.Said,
		}
	}
	return out
}

func (o *ownLifeImpl) ToldThrough(agentID string) int64 {
	var maxSeq int64
	for _, p := range o.storyPages(agentID) {
		if ls := lastSaidSeq(p); ls > maxSeq {
			maxSeq = ls
		}
	}
	return maxSeq
}

func (o *ownLifeImpl) Wiki(agentID string, people []Speaker, words string) WikiSnapshot {
	world := o.deps.Index.World()
	personal := o.deps.Index.Personal(agentID)
	sight := SightOf(o.deps.Index, FullRetrievalRequest{AgentID: agentID, Now: o.deps.Now()})

	pages := make([]WikiEntry, 0)
	unknown := make([]Speaker, 0)
	for _, sp := range people {
		if isUserID(sp.ID) {
			continue
		}
		if entry, ok := o.entryOf(agentID, PageIDOf(sp.ID), sp.ID, personal); ok {
			pages = append(pages, entry)
		} else {
			unknown = append(unknown, sp)
		}
	}

	runs := runsOf(words)
	cameUp := func(p markdown.Page) int {
		seenK := make(map[string]bool)
		sum := 0
		for _, n := range append([]string{p.Name}, p.Aliases...) {
			k := ownKey(n)
			if len([]rune(k)) > 2 && !seenK[k] {
				seenK[k] = true
				sum += runs[k]
			}
		}
		return sum
	}
	type hit struct {
		page  markdown.Page
		score float64
	}
	var known []hit
	for _, p := range sight.Candidates {
		if wp, ok := world.Pages[p.ID]; ok && wp.Kind == "concept" {
			if times := cameUp(p); times > 0 {
				known = append(known, hit{page: p, score: float64(times)})
			}
		}
	}
	sort.Slice(known, func(i, j int) bool {
		if known[i].score != known[j].score {
			return known[i].score > known[j].score
		}
		return known[i].page.ID < known[j].page.ID
	})
	if len(known) > ownLifeWorldThings {
		known = known[:ownLifeWorldThings]
	}

	own := o.ownThings(agentID)
	var thingIDs []string
	if len(own) > ownLifeOwnThings {
		heard := make(map[string]bool)
		for _, w := range SearchWords(words) {
			heard[w] = true
		}
		ranked := make([]hit, len(own))
		for i, p := range own {
			aboutSet := make(map[string]bool)
			allText := strings.Join(append([]string{p.Name, p.Lead}, p.Aliases...), " ")
			for _, w := range SearchWords(allText) {
				aboutSet[w] = true
			}
			shared := 0
			for w := range aboutSet {
				if heard[w] {
					shared++
				}
			}
			denom := float64(len(aboutSet))
			if denom < 1 {
				denom = 1
			}
			ranked[i] = hit{page: p, score: float64(cameUp(p)) + float64(shared)/math.Sqrt(denom)}
		}
		sort.Slice(ranked, func(i, j int) bool {
			if ranked[i].score != ranked[j].score {
				return ranked[i].score > ranked[j].score
			}
			return ranked[i].page.ID < ranked[j].page.ID
		})
		for _, h := range ranked[:ownLifeOwnThings] {
			thingIDs = append(thingIDs, h.page.ID)
		}
	} else {
		ids := make([]string, 0, len(own))
		for _, p := range own {
			ids = append(ids, p.ID)
		}
		sort.Strings(ids)
		thingIDs = append(thingIDs, ids...)
	}
	for _, h := range known {
		if entry, ok := o.entryOf(agentID, h.page.ID, "", personal); ok {
			pages = append(pages, entry)
		}
	}
	for _, id := range thingIDs {
		if entry, ok := o.entryOf(agentID, id, "", personal); ok {
			pages = append(pages, entry)
		}
	}
	return WikiSnapshot{Pages: pages, Unknown: unknown}
}

func (o *ownLifeImpl) Find(agentID, name string) (WikiEntry, bool) {
	wanted := reLeadingArticle.ReplaceAllString(ownKey(name), "")
	if wanted == "" {
		return WikiEntry{}, false
	}
	goesBy := func(p markdown.Page) bool {
		for _, one := range append([]string{p.Name, p.ID}, p.Aliases...) {
			if reLeadingArticle.ReplaceAllString(ownKey(one), "") == wanted {
				return true
			}
		}
		return false
	}
	personal := o.deps.Index.Personal(agentID)
	pIDs := make([]string, 0, len(personal))
	for id := range personal {
		pIDs = append(pIDs, id)
	}
	sort.Strings(pIDs)
	for _, id := range pIDs {
		p := personal[id]
		if p.Kind != "story" && p.Kind != "day" && goesBy(p) {
			return o.entryOf(agentID, p.ID, "", personal)
		}
	}
	wPages := o.deps.Index.World().Pages
	wIDs := make([]string, 0, len(wPages))
	for id := range wPages {
		wIDs = append(wIDs, id)
	}
	sort.Strings(wIDs)
	for _, id := range wIDs {
		p := wPages[id]
		if goesBy(p) {
			return o.entryOf(agentID, p.ID, "", personal)
		}
	}
	return WikiEntry{}, false
}

func (o *ownLifeImpl) Keep(agentID string, look KeepLook) {
	warn := func(what string, err error) {
		if err != nil && o.deps.Warn != nil {
			o.deps.Warn(fmt.Sprintf("Memory: %s did not keep %s: %v", agentID, what, err))
		}
	}
	for _, pc := range look.Pages {
		warn("what they think of "+pc.Name, o.keepPage(agentID, pc))
	}
	ids := make([]string, 0, len(look.Stories))
	for _, sp := range look.Stories {
		id, err := o.keepStory(agentID, sp, look.Cast, ids)
		if err != nil {
			warn("a story", err)
		}
		ids = append(ids, id)
	}
	today := time.UnixMilli(o.deps.Now()).UTC().Format("2006-01-02")
	memFile := o.memoryOf(agentID)
	before := ""
	if b, err := os.ReadFile(memFile); err == nil {
		before = string(b)
	}
	nextFn := func(raw string) string {
		text := WithoutPlansBefore(raw, today)
		if look.Lately != "" {
			return WithSection(text, markdown.SectionLately, look.Lately)
		}
		return text
	}
	if nextFn(before) != before {
		warn("how they have been", o.deps.Write(agentID, memFile, func(raw string, _ bool) string {
			return nextFn(raw)
		}))
	}
	if o.deps.Embed != nil {
		o.deps.Embed(agentID)
	}
}
