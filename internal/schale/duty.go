package schale

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Shift mirrors SHIFTS / DEFAULT_SHIFTS in Kivotos `shared/schale/duty.mjs`.
type Shift struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Start int    `json:"start"` // hour 0..24
	End   int    `json:"end"`   // hour 0..24
}

var DefaultShifts = []Shift{
	{Key: "morning", Label: "Morning", Start: 6, End: 11},
	{Key: "afternoon", Label: "Afternoon", Start: 12, End: 17},
	{Key: "evening", Label: "Evening", Start: 18, End: 23},
}

type RosterEntry struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Weight float64 `json:"weight"`
}

type PlanDay struct {
	Date   string            `json:"date"`
	Shifts map[string]string `json:"shifts"`
}

type Plan struct {
	DaysAhead int       `json:"daysAhead"`
	Days      []PlanDay `json:"days"`
}

type DutyStatus struct {
	SimTime string `json:"simTime"`
	Speed   string `json:"speed"`
	Shift   string `json:"shift,omitempty"`
	OnDuty  string `json:"onDuty"`
	Name    string `json:"name"`
	Text    string `json:"text"`
}

func ReadRoster(worldDir string) ([]RosterEntry, map[string]string, error) {
	p := filepath.Join(worldDir, "shared", "schale", "roster.csv")
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) <= 1 {
		return nil, map[string]string{}, nil
	}
	var entries []RosterEntry
	names := make(map[string]string, len(lines)-1)
	for _, line := range lines[1:] {
		parts := strings.Split(strings.TrimSpace(line), ",")
		if len(parts) < 3 {
			continue
		}
		id := parts[0]
		weight, _ := strconv.ParseFloat(parts[len(parts)-1], 64)
		name := strings.Join(parts[1:len(parts)-1], ",")
		if weight <= 0 {
			weight = 0.001
		}
		entries = append(entries, RosterEntry{ID: id, Name: name, Weight: weight})
		names[id] = name
	}
	return entries, names, nil
}

func ReadPlan(worldDir string) (*Plan, bool) {
	p := filepath.Join(worldDir, "shared", "schale", "plan.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil, false
	}
	var plan Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, false
	}
	return &plan, true
}

func pickWeighted(seed string, roster []RosterEntry) string {
	if len(roster) == 0 {
		return ""
	}
	total := 0.0
	for _, r := range roster {
		total += r.Weight
	}
	sum := sha256.Sum256([]byte(seed))
	frac := float64(binary.BigEndian.Uint64(sum[:8])) / float64(^uint64(0))
	target := frac * total
	acc := 0.0
	for _, r := range roster {
		acc += r.Weight
		if target <= acc {
			return r.ID
		}
	}
	return roster[len(roster)-1].ID
}

// BuildPlan creates a deterministic weighted duty plan for `daysAhead+1` days.
func BuildPlan(roster []RosterEntry, simMS int64, daysAhead int) *Plan {
	if daysAhead <= 0 {
		daysAhead = 3
	}
	base := time.UnixMilli(simMS).UTC()
	days := make([]PlanDay, 0, daysAhead+1)
	for i := 0; i <= daysAhead; i++ {
		date := base.AddDate(0, 0, i).Format("2006-01-02")
		shifts := make(map[string]string, len(DefaultShifts))
		for _, sh := range DefaultShifts {
			shifts[sh.Key] = pickWeighted(date+"|"+sh.Key, roster)
		}
		days = append(days, PlanDay{Date: date, Shifts: shifts})
	}
	return &Plan{DaysAhead: daysAhead, Days: days}
}

func ShiftAt(hour int) (Shift, bool) {
	for _, sh := range DefaultShifts {
		if hour >= sh.Start && hour < sh.End {
			return sh, true
		}
	}
	return Shift{}, false
}

// CurrentStatus computes the live SCHALE Office duty status in simulation UTC time.
func CurrentStatus(worldDir string, simMS int64, speed float64) (DutyStatus, bool) {
	roster, names, err := ReadRoster(worldDir)
	if err != nil || len(roster) == 0 {
		return DutyStatus{}, false
	}
	plan, ok := ReadPlan(worldDir)
	if !ok {
		plan = BuildPlan(roster, simMS, 3)
	}
	at := time.UnixMilli(simMS).UTC()
	date := at.Format("2006-01-02")
	pace := "paused"
	if speed > 0 {
		pace = fmt.Sprintf("%.1fx", speed)
	}
	st := DutyStatus{
		SimTime: at.Format("Mon 2 Jan 2006, 15:04 UTC"),
		Speed:   pace,
		OnDuty:  "nobody",
		Name:    "nobody (between shifts)",
	}
	var lines []string
	lines = append(lines, fmt.Sprintf("**Simulation time:** %s (%s)", st.SimTime, pace))

	if sh, hasShift := ShiftAt(at.Hour()); hasShift {
		st.Shift = sh.Key
		for _, d := range plan.Days {
			if d.Date == date {
				if id := d.Shifts[sh.Key]; id != "" {
					st.OnDuty = id
					st.Name = names[id]
					if st.Name == "" {
						st.Name = id
					}
					break
				}
			}
		}
		lines = append(lines, fmt.Sprintf("**On duty now (%s, %d:00-%d:00):** %s", strings.ToLower(sh.Label), sh.Start, sh.End, st.Name))
	} else {
		lines = append(lines, "**On duty now:** nobody (between shifts)")
	}
	for _, d := range plan.Days {
		lines = append(lines, "", "**"+d.Date+"**")
		for _, sh := range DefaultShifts {
			nm := names[d.Shifts[sh.Key]]
			if nm == "" {
				nm = d.Shifts[sh.Key]
			}
			lines = append(lines, fmt.Sprintf("%s %d:00-%d:00: %s", sh.Label, sh.Start, sh.End, nm))
		}
	}
	st.Text = strings.Join(lines, "\n")
	return st, true
}
