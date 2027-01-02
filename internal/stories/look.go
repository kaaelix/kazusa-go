package stories

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
)

// StatesReview mirrors `StatsService["review"]` for reviewing world states during a look back.
type StatesReview interface {
	Text(agentID string, people []string) (string, error)
	Apply(agentID string, people []string, raw any) error
}

// LookDeps mirrors `LookDeps` in kazusa-ref `stories/look.ts`.
type LookDeps struct {
	ListenDeps
	Config      StoriesConfig
	ModelsReady func() bool // Optional startup gate (`models/ready.ts`, #291).
	Text   func(ref string, values map[string]string, agentID string) string
	Ask    func(ctx context.Context, prompt string, maxTokens int) (string, error)
	Decide func(ctx context.Context, agentID string, batch decisions.Batch, rubricVersion string) (map[string]decisions.Answer, error)
	Rubric func(agentID string) (contextengine.SkillDocument, error)
	Life   memory.OwnLife
	States StatesReview
	Looks  *Looks
}

type shownContext struct {
	stories []memory.ToldStory
	pages   []memory.WikiEntry
}

type askedLook struct {
	through int64
	blocks  []Block
	shown   shownContext
	people  []memory.Speaker
	answer  Answer
}

// Looks holds in-flight and cached look-back state across passes (`Looks` in `stories/look.ts`).
type Looks struct {
	mu      sync.Mutex
	Running map[string]bool
	Asked   map[string]*askedLook
	AtMost  map[string]int
}

func NoLooks() *Looks {
	return &Looks{
		Running: make(map[string]bool),
		Asked:   make(map[string]*askedLook),
		AtMost:  make(map[string]int),
	}
}

const (
	lookHourMS       = int64(3_600_000)
	lookMaxChars     = 60_000
	lookLeastChars   = 2_000
	lookLatestCount  = 9
	lookToldChars    = 2_500
	lookPeopleCount  = 14
	lookAnswerTokens = 6_000
	lookMaxStories   = 6
)

func linesChars(lines []Line) int {
	total := 0
	for _, l := range lines {
		total += utf16Len(l.Text)
	}
	return total
}

// Due returns agent IDs with enough new lines or enough waited sim time to look back (`due`).
func Due(deps LookDeps) []string {
	now := deps.Now()
	deps.Heard.mu.Lock()
	defer deps.Heard.mu.Unlock()
	deps.Looks.mu.Lock()
	defer deps.Looks.mu.Unlock()

	var out []string
	for agentID, lines := range deps.Heard.Waiting {
		if len(lines) == 0 {
			continue
		}
		waited := float64(now - lines[0].At)
		if _, hasAsked := deps.Looks.Asked[agentID]; hasAsked ||
			waited >= deps.Config.LookAfterHours*float64(lookHourMS) ||
			(waited >= deps.Config.RestHours*float64(lookHourMS) && linesChars(lines) >= deps.Config.LookAfterChars) {
			out = append(out, agentID)
		}
	}
	sort.Strings(out)
	return out
}

func oldestLines(lines []Line, maxChars int) []Line {
	chars := 0
	for i, l := range lines {
		chars += utf16Len(l.Text)
		if chars > maxChars && i > 0 {
			return append([]Line(nil), lines[:i]...)
		}
	}
	return append([]Line(nil), lines...)
}

func joinParagraphs(parts ...string) string {
	var nonEmpty []string
	for _, p := range parts {
		if p != "" {
			nonEmpty = append(nonEmpty, p)
		}
	}
	return strings.Join(nonEmpty, "\n\n")
}

func speakersIn(lines []Line) []memory.Speaker {
	type counts struct {
		name  string
		times int
	}
	spoke := make(map[string]*counts)
	for _, l := range lines {
		if l.Own {
			continue
		}
		c, ok := spoke[l.Sender]
		if !ok {
			c = &counts{}
			spoke[l.Sender] = c
		}
		c.name = l.SenderName
		c.times++
	}
	type item struct {
		id    string
		name  string
		times int
	}
	arr := make([]item, 0, len(spoke))
	for id, c := range spoke {
		arr = append(arr, item{id: id, name: c.name, times: c.times})
	}
	sort.Slice(arr, func(i, j int) bool {
		if arr[i].times != arr[j].times {
			return arr[i].times > arr[j].times
		}
		return arr[i].id < arr[j].id
	})
	out := make([]memory.Speaker, len(arr))
	for i, it := range arr {
		out[i] = memory.Speaker{ID: it.id, Name: it.name}
	}
	return out
}

