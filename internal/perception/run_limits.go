package perception

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	wrapUpModelCalls     = 2
	wrapUpTimeShare      = 0.8
	handOverContextShare = 0.8
	handOverContextToks  = 200_000
	handOverAsks         = 3
)

var (
	speechTools = map[string]bool{
		"send_message":  true,
		"speak":         true,
		"create_group":  true,
		"continue_work": true,
	}
	activityTools = map[string]bool{
		"start_task": true,
		"delay_task": true,
	}
	memoryTools = map[string]bool{
		"reflect":  true,
		"remember": true,
	}
	saveTools = map[string]bool{
		"write":       true,
		"edit":        true,
		"apply_patch": true,
	}
)

type RunLimits struct {
	MaxModelCalls      int
	MaxToolCalls       int
	MaxThinkingSeconds int
}

var sleepRoom = RunLimits{
	MaxModelCalls:      8,
	MaxToolCalls:       24,
	MaxThinkingSeconds: 240,
}

type BrainRun struct {
	AgentID    string
	RunID      string
	Limits     RunLimits
	ThoughtMS  int64
	Thinking   map[string]time.Time
	Models     map[string]bool
	Tools      map[string]bool
	FullBuilds int
	Slept      bool
	Aborted    bool
	AbortWhy   string
	MovedAt    int64
	Model      string
	cancel     context.CancelCauseFunc
	timer      *time.Timer
}

// RunLimiter is a full 1:1 Go port of `perception/run-limits.ts`.
type RunLimiter struct {
	mu      sync.Mutex
	runs    map[string]*BrainRun
	owners  map[string]string
	order   []string
	isSysFn func(agentID string) bool
	played  func(agentID string) bool
	cfg     Config
}

func NewRunLimiter(cfg Config, isSystemAgent, isPlayed func(string) bool) *RunLimiter {
	if isSystemAgent == nil {
		isSystemAgent = func(string) bool { return false }
	}
	if isPlayed == nil {
		isPlayed = func(string) bool { return false }
	}
	return &RunLimiter{
		runs:    make(map[string]*BrainRun),
		owners:  make(map[string]string),
		isSysFn: isSystemAgent,
		played:  isPlayed,
		cfg:     cfg,
	}
}

func (rl *RunLimiter) LimitsFor(agentID string) RunLimits {
	if rl.isSysFn(agentID) {
		return RunLimits{
			MaxModelCalls:      rl.cfg.SystemAgent.MaxModelCalls,
			MaxToolCalls:       rl.cfg.SystemAgent.MaxToolCalls,
			MaxThinkingSeconds: rl.cfg.SystemAgent.MaxThinkingSeconds,
		}
	}
	return RunLimits{
		MaxModelCalls:      rl.cfg.MaxModelCalls,
		MaxToolCalls:       rl.cfg.MaxToolCalls,
		MaxThinkingSeconds: rl.cfg.MaxThinkingSeconds,
	}
}

func runCallingID(runID string) string {
	id, _, _ := strings.Cut(runID, ":compaction:")
	return id
}

func (rl *RunLimiter) Begin(parent context.Context, agentID, runID string) (context.Context, func()) {
	return rl.BeginWithMode(parent, agentID, runID, rl.isSysFn(agentID))
}

