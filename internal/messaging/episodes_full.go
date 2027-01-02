package messaging

import (
	"math"
	"regexp"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
)

const OpenCandidates = 40

type SearchEntity struct {
	ID    string
	Names []string
}

type PageSourceWindow struct {
	From     int64
	To       int64
	Speakers []string
}

type PageLink struct {
	ID       string
	Names    []string
	Mentions func(text string) bool
	Vectors  [][]float32
	Words    string
	Source   *PageSourceWindow
	Said     []memory.Said
}

type Episode struct {
	ChatID string     `json:"chatId"`
	Score  float64    `json:"score"`
	Lines  []ChatLine `json:"lines"`
}

type EpisodeRecency struct {
	Now   int64
	Since int64
}

type EpisodeVectors struct {
	Model  string
	ByText [][]float32 // nil element allowed
	Extra  [][]float32
}

type EpisodeLimits struct {
	MaxEpisodes    *int
	Diversity      float64
	Floor          *float64
	Weights        *RecallWeights
	PartialWeights *PartialRecallWeights
	LinkSpreads    *float64
	LinksPerPage   *int
	HubShare       *float64
	NamesFirst     *bool
}

type EpisodeSearchQuery struct {
	Texts    []string
	Context  string
	Speakers []string
	ChatID   *string
	Pages    []PageLink
	Hidden   *HiddenLines
	Recency  *EpisodeRecency
	Vectors  *EpisodeVectors
	Limits   *EpisodeLimits
}

type ChunkCues struct {
	Chunk        Chunk
	Open         bool
	HasText      bool
	Text         float64
	HasContext   bool
	Context      float64
	HasWords     bool
	Words        float64
	HasCtxWords  bool
	ContextWords float64
	Link         bool
	Source       bool
}

type RankedChunk struct {
	Chunk Chunk
	Score float64
	Cues  ChunkCues
}

var (
	reNonAlnum       = regexp.MustCompile(`[^\p{L}\p{N}]+`)
	reWordChars      = regexp.MustCompile(`[\p{L}\p{N}']+`)
	reContextSpeaker = regexp.MustCompile(`(?m)^[^:\n]*: `)
)

func deliveryWords(lines []MessageDelivery) map[string]struct{} {
	words := make(map[string]struct{})
	for _, l := range lines {
		for _, w := range reWordChars.FindAllString(strings.ToLower(HeardAsParams(l.Params)), -1) {
			if len([]rune(w)) >= ShortWordLen {
				words[w] = struct{}{}
			}
		}
	}
	return words
}

func addressOfDelivery(d MessageDelivery, agentID string) string {
	for _, c := range d.Copies {
		if c.AgentID == agentID && c.SessionKey != "" {
			return c.SessionKey
		}
	}
	return "agent:" + agentID + ":chat:" + d.ChatID
}

func costOfDeliveries(lines []MessageDelivery) int {
	sum := 0
	for _, l := range lines {
		sum += DeliveryLineCost(l)
	}
	return sum
}

// PhrasesOf builds an FTS5 OR phrase query from entities' names and ids.
func PhrasesOf(entities []SearchEntity) string {
	seen := make(map[string]bool)
	var out []string
	for _, e := range entities {
		candidates := append(append([]string(nil), e.Names...), e.ID)
		for _, raw := range candidates {
			p := strings.TrimSpace(reNonAlnum.ReplaceAllString(raw, " "))
			if p == "" || seen[p] {
				continue
			}
			seen[p] = true
			out = append(out, `"`+p+`"`)
		}
	}
	return strings.Join(out, " OR ")
}

func curveOfFoundChunks(hits []FoundChunk) (mean, spread float64, ok bool) {
	if len(hits) < 2 {
		return 0, 0, false
	}
	scores := make([]float64, len(hits))
	for i, h := range hits {
		scores[i] = h.Score
	}
	return CurveOf(scores)
}