func storyShownText(st memory.ToldStory, i int, nextBlock *int) string {
	note := ""
	if nextBlock != nil {
		note = fmt.Sprintf(", not over when you stopped: block %d goes right on from here", *nextBlock+1)
	}
	body := st.Told
	runes := []rune(body)
	if len(runes) > lookToldChars {
		body = st.What + "\n[…]" + string(runes[len(runes)-lookToldChars:])
	}
	return fmt.Sprintf("K%d. %s (last %s%s)\n%s", i+1, st.Title, st.Seen, note, body)
}

func stateIDsOf(people []memory.Speaker) []string {
	out := make([]string, 0, len(people)*2)
	for _, p := range people {
		out = append(out, p.ID, "user:"+p.ID)
	}
	return out
}

func statesOfAnswer(answer any, people []memory.Speaker) map[string]any {
	m, _ := answer.(map[string]any)
	if m == nil {
		return map[string]any{"own": nil, "toward": map[string]any{}}
	}
	own := m["own"]
	rawToward, _ := m["toward"].(map[string]any)
	isID := func(who string, one memory.Speaker) bool {
		for _, id := range stateIDsOf([]memory.Speaker{one}) {
			if who == id || strings.Contains(who, "`"+id+"`") {
				return true
			}
		}
		return false
	}
	meant := func(who string) (memory.Speaker, bool) {
		for _, p := range people {
			if isID(who, p) {
				return p, true
			}
		}
		var named []memory.Speaker
		for _, p := range people {
			if p.Name == who {
				named = append(named, p)
			}
		}
		for _, p := range named {
			if !strings.HasPrefix(p.ID, "guest:") {
				return p, true
			}
		}
		if len(named) == 1 {
			return named[0], true
		}
		return memory.Speaker{}, false
	}
	toward := make(map[string]any)
	for who, values := range rawToward {
		if one, ok := meant(who); ok {
			for _, id := range stateIDsOf([]memory.Speaker{one}) {
				toward[id] = values
			}
		}
	}
	return map[string]any{
		"own":    own,
		"toward": toward,
	}
}

func spanOfBlock(b Block) Span {
	return Span{
		At:     b.At,
		Until:  b.Until,
		Medium: b.Medium,
		ChatID: b.Said.ChatID,
	}
}

func spansOfStory(deps LookDeps, agentID string, st memory.ToldStory) []Span {
	var out []Span
	for _, s := range st.Said {
		if messaging.MediumOf(s.ChatID) != messaging.ChatMediumInPerson {
			continue
		}
		ch, ok := deps.Messages.ChunkHolding(s.ChatID, s.To, true)
		if !ok {
			continue
		}
		until := ch.LastAt
		lines := deps.Messages.ChunkLines(agentID, *ch)
		for i := len(lines) - 1; i >= 0; i-- {
			if lines[i].Sequence <= s.To {
				until = lines[i].Timestamp
				break
			}
		}
		out = append(out, Span{
			ChatID: s.ChatID,
			Medium: messaging.ChatMediumInPerson,
			At:     ch.FirstAt,
			Until:  until,
		})
	}
	return out
}

