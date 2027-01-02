package memory

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

const (
	RankConstant     = 10.0
	KeywordFloor     = 0.3
	MaxKeywordPages  = 8
	MinKeywordWords  = 2
	HeardOfShare     = 0.5
	PersonalBoost    = 1.5
	SemanticFloor    = 0.38
	MaxSemanticPages = 6
	RecentMS         = int64(3 * 86_400_000)
	MaxNewsPages     = 2

	StoryActivationWeight = 0.03
	StoryCompanyWeight    = 0.03
	StoryWordsWeight      = 0.05
	StoryWordsAloneWeight = 0.55
	StoryWordShare        = 0.4
	StoryMaxCount         = 4
)

var (
	reStimulusLine = regexp.MustCompile(`^\s*-\s*\[[^\]]*\]\s*(?:\([^)]*\))?:?\s*`)
	reSenderLine   = regexp.MustCompile("(?m)^\\s*-\\s*\\[[^\\]`]*`((?:user:|guest:)?[^`]+)`[^\\]]*\\]")
	reBacktickSlug = regexp.MustCompile("`((?:user:|guest:)?[a-z0-9][a-z0-9_-]*)`")
	reEnvelopeChat = regexp.MustCompile(`\]\s*\(([^)]*)\)`)
	reEnvelopeName = regexp.MustCompile("\\[\\s*([^`\\]]*?)\\s*`")
	reNonAlnumSp   = regexp.MustCompile(`[^\p{L}\p{N}]+`)
)

// visibleLinks mirrors `visibleLinks` in kazusa-ref `memory/retrieve.ts:130-137`:
// only returns outgoing wiki links from tiers the character's knowledge depth can see.
func visibleLinks(p markdown.Page, depth Depth) []string {
	at := depthOrder[depth]
	var out []string
	if at >= depthOrder[DepthHeardOf] {
		out = append(out, p.LinksAt.Heard...)
	}
	if at >= depthOrder[DepthFamiliar] {
		out = append(out, p.LinksAt.Knows...)
	}
	if at >= depthOrder[DepthIntimate] {
		out = append(out, p.LinksAt.Close...)
	}
	return out
}

func normText(s string) string {
	return strings.TrimSpace(reNonAlnumSp.ReplaceAllString(strings.ToLower(s), " "))
}

func isLatinStr(s string) bool {
	for _, r := range s {
		if !unicode.In(r, unicode.Latin) && !unicode.IsNumber(r) && r != ' ' {
			return false
		}
	}
	return s != ""
}

func isOrdinaryWord(w string) bool {
	_, s := Stopwords[w]
	_, n := NameLikeWords[w]
	return s || n
}

func isUpperAcronym(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !unicode.IsUpper(r) {
			return false
		}
	}
	return true
}

func isCasedStart(s string) bool {
	for _, r := range s {
		return unicode.IsUpper(r) || unicode.IsLower(r) || unicode.IsTitle(r)
	}
	return false
}

// SpokenText mirrors `spokenText` in kazusa-ref `memory/retrieve.ts`.
func SpokenText(stimulus string) string {
	var out []string
	for _, line := range strings.Split(strings.ReplaceAll(stimulus, "\r\n", "\n"), "\n") {
		if reStimulusLine.MatchString(line) {
			out = append(out, reStimulusLine.ReplaceAllString(line, ""))
		}
	}
	if len(out) > 0 {
		return strings.Join(out, "\n")
	}
	return stimulus
}

// SpokenByChat mirrors `spokenByChat` in kazusa-ref `memory/retrieve.ts`.
func SpokenByChat(stimulus string, named bool) []string {
	chats := map[string][]string{}
	var order []string
	for _, line := range strings.Split(strings.ReplaceAll(stimulus, "\r\n", "\n"), "\n") {
		loc := reStimulusLine.FindStringIndex(line)
		if loc == nil {
			continue
		}
		env := line[:loc[1]]
		chat := ""
		if m := reEnvelopeChat.FindStringSubmatch(env); len(m) == 2 {
			chat = m[1]
		}
		words := line[loc[1]:]
		if named {
			if m := reEnvelopeName.FindStringSubmatch(env); len(m) == 2 && m[1] != "" {
				words = m[1] + ": " + words
			}
		}
		if _, ok := chats[chat]; !ok {
			order = append(order, chat)
		}
		chats[chat] = append([]string{words}, chats[chat]...)
	}
	out := make([]string, len(order))
	for i, c := range order {
		out[i] = strings.Join(chats[c], "\n")
	}
	return out
}

// SearchConcern mirrors one concern returned by `searchConcerns`.
type SearchConcern struct {
	Text  string
	Named string
}

// FullRetrievalRequest mirrors `RetrievalRequest` in kazusa-ref `memory/retrieve.ts`.
type FullRetrievalRequest struct {
	AgentID      string
	Stimulus     string
	Background   string
	Seeds        []string
	Unanswered   []string
	Contact      []string
	Plans        []string
	Familiarity  map[string]float64
	Stories      map[string]float64
	QueryVector  []float32
	QueryVectors [][]float32
	Now          int64
	Recalled     []string
	Associations *bool
}

