package stories

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
)

// Line is something one character said, saw or heard and hasn't looked back on (`stories/stories.ts`).
type Line struct {
	Sequence   int64
	ChatID     string
	At         int64
	Own        bool
	Sender     string
	SenderName string
	Text       string
	Medium     messaging.ChatMedium
	Crowd      bool
	PlaceID    string
	Place      string
	Company    []memory.Speaker
}

// Block is one stretch of one chat, as one place or one talk.
type Block struct {
	At      int64
	Until   int64
	Text    string
	Own     int
	Medium  messaging.ChatMedium
	Cast    []memory.Speaker
	PlaceID string
	Said    memory.Said
}

// StoryAnswer is a story parsed from the memory model's reply.
type StoryAnswer struct {
	Kept    *int
	Blocks  []int
	Title   string
	What    string
	Told    string
	Learned string
}

// PageAnswer is a wiki page update parsed from the memory model's reply.
type PageAnswer struct {
	Page   *int
	Name   string
	Blocks []int
	Is     string
	Each   []memory.OneItem
	Now    string
	Thinks string
}

// Answer is one complete parsed look-back reply.
type Answer struct {
	Stories []StoryAnswer
	Pages   []PageAnswer
	Lately  string
	States  any
}

// Answers holds the 6 decision-model 0..4 scores for a story.
type Answers map[string]float64

// Span is where and when something happened in one chat.
type Span struct {
	At     int64
	Until  int64
	Medium messaging.ChatMedium
	ChatID string
}

// UnreadableAnswer indicates a refusal or truncated reply that cannot be parsed safely.
type UnreadableAnswer struct {
	Msg string
}

func (e *UnreadableAnswer) Error() string { return e.Msg }

func IsUnreadableAnswer(err error) bool {
	var u *UnreadableAnswer
	return errors.As(err, &u)
}

const (
	stretchChars = 1_200
	pauseMS      = int64(10 * 60_000)
	maxNames     = 8
	onTheWayPfx  = "way:"
	copyRunWords = 6
	linesWeight  = 3.0
	strengthBase = -30.0
	soonMS       = int64(20 * 60_000)
)

// Questions lists the 6 plain rubric questions about a story (`QUESTIONS`).
var Questions = []string{"body", "stake", "hurt", "rare", "known", "tell"}

var questionWeights = map[string]float64{
	"stake": 8,
	"tell":  7,
	"rare":  6,
	"body":  6,
	"known": 4,
	"hurt":  4,
}

var (
	reStoryWS        = regexp.MustCompile(`\s+`)
	reNumRange       = regexp.MustCompile(`(\d+)(?:\s*[-–]\s*(\d+))?`)
	reDivider        = regexp.MustCompile(`^\s*(?:={3,}|-{3,}|` + "```" + `.*)\s*$`)
	reFieldLine      = regexp.MustCompile(`^[*_#\s]*(STORY|BLOCKS|TITLE|SHORT|TOLD|LEARNED|PAGE|NAME|IS|ONES|NOW|THINKS|LATELY|STATES)[*_]*:[*_]*[ \t]*(.*)$`)
	rePartStart      = regexp.MustCompile(`^(?:STORY|PAGE|LATELY|STATES)$`)
	reBareWrap       = regexp.MustCompile(`^["“*_]+|["”*_]+$`)
	reEmptySaid      = regexp.MustCompile(`(?i)^[^\p{L}\p{N}]*(?:none|nothing|n/a)?[^\p{L}\p{N}]*$`)
	reGrandPrefix    = regexp.MustCompile(`(?i)^(the) (?:great|grand|epic|legendary)\s+`)
	rePageTagSuffix  = regexp.MustCompile(`(?i)\s*\((?:visitor|known|new|yours)[^)]*\)`)
	reEachBullet     = regexp.MustCompile(`^\s*[-*]\s*([^:]{2,60}):\s*(.+)$`)
	reHeadingStrip   = regexp.MustCompile(`^(?:#+\s+)+`)
	reWordTokens     = regexp.MustCompile(`[\p{L}\p{N}]+`)
	reNonWordTokens  = regexp.MustCompile(`[^\p{L}\p{N}]+`)
	reArticleLeading = regexp.MustCompile(`^(?:the|an?) `)
	reLongWords      = regexp.MustCompile(`[\p{L}\p{N}]{4,}`)
)