func askThem(ctx context.Context, deps LookDeps, agentID string, lines []Line) (*askedLook, error) {
	blocks := BlocksOf(lines)
	speakers := speakersIn(lines)
	if len(speakers) > lookPeopleCount {
		speakers = speakers[:lookPeopleCount]
	}
	lineTexts := make([]string, len(lines))
	for i, l := range lines {
		lineTexts[i] = l.Text
	}
	snap := deps.Life.Wiki(agentID, speakers, strings.Join(lineTexts, "\n"))
	shown := shownContext{
		stories: deps.Life.Stories(agentID, lookLatestCount),
		pages:   snap.Pages,
	}
	nextInPerson := -1
	for i, b := range blocks {
		if b.Medium == messaging.ChatMediumInPerson {
			nextInPerson = i
			break
		}
	}
	var going *int
	if nextInPerson >= 0 {
		earlierSpans := make([][]Span, len(shown.stories))
		for i, st := range shown.stories {
			earlierSpans[i] = spansOfStory(deps, agentID, st)
		}
		going = CameFrom([]Span{spanOfBlock(blocks[nextInPerson])}, earlierSpans)
	}
	standing := ""
	if deps.States != nil {
		var sErr error
		standing, sErr = deps.States.Text(agentID, stateIDsOf(speakers))
		if sErr != nil {
			return nil, sErr
		}
	}
	self := deps.Life.Self(agentID)
	count := strconv.Itoa(len(blocks))
	say := func(section string, extra map[string]string) string {
		vals := map[string]string{
			"me":    deps.NameOf(agentID),
			"count": count,
		}
		for k, v := range extra {
			vals[k] = v
		}
		return deps.Text("story-memory#"+section, vals, agentID)
	}
	var beforeSec string
	if len(shown.stories) > 0 {
		parts := make([]string, len(shown.stories))
		for i, st := range shown.stories {
			var nb *int
			if going != nil && *going == i {
				v := nextInPerson
				nb = &v
			}
			parts[i] = storyShownText(st, i, nb)
		}
		beforeSec = say("before", map[string]string{"stories": strings.Join(parts, "\n\n")})
	}
	var wikiSec string
	if len(snap.Pages) > 0 || len(snap.Unknown) > 0 {
		var rows []string
		for i, p := range snap.Pages {
			rows = append(rows, fmt.Sprintf("P%d. %s", i+1, p.Text))
		}
		if len(snap.Unknown) > 0 {
			uNames := make([]string, len(snap.Unknown))
			for i, u := range snap.Unknown {
				uNames[i] = u.Name
			}
			rows = append(rows, "No page yet: "+strings.Join(uNames, ", "))
		}
		wikiSec = say("wiki", map[string]string{"pages": strings.Join(rows, "\n")})
	}
	var latelySec, statesSec string
	if self.Lately != "" {
		latelySec = say("lately", map[string]string{"lately": self.Lately})
	}
	if standing != "" {
		statesSec = say("states", map[string]string{"states": standing})
	}
	prompt := joinParagraphs(
		say("who", map[string]string{"card": self.Card}),
		latelySec,
		beforeSec,
		wikiSec,
		say("heard", nil),
		Numbered(blocks),
		say("ask", nil),
		statesSec,
	)
	reply, err := deps.Ask(ctx, prompt, lookAnswerTokens)
	if err != nil {
		return nil, err
	}
	ans, err := AnswerIn(reply, AnswerCounts{
		Stories: len(shown.stories),
		Pages:   len(snap.Pages),
		Blocks:  len(blocks),
	})
	if err != nil {
		return nil, err
	}
	return &askedLook{
		blocks: blocks,
		shown:  shown,
		people: speakers,
		answer: ans,
	}, nil
}

func castOfBlocks(blocks []Block) []memory.Speaker {
	seen := make(map[string]memory.Speaker)
	var order []string
	for _, b := range blocks {
		for _, sp := range b.Cast {
			if _, ok := seen[sp.ID]; !ok {
				order = append(order, sp.ID)
			}
			seen[sp.ID] = sp
		}
	}
	out := make([]memory.Speaker, 0, len(order))
	for _, id := range order {
		out = append(out, seen[id])
	}
	return out
}

type turnedPage struct {
	change memory.PageChange
	blocks []Block
}

