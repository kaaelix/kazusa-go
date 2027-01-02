package memory

import (
	"regexp"
	"sort"
	"strings"
	"time"
)

const FTSTokenizer = "porter unicode61 remove_diacritics 2"

var wordTokenRe = regexp.MustCompile(`[\p{L}\p{N}]+`)

// SearchWords extracts up to 24 unique searchable words (len >= 3, non-stopword, non-name-like).
func SearchWords(text string) []string {
	seen := make(map[string]bool)
	var out []string
	for _, w := range wordTokenRe.FindAllString(strings.ToLower(text), -1) {
		if len([]rune(w)) < 3 || seen[w] {
			continue
		}
		if _, ok := Stopwords[w]; ok {
			continue
		}
		if _, ok := NameLikeWords[w]; ok {
			continue
		}
		seen[w] = true
		out = append(out, w)
		if len(out) >= 24 {
			break
		}
	}
	return out
}

// NameWords splits a name into lowercased tokens of length >= 4.
func NameWords(name string) []string {
	var out []string
	for _, w := range wordTokenRe.FindAllString(strings.ToLower(name), -1) {
		if len([]rune(w)) >= 4 {
			out = append(out, w)
		}
	}
	return out
}

type Tier struct {
	Match  string
	Weight float64
}

type SpelledWord struct {
	Word         string
	Alternatives []Alternative
}

type SpelledQuery struct {
	Words []SpelledWord
	Tiers []Tier
}

type WeightedRows[R any] struct {
	Weight float64
	Rows   []R
}

type MergedRow[R any] struct {
	Row   R
	Score float64
}

// MergeTiers merges rows across weighted FTS5 tiers, summing weight * score per key, descending.
func MergeTiers[R any, K comparable](tiers []WeightedRows[R], key func(R) K, score func(R) float64) []MergedRow[R] {
	merged := make(map[K]*MergedRow[R])
	var order []K
	for _, t := range tiers {
		for _, row := range t.Rows {
			id := key(row)
			s := t.Weight * score(row)
			if cur, ok := merged[id]; ok {
				cur.Score += s
			} else {
				merged[id] = &MergedRow[R]{Row: row, Score: s}
				order = append(order, id)
			}
		}
	}
	out := make([]MergedRow[R], len(order))
	for i, id := range order {
		out[i] = *merged[id]
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].Score > out[j].Score
	})
	return out
}

// SpellerSource abstracts the underlying FTS5 index counts and vocabulary.
type SpellerSource struct {
	Count func(query string, cap int) int
	Words func() []VocabTerm
}

// Speller computes typo/split/join tiers against an index vocabulary with optional TTL caching.
type Speller struct {
	source SpellerSource
	ttl    time.Duration
	now    func() time.Time

	cache map[string][]Alternative
	count map[string]int
	terms []VocabTerm
	hasT  bool
	since time.Time
}

func NewSpeller(source SpellerSource, ttl time.Duration) *Speller {
	return &Speller{
		source: source,
		ttl:    ttl,
		now:    time.Now,
		cache:  make(map[string][]Alternative),
		count:  make(map[string]int),
	}
}

func (s *Speller) Forget() {
	s.cache = make(map[string][]Alternative)
	s.count = make(map[string]int)
	s.terms = nil
	s.hasT = false
}

const maxSpellerEntries = 2048

func (s *Speller) vocabCount(query string) int {
	if c, ok := s.count[query]; ok {
		return c
	}
	c := s.source.Count(query, SpellCap)
	if len(s.count) >= maxSpellerEntries {
		s.count = make(map[string]int)
	}
	s.count[query] = c
	return c
}

func (s *Speller) vocabTerms() []VocabTerm {
	if !s.hasT {
		s.terms = s.source.Words()
		s.hasT = true
	}
	return s.terms
}

