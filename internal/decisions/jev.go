package decisions

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/models"
)

const (
	ModelOff        = "off"
	MaxBudgetMS     = 30_000
	FailuresToOpen  = 3
	CooldownMS      = 10_000
	MaxCooldownMS   = 60_000
)

type JevRoute struct {
	Provider string         `json:"provider"`
	Model    string         `json:"model"`
	Name     string         `json:"name"`
	URL      string         `json:"url"`
	Format   DecisionFormat `json:"format,omitempty"`
	Own      string         `json:"own,omitempty"`
}

func (r JevRoute) Ref() string { return r.Provider + "/" + r.Model }

// JevRoutes mirrors `JEV_ROUTES` in kazusa-ref `decisions/jev.ts`.
var JevRoutes = []JevRoute{
	{Provider: "openrouter", Model: "jev-latest", Name: "Jev", URL: "https://openrouter.ai/api/v1/systemone"},
	{Provider: "typesafe", Model: "jev-latest", Name: "Jev", URL: "https://api.typesafe.ai/v1/systemone"},
	{Provider: "openrp", Model: "typesafe/jev-1.14.0", Name: "Jev", URL: "https://openrp.ai/api/v1/systemone"},
}

func PickRoute(picked string, keyConfigured func(string) bool, wanted, providers []string, routes []JevRoute) JevRoute {
	if len(routes) == 0 {
		routes = JevRoutes
	}
	var chosen *JevRoute
	for i := range routes {
		if routes[i].Ref() == picked {
			chosen = &routes[i]
			break
		}
	}
	if chosen != nil && keyConfigured(chosen.Provider) {
		return *chosen
	}
	var usable []JevRoute
	var cands []models.Candidate
	byRef := make(map[string]JevRoute)
	for _, r := range routes {
		if keyConfigured(r.Provider) {
			usable = append(usable, r)
			cands = append(cands, models.Candidate{Ref: r.Ref(), ID: r.Model, Name: r.Name, Provider: r.Provider})
			byRef[r.Ref()] = r
		}
	}
	if c, ok := models.Preferred(cands, wanted, providers); ok {
		return byRef[c.Ref]
	}
	if len(usable) > 0 {
		return usable[0]
	}
	if chosen != nil {
		return *chosen
	}
	return JevRoutes[0]
}

var reTooLong = regexp.MustCompile(`(?i)context (size|length|window)|too (long|large)|max.{0,20}token`)

type Outcome struct {
	OK            bool
	Reason        string
	Why           string
	RetryAfterMS  int64
	HasRetryAfter bool
	Model         string
	RubricVersion string
	Answers       map[string]Answer
	Usage         *Usage
}

func classifyHTTPFailure(status int, body, retryAfter string) Outcome {
	badKey := status == 400 && strings.Contains(strings.ToLower(body), "api key not valid")
	if badKey || status == 401 || status == 402 || status == 403 {
		why := "auth"
		if status == 402 {
			why = "billing"
		}
		return Outcome{Reason: "authentication", Why: why}
	}
	if status == 400 || status == 413 || status == 422 {
		why := "format"
		if status == 413 || reTooLong.MatchString(body) {
			why = "context_overflow"
		}
		return Outcome{Reason: "unsupported-input", Why: why}
	}
	if status == 429 {
		var ra int64
		var hasRA bool
		if secs, err := strconv.ParseFloat(strings.TrimSpace(retryAfter), 64); err == nil && !math.IsNaN(secs) && !math.IsInf(secs, 0) && secs >= 0 {
			ms := secs * 1000
			if ms > MaxCooldownMS {
				ms = MaxCooldownMS
			}
			ra = int64(ms)
			hasRA = true
		}
		return Outcome{Reason: "rate-limited", Why: "rate_limit", RetryAfterMS: ra, HasRetryAfter: hasRA}
	}
	why := "server_error"
	if status == 404 {
		why = "model_not_found"
	}
	return Outcome{Reason: "transport", Why: why}
}

func takesObjects(r JevRoute) bool {
	for _, jr := range JevRoutes {
		if jr.Ref() == r.Ref() {
			return true
		}
	}
	return false
}

// RunFailure mirrors `RunFailure` in `decisions/failures.ts`.
type RunFailure struct {
	Error    string `json:"error"`
	At       int64  `json:"at"`
	Reason   string `json:"reason"`
	Provider string `json:"provider,omitempty"`
}

type failureListener struct {
	id uint64
	fn func(agentID string)
}