func pagesInAnswer(deps LookDeps, agentID string, asked *askedLook) []turnedPage {
	isCalled := func(sp memory.Speaker, called string) bool {
		want := SameName(called)
		var names []string
		if strings.HasPrefix(sp.ID, "guest:") {
			names = memory.VisitorNames(sp.Name)
		} else {
			names = append([]string{sp.Name}, deps.NamesOf(sp.ID)...)
		}
		for _, n := range names {
			if SameName(n) == want {
				return true
			}
		}
		return false
	}
	var allTexts []string
	for _, b := range asked.blocks {
		allTexts = append(allTexts, b.Text)
	}
	words := strings.ToLower(strings.Join(allTexts, "\n"))
	everyone := castOfBlocks(asked.blocks)
	sort.SliceStable(everyone, func(i, j int) bool {
		gi := strings.HasPrefix(everyone[i].ID, "guest:")
		gj := strings.HasPrefix(everyone[j].ID, "guest:")
		return !gi && gj
	})
	me := memory.Speaker{ID: agentID, Name: deps.NameOf(agentID)}
	isWhole := func(id string) bool {
		for _, one := range asked.shown.pages {
			key := one.ID
			if one.PersonID != "" {
				key = one.PersonID
			}
			if one.Whole && key == id {
				return true
			}
		}
		return false
	}

	var out []turnedPage
	for _, page := range asked.answer.Pages {
		if isCalled(me, page.Name) {
			continue
		}
		where := make([]Block, 0, len(page.Blocks))
		for _, idx := range page.Blocks {
			if idx >= 0 && idx < len(asked.blocks) {
				where = append(where, asked.blocks[idx])
			}
		}
		here := castOfBlocks(where)
		var named *memory.WikiEntry
		if page.Name != "" {
			if found, ok := deps.Life.Find(agentID, page.Name); ok {
				cp := found
				named = &cp
			}
		}
		var person *memory.Speaker
		for i := range everyone {
			one := everyone[i]
			if isCalled(one, page.Name) && !(strings.HasPrefix(one.ID, "guest:") && named != nil && named.Person && named.Known) {
				cp := one
				person = &cp
				break
			}
		}
		var shownAs *memory.WikiEntry
		if page.Page != nil && *page.Page >= 0 && *page.Page < len(asked.shown.pages) {
			cp := asked.shown.pages[*page.Page]
			shownAs = &cp
		}
		var entry *memory.WikiEntry
		if person == nil {
			if shownAs != nil {
				entry = shownAs
			} else {
				entry = named
			}
		}
		if person != nil || (entry != nil && entry.Person) {
			targetID := ""
			if person != nil {
				targetID = person.ID
			} else if entry.PersonID != "" {
				targetID = entry.PersonID
			} else {
				targetID = entry.ID
			}
			var met *memory.Speaker
			for i := range here {
				if here[i].ID == targetID {
					cp := here[i]
					met = &cp
					break
				}
			}
			if met == nil {
				continue
			}
			out = append(out, turnedPage{
				change: memory.PageChange{
					Person: met,
					Name:   met.Name,
					Whole:  isWhole(met.ID),
					Is:     page.Is,
					Now:    page.Now,
					Thinks: page.Thinks,
				},
				blocks: where,
			})
			continue
		}
		var each []memory.OneItem
		if entry == nil || !entry.Known {
			for _, it := range page.Each {
				if WasNamed(it.Name, words) {
					each = append(each, it)
				}
			}
		}
		name := page.Name
		if entry != nil {
			name = entry.Name
		}
		if entry == nil && len(each) == 0 && !WasNamed(name, words) {
			continue
		}
		pc := memory.PageChange{
			Name: name,
			Is:   page.Is,
			Now:  page.Now,
			Each: each,
		}
		if entry != nil {
			pc.ID = entry.ID
			pc.Whole = isWhole(entry.ID)
		}
		out = append(out, turnedPage{change: pc, blocks: where})
	}
	return out
}

func newLinesIn(deps LookDeps, agentID string, pages []turnedPage) []NewLine {
	var out []NewLine
	for at, tp := range pages {
		before, hasBefore := deps.Life.Find(agentID, tp.change.Name)
		known := map[string]bool{SameName(tp.change.Name): true}
		if hasBefore {
			for _, it := range before.Each {
				known[SameName(it.Name)] = true
			}
		}
		isText := tp.change.Is
		if hasBefore && before.Is != "" {
			isText = before.Is
		}
		for _, it := range tp.change.Each {
			if !known[SameName(it.Name)] {
				out = append(out, NewLine{
					At:   at,
					Page: tp.change.Name,
					Is:   isText,
					Name: it.Name,
					Text: it.Text,
				})
			}
		}
	}
	return out
}

func sortedPages(deps LookDeps, agentID string, pages []turnedPage, foreign []NewLine) []turnedPage {
	own := make([]turnedPage, len(pages))
	for at, tp := range pages {
		outNames := make(map[string]bool)
		for _, ln := range foreign {
			if ln.At == at {
				outNames[ln.Name] = true
			}
		}
		if len(outNames) == 0 {
			own[at] = tp
			continue
		}
		ch := tp.change
		if before, ok := deps.Life.Find(agentID, ch.Name); ok && before.Is != "" {
			ch.Is = ""
			ch.Now = ""
		}
		var keptEach []memory.OneItem
		for _, it := range ch.Each {
			if !outNames[it.Name] {
				keptEach = append(keptEach, it)
			}
		}
		ch.Each = keptEach
		own[at] = turnedPage{change: ch, blocks: tp.blocks}
	}
	for _, ln := range foreign {
		own = append(own, turnedPage{
			blocks: pages[ln.At].blocks,
			change: memory.PageChange{
				Name: ln.Name,
				Is:   ln.Text,
			},
		})
	}
	return own
}

type preparedStory struct {
	part   memory.StoryPart
	blocks []Block
	all    string
}

func dayOfMS(at int64) string {
	return time.UnixMilli(at).UTC().Format("2006-01-02")
}

