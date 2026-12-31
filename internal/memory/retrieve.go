package memory

import (
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

type RetrievalSignal string

const (
	SigSeed        RetrievalSignal = "seed"
	SigMention     RetrievalSignal = "mention"
	SigKeyword     RetrievalSignal = "keyword"
	SigSemantic    RetrievalSignal = "semantic"
	SigNews        RetrievalSignal = "news"
	SigGraph       RetrievalSignal = "graph"
	SigSalience    RetrievalSignal = "salience"
	SigFamiliarity RetrievalSignal = "familiarity"
	SigStory       RetrievalSignal = "story"
	SigEpisode     RetrievalSignal = "episode"
)

var SignalWeights = map[RetrievalSignal]float64{
	SigSeed:        4,
	SigMention:     3,
	SigKeyword:     1.5,
	SigSemantic:    1.5,
	SigNews:        1,
	SigGraph:       1,
	SigEpisode:     1,
	SigSalience:    0.5,
	SigFamiliarity: 0.5,
	SigStory:       1.5,
}

type RetrievedEntity struct {
	ID        string            `json:"id"`
	Page      markdown.Page     `json:"page"`
	Knowledge Knowledge         `json:"knowledge"`
	Signals   []RetrievalSignal `json:"signals"`
	Score     float64           `json:"score"`
}

type RetrieveRequest struct {
	AgentID     string
	Stimulus    string
	Seeds       []string
	Familiarity map[string]float64
	MaxResults  int
}

// Retrieve mirrors multi-signal scoring in kazusa-ref `memory/retrieve.ts` (seed, mention, keyword FTS5, graph link, familiarity).
func Retrieve(wm *WorldModel, idx *IndexDB, req RetrieveRequest) []RetrievedEntity {
	if req.MaxResults <= 0 {
		req.MaxResults = 8
	}
	type acc struct {
		signals map[RetrievalSignal]bool
		score   float64
	}
	accs := make(map[string]*acc)
	add := func(id string, sig RetrievalSignal, mult float64) {
		if _, ok := wm.Pages[id]; !ok {
			return
		}
		a, ok := accs[id]
		if !ok {
			a = &acc{signals: make(map[RetrievalSignal]bool)}
			accs[id] = a
		}
		a.signals[sig] = true
		a.score += SignalWeights[sig] * mult
	}

	// 1. Seeds (people/places directly present).
	for _, s := range req.Seeds {
		if id, ok := wm.Resolve(s); ok {
			add(id, SigSeed, 1)
		}
	}

	// 2. Direct mentions in stimulus.
	haystack := strings.ToLower(req.Stimulus)
	for id, p := range wm.Pages {
		for _, name := range append([]string{p.Name}, p.Aliases...) {
			if len([]rune(name)) >= 3 && strings.Contains(haystack, strings.ToLower(name)) {
				add(id, SigMention, 1)
				break
			}
		}
	}

	// 3. FTS5 keyword matches.
	if idx != nil && strings.TrimSpace(req.Stimulus) != "" {
		hits, _ := idx.SearchFTS("world", req.Stimulus, 8)
		for _, h := range hits {
			add(h.ID, SigKeyword, 1)
		}
	}

	// 4. One-hop graph links from seeded/mentioned entities.
	var base []string
	for id := range accs {
		base = append(base, id)
	}
	for _, id := range base {
		k := wm.KnowledgeOf(req.AgentID, id)
		if k.Depth == DepthNone {
			continue
		}
		for _, link := range wm.Pages[id].Links {
			if targetID, ok := wm.Resolve(link); ok {
				add(targetID, SigGraph, 1)
			}
		}
	}

	// 5. ACT-R familiarity boost.
	for id, act := range req.Familiarity {
		if act > 0 {
			add(id, SigFamiliarity, act/5.0)
		}
	}

	var out []RetrievedEntity
	for id, a := range accs {
		k := wm.KnowledgeOf(req.AgentID, id)
		if k.Depth == DepthNone && !a.signals[SigSeed] {
			continue
		}
		sigs := make([]RetrievalSignal, 0, len(a.signals))
		for s := range a.signals {
			sigs = append(sigs, s)
		}
		out = append(out, RetrievedEntity{
			ID:        id,
			Page:      wm.Pages[id],
			Knowledge: k,
			Signals:   sigs,
			Score:     a.score,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Score > out[j].Score
	})
	if len(out) > req.MaxResults {
		out = out[:req.MaxResults]
	}
	return out
}