func pauseOf(medium messaging.ChatMedium) int64 {
	if medium == messaging.ChatMediumInPerson {
		return messaging.SilenceOf(medium)
	}
	return pauseMS
}

func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		n += utf16.RuneLen(r)
		if n < 0 {
			n = 0
		}
	}
	return n
}

func stretchesOf(lines []Line) [][]Line {
	type openBlock struct {
		idx   int
		chars int
	}
	open := make(map[string]*openBlock)
	var blocks [][]Line
	for _, line := range lines {
		lChars := utf16Len(line.Text)
		ob, ok := open[line.ChatID]
		if ok && len(blocks[ob.idx]) > 0 {
			last := blocks[ob.idx][len(blocks[ob.idx])-1]
			if line.At-last.At <= pauseOf(line.Medium) && ob.chars+lChars <= stretchChars {
				blocks[ob.idx] = append(blocks[ob.idx], line)
				ob.chars += lChars
				continue
			}
		}
		blocks = append(blocks, []Line{line})
		open[line.ChatID] = &openBlock{idx: len(blocks) - 1, chars: lChars}
	}
	return blocks
}

func momentOf(at int64) string {
	t := time.UnixMilli(at).UTC()
	return memory.ShortDate(t.Format("2006-01-02")) + " " + t.Format("15:04")
}

func blockOf(lines []Line) Block {
	first := lines[0]
	last := lines[len(lines)-1]
	companyOrder := []string{}
	company := make(map[string]string)
	for _, l := range lines {
		for _, sp := range l.Company {
			if _, exists := company[sp.ID]; !exists {
				companyOrder = append(companyOrder, sp.ID)
			}
			company[sp.ID] = sp.Name
		}
	}
	spokeOrder := []string{}
	spoke := make(map[string]string)
	ownCount := 0
	var held *Line
	for i := range lines {
		l := &lines[i]
		if l.Own {
			ownCount++
		} else {
			if _, exists := spoke[l.Sender]; !exists {
				spokeOrder = append(spokeOrder, l.Sender)
			}
			spoke[l.Sender] = l.SenderName
		}
		if held == nil && l.PlaceID != "" {
			held = l
		}
	}
	place := ""
	placeID := ""
	if held != nil {
		placeID = held.PlaceID
		if strings.HasPrefix(held.PlaceID, onTheWayPfx) {
			place = "on the way"
		} else {
			place = held.Place
		}
	}
	where := "texts"
	if first.Medium == messaging.ChatMediumInPerson {
		if place != "" {
			where = "in person, " + place
		} else {
			where = "in person"
		}
	} else if first.Crowd {
		where = "the big group chat"
	}
	var nameList []string
	for i, id := range companyOrder {
		if i >= maxNames {
			break
		}
		nameList = append(nameList, company[id])
	}
	header := momentOf(first.At) + ", " + where
	if len(nameList) > 0 {
		header += ", with " + strings.Join(nameList, ", ")
	}
	textLines := make([]string, 0, 1+len(lines))
	textLines = append(textLines, header)
	for _, l := range lines {
		textLines = append(textLines, l.Text)
	}
	castMap := make(map[string]string)
	var castOrder []string
	addCast := func(id, name string) {
		if _, exists := castMap[id]; !exists {
			castOrder = append(castOrder, id)
		}
		castMap[id] = name
	}
	if len(company) <= maxNames {
		for _, id := range companyOrder {
			addCast(id, company[id])
		}
	}
	for _, id := range spokeOrder {
		addCast(id, spoke[id])
	}
	cast := make([]memory.Speaker, 0, len(castOrder))
	for _, id := range castOrder {
		cast = append(cast, memory.Speaker{ID: id, Name: castMap[id]})
	}
	return Block{
		At:      first.At,
		Until:   last.At,
		Text:    strings.Join(textLines, "\n"),
		Own:     ownCount,
		Medium:  first.Medium,
		Cast:    cast,
		PlaceID: placeID,
		Said:    memory.Said{ChatID: first.ChatID, From: first.Sequence, To: last.Sequence},
	}
}

