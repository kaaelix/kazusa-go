package schale

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	hardCooldown = 15
	recoveryTau  = 15.0
	starvBeta    = 0.5
)

var (
	reStudentID   = regexp.MustCompile(`^[a-z0-9-]+$`)
	reISO         = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	rePlanHeading = regexp.MustCompile(`^## Plans recorded for (\d{4}-\d{2}-\d{2})$`)
	reWhitespace  = regexp.MustCompile(`\s+`)
)

// FullPlan mirrors the JSON written to `shared/schale/plan.json` by `schedule.mjs`.
type FullPlan struct {
	Seed             int        `json:"seed"`
	Start            string     `json:"start"`
	ShiftDefinitions []ShiftDef `json:"shiftDefinitions"`
	DaysAhead        int        `json:"daysAhead"`
	Days             []PlanDay  `json:"days"`
}

type AnnounceOptions struct {
	WorldDir string
	Today    string
	DryRun   bool
	Config   *Settings
	Active   map[string]bool // nil => everyone on roster
}

type AnnounceResult struct {
	Today   string `json:"today"`
	Through string `json:"through"`
	Shifts  int    `json:"shifts"`
	Changed int    `json:"changed"`
	Roster  bool   `json:"roster"`
	DryRun  bool   `json:"dryRun"`
}

func addDaysISO(iso string, n int) string {
	t, err := time.Parse("2006-01-02", iso)
	if err != nil {
		return iso
	}
	return t.UTC().AddDate(0, 0, n).Format("2006-01-02")
}

func validateISO(date string) error {
	if !reISO.MatchString(date) {
		return fmt.Errorf("Invalid simulation date: %s", date)
	}
	t, err := time.Parse("2006-01-02", date)
	if err != nil || t.UTC().Format("2006-01-02") != date {
		return fmt.Errorf("Invalid simulation date: %s", date)
	}
	return nil
}

// mulberry32 matches the exact seeded PRNG in Kivotos `shared/schale/schedule.mjs`.
func mulberry32(seed uint32) func() float64 {
	a := seed
	return func() float64 {
		a += 0x6d2b79f5
		t := a
		t = (t ^ (t >> 15)) * (t | 1)
		t ^= t + (t^(t>>7))*(t|61)
		return float64(t^(t>>14)) / 4294967296.0
	}
}

type drawState struct {
	step     int
	lastSeen map[string]int
}

func drawShift(roster []RosterEntry, state *drawState, rnd func() float64, assigned string) string {
	state.step++
	if assigned == "" && len(roster) == 0 {
		return ""
	}
	cd := hardCooldown
	if len(roster)-1 < cd {
		cd = len(roster) - 1
	}
	if cd < 0 {
		cd = 0
	}
	type cand struct {
		id  string
		eff float64
	}
	var cands []cand
	total := 0.0
	for _, r := range roster {
		last, seen := state.lastSeen[r.ID]
		dt := math.Inf(1)
		if seen {
			dt = float64(state.step - last)
		}
		if dt < float64(cd) {
			continue
		}
		recency := 1.0
		starv := 1.0
		if !math.IsInf(dt, 1) {
			recency = 1.0 - math.Exp(-(dt-float64(cd))/recoveryTau)
			excess := dt/(1.0/r.Weight) - 1.0
			if excess < 0 {
				excess = 0
			}
			starv = 1.0 + starvBeta*excess
		}
		eff := r.Weight * recency * starv
		cands = append(cands, cand{id: r.ID, eff: eff})
		total += eff
	}
	r := rnd() * total
	pick := ""
	if len(cands) > 0 {
		pick = cands[len(cands)-1].id
	}
	for _, c := range cands {
		r -= c.eff
		if r <= 0 {
			pick = c.id
			break
		}
	}
	if assigned != "" {
		pick = assigned
	}
	if pick != "" {
		state.lastSeen[pick] = state.step
	}
	return pick
}

