package contextengine

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

// ErrInvalidContextOverrides is returned by ValidateContextOverrides on schema/bounds failure.
var ErrInvalidContextOverrides = errors.New("invalid context overrides")

// Config mirrors `CONTEXT_ENGINE_CONFIG` in kazusa-ref `context-engine/config.ts`.
type Config struct {
	MaxContextTokens          int    `json:"maxContextTokens"`
	DecisionMaxTokens         int    `json:"decisionMaxTokens"`
	DecisionShortTermHours    int    `json:"decisionShortTermHours"`
	DecisionIdentityMaxTokens int    `json:"decisionIdentityMaxTokens"`
	DecisionSoulMaxTokens     int    `json:"decisionSoulMaxTokens"`
	DecisionMemoryMaxTokens   int    `json:"decisionMemoryMaxTokens"`
	DecisionBrainMaxTokens    int    `json:"decisionBrainMaxTokens"`
	DecisionHistoryMaxTokens  int    `json:"decisionHistoryMaxTokens"`
	DecisionWikiMaxTokens     int    `json:"decisionWikiMaxTokens"`
	DecisionStimulusMaxTokens int    `json:"decisionStimulusMaxTokens"`
	DecisionHistoryItems      int    `json:"decisionHistoryItems"`
	DecisionWikiMaxArticles   int    `json:"decisionWikiMaxArticles"`
	RoleplaySkill             string `json:"roleplaySkill"`
}