// FailureTracker mirrors `decisionFailures` in `decisions/failures.ts`.
type FailureTracker struct {
	mu       sync.Mutex
	failed   map[string]RunFailure
	nextID   uint64
	onChange []failureListener
}

func NewFailureTracker() *FailureTracker {
	return &FailureTracker{failed: make(map[string]RunFailure)}
}

func (ft *FailureTracker) OnChange(fn func(agentID string)) func() {
	if fn == nil {
		return func() {}
	}
	ft.mu.Lock()
	ft.nextID++
	id := ft.nextID
	ft.onChange = append(ft.onChange, failureListener{id: id, fn: fn})
	ft.mu.Unlock()
	return func() {
		ft.mu.Lock()
		for i, l := range ft.onChange {
			if l.id == id {
				ft.onChange = append(ft.onChange[:i], ft.onChange[i+1:]...)
				break
			}
		}
		ft.mu.Unlock()
	}
}

func (ft *FailureTracker) emit(agentID string) {
	ft.mu.Lock()
	cbs := make([]func(string), len(ft.onChange))
	for i, l := range ft.onChange {
		cbs[i] = l.fn
	}
	ft.mu.Unlock()
	for _, cb := range cbs {
		cb(agentID)
	}
}

func (ft *FailureTracker) Of(agentID string) (RunFailure, bool) {
	ft.mu.Lock()
	defer ft.mu.Unlock()
	f, ok := ft.failed[agentID]
	return f, ok
}

func (ft *FailureTracker) Note(agentID string, f *RunFailure) {
	ft.mu.Lock()
	changed := false
	if f == nil {
		if _, had := ft.failed[agentID]; had {
			delete(ft.failed, agentID)
			changed = true
		}
	} else {
		ft.failed[agentID] = *f
		changed = true
	}
	ft.mu.Unlock()
	if changed {
		ft.emit(agentID)
	}
}

func (ft *FailureTracker) Clear() {
	ft.mu.Lock()
	ids := make([]string, 0, len(ft.failed))
	for id := range ft.failed {
		ids = append(ids, id)
	}
	ft.failed = make(map[string]RunFailure)
	ft.mu.Unlock()
	for _, id := range ids {
		ft.emit(id)
	}
}

// CircuitBreaker mirrors `sharedHealth` / `trip` / `resetDecisionHealth` in `decisions/direct.ts`.
// Reset swaps the health generation so stale in-flight calls from a previously selected model
// cannot trip or reset the newly selected model's breaker (`past()` guard).
type healthGen struct {
	failures  int
	openUntil time.Time
}

type CircuitBreaker struct {
	mu  sync.Mutex
	gen *healthGen
}

func (cb *CircuitBreaker) currentLocked() *healthGen {
	if cb.gen == nil {
		cb.gen = &healthGen{}
	}
	return cb.gen
}

func (cb *CircuitBreaker) Snapshot() *healthGen {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.currentLocked()
}

func (cb *CircuitBreaker) IsCurrent(snap *healthGen) bool {
	if snap == nil {
		return true
	}
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return cb.currentLocked() == snap
}

func (cb *CircuitBreaker) AllowSnapshot(snap *healthGen, now time.Time) bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if snap != nil && cb.currentLocked() == snap {
		return !snap.openUntil.After(now)
	}
	return !cb.currentLocked().openUntil.After(now)
}

func (cb *CircuitBreaker) Allow(now time.Time) bool {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	return !cb.currentLocked().openUntil.After(now)
}

func (cb *CircuitBreaker) Success() {
	cb.mu.Lock()
	cb.currentLocked().failures = 0
	cb.mu.Unlock()
}

func (cb *CircuitBreaker) SuccessIf(snap *healthGen) {
	cb.mu.Lock()
	if cb.currentLocked() == snap {
		snap.failures = 0
	}
	cb.mu.Unlock()
}

func (cb *CircuitBreaker) Trip(now time.Time, retryAfterMS int64) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	cb.tripGenLocked(cb.currentLocked(), now, retryAfterMS, retryAfterMS > 0)
}

func (cb *CircuitBreaker) TripIf(snap *healthGen, now time.Time, retryAfterMS int64) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.currentLocked() != snap {
		return
	}
	cb.tripGenLocked(snap, now, retryAfterMS, retryAfterMS > 0)
}