// BeginWithMode starts tracking a brain run with explicit console vs character limits
// so a cast character wearing the console face (e.g. ARONA) gets normal character limits
// during in-world turns and console limits only in operator chats.
func (rl *RunLimiter) BeginWithMode(parent context.Context, agentID, runID string, isConsole bool) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	limits := RunLimits{
		MaxModelCalls:      rl.cfg.MaxModelCalls,
		MaxToolCalls:       rl.cfg.MaxToolCalls,
		MaxThinkingSeconds: rl.cfg.MaxThinkingSeconds,
	}
	if isConsole {
		limits = RunLimits{
			MaxModelCalls:      rl.cfg.SystemAgent.MaxModelCalls,
			MaxToolCalls:       rl.cfg.SystemAgent.MaxToolCalls,
			MaxThinkingSeconds: rl.cfg.SystemAgent.MaxThinkingSeconds,
		}
	}
	state := &BrainRun{
		AgentID:  agentID,
		RunID:    runID,
		Limits:   limits,
		Thinking: make(map[string]time.Time),
		Models:   make(map[string]bool),
		Tools:    make(map[string]bool),
		cancel:   cancel,
	}
	rl.mu.Lock()
	rl.runs[runID] = state
	rl.order = append(rl.order, runID)
	rl.owners["agent:"+agentID+":brain"] = runID
	if !isConsole && rl.played(agentID) {
		rl.expireLocked(state, "a person plays them")
	}
	rl.mu.Unlock()

	dispose := func() {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		if state.timer != nil {
			state.timer.Stop()
		}
		if rl.runs[runID] == state {
			delete(rl.runs, runID)
		}
		if rl.owners["agent:"+agentID+":brain"] == runID {
			delete(rl.owners, "agent:"+agentID+":brain")
		}
	}
	return ctx, dispose
}

// AbortReason reports whether RunLimiter stopped runID and why.
func (rl *RunLimiter) AbortReason(runID string) (string, bool) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	run := rl.runs[runCallingID(runID)]
	if run == nil || !run.Aborted {
		return "", false
	}
	return run.AbortWhy, true
}

func (rl *RunLimiter) thinkingMSLocked(run *BrainRun) int64 {
	ms := run.ThoughtMS
	for _, start := range run.Thinking {
		ms += time.Since(start).Milliseconds()
	}
	return ms
}

func (rl *RunLimiter) expireLocked(run *BrainRun, reason string) {
	if run.Aborted {
		return
	}
	run.Aborted = true
	run.AbortWhy = reason
	if run.timer != nil {
		run.timer.Stop()
	}
	run.cancel(fmt.Errorf("Brain run limit: %s", reason))
}

func (rl *RunLimiter) armExpiryLocked(run *BrainRun) {
	if run.timer != nil {
		run.timer.Stop()
		run.timer = nil
	}
	if len(run.Thinking) == 0 {
		return
	}
	rem := int64(run.Limits.MaxThinkingSeconds)*1000 - rl.thinkingMSLocked(run)
	if rem < 0 {
		rem = 0
	}
	why := itoa64(int64(run.Limits.MaxThinkingSeconds)) + "s of thinking"
	run.timer = time.AfterFunc(time.Duration(rem)*time.Millisecond, func() {
		rl.mu.Lock()
		defer rl.mu.Unlock()
		rl.expireLocked(run, why)
	})
}

func (rl *RunLimiter) RoomForSleep(agentID string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	id := rl.owners["agent:"+agentID+":brain"]
	run := rl.runs[id]
	if run == nil || run.Slept {
		return
	}
	run.Slept = true
	run.Limits.MaxModelCalls += sleepRoom.MaxModelCalls
	run.Limits.MaxToolCalls += sleepRoom.MaxToolCalls
	run.Limits.MaxThinkingSeconds += sleepRoom.MaxThinkingSeconds
	rl.armExpiryLocked(run)
}

func (rl *RunLimiter) StopAgent(agentID, reason string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	for _, run := range rl.runs {
		if run.AgentID == agentID {
			rl.expireLocked(run, reason)
		}
	}
}

func (rl *RunLimiter) NoteContextUse(runID string, tokens, room int) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	run := rl.runs[runID]
	if run == nil {
		return
	}
	full := float64(room) * handOverContextShare
	if float64(handOverContextToks) < full {
		full = float64(handOverContextToks)
	}
	if float64(tokens) >= full {
		run.FullBuilds++
	} else {
		run.FullBuilds = 0
	}
}

// BrainRunBegan records real wall time when the run actually began (`run-limits.ts:274`).
func (rl *RunLimiter) BrainRunBegan(runID string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if run := rl.runs[runCallingID(runID)]; run != nil {
		run.MovedAt = time.Now().UnixMilli()
	}
}

