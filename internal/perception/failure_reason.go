package perception

import (
	"regexp"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/providers"
)

type FailureReason string

const (
	ReasonAuth            FailureReason = "auth"
	ReasonAuthPermanent   FailureReason = "auth_permanent"
	ReasonFormat          FailureReason = "format"
	ReasonRateLimit       FailureReason = "rate_limit"
	ReasonOverloaded      FailureReason = "overloaded"
	ReasonBilling         FailureReason = "billing"
	ReasonServerError     FailureReason = "server_error"
	ReasonTimeout         FailureReason = "timeout"
	ReasonTLSCert         FailureReason = "tls_certificate"
	ReasonContextOverflow FailureReason = "context_overflow"
	ReasonModelNotFound   FailureReason = "model_not_found"
	ReasonSessionExpired  FailureReason = "session_expired"
	ReasonEmptyResponse   FailureReason = "empty_response"
	ReasonNoKey           FailureReason = "no_key"
	ReasonToolLoop        FailureReason = "tool_loop"
)

type FailureCause struct {
	Reason   FailureReason `json:"reason,omitempty"`
	Provider string        `json:"provider,omitempty"`
}

var (
	fixableReasons = map[FailureReason]bool{
		ReasonBilling:       true,
		ReasonAuth:          true,
		ReasonAuthPermanent: true,
	}
	vagueReasons = map[string]bool{
		"unclassified":     true,
		"unknown":          true,
		"no_error_details": true,
	}
	knownReasons = map[FailureReason]bool{
		ReasonAuth: true, ReasonAuthPermanent: true, ReasonFormat: true,
		ReasonRateLimit: true, ReasonOverloaded: true, ReasonBilling: true,
		ReasonServerError: true, ReasonTimeout: true, ReasonTLSCert: true,
		ReasonContextOverflow: true, ReasonModelNotFound: true, ReasonSessionExpired: true,
		ReasonEmptyResponse: true, ReasonNoKey: true, ReasonToolLoop: true,
	}

	reSetAside     = regexp.MustCompile(`Auth profile "([^"]+)" is temporarily unavailable for ([^/\s]+?)[/.]`)
	reAllSetAside  = regexp.MustCompile(`(?:Prepared auth profiles are temporarily unavailable|cannot bypass unavailable profiles)(?: for ([^/\s]+?)[/.])?`)
	reNoKey        = regexp.MustCompile(`No API key found for provider "([^"]+)"`)
	reUnknownModel = regexp.MustCompile(`Unknown model: ([^/\s]+)/`)
	reToolLoop     = regexp.MustCompile(`stopped this turn after \d+ consecutive identical tool failures`)
	reTooLong      = regexp.MustCompile(`(?i)context window exceeded|context length exceeded|maximum context length|prompt is too long`)
	reCooling      = []struct {
		re     *regexp.Regexp
		reason FailureReason
	}{
		{regexp.MustCompile(`^(\S+) rejected the request — looks like a billing issue`), ReasonBilling},
		{regexp.MustCompile(`^Couldn't sign in to (\S+)\. Your saved login`), ReasonAuth},
		{regexp.MustCompile(`^(\S+) isn't accepting your saved login`), ReasonAuthPermanent},
		{regexp.MustCompile(`^(\S+) is asking us to slow down`), ReasonRateLimit},
		{regexp.MustCompile(`^(\S+) is overloaded right now`), ReasonOverloaded},
		{regexp.MustCompile(`^(\S+) is having issues right now`), ReasonServerError},
		{regexp.MustCompile(`^(\S+) hasn't been responding`), ReasonTimeout},
		{regexp.MustCompile(`^(\S+) can't find the model you're using`), ReasonModelNotFound},
	}
)

func parseKnownReason(raw string) (FailureReason, bool) {
	if raw == "" || vagueReasons[raw] {
		return "", false
	}
	r := FailureReason(raw)
	if !knownReasons[r] {
		return "", false
	}
	return r, true
}

// SetAsideReason mirrors `setAsideReason` in kazusa-ref `perception/failure-reason.ts`.
func SetAsideReason(stats *providers.ProfileStats, now int64) (FailureReason, bool) {
	if stats == nil {
		return "", false
	}
	if stats.DisabledUntil > now {
		if r, ok := parseKnownReason(stats.DisabledReason); ok {
			return r, true
		}
	}
	if stats.CooldownUntil > now {
		return parseKnownReason(stats.CooldownReason)
	}
	return "", false
}

