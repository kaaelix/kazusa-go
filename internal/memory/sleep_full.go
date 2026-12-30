package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
	"github.com/f1yingbanana/kazusa-go/internal/world"
	"github.com/google/uuid"
)

const (
	SleepShownChars    = 24_000
	SleepOfferChars    = 32_000
	SleepPeopleReview  = 12
	sleepHalfDayMS     = int64(12 * 3_600_000)
)

var (
	sleepMeWords    = map[string]bool{"me": true, "myself": true}
	sleepTodayWords = map[string]bool{"today": true, "the day": true, "day": true, "my day": true, "tonight": true}
	reSleepISODay   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// SleepReflection mirrors `REFLECT` in kazusa-ref `memory/sleep.ts`.
type SleepReflection struct {
	About         string         `json:"about"`
	View          string         `json:"view,omitempty"`
	Add           string         `json:"add,omitempty"`
	Replace       string         `json:"replace,omitempty"`
	HasWith       bool           `json:"hasWith,omitempty"`
	With          string         `json:"with,omitempty"`
	Summary       string         `json:"summary,omitempty"`
	Relation      string         `json:"relation,omitempty"`
	OpenThreads   []string       `json:"openThreads,omitempty"`
	TheyThinkOfMe string         `json:"theyThinkOfMe,omitempty"`
	Goals         []string       `json:"goals,omitempty"`
	Dream         string         `json:"dream,omitempty"`
	States        map[string]any `json:"states,omitempty"`
	New           bool           `json:"new,omitempty"`
}

// SleepRunRecord mirrors `SleepRun` in `memory/sleep.ts`.
type SleepRunRecord struct {
	ID         string             `json:"id"`
	At         int64              `json:"at"`
	Preimages  map[string]*string `json:"preimages"`
	Postimages map[string]string  `json:"postimages"`
	Review     bool               `json:"review,omitempty"`
}

// SleepStateRecord mirrors `SleepState` in `memory/sleep.ts`.
type SleepStateRecord struct {
	Runs []SleepRunRecord `json:"runs"`
}

// SleepEvent mirrors `SleepEvent` in `memory/sleep.ts`.
type SleepEvent struct {
	RunID    string   `json:"runId"`
	From     int64    `json:"from"`
	To       int64    `json:"to"`
	Pages    []string `json:"pages"`
	NewPages []string `json:"newPages"`
	Notes    int      `json:"notes"`
	Dream    string   `json:"dream,omitempty"`
}

// Subject mirrors `Subject` in `memory/sleep.ts`.
type Subject struct {
	ID      string
	Kind    string // "person" | "concept" | "day"
	Name    string
	Page    *markdown.Page
	Unknown bool
}

// Night tracks one character's active sleep consolidation pass.
type Night struct {
	ID        string
	Review    bool
	Waiting   bool
	Offered   bool
	DayKept   bool
	Dream     string
	At        int64
	Since     int64
	First     bool
	Day       string
	WakeDay   string
	Shown     map[string]bool
	Whole     map[string]bool
	Moved     bool
	Preimages map[string]*string
	Pages     map[string]bool
	NewPages  map[string]bool
	Rewritten map[string]bool
	Notes     int
}

// SleepStore abstracts persistent storage for `SleepStateRecord`.
type SleepStore interface {
	Lookup(agentID string) (SleepStateRecord, bool)
	Register(agentID string, state SleepStateRecord) error
}

// SleepDeps injects dependencies matching `SleepDeps` in `memory/sleep.ts`.
type SleepDeps struct {
	Index        *MemoryIndex
	Enabled      bool
	Categories   []string
	MinMinutes   int
	EveryMinutes int
	NotesPerPage int
	Now          func() int64
	WorkspaceOf  func(agentID string) string
	Store        SleepStore
	WentOver     func(agentID string) bool
	Touched      func(agentID string, since int64) []string
	Subject      func(agentID, about string) Subject
	Similar      func(agentID, about string) string
	Text         func(ref string, values map[string]any, agentID string) string
	Language     func() string
	StatesText   func(agentID string, people []string) string
	StatesApply  func(agentID string, people []string, answer any) (moved, left []string, err error)
	Record       func(agentID string, ev SleepEvent, text string) error
	Room         func(agentID string)
	Deliver      func(agentID, text string) error
	Warn         func(msg string)
}

// RestoreSleepFiles mirrors `restoreSleep` in `memory/sleep.ts`.
func RestoreSleepFiles(workspace string, preimages map[string]*string) error {
	for rel, content := range preimages {
		file := filepath.Join(workspace, filepath.FromSlash(rel))
		if content == nil {
			_ = os.Remove(file)
		} else {
			txt := *content
			if err := ApplyOperation(file, func(string, bool) string { return txt }); err != nil {
				return err
			}
		}
	}
	return nil
}

// SleepService mirrors `createSleep` in kazusa-ref `memory/sleep.ts`.
type SleepService struct {
	mu     sync.Mutex
	deps   SleepDeps
	nights map[string]*Night
	asked  map[string]map[string]bool
	owed   map[string]SleepRunRecord
}

func NewSleepService(deps SleepDeps) *SleepService {
	if deps.NotesPerPage <= 0 {
		deps.NotesPerPage = 30
	}
	if deps.Now == nil {
		deps.Now = func() int64 { return time.Now().UnixMilli() }
	}
	return &SleepService{
		deps:   deps,
		nights: map[string]*Night{},
		asked:  map[string]map[string]bool{},
		owed:   map[string]SleepRunRecord{},
	}
}

func sleepISODay(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02")
}

func (s *SleepService) say(ref string, values map[string]any, agentID string) string {
	if s.deps.Text != nil {
		return s.deps.Text(ref, values, agentID)
	}
	return ref
}

func (s *SleepService) fileOf(agentID, kind, id string) string {
	dir := PageDirectoryMap[WikiKind(kind)]
	if dir == "" {
		dir = "concepts"
	}
	return filepath.Join(s.deps.WorkspaceOf(agentID), "wiki", dir, id+".md")
}

func (s *SleepService) keepStart(agentID string, n *Night) {
	if !n.First {
		return
	}
	ws := s.deps.WorkspaceOf(agentID)
	if _, err := os.Stat(filepath.Join(ws, wikilayout.START)); err == nil {
		return
	}
	if _, err := os.Stat(filepath.Join(ws, "wiki", "days")); err == nil {
		return
	}
	_ = world.WriteStart(ws, nil)
}

func (s *SleepService) persist(agentID string, runs []SleepRunRecord) error {
	if s.deps.Store == nil {
		return nil
	}
	ids := map[string]bool{}
	for _, r := range runs {
		ids[r.ID] = true
	}
	cur, _ := s.deps.Store.Lookup(agentID)
	merged := append([]SleepRunRecord(nil), runs...)
	for _, r := range cur.Runs {
		if !ids[r.ID] {
			merged = append(merged, r)
		}
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].At > merged[j].At })
	if len(merged) > world.NightsKept {
		merged = merged[:world.NightsKept]
	}
	return s.deps.Store.Register(agentID, SleepStateRecord{Runs: merged})
}

