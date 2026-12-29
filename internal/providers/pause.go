package providers

// ProfileStats mirrors `ProfileStats` in kazusa-ref `providers/pause.ts`.
type ProfileStats struct {
	DisabledUntil  int64
	DisabledReason string
	CooldownUntil  int64
	CooldownReason string
	LastFailureAt  int64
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
		ids = []string{"inline-api-key:" + provider}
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