// BlocksOf groups lines into contiguous blocks, dropping crowd stretches the character didn't speak in.
func BlocksOf(lines []Line) []Block {
	var out []Block
	for _, st := range stretchesOf(lines) {
		if st[0].Crowd {
			spoke := false
			for _, l := range st {
				if l.Own {
					spoke = true
					break
				}
			}
			if !spoke {
				continue
			}
		}
		out = append(out, blockOf(st))
	}
	return out
}

// TakenPartIn keeps in-person stretches and text stretches the character spoke in.
func TakenPartIn(lines []Line) []Line {
	// Track kept stretches by occurrence index (matching JS Set<Line> object identity)
	// rather than l.Sequence, so duplicate sequence numbers never conflate distinct lines.
	type lineKey struct {
		seq   int64
		chat  string
		at    int64
		own   bool
		text  string
	}
	kept := make(map[lineKey]bool)
	for _, st := range stretchesOf(lines) {
		keep := st[0].Medium == messaging.ChatMediumInPerson
		if !keep {
			for _, l := range st {
				if l.Own {
					keep = true
					break
				}
			}
		}
		if keep {
			for _, l := range st {
				kept[lineKey{seq: l.Sequence, chat: l.ChatID, at: l.At, own: l.Own, text: l.Text}] = true
			}
		}
	}
	var out []Line
	for _, l := range lines {
		if kept[lineKey{seq: l.Sequence, chat: l.ChatID, at: l.At, own: l.Own, text: l.Text}] {
			out = append(out, l)
		}
	}
	return out
}

// Numbered formats blocks for the prompt, numbered from 1.
func Numbered(blocks []Block) string {
	parts := make([]string, len(blocks))
	for i, b := range blocks {
		parts[i] = fmt.Sprintf("== %d. %s", i+1, b.Text)
	}
	return strings.Join(parts, "\n\n")
}