func providerOfProfile(id string) string {
	const inline = "inline-api-key:"
	if strings.HasPrefix(id, inline) {
		return strings.TrimPrefix(id, inline)
	}
	prov, _, _ := strings.Cut(id, ":")
	return prov
}

func findSetAside(provider string, profiles map[string]*providers.ProfileStats, now int64) (id string, reason FailureReason, ok bool) {
	for pid, stats := range profiles {
		if provider != "" && providerOfProfile(pid) != provider {
			continue
		}
		r, has := SetAsideReason(stats, now)
		if !has {
			continue
		}
		if fixableReasons[r] {
			return pid, r, true
		}
		if !ok {
			id, reason, ok = pid, r, true
		}
	}
	return id, reason, ok
}

// ClassifyFailureCauseWithProfiles is a full 1:1 port of `failureCause` in kazusa-ref `perception/failure-reason.ts`.
func ClassifyFailureCauseWithProfiles(
	errText string,
	observedProvider string,
	observedReason string,
	profiles map[string]*providers.ProfileStats,
	now int64,
) FailureCause {
	if m := reNoKey.FindStringSubmatch(errText); len(m) > 1 {
		return FailureCause{Reason: ReasonNoKey, Provider: m[1]}
	}
	if r, ok := parseKnownReason(observedReason); ok {
		return FailureCause{Reason: r, Provider: observedProvider}
	}
	if m := reSetAside.FindStringSubmatch(errText); len(m) > 2 {
		r, ok := SetAsideReason(profiles[m[1]], now)
		c := FailureCause{Provider: m[2]}
		if ok {
			c.Reason = r
		}
		return c
	}
	if m := reAllSetAside.FindStringSubmatch(errText); len(m) > 1 {
		prov := m[1]
		pid, r, ok := findSetAside(prov, profiles, now)
		if prov == "" && ok {
			prov = providerOfProfile(pid)
		}
		c := FailureCause{Provider: prov}
		if ok {
			c.Reason = r
		}
		return c
	}
	trimmed := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(errText), "⚠️"))
	for _, rule := range reCooling {
		if m := rule.re.FindStringSubmatch(trimmed); len(m) > 1 {
			return FailureCause{Reason: rule.reason, Provider: m[1]}
		}
	}
	if m := reUnknownModel.FindStringSubmatch(errText); len(m) > 1 {
		return FailureCause{Reason: ReasonModelNotFound, Provider: m[1]}
	}
	if reToolLoop.MatchString(errText) {
		return FailureCause{Reason: ReasonToolLoop, Provider: observedProvider}
	}
	if reTooLong.MatchString(errText) {
		return FailureCause{Reason: ReasonContextOverflow, Provider: observedProvider}
	}
	if observedProvider != "" {
		if _, r, ok := findSetAside(observedProvider, profiles, now); ok {
			return FailureCause{Reason: r, Provider: observedProvider}
		}
	}
	lower := strings.ToLower(errText)
	switch {
	case strings.Contains(lower, "429") || strings.Contains(lower, "rate limit"):
		return FailureCause{Reason: ReasonRateLimit, Provider: observedProvider}
	case strings.Contains(lower, "402") || strings.Contains(lower, "billing") || strings.Contains(lower, "insufficient_quota") || strings.Contains(lower, "credit balance"):
		return FailureCause{Reason: ReasonBilling, Provider: observedProvider}
	case strings.Contains(lower, "overloaded") || strings.Contains(lower, "529"):
		return FailureCause{Reason: ReasonOverloaded, Provider: observedProvider}
	case strings.Contains(lower, "auth_permanent") || strings.Contains(lower, "403"):
		return FailureCause{Reason: ReasonAuthPermanent, Provider: observedProvider}
	case strings.Contains(lower, "401") || strings.Contains(lower, "invalid api key") || strings.Contains(lower, "invalid_api_key"):
		return FailureCause{Reason: ReasonAuth, Provider: observedProvider}
	case strings.Contains(lower, "model_not_found") || strings.Contains(lower, "model not found") || strings.Contains(lower, "404"):
		return FailureCause{Reason: ReasonModelNotFound, Provider: observedProvider}
	case strings.Contains(lower, "500") || strings.Contains(lower, "502") || strings.Contains(lower, "503") || strings.Contains(lower, "504") || strings.Contains(lower, "server error"):
		return FailureCause{Reason: ReasonServerError, Provider: observedProvider}
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return FailureCause{Reason: ReasonTimeout, Provider: observedProvider}
	}
	return FailureCause{Provider: observedProvider}
}

func ClassifyFailureCause(errText, provider string) FailureCause {
	return ClassifyFailureCauseWithProfiles(errText, provider, "", nil, 0)
}
