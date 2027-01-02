package taskman

import (
	"fmt"
	"math"
	"math/rand"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/google/uuid"
)

// AllCategories mirrors `TASK_CATEGORIES` in kazusa-ref `taskman/types.ts`.
var AllCategories = []TaskCategory{
	CatSleeping, CatTraveling, CatEating, CatStudying,
	CatWorking, CatSocializing, CatHavingFun, CatMisc,
}

// TaskLease mirrors `ActiveTask` in `taskman/types.ts` with ISO timestamps.
type TaskLease struct {
	ID          string       `json:"id"`
	Type        TaskCategory `json:"type"`
	Description string       `json:"description"`
	StartedAt   string       `json:"startedAt"`
	EndAt       string       `json:"endAt"`
	Duration    float64      `json:"duration"`
}

func (l TaskLease) StartedAtMS() int64 {
	t, _ := time.Parse(time.RFC3339Nano, l.StartedAt)
	return t.UnixMilli()
}

func (l TaskLease) EndAtMS() int64 {
	t, _ := time.Parse(time.RFC3339Nano, l.EndAt)
	return t.UnixMilli()
}

type TaskTransition struct {
	Kind    string // "started" | "delayed"
	AgentID string
	AtMS    int64
	Task    TaskLease
	Params  map[string]any
}

type TaskCommitReport struct {
	Note    string
	Payload map[string]any
	EndAtMS int64 // optional override (e.g. location trip arrival time)
}

type PreparedTaskCommit struct {
	Report TaskCommitReport
	Commit func(task TaskLease) (*TaskCommitReport, error)
}

type StartTaskParams struct {
	Type        TaskCategory
	Description string
	Duration    float64
	Summary     string
	Monologue   string
	Extra       map[string]any
}

type DelayTaskParams struct {
	MinutesLeft float64
	HasEstimate bool
	Reason      string
	Monologue   string
	Extra       map[string]any
}

type StartTaskResult struct {
	Success bool
	Task    *TaskLease
	Message string
	Payload map[string]any
	SimTime int64
}

type DelayTaskResult struct {
	Success bool
	Task    *TaskLease
	Message string
	Payload map[string]any
	SimTime int64
}

type ToolExecContext struct {
	AgentID     string
	Lookup      func(agentID string) *TaskLease
	Save        func(agentID string, lease TaskLease) error
	SimTime     func() int64
	MinDuration float64
	Text        func(section string, values map[string]any) string
	Prepare     func(tr TaskTransition) ([]PreparedTaskCommit, error)
	Company     func(fromMS, toMS int64) string
	Notes       func(taskID string) []TurnNote
	AppendEntry func(message string, timestampMS int64, kind string, payload map[string]any) error
}

func defaultTaskText(section string, v map[string]any) string {
	switch section {
	case "task-started":
		return fmt.Sprintf("Started %s: %s (%v min at %v).", v["type"], v["description"], v["minutes"], v["now"])
	case "task-until":
		return fmt.Sprintf("Planned end: %v.", v["until"])
	case "task-finished-summary":
		return fmt.Sprintf("Finished %s (%s).", v["type"], v["summary"])
	case "task-finished":
		return fmt.Sprintf("Finished %s.", v["type"])
	case "task-no-estimate":
		return "Provide minutesLeft to extend the current task."
	case "task-delayed-reason":
		return fmt.Sprintf("Extended by %v min until %v (now %v): %s", v["minutes"], v["until"], v["now"], v["reason"])
	case "task-delayed":
		return fmt.Sprintf("Extended by %v min until %v (now %v).", v["minutes"], v["until"], v["now"])
	case "ledger-finished":
		return fmt.Sprintf("Finished %s.", v["type"])
	case "ledger-with":
		return fmt.Sprintf("With %s.", v["people"])
	case "ledger-started":
		return fmt.Sprintf("Started %s.", v["type"])
	case "ledger-went":
		return fmt.Sprint(v["summary"])
	case "ledger-now":
		return fmt.Sprint(v["description"])
	default:
		return section
	}
}