func (s *SleepService) settle(agentID string) {
	s.mu.Lock()
	owed, ok := s.owed[agentID]
	s.mu.Unlock()
	if !ok {
		return
	}
	if err := s.persist(agentID, []SleepRunRecord{owed}); err != nil {
		if s.deps.Warn != nil {
			s.deps.Warn(fmt.Sprintf("Sleep %s: last night is still not kept: %v", agentID, err))
		}
		return
	}
	s.mu.Lock()
	if cur, exists := s.owed[agentID]; exists && cur.ID == owed.ID {
		delete(s.owed, agentID)
	}
	s.mu.Unlock()
}

func (s *SleepService) lastNight(agentID string) int64 {
	s.settle(agentID)
	best := clock.NEVER
	if s.deps.Store != nil {
		if st, ok := s.deps.Store.Lookup(agentID); ok && len(st.Runs) > 0 {
			best = st.Runs[0].At
		}
	}
	s.mu.Lock()
	if ow, ok := s.owed[agentID]; ok && ow.At > best {
		best = ow.At
	}
	s.mu.Unlock()
	return best
}

func (s *SleepService) lastSlept(agentID string) int64 {
	s.settle(agentID)
	best := clock.NEVER
	if s.deps.Store != nil {
		if st, ok := s.deps.Store.Lookup(agentID); ok {
			for _, r := range st.Runs {
				if !r.Review {
					best = r.At
					break
				}
			}
		}
	}
	s.mu.Lock()
	if ow, ok := s.owed[agentID]; ok && !ow.Review && ow.At > best {
		best = ow.At
	}
	s.mu.Unlock()
	return best
}