// CurrentBrainRun returns the active runId for an agent's brain session, if any.
func (rl *RunLimiter) CurrentBrainRun(agentID string) string {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	return rl.owners["agent:"+agentID+":brain"]
}

// BrainRunNow mirrors `brainRunNow` in kazusa-ref `perception/run-limits.ts:280-290`.
func (rl *RunLimiter) BrainRunNow(agentID, state string) BrainRunView {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	run := rl.runs[rl.owners["agent:"+agentID+":brain"]]
	if state == "waiting" {
		v := BrainRunView{Phase: "waiting"}
		if run != nil {
			v.Since = run.MovedAt
		}
		return v
	}
	if run != nil && len(run.Thinking) > 0 {
		var oldest int64
		for _, started := range run.Thinking {
			ms := started.UnixMilli()
			if oldest == 0 || ms < oldest {
				oldest = ms
			}
		}
		return BrainRunView{Phase: "thinking", Since: oldest, Model: run.Model}
	}
	v := BrainRunView{Phase: "working"}
	if run != nil {
		v.Since = run.MovedAt
	}
	return v
}

func (rl *RunLimiter) OnModelStart(runID, callID string) {
	rl.OnModelStartWithModel(runID, callID, "")
}

func (rl *RunLimiter) OnModelStartWithModel(runID, callID, model string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	run := rl.runs[runCallingID(runID)]
	if run == nil || run.Models[callID] {
		return
	}
	run.Models[callID] = true
	if model != "" {
		run.Model = model
	}
	if run.ThoughtMS >= int64(run.Limits.MaxThinkingSeconds)*1000 {
		rl.expireLocked(run, itoa64(int64(run.Limits.MaxThinkingSeconds))+"s of thinking")
		return
	}
	run.Thinking[callID] = time.Now()
	rl.armExpiryLocked(run)
	if len(run.Models) >= run.Limits.MaxModelCalls {
		rl.expireLocked(run, itoa64(int64(run.Limits.MaxModelCalls))+" model calls")
	}
}

func (rl *RunLimiter) OnModelEnd(runID, callID string, durationMS int64) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	run := rl.runs[runCallingID(runID)]
	if run == nil {
		return
	}
	if _, ok := run.Thinking[callID]; !ok {
		return
	}
	delete(run.Thinking, callID)
	run.ThoughtMS += durationMS
	run.MovedAt = time.Now().UnixMilli()
	rl.armExpiryLocked(run)
	if run.ThoughtMS >= int64(run.Limits.MaxThinkingSeconds)*1000 {
		rl.expireLocked(run, itoa64(int64(run.Limits.MaxThinkingSeconds))+"s of thinking")
	}
}

// CheckToolCall mirrors `before_tool_call` in kazusa-ref `perception/run-limits.ts`.
// Returns (allowed, blockReasonKey).
func (rl *RunLimiter) CheckToolCall(runID, toolName, callID string, isLeaveChat bool) (bool, string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	run := rl.runs[runID]
	if run == nil {
		return true, ""
	}
	if !run.Aborted && run.FullBuilds > 0 && run.FullBuilds <= handOverAsks &&
		!speechTools[toolName] && !saveTools[toolName] && !memoryTools[toolName] {
		return false, "context-full"
	}
	if run.Aborted {
		return false, "hard-limit"
	}
	key := callID
	if key != "" {
		key = itoa64(int64(len(run.Models))) + ":" + callID
		if run.Tools[key] {
			return true, ""
		}
	} else {
		key = "uncorrelated:" + itoa64(int64(len(run.Tools)))
	}
	if !speechTools[toolName] && !activityTools[toolName] && !isLeaveChat && !memoryTools[toolName] {
		if len(run.Tools) >= run.Limits.MaxToolCalls ||
			len(run.Models) >= run.Limits.MaxModelCalls-wrapUpModelCalls ||
			float64(rl.thinkingMSLocked(run)) >= float64(run.Limits.MaxThinkingSeconds)*1000*wrapUpTimeShare {
			return false, "out-of-time"
		}
	}
	run.Tools[key] = true
	return true, ""
}