func applyRecallWeights(base RecallWeights, override *RecallWeights, partial *PartialRecallWeights) RecallWeights {
	out := base
	if override != nil {
		out = *override
	}
	if partial != nil {
		if partial.Text != nil {
			out.Text = *partial.Text
		}
		if partial.Context != nil {
			out.Context = *partial.Context
		}
		if partial.Words != nil {
			out.Words = *partial.Words
		}
		if partial.ContextWords != nil {
			out.ContextWords = *partial.ContextWords
		}
		if partial.Age != nil {
			out.Age = *partial.Age
		}
		if partial.SameChat != nil {
			out.SameChat = *partial.SameChat
		}
		if partial.Speaker != nil {
			out.Speaker = *partial.Speaker
		}
		if partial.Open != nil {
			out.Open = *partial.Open
		}
		if partial.Link != nil {
			out.Link = *partial.Link
		}
		if partial.Source != nil {
			out.Source = *partial.Source
		}
	}
	return out
}

// RankChunks is the full 100% port of kazusa-ref `rankChunks` in `messaging/episodes.ts`.
func RankChunks(store *MessageStore, agentID string, query EpisodeSearchQuery) []RankedChunk {
	hidden := make(map[string]bool)
	if query.Hidden != nil {
		for _, id := range query.Hidden.IDs {
			hidden[id] = true
		}
	}
	var since *int64
	var now *int64
	if query.Recency != nil {
		s := query.Recency.Since
		n := query.Recency.Now
		since = &s
		now = &n
	}
	limits := EpisodeLimits{}
	if query.Limits != nil {
		limits = *query.Limits
	}
	weights := applyRecallWeights(DefaultRecallWeights(), limits.Weights, limits.PartialWeights)
	allWithin := ChunkWithin{Limit: math.MaxInt32, Since: since}
	allWithHidden := ChunkWithin{Limit: math.MaxInt32, Since: since, Hidden: query.Hidden}

	linesCache := make(map[int64][]MessageDelivery)
	heardLines := func(c Chunk) []MessageDelivery {
		if lines, ok := linesCache[c.N]; ok {
			return lines
		}
		lines := store.ChunkLines(agentID, c)
		linesCache[c.N] = lines
		return lines
	}
	shownMostly := func(c Chunk) bool {
		if len(hidden) == 0 {
			return false
		}
		anyHidden := false
		for _, id := range c.IDs {
			if hidden[id] {
				anyHidden = true
				break
			}
		}
		if !anyHidden {
			return false
		}
		lines := heardLines(c)
		shown := 0
		for _, l := range lines {
			if hidden[l.ID] {
				shown++
			}
		}
		return shown*2 >= len(lines)
	}

	cuesMap := make(map[int64]*ChunkCues)
	cuesOf := func(c Chunk, open bool) *ChunkCues {
		found, ok := cuesMap[c.N]
		if !ok {
			found = &ChunkCues{Chunk: c, Open: open}
			cuesMap[c.N] = found
		}
		return found
	}
	setBest := func(c *ChunkCues, key string, val float64) {
		switch key {
		case "text":
			if !c.HasText || val > c.Text {
				c.HasText = true
				c.Text = val
			}
		case "context":
			if !c.HasContext || val > c.Context {
				c.HasContext = true
				c.Context = val
			}
		case "words":
			if !c.HasWords || val > c.Words {
				c.HasWords = true
				c.Words = val
			}
		case "contextWords":
			if !c.HasCtxWords || val > c.ContextWords {
				c.HasCtxWords = true
				c.ContextWords = val
			}
		}
	}

	// 1. Vectors: text + context (extra) + page vectors in one NearestChunks batch.
	type askedVec struct {
		key string
		vec []float32
	}
	var asked []askedVec
	if query.Vectors != nil {
		for _, v := range query.Vectors.ByText {
			if len(v) > 0 {
				asked = append(asked, askedVec{key: "text", vec: v})
			}
		}
		for _, v := range query.Vectors.Extra {
			if len(v) > 0 {
				asked = append(asked, askedVec{key: "context", vec: v})
			}
		}
	}
	pageVecs := make([][][]float32, len(query.Pages))
	anyPageVec := false
	for i, p := range query.Pages {
		if query.Vectors != nil && len(p.Vectors) > 0 {
			pageVecs[i] = p.Vectors
			anyPageVec = true
		}
	}
	var nearest [][]FoundChunk
	if query.Vectors != nil && (len(asked) > 0 || anyPageVec) {
		batch := make([][]float32, 0, len(asked))
		for _, a := range asked {
			batch = append(batch, a.vec)
		}
		for _, pv := range pageVecs {
			batch = append(batch, pv...)
		}
		nearest = store.NearestChunks(agentID, query.Vectors.Model, batch, allWithin)
	}
	for i := 0; i < len(asked) && i < len(nearest); i++ {
		var near []FoundChunk
		for _, hit := range nearest[i] {
			if !shownMostly(hit.Chunk) {
				near = append(near, hit)
			}
		}
		mean, spread, ok := curveOfFoundChunks(near)
		if !ok {
			continue
		}
		denom := spread
		if denom == 0 {
			denom = 1
		}
		for _, hit := range near {
			setBest(cuesOf(hit.Chunk, false), asked[i].key, (hit.Score-mean)/denom)
		}
	}

	// 2. BM25 words over closed chunks.
	byWords := func(text, key string) {
		spelled := store.Spell(text)
		if len(spelled.Tiers) == 0 {
			return
		}
		raw := store.FindChunks(agentID, "", &spelled, allWithHidden)
		var hits []FoundChunk
		for _, h := range raw {
			if !shownMostly(h.Chunk) {
				hits = append(hits, h)
			}
		}
		if len(hits) == 0 || hits[0].Score <= 0 {
			return
		}
		top := hits[0].Score
		for _, h := range hits {
			s := h.Score
			if s < 0 {
				s = 0
			}
			setBest(cuesOf(h.Chunk, false), key, s/top)
		}
	}
	for _, text := range query.Texts {
		byWords(text, "words")
	}

	// 3. Unchunked open lines by words.
	for _, text := range query.Texts {
		spelled := store.Spell(text)
		if len(spelled.Tiers) == 0 {
			continue
		}
		hits := store.Find(agentID, "", &spelled, SearchWithin{
			Limit:     OpenCandidates,
			Since:     since,
			Hidden:    query.Hidden,
			Unchunked: true,
		})
		if len(hits) == 0 || hits[0].Score <= 0 {
			continue
		}
		top := hits[0].Score
		for _, h := range hits {
			ch, ok := store.ChunkHolding(h.Message.ChatID, h.Message.Sequence, true)
			if ok && ch.Closed == "" && !shownMostly(*ch) {
				s := h.Score
				if s < 0 {
					s = 0
				}
				setBest(cuesOf(*ch, true), "words", s/top)
			}
		}
	}
	if query.Context != "" {
		stripped := reContextSpeaker.ReplaceAllString(query.Context, "")
		byWords(stripped, "contextWords")
	}

	// 4. Passive recall: open conversations in other chats.
	if now != nil {
		for _, ch := range store.OpenChunks(agentID, since) {
			if (query.ChatID == nil || ch.ChatID != *query.ChatID) && !shownMostly(ch) {
				cuesOf(ch, true)
			}
		}
	}

	// 5. Wiki page links and note sources.
	if len(query.Pages) > 0 {
		at := len(asked)
		hubShare := HubShare
		if limits.HubShare != nil {
			hubShare = *limits.HubShare
		}
		hub := float64(HubFloor)
		if s := float64(store.ChunksHeard(agentID, since)) * hubShare; s > hub {
			hub = s
		}
		linkSpreads := LinkSpreads
		if limits.LinkSpreads != nil {
			linkSpreads = *limits.LinkSpreads
		}
		linksPerPage := LinksPerPage
		if limits.LinksPerPage != nil {
			linksPerPage = *limits.LinksPerPage
		}
		namesFirst := true
		if limits.NamesFirst != nil {
			namesFirst = *limits.NamesFirst
		}
		standing := func(c Chunk) float64 {
			f, ok := cuesMap[c.N]
			if !ok {
				return math.Inf(-1)
			}
			best := math.Inf(-1)
			if f.HasText && f.Text > best {
				best = f.Text
			}
			if f.HasContext && f.Context > best {
				best = f.Context
			}
			return best
		}

		for pIdx, page := range query.Pages {
			end := at + len(pageVecs[pIdx])
			var lists [][]FoundChunk
			if at < len(nearest) {
				if end > len(nearest) {
					end = len(nearest)
				}
				lists = nearest[at:end]
			}
			at += len(pageVecs[pIdx])

			if page.Said != nil {
				holding := make(map[int64]Chunk)
				for _, stretch := range page.Said {
					for _, ch := range store.ChunksOver(stretch.ChatID, stretch.From, stretch.To) {
						if (since == nil || ch.LastAt >= *since) && len(heardLines(ch)) > 0 && !shownMostly(ch) {
							holding[ch.N] = ch
						}
					}
				}
				bearing := func(ch Chunk) float64 {
					s := standing(ch)
					if s < 0 {
						s = 0
					}
					var w float64
					if f, ok := cuesMap[ch.N]; ok {
						w = f.Words
					}
					return s + w
				}
				sortedChunks := make([]Chunk, 0, len(holding))
				for _, ch := range holding {
					sortedChunks = append(sortedChunks, ch)
				}
				sort.Slice(sortedChunks, func(i, j int) bool {
					bi, bj := bearing(sortedChunks[i]), bearing(sortedChunks[j])
					if bi != bj {
						return bi > bj
					}
					if sortedChunks[i].FirstAt != sortedChunks[j].FirstAt {
						return sortedChunks[i].FirstAt < sortedChunks[j].FirstAt
					}
					return sortedChunks[i].N < sortedChunks[j].N
				})
				if linksPerPage < 0 {
					linksPerPage = 0
				}
				if len(sortedChunks) > linksPerPage {
					sortedChunks = sortedChunks[:linksPerPage]
				}
				for _, ch := range sortedChunks {
					cuesOf(ch, false).Source = true
				}
				continue
			}

			if page.Source != nil {
				src := page.Source
				spkSet := make(map[string]bool, len(src.Speakers))
				for _, sp := range src.Speakers {
					spkSet[sp] = true
				}
				then := func(c Chunk) bool {
					for _, l := range heardLines(c) {
						if l.Timestamp >= src.From && l.Timestamp < src.To {
							if len(spkSet) == 0 || spkSet[l.Sender] {
								return true
							}
						}
					}
					return false
				}
				nearestTo := make(map[int64]FoundChunk)
				for _, hits := range lists {
					for _, h := range hits {
						if shownMostly(h.Chunk) {
							continue
						}
						if cur, ok := nearestTo[h.Chunk.N]; !ok || h.Score > cur.Score {
							nearestTo[h.Chunk.N] = h
						}
					}
				}
				byVec := make([]FoundChunk, 0, len(nearestTo))
				for _, h := range nearestTo {
					byVec = append(byVec, h)
				}
				sort.Slice(byVec, func(i, j int) bool {
					return byVec[i].Score > byVec[j].Score
				})
				var picked *Chunk
				for i := range byVec {
					if then(byVec[i].Chunk) {
						picked = &byVec[i].Chunk
						break
					}
				}
				if picked == nil && page.Words != "" {
					spelled := store.Spell(page.Words)
					if len(spelled.Tiers) > 0 {
						for _, h := range store.FindChunks(agentID, "", &spelled, allWithHidden) {
							if !shownMostly(h.Chunk) && then(h.Chunk) {
								ch := h.Chunk
								picked = &ch
								break
							}
						}
					}
				}
				if picked != nil {
					cuesOf(*picked, false).Source = true
				}
				continue
			}

			linked := make(map[int64]Chunk)
			byName := make(map[int64]bool)
			for _, hits := range lists {
				var near []FoundChunk
				for _, h := range hits {
					if !shownMostly(h.Chunk) {
						near = append(near, h)
					}
				}
				mean, spread, ok := curveOfFoundChunks(near)
				if !ok {
					continue
				}
				thresh := mean + linkSpreads*spread
				for _, h := range near {
					if h.Score > thresh {
						linked[h.Chunk.N] = h.Chunk
					}
				}
			}
			namesQ := PhrasesOf([]SearchEntity{{ID: "", Names: page.Names}})
			if namesQ != "" {
				for _, h := range store.FindChunks(agentID, namesQ, nil, allWithHidden) {
					if shownMostly(h.Chunk) {
						continue
					}
					if float64(len(linked)) > hub {
						break
					}
					matched := true
					if page.Mentions != nil {
						parts := make([]string, 0, len(heardLines(h.Chunk)))
						for _, l := range heardLines(h.Chunk) {
							parts = append(parts, HeardAsParams(l.Params))
						}
						matched = page.Mentions(strings.Join(parts, "\n"))
					}
					if matched {
						linked[h.Chunk.N] = h.Chunk
						byName[h.Chunk.N] = true
					}
				}
			}
			if float64(len(linked)) > hub {
				continue
			}
			list := make([]Chunk, 0, len(linked))
			for _, c := range linked {
				list = append(list, c)
			}
			sort.Slice(list, func(i, j int) bool {
				if namesFirst && byName[list[i].N] != byName[list[j].N] {
					return byName[list[i].N]
				}
				si, sj := standing(list[i]), standing(list[j])
				if si != sj {
					return si > sj
				}
				if list[i].LastAt != list[j].LastAt {
					return list[i].LastAt > list[j].LastAt
				}
				return list[i].N < list[j].N
			})
			if linksPerPage < 0 {
				linksPerPage = 0
			}
			if len(list) > linksPerPage {
				list = list[:linksPerPage]
			}
			for _, c := range list {
				cuesOf(c, false).Link = true
			}
		}
	}

	// 6. Speaker rank: newest chunk where one of `speakers` spoke gets rank 0.
	spkSet := make(map[string]bool, len(query.Speakers))
	for _, sp := range query.Speakers {
		spkSet[sp] = true
	}
	spokenRank := make(map[int64]int)
	if len(spkSet) > 0 {
		var spkChunks []Chunk
		for _, f := range cuesMap {
			for _, l := range heardLines(f.Chunk) {
				if spkSet[l.Sender] {
					spkChunks = append(spkChunks, f.Chunk)
					break
				}
			}
		}
		sort.Slice(spkChunks, func(i, j int) bool {
			if spkChunks[i].LastAt != spkChunks[j].LastAt {
				return spkChunks[i].LastAt > spkChunks[j].LastAt
			}
			return spkChunks[i].N < spkChunks[j].N
		})
		for rank, c := range spkChunks {
			spokenRank[c.N] = rank
		}
	}

	floor := RecallFloor
	if limits.Floor != nil {
		floor = *limits.Floor
	}
	var out []RankedChunk
	for _, f := range cuesMap {
		// Exclude talk to an empty huddle room.
		if strings.HasPrefix(f.Chunk.ChatID, "huddle:") {
			onlySelf := true
			for _, a := range f.Chunk.Audience {
				if a != agentID {
					onlySelf = false
					break
				}
			}
			if onlySelf {
				continue
			}
		}
		score := weights.Text*f.Text +
			weights.Context*f.Context +
			weights.Words*f.Words +
			weights.ContextWords*f.ContextWords
		if now != nil {
			ageHours := math.Max(0, float64(*now-f.Chunk.LastAt)/3_600_000.0)
			score += weights.Age * math.Log1p(ageHours)
		}
		if query.ChatID != nil && f.Chunk.ChatID == *query.ChatID {
			score += weights.SameChat
		}
		if rank, ok := spokenRank[f.Chunk.N]; ok {
			score += weights.Speaker / float64(1+rank)
		}
		if f.Open && now != nil && (query.ChatID == nil || f.Chunk.ChatID != *query.ChatID) {
			score += weights.Open
		}
		if f.Link {
			score += weights.Link
		}
		if f.Source {
			score += weights.Source
		}
		if score > floor {
			out = append(out, RankedChunk{Chunk: f.Chunk, Score: score, Cues: *f})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		if out[i].Chunk.LastAt != out[j].Chunk.LastAt {
			return out[i].Chunk.LastAt > out[j].Chunk.LastAt
		}
		return out[i].Chunk.N < out[j].Chunk.N
	})
	if out == nil {
		out = []RankedChunk{}
	}
	return out
}