func formatClock(ms, nowMS int64) string {
	t := time.UnixMilli(ms).UTC()
	now := time.UnixMilli(nowMS).UTC()
	if t.Format("2006-01-02") == now.Format("2006-01-02") {
		return t.Format("15:04")
	}
	return t.Format("Mon 2006-01-02 15:04")
}

func commitExtensions(ctx ToolExecContext, tr *TaskTransition) (notes string, payload map[string]any, refusal string) {
	payload = make(map[string]any)
	if ctx.Prepare == nil {
		return "", payload, ""
	}
	prepared, err := ctx.Prepare(*tr)
	if err != nil {
		return "", nil, err.Error()
	}
	for _, p := range prepared {
		if p.Report.EndAtMS > 0 {
			tr.Task.EndAt = time.UnixMilli(p.Report.EndAtMS).UTC().Format(time.RFC3339Nano)
			tr.Task.Duration = math.Max(1, float64(p.Report.EndAtMS-tr.Task.StartedAtMS())/60_000)
		}
	}
	var noteParts []string
	for _, p := range prepared {
		rep := p.Report
		if p.Commit != nil {
			if r2, err := p.Commit(tr.Task); err != nil {
				return "", nil, err.Error()
			} else if r2 != nil {
				rep = *r2
				if rep.EndAtMS > 0 {
					tr.Task.EndAt = time.UnixMilli(rep.EndAtMS).UTC().Format(time.RFC3339Nano)
					tr.Task.Duration = math.Max(1, float64(rep.EndAtMS-tr.Task.StartedAtMS())/60_000)
				}
			}
		}
		if n := strings.TrimSpace(rep.Note); n != "" {
			noteParts = append(noteParts, " "+n)
		}
		for k, v := range rep.Payload {
			payload[k] = v
		}
	}
	return strings.Join(noteParts, ""), payload, ""
}