func storiesInAnswer(deps LookDeps, agentID string, asked *askedLook) []preparedStory {
	spans := make([][]Span, len(asked.shown.stories))
	causesID := make([]string, len(asked.shown.stories))
	causesIdx := make([]*int, len(asked.shown.stories))
	for i, st := range asked.shown.stories {
		spans[i] = spansOfStory(deps, agentID, st)
		causesID[i] = st.ID
	}
	beforeKept := make(map[int]bool)
	beforeTold := make(map[string]bool)
	type filtered struct {
		ans  StoryAnswer
		told string
		page *memory.ToldStory
	}
	var keptList []filtered
	for _, st := range asked.answer.Stories {
		var page *memory.ToldStory
		if st.Kept != nil && *st.Kept >= 0 && *st.Kept < len(asked.shown.stories) {
			cp := asked.shown.stories[*st.Kept]
			page = &cp
		}
		prevTold := ""
		if page != nil {
			prevTold = page.Told
		}
		told := NewIn(st.Told, prevTold)
		if told == "" {
			continue
		}
		if st.Kept != nil {
			if beforeKept[*st.Kept] {
				continue
			}
			beforeKept[*st.Kept] = true
		} else {
			if beforeTold[told] {
				continue
			}
			beforeTold[told] = true
		}
		keptList = append(keptList, filtered{ans: st, told: told, page: page})
		if len(keptList) >= lookMaxStories {
			break
		}
	}

	out := make([]preparedStory, 0, len(keptList))
	for n, item := range keptList {
		its := make([]Block, 0, len(item.ans.Blocks))
		for _, idx := range item.ans.Blocks {
			if idx >= 0 && idx < len(asked.blocks) {
				its = append(its, asked.blocks[idx])
			}
		}
		if len(its) == 0 {
			continue
		}
		here := make([]Span, len(its))
		var maxUntil int64
		placeSeen := make(map[string]bool)
		var places []string
		saids := make([]memory.Said, len(its))
		for i, b := range its {
			here[i] = spanOfBlock(b)
			if b.Until > maxUntil {
				maxUntil = b.Until
			}
			if b.PlaceID != "" && !placeSeen[b.PlaceID] {
				placeSeen[b.PlaceID] = true
				places = append(places, b.PlaceID)
			}
			saids[i] = b.Said
		}
		var cause *int
		if item.page == nil {
			cause = CameFrom(here, spans)
		}
		if item.page != nil && item.ans.Kept != nil {
			spans[*item.ans.Kept] = append(spans[*item.ans.Kept], here...)
		} else {
			spans = append(spans, here)
			idxCopy := n
			causesID = append(causesID, "")
			causesIdx = append(causesIdx, &idxCopy)
		}
		part := memory.StoryPart{
			Title:   item.ans.Title,
			What:    item.ans.What,
			Told:    item.told,
			Date:    dayOfMS(its[0].At),
			Seen:    dayOfMS(maxUntil),
			Learned: item.ans.Learned,
			Places:  places,
			Said:    saids,
		}
		all := item.told
		if item.page != nil {
			part.Page = item.page.ID
			part.Title = item.page.Title
			if item.page.Told != "" {
				all = item.page.Told + "\n\n" + item.told
			}
		}
		if cause != nil && *cause >= 0 && *cause < len(causesID) {
			if causesID[*cause] != "" {
				part.CameFromID = causesID[*cause]
			} else if causesIdx[*cause] != nil {
				v := *causesIdx[*cause]
				part.CameFromIdx = &v
			}
		}
		out = append(out, preparedStory{part: part, blocks: its, all: all})
	}
	return out
}