func (cb *CircuitBreaker) TripIfRetryAfter(snap *healthGen, now time.Time, retryAfterMS int64, hasRetryAfter bool) {
	cb.mu.Lock()
	defer cb.mu.Unlock()
	if cb.currentLocked() != snap {
		return
	}
	cb.tripGenLocked(snap, now, retryAfterMS, hasRetryAfter)
}

func (cb *CircuitBreaker) tripGenLocked(g *healthGen, now time.Time, retryAfterMS int64, hasRetryAfter bool) {
	g.failures++
	if g.failures < FailuresToOpen && !hasRetryAfter {
		return
	}
	g.failures = 0
	wait := int64(CooldownMS)
	if retryAfterMS > wait {
		wait = retryAfterMS
	}
	if wait > MaxCooldownMS {
		wait = MaxCooldownMS
	}
	g.openUntil = now.Add(time.Duration(wait) * time.Millisecond)
}

func (cb *CircuitBreaker) Reset() {
	cb.mu.Lock()
	cb.gen = &healthGen{}
	cb.mu.Unlock()
}

// AnswersAll verifies every question is answered with matching type and valid bounds (`answersAll` in `direct.ts`).
func AnswersAll(batch Batch, answers map[string]Answer) bool {
	for id, q := range batch.Questions {
		a, ok := answers[id]
		if !ok {
			return false
		}
		if q.Type == "boolean" {
			if a.Type != "boolean" && a.Type != "noul" {
				return false
			}
			continue
		}
		if a.Type != q.Type {
			return false
		}
		if q.Type == "choice" {
			cm := criteriaMap(q.Criteria)
			if _, ok := cm[a.Choice]; !ok {
				return false
			}
		}
		if q.Type == "score" {
			cs := criteriaSlice(q.Criteria)
			if math.IsNaN(a.Score) || math.IsInf(a.Score, 0) || a.Score < 0 || a.Score > float64(len(cs)-1) {
				return false
			}
		}
	}
	return true
}

// CallOptions configures optional background evaluation semantics (`decisions/direct.ts:97,176`).
type CallOptions struct {
	// Optional: still honors an open circuit breaker, but never trips or resets it.
	Optional bool
	// RubricVersion is propagated into Outcome.RubricVersion provenance (`direct.ts:176`).
	RubricVersion string
}

func isBlockedExternalIP(ip net.IP) bool {
	return ip.IsPrivate() ||
		ip.IsLoopback() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified()
}

func safeExternalTransport(base http.RoundTripper) http.RoundTripper {
	var tr *http.Transport
	if t, ok := base.(*http.Transport); ok && t != nil {
		tr = t.Clone()
	} else if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		tr = dt.Clone()
	} else {
		tr = &http.Transport{}
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if ip := net.ParseIP(host); ip != nil {
			if isBlockedExternalIP(ip) {
				return nil, errors.New("blocked private or loopback IP")
			}
			return dialer.DialContext(ctx, network, addr)
		}
		addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(addrs) == 0 {
			if err == nil {
				err = errors.New("no resolved addresses")
			}
			return nil, err
		}
		for _, a := range addrs {
			if isBlockedExternalIP(a.IP) {
				return nil, errors.New("DNS resolved to blocked private or loopback IP")
			}
		}
		// Dial the resolved IP literal directly to prevent DNS rebinding between check and connect.
		return dialer.DialContext(ctx, network, net.JoinHostPort(addrs[0].IP.String(), port))
	}
	return tr
}

// Call executes one decision batch against a JevRoute with circuit breaking and normalization.
func Call(ctx context.Context, client *http.Client, route JevRoute, apiKey string, batch Batch, cb *CircuitBreaker) Outcome {
	return CallWithOptions(ctx, client, route, apiKey, batch, cb, CallOptions{})
}