// ExtendPlan mirrors `extendPlan(previous, roster, options, today, active)` in `schedule.mjs`.
func ExtendPlan(previous *FullPlan, roster []RosterEntry, opts Settings, today string, active map[string]bool) (*FullPlan, error) {
	if err := validateISO(today); err != nil {
		return nil, err
	}
	start := today
	if previous != nil && previous.Start != "" && previous.Start < today {
		if err := validateISO(previous.Start); err != nil {
			return nil, err
		}
		start = previous.Start
	}
	last := today
	if previous != nil {
		for _, d := range previous.Days {
			if d.Date > last {
				last = d.Date
			}
		}
	}
	until := addDaysISO(today, opts.DaysAhead)
	if last > until {
		until = last
	}
	seed := 1
	if previous != nil && previous.Seed != 0 {
		seed = previous.Seed
	}
	rnd := mulberry32(uint32(seed))
	state := &drawState{lastSeen: make(map[string]int)}
	old := make(map[string]PlanDay)
	if previous != nil {
		for _, d := range previous.Days {
			old[d.Date] = d
		}
	}
	available := roster
	if active != nil {
		available = make([]RosterEntry, 0, len(roster))
		for _, r := range roster {
			if active[r.ID] {
				available = append(available, r)
			}
		}
	}
	var days []PlanDay
	for date := start; date <= until; date = addDaysISO(date, 1) {
		past := date < today
		shifts := make(map[string]string, len(opts.Shifts))
		prevDay := old[date]
		for _, sh := range opts.Shifts {
			earlier := prevDay.Shifts[sh.Key]
			keep := ""
			if earlier != "" && (past || active == nil || active[earlier]) {
				keep = earlier
			}
			pool := available
			if past {
				pool = roster
			}
			shifts[sh.Key] = drawShift(pool, state, rnd, keep)
		}
		days = append(days, PlanDay{Date: date, Shifts: shifts})
	}
	return &FullPlan{
		Seed:             seed,
		Start:            start,
		ShiftDefinitions: append([]ShiftDef(nil), opts.Shifts...),
		DaysAhead:        opts.DaysAhead,
		Days:             days,
	}, nil
}

func splitMarkdownSections(text string) []string {
	lines := strings.Split(text, "\n")
	var sections []string
	var cur []string
	for _, ln := range lines {
		if strings.HasPrefix(ln, "## ") && len(cur) > 0 {
			sections = append(sections, strings.Join(cur, "\n")+"\n")
			cur = []string{ln}
		} else {
			cur = append(cur, ln)
		}
	}
	if len(cur) > 0 {
		sections = append(sections, strings.Join(cur, "\n"))
	}
	return sections
}

func splitBullets(section string) []string {
	lines := strings.Split(section, "\n")
	var parts []string
	var cur []string
	for _, ln := range lines {
		if strings.HasPrefix(ln, "- ") && len(cur) > 0 {
			parts = append(parts, strings.Join(cur, "\n")+"\n")
			cur = []string{ln}
		} else {
			cur = append(cur, ln)
		}
	}
	if len(cur) > 0 {
		parts = append(parts, strings.Join(cur, "\n"))
	}
	return parts
}

// UpsertShift mirrors `upsertShift(text, date, shift, chat)` in `schedule.mjs`.
func UpsertShift(text, date string, shift ShiftDef, chat string) string {
	heading := "## Plans recorded for " + date
	desk := "the SCHALE desk"
	if chat != "" {
		desk = "the SCHALE desk and in its chat, " + chat
	}
	entry := fmt.Sprintf("- [HARD_BLOCK] %s-%s world time: SCHALE Office %s shift (Arona's roster).\n  My turn at %s; [[schale_student_duty|Student SCHALE Duty]] has how it goes.",
		shift.Start, shift.End, shift.Label, desk)

	sections := splitMarkdownSections(text)
	at := -1
	for i, sec := range sections {
		first := strings.SplitN(sec, "\n", 2)[0]
		if strings.TrimSpace(first) == heading {
			at = i
			break
		}
	}
	if at < 0 {
		return strings.TrimRight(text, " \t\r\n") + "\n\n" + heading + "\n\n" + entry + "\n"
	}
	bullets := splitBullets(sections[at])
	var kept []string
	for _, b := range bullets {
		flat := strings.TrimSpace(reWhitespace.ReplaceAllString(b, " "))
		if strings.HasPrefix(flat, "- [HARD_BLOCK]") &&
			strings.Contains(flat, fmt.Sprintf("SCHALE Office %s shift", shift.Label)) &&
			strings.Contains(flat, "(Arona's roster)") {
			continue
		}
		kept = append(kept, b)
	}
	base := strings.TrimRight(strings.Join(kept, ""), " \t\r\n")
	sep := "\n"
	if base == heading {
		sep = "\n\n"
	}
	trail := ""
	if at+1 < len(sections) {
		trail = "\n"
	}
	sections[at] = base + sep + entry + "\n" + trail
	return strings.Join(sections, "")
}