// SearchConcerns mirrors `searchConcerns` in kazusa-ref `memory/retrieve.ts`.
func SearchConcerns(req FullRetrievalRequest) []SearchConcern {
	spoken := SpokenByChat(req.Stimulus, false)
	named := SpokenByChat(req.Stimulus, true)
	var raw []SearchConcern
	if len(spoken) > 0 {
		for i := range spoken {
			raw = append(raw, SearchConcern{Text: spoken[i], Named: named[i]})
		}
	} else {
		raw = append(raw, SearchConcern{Text: req.Stimulus, Named: req.Stimulus})
	}
	raw = append(raw, SearchConcern{Text: req.Background, Named: req.Background})
	pl := strings.Join(req.Plans, "\n")
	raw = append(raw, SearchConcern{Text: pl, Named: pl})

	seen := map[string]bool{}
	var out []SearchConcern
	for _, c := range raw {
		t := strings.TrimSpace(c.Text)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, SearchConcern{Text: t, Named: strings.TrimSpace(c.Named)})
	}
	return out
}

// SendersOf mirrors `sendersOf` in kazusa-ref `memory/retrieve.ts`.
func SendersOf(stimulus string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range reSenderLine.FindAllStringSubmatch(stimulus, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// BrainRequest mirrors `brainRequest` in kazusa-ref `memory/retrieve.ts`.
func BrainRequest(agentID, prompt, task string, here, awaiting []string, now int64) FullRetrievalRequest {
	var perceived []string
	for _, line := range strings.Split(strings.ReplaceAll(prompt, "\r\n", "\n"), "\n") {
		if reStimulusLine.MatchString(line) {
			perceived = append(perceived, line)
		}
	}
	seeds := append([]string{}, SendersOf(prompt)...)
	seeds = append(seeds, here...)
	return FullRetrievalRequest{
		AgentID:    agentID,
		Stimulus:   strings.Join(perceived, "\n"),
		Background: task,
		Seeds:      seeds,
		Contact:    here,
		Unanswered: awaiting,
		Now:        now,
	}
}

type nameCandidate struct {
	name        string
	capitalized bool
}

func namesOfPage(p markdown.Page, includeShort bool) []nameCandidate {
	out := []nameCandidate{{name: p.Name, capitalized: false}}
	for _, a := range p.Aliases {
		out = append(out, nameCandidate{name: a, capitalized: false})
	}
	out = append(out, nameCandidate{name: p.ID, capitalized: !strings.ContainsAny(p.ID, "-_")})
	if p.Kind == "person" {
		if includeShort && p.ShortName != "" {
			out = append(out, nameCandidate{name: p.ShortName, capitalized: true})
		}
		for _, part := range strings.Fields(p.Name) {
			if part != p.Name {
				out = append(out, nameCandidate{name: part, capitalized: true})
			}
		}
	}
	return out
}

// PageNames mirrors `pageNames` in kazusa-ref `memory/retrieve.ts`.
func PageNames(p markdown.Page) []string {
	seen := map[string]bool{}
	var out []string
	for _, nc := range namesOfPage(p, true) {
		if !seen[nc.name] {
			seen[nc.name] = true
			out = append(out, nc.name)
		}
	}
	return out
}

// MentionsIn mirrors `mentionsIn` in kazusa-ref `memory/retrieve.ts`.
func MentionsIn(text string, candidates []markdown.Page, mode string) []string {
	if mode == "" {
		mode = "recall"
	}
	exact := map[string]map[string]bool{}
	capMap := map[string]map[string]bool{}
	verbatim := map[string]map[string]bool{}
	var nonLatin [][2]string
	addTo := func(m map[string]map[string]bool, k, id string) {
		if m[k] == nil {
			m[k] = map[string]bool{}
		}
		m[k][id] = true
	}

	for _, p := range candidates {
		for _, nc := range namesOfPage(p, mode == "recall") {
			key := normText(nc.name)
			if len([]rune(key)) < 2 {
				continue
			}
			casedShort := mode == "recall" && nc.capitalized && nc.name == p.ShortName && isCasedStart(key)
			if !isLatinStr(key) && !casedShort {
				nonLatin = append(nonLatin, [2]string{key, p.ID})
				continue
			}
			if len([]rune(key)) < 3 {
				if isUpperAcronym(nc.name) {
					addTo(verbatim, nc.name, p.ID)
					continue
				}
				if !casedShort || isOrdinaryWord(key) {
					continue
				}
			}
			if nc.capitalized {
				addTo(capMap, key, p.ID)
			} else {
				addTo(exact, key, p.ID)
			}
		}
	}

	counts := map[string]int{}
	locs := wordTokenRe.FindAllStringIndex(text, -1)
	type tok struct {
		word  string
		lower string
		start bool
	}
	words := make([]tok, len(locs))
	for i, loc := range locs {
		w := text[loc[0]:loc[1]]
		starts := loc[0] == 0
		if !starts {
			prev := strings.TrimRightFunc(text[:loc[0]], unicode.IsSpace)
			if prev != "" {
				last := prev[len(prev)-1]
				starts = last == '.' || last == '!' || last == '?' || last == '\n'
			}
		}
		words[i] = tok{word: w, lower: strings.ToLower(w), start: starts}
	}

	for i := 0; i < len(words); i++ {
		for size := 5; size >= 1; size-- {
			if i+size > len(words) {
				continue
			}
			parts := make([]string, size)
			for k := 0; k < size; k++ {
				parts[k] = words[i+k].lower
			}
			key := strings.Join(parts, " ")
			if owners := exact[key]; len(owners) > 0 {
				for id := range owners {
					counts[id]++
				}
				i += size - 1
				break
			}
			if mode == "write" && size != 1 {
				continue
			}
			first := words[i]
			if size == 1 {
				for id := range verbatim[first.word] {
					counts[id]++
				}
			}
			firstRunes := []rune(first.word)
			if len(firstRunes) == 0 || !unicode.IsUpper(firstRunes[0]) {
				continue
			}
			if size == 1 && first.start && isOrdinaryWord(first.lower) {
				continue
			}
			if owners := capMap[key]; len(owners) > 0 {
				for id := range owners {
					counts[id]++
				}
				i += size - 1
				break
			}
		}
	}
	flat := normText(text)
	for _, nl := range nonLatin {
		if strings.Contains(flat, nl[0]) {
			counts[nl[1]]++
		}
	}
	ids := make([]string, 0, len(counts))
	for id := range counts {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if counts[ids[i]] != counts[ids[j]] {
			return counts[ids[i]] > counts[ids[j]]
		}
		return ids[i] < ids[j]
	})
	return ids
}

// Sight mirrors `Sight` in kazusa-ref `memory/retrieve.ts`.
type Sight struct {
	KnowledgeOf func(id string) Knowledge
	Eligible    func(id string) bool
	Candidates  map[string]markdown.Page
}

// SightOf mirrors `sightOf` in kazusa-ref `memory/retrieve.ts`.
func SightOf(mi *MemoryIndex, req FullRetrievalRequest) Sight {
	world := mi.World()
	personal := mi.Personal(req.AgentID)
	contact := map[string]bool{}
	for _, c := range req.Contact {
		contact[PageIDOf(c)] = true
	}
	knowledgeOf := func(id string) Knowledge {
		_, hasOwn := personal[id]
		k := world.Depth(req.AgentID, id, hasOwn)
		if contact[id] && depthOrder[k.Depth] < 2 {
			return Knowledge{Depth: DepthFamiliar, Why: "it is right in front of them"}
		}
		return k
	}
	eligible := func(id string) bool {
		if id == req.AgentID {
			return false
		}
		if _, hasOwn := personal[id]; hasOwn {
			return true
		}
		_, inW := world.Pages[id]
		return inW && knowledgeOf(id).Depth != DepthNone
	}
	cands := make(map[string]markdown.Page, len(world.Pages)+len(personal))
	for id, p := range world.Pages {
		if eligible(id) {
			cands[id] = p
		}
	}
	for id, p := range personal {
		if wp, ok := world.Pages[id]; ok {
			merged := p
			if merged.ShortName == "" {
				merged.ShortName = wp.ShortName
			}
			aSeen := map[string]bool{}
			var aliases []string
			for _, a := range append(append(append([]string{}, p.Aliases...), wp.Aliases...), wp.Name) {
				if !aSeen[a] {
					aSeen[a] = true
					aliases = append(aliases, a)
				}
			}
			merged.Aliases = aliases
			p = merged
		}
		cands[id] = p
	}
	return Sight{
		KnowledgeOf: knowledgeOf,
		Eligible:    eligible,
		Candidates:  cands,
	}
}

// RetrieveFull mirrors `retrieve` in kazusa-ref `memory/retrieve.ts` using `MemoryIndex`.
func RetrieveFull(mi *MemoryIndex, req FullRetrievalRequest) []RenderEntityInput {
	world := mi.World()
	personal := mi.Personal(req.AgentID)
	scope := PersonalScope(req.AgentID)
	contact := map[string]bool{}
	for _, c := range req.Contact {
		contact[PageIDOf(c)] = true
	}
	knowledgeOf := func(id string) Knowledge {
		_, hasOwn := personal[id]
		k := world.Depth(req.AgentID, id, hasOwn)
		if contact[id] && depthOrder[k.Depth] < 2 {
			return Knowledge{Depth: DepthFamiliar, Why: "it is right in front of them"}
		}
		return k
	}
	today := time.UnixMilli(req.Now).UTC().Format("2006-01-02")
	heardOf := func(pageID string, line markdown.HistoryLine) bool {
		if line.Date > today {
			return false
		}
		if own, ok := personal[pageID]; ok && own.Seen != "" && line.Date <= own.Seen {
			return true
		}
		return line.News && knowledgeOf(pageID).Depth != DepthNone
	}
	eligible := func(id string) bool {
		if id == req.AgentID {
			return false
		}
		if _, hasOwn := personal[id]; hasOwn {
			return true
		}
		_, inW := world.Pages[id]
		return inW && knowledgeOf(id).Depth != DepthNone
	}
	visible := func(h SearchHit) bool {
		if h.Scope == scope {
			return true
		}
		if h.PageID == req.AgentID {
			return false
		}
		if h.Layer == LayerH {
			return heardOf(h.PageID, markdown.HistoryLine{Date: h.Date, News: h.News, Text: h.Text})
		}
		need := DepthIntimate
		if h.Layer == LayerL0 {
			need = DepthHeardOf
		} else if h.Layer == LayerL1 {
			need = DepthFamiliar
		}
		return depthOrder[knowledgeOf(h.PageID).Depth] >= depthOrder[need]
	}
	pageOf := func(id string) (markdown.Page, bool) {
		if p, ok := personal[id]; ok {
			return p, true
		}
		p, ok := world.Pages[id]
		return p, ok
	}

	candList := make([]markdown.Page, 0, len(world.Pages)+len(personal))
	seenCand := map[string]bool{}
	for id, p := range world.Pages {
		if eligible(id) {
			seenCand[id] = true
			candList = append(candList, p)
		}
	}
	for id, p := range personal {
		if wp, ok := world.Pages[id]; ok {
			merged := p
			if merged.ShortName == "" {
				merged.ShortName = wp.ShortName
			}
			aSeen := map[string]bool{}
			var aliases []string
			for _, a := range append(append(append([]string{}, p.Aliases...), wp.Aliases...), wp.Name) {
				if !aSeen[a] {
					aSeen[a] = true
					aliases = append(aliases, a)
				}
			}
			merged.Aliases = aliases
			p = merged
		}
		if !seenCand[id] {
			candList = append(candList, p)
		} else {
			for i := range candList {
				if candList[i].ID == id {
					candList[i] = p
					break
				}
			}
		}
	}

	lists := map[RetrievalSignal][]string{}
	reached := map[string]map[string]bool{}
	passageScore := map[string]map[string]float64{}
	reach := func(pageID, txt string, sc float64) {
		if reached[pageID] == nil {
			reached[pageID] = map[string]bool{}
		}
		reached[pageID][txt] = true
		if passageScore[pageID] == nil {
			passageScore[pageID] = map[string]float64{}
		}
		if sc > passageScore[pageID][txt] {
			passageScore[pageID][txt] = sc
		}
	}

	var seeds []string
	seedSet := map[string]bool{}
	for _, s := range req.Seeds {
		id := PageIDOf(s)
		if _, ok := pageOf(id); ok && eligible(id) && !seedSet[id] {
			seedSet[id] = true
			seeds = append(seeds, id)
		}
	}
	lists[SigSeed] = seeds

	concerns := SearchConcerns(req)
	concernTexts := make([]string, len(concerns))
	for i, c := range concerns {
		concernTexts[i] = c.Text
	}
	mentionSet := map[string]bool{}
	var mentions []string
	addMention := func(id string) {
		if !mentionSet[id] {
			mentionSet[id] = true
			mentions = append(mentions, id)
		}
	}
	for _, id := range MentionsIn(strings.Join(concernTexts, "\n"), candList, "recall") {
		addMention(id)
	}
	for _, m := range reBacktickSlug.FindAllStringSubmatch(req.Stimulus+"\n"+req.Background, -1) {
		id := PageIDOf(m[1])
		if _, ok := pageOf(id); ok && eligible(id) {
			addMention(id)
		}
	}
	for _, id := range MentionsIn(req.Background, candList, "recall") {
		addMention(id)
	}
	lists[SigMention] = mentions

	var epMentions []string
	epSeen := map[string]bool{}
	for _, txt := range req.Recalled {
		for _, id := range MentionsIn(txt, candList, "recall") {
			if !epSeen[id] {
				epSeen[id] = true
				epMentions = append(epMentions, id)
			}
		}
	}
	lists[SigEpisode] = epMentions

	interleave := func(groups [][]string) []string {
		maxLen := 0
		for _, g := range groups {
			if len(g) > maxLen {
				maxLen = len(g)
			}
		}
		seen := map[string]bool{}
		var out []string
		for r := 0; r < maxLen; r++ {
			for _, g := range groups {
				if r < len(g) && !seen[g[r]] {
					seen[g[r]] = true
					out = append(out, g[r])
				}
			}
		}
		return out
	}

	isStory := func(id string) bool {
		p, ok := personal[id]
		return ok && p.Kind == "story"
	}
	hasStories := false
	for _, p := range personal {
		if p.Kind == "story" {
			hasStories = true
			break
		}
	}
	storyWords := map[string]float64{}
	storyNear := map[string]float64{}
	raiseScore := func(m map[string]float64, id string, val float64) {
		if cur, ok := m[id]; !ok || val > cur {
			m[id] = val
		}
	}

	var kwGroups [][]string
	for _, q := range concernTexts {
		rawHits := mi.Search(req.AgentID, q, 200)
		var found []SearchHit
		for _, h := range rawHits {
			if visible(h) {
				found = append(found, h)
			}
		}
		var storyHits []SearchHit
		if hasStories {
			for _, h := range mi.SearchStories(req.AgentID, q, 200, true) {
				if visible(h) {
					storyHits = append(storyHits, h)
				}
			}
		}
		topAll := 0.0
		if len(found) > 0 && found[0].Score > topAll {
			topAll = found[0].Score
		}
		if len(storyHits) > 0 && storyHits[0].Score > topAll {
			topAll = storyHits[0].Score
		}
		asked := float64(len(SearchWords(q)))
		if len(storyHits) > 0 && topAll > 0 {
			var told []SearchHit
			toldSeen := map[string]bool{}
			var toldIDs []string
			for _, h := range storyHits {
				if h.Score >= topAll*KeywordFloor {
					told = append(told, h)
					if !toldSeen[h.PageID] {
						toldSeen[h.PageID] = true
						toldIDs = append(toldIDs, h.PageID)
					}
				}
			}
			shared := mi.WordsMatched(req.AgentID, q, toldIDs)
			needed := math.Min(asked, math.Max(float64(MinKeywordWords), asked*StoryWordShare))
			for _, h := range told {
				if float64(shared[h.PageID]) >= needed {
					raiseScore(storyWords, h.PageID, h.Score/topAll)
				}
			}
		}
		var hits []SearchHit
		for _, h := range found {
			if h.Scope == scope {
				h.Score *= PersonalBoost
			}
			hits = append(hits, h)
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
		best := 0.0
		if len(hits) > 0 {
			best = hits[0].Score
		}
		var ids []string
		idSeen := map[string]bool{}
		for _, h := range hits {
			if h.Score >= best*KeywordFloor && !idSeen[h.PageID] {
				idSeen[h.PageID] = true
				ids = append(ids, h.PageID)
			}
		}
		wm := mi.WordsMatched(req.AgentID, q, ids)
		var kept []string
		keptSet := map[string]bool{}
		for _, id := range ids {
			own, hasOwn := personal[id]
			minNeed := float64(MinKeywordWords)
			if knowledgeOf(id).Depth == DepthHeardOf {
				minNeed = math.Max(minNeed, asked*HeardOfShare)
			}
			if (hasOwn && own.Kind != "day") || seedSet[id] || mentionSet[id] || float64(wm[id]) >= minNeed {
				kept = append(kept, id)
				keptSet[id] = true
				if len(kept) >= MaxKeywordPages {
					break
				}
			}
		}
		for _, h := range hits {
			if keptSet[h.PageID] && h.Score >= best*KeywordFloor {
				reach(h.PageID, h.Text, 0)
			}
		}
		kwGroups = append(kwGroups, kept)
	}
	lists[SigKeyword] = interleave(kwGroups)

	vectors := req.QueryVectors
	if len(vectors) == 0 && len(req.QueryVector) > 0 {
		vectors = [][]float32{req.QueryVector}
	}
	var semGroups [][]string
	for _, vec := range vectors {
		if hasStories {
			for _, h := range mi.NearestStories(req.AgentID, vec, 200, true) {
				if visible(h) {
					raiseScore(storyNear, h.PageID, h.Score)
				}
			}
		}
		var ids []string
		seen := map[string]bool{}
		for _, h := range mi.Nearest(req.AgentID, vec, 200) {
			if !visible(h) {
				continue
			}
			if h.Score < SemanticFloor {
				break
			}
			reach(h.PageID, h.Text, h.Score)
			if !seen[h.PageID] {
				seen[h.PageID] = true
				ids = append(ids, h.PageID)
				if len(ids) >= MaxSemanticPages {
					break
				}
			}
		}
		semGroups = append(semGroups, ids)
	}
	lists[SigSemantic] = interleave(semGroups)

	// 7. Salience signal (`memory/retrieve.ts:772-794`): unanswered first in request order,
	// then personal pages (incl. day) with open threads or recent notes sorted (newestNote DESC, openThreads DESC).
	{
		seenSal := make(map[string]bool)
		salIDs := make([]string, 0)
		for _, u := range req.Unanswered {
			id := PageIDOf(u)
			if id == "" || seenSal[id] || !eligible(id) {
				continue
			}
			if _, ok := pageOf(id); ok {
				seenSal[id] = true
				salIDs = append(salIDs, id)
			}
		}
		cutoffDay := time.UnixMilli(req.Now - RecentMS).UTC().Format("2006-01-02")
		type salPair struct {
			id      string
			latest  string
			threads int
		}
		var sp []salPair
		for id, pg := range personal {
			if seenSal[id] || !eligible(id) {
				continue
			}
			latest := ""
			for _, nt := range pg.Notes {
				if nt.Date > latest {
					latest = nt.Date
				}
			}
			if len(pg.OpenThreads) > 0 || (latest != "" && latest >= cutoffDay) {
				sp = append(sp, salPair{id: id, latest: latest, threads: len(pg.OpenThreads)})
			}
		}
		sort.Slice(sp, func(i, j int) bool {
			if sp[i].latest != sp[j].latest {
				return sp[i].latest > sp[j].latest
			}
			if sp[i].threads != sp[j].threads {
				return sp[i].threads > sp[j].threads
			}
			return sp[i].id < sp[j].id
		})
		for _, p := range sp {
			salIDs = append(salIDs, p.id)
		}
		lists[SigSalience] = salIDs
	}

	// 8. News signal (`memory/retrieve.ts`): recent world history news lines within RecentMS.
	if req.Now > 0 {
		cutoffDay := time.UnixMilli(req.Now - RecentMS).UTC().Format("2006-01-02")
		type newsPair struct {
			id   string
			date string
		}
		var np []newsPair
		for id, pg := range world.Pages {
			if !eligible(id) {
				continue
			}
			newest := ""
			for _, h := range pg.History {
				if h.News && h.Date >= cutoffDay && heardOf(id, h) && h.Date > newest {
					newest = h.Date
				}
			}
			if newest != "" {
				np = append(np, newsPair{id: id, date: newest})
			}
		}
		sort.Slice(np, func(i, j int) bool {
			if np[i].date != np[j].date {
				return np[i].date > np[j].date
			}
			return np[i].id < np[j].id
		})
		if len(np) > MaxNewsPages {
			np = np[:MaxNewsPages]
		}
		newsIDs := make([]string, 0, len(np))
		for _, p := range np {
			newsIDs = append(newsIDs, p.id)
		}
		lists[SigNews] = newsIDs
	}

	// 9. Graph signal (`memory/retrieve.ts:699-729`): 1-hop depth-gated links, place parent, touched, & personal backlinks.
	// Always computed for seeds+mentions regardless of req.Associations (which only gates passage-text associations).
	{
		hits := map[string]int{}
		cueSet := make(map[string]bool, len(seeds)+len(mentions))
		var directCueSources []string
		for _, id := range seeds {
			if !cueSet[id] {
				cueSet[id] = true
				directCueSources = append(directCueSources, id)
			}
		}
		for _, id := range mentions {
			if !cueSet[id] {
				cueSet[id] = true
				directCueSources = append(directCueSources, id)
			}
		}
		for _, srcID := range directCueSources {
			seenOut := map[string]bool{}
			var links []string
			if o, ok := personal[srcID]; ok {
				links = append(links, o.Links...)
				links = append(links, o.Touched...)
				links = append(links, o.Frontmatter.Touched...)
			}
			if c, ok := world.Pages[srcID]; ok {
				links = append(links, visibleLinks(c, knowledgeOf(srcID).Depth)...)
				if c.Place && c.Frontmatter.Parent != "" {
					links = append(links, c.Frontmatter.Parent)
				}
			}
			for _, rawTarget := range links {
				target := rawTarget
				if r, ok := world.Resolve(rawTarget); ok {
					target = r
				}
				if target == "" || target == srcID || seenOut[target] || isStory(target) || !eligible(target) {
					continue
				}
				seenOut[target] = true
				if _, ok := pageOf(target); ok {
					hits[target]++
				}
			}
		}
		// Reverse personal backlinks: count once per matching cue source across links & touched.
		for pid, op := range personal {
			if isStory(pid) || !eligible(pid) {
				continue
			}
			matchedSrc := map[string]bool{}
			allRefs := append(append(append([]string(nil), op.Links...), op.Touched...), op.Frontmatter.Touched...)
			for _, lk := range allRefs {
				target := lk
				if r, ok := world.Resolve(lk); ok {
					target = r
				}
				if target != pid && cueSet[target] && !matchedSrc[target] {
					matchedSrc[target] = true
					hits[pid]++
				}
			}
		}
		// Associations (`memory/retrieve.ts:730-765`): what a named non-person thing's own readable text brings to mind.
		if req.Associations == nil || *req.Associations {
			for _, srcID := range lists[SigMention] {
				pg, ok := pageOf(srcID)
				if !ok || pg.Kind == "person" {
					continue
				}
				for _, passage := range mi.Passages(req.AgentID, srcID) {
					if passage.Layer == LayerL0 || !visible(passage) {
						continue
					}
					rawHits := mi.Search(req.AgentID, passage.Text, 0)
					var aHits []SearchHit
					for _, h := range rawHits {
						if h.PageID != srcID && h.Layer != LayerL0 && !isStory(h.PageID) && visible(h) {
							aHits = append(aHits, h)
						}
					}
					if len(aHits) == 0 {
						continue
					}
					best := aHits[0].Score
					var near []SearchHit
					nearIDs := make([]string, 0, len(aHits))
					seenNear := map[string]bool{}
					for _, h := range aHits {
						if h.Score >= best*KeywordFloor {
							near = append(near, h)
							if !seenNear[h.PageID] {
								seenNear[h.PageID] = true
								nearIDs = append(nearIDs, h.PageID)
							}
						}
					}
					wm := mi.WordsMatched(req.AgentID, passage.Text, nearIDs)
					for _, h := range near {
						if !eligible(h.PageID) {
							continue
						}
						if h.Scope != scope && wm[h.PageID] < MinKeywordWords {
							continue
						}
						reach(h.PageID, h.Text, 0)
					}
				}
			}
		}
		graphIDs := make([]string, 0, len(hits))
		for id := range hits {
			graphIDs = append(graphIDs, id)
		}
		sort.Slice(graphIDs, func(i, j int) bool {
			if hits[graphIDs[i]] != hits[graphIDs[j]] {
				return hits[graphIDs[i]] > hits[graphIDs[j]]
			}
			return graphIDs[i] < graphIDs[j]
		})
		lists[SigGraph] = graphIDs
	}

	// 10. Stories signal (`memory/retrieve.ts`): near the moment first, then ease of recall + company.
	recalled := map[string]float64{}
	{
		company := map[string]bool{}
		for _, id := range seeds {
			company[id] = true
		}
		for _, id := range mentions {
			company[id] = true
		}
		storyIDs := map[string]bool{}
		for id := range storyWords {
			storyIDs[id] = true
		}
		for id := range storyNear {
			storyIDs[id] = true
		}
		for id := range storyIDs {
			pg, ok := personal[id]
			if !ok {
				continue
			}
			words := storyWords[id]
			var near float64
			if cos, hasCos := storyNear[id]; hasCos {
				near = cos + words*StoryWordsWeight
			} else {
				near = words * StoryWordsAloneWeight
			}
			if near < SemanticFloor {
				continue
			}
			theirs := false
			for _, ref := range append(append(append([]string(nil), pg.Touched...), pg.Frontmatter.Touched...), pg.Links...) {
				resolved := ref
				if r, ok := world.Resolve(ref); ok {
					resolved = r
				}
				if company[resolved] {
					theirs = true
					break
				}
			}
			act := 0.0
			if req.Stories != nil {
				act = req.Stories[id]
			}
			score := near + act*StoryActivationWeight
			if theirs {
				score += StoryCompanyWeight
			}
			recalled[id] = score
		}
		type storyRank struct {
			id    string
			score float64
		}
		sr := make([]storyRank, 0, len(recalled))
		for id, sc := range recalled {
			sr = append(sr, storyRank{id: id, score: sc})
		}
		sort.Slice(sr, func(i, j int) bool {
			if sr[i].score != sr[j].score {
				return sr[i].score > sr[j].score
			}
			return sr[i].id > sr[j].id
		})
		if len(sr) > StoryMaxCount {
			sr = sr[:StoryMaxCount]
		}
		sList := make([]string, len(sr))
		for i, item := range sr {
			sList[i] = item.id
		}
		lists[SigStory] = sList
	}

	// Match retrieve.ts:845-853: SigFamiliarity re-ranks already-retrieved candidate IDs only.
	if len(req.Familiarity) > 0 {
		seenRet := map[string]bool{}
		type famPair struct {
			id  string
			val float64
		}
		var fp []famPair
		for _, ids := range lists {
			for _, id := range ids {
				if seenRet[id] {
					continue
				}
				seenRet[id] = true
				if val, ok := req.Familiarity[id]; ok {
					fp = append(fp, famPair{id: id, val: val})
				}
			}
		}
		sort.Slice(fp, func(i, j int) bool {
			if fp[i].val != fp[j].val {
				return fp[i].val > fp[j].val
			}
			return fp[i].id < fp[j].id
		})
		famIDs := make([]string, 0, len(fp))
		for _, p := range fp {
			famIDs = append(famIDs, p.id)
		}
		lists[SigFamiliarity] = famIDs
	}

	// Deterministic signal order matching retrieve.ts.
	sigOrder := []RetrievalSignal{
		SigSeed, SigMention, SigEpisode, SigKeyword, SigSemantic,
		SigFamiliarity, SigSalience, SigNews, SigGraph, SigStory,
	}
	scores := map[string]float64{}
	sigMap := map[string][]RetrievalSignal{}
	for _, sig := range sigOrder {
		ids := lists[sig]
		w := SignalWeights[sig]
		for rank, id := range ids {
			scores[id] += w / (RankConstant + float64(rank))
			sigMap[id] = append(sigMap[id], sig)
		}
	}

	scoredIDs := make([]string, 0, len(scores))
	for id := range scores {
		scoredIDs = append(scoredIDs, id)
	}
	sort.Slice(scoredIDs, func(i, j int) bool {
		a, b := scoredIDs[i], scoredIDs[j]
		sa, sb := 0, 0
		if seedSet[a] {
			sa = 1
		}
		if seedSet[b] {
			sb = 1
		}
		if sa != sb {
			return sa > sb
		}
		if scores[a] != scores[b] {
			return scores[a] > scores[b]
		}
		return a < b
	})

	out := make([]RenderEntityInput, 0, len(scoredIDs))
	for _, id := range scoredIDs {
		var ownPtr, canonPtr *markdown.Page
		if o, ok := personal[id]; ok {
			cp := o
			ownPtr = &cp
		}
		if c, ok := world.Pages[id]; ok {
			cp := c
			canonPtr = &cp
		}
		openingSet := map[string]bool{}
		for _, pg := range []*markdown.Page{ownPtr, canonPtr} {
			if pg == nil {
				continue
			}
			parts := make([]string, 0, 2+len(pg.Aliases))
			if pg.Name != "" {
				parts = append(parts, pg.Name)
			}
			parts = append(parts, pg.Aliases...)
			if pg.Summary != "" {
				parts = append(parts, pg.Summary)
			}
			if len(parts) > 0 {
				openingSet[strings.Join(parts, " · ")] = true
			}
		}
		unitQ := make([][]float32, 0, len(vectors))
		for _, qv := range vectors {
			if len(qv) > 0 {
				unitQ = append(unitQ, Unit(qv, true))
			}
		}
		reachedList := make([]string, 0, len(reached[id]))
		for txt := range reached[id] {
			if openingSet[txt] {
				continue
			}
			reachedList = append(reachedList, txt)
		}
		sort.Strings(reachedList)
		passages := make([]ScoredPassage, 0, len(reachedList))
		for _, txt := range reachedList {
			sc := passageScore[id][txt]
			if sc <= 0 && len(unitQ) > 0 {
				if pv := mi.VectorOf(txt); len(pv) > 0 {
					for _, uq := range unitQ {
						if len(uq) == len(pv) {
							if d := Dot(uq, pv); d > sc {
								sc = d
							}
						}
					}
				}
			}
			if sc <= 0 {
				sc = PassageFloor
			}
			passages = append(passages, ScoredPassage{Text: txt, Score: sc})
		}
		sort.SliceStable(passages, func(i, j int) bool { return passages[i].Score > passages[j].Score })
		groups := make([]string, 0)
		if world.Upgraded() && canonPtr != nil && canonPtr.Kind == "person" {
			mem := world.Memberships(*canonPtr)
			type grpPair struct {
				id  string
				lvl string
			}
			gp := make([]grpPair, 0, len(mem))
			for gid, lvl := range mem {
				if gid == req.AgentID || depthOrder[knowledgeOf(gid).Depth] < depthOrder[DepthFamiliar] {
					continue
				}
				gp = append(gp, grpPair{id: gid, lvl: string(lvl)})
			}
			sort.SliceStable(gp, func(i, j int) bool {
				li, lj := levelOrder[markdown.Level(gp[i].lvl)], levelOrder[markdown.Level(gp[j].lvl)]
				if li != lj {
					return li > lj
				}
				return gp[i].id < gp[j].id
			})
			for _, g := range gp {
				groups = append(groups, g.id)
			}
		}
		hist := make([]markdown.HistoryLine, 0)
		if canonPtr != nil {
			for _, h := range canonPtr.History {
				if heardOf(id, h) {
					hist = append(hist, h)
				}
			}
			sort.SliceStable(hist, func(i, j int) bool { return hist[i].Date > hist[j].Date })
		}
		var recPtr *float64
		if rVal, ok := recalled[id]; ok {
			cp := rVal
			recPtr = &cp
		}
		out = append(out, RenderEntityInput{
			ID:        id,
			Personal:  ownPtr,
			World:     canonPtr,
			Knowledge: knowledgeOf(id),
			Signals:   sigMap[id],
			Score:     scores[id],
			Matched:   len(sigMap[id]) > 0,
			Groups:    groups,
			History:   hist,
			Reached:   reachedList,
			Passages:  passages,
			Recalled:  recPtr,
		})
	}
	return out
}

// PageLink mirrors `PageLink` returned by `linkedPages` in kazusa-ref `memory/retrieve.ts:463-485`.
type PageLink struct {
	ID      string
	Names   []string
	Words   string
	Vectors [][]float32
}

// LinkedPages returns pages named in `text` that `req.AgentID` can see (excluding self, days, and `skip`),
// carrying their display names/aliases and depth-visible passage words for episode retrieval (`memory/retrieve.ts:463`).
func LinkedPages(mi *MemoryIndex, req FullRetrievalRequest, text string, skip map[string]bool) []PageLink {
	if mi == nil || strings.TrimSpace(text) == "" {
		return nil
	}
	world := mi.World()
	personal := mi.Personal(req.AgentID)
	contactSet := make(map[string]bool, len(req.Contact))
	for _, c := range req.Contact {
		if cid := PageIDOf(c); cid != "" {
			contactSet[cid] = true
		}
		contactSet[c] = true
	}
	sight := SightOf(mi, req)
	cands := make([]markdown.Page, 0, len(world.Pages)+len(personal))
	byID := make(map[string]markdown.Page, len(world.Pages)+len(personal))
	for id, p := range world.Pages {
		if sight.Eligible(id) {
			cands = append(cands, p)
		}
		byID[id] = p
	}
	for id, p := range personal {
		if !sight.Eligible(id) {
			continue
		}
		if _, exists := byID[id]; !exists {
			cands = append(cands, p)
		}
		byID[id] = p
	}
	ids := MentionsIn(text, cands, "recall")
	if len(ids) == 0 {
		return nil
	}
	out := make([]PageLink, 0, len(ids))
	for _, id := range ids {
		if id == "" || id == req.AgentID || skip[id] {
			continue
		}
		p, ok := byID[id]
		if !ok || p.Kind == "day" {
			continue
		}
		var ownPtr, canonPtr *markdown.Page
		if o, ok := personal[id]; ok {
			cp := o
			ownPtr = &cp
		}
		if c, ok := world.Pages[id]; ok {
			cp := c
			canonPtr = &cp
		}
		k := world.Depth(req.AgentID, id, ownPtr != nil)
		if contactSet[id] && depthOrder[k.Depth] < 2 {
			k = Knowledge{Depth: DepthFamiliar, Why: "it is right in front of them"}
		}
		if k.Depth == DepthNone && ownPtr == nil {
			continue
		}
		merged := p
		if ownPtr != nil {
			merged = *ownPtr
			if canonPtr != nil {
				if merged.ShortName == "" {
					merged.ShortName = canonPtr.ShortName
				}
				aSeen := map[string]bool{}
				var aliases []string
				for _, a := range append(append(append([]string{}, merged.Aliases...), canonPtr.Aliases...), canonPtr.Name) {
					if a != "" && !aSeen[a] {
						aSeen[a] = true
						aliases = append(aliases, a)
					}
				}
				merged.Aliases = aliases
			}
		}
		names := PageNames(merged)
		if names == nil {
			names = []string{}
		}
		var wordParts []string
		if ownPtr != nil {
			if ownPtr.Summary != "" {
				wordParts = append(wordParts, ownPtr.Summary)
			}
			for _, nt := range ownPtr.Notes {
				if nt.Text != "" {
					wordParts = append(wordParts, nt.Text)
				}
			}
		}
		if canonPtr != nil && k.Depth != DepthNone {
			if canonPtr.Summary != "" {
				wordParts = append(wordParts, canonPtr.Summary)
			}
			if canonPtr.Lead != "" && depthOrder[k.Depth] >= depthOrder[DepthFamiliar] {
				wordParts = append(wordParts, canonPtr.Lead)
			}
		}
		var vecs [][]float32
		if mi.VectorsModel() != "" {
			for _, h := range mi.Passages(req.AgentID, id) {
				if h.Layer != LayerL0 && h.Layer != LayerL1 {
					continue
				}
				if h.Scope == WorldScope && k.Depth == DepthNone {
					continue
				}
				if v := mi.VectorOf(h.Text); len(v) > 0 {
					vecs = append(vecs, v)
				}
			}
		}
		out = append(out, PageLink{
			ID:      id,
			Names:   names,
			Words:   strings.Join(wordParts, " "),
			Vectors: vecs,
		})
	}
	return out
}