// UnmarshalJSON accepts `"maxContextTokens": "unlimited"` (`UnlimitedContextTokens`) as well as numeric values.
func (c *Config) UnmarshalJSON(data []byte) error {
	type alias Config
	aux := struct {
		MaxContextTokens json.RawMessage `json:"maxContextTokens"`
		*alias
	}{alias: (*alias)(c)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if len(aux.MaxContextTokens) > 0 && string(aux.MaxContextTokens) != "null" {
		var s string
		if json.Unmarshal(aux.MaxContextTokens, &s) == nil {
			if s != "unlimited" {
				return fmt.Errorf("invalid maxContextTokens: %q", s)
			}
			c.MaxContextTokens = UnlimitedContextTokens
		} else {
			var n int
			if err := json.Unmarshal(aux.MaxContextTokens, &n); err != nil {
				return fmt.Errorf("invalid maxContextTokens: %w", err)
			}
			c.MaxContextTokens = n
		}
	}
	return nil
}

// MarshalJSON emits `"unlimited"` when MaxContextTokens == UnlimitedContextTokens (`context-engine/config.ts:17-19`).
func (c Config) MarshalJSON() ([]byte, error) {
	type alias Config
	var maxTok any = c.MaxContextTokens
	if c.MaxContextTokens == UnlimitedContextTokens {
		maxTok = "unlimited"
	}
	return json.Marshal(struct {
		MaxContextTokens any `json:"maxContextTokens"`
		alias
	}{
		MaxContextTokens: maxTok,
		alias:            alias(c),
	})
}

func DefaultConfig() Config {
	return Config{
		MaxContextTokens:          64_000,
		DecisionMaxTokens:         24_000,
		DecisionShortTermHours:    4,
		DecisionIdentityMaxTokens: 1_000,
		DecisionSoulMaxTokens:     4_000,
		DecisionMemoryMaxTokens:   1_000,
		DecisionBrainMaxTokens:    800,
		DecisionHistoryMaxTokens:  1_600,
		DecisionWikiMaxTokens:     800,
		DecisionStimulusMaxTokens: 512,
		DecisionHistoryItems:      60,
		DecisionWikiMaxArticles:   4,
		RoleplaySkill:             "roleplay-conventions",
	}
}

// DialogueConstants mirrors `DIALOGUE` in `context-engine/config.ts`.
var Dialogue = struct {
	ActivityHours         int
	ActivityGridHours     int
	ActivityWordsHours    int
	ActivityTrimTo        float64
	TailClosedChunks      int
	RecordGapMinutes      int
	TailMinutes           int
	TailChatTokens        int
	TailTokens            int
	TailOtherChatsMinutes int
	NotesTokens           int
	InboxRows             int
	InboxHours            int
	InboxOwnHours         int
	InboxLineTokens       int
	EpisodeHours          int
	EpisodeCount          int
	EpisodeTokens         int
	EpisodeContextLines   int
}{
	ActivityHours: 16, ActivityGridHours: 4, ActivityWordsHours: 0, ActivityTrimTo: 0.75,
	TailClosedChunks: 2, RecordGapMinutes: 15, TailMinutes: 60, TailChatTokens: 2_000,
	TailTokens: 6_000, TailOtherChatsMinutes: 60, NotesTokens: 250, InboxRows: 8,
	InboxHours: 16, InboxOwnHours: 1, InboxLineTokens: 50, EpisodeHours: 72,
	EpisodeCount: 4, EpisodeTokens: 1_200, EpisodeContextLines: 4,
}

// FormatClock mirrors `formatClock` in `context-engine/format.ts`.
func FormatClock(tsMS, nowMS int64) string {
	at := FormatSimTime(tsMS)
	if len(at) >= 15 && at[:14] == FormatSimTime(nowMS)[:14] {
		return at[15:]
	}
	return at
}

// FormatDayFrom mirrors `formatDayFrom` in `context-engine/format.ts`.
func FormatDayFrom(dateISO string, nowMS int64) string {
	t, err := time.Parse("2006-01-02", dateISO)
	if err != nil {
		return dateISO
	}
	nowDay := floorDiv64(nowMS, 86_400_000) * 86_400_000
	days := int(math.Round(float64(t.UTC().UnixMilli()-nowDay) / 86_400_000))
	switch {
	case days == 0:
		return "today"
	case days == 1:
		return "tomorrow"
	case days == -1:
		return "yesterday"
	case days > 0:
		return fmt.Sprintf("in %d days", days)
	default:
		return fmt.Sprintf("%d days ago", -days)
	}
}

// FormatSessionHeader mirrors `formatSessionHeader` in `context-engine/format.ts`.
func FormatSessionHeader(sessionKey string) string {
	parts := strings.Split(sessionKey, ":")
	if len(parts) >= 3 && parts[0] == "agent" {
		return strings.Join(parts[2:], ":")
	}
	return sessionKey
}

// FormatEnvelopeRecord mirrors `formatEnvelopeRecord` in `context-engine/format.ts`.
func FormatEnvelopeRecord(sessionKey, senderID, text string, tsMS int64) string {
	tm := FormatSimTime(tsMS)
	trimmed := strings.TrimSpace(text)
	header := FormatSessionHeader(sessionKey)
	if header == "tasks" {
		return fmt.Sprintf("\n\n[%s] %s", tm, trimmed)
	}
	parts := strings.Split(sessionKey, ":")
	owner := ""
	if len(parts) >= 2 {
		owner = parts[1]
	}
	speaker := "unknown"
	if senderID != "" {
		if senderID == owner {
			speaker = "(self)"
		} else {
			speaker = core.PersonLabel("", senderID)
		}
	}
	return fmt.Sprintf("\n\n[%s %s] %s", speaker, tm, trimmed)
}

// EstimateTokens estimates token count conservatively (~4 chars/token ASCII, ~1.5 chars/token CJK).
func EstimateTokens(text string) int {
	if text == "" {
		return 0
	}
	ascii := 0
	nonASCII := 0
	for _, r := range text {
		if r < 128 {
			ascii++
		} else {
			nonASCII++
		}
	}
	t := (ascii+3)/4 + (nonASCII*2+2)/3
	if t < 1 {
		return 1
	}
	return t
}

// TruncateText binary-searches rune-safe truncation including `\n[truncated]`.
func TruncateText(text string, budget int) string {
	if EstimateTokens(text) <= budget {
		return text
	}
	suffix := "\n[truncated]"
	if EstimateTokens(suffix) > budget {
		return ""
	}
	runes := []rune(text)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EstimateTokens(string(runes[:mid])+suffix) <= budget {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return strings.TrimRightFunc(string(runes[:lo]), unicode.IsSpace) + suffix
}

// ClipLine mirrors `clip` in `context-engine/context-engine.ts`.
func ClipLine(text string, tokens int) string {
	line := strings.Join(strings.Fields(text), " ")
	if EstimateTokens(line) <= tokens {
		return line
	}
	runes := []rune(line)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		if EstimateTokens(string(runes[:mid])+"…") <= tokens {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return strings.TrimRightFunc(string(runes[:lo]), unicode.IsSpace) + "…"
}

// LedgerCutoff mirrors `ledgerCutoff` in `context-engine/context-engine.ts`.
func LedgerCutoff(simTimeMS int64, hours, gridHours int) int64 {
	const hourMS = int64(3_600_000)
	step := int64(gridHours) * hourMS
	if step <= 0 {
		step = hourMS
	}
	v := simTimeMS - int64(hours)*hourMS
	if v >= 0 {
		return (v / step) * step
	}
	return ((v - step + 1) / step) * step
}

// RecordLine mirrors `RecordLine` in `context-engine/context-engine.ts`.
type RecordLine struct {
	SessionKey string
	Timestamp  int64
	Text       string
	Sender     string
	SenderName string
}

var rePlaceholder = regexp.MustCompile(`\{(\w+)\}`)

func fillTemplate(tpl string, values map[string]string) string {
	return rePlaceholder.ReplaceAllStringFunc(tpl, func(whole string) string {
		k := whole[1 : len(whole)-1]
		if v, ok := values[k]; ok {
			return v
		}
		return whole
	})
}

// RenderLedgerLines mirrors `ledgerRenderer` in `context-engine/context-engine.ts`.
func RenderLedgerLines(records []RecordLine, wordsFrom int64, format map[string]string) string {
	defaults := map[string]string{
		"records-day":        "# {date}",
		"records-chat":       "### {chat}",
		"record":             "[{who} {time}] {text}",
		"record-same-minute": "[{who}] {text}",
		"record-seen":        "[{time}] {text}",
		"record-you":         "you",
		"record-unknown":     "unknown",
	}
	for k, v := range format {
		defaults[k] = v
	}
	currentIdx := -1
	for i := len(records) - 1; i >= 0; i-- {
		if strings.HasSuffix(records[i].SessionKey, ":tasks") && strings.Contains(records[i].Text, "\n") {
			currentIdx = i
			break
		}
	}
	var order []string
	groups := make(map[string][]int)
	for i, rec := range records {
		if _, exists := groups[rec.SessionKey]; exists {
			for j, sk := range order {
				if sk == rec.SessionKey {
					order = append(order[:j], order[j+1:]...)
					break
				}
			}
		}
		order = append(order, rec.SessionKey)
		groups[rec.SessionKey] = append(groups[rec.SessionKey], i)
	}
	var lines []string
	for _, sk := range order {
		header := FormatSessionHeader(sk)
		lines = append(lines, fillTemplate(defaults["records-chat"], map[string]string{"chat": header}))
		day := ""
		lastDay := ""
		prev := int64(math.MinInt64 / 2)
		parts := strings.Split(sk, ":")
		owner := ""
		if len(parts) >= 2 {
			owner = parts[1]
		}
		for _, idx := range groups[sk] {
			rec := records[idx]
			at := FormatSimTime(rec.Timestamp)
			date, tm := at, ""
			if len(at) >= 16 {
				date, tm = at[:14], at[15:]
			}
			if date != day {
				lines = append(lines, fillTemplate(defaults["records-day"], map[string]string{"date": date}))
				day = date
			}
			if header == "tasks" {
				txt := rec.Text
				if rec.Timestamp < wordsFrom && idx != currentIdx {
					txt = strings.Split(txt, "\n")[0]
				}
				lines = append(lines, fillTemplate(defaults["record-seen"], map[string]string{"time": tm, "text": txt}))
			} else {
				who := defaults["record-unknown"]
				if rec.Sender != "" {
					switch {
					case rec.Sender == owner:
						who = defaults["record-you"]
					case core.IsGuest(rec.Sender):
						who = core.PersonLabel(rec.SenderName, rec.Sender)
					default:
						who = rec.Sender
					}
				}
				quiet := rec.Timestamp-prev >= int64(Dialogue.RecordGapMinutes)*60_000
				tpl := defaults["record-same-minute"]
				if quiet || date != lastDay {
					tpl = defaults["record"]
				}
				lines = append(lines, fillTemplate(tpl, map[string]string{"who": who, "time": tm, "text": rec.Text}))
			}
			lastDay = date
			prev = rec.Timestamp
		}
	}
	return strings.Join(lines, "\n")
}

// RenderLedgerRecords renders contiguous oldest-first ledger records within tokenBudget (`renderLedgerRecords`).
func RenderLedgerRecords(records []RecordLine, simTimeMS, cutoffMS int64, tokenBudget int, trimTo float64, keepFrom *int64, wordsFrom int64, format map[string]string) (text string, from *int64) {
	var inRange []RecordLine
	for _, r := range records {
		if trimmed := strings.TrimSpace(r.Text); trimmed != "" && r.Timestamp >= cutoffMS && r.Timestamp <= simTimeMS {
			r.Text = trimmed
			inRange = append(inRange, r)
		}
	}
	if len(inRange) == 0 {
		return "", nil
	}
	sort.SliceStable(inRange, func(i, j int) bool {
		if inRange[i].Timestamp != inRange[j].Timestamp {
			return inRange[i].Timestamp < inRange[j].Timestamp
		}
		return inRange[i].SessionKey < inRange[j].SessionKey
	})
	var fits []RecordLine
	for _, r := range inRange {
		if EstimateTokens(RenderLedgerLines([]RecordLine{r}, wordsFrom, format)) <= tokenBudget {
			fits = append(fits, r)
		}
	}
	if len(fits) == 0 {
		return "", nil
	}
	fitsFrom := func(start, budget int) bool {
		return EstimateTokens(RenderLedgerLines(fits[start:], wordsFrom, format)) <= budget
	}
	oldestWithin := func(budget int) int {
		lo, hi := 0, len(fits)
		for lo < hi {
			mid := (lo + hi) / 2
			if fitsFrom(mid, budget) {
				hi = mid
			} else {
				lo = mid + 1
			}
		}
		return lo
	}
	start := 0
	if !fitsFrom(0, tokenBudget) {
		kept := -1
		if keepFrom != nil {
			for i, r := range fits {
				if r.Timestamp >= *keepFrom {
					kept = i
					break
				}
			}
		}
		if kept > 0 && fitsFrom(kept, tokenBudget) {
			start = kept
		} else {
			start = oldestWithin(int(float64(tokenBudget) * trimTo))
		}
		if start >= len(fits) {
			start = oldestWithin(tokenBudget)
		}
	}
	shown := fits[start:]
	if len(shown) == 0 {
		return "", nil
	}
	f := shown[0].Timestamp
	return RenderLedgerLines(shown, wordsFrom, format), &f
}

// NewestWithin returns the longest contiguous suffix of `records` fitting within `tokenBudget`
// (`newestWithin` in kazusa-ref `context-engine/context-engine.ts:876-894`).
func NewestWithin(records []RecordLine, tokenBudget int, render func([]RecordLine) string) string {
	if len(records) == 0 || tokenBudget <= 0 || render == nil {
		return ""
	}
	lo, hi := 0, len(records)
	for lo < hi {
		mid := (lo + hi) / 2
		if EstimateTokens(render(records[mid:])) <= tokenBudget {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	if lo >= len(records) {
		return ""
	}
	return render(records[lo:])
}

// PackLedgerRecords packs newest-first formatted envelope records grouped by sessionKey within tokenBudget
// (`packLedgerRecords` in kazusa-ref `context-engine/context-engine.ts:636-690`).
func PackLedgerRecords(records []RecordLine, simTimeMS, cutoffMS int64, tokenBudget int) map[string][]string {
	out := make(map[string][]string)
	if len(records) == 0 || tokenBudget <= 0 {
		return out
	}
	var inRange []RecordLine
	for _, r := range records {
		if strings.TrimSpace(r.Text) != "" && r.Timestamp >= cutoffMS && r.Timestamp <= simTimeMS {
			inRange = append(inRange, r)
		}
	}
	sort.SliceStable(inRange, func(i, j int) bool {
		if inRange[i].Timestamp != inRange[j].Timestamp {
			return inRange[i].Timestamp < inRange[j].Timestamp
		}
		return inRange[i].SessionKey < inRange[j].SessionKey
	})
	remaining := tokenBudget
	for i := len(inRange) - 1; i >= 0; i-- {
		r := inRange[i]
		line := FormatEnvelopeRecord(r.SessionKey, r.Sender, r.Text, r.Timestamp)
		cost := EstimateTokens(line)
		if _, seen := out[r.SessionKey]; !seen {
			cost += EstimateTokens("\n\n### " + FormatSessionHeader(r.SessionKey))
		}
		if cost > remaining {
			continue
		}
		out[r.SessionKey] = append(out[r.SessionKey], line)
		remaining -= cost
	}
	return out
}

// NamesOf mirrors `namesOf` in `context-engine/decision-context.ts`.
func NamesOf(id, fullName, shortName string, aliases []string) []string {
	raw := []string{id}
	if fullName != "" {
		raw = append(raw, fullName)
	}
	raw = append(raw, aliases...)
	if shortName != "" {
		raw = append(raw, shortName)
	} else if fields := strings.Fields(fullName); len(fields) > 0 && utf8.RuneCountInString(fields[0]) >= 3 {
		raw = append(raw, fields[0])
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

func isLatinLike(s string) bool {
	for _, r := range s {
		if !unicode.Is(unicode.Latin, r) && !unicode.IsDigit(r) && !unicode.IsSpace(r) && r != '.' && r != '_' && r != '\'' && r != '-' {
			return false
		}
	}
	return true
}

func isWordChar(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-'
}

// NamesThem mirrors `namesThem` in `context-engine/decision-context.ts`.
func NamesThem(text string, names []string) bool {
	lower := strings.ToLower(text)
	lr := []rune(lower)
	for _, name := range names {
		wanted := strings.ToLower(name)
		if wanted == "" {
			continue
		}
		if !isLatinLike(wanted) {
			if strings.Contains(lower, wanted) {
				return true
			}
			continue
		}
		wr := []rune(wanted)
		for i := 0; i+len(wr) <= len(lr); i++ {
			match := true
			for j := range wr {
				if lr[i+j] != wr[j] {
					match = false
					break
				}
			}
			if !match {
				continue
			}
			beforeOK := i == 0 || !isWordChar(lr[i-1])
			afterOK := i+len(wr) == len(lr) || !isWordChar(lr[i+len(wr)])
			if beforeOK && afterOK {
				return true
			}
		}
	}
	return false
}

// AddressesThem mirrors `addressesThem` in `context-engine/decision-context.ts`.
func AddressesThem(text, chatKind string, memberCount int, names []string) bool {
	if chatKind == "direct" || memberCount <= 2 {
		return true
	}
	return NamesThem(text, names)
}

// SplitCharacterCard splits a World Wiki page into opening `identity` and `## ` sections `soul` (`decision-sources.ts`).
func SplitCharacterCard(card string) (identity, soul string) {
	idx := strings.Index(card, "\n## ")
	if strings.HasPrefix(card, "## ") {
		return "", strings.TrimSpace(card)
	}
	if idx < 0 {
		return strings.TrimSpace(card), ""
	}
	return strings.TrimSpace(card[:idx]), strings.TrimSpace(card[idx+1:])
}

// UnlimitedContextTokens sentinel represents JSON `"unlimited"` for `maxContextTokens`.
const UnlimitedContextTokens = -1

// DefaultContextSettings mirrors unified defaults in `context-engine/settings.ts:30-45`.
func DefaultContextSettings(maxConcurrent int) ContextSettings {
	if maxConcurrent <= 0 {
		maxConcurrent = 16
	}
	return ContextSettings{
		MaxContextTokens:    DefaultConfig().MaxContextTokens,
		OnYourMindTokens:    8_000,
		PeopleLimit:         20,
		PlacesLimit:         16,
		MaxConcurrentBrains: maxConcurrent,
		AnswerPlayersFirst:  true,
	}
}

// ContextSettings mirrors `ContextSettings` in `context-engine/settings.ts`.
type ContextSettings struct {
	MaxContextTokens    int  `json:"maxContextTokens"`
	OnYourMindTokens    int  `json:"onYourMindTokens"`
	PeopleLimit         int  `json:"peopleLimit"`
	PlacesLimit         int  `json:"placesLimit"`
	MaxConcurrentBrains int  `json:"maxConcurrentBrains"`
	AnswerPlayersFirst  bool `json:"answerPlayersFirst"`
}

func (c ContextSettings) MarshalJSON() ([]byte, error) {
	var maxTok any = c.MaxContextTokens
	if c.MaxContextTokens == UnlimitedContextTokens {
		maxTok = "unlimited"
	}
	return json.Marshal(map[string]any{
		"maxContextTokens":    maxTok,
		"onYourMindTokens":    c.OnYourMindTokens,
		"peopleLimit":         c.PeopleLimit,
		"placesLimit":         c.PlacesLimit,
		"maxConcurrentBrains": c.MaxConcurrentBrains,
		"answerPlayersFirst":  c.AnswerPlayersFirst,
	})
}

type ContextOverrides struct {
	MaxContextTokens    *int  `json:"maxContextTokens,omitempty"`
	OnYourMindTokens    *int  `json:"onYourMindTokens,omitempty"`
	PeopleLimit         *int  `json:"peopleLimit,omitempty"`
	PlacesLimit         *int  `json:"placesLimit,omitempty"`
	MaxConcurrentBrains *int  `json:"maxConcurrentBrains,omitempty"`
	AnswerPlayersFirst  *bool `json:"answerPlayersFirst,omitempty"`
}

func (o ContextOverrides) MarshalJSON() ([]byte, error) {
	m := map[string]any{}
	if o.MaxContextTokens != nil {
		if *o.MaxContextTokens == UnlimitedContextTokens {
			m["maxContextTokens"] = "unlimited"
		} else {
			m["maxContextTokens"] = *o.MaxContextTokens
		}
	}
	if o.OnYourMindTokens != nil {
		m["onYourMindTokens"] = *o.OnYourMindTokens
	}
	if o.PeopleLimit != nil {
		m["peopleLimit"] = *o.PeopleLimit
	}
	if o.PlacesLimit != nil {
		m["placesLimit"] = *o.PlacesLimit
	}
	if o.MaxConcurrentBrains != nil {
		m["maxConcurrentBrains"] = *o.MaxConcurrentBrains
	}
	if o.AnswerPlayersFirst != nil {
		m["answerPlayersFirst"] = *o.AnswerPlayersFirst
	}
	return json.Marshal(m)
}

func (o *ContextOverrides) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*o = ContextOverrides{}
	if v, ok := raw["maxContextTokens"]; ok {
		var s string
		if json.Unmarshal(v, &s) == nil {
			if s != "unlimited" {
				return fmt.Errorf("%w: maxContextTokens must be \"unlimited\" or an integer >= 16000", ErrInvalidContextOverrides)
			}
			u := UnlimitedContextTokens
			o.MaxContextTokens = &u
		} else {
			var n int
			if err := json.Unmarshal(v, &n); err != nil {
				return fmt.Errorf("%w: invalid maxContextTokens: %v", ErrInvalidContextOverrides, err)
			}
			o.MaxContextTokens = &n
		}
	}
	if v, ok := raw["onYourMindTokens"]; ok {
		var n int
		if err := json.Unmarshal(v, &n); err != nil {
			return fmt.Errorf("%w: invalid onYourMindTokens: %v", ErrInvalidContextOverrides, err)
		}
		o.OnYourMindTokens = &n
	}
	if v, ok := raw["peopleLimit"]; ok {
		var n int
		if err := json.Unmarshal(v, &n); err != nil {
			return fmt.Errorf("%w: invalid peopleLimit: %v", ErrInvalidContextOverrides, err)
		}
		o.PeopleLimit = &n
	}
	if v, ok := raw["placesLimit"]; ok {
		var n int
		if err := json.Unmarshal(v, &n); err != nil {
			return fmt.Errorf("%w: invalid placesLimit: %v", ErrInvalidContextOverrides, err)
		}
		o.PlacesLimit = &n
	}
	if v, ok := raw["maxConcurrentBrains"]; ok {
		var n int
		if err := json.Unmarshal(v, &n); err != nil {
			return fmt.Errorf("%w: invalid maxConcurrentBrains: %v", ErrInvalidContextOverrides, err)
		}
		o.MaxConcurrentBrains = &n
	}
	if v, ok := raw["answerPlayersFirst"]; ok {
		var b bool
		if err := json.Unmarshal(v, &b); err != nil {
			return fmt.Errorf("%w: invalid answerPlayersFirst: %v", ErrInvalidContextOverrides, err)
		}
		o.AnswerPlayersFirst = &b
	}
	return nil
}

func (o ContextOverrides) apply(base ContextSettings, isWorld bool) ContextSettings {
	out := base
	if o.MaxContextTokens != nil {
		out.MaxContextTokens = *o.MaxContextTokens
	}
	if o.OnYourMindTokens != nil {
		out.OnYourMindTokens = *o.OnYourMindTokens
	}
	if o.PeopleLimit != nil {
		out.PeopleLimit = *o.PeopleLimit
	}
	if o.PlacesLimit != nil {
		out.PlacesLimit = *o.PlacesLimit
	}
	if isWorld {
		if o.MaxConcurrentBrains != nil {
			out.MaxConcurrentBrains = *o.MaxConcurrentBrains
		}
		if o.AnswerPlayersFirst != nil {
			out.AnswerPlayersFirst = *o.AnswerPlayersFirst
		}
	}
	return out
}

// ValidateContextOverrides checks bounds matching ContextOverridesSchema (`context-engine/settings.ts`, `packages/client/src/index.ts:1685-1699`).
func ValidateContextOverrides(ov ContextOverrides) error {
	if ov.MaxContextTokens != nil && *ov.MaxContextTokens != UnlimitedContextTokens && *ov.MaxContextTokens < 16_000 {
		return fmt.Errorf("%w: maxContextTokens must be \"unlimited\" or >= 16000", ErrInvalidContextOverrides)
	}
	if ov.OnYourMindTokens != nil && (*ov.OnYourMindTokens < 0 || *ov.OnYourMindTokens > 32_000) {
		return fmt.Errorf("%w: onYourMindTokens must be between 0 and 32000", ErrInvalidContextOverrides)
	}
	if ov.PeopleLimit != nil && (*ov.PeopleLimit < 0 || *ov.PeopleLimit > 200) {
		return fmt.Errorf("%w: peopleLimit must be between 0 and 200", ErrInvalidContextOverrides)
	}
	if ov.PlacesLimit != nil && (*ov.PlacesLimit < 0 || *ov.PlacesLimit > 50) {
		return fmt.Errorf("%w: placesLimit must be between 0 and 50", ErrInvalidContextOverrides)
	}
	if ov.MaxConcurrentBrains != nil && (*ov.MaxConcurrentBrains < 1 || *ov.MaxConcurrentBrains > 200) {
		return fmt.Errorf("%w: maxConcurrentBrains must be between 1 and 200", ErrInvalidContextOverrides)
	}
	return nil
}

// SettingsStore persists world + per-agent sparse overrides in SQLite with write-through caching (`context-engine/settings.ts`).
type SettingsStore struct {
	mu    sync.Mutex
	store *store.Store
	cache map[string]ContextOverrides
}

func NewSettingsStore(st *store.Store) *SettingsStore {
	return &SettingsStore{store: st, cache: make(map[string]ContextOverrides)}
}

func (ss *SettingsStore) load(scope string) ContextOverrides {
	if cached, ok := ss.cache[scope]; ok {
		return cached
	}
	var ov ContextOverrides
	if ss.store != nil {
		if ss.store.GetAgentJSON(scope, "contextSettings", &ov) {
			if ValidateContextOverrides(ov) != nil {
				ov = ContextOverrides{}
			}
		}
	}
	if ss.cache == nil {
		ss.cache = make(map[string]ContextOverrides)
	}
	ss.cache[scope] = ov
	return ov
}

func (ss *SettingsStore) Resolve(base ContextSettings, agentID string) (inherited, effective ContextSettings, overrides ContextOverrides) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	worldOv := ss.load("world")
	worldEff := worldOv.apply(base, true)
	if agentID == "" {
		return base, worldEff, worldOv
	}
	agOv := ss.load("agent:" + agentID)
	agOv.MaxConcurrentBrains = nil
	agOv.AnswerPlayersFirst = nil
	return worldEff, agOv.apply(worldEff, false), agOv
}

func (ss *SettingsStore) Save(ov ContextOverrides, agentID string) (ContextOverrides, error) {
	if err := ValidateContextOverrides(ov); err != nil {
		return ContextOverrides{}, err
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	scope := "world"
	if agentID != "" {
		scope = "agent:" + agentID
		ov.MaxConcurrentBrains = nil
		ov.AnswerPlayersFirst = nil
	}
	if ss.store != nil {
		if err := ss.store.SetAgentJSON(scope, "contextSettings", ov); err != nil {
			return ContextOverrides{}, err
		}
	}
	if ss.cache == nil {
		ss.cache = make(map[string]ContextOverrides)
	}
	ss.cache[scope] = ov
	return ov, nil
}

// RegisterSettingsHTTP wires `GET /kazusa/context/settings` and `POST /kazusa/context/settings/save`.
func RegisterSettingsHTTP(mux *http.ServeMux, ss *SettingsStore, base ContextSettings, slots *perception.BrainSlots, hasAgent func(string) bool) {
	RegisterSettingsHTTPWithModels(mux, ss, base, slots, hasAgent, nil)
}

// RegisterSettingsHTTPWithModels resolves per-agent modelContextTokens when `modelWindow` is supplied.
func RegisterSettingsHTTPWithModels(mux *http.ServeMux, ss *SettingsStore, base ContextSettings, slots *perception.BrainSlots, hasAgent func(string) bool, modelWindow func(agentID string) int) {
	read := func(agentID string) map[string]any {
		inh, eff, ov := ss.Resolve(base, agentID)
		resp := map[string]any{
			"inherited": inh,
			"overrides": ov,
			"effective": eff,
		}
		if agentID != "" {
			resp["agentId"] = agentID
			if modelWindow != nil {
				if w := modelWindow(agentID); w > 0 {
					resp["modelContextTokens"] = w
				}
			}
		}
		return resp
	}
	mux.HandleFunc("GET /kazusa/context/settings", func(w http.ResponseWriter, r *http.Request) {
		agentID := r.URL.Query().Get("agentId")
		if agentID != "" && hasAgent != nil && !hasAgent(agentID) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown agent: " + agentID + "."})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, read(agentID))
	})
	mux.HandleFunc("POST /kazusa/context/settings/save", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AgentID   *string           `json:"agentId"`
			Overrides *ContextOverrides `json:"overrides"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 64_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if body.Overrides == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "overrides is required"})
			return
		}
		agentID := ""
		if body.AgentID != nil {
			if *body.AgentID == "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "agentId must be non-empty"})
				return
			}
			agentID = *body.AgentID
		}
		if agentID != "" && hasAgent != nil && !hasAgent(agentID) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "Unknown agent: " + agentID + "."})
			return
		}
		saved, err := ss.Save(*body.Overrides, agentID)
		if err != nil {
			status := http.StatusInternalServerError
			if errors.Is(err, ErrInvalidContextOverrides) {
				status = http.StatusBadRequest
			}
			httphelper.SendJSON(w, status, map[string]any{"error": err.Error()})
			return
		}
		if agentID == "" && slots != nil {
			slots.ChooseLimit(saved.MaxConcurrentBrains, base.MaxConcurrentBrains)
			slots.ChoosePlayersFirst(saved.AnswerPlayersFirst)
		}
		httphelper.SendJSON(w, http.StatusOK, read(agentID))
	})
}