// Write executes a memory file write, capturing preimages when a night is active.
func (s *SleepService) Write(agentID, file string, op func(current string, exists bool) string, notedPage string, isNote bool) error {
	s.mu.Lock()
	held := s.nights[agentID]
	var night *Night
	if held != nil && !(held.Waiting && !held.Offered) {
		night = held
		night.Waiting = false
	}
	s.mu.Unlock()
	if night != nil {
		s.keepStart(agentID, night)
		rel := wikilayout.ToPosixRel(s.deps.WorkspaceOf(agentID), file)
		s.mu.Lock()
		if _, seen := night.Preimages[rel]; !seen {
			if raw, err := os.ReadFile(file); err == nil {
				cp := string(raw)
				night.Preimages[rel] = &cp
			} else {
				night.Preimages[rel] = nil
			}
		}
		if notedPage != "" {
			night.Pages[notedPage] = true
			if night.Preimages[rel] == nil {
				night.NewPages[notedPage] = true
			}
			if isNote {
				night.Notes++
			}
		}
		s.mu.Unlock()
	}
	return ApplyOperation(file, op)
}

func (s *SleepService) begin(agentID string, at, wakeAt int64, review bool) *Night {
	since := s.lastNight(agentID)
	hasStore := false
	if s.deps.Store != nil {
		_, hasStore = s.deps.Store.Lookup(agentID)
	}
	s.mu.Lock()
	_, hasOwed := s.owed[agentID]
	s.mu.Unlock()
	wentOver := s.deps.WentOver != nil && s.deps.WentOver(agentID)
	dayMS := at - sleepHalfDayMS
	if review {
		dayMS = at
	}
	return &Night{
		ID:        uuid.NewString(),
		Review:    review,
		At:        at,
		Since:     since,
		First:     !hasOwed && !hasStore && !wentOver,
		Day:       sleepISODay(dayMS),
		WakeDay:   sleepISODay(wakeAt),
		Shown:     map[string]bool{},
		Whole:     map[string]bool{},
		Preimages: map[string]*string{},
		Pages:     map[string]bool{},
		NewPages:  map[string]bool{},
		Rewritten: map[string]bool{},
	}
}

// Day returns the day a note written right now belongs to during an active night.
func (s *SleepService) Day(agentID string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.nights[agentID]; n != nil {
		return n.Day, true
	}
	return "", false
}

// RunStarted marks a hand-requested night as offered on the character's turn.
func (s *SleepService) RunStarted(agentID string) {
	s.mu.Lock()
	n := s.nights[agentID]
	if n != nil && n.Waiting {
		n.Offered = true
		s.mu.Unlock()
		if s.deps.Room != nil {
			s.deps.Room(agentID)
		}
		return
	}
	s.mu.Unlock()
}