func orOf(parts []string) string {
	seen := make(map[string]bool)
	var out []string
	for _, p := range parts {
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return strings.Join(out, " OR ")
}

type joinHit struct {
	from  int
	to    int
	match string
}

func (s *Speller) splitOf(word string) (Alternative, bool) {
	runes := []rune(word)
	if len(runes) < 6 {
		return Alternative{}, false
	}
	bestTexts := 0
	bestLeft, bestRight := "", ""
	for at := 3; at <= len(runes)-3; at++ {
		left, right := string(runes[:at]), string(runes[at:])
		if !IsMeantWord(left) || !IsMeantWord(right) {
			continue
		}
		cl := s.vocabCount(`"` + left + `"`)
		cr := s.vocabCount(`"` + right + `"`)
		texts := cl
		if cr < texts {
			texts = cr
		}
		if texts > 0 && texts > bestTexts && s.vocabCount(`"`+left+" "+right+`"`) > 0 {
			bestTexts = texts
			bestLeft = left
			bestRight = right
		}
	}
	if bestTexts == 0 {
		return Alternative{}, false
	}
	return Alternative{Match: `"` + bestLeft + " " + bestRight + `"`, Typos: 1}, true
}

func (s *Speller) Spell(text string, words []string) SpelledQuery {
	if s.ttl > 0 && !s.since.IsZero() && s.now().Sub(s.since) > s.ttl {
		s.Forget()
	}
	if len(s.count) == 0 && len(s.cache) == 0 {
		s.since = s.now()
	}
	tokens := wordTokenRe.FindAllString(strings.ToLower(text), -1)
	missing := func(tok string) bool {
		return len([]rune(tok)) < 3 || s.vocabCount(`"`+tok+`"`) == 0
	}
	hasMissing := false
	for _, tok := range tokens {
		if missing(tok) {
			hasMissing = true
			break
		}
	}
	var joins []joinHit
	if hasMissing {
		for from := 0; from < len(tokens); from++ {
			limit := from + 3
			if len(tokens) < limit {
				limit = len(tokens)
			}
			for to := from + 1; to < limit; to++ {
				sliceMissing := false
				for k := from; k <= to; k++ {
					if missing(tokens[k]) {
						sliceMissing = true
						break
					}
				}
				if !sliceMissing {
					continue
				}
				w := strings.Join(tokens[from:to+1], "")
				if len([]rune(w)) >= 4 && IsMeantWord(w) && s.vocabCount(`"`+w+`"`) > 0 {
					joins = append(joins, joinHit{from: from, to: to, match: `"` + w + `"`})
				}
			}
		}
	}
	wordSet := make(map[string]bool, len(words))
	for _, w := range words {
		wordSet[w] = true
	}
	owners := make([]string, len(joins))
	for i, j := range joins {
		var covered []string
		for k := j.from; k <= j.to; k++ {
			if wordSet[tokens[k]] {
				covered = append(covered, tokens[k])
			}
		}
		owner := ""
		for _, c := range covered {
			if missing(c) {
				owner = c
				break
			}
		}
		if owner == "" && len(covered) > 0 {
			owner = covered[0]
		}
		owners[i] = owner
	}

	spelled := make([]SpelledWord, 0, len(words)+len(joins))
	for _, word := range words {
		own, ok := s.cache[word]
		if !ok {
			if s.vocabCount(`"`+word+`"`) > 0 {
				own = nil
			} else {
				own = TyposOf(word, s.vocabTerms())
				if sp, has := s.splitOf(word); has {
					own = append(own, sp)
				}
			}
			if len(s.cache) >= maxSpellerEntries {
				s.cache = make(map[string][]Alternative)
			}
			s.cache[word] = own
		}
		alts := append([]Alternative(nil), own...)
		for i, j := range joins {
			if owners[i] == word {
				alts = append(alts, Alternative{Match: j.match, Typos: 1})
			}
		}
		spelled = append(spelled, SpelledWord{Word: word, Alternatives: alts})
	}
	unownedSeen := make(map[string]bool)
	for i, j := range joins {
		if owners[i] != "" {
			continue
		}
		w := strings.Trim(j.match, `"`)
		if unownedSeen[w] {
			continue
		}
		unownedSeen[w] = true
		spelled = append(spelled, SpelledWord{
			Word:         w,
			Alternatives: []Alternative{{Match: j.match, Typos: 1}},
		})
	}

	var tiers []Tier
	exactParts := make([]string, len(words))
	for i, w := range words {
		exactParts[i] = `"` + w + `"`
	}
	if exact := orOf(exactParts); exact != "" {
		tiers = append(tiers, Tier{Match: exact, Weight: TypoWeight[0]})
	}
	for typos := 1; typos <= 2; typos++ {
		var parts []string
		for _, sw := range spelled {
			for _, alt := range sw.Alternatives {
				if alt.Typos == typos {
					parts = append(parts, alt.Match)
				}
			}
		}
		if match := orOf(parts); match != "" {
			tiers = append(tiers, Tier{Match: match, Weight: TypoWeight[typos]})
		}
	}
	return SpelledQuery{Words: spelled, Tiers: tiers}
}