// CallWithOptions executes one decision batch honoring CallOptions (e.g. `Optional: true`).
func CallWithOptions(ctx context.Context, client *http.Client, route JevRoute, apiKey string, batch Batch, cb *CircuitBreaker, opts CallOptions) Outcome {
	var snap *healthGen
	if cb != nil {
		snap = cb.Snapshot()
		if !cb.AllowSnapshot(snap, time.Now()) {
			return Outcome{Reason: "circuit-open"}
		}
	}
	if strings.TrimSpace(apiKey) == "" {
		return Outcome{Reason: "credentials-unavailable"}
	}
	// Cap total budget to MaxBudgetMS (30s) matching `decisions/direct.ts:24`.
	budgetDeadline := time.Now().Add(MaxBudgetMS * time.Millisecond)
	if dl, has := ctx.Deadline(); !has || dl.After(budgetDeadline) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, budgetDeadline)
		defer cancel()
	}
	// SSRF/transport guard (`decisions/jev.ts:254-270`): non-own routes require HTTPS (exact loopback allowed for local tests),
	// pin DNS resolution to reject private/loopback/link-local/metadata IPs (preventing DNS rebinding), and always forbid redirects.
	u, err := url.Parse(route.URL)
	if err != nil || u.Hostname() == "" {
		return Outcome{Reason: "unsupported-input", Why: "format"}
	}
	host := strings.ToLower(u.Hostname())
	isLoopbackHost := host == "127.0.0.1" || host == "localhost" || host == "::1"
	if route.Own == "" {
		if !strings.EqualFold(u.Scheme, "https") && !isLoopbackHost {
			return Outcome{Reason: "unsupported-input", Why: "non_https"}
		}
		if ip := net.ParseIP(host); ip != nil && !isLoopbackHost && isBlockedExternalIP(ip) {
			return Outcome{Reason: "unsupported-input", Why: "private_network"}
		}
	}
	var callClient http.Client
	if client != nil {
		callClient = *client
	}
	if route.Own == "" && !isLoopbackHost {
		callClient.Transport = safeExternalTransport(callClient.Transport)
	}
	if callClient.Timeout == 0 || callClient.Timeout > MaxBudgetMS*time.Millisecond {
		callClient.Timeout = MaxBudgetMS * time.Millisecond
	}
	callClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	bodyBytes, err := json.Marshal(RequestBody(route.Format, route.Model, batch, !takesObjects(route)))
	if err != nil {
		return Outcome{Reason: "unsupported-input", Why: "format"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, route.URL, bytes.NewReader(bodyBytes))
	if err != nil {
		return Outcome{Reason: "transport", Why: "unreachable"}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	if route.Format == FormatGoogle {
		req.Header.Set("x-goog-api-key", apiKey)
	} else {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	tripCB := func(retryAfterMS int64, hasRetryAfter bool) {
		if cb != nil && !opts.Optional {
			cb.TripIfRetryAfter(snap, time.Now(), retryAfterMS, hasRetryAfter)
		}
	}
	resp, err := callClient.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Outcome{Reason: "deadline", Why: "timeout"}
		}
		if errors.Is(ctx.Err(), context.Canceled) {
			return Outcome{Reason: "cancelled", Why: "cancelled"}
		}
		if strings.Contains(err.Error(), "blocked private or loopback IP") {
			return Outcome{Reason: "unsupported-input", Why: "private_network"}
		}
		tripCB(0, false)
		return Outcome{Reason: "transport", Why: "unreachable"}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || time.Now().After(budgetDeadline) {
			return Outcome{Reason: "deadline", Why: "timeout"}
		}
		out := classifyHTTPFailure(resp.StatusCode, string(raw), resp.Header.Get("Retry-After"))
		if out.Reason != "unsupported-input" && out.Reason != "credentials-unavailable" {
			tripCB(out.RetryAfterMS, out.HasRetryAfter)
		}
		return out
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		if ctx.Err() == nil && !time.Now().After(budgetDeadline) {
			tripCB(0, false)
		}
		return Outcome{Reason: "invalid-response", Why: "bad_answer"}
	}
	outModel, answers, usage, ok := ToSystemOne(route.Format, route.Model, parsed)
	if !ok {
		if ctx.Err() == nil && !time.Now().After(budgetDeadline) {
			tripCB(0, false)
		}
		return Outcome{Reason: "invalid-response", Why: "bad_answer", Usage: usage}
	}
	for id, a := range answers {
		q, qExists := batch.Questions[id]
		if a.Type == "noul" {
			a.Type = "boolean"
			a.ProbabilityTrue = a.Noul
			answers[id] = a
		} else if a.Type == "score" {
			if !qExists || q.Type != "score" {
				if ctx.Err() == nil && !time.Now().After(budgetDeadline) {
					tripCB(0, false)
				}
				return Outcome{Reason: "invalid-response", Why: "bad_answer", Usage: usage}
			}
			cs := criteriaSlice(q.Criteria)
			scores := make([]float64, len(cs))
			for i := range cs {
				if p, exists := a.Probabilities[strconv.Itoa(i)]; exists {
					scores[i] = p
				} else {
					scores[i] = math.NaN()
				}
			}
			a.Scores = scores
			answers[id] = a
		}
	}
	if !AnswersAll(batch, answers) {
		if ctx.Err() == nil && !time.Now().After(budgetDeadline) {
			tripCB(0, false)
		}
		return Outcome{Reason: "invalid-response", Why: "bad_answer", Usage: usage}
	}
	if cb != nil && !opts.Optional {
		cb.SuccessIf(snap)
	}
	return Outcome{OK: true, Model: outModel, RubricVersion: opts.RubricVersion, Answers: answers, Usage: usage}
}