// ExecuteStartTask mirrors `executeStartTask` in kazusa-ref `taskman/taskman.ts`.
func ExecuteStartTask(params StartTaskParams, ctx ToolExecContext) StartTaskResult {
	minDur := ctx.MinDuration
	if minDur <= 0 {
		minDur = 10
	}
	dur := params.Duration
	if math.IsNaN(dur) || math.IsInf(dur, 0) || dur == 0 {
		dur = minDur
	}
	if params.Type == CatTraveling {
		dur = math.Max(1, math.Round(dur))
	} else {
		dur = math.Max(minDur, math.Round(dur))
	}
	if dur > 525_600 {
		dur = 525_600
	}
	ts := ctx.SimTime()
	started := time.UnixMilli(ts).UTC()
	end := started.Add(time.Duration(dur) * time.Minute)
	lease := TaskLease{
		ID:          uuid.NewString(),
		Type:        params.Type,
		Description: params.Description,
		StartedAt:   started.Format(time.RFC3339Nano),
		EndAt:       end.Format(time.RFC3339Nano),
		Duration:    dur,
	}
	textFn := ctx.Text
	if textFn == nil {
		textFn = defaultTaskText
	}
	var prior *TaskLease
	if ctx.Lookup != nil {
		prior = ctx.Lookup(ctx.AgentID)
	}
	company := ""
	if prior != nil && ctx.Company != nil {
		company = ctx.Company(prior.StartedAtMS(), ts)
	}
	var noted []TurnNote
	if prior != nil && ctx.Notes != nil {
		noted = ctx.Notes(prior.ID)
	}
	tr := TaskTransition{
		Kind: "started", AgentID: ctx.AgentID, AtMS: ts, Task: lease, Params: params.Extra,
	}
	extNotes, extPayload, refusal := commitExtensions(ctx, &tr)
	if refusal != "" {
		return StartTaskResult{Success: false, Message: "Task not started: " + refusal}
	}
	lease = tr.Task
	endMS := lease.EndAtMS()
	if ctx.Save != nil {
		if err := ctx.Save(ctx.AgentID, lease); err != nil {
			return StartTaskResult{Success: false, Message: err.Error()}
		}
	}
	startedMsg := textFn("task-started", map[string]any{
		"type": lease.Type, "description": lease.Description,
		"minutes": math.Round(lease.Duration), "now": formatClock(ts, ts),
	}) + extNotes + " " + textFn("task-until", map[string]any{"until": formatClock(endMS, ts)})

	priorSummary := strings.TrimSpace(params.Summary)
	msg := startedMsg
	if prior != nil {
		var fin string
		if priorSummary != "" {
			fin = textFn("task-finished-summary", map[string]any{"type": prior.Type, "summary": priorSummary})
		} else {
			fin = textFn("task-finished", map[string]any{"type": prior.Type})
		}
		msg = fin + " " + startedMsg
	}
	payload := map[string]any{
		"taskId":      lease.ID,
		"type":        lease.Type,
		"description": lease.Description,
		"duration":    lease.Duration,
		"endAt":       endMS,
		"summary":     params.Summary,
		"monologue":   params.Monologue,
	}
	if prior != nil {
		payload["replacedTaskId"] = prior.ID
	}
	if company != "" {
		payload["company"] = company
	}
	if len(noted) > 0 {
		items := make([]map[string]any, len(noted))
		for i, n := range noted {
			items[i] = map[string]any{"at": n.AtMS, "text": n.Text}
		}
		payload["notes"] = items
	}
	for k, v := range extPayload {
		payload[k] = v
	}

	var header []string
	if prior != nil {
		header = append(header, textFn("ledger-finished", map[string]any{"type": prior.Type}))
	}
	if company != "" {
		header = append(header, textFn("ledger-with", map[string]any{"people": company}))
	}
	header = append(header, textFn("ledger-started", map[string]any{"type": lease.Type}))
	lines := []string{strings.Join(header, " ")}
	if prior != nil && priorSummary != "" {
		lines = append(lines, textFn("ledger-went", map[string]any{"summary": priorSummary}))
	}
	lines = append(lines, textFn("ledger-now", map[string]any{"description": lease.Description}))
	if ctx.AppendEntry != nil {
		_ = ctx.AppendEntry(strings.Join(lines, "\n"), ts, "task.started", payload)
	}
	return StartTaskResult{
		Success: true, Task: &lease, Message: msg, Payload: payload, SimTime: ts,
	}
}