func keepAsked(ctx context.Context, deps LookDeps, agentID string, asked *askedLook) error {
	stories := storiesInAnswer(deps, agentID, asked)
	pages := pagesInAnswer(deps, agentID, asked)
	lines := newLinesIn(deps, agentID, pages)

	var judged *JudgedResult
	if (len(stories) > 0 || len(lines) > 0) && deps.Decide != nil && deps.Rubric != nil {
		unjudged := make([]Unjudged, len(stories))
		for i, st := range stories {
			bTexts := make([]string, len(st.blocks))
			for j, b := range st.blocks {
				bTexts[j] = b.Text
			}
			unjudged[i] = Unjudged{Told: st.all, Lines: strings.Join(bTexts, "\n")}
		}
		skill, err := deps.Rubric(agentID)
		if err != nil {
			return err
		}
		batch, version, err := QuestionsAbout(unjudged, lines, deps.NameOf(agentID), skill)
		if err != nil {
			return err
		}
		said, err := deps.Decide(ctx, agentID, batch, version)
		if err != nil {
			return err
		}
		if said != nil {
			j := JudgedIn(said, len(stories), len(lines))
			judged = &j
		}
	}

	var foreign []NewLine
	if judged != nil {
		for i, ln := range lines {
			if judged.Foreign[i] {
				foreign = append(foreign, ln)
			}
		}
	}
	finalPages := sortedPages(deps, agentID, pages, foreign)
	pageChanges := make([]memory.PageChange, len(finalPages))
	for i, tp := range finalPages {
		ch := tp.change
		saids := make([]memory.Said, len(tp.blocks))
		for j, b := range tp.blocks {
			saids[j] = b.Said
		}
		ch.Said = saids
		pageChanges[i] = ch
	}

	storyParts := make([]memory.StoryPart, len(stories))
	for i, st := range stories {
		part := st.part
		if judged != nil && i < len(judged.Stories) && judged.Stories[i] != nil {
			ownCount := 0
			for _, b := range st.blocks {
				ownCount += b.Own
			}
			v := StrengthOf(judged.Stories[i], ownCount)
			part.Strength = &v
		}
		storyParts[i] = part
	}

	deps.Life.Keep(agentID, memory.KeepLook{
		Lately:  asked.answer.Lately,
		Cast:    castOfBlocks(asked.blocks),
		Pages:   pageChanges,
		Stories: storyParts,
	})
	return nil
}

// LookBack performs one look back for `agentID` (`lookBack` in `stories/look.ts`).
func LookBack(ctx context.Context, deps LookDeps, agentID string) error {
	deps.Looks.mu.Lock()
	asked := deps.Looks.Asked[agentID]
	atMost := deps.Looks.AtMost[agentID]
	deps.Looks.mu.Unlock()

	if asked == nil {
		told := deps.Life.ToldThrough(agentID)
		deps.Heard.mu.Lock()
		mark := deps.Heard.Marks[agentID]
		deps.Heard.mu.Unlock()
		if told > mark && told <= deps.Messages.LastSequence() {
			if err := LookedThrough(deps.Heard, deps.Marks, agentID, told); err != nil {
				return err
			}
		}
		deps.Heard.mu.Lock()
		waiting := append([]Line(nil), deps.Heard.Waiting[agentID]...)
		deps.Heard.mu.Unlock()
		if len(waiting) == 0 {
			return nil
		}
		end := waiting[len(waiting)-1].Sequence
		spoke := false
		for _, l := range waiting {
			if l.Own {
				spoke = true
				break
			}
		}
		if !spoke {
			return LookedThrough(deps.Heard, deps.Marks, agentID, end)
		}
		worth := waiting
		if linesChars(waiting) > lookMaxChars {
			worth = TakenPartIn(waiting)
		}
		limit := lookMaxChars
		if atMost > 0 {
			limit = atMost
		}
		lines := oldestLines(worth, limit)
		through := end
		if len(lines) < len(worth) {
			through = lines[len(lines)-1].Sequence
		}
		reply, err := askThem(ctx, deps, agentID, lines)
		if err != nil {
			if IsUnreadableAnswer(err) {
				chars := linesChars(lines)
				if chars > lookLeastChars && len(lines) > 1 {
					deps.Looks.mu.Lock()
					deps.Looks.AtMost[agentID] = chars / 2
					deps.Looks.mu.Unlock()
				} else {
					if err := LookedThrough(deps.Heard, deps.Marks, agentID, through); err != nil {
						return err
					}
				}
			}
			return err
		}
		reply.through = through
		asked = reply
		deps.Looks.mu.Lock()
		deps.Looks.Asked[agentID] = asked
		deps.Looks.mu.Unlock()
	}

	if err := keepAsked(ctx, deps, agentID, asked); err != nil {
		return err
	}
	deps.Looks.mu.Lock()
	delete(deps.Looks.Asked, agentID)
	delete(deps.Looks.AtMost, agentID)
	deps.Looks.mu.Unlock()

	if err := LookedThrough(deps.Heard, deps.Marks, agentID, asked.through); err != nil {
		return err
	}
	if deps.States != nil && asked.answer.States != nil {
		if err := deps.States.Apply(agentID, stateIDsOf(asked.people), statesOfAnswer(asked.answer.States, asked.people)); err != nil {
			return err
		}
	}
	return nil
}