// UsageBucket mirrors `DecisionUsageBucket` in `decisions/usage.ts`.
type UsageBucket struct {
	Date     string  `json:"date"`
	AgentID  string  `json:"agentId,omitempty"`
	Provider string  `json:"provider"`
	Model    string  `json:"model"`
	Calls    int     `json:"calls"`
	Input    int     `json:"input"`
	Output   int     `json:"output"`
	Cost     float64 `json:"cost"`
	Unpriced int     `json:"unpriced"`
}

// HTTPDeps configures `GET /kazusa/models/decision` and `POST /kazusa/models/decision/select`.
type HTTPDeps struct {
	Routes           func() []JevRoute
	SelectableRoutes func() []JevRoute
	KeyConfigured    func(provider string) bool
	GetPicked        func() string
	SetPicked        func(ref string) error
	Wanted           []string
	Providers        []string
	Breaker          *CircuitBreaker
	Failures         *FailureTracker
}

func RegisterHTTP(mux *http.ServeMux, deps HTTPDeps) {
	state := func() map[string]any {
		routes := JevRoutes
		if deps.Routes != nil {
			if r := deps.Routes(); len(r) > 0 {
				routes = r
			}
		}
		picked := ""
		if deps.GetPicked != nil {
			picked = deps.GetPicked()
		}
		keyFn := func(string) bool { return false }
		if deps.KeyConfigured != nil {
			keyFn = deps.KeyConfigured
		}
		opts := make([]map[string]any, 0, len(routes))
		seen := make(map[string]bool)
		for _, r := range routes {
			ref := r.Ref()
			if seen[ref] {
				continue
			}
			seen[ref] = true
			avail := keyFn(r.Provider)
			item := map[string]any{"ref": ref, "provider": r.Provider, "name": r.Name, "available": avail}
			if !avail {
				item["unavailableReason"] = "missing-auth"
			}
			opts = append(opts, item)
		}
		out := map[string]any{"options": opts}
		if picked != ModelOff {
			cur := PickRoute(picked, keyFn, deps.Wanted, deps.Providers, routes)
			out["current"] = cur.Ref()
		}
		return out
	}

	mux.HandleFunc("GET /kazusa/models/decision", func(w http.ResponseWriter, _ *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, state())
	})
	mux.HandleFunc("POST /kazusa/models/decision/select", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Ref string `json:"ref"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 32_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if strings.TrimSpace(body.Ref) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "ref is required"})
			return
		}
		if body.Ref == ModelOff {
			if deps.SetPicked != nil {
				if err := deps.SetPicked(body.Ref); err != nil {
					httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
					return
				}
			}
			if deps.Breaker != nil {
				deps.Breaker.Reset()
			}
			if deps.Failures != nil {
				deps.Failures.Clear()
			}
			httphelper.SendJSON(w, http.StatusOK, state())
			return
		}
		routes := JevRoutes
		if deps.SelectableRoutes != nil {
			if rr := deps.SelectableRoutes(); len(rr) > 0 {
				routes = rr
			}
		} else if deps.Routes != nil {
			if rr := deps.Routes(); len(rr) > 0 {
				routes = rr
			}
		}
		var found *JevRoute
		for i := range routes {
			if routes[i].Ref() == body.Ref {
				found = &routes[i]
				break
			}
		}
		if found == nil {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": body.Ref + " isn't a decision model."})
			return
		}
		if deps.KeyConfigured != nil && !deps.KeyConfigured(found.Provider) {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": found.Name + " through " + found.Provider + " needs its key first."})
			return
		}
		if deps.SetPicked != nil {
			if err := deps.SetPicked(body.Ref); err != nil {
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
		}
		if deps.Breaker != nil {
			deps.Breaker.Reset()
		}
		if deps.Failures != nil {
			deps.Failures.Clear()
		}
		httphelper.SendJSON(w, http.StatusOK, state())
	})
}