// RunEnded closes the active night when the character's turn ends.
func (s *SleepService) RunEnded(agentID string) {
	s.mu.Lock()
	n := s.nights[agentID]
	if n == nil {
		s.mu.Unlock()
		return
	}
	if n.Waiting {
		if n.Offered {
			delete(s.nights, agentID)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.end(agentID)
}

func (s *SleepService) end(agentID string) {
	s.mu.Lock()
	n := s.nights[agentID]
	s.mu.Unlock()
	if n == nil {
		return
	}
	defer func() {
		s.mu.Lock()
		delete(s.nights, agentID)
		s.mu.Unlock()
	}()
	if len(n.Preimages) == 0 && !n.Moved {
		return
	}
	s.keepStart(agentID, n)
	memPath := filepath.Join(s.deps.WorkspaceOf(agentID), "MEMORY.md")
	if raw, err := os.ReadFile(memPath); err == nil {
		before := string(raw)
		if WithoutPlansBefore(before, n.WakeDay) != before {
			_ = s.Write(agentID, memPath, func(cur string, _ bool) string {
				return WithoutPlansBefore(cur, n.WakeDay)
			}, "", false)
		}
	}
	if s.deps.Index != nil {
		personal := s.deps.Index.Personal(agentID)
		for id := range n.Rewritten {
			if pg, ok := personal[id]; ok {
				_ = s.Write(agentID, s.fileOf(agentID, pg.Kind, id), func(cur string, _ bool) string {
					return WithNoteCap(cur, s.deps.NotesPerPage)
				}, "", false)
			}
		}
	}
	ws := s.deps.WorkspaceOf(agentID)
	post := map[string]string{}
	for rel := range n.Preimages {
		if raw, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel))); err == nil {
			post[rel] = string(raw)
		} else {
			post[rel] = ""
		}
	}
	run := SleepRunRecord{
		ID:         n.ID,
		At:         n.At,
		Preimages:  n.Preimages,
		Postimages: post,
		Review:     n.Review,
	}
	var batch []SleepRunRecord
	batch = append(batch, run)
	s.mu.Lock()
	if ow, ok := s.owed[agentID]; ok {
		batch = append(batch, ow)
	}
	s.mu.Unlock()
	if err := s.persist(agentID, batch); err != nil {
		s.mu.Lock()
		s.owed[agentID] = run
		s.mu.Unlock()
	} else {
		s.mu.Lock()
		delete(s.owed, agentID)
		s.mu.Unlock()
	}
	if s.deps.Record != nil {
		pages := make([]string, 0, len(n.Pages))
		newPages := make([]string, 0, len(n.NewPages))
		for p := range n.Pages {
			pages = append(pages, p)
		}
		for p := range n.NewPages {
			newPages = append(newPages, p)
		}
		text := s.say("kazusa-results#night-slept", nil, agentID)
		if n.Review {
			text = s.say("kazusa-results#looked-back", nil, agentID)
		} else if n.Dream != "" {
			text = s.say("kazusa-results#night-dreamt", map[string]any{"dream": n.Dream}, agentID)
		}
		_ = s.deps.Record(agentID, SleepEvent{
			RunID:    n.ID,
			From:     n.Since,
			To:       n.At,
			Pages:    pages,
			NewPages: newPages,
			Notes:    n.Notes,
			Dream:    n.Dream,
		}, text)
	}
}

func (s *SleepService) reviewStates(agentID string, people []string, answer any) string {
	if s.deps.StatesApply == nil {
		return ""
	}
	moved, left, err := s.deps.StatesApply(agentID, people, answer)
	if err != nil {
		if s.deps.Warn != nil {
			s.deps.Warn(fmt.Sprintf("Sleep %s: states: %v", agentID, err))
		}
		return ""
	}
	if len(moved) > 0 {
		s.mu.Lock()
		if n := s.nights[agentID]; n != nil {
			n.Moved = true
		}
		s.mu.Unlock()
	}
	var parts []string
	if len(moved) > 0 {
		parts = append(parts, " "+strings.TrimSpace(s.say("kazusa-results#reflect-states", map[string]any{"states": strings.Join(moved, ", ")}, agentID)))
	}
	if len(left) > 0 {
		parts = append(parts, " "+strings.TrimSpace(s.say("kazusa-results#reflect-states-left", map[string]any{"states": strings.Join(left, ", ")}, agentID)))
	}
	return strings.Join(parts, "")
}

