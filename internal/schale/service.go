package schale

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"time"
)

// ServiceDeps configures the pure-Go replacement for Kivotos `shared/schale/index.mjs` & `commands.mjs`.
type ServiceDeps struct {
	WorldDir string
	SimNowMS func() int64
	Speed    func() float64
	Onstage  func() map[string]bool
	DryRun   bool
}

// LoadWorldSettings reads `plugins.entries["schale-duty"].config` from `openclaw.json` when present.
func LoadWorldSettings(worldDir string) Settings {
	cfgPath := filepath.Join(worldDir, "openclaw.json")
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return DefaultSettings()
	}
	var doc struct {
		Plugins struct {
			Entries map[string]struct {
				Config *Settings `json:"config"`
			} `json:"entries"`
		} `json:"plugins"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return DefaultSettings()
	}
	entry, ok := doc.Plugins.Entries["schale-duty"]
	if !ok || entry.Config == nil {
		return DefaultSettings()
	}
	parsed, err := ParseSettings(entry.Config)
	if err != nil {
		return DefaultSettings()
	}
	return parsed
}

// FormatCommandOutput mirrors `registerDutyCommand` (`/schedule`) in Kivotos `shared/schale/commands.mjs`.
func FormatCommandOutput(worldDir string, simMS int64, speed float64) (string, bool) {
	st, ok := CurrentStatus(worldDir, simMS, speed)
	if !ok {
		return "", false
	}
	return st.Text, true
}

// RunServiceLoop mirrors `dutyService` in Kivotos `shared/schale/index.mjs`:
// waits `startupDelayMs`, then periodically runs `Announce` every `intervalMs` while clock is running.
func RunServiceLoop(ctx context.Context, deps ServiceDeps) error {
	if deps.WorldDir == "" {
		<-ctx.Done()
		return nil
	}
	opts := LoadWorldSettings(deps.WorldDir)
	runOnce := func() {
		if deps.Speed != nil && deps.Speed() <= 0 {
			return
		}
		simMS := time.Now().UnixMilli()
		if deps.SimNowMS != nil {
			simMS = deps.SimNowMS()
		}
		today := time.UnixMilli(simMS).UTC().Format("2006-01-02")
		var active map[string]bool
		if deps.Onstage != nil {
			active = deps.Onstage()
		}
		res, err := Announce(AnnounceOptions{
			WorldDir: deps.WorldDir,
			Today:    today,
			DryRun:   deps.DryRun,
			Config:   &opts,
			Active:   active,
		})
		if err != nil {
			log.Printf("[schale-duty] announce warning: %v", err)
			return
		}
		if res.Changed > 0 || res.Roster {
			log.Printf("[schale-duty] announced today=%s through=%s changed=%d roster=%v", res.Today, res.Through, res.Changed, res.Roster)
		}
	}

	delay := time.Duration(opts.StartupDelayMS) * time.Millisecond
	if delay > 0 {
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
	runOnce()

	interval := time.Duration(opts.IntervalMS) * time.Millisecond
	if interval < time.Second {
		interval = 5 * time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			runOnce()
		}
	}
}