// NumbersIn parses "3-5, 9" into sorted unique 1..most integers.
func NumbersIn(text string, most int) []int {
	found := make(map[int]bool)
	for _, m := range reNumRange.FindAllStringSubmatch(text, -1) {
		from, err := strconv.Atoi(m[1])
		if err != nil {
			continue
		}
		to := from
		if m[2] != "" {
			if t, err := strconv.Atoi(m[2]); err == nil {
				to = t
			}
		}
		if to > most {
			to = most
		}
		for n := from; n <= to; n++ {
			if n > 0 {
				found[n] = true
			}
		}
	}
	out := make([]int, 0, len(found))
	for n := range found {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

func flatS(text string) string {
	return strings.TrimSpace(reStoryWS.ReplaceAllString(text, " "))
}

func bareS(text string) string {
	return strings.TrimSpace(reBareWrap.ReplaceAllString(flatS(text), ""))
}

func saidS(text string) string {
	if reEmptySaid.MatchString(text) {
		return ""
	}
	return flatS(text)
}

func plainlyTitle(title string) string {
	return reGrandPrefix.ReplaceAllString(bareS(title), "$1 ")
}

func accountOf(text string) string {
	var out []string
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(reHeadingStrip.ReplaceAllString(strings.TrimSpace(line), ""))
		if t != "" {
			out = append(out, t)
		}
	}
	return strings.Join(out, "\n\n")
}

func eachIn(text string) []memory.OneItem {
	var out []memory.OneItem
	for _, line := range strings.Split(text, "\n") {
		if m := reEachBullet.FindStringSubmatch(line); len(m) == 3 {
			if name := bareS(m[1]); name != "" {
				out = append(out, memory.OneItem{Name: name, Text: flatS(m[2])})
			}
		}
	}
	return out
}

func statesIn(text string) any {
	start := strings.IndexByte(text, '{')
	end := strings.LastIndexByte(text, '}')
	if start < 0 || end <= start {
		return nil
	}
	var v any
	if err := json.Unmarshal([]byte(text[start:end+1]), &v); err != nil {
		return nil
	}
	return v
}

var (
	rePlaceK = regexp.MustCompile(`\bK(\d+)`)
	rePlaceP = regexp.MustCompile(`\bP(\d+)`)
)

func placeOf(text, mark string, most int) *int {
	var re *regexp.Regexp
	switch mark {
	case "K":
		re = rePlaceK
	case "P":
		re = rePlaceP
	default:
		re = regexp.MustCompile(`\b` + regexp.QuoteMeta(mark) + `(\d+)`)
	}
	m := re.FindStringSubmatch(text)
	if len(m) != 2 {
		return nil
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 || n > most {
		return nil
	}
	v := n - 1
	return &v
}

// AnswerCounts provides bounds for `AnswerIn`.
type AnswerCounts struct {
	Stories int
	Pages   int
	Blocks  int
}

// AnswerIn parses a look-back model reply (`answerIn` in `stories/stories.ts`).
func AnswerIn(reply string, count AnswerCounts) (Answer, error) {
	var parts []map[string]string
	var cur map[string]string
	field := ""
	for _, line := range strings.Split(reply, "\n") {
		if reDivider.MatchString(line) {
			field = ""
			continue
		}
		if m := reFieldLine.FindStringSubmatch(line); len(m) == 3 {
			name, rest := m[1], m[2]
			field = name
			if rePartStart.MatchString(name) {
				cur = make(map[string]string)
				parts = append(parts, cur)
			}
			if cur != nil {
				cur[field] = rest
			}
		} else if cur != nil && field != "" {
			cur[field] = cur[field] + "\n" + line
		}
	}
	if len(parts) == 0 {
		return Answer{}, &UnreadableAnswer{Msg: "The reply has none of its parts."}
	}
	only := func(name string) string {
		for i := len(parts) - 1; i >= 0; i-- {
			if v, ok := parts[i][name]; ok {
				return v
			}
		}
		return ""
	}
	if strings.TrimSpace(only("LATELY")) == "" {
		return Answer{}, &UnreadableAnswer{Msg: "The reply stops before its last line."}
	}
	blocksOfField := func(text string) []int {
		nums := NumbersIn(text, count.Blocks)
		out := make([]int, len(nums))
		for i, n := range nums {
			out[i] = n - 1
		}
		return out
	}

	var stories []StoryAnswer
	var pages []PageAnswer
	for _, one := range parts {
		if storyVal, hasStory := one["STORY"]; hasStory {
			told := accountOf(one["TOLD"])
			title := plainlyTitle(one["TITLE"])
			kept := placeOf(storyVal, "K", count.Stories)
			learned := saidS(one["LEARNED"])
			where := blocksOfField(one["BLOCKS"])
			if told == "" || len(where) == 0 || (title == "" && kept == nil) {
				continue
			}
			what := flatS(one["SHORT"])
			if what == "" {
				ft := flatS(told)
				runes := []rune(ft)
				if len(runes) > 200 {
					what = string(runes[:200])
				} else {
					what = ft
				}
			}
			stories = append(stories, StoryAnswer{
				Kept:    kept,
				Blocks:  where,
				Title:   title,
				What:    what,
				Told:    told,
				Learned: learned,
			})
		}
		if pageVal, hasPage := one["PAGE"]; hasPage {
			pg := placeOf(pageVal, "P", count.Pages)
			rawName := one["NAME"]
			if loc := rePageTagSuffix.FindStringIndex(rawName); loc != nil {
				rawName = rawName[:loc[0]] + rawName[loc[1]:]
			}
			name := bareS(rawName)
			if name == "" && pg == nil {
				continue
			}
			pages = append(pages, PageAnswer{
				Page:   pg,
				Name:   name,
				Blocks: blocksOfField(one["BLOCKS"]),
				Is:     saidS(one["IS"]),
				Each:   eachIn(one["ONES"]),
				Now:    saidS(one["NOW"]),
				Thinks: saidS(one["THINKS"]),
			})
		}
	}
	return Answer{
		Stories: stories,
		Pages:   pages,
		Lately:  saidS(only("LATELY")),
		States:  statesIn(only("STATES")),
	}, nil
}

func wordRuns(text string) map[string]bool {
	words := reWordTokens.FindAllString(strings.ToLower(text), -1)
	out := make(map[string]bool)
	if len(words) < copyRunWords {
		return out
	}
	for i := 0; i <= len(words)-copyRunWords; i++ {
		out[strings.Join(words[i:i+copyRunWords], " ")] = true
	}
	return out
}

// NewIn drops paragraphs that mostly repeat 6-word runs from `before` (`newIn`).
func NewIn(told, before string) string {
	known := wordRuns(before)
	var kept []string
	for _, para := range strings.Split(told, "\n\n") {
		runs := wordRuns(para)
		overlap := 0
		for r := range runs {
			if known[r] {
				overlap++
			}
		}
		if overlap*2 <= len(runs) {
			kept = append(kept, para)
		}
	}
	return strings.Join(kept, "\n\n")
}

// SameName normalizes a name for comparison (`sameName`).
func SameName(name string) string {
	s := strings.TrimSpace(reNonWordTokens.ReplaceAllString(strings.ToLower(name), " "))
	s = reArticleLeading.ReplaceAllString(s, "")
	runes := []rune(s)
	if len(runes) >= 4 && runes[len(runes)-1] == 's' && unicode.IsLetter(runes[len(runes)-2]) && unicode.IsLetter(runes[len(runes)-3]) && unicode.IsLetter(runes[len(runes)-4]) {
		s = string(runes[:len(runes)-1])
	}
	return s
}

// WasNamed reports whether every longer word stem of `name` appears in lower-cased `words` (`wasNamed`).
func WasNamed(name, words string) bool {
	found := reLongWords.FindAllString(strings.ToLower(name), -1)
	var stems []string
	if len(found) > 0 {
		for _, w := range found {
			r := []rune(w)
			if len(r) > 5 {
				r = r[:5]
			}
			stems = append(stems, string(r))
		}
	} else {
		stems = []string{strings.ToLower(name)}
	}
	for _, st := range stems {
		if !strings.Contains(words, st) {
			return false
		}
	}
	return true
}

// StrengthOf computes story strength 0..100 from the 6 rubric answers and own line count (`strengthOf`).
func StrengthOf(answers Answers, ownLines int) float64 {
	sum := strengthBase + linesWeight*math.Log2(1+float64(ownLines))
	for _, k := range Questions {
		sum += questionWeights[k] * answers[k]
	}
	if sum < 0 {
		sum = 0
	}
	if sum > 100 {
		sum = 100
	}
	return math.Round(sum)
}

// CameFrom returns the index of the earlier story this one continued from in the same in-person chat within 20 min (`cameFrom`).
func CameFrom(story []Span, earlier [][]Span) *int {
	bestGap := int64(math.MaxInt64)
	bestIdx := -1
	for i, spans := range earlier {
		for _, sp := range story {
			for _, before := range spans {
				if sp.Medium != messaging.ChatMediumInPerson || sp.ChatID != before.ChatID {
					continue
				}
				gap := sp.At - before.Until
				if gap < 0 {
					gap = -gap
				}
				if gap <= soonMS && gap <= bestGap {
					bestGap = gap
					bestIdx = i
				}
			}
		}
	}
	if bestIdx < 0 {
		return nil
	}
	return &bestIdx
}