// ClearAssignments mirrors `clearAssignments(text, dates)` in `schedule.mjs`.
func ClearAssignments(text string, dates []string) string {
	dateSet := make(map[string]bool, len(dates))
	for _, d := range dates {
		dateSet[d] = true
	}
	sections := splitMarkdownSections(text)
	for i, sec := range sections {
		first := strings.TrimSpace(strings.SplitN(sec, "\n", 2)[0])
		m := rePlanHeading.FindStringSubmatch(first)
		if len(m) != 2 || !dateSet[m[1]] {
			continue
		}
		bullets := splitBullets(sec)
		var kept []string
		for _, b := range bullets {
			flat := strings.TrimSpace(reWhitespace.ReplaceAllString(b, " "))
			if strings.HasPrefix(flat, "- [HARD_BLOCK]") &&
				strings.Contains(flat, "SCHALE Office ") &&
				strings.Contains(flat, " shift (Arona's roster)") {
				continue
			}
			kept = append(kept, b)
		}
		sections[i] = strings.Join(kept, "")
	}
	return strings.Join(sections, "")
}

// Announce mirrors `announce(...)` in Kivotos `shared/schale/schedule.mjs`:
// extends plan.json, updates rostered students' MEMORY.md idempotently, and writes schale_roster.md.
func Announce(opts AnnounceOptions) (AnnounceResult, error) {
	if err := validateISO(opts.Today); err != nil {
		return AnnounceResult{}, err
	}
	cfg, err := ParseSettings(opts.Config)
	if err != nil {
		return AnnounceResult{}, err
	}
	roster, names, err := ReadRoster(opts.WorldDir)
	if err != nil {
		return AnnounceResult{}, err
	}
	planPath := filepath.Join(opts.WorldDir, "shared", "schale", "plan.json")
	var prev *FullPlan
	var beforePlan string
	if raw, err := os.ReadFile(planPath); err == nil {
		beforePlan = string(raw)
		var fp FullPlan
		if json.Unmarshal(raw, &fp) == nil {
			prev = &fp
		}
	}
	planned, err := ExtendPlan(prev, roster, cfg, opts.Today, opts.Active)
	if err != nil {
		return AnnounceResult{}, err
	}
	targets := make([]string, 0, cfg.DaysAhead+1)
	for n := 0; n <= cfg.DaysAhead; n++ {
		targets = append(targets, addDaysISO(opts.Today, n))
	}
	byDate := make(map[string]PlanDay, len(planned.Days))
	for _, d := range planned.Days {
		byDate[d.Date] = d
	}
	type assignment struct {
		date  string
		shift ShiftDef
	}
	assignments := make(map[string][]assignment)
	for _, date := range targets {
		day := byDate[date]
		for _, sh := range cfg.Shifts {
			id := day.Shifts[sh.Key]
			if id == "" {
				continue
			}
			if !reStudentID.MatchString(id) {
				return AnnounceResult{}, fmt.Errorf("Invalid student id for %s %s: %s", date, sh.Key, id)
			}
			assignments[id] = append(assignments[id], assignment{date: date, shift: sh})
		}
	}

	wsRoot := filepath.Join(opts.WorldDir, "workspaces")
	changed := 0
	if entries, err := os.ReadDir(wsRoot); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			if !ent.IsDir() {
				continue
			}
			id := ent.Name()
			memPath := filepath.Join(wsRoot, id, "MEMORY.md")
			raw, err := os.ReadFile(memPath)
			if err != nil {
				continue
			}
			before := string(raw)
			after := ClearAssignments(before, targets)
			for _, asgn := range assignments[id] {
				after = UpsertShift(after, asgn.date, asgn.shift, cfg.Chat)
			}
			if after == before {
				continue
			}
			if !opts.DryRun {
				tmp := fmt.Sprintf("%s.%d.tmp", memPath, os.Getpid())
				if err := os.WriteFile(tmp, []byte(after), 0o600); err == nil {
					_ = os.Rename(tmp, memPath)
				}
			}
			changed++
		}
	}

	if serialized, err := json.MarshalIndent(planned, "", "  "); err == nil {
		out := string(serialized) + "\n"
		if !opts.DryRun && out != beforePlan {
			tmp := fmt.Sprintf("%s.%d.tmp", planPath, os.Getpid())
			if err := os.WriteFile(tmp, []byte(out), 0o600); err == nil {
				_ = os.Rename(tmp, planPath)
			}
		}
	}

	page := RenderRosterPage(opts.Today, targets, planned, cfg.Shifts, names)
	rosterUpdated, err := WriteRosterPage(opts.WorldDir, page, opts.DryRun)
	if err != nil {
		return AnnounceResult{}, err
	}
	return AnnounceResult{
		Today:   opts.Today,
		Through: targets[len(targets)-1],
		Shifts:  len(targets) * len(cfg.Shifts),
		Changed: changed,
		Roster:  rosterUpdated,
		DryRun:  opts.DryRun,
	}, nil
}