// FindEpisodes is the full 100% port of kazusa-ref `findEpisodes` in `messaging/episodes.ts`.
func FindEpisodes(store *MessageStore, agentID string, query EpisodeSearchQuery, budget int) []Episode {
	if budget < 0 {
		budget = EpisodesTokens
	} else if budget == 0 {
		return []Episode{}
	}
	hidden := make(map[string]bool)
	if query.Hidden != nil {
		for _, id := range query.Hidden.IDs {
			hidden[id] = true
		}
	}
	var since *int64
	if query.Recency != nil {
		s := query.Recency.Since
		since = &s
	}
	limits := EpisodeLimits{}
	if query.Limits != nil {
		limits = *query.Limits
	}
	linesCache := make(map[int64][]MessageDelivery)
	heardLines := func(c Chunk) []MessageDelivery {
		if lines, ok := linesCache[c.N]; ok {
			return lines
		}
		lines := store.ChunkLines(agentID, c)
		linesCache[c.N] = lines
		return lines
	}
	ranked := RankChunks(store, agentID, query)
	type poolItem struct {
		rc    RankedChunk
		words map[string]struct{}
	}
	maxPool := len(ranked)
	if limits.Diversity > 0 && maxPool > DiversePool {
		maxPool = DiversePool
	}
	pool := make([]poolItem, maxPool)
	for i := 0; i < maxPool; i++ {
		var w map[string]struct{}
		if limits.Diversity > 0 {
			w = deliveryWords(heardLines(ranked[i].Chunk))
		}
		pool[i] = poolItem{rc: ranked[i], words: w}
	}
	spread := 1.0
	if len(pool) > 1 {
		spread = pool[0].rc.Score - pool[len(pool)-1].rc.Score
	}

	type window struct {
		conversation int64
		chatID       string
		lines        []MessageDelivery
		score        float64
	}
	var windows []window
	var chosen []map[string]struct{}
	held := make(map[string]bool)
	used := 0
	chunks := 0
	maxChunks := math.MaxInt32
	if limits.MaxEpisodes != nil {
		maxChunks = *limits.MaxEpisodes
	}
	for len(pool) > 0 && chunks < maxChunks {
		at := 0
		if limits.Diversity > 0 && len(chosen) > 0 {
			bestVal := math.Inf(-1)
			for i, entry := range pool {
				maxOverlap := 0.0
				for _, cw := range chosen {
					if sim := WordSimilarity(entry.words, cw); sim > maxOverlap {
						maxOverlap = sim
					}
				}
				val := entry.rc.Score - limits.Diversity*maxOverlap*spread
				if val > bestVal {
					bestVal = val
					at = i
				}
			}
		}
		picked := pool[at]
		pool = append(pool[:at], pool[at+1:]...)

		var lines []MessageDelivery
		for _, l := range heardLines(picked.rc.Chunk) {
			if hidden[l.ID] || (since != nil && l.Timestamp < *since) || held[l.ID] {
				continue
			}
			lines = append(lines, l)
		}
		if len(lines) == 0 {
			continue
		}
		extra := costOfDeliveries(lines)
		if used+extra > budget {
			continue
		}
		used += extra
		chunks++
		if picked.words != nil {
			chosen = append(chosen, picked.words)
		}
		for _, l := range lines {
			held[l.ID] = true
		}
		convKey := store.ConversationOf(picked.rc.Chunk.ChatID, picked.rc.Chunk.FirstSequence)
		mergedIdx := -1
		for i := range windows {
			if windows[i].chatID == picked.rc.Chunk.ChatID && windows[i].conversation == convKey {
				mergedIdx = i
				break
			}
		}
		if mergedIdx >= 0 {
			windows[mergedIdx].lines = append(windows[mergedIdx].lines, lines...)
			if picked.rc.Score > windows[mergedIdx].score {
				windows[mergedIdx].score = picked.rc.Score
			}
		} else {
			windows = append(windows, window{
				conversation: convKey,
				chatID:       picked.rc.Chunk.ChatID,
				lines:        lines,
				score:        picked.rc.Score,
			})
		}
	}

	sort.Slice(windows, func(i, j int) bool {
		return windows[i].score > windows[j].score
	})
	out := make([]Episode, len(windows))
	for i, w := range windows {
		sort.Slice(w.lines, func(a, b int) bool {
			return w.lines[a].Sequence < w.lines[b].Sequence
		})
		lines := make([]ChatLine, len(w.lines))
		for j, l := range w.lines {
			lines[j] = ChatLine{
				ID:         l.ID,
				SessionKey: addressOfDelivery(l, agentID),
				Sender:     l.Sender,
				SenderName: l.SenderName,
				Timestamp:  l.Timestamp,
				Text:       HeardAsParams(l.Params),
			}
		}
		out[i] = Episode{
			ChatID: w.chatID,
			Score:  w.score,
			Lines:  lines,
		}
	}
	return out
}