// ExecuteDelayTask mirrors `executeDelayTask` in kazusa-ref `taskman/taskman.ts`.
func ExecuteDelayTask(params DelayTaskParams, ctx ToolExecContext) DelayTaskResult {
	textFn := ctx.Text
	if textFn == nil {
		textFn = defaultTaskText
	}
	ts := ctx.SimTime()
	var current *TaskLease
	if ctx.Lookup != nil {
		current = ctx.Lookup(ctx.AgentID)
	}
	if current == nil {
		return DelayTaskResult{Success: false, Message: "No active task in progress to delay."}
	}
	if !params.HasEstimate || math.IsNaN(params.MinutesLeft) || math.IsInf(params.MinutesLeft, 0) {
		return DelayTaskResult{Success: false, Message: textFn("task-no-estimate", nil)}
	}
	extMins := math.Max(1, math.Round(params.MinutesLeft))
	if extMins > 525_600 {
		extMins = 525_600
	}
	endMS := ts + int64(extMins)*60_000
	if curEnd := current.EndAtMS(); curEnd > endMS {
		endMS = curEnd
	}
	lease := *current
	if lease.ID == "" {
		lease.ID = uuid.NewString()
	}
	lease.Duration = float64(endMS-lease.StartedAtMS()) / 60_000
	lease.EndAt = time.UnixMilli(endMS).UTC().Format(time.RFC3339Nano)

	tr := TaskTransition{
		Kind: "delayed", AgentID: ctx.AgentID, AtMS: ts, Task: lease, Params: params.Extra,
	}
	extNotes, extPayload, refusal := commitExtensions(ctx, &tr)
	if refusal != "" {
		return DelayTaskResult{Success: false, Message: "Task not delayed: " + refusal}
	}
	lease = tr.Task
	endMS = lease.EndAtMS()
	if ctx.Save != nil {
		if err := ctx.Save(ctx.AgentID, lease); err != nil {
			return DelayTaskResult{Success: false, Message: err.Error()}
		}
	}
	delayed := map[string]any{
		"minutes": math.Round(float64(endMS-ts) / 60_000),
		"until":   formatClock(endMS, ts),
		"now":     formatClock(ts, ts),
	}
	reason := strings.TrimSpace(params.Reason)
	var msg string
	if reason != "" {
		last := reason[len(reason)-1]
		if last != '.' && last != '!' && last != '?' {
			reason += "."
		}
		delayed["reason"] = reason
		msg = textFn("task-delayed-reason", delayed)
	} else {
		msg = textFn("task-delayed", delayed)
	}
	msg += extNotes
	payload := map[string]any{
		"taskId":    lease.ID,
		"endAt":     endMS,
		"reason":    params.Reason,
		"monologue": params.Monologue,
	}
	for k, v := range extPayload {
		payload[k] = v
	}
	if ctx.AppendEntry != nil {
		_ = ctx.AppendEntry("", ts, "task.delayed", payload)
	}
	return DelayTaskResult{Success: true, Task: &lease, Message: msg, Payload: payload, SimTime: ts}
}

// ActivityNotes persists per-activity turn notes in SQLite (`taskman/notes.ts`).
type ActivityNotes struct {
	TaskID string     `json:"taskId"`
	Notes  []TurnNote `json:"notes"`
}

func KeepNote(st *store.Store, agentID, taskID string, note TurnNote) error {
	var kept ActivityNotes
	st.GetAgentJSON(agentID, "turn-notes", &kept)
	var next []TurnNote
	if kept.TaskID == taskID {
		for _, old := range kept.Notes {
			if old.RunID != note.RunID {
				next = append(next, old)
			}
		}
	}
	next = append(next, note)
	return st.SetAgentJSON(agentID, "turn-notes", ActivityNotes{TaskID: taskID, Notes: next})
}

func DropNote(st *store.Store, agentID, runID string) error {
	var kept ActivityNotes
	if !st.GetAgentJSON(agentID, "turn-notes", &kept) {
		return nil
	}
	next := make([]TurnNote, 0, len(kept.Notes))
	found := false
	for _, n := range kept.Notes {
		if n.RunID == runID {
			found = true
			continue
		}
		next = append(next, n)
	}
	if !found {
		return nil
	}
	kept.Notes = next
	return st.SetAgentJSON(agentID, "turn-notes", kept)
}

func NotesOf(st *store.Store, agentID, taskID string) []TurnNote {
	var kept ActivityNotes
	if !st.GetAgentJSON(agentID, "turn-notes", &kept) || kept.TaskID != taskID || kept.Notes == nil {
		return []TurnNote{}
	}
	return kept.Notes
}

// WakeSchedule keeps one timer for the soonest activity end in sim time (`taskman/wakes.ts`).
type WakeSchedule struct {
	mu        sync.Mutex
	due       map[string]int64
	timer     *time.Timer
	closed    bool
	simTime   func() int64
	speed     func() float64
	wake      func(agentID string)
	maxWaitMS int64
}

func NewWakeSchedule(simTime func() int64, speed func() float64, wake func(string), maxWaitMS int64) *WakeSchedule {
	if maxWaitMS <= 0 {
		maxWaitMS = 60_000
	}
	return &WakeSchedule{
		due:       make(map[string]int64),
		simTime:   simTime,
		speed:     speed,
		wake:      wake,
		maxWaitMS: maxWaitMS,
	}
}

