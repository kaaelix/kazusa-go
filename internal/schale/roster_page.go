package schale

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RosterPageRelPath mirrors `ROSTER_PAGE` in Kivotos `shared/schale/roster-page.mjs`.
const RosterPageRelPath = "shared/wiki/concepts/schale_roster.md"

func dayLabel(iso string) string {
	t, err := time.Parse("2006-01-02", iso)
	if err != nil {
		return iso
	}
	return t.UTC().Format("Mon, Jan 2")
}

// RenderRosterPage mirrors `rosterPage(...)` in Kivotos `shared/schale/roster-page.mjs`.
func RenderRosterPage(today string, dates []string, plan *FullPlan, shifts []ShiftDef, names map[string]string) string {
	nameOf := func(id string) string {
		if id == "" {
			return "nobody"
		}
		nm := names[id]
		if nm == "" {
			nm = id
		}
		return fmt.Sprintf("[[%s|%s]]", id, nm)
	}
	byDate := make(map[string]PlanDay, len(plan.Days))
	for _, d := range plan.Days {
		byDate[d.Date] = d
	}
	tomorrow := addDaysISO(today, 1)
	var days []string
	for _, date := range dates {
		day := byDate[date]
		when := dayLabel(date)
		if date == today {
			when = "Today, " + when
		} else if date == tomorrow {
			when = "Tomorrow, " + when
		}
		var parts []string
		for _, sh := range shifts {
			parts = append(parts, fmt.Sprintf("%s (%s–%s) %s", strings.ToLower(sh.Label), sh.Start, sh.End, nameOf(day.Shifts[sh.Key])))
		}
		days = append(days, fmt.Sprintf("%s: %s.", when, strings.Join(parts, "; ")))
	}
	lines := []string{
		"---",
		"name: SCHALE Duty Roster",
		"aliases:",
		"  - Arona's roster",
		"  - SCHALE roster",
		"  - duty roster",
		"summary: Who has each SCHALE Office shift today and the next days, as Arona keeps it.",
		"known:",
		"  everyone: knows",
		"---",
		"",
		"# SCHALE Duty Roster",
		"",
		"Arona's dated roster for [[schale_student_duty|Student SCHALE Duty]]. The student named for a shift is the one on duty then, and nobody else is.",
		"",
	}
	for _, d := range days {
		lines = append(lines, d, "")
	}
	return strings.Join(lines, "\n")
}

// WriteRosterPage atomically writes `shared/wiki/concepts/schale_roster.md` when content changed.
func WriteRosterPage(worldDir, page string, dryRun bool) (bool, error) {
	file := filepath.Join(worldDir, filepath.FromSlash(RosterPageRelPath))
	if before, err := os.ReadFile(file); err == nil && string(before) == page {
		return false, nil
	}
	if dryRun {
		return true, nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return false, err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", file, os.Getpid())
	if err := os.WriteFile(tmp, []byte(page), 0o644); err != nil {
		return false, err
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, nil
}