// BuildOffer formats the bedtime / look-back prompt using `sleep-consolidation/SKILL.md` templates
// (`night`, `looking-back`, `played`, `pages`, `fading`, `states`) + `kazusa-deliveries#language-footer` (`memory/sleep.ts:436-501`).
func (s *SleepService) BuildOffer(agentID string, n *Night, played string) string {
	var touched []string
	if s.deps.Touched != nil {
		touched = s.deps.Touched(agentID, n.Since)
	}
	var people []string
	var pageBlocks []string
	var fadingBlocks []string
	chars := 0
	var personal map[string]markdown.Page
	if s.deps.Index != nil {
		personal = s.deps.Index.Personal(agentID)
	}
	noteCap := s.deps.NotesPerPage
	if noteCap <= 0 {
		noteCap = 12
	}
	for _, id := range touched {
		pg, ok := personal[id]
		if !ok || pg.Kind == "day" {
			continue
		}
		if pg.Kind == "person" && len(people) < SleepPeopleReview {
			people = append(people, id)
		}
		raw, err := os.ReadFile(s.fileOf(agentID, pg.Kind, id))
		if err != nil {
			continue
		}
		body := strings.TrimSpace(string(raw))
		if body == "" {
			continue
		}
		block := fmt.Sprintf("### %s (`%s`)\n%s", pg.Name, id, body)
		if chars+len(block) <= SleepShownChars {
			pageBlocks = append(pageBlocks, block)
			chars += len(block)
			n.Shown[id] = true
			n.Whole[id] = true
		} else if lead := strings.TrimSpace(pg.Lead); lead != "" && chars+len(lead)+64 <= SleepShownChars {
			short := fmt.Sprintf("### %s (`%s`)\n%s", pg.Name, id, lead)
			pageBlocks = append(pageBlocks, short)
			chars += len(short)
			n.Shown[id] = true
		}
	}
	// Collect fading notes (oldest notes beyond `NotesPerPage`, excluding `always known`)
	// on shown/touched pages so the character can fold them before `end()` trims them (`memory/sleep.ts`).
	// Note: `WithNote` prepends new notes, so `pg.Notes[0]` is newest and the tail is oldest.
	fadingOrder := make([]string, 0, len(touched))
	seenFade := map[string]bool{}
	for _, id := range touched {
		if !seenFade[id] {
			seenFade[id] = true
			fadingOrder = append(fadingOrder, id)
		}
	}
	for id := range personal {
		if !seenFade[id] {
			seenFade[id] = true
			fadingOrder = append(fadingOrder, id)
		}
	}
	for _, id := range fadingOrder {
		pg, ok := personal[id]
		if !ok || pg.Kind == "day" || len(pg.Notes) <= noteCap {
			continue
		}
		var ordinary []markdown.Note
		for _, nt := range pg.Notes {
			if strings.EqualFold(strings.TrimSpace(nt.Source), "always known") {
				continue
			}
			ordinary = append(ordinary, nt)
		}
		if len(ordinary) <= noteCap {
			continue
		}
		var dropping []string
		for _, nt := range ordinary[noteCap:] {
			dropping = append(dropping, fmt.Sprintf("- %s (%s): %s", nt.Date, nt.Source, nt.Text))
		}
		if len(dropping) > 0 {
			fadingBlocks = append(fadingBlocks, fmt.Sprintf("### %s (`%s`)\n%s", pg.Name, id, strings.Join(dropping, "\n")))
		}
	}
	tplOr := func(ref string, vals map[string]any, fallback string) string {
		got := strings.TrimSpace(s.say(ref, vals, agentID))
		if got == "" || got == ref {
			return fallback
		}
		return got
	}
	var sections []string
	if n.Review {
		sections = append(sections, tplOr("sleep-consolidation#looking-back", map[string]any{"day": n.Day},
			"Look back over what happened while you were away and keep what matters via `reflect` (or `remember`)."))
		if strings.TrimSpace(played) != "" {
			hdr := tplOr("sleep-consolidation#played", nil, "## While you were away")
			sections = append(sections, hdr+"\n\n"+strings.TrimSpace(played))
		}
	} else {
		sections = append(sections, tplOr("sleep-consolidation#night", map[string]any{"day": n.Day},
			fmt.Sprintf("Before you fall asleep for %s, go over your day. Use `reflect` to update your views on people or yourself (`about: \"me\"`), and finish with `reflect` (`about: \"today\"`, `view`, `summary`, optional `dream`).", n.Day)))
	}
	if len(pageBlocks) > 0 {
		hdr := tplOr("sleep-consolidation#pages", nil, "## Pages touched since last time")
		sections = append(sections, hdr+"\n\n"+strings.Join(pageBlocks, "\n\n"))
	}
	if len(fadingBlocks) > 0 {
		hdr := tplOr("sleep-consolidation#fading", nil, "## Notes about to fade")
		sections = append(sections, hdr+"\n\n"+strings.Join(fadingBlocks, "\n\n"))
	}
	if s.deps.StatesText != nil {
		if st := strings.TrimSpace(s.deps.StatesText(agentID, people)); st != "" {
			hdr := tplOr("sleep-consolidation#states", nil, "## States you can review tonight")
			sections = append(sections, hdr+"\n\n"+st)
		}
	}
	if s.deps.Language != nil {
		if lang := strings.TrimSpace(s.deps.Language()); lang != "" {
			if lf := tplOr("kazusa-deliveries#language-footer", map[string]any{"language": lang}, ""); lf != "" {
				sections = append(sections, lf)
			}
		}
	}
	// Budget safely by rune count without ever slicing mid-UTF-8 character.
	out := strings.Join(sections, "\n\n")
	if rs := []rune(out); len(rs) > SleepOfferChars {
		out = string(rs[:SleepOfferChars])
	}
	return out
}