func (w *WakeSchedule) soonestLocked() (int64, bool) {
	var best int64
	ok := false
	for _, at := range w.due {
		if !ok || at < best {
			best = at
			ok = true
		}
	}
	return best, ok
}

func (w *WakeSchedule) armLocked() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if w.closed {
		return
	}
	at, ok := w.soonestLocked()
	if !ok {
		return
	}
	spd := w.speed()
	if spd <= 0 {
		return
	}
	wait := int64(math.Ceil(math.Max(0, float64(at-w.simTime())/spd)))
	if wait > w.maxWaitMS {
		wait = w.maxWaitMS
	}
	w.timer = time.AfterFunc(time.Duration(wait)*time.Millisecond, w.fire)
}

func (w *WakeSchedule) fire() {
	w.mu.Lock()
	w.timer = nil
	if w.closed {
		w.mu.Unlock()
		return
	}
	now := w.simTime()
	var woken []string
	for id, at := range w.due {
		if at <= now {
			woken = append(woken, id)
			delete(w.due, id)
		}
	}
	wakeFn := w.wake
	w.mu.Unlock()
	for _, id := range woken {
		if wakeFn != nil {
			func() {
				defer func() { _ = recover() }()
				wakeFn(id)
			}()
		}
	}
	w.mu.Lock()
	w.armLocked()
	w.mu.Unlock()
}

func (w *WakeSchedule) Set(agentID string, endAtMS *int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if endAtMS == nil {
		if _, exists := w.due[agentID]; !exists {
			return
		}
		delete(w.due, agentID)
	} else {
		if prev, exists := w.due[agentID]; exists && prev == *endAtMS {
			return
		}
		w.due[agentID] = *endAtMS
	}
	w.armLocked()
}

func (w *WakeSchedule) Rearm() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.armLocked()
}

func (w *WakeSchedule) Next() (int64, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.soonestLocked()
}

func (w *WakeSchedule) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.due = make(map[string]int64)
}

// IdleSupervisorDeps configures `RunSupervisorTick` (`taskman/supervisor.ts`).
type IdleSupervisorDeps struct {
	Cast             []string
	Simulated        func(ids []string) []string
	ClockSpeed       func() float64
	SimTime          func() int64
	LookupTask       func(agentID string) *TaskLease
	IsThinking       func(agentID string) bool
	IdleWake         func(agentID string)
	MaxAgentsPerTick int
}

// RunSupervisorTick selects up to ceil(maxAgentsPerTick * max(1, speed)) idle simulated agents and wakes them.
func RunSupervisorTick(deps IdleSupervisorDeps) []string {
	if deps.ClockSpeed == nil {
		return nil
	}
	spd := deps.ClockSpeed()
	if spd <= 0 {
		return nil
	}
	agents := deps.Cast
	if deps.Simulated != nil {
		agents = deps.Simulated(agents)
	}
	if len(agents) == 0 {
		return nil
	}
	now := deps.SimTime()
	var idle []string
	for _, id := range agents {
		if deps.IsThinking != nil && deps.IsThinking(id) {
			continue
		}
		if deps.LookupTask != nil {
			if t := deps.LookupTask(id); t != nil && t.EndAtMS() > now {
				continue
			}
		}
		idle = append(idle, id)
	}
	if len(idle) == 0 {
		return nil
	}
	maxPer := deps.MaxAgentsPerTick
	if maxPer <= 0 {
		maxPer = 2
	}
	if spd < 1 {
		spd = 1
	}
	limit := int(math.Ceil(float64(maxPer) * spd))
	rand.Shuffle(len(idle), func(i, j int) { idle[i], idle[j] = idle[j], idle[i] })
	if len(idle) > limit {
		idle = idle[:limit]
	}
	for _, id := range idle {
		if deps.IdleWake != nil {
			deps.IdleWake(id)
		}
	}
	return idle
}
