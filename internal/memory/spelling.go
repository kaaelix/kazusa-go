package memory

import (
	"sort"
	"strings"
)

const (
	SpellCap = 8
	MaxTypos = 3
)

var TypoWeight = [3]float64{1, 0.5, 0.25}

var Stopwords = map[string]struct{}{
	"the": {}, "a": {}, "an": {}, "and": {}, "or": {}, "but": {}, "if": {}, "then": {}, "than": {}, "that": {},
	"this": {}, "these": {}, "those": {}, "to": {}, "of": {}, "in": {}, "on": {}, "at": {}, "for": {}, "from": {},
	"by": {}, "with": {}, "about": {}, "into": {}, "over": {}, "under": {}, "is": {}, "are": {}, "was": {}, "were": {},
	"be": {}, "been": {}, "being": {}, "am": {}, "do": {}, "does": {}, "did": {}, "done": {}, "have": {}, "has": {},
	"had": {}, "having": {}, "it": {}, "its": {}, "i": {}, "me": {}, "my": {}, "mine": {}, "you": {}, "your": {},
	"yours": {}, "he": {}, "him": {}, "his": {}, "she": {}, "her": {}, "hers": {}, "we": {}, "us": {}, "our": {},
	"they": {}, "them": {}, "their": {}, "not": {}, "no": {}, "yes": {}, "so": {}, "too": {}, "very": {}, "just": {},
	"can": {}, "could": {}, "will": {}, "would": {}, "shall": {}, "should": {}, "may": {}, "might": {}, "must": {},
	"what": {}, "which": {}, "who": {}, "whom": {}, "when": {}, "where": {}, "why": {}, "how": {}, "all": {}, "any": {},
	"some": {}, "more": {}, "most": {}, "other": {}, "such": {}, "only": {}, "own": {}, "same": {}, "there": {}, "here": {},
	"out": {}, "up": {}, "down": {}, "off": {}, "again": {}, "once": {}, "also": {}, "still": {}, "even": {}, "really": {},
	"like": {}, "get": {}, "got": {}, "go": {}, "going": {}, "went": {}, "come": {}, "came": {}, "know": {}, "think": {},
	"thought": {}, "want": {}, "say": {}, "said": {}, "tell": {}, "told": {}, "see": {}, "saw": {}, "look": {}, "today": {},
	"tomorrow": {}, "yesterday": {}, "now": {}, "hey": {}, "hi": {}, "hello": {}, "ok": {}, "okay": {}, "please": {},
	"thanks": {}, "thank": {}, "make": {}, "made": {}, "take": {}, "took": {}, "good": {}, "one": {}, "two": {}, "way": {}, "ever": {},
}

var NameLikeWords = map[string]struct{}{
	"hope": {}, "faith": {}, "grace": {}, "joy": {}, "may": {}, "june": {}, "april": {}, "august": {},
	"will": {}, "mark": {}, "bill": {}, "rob": {}, "sue": {}, "pat": {}, "art": {}, "rose": {},
	"lily": {}, "ivy": {}, "dawn": {}, "eve": {}, "summer": {}, "autumn": {}, "iris": {}, "hazel": {},
	"amber": {}, "ruby": {}, "pearl": {}, "jade": {}, "hunter": {}, "mason": {}, "parker": {}, "cooper": {},
	"taylor": {}, "carter": {}, "fisher": {}, "baker": {}, "miller": {}, "smith": {}, "drew": {}, "chase": {},
	"grant": {}, "lance": {}, "jack": {}, "frank": {}, "earl": {}, "dean": {}, "major": {}, "sage": {},
	"wren": {}, "robin": {}, "hare": {}, "fox": {}, "wolf": {}, "bear": {}, "hawk": {},
}

// IsMeantWord returns whether a term is a valid typo target (not stopword / name-like).
func IsMeantWord(term string) bool {
	if len([]rune(term)) < 3 {
		return false
	}
	if _, ok := Stopwords[term]; ok {
		return false
	}
	if _, ok := NameLikeWords[term]; ok {
		return false
	}
	return true
}

// TypoBudget matches Meilisearch defaults from `packages/client/src/typos.ts`.
func TypoBudget(word string) int {
	n := len([]rune(word))
	if n >= 9 {
		return 2
	}
	if n >= 5 {
		return 1
	}
	return 0
}

// EditDistance computes Damerau-Levenshtein distance with adjacent transposition = 1.
func EditDistance(a, b string, limit int) int {
	ra, rb := []rune(a), []rune(b)
	diff := len(ra) - len(rb)
	if diff < 0 {
		diff = -diff
	}
	if diff > limit {
		return limit + 1
	}
	var before []int
	previous := make([]int, len(rb)+1)
	for j := range previous {
		previous[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		row := make([]int, len(rb)+1)
		row[0] = i
		least := i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			val := minInt(previous[j]+1, minInt(row[j-1]+1, previous[j-1]+cost))
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				if trans := before[j-2] + 1; trans < val {
					val = trans
				}
			}
			row[j] = val
			if val < least {
				least = val
			}
		}
		if least > limit {
			return limit + 1
		}
		before = previous
		previous = row
	}
	return previous[len(rb)]
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TypoCost charges +1 extra if the first character differs.
func TypoCost(word, term string, limit int) int {
	d := EditDistance(word, term, limit)
	rw, rt := []rune(word), []rune(term)
	if len(rw) > 0 && len(rt) > 0 && rw[0] != rt[0] {
		return d + 1
	}
	return d
}

type VocabTerm struct {
	Term  string
	Texts int
}

type Alternative struct {
	Match string
	Typos int
}

// TyposOf finds up to MaxTypos closest matching terms from vocabulary.
func TyposOf(word string, terms []VocabTerm) []Alternative {
	limit := TypoBudget(word)
	if limit == 0 {
		return nil
	}
	type scored struct {
		term  VocabTerm
		typos int
	}
	var near []scored
	for _, t := range terms {
		if t.Term == word || !IsMeantWord(t.Term) {
			continue
		}
		typos := TypoCost(word, t.Term, limit)
		if typos >= 1 && typos <= limit {
			near = append(near, scored{term: t, typos: typos})
		}
	}
	sort.SliceStable(near, func(i, j int) bool {
		if near[i].typos != near[j].typos {
			return near[i].typos < near[j].typos
		}
		return near[i].term.Texts > near[j].term.Texts
	})
	if len(near) > MaxTypos {
		near = near[:MaxTypos]
	}
	out := make([]Alternative, len(near))
	for i, n := range near {
		out[i] = Alternative{Match: `"` + n.term.Term + `"`, Typos: n.typos}
	}
	return out
}

// JoinsOf finds 2-3 consecutive tokens written as one word in the index.
func JoinsOf(tokens []string, hasWord func(string) bool) []string {
	var out []string
	for from := 0; from < len(tokens); from++ {
		limit := from + 3
		if len(tokens) < limit {
			limit = len(tokens)
		}
		for to := from + 1; to < limit; to++ {
			w := strings.Join(tokens[from:to+1], "")
			if len([]rune(w)) >= 4 && IsMeantWord(w) && hasWord(w) {
				out = append(out, `"`+w+`"`)
			}
		}
	}
	return out
}