// PrepareSleepTask mirrors `taskExtension.prepare` in kazusa-ref `memory/sleep.ts`.
func (s *SleepService) PrepareSleepTask(agentID string, atMS, endAtMS int64, taskType string, durationMin float64) (string, func()) {
	if !s.deps.Enabled {
		return "", nil
	}
	catMatch := false
	for _, c := range s.deps.Categories {
		if c == taskType {
			catMatch = true
			break
		}
	}
	if !catMatch || int(durationMin+0.5) < s.deps.MinMinutes {
		return "", nil
	}
	s.mu.Lock()
	going := s.nights[agentID]
	s.mu.Unlock()
	if going != nil && !going.Waiting {
		return "", nil
	}
	if atMS-s.lastSlept(agentID) < int64(s.deps.EveryMinutes)*60_000 {
		return "", nil
	}
	n := s.begin(agentID, atMS, endAtMS, false)
	aside := s.BuildOffer(agentID, n, "")
	return aside, func() {
		s.end(agentID)
		s.mu.Lock()
		s.nights[agentID] = n
		s.mu.Unlock()
		if s.deps.Room != nil {
			s.deps.Room(agentID)
		}
	}
}

// Reflect mirrors `reflect` in kazusa-ref `memory/sleep.ts`.
func (s *SleepService) Reflect(agentID string, input SleepReflection) (string, error) {
	s.mu.Lock()
	n := s.nights[agentID]
	s.mu.Unlock()
	if n == nil {
		return "", errors.New(s.say("kazusa-results#reflect-awake", nil, agentID))
	}
	n.Waiting = false
	if s.deps.Room != nil {
		s.deps.Room(agentID)
	}
	about := strings.ToLower(strings.TrimSpace(input.About))
	isISO := reSleepISODay.MatchString(about)
	if sleepTodayWords[about] || isISO {
		if n.DayKept {
			return s.say("kazusa-results#reflect-day", nil, agentID), nil
		}
		if strings.TrimSpace(input.View) == "" {
			return "", errors.New(s.say("kazusa-results#reflect-no-day", nil, agentID))
		}
		day := n.Day
		if isISO && about < n.Day {
			day = about
		}
		if err := s.Write(agentID, s.fileOf(agentID, "day", day), func(cur string, exists bool) string {
			if exists {
				return strings.TrimRight(cur, " \t\r\n") + "\n\n" + input.View + "\n"
			}
			sumB, _ := json.Marshal(input.Summary)
			var touched []string
			for p := range n.Pages {
				touched = append(touched, p)
			}
			tchB, _ := json.Marshal(touched)
			dream := ""
			if input.Dream != "" {
				dream = "\n## Dream\n\n" + input.Dream + "\n"
			}
			return fmt.Sprintf("---\nsummary: %s\ntouched: %s\n---\n\n# %s\n\n%s\n%s", string(sumB), string(tchB), day, input.View, dream)
		}, "", false); err != nil {
			return "", err
		}
		n.DayKept = true
		if input.Dream != "" {
			n.Dream = input.Dream
		}
		return s.say("kazusa-results#reflect-day", nil, agentID), nil
	}

	if sleepMeWords[about] {
		if input.View != "" || len(input.Goals) > 0 {
			memPath := filepath.Join(s.deps.WorkspaceOf(agentID), "MEMORY.md")
			_ = s.Write(agentID, memPath, func(cur string, _ bool) string {
				next := cur
				if input.View != "" {
					next = WithSection(next, "Lately", input.View)
				}
				if len(input.Goals) > 0 {
					bullets := make([]string, len(input.Goals))
					for i, g := range input.Goals {
						bullets[i] = "- " + g
					}
					next = WithSection(next, "Long-Term Goals", strings.Join(bullets, "\n"))
				}
				return next
			}, "", false)
		}
		statesNote := ""
		if len(input.States) > 0 {
			statesNote = s.reviewStates(agentID, nil, map[string]any{"own": input.States})
		}
		return s.say("kazusa-results#reflect-self", nil, agentID) + statesNote, nil
	}

	if s.deps.Subject == nil {
		return "", errors.New("no subject resolver configured")
	}
	subj := s.deps.Subject(agentID, input.About)
	if subj.Unknown && s.deps.Similar != nil {
		s.mu.Lock()
		if s.asked[agentID] == nil {
			s.asked[agentID] = map[string]bool{}
		}
		already := s.asked[agentID][subj.ID]
		s.mu.Unlock()
		if !(input.New && already) {
			if sim := s.deps.Similar(agentID, input.About); sim != "" {
				s.mu.Lock()
				s.asked[agentID][subj.ID] = true
				s.mu.Unlock()
				return s.say("kazusa-results#page-unknown", map[string]any{"name": input.About, "pages": sim}, agentID), nil
			}
		}
	}

	if input.Replace != "" && subj.Page != nil && strings.TrimSpace(subj.Page.Lead) != "" && !n.Shown[subj.ID] {
		n.Shown[subj.ID] = true
		return s.say("kazusa-results#reflect-unread", map[string]any{"name": subj.Name, "view": strings.TrimSpace(subj.Page.Lead)}, agentID), nil
	}

	missing := ""
	edits := input.Add != "" || input.Replace != ""
	if edits || input.Summary != "" || input.Relation != "" || len(input.OpenThreads) > 0 || input.TheyThinkOfMe != "" {
		_ = s.Write(agentID, s.fileOf(agentID, subj.Kind, subj.ID), func(cur string, exists bool) string {
			next := cur
			if !exists {
				next = NewPage(subj.Name, "my guess")
			}
			if input.Summary != "" {
				sb, _ := json.Marshal(input.Summary)
				next = WithField(next, "summary", string(sb))
			}
			if input.Relation != "" {
				rb, _ := json.Marshal(input.Relation)
				next = WithField(next, "relation", string(rb))
			}
			if edits {
				res := WithViewEdit(next, ViewEdit{
					Add:     input.Add,
					Replace: input.Replace,
					HasWith: input.HasWith,
					With:    input.With,
				})
				next = res.Raw
				missing = res.Missing
			}
			if input.TheyThinkOfMe != "" {
				next = WithSection(next, "What they think of me", input.TheyThinkOfMe)
			}
			if len(input.OpenThreads) > 0 {
				lines := make([]string, len(input.OpenThreads))
				for i, th := range input.OpenThreads {
					lines[i] = "- " + th
				}
				next = WithSection(next, "Open threads", strings.Join(lines, "\n"))
			}
			return next
		}, subj.ID, false)
		if edits && missing == "" && n.Whole[subj.ID] {
			n.Rewritten[subj.ID] = true
		}
	}

	statesNote := ""
	if len(input.States) > 0 && subj.Kind == "person" {
		persons := []string{subj.ID, "user:" + subj.ID}
		toward := map[string]map[string]any{}
		for _, p := range persons {
			toward[p] = input.States
		}
		statesNote = s.reviewStates(agentID, persons, map[string]any{"toward": toward})
	}

	switch missing {
	case "thread":
		return s.say("kazusa-results#reflect-replace-thread", map[string]any{"name": subj.Name}, agentID) + statesNote, nil
	case "note":
		return s.say("kazusa-results#reflect-replace-note", map[string]any{"name": subj.Name}, agentID) + statesNote, nil
	case "line":
		return s.say("kazusa-results#reflect-replace-missing", map[string]any{"name": subj.Name, "line": input.Replace}, agentID) + statesNote, nil
	case "with":
		return s.say("kazusa-results#reflect-replace-with", map[string]any{"name": subj.Name}, agentID) + statesNote, nil
	}
	if input.View != "" && !edits {
		return s.say("kazusa-results#reflect-view-kept", map[string]any{"name": subj.Name}, agentID) + statesNote, nil
	}
	return s.say("kazusa-results#reflect-kept", map[string]any{"name": subj.Name}, agentID) + statesNote, nil
}

