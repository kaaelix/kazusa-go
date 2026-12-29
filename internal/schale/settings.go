package schale

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ShiftDef mirrors the HH:mm shift definition in Kivotos `shared/schale/settings.mjs`.
type ShiftDef struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Start string `json:"start"`
	End   string `json:"end"`
}

var DefaultShiftDefs = []ShiftDef{
	{Key: "morning", Label: "morning", Start: "06:00", End: "11:00"},
	{Key: "afternoon", Label: "afternoon", Start: "12:00", End: "17:00"},
	{Key: "evening", Label: "evening", Start: "18:00", End: "23:00"},
}

// Settings mirrors `settings()` in Kivotos `shared/schale/settings.mjs`.
type Settings struct {
	IntervalMS     int        `json:"intervalMs"`
	StartupDelayMS int        `json:"startupDelayMs"`
	DaysAhead      int        `json:"daysAhead"`
	Shifts         []ShiftDef `json:"shifts"`
	Chat           string     `json:"chat,omitempty"`
}

var (
	reShiftTime = regexp.MustCompile(`^(?:[01]\d|2[0-3]):[0-5]\d$|^24:00$`)
	reShiftKey  = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)
	reChatAddr  = regexp.MustCompile(`^chat:group:[a-z0-9][a-z0-9_-]*$`)
)

// ParseMinutes mirrors `minutes(value)` in `settings.mjs`.
func ParseMinutes(value string) (int, error) {
	if !reShiftTime.MatchString(value) {
		return 0, fmt.Errorf("Invalid shift time: %s; use HH:mm in simulation UTC.", value)
	}
	parts := strings.Split(value, ":")
	h, _ := strconv.Atoi(parts[0])
	m, _ := strconv.Atoi(parts[1])
	return h*60 + m, nil
}

// DefaultSettings returns validated defaults matching `settings({})`.
func DefaultSettings() Settings {
	shifts := append([]ShiftDef(nil), DefaultShiftDefs...)
	return Settings{
		IntervalMS:     300_000,
		StartupDelayMS: 10_000,
		DaysAhead:      3,
		Shifts:         shifts,
	}
}

// ParseSettings validates raw settings matching `settings(input)` in `settings.mjs`.
func ParseSettings(in *Settings) (Settings, error) {
	res := DefaultSettings()
	if in != nil {
		if in.IntervalMS != 0 {
			res.IntervalMS = in.IntervalMS
		}
		if in.StartupDelayMS != 0 {
			res.StartupDelayMS = in.StartupDelayMS
		}
		if in.DaysAhead != 0 {
			res.DaysAhead = in.DaysAhead
		}
		if len(in.Shifts) > 0 {
			res.Shifts = append([]ShiftDef(nil), in.Shifts...)
		}
		res.Chat = in.Chat
	}
	if res.Chat != "" && !reChatAddr.MatchString(res.Chat) {
		return Settings{}, fmt.Errorf("chat must be a group chat's address, like chat:group:abc123.")
	}
	if res.IntervalMS < 1000 || res.IntervalMS > 86_400_000 {
		return Settings{}, fmt.Errorf("intervalMs must be an integer between 1000 and 86400000.")
	}
	if res.StartupDelayMS < 0 || res.StartupDelayMS > 86_400_000 {
		return Settings{}, fmt.Errorf("startupDelayMs must be an integer between 0 and 86400000.")
	}
	if res.DaysAhead < 0 || res.DaysAhead > 30 {
		return Settings{}, fmt.Errorf("daysAhead must be an integer between 0 and 30.")
	}
	if len(res.Shifts) == 0 || len(res.Shifts) > 24 {
		return Settings{}, fmt.Errorf("Configure between 1 and 24 shifts.")
	}
	keys := make(map[string]bool, len(res.Shifts))
	prevEnd := 0
	for _, sh := range res.Shifts {
		if !reShiftKey.MatchString(sh.Key) || keys[sh.Key] {
			return Settings{}, fmt.Errorf("Shift keys must be unique lowercase identifiers.")
		}
		if strings.TrimSpace(sh.Label) == "" || strings.ContainsAny(sh.Label, "\r\n") || len(sh.Label) > 80 {
			return Settings{}, fmt.Errorf("Each shift needs a short, single-line label.")
		}
		start, err := ParseMinutes(sh.Start)
		if err != nil {
			return Settings{}, err
		}
		until, err := ParseMinutes(sh.End)
		if err != nil {
			return Settings{}, err
		}
		if start < prevEnd || start >= until {
			return Settings{}, fmt.Errorf("Shifts must be ordered, non-overlapping and end later on the same day.")
		}
		prevEnd = until
		keys[sh.Key] = true
	}
	return res, nil
}
