package providers

import "sync"

const (
	billingDisableMS = int64(5 * 60_000)
	authCooldownMS   = int64(60_000)
)

// ProfileStats mirrors `ProfileStats` in kazusa-ref `providers/pause.ts`.
type ProfileStats struct {
	DisabledUntil  int64
	DisabledReason string
	CooldownUntil  int64
	CooldownReason string
	LastFailureAt  int64
	ErrorCount     int
	FailureCounts  map[string]int
}

// IsAuthCooldownBypassed mirrors OpenClaw `isAuthCooldownBypassedForProvider` cited in `providers/pause.ts:23-25`.
func IsAuthCooldownBypassed(provider string) bool {
	return provider == "openrouter" || provider == "kilocode"
}

// ProblemOf returns "credit", "key", or "" if the owner must intervene.
func ProblemOf(stats *ProfileStats, now int64) string {
	if stats == nil {
		return ""
	}
	if stats.DisabledUntil > now {
		if stats.DisabledReason == "billing" {
			return "credit"
		}
		if stats.DisabledReason == "auth_permanent" {
			return "key"
		}
	}
	if stats.CooldownUntil > now && (stats.CooldownReason == "auth" || stats.CooldownReason == "auth_permanent") {
		return "key"
	}
	return ""
}

// ProviderProblem returns the blocking problem when every profile for a provider is unusable.
func ProviderProblem(store map[string]*ProfileStats, profiles []string, provider string, now, since int64) string {
	ids := profiles
	if len(ids) == 0 {
		ids = []string{InlineKeyID(provider)}
	}
	fresh := ""
	for _, id := range ids {
		stats := store[id]
		prob := ProblemOf(stats, now)
		if prob == "" {
			return ""
		}
		if stats.LastFailureAt >= since && fresh == "" {
			fresh = prob
		}
	}
	return fresh
}

// PauseTracker tracks per-provider ProfileStats with `lastResumedAt` stale-failure guarding
// (`providers/pause.ts` + `resetOnResume`).
type PauseTracker struct {
	mu            sync.Mutex
	stats         map[string]*ProfileStats
	lastResumedAt int64
}

func NewPauseTracker() *PauseTracker {
	return &PauseTracker{
		stats: make(map[string]*ProfileStats),
	}
}

// RecordFailure records a credit or key failure for a provider profile and returns
// the blocking problem ("credit" | "key" | "") if the world should pause.
func (pt *PauseTracker) RecordFailure(provider, problem string, nowMS int64) string {
	if pt == nil || provider == "" || (problem != "credit" && problem != "key") {
		return ""
	}
	if IsAuthCooldownBypassed(provider) {
		return ""
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if nowMS < pt.lastResumedAt {
		// Stale failure from before the owner resumed the clock.
		return ""
	}
	id := InlineKeyID(provider)
	st := pt.stats[id]
	if st == nil {
		st = &ProfileStats{}
		pt.stats[id] = st
	}
	st.LastFailureAt = nowMS
	st.ErrorCount++
	if problem == "credit" {
		st.DisabledUntil = nowMS + billingDisableMS
		st.DisabledReason = "billing"
	} else {
		st.CooldownUntil = nowMS + authCooldownMS
		st.CooldownReason = "auth"
	}
	return ProviderProblem(pt.stats, []string{id}, provider, nowMS, pt.lastResumedAt)
}

// ClearProvider clears benched failure stats for a provider (e.g. after saving a new API key).
func (pt *PauseTracker) ClearProvider(provider string) {
	if pt == nil || provider == "" {
		return
	}
	pt.mu.Lock()
	delete(pt.stats, InlineKeyID(provider))
	pt.mu.Unlock()
}

// ResetOnResume clears all benched provider stats and advances `lastResumedAt`
// so pre-resume in-flight errors cannot immediately re-pause the world.
func (pt *PauseTracker) ResetOnResume(nowMS int64) {
	if pt == nil {
		return
	}
	pt.mu.Lock()
	pt.stats = make(map[string]*ProfileStats)
	if nowMS > pt.lastResumedAt {
		pt.lastResumedAt = nowMS
	}
	pt.mu.Unlock()
}

// Snapshot returns a copy of current per-profile failure stats for `ClassifyFailureCauseWithProfiles`.
func (pt *PauseTracker) Snapshot() map[string]*ProfileStats {
	if pt == nil {
		return nil
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if len(pt.stats) == 0 {
		return nil
	}
	out := make(map[string]*ProfileStats, len(pt.stats))
	for k, v := range pt.stats {
		if v == nil {
			continue
		}
		cp := *v
		out[k] = &cp
	}
	return out
}