// BeginManualNight starts a manual consolidation or look-back turn (`consolidate` / `lookBack`).
func (s *SleepService) BeginManualNight(agentID string, review bool) *Night {
	s.end(agentID)
	now := s.deps.Now()
	n := s.begin(agentID, now, now, review)
	n.Waiting = true
	s.mu.Lock()
	s.nights[agentID] = n
	s.mu.Unlock()
	return n
}

// Restore reverts one saved sleep run by id and removes it from history.
func (s *SleepService) Restore(agentID, runID string) (bool, error) {
	s.settle(agentID)
	if s.deps.Store == nil {
		return false, nil
	}
	st, ok := s.deps.Store.Lookup(agentID)
	if !ok {
		return false, nil
	}
	var found *SleepRunRecord
	var rest []SleepRunRecord
	for _, r := range st.Runs {
		if r.ID == runID {
			cp := r
			found = &cp
		} else {
			rest = append(rest, r)
		}
	}
	if found == nil {
		return false, nil
	}
	if err := RestoreSleepFiles(s.deps.WorkspaceOf(agentID), found.Preimages); err != nil {
		return false, err
	}
	return true, s.deps.Store.Register(agentID, SleepStateRecord{Runs: rest})
}

// Runs returns saved sleep runs newest-first.
func (s *SleepService) Runs(agentID string) []SleepRunRecord {
	s.settle(agentID)
	if s.deps.Store == nil {
		return nil
	}
	st, _ := s.deps.Store.Lookup(agentID)
	return st.Runs
}
