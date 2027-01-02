package perception

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/google/uuid"
)

// DeliverFn delivers a formatted batch to the character's brain runtime.
type DeliverFn func(d Delivery) error

// PerceptionEngine is a full Go port of the state machine in kazusa-ref `perception/perception.ts`.
type PerceptionEngine struct {
	mu          sync.Mutex
	cfg         Config
	store       *store.Store
	decisionDB  *DecisionDatabase
	slots       *BrainSlots
	limiter     *RunLimiter
	speech      SpeechSource
	convs       ConversationSource
	deliver     DeliverFn
	onRead      []func(agentID string, keys, sessionKeys []string)
	simNowMS    func() int64
	wallNowMS   func() int64
	custody             map[string]bool
	brainStates         map[string]string
	brainStateListeners []BrainStateListener
	readinessTimers     map[string]*time.Timer
	steerCancels        map[string]func()
	hooks               PerceptionHooks
	disposed            bool
	lifetimeCtx         context.Context
	lifetimeCancel      context.CancelFunc
	outageRunID         string
	outageFailures      int
	outageNextProbeAt   int64
	outageWaitMS        int64
}

func NewPerceptionEngine(
	cfg Config,
	st *store.Store,
	decDB *DecisionDatabase,
	slots *BrainSlots,
	limiter *RunLimiter,
	simNowMS func() int64,
) *PerceptionEngine {
	if simNowMS == nil {
		simNowMS = func() int64 { return time.Now().UnixMilli() }
	}
	if slots == nil {
		slots = NewBrainSlots(nil)
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &PerceptionEngine{
		cfg:             cfg,
		store:           st,
		decisionDB:      decDB,
		slots:           slots,
		limiter:         limiter,
		simNowMS:        simNowMS,
		wallNowMS:       func() int64 { return time.Now().UnixMilli() },
		custody:         make(map[string]bool),
		brainStates:     make(map[string]string),
		readinessTimers: make(map[string]*time.Timer),
		steerCancels:    make(map[string]func()),
		lifetimeCtx:     ctx,
		lifetimeCancel:  cancel,
	}
}

func (p *PerceptionEngine) AttachSpeech(s SpeechSource)            { p.mu.Lock(); p.speech = s; p.mu.Unlock() }
func (p *PerceptionEngine) AttachConversations(c ConversationSource) { p.mu.Lock(); p.convs = c; p.mu.Unlock() }
func (p *PerceptionEngine) SetDeliver(fn DeliverFn)                { p.mu.Lock(); p.deliver = fn; p.mu.Unlock() }
func (p *PerceptionEngine) OnRead(fn func(string, []string, []string)) {
	p.mu.Lock()
	p.onRead = append(p.onRead, fn)
	p.mu.Unlock()
}

// Receive admits a stimulus, deduplicating against custody/readKeys, coalescing same-sender bursts,
// and pruning stale in-person chatter (always preserving the newest line per conversation).
func (p *PerceptionEngine) Receive(agentID string, item PendingItem) bool {
	p.mu.Lock()
	defer p.mu.Unlock()

	ps := LoadPerceptionState(p.store, agentID)
	if Unheard(ps, item.SessionKey, item.Timestamp) {
		return false
	}
	key := StimulusKeySHA256(item.SessionKey, item.ID)
	if InCustody(ps)[key] {
		return false
	}
	for _, existing := range ps.Pending {
		for _, k := range existing.Keys() {
			if k == key {
				return false
			}
		}
	}

	// Match perception/perception.ts:676-679: deduplicate repeated check-ins for the same ended task.
	if item.Deadline != nil {
		if ps.CheckedIn == key {
			return false
		}
		ps.CheckedIn = key
	}
	if item.ByPlayer {
		ps.PlayerAt = item.Timestamp
	}
	if len(ps.Deliveries) == 0 {
		ps.Stopped = false
	}

	// Match perception/perception.ts:682-700: keep only the newest non-custody silence check per chat.
	if item.Silence != nil {
		cust := InCustody(ps)
		for _, ex := range ps.Pending {
			if ex.Silence != nil && ex.SessionKey == item.SessionKey && ex.Silence.Since > item.Silence.Since {
				return false
			}
		}
		kept := make([]PendingItem, 0, len(ps.Pending)+1)
		for _, ex := range ps.Pending {
			if ex.Silence == nil || ex.SessionKey != item.SessionKey || cust[StimulusKeySHA256(ex.SessionKey, ex.ID)] {
				kept = append(kept, ex)
			}
		}
		ps.Pending = kept
	}

	// Match perception/perception.ts:704-705: anything new (except silence check) reopens a chat they let go.
	if item.Silence == nil {
		delete(ps.LetGo, FormatSessionHeader(item.SessionKey))
		delete(ps.LetGo, item.SessionKey)
	}

	// Burst coalescing: merge consecutive chat lines from same sender in same chat within BURST_WINDOW_MS.
	if item.IsChatLine() {
		for i := len(ps.Pending) - 1; i >= 0; i-- {
			prev := &ps.Pending[i]
			if !prev.IsChatLine() || prev.SessionKey != item.SessionKey || prev.Sender != item.Sender {
				continue
			}
			lastAt := prev.Timestamp
			if prev.BurstAt > lastAt {
				lastAt = prev.BurstAt
			}
			if item.Timestamp >= lastAt && item.Timestamp-lastAt <= BurstWindowMS && prev.Action == "" {
				prev.Text = prev.Text + "\n" + item.Text
				prev.BurstKeys = append(prev.BurstKeys, key)
				prev.BurstAt = item.Timestamp
				if item.ByPlayer {
					prev.ByPlayer = true
					prev.OneToOne = item.OneToOne
				}
				_ = SavePerceptionState(p.store, agentID, ps)
				return true
			}
			break
		}
	}

	ps.Pending = append(ps.Pending, item)
	_ = SavePerceptionState(p.store, agentID, ps)
	return true
}

func pruneStaleChatter(items []PendingItem, nowSim, staleMS int64) []PendingItem {
	if staleMS <= 0 {
		return items
	}
	newestPerChat := make(map[string]int)
	for i, it := range items {
		if it.IsHuddle() {
			newestPerChat[it.SessionKey] = i
		}
	}
	out := make([]PendingItem, 0, len(items))
	for i, it := range items {
		if it.IsHuddle() && !it.ByPlayer && newestPerChat[it.SessionKey] != i && nowSim-it.Timestamp > staleMS {
			continue
		}
		out = append(out, it)
	}
	return out
}

// Deadline injects a task deadline check-in stimulus with deterministic ID matching perception.ts:808-836.
func (p *PerceptionEngine) Deadline(agentID, taskID, endAtISO, note string) {
	nowSim := p.simNowMS()
	ts := nowSim
	if endAtISO != "" {
		if parsed, err := time.Parse(time.RFC3339, endAtISO); err == nil {
			if parsed.UnixMilli() > nowSim {
				return
			}
			ts = parsed.UnixMilli()
		} else if parsed, err := time.Parse(time.RFC3339Nano, endAtISO); err == nil {
			if parsed.UnixMilli() > nowSim {
				return
			}
			ts = parsed.UnixMilli()
		}
	}
	text := note
	if text == "" {
		text = fmt.Sprintf("Your activity (%s) has ended.", taskID)
	}
	id := fmt.Sprintf("task-deadline:%s:%s", taskID, endAtISO)
	if endAtISO == "" {
		id = fmt.Sprintf("task-deadline:%s:%d", taskID, ts)
	}
	p.Receive(agentID, PendingItem{
		ID:         id,
		SessionKey: "agent:" + agentID + ":tasks",
		Sender:     "kazusa:clock",
		Text:       text,
		Timestamp:  ts,
		Deadline:   &DeadlineMeta{TaskID: taskID, EndAt: endAtISO},
	})
}

// IdleWake injects an idle check-in wake stimulus matching perception.ts:838-887:
// skips running tasks, applies global outage probe backoff, and reuses existing waiting check-ins.
func (p *PerceptionEngine) IdleWake(agentID, reason string) {
	nowSim := p.simNowMS()
	nowWall := p.wallNowMS()
	p.mu.Lock()
	inOutage := p.outageFailures >= OutageAfter
	if inOutage && nowWall < p.outageNextProbeAt {
		p.mu.Unlock()
		return
	}
	task := p.lookupTask(agentID)
	if task != nil {
		if endMS, ok := task.EndAtMS(); ok && endMS > nowSim {
			p.mu.Unlock()
			return
		}
	}
	ps := LoadPerceptionState(p.store, agentID)
	var waiting *PendingItem
	for i := range ps.Pending {
		if ps.Pending[i].Idle && !ps.Pending[i].Resume {
			cp := ps.Pending[i]
			waiting = &cp
			break
		}
	}
	if inOutage {
		p.outageNextProbeAt = nowWall + p.outageWaitMS
		if p.outageWaitMS*2 < OutageMaxWaitMS {
			p.outageWaitMS *= 2
		} else {
			p.outageWaitMS = OutageMaxWaitMS
		}
	}
	p.mu.Unlock()

	id := fmt.Sprintf("task-idle:%s:%d", agentID, nowSim)
	text := reason
	ts := nowSim
	if waiting != nil {
		id, text, ts = waiting.ID, waiting.Text, waiting.Timestamp
	}
	p.Receive(agentID, PendingItem{
		ID:         id,
		SessionKey: "agent:" + agentID + ":tasks",
		Sender:     "kazusa:taskman",
		Text:       text,
		Timestamp:  ts,
		Idle:       true,
	})
	if waiting != nil {
		p.Drain(agentID)
	}
}

// HoldBack enforces the `LetGo` window after a character leaves a chat, respecting `ps.Owed`.
func (p *PerceptionEngine) HoldBack(agentID, sessionKey string) (bool, string) {
	held := p.HoldBackAt(agentID, sessionKey, nil)
	if !held {
		return false, ""
	}
	return true, "You recently stepped away from this chat. Only send if something truly changed."
}

// MarkLetGo closes a chat for `ms` sim milliseconds with `holds` send reminders.
func (p *PerceptionEngine) MarkLetGo(agentID, sessionKey string, ms int64, holds int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.simNowMS()
	ps := LoadPerceptionState(p.store, agentID)
	ps.LetGo[FormatSessionHeader(sessionKey)] = LetGo{At: now, Until: now + ms, Holds: holds}
	_ = SavePerceptionState(p.store, agentID, ps)
}

// MarkOwed records that a player message or urgent ask arrived in `sessionKey` at `atMS`,
// so `HoldBackAt` never blocks replying to newer owed stimuli (`perception.ts:1908-1934`).
func (p *PerceptionEngine) MarkOwed(agentID, sessionKey string, atMS int64) {
	chat := FormatSessionHeader(sessionKey)
	if chat == "" {
		chat = sessionKey
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	if ps.Owed == nil {
		ps.Owed = make(map[string]int64)
	}
	prev, exists := ps.Owed[chat]
	if !exists || atMS > prev {
		ps.Owed[chat] = atMS
		_ = SavePerceptionState(p.store, agentID, ps)
	}
}

// ConsumePending clears non-foreseen pending items already picked up by `coalesce.go` without firing
// a duplicate `deliver` callback or wiping scheduled foreseen sightings.
func (p *PerceptionEngine) ConsumePending(agentID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	if len(ps.Pending) == 0 {
		return
	}
	cust := InCustody(ps)
	var keep []PendingItem
	for _, it := range ps.Pending {
		if it.Foreseen || cust[StimulusKeySHA256(it.SessionKey, it.ID)] {
			keep = append(keep, it)
		}
	}
	ps.Pending = keep
	_ = SavePerceptionState(p.store, agentID, ps)
}

// RecordIgnored saves an attention decision for the timeline (matching `worthKeeping` in `perception.ts:169-217`).
func (p *PerceptionEngine) RecordIgnored(agentID, outcome string, items []PendingItem, tunedOut string) {
	if outcome == "deferred" {
		// Suppress DEFER without an active task only when no items carry a chat; leave caller's explicit outcome otherwise.
	}
	var lines []PassedLine
	for _, it := range items {
		if !it.WorthShowing() {
			continue
		}
		count := 0
		if len(it.BurstKeys) > 0 {
			count = 1 + len(it.BurstKeys)
		}
		lines = append(lines, PassedLine{
			MessageID: it.ID,
			ChatID:    conversationIDOf(agentID, it.SessionKey),
			Sender:    it.Sender,
			Excerpt:   ExcerptOf(it.Text),
			Count:     count,
		})
	}
	if len(lines) == 0 && tunedOut == "" {
		return
	}
	tuned := tunedOut
	if tuned != "" {
		tuned = conversationIDOf(agentID, "agent:"+agentID+":"+tuned)
	}
	if p.decisionDB != nil {
		_ = p.decisionDB.Record(agentID, DecisionRecord{
			SimTime:  p.simNowMS(),
			WallTime: p.wallNowMS(),
			Outcome:  outcome,
			Lines:    lines,
			TunedOut: tuned,
		})
	}
}

// FormatDeliveryMessage mirrors `formatDeliveryMessage` in kazusa-ref `perception/perception.ts:480-532`.
func FormatDeliveryMessage(items []PendingItem) string {
	var ts int64
	if len(items) > 0 {
		ts = items[0].Timestamp
	}
	return FormatDeliveryMessageFull(items, ts, "")
}

// CoalesceDelayMS picks the right coalesce wait depending on whether peer is typing / on screen
// (`perception/perception.ts:746-764`). Non-on-screen phone DMs always use the configured CoalesceWindowMS.
func (p *PerceptionEngine) CoalesceDelayMS(agentID string, item PendingItem) int64 {
	cfgWin := p.cfg.CoalesceWindowMS
	if p.speech != nil && item.IsChatLine() && !item.IsHuddle() {
		if cur := p.speech.Current(agentID); cur != nil && cur.SessionKey != "" &&
			FormatSessionHeader(cur.SessionKey) == FormatSessionHeader(item.SessionKey) {
			w := OnScreenCoalesceMS
			if p.speech.PeerTyping(agentID, item.SessionKey) {
				w = OnScreenTypingCoalesceMS
			}
			if cfgWin > 0 && w > cfgWin {
				w = cfgWin
			}
			return w
		}
	}
	return cfgWin
}

// Drain flushes ready pending items for `agentID` through `DrainState` when `EvaluateDecision` is wired,
// falling back to FIFO delivery for minimal test setups without a decision hook.
func (p *PerceptionEngine) Drain(agentID string) bool {
	p.mu.Lock()
	evalSet := p.hooks.EvaluateDecision != nil
	p.mu.Unlock()
	if evalSet {
		del := p.DrainState(agentID)
		if del == nil {
			return false
		}
		p.mu.Lock()
		deliver := p.deliver
		listeners := append([]func(string, []string, []string){}, p.onRead...)
		limit := p.slots.Limit(p.cfg.MaxConcurrentBrains)
		p.mu.Unlock()

		p.slots.Dispatch(agentID)
		for _, fn := range listeners {
			fn(agentID, del.Keys, del.SessionKeys)
		}
		if deliver != nil {
			if err := deliver(*del); err != nil {
				p.NoteRunOutcome(agentID, del.ID, false, err.Error(), "")
				p.Ended(agentID, del.ID, true)
				return false
			}
		} else {
			p.slots.Release(agentID, limit)
		}
		return true
	}

	p.mu.Lock()
	if p.hooks.Played != nil && p.hooks.Played(agentID) {
		p.mu.Unlock()
		p.TakeOver(agentID)
		return false
	}
	if p.hooks.Onstage != nil && !p.hooks.Onstage(agentID) {
		p.mu.Unlock()
		return false
	}
	if p.hooks.ModelsReady != nil && !p.hooks.ModelsReady() {
		p.mu.Unlock()
		return false
	}
	isSys := p.hooks.IsSystemAgent != nil && p.hooks.IsSystemAgent(agentID)
	if !isSys {
		if p.hooks.ClockSpeed != nil && p.hooks.ClockSpeed() <= 0 {
			p.mu.Unlock()
			return false
		}
	}
	ps := LoadPerceptionState(p.store, agentID)
	nowWall := p.wallNowMS()
	if len(ps.Pending) == 0 || ps.Active != nil {
		p.mu.Unlock()
		return false
	}

	nowSim := p.simNowMS()
	confirmFn := p.hooks.Confirm
	var ready []PendingItem
	var keep []PendingItem
	droppedForeseen := false
	confirmed := make(map[string]string)
	droppedKeys := make(map[string]bool)
	chars := 0
	for _, it := range ps.Pending {
		if it.Timestamp > nowSim {
			keep = append(keep, it)
			continue
		}
		if it.Until != nil && it.Until.NotBefore > nowSim {
			keep = append(keep, it)
			continue
		}
		k := StimulusKeySHA256(it.SessionKey, it.ID)
		if it.Foreseen && confirmFn != nil {
			p.mu.Unlock()
			txt, ok := confirmFn(agentID, it)
			p.mu.Lock()
			if !ok {
				droppedForeseen = true
				droppedKeys[k] = true
				continue
			}
			it.Text = txt
			it.Foreseen = false
			confirmed[k] = txt
		}
		if len(ready) >= p.cfg.MaxBatchSize || (chars > 0 && chars+len(it.Text) > p.cfg.MaxBatchChars) {
			keep = append(keep, it)
			continue
		}
		ready = append(ready, it)
		chars += len(it.Text)
	}
	// Reload latest state if Confirm unlocked p.mu so concurrent Receive/TakeOver updates are never clobbered.
	if len(confirmed) > 0 || len(droppedKeys) > 0 {
		fresh := LoadPerceptionState(p.store, agentID)
		if fresh.Active != nil {
			p.mu.Unlock()
			return false
		}
		seenReady := itemKeySet(ready)
		rebuiltKeep := make([]PendingItem, 0, len(fresh.Pending))
		for _, it := range fresh.Pending {
			k := StimulusKeySHA256(it.SessionKey, it.ID)
			if droppedKeys[k] || seenReady[k] {
				continue
			}
			if txt, ok := confirmed[k]; ok {
				it.Text = txt
				it.Foreseen = false
			}
			rebuiltKeep = append(rebuiltKeep, it)
		}
		ps = fresh
		keep = rebuiltKeep
	}
	if len(ready) == 0 {
		if droppedForeseen {
			ps.Pending = keep
			_ = SavePerceptionState(p.store, agentID, ps)
		}
		p.mu.Unlock()
		return false
	}

	var priorities []StimulusPriority
	for _, it := range ready {
		priorities = append(priorities, StimulusPriority{ByPlayer: it.ByPlayer, OneToOne: it.OneToOne})
	}
	hs := 0.0
	if p.cfg.AnswerPlayersFirst {
		hs = HeadStartMs(priorities)
	}
	limit := p.slots.Limit(p.cfg.MaxConcurrentBrains)
	if !p.slots.Acquire(agentID, limit, func() { p.Drain(agentID) }, hs) {
		if droppedForeseen {
			ps.Pending = keep
			_ = SavePerceptionState(p.store, agentID, ps)
		}
		p.mu.Unlock()
		return false
	}

	var keys, sessions []string
	seenSess := make(map[string]bool)
	for _, it := range ready {
		keys = append(keys, it.Keys()...)
		if !seenSess[it.SessionKey] {
			seenSess[it.SessionKey] = true
			sessions = append(sessions, it.SessionKey)
		}
	}
	del := Delivery{
		ID:          uuid.NewString(),
		AgentID:     agentID,
		Mode:        "followup",
		Message:     FormatDeliveryMessage(ready),
		Keys:        keys,
		SessionKeys: sessions,
		CreatedAt:   nowWall,
	}
	ps.Pending = keep
	ps.Active = &del
	ps.CurrentRunID = del.ID
	ps.CurrentTurnAt = nowSim
	_ = SavePerceptionState(p.store, agentID, ps)
	deliver := p.deliver
	listeners := append([]func(string, []string, []string){}, p.onRead...)
	p.mu.Unlock()

	p.slots.Dispatch(agentID)
	if deliver != nil {
		if err := deliver(del); err != nil {
			p.NoteRunOutcome(agentID, del.ID, false, err.Error(), "")
			p.Ended(agentID, del.ID, true)
			return false
		}
	} else {
		p.slots.Release(agentID, limit)
	}
	for _, fn := range listeners {
		fn(agentID, del.Keys, del.SessionKeys)
	}
	return true
}

func (p *PerceptionEngine) Started(agentID, runID string) {
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	if ps.CurrentRunID == runID && p.brainStates[agentID] == "thinking" {
		p.mu.Unlock()
		return
	}
	ps.CurrentRunID = runID
	p.brainStates[agentID] = "thinking"
	queued := len(ps.Pending)
	_ = SavePerceptionState(p.store, agentID, ps)
	listeners := append([]BrainStateListener(nil), p.brainStateListeners...)
	p.mu.Unlock()
	for _, fn := range listeners {
		fn(agentID, "thinking", queued)
	}
}

func (p *PerceptionEngine) Ended(agentID, runID string, stopped bool) {
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	matched := ps.CurrentRunID == runID || ps.CurrentRunID == "external" || (ps.Active != nil && (ps.Active.ID == runID || runID == ""))
	if ps.Active != nil && (ps.Active.ID == runID || runID == "" || ps.CurrentRunID == runID) {
		if !stopped {
			ps.ReadKeys = append(ps.ReadKeys, ps.Active.Keys...)
		} else {
			ps.Quarantined = append(ps.Quarantined, *ps.Active)
		}
		ps.Active = nil
	}
	var steerCancels []func()
	var turnOver func(string)
	if matched {
		turnOver = p.hooks.TurnOver
		ps.CurrentRunID = ""
		ps.BrainContext = ""
		ps.Guidance = nil
		ps.BrainKeys = nil
		ps.BrainChats = nil
		// Abort refused steer deliveries still in custody (perception.ts:1060-1070).
		if len(ps.Deliveries) > 0 {
			keptDel := make([]Delivery, 0, len(ps.Deliveries))
			for _, d := range ps.Deliveries {
				if d.Mode == "steer" {
					if fn, ok := p.steerCancels[d.ID]; ok {
						steerCancels = append(steerCancels, fn)
						delete(p.steerCancels, d.ID)
					}
					continue
				}
				keptDel = append(keptDel, d)
			}
			ps.Deliveries = keptDel
		}
		// Reset AtPause on items handed back with carried deliveries (perception.ts:1074-1079).
		if len(ps.Carried) > 0 {
			unread := make(map[string]bool)
			for _, c := range ps.Carried {
				for _, k := range c.Keys {
					unread[k] = true
				}
			}
			for i := range ps.Pending {
				if unread[StimulusKeySHA256(ps.Pending[i].SessionKey, ps.Pending[i].ID)] {
					ps.Pending[i].AtPause = false
				}
			}
			ps.Carried = nil
		}
		ps.Stopped = stopped
		if stopped {
			ps.TurnAt = 0
		}
	}
	p.brainStates[agentID] = "idle"
	queued := len(ps.Pending)
	_ = SavePerceptionState(p.store, agentID, ps)
	limit := p.slots.Limit(p.cfg.MaxConcurrentBrains)
	listeners := append([]BrainStateListener(nil), p.brainStateListeners...)
	p.mu.Unlock()

	for _, fn := range steerCancels {
		fn()
	}
	if turnOver != nil {
		turnOver(agentID)
	}
	p.slots.Release(agentID, limit)
	for _, fn := range listeners {
		fn(agentID, "idle", queued)
	}
}

func (p *PerceptionEngine) NoteRunOutcome(agentID, runID string, success bool, errMsg, provider string) {
	p.NoteRunOutcomeWithProfiles(agentID, runID, success, errMsg, provider, nil, 0)
}

func (p *PerceptionEngine) NoteRunOutcomeWithProfiles(agentID, runID string, success bool, errMsg, provider string, profiles map[string]*providers.ProfileStats, nowMS int64) {
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	nowWall := p.wallNowMS()
	if success {
		ps.Outage = NoBrainOutage()
		ps.LastFailure = nil
		p.outageRunID = ""
		p.outageFailures = 0
		p.outageNextProbeAt = 0
		p.outageWaitMS = 0
	} else {
		if nowMS <= 0 {
			nowMS = nowWall
		}
		ps.Outage = ps.Outage.RecordFailure(nowWall)
		ps.TurnAt = 0
		if p.outageRunID != runID {
			p.outageRunID = runID
			p.outageFailures++
			if p.outageFailures == OutageAfter {
				p.outageNextProbeAt = nowWall + OutageFirstWaitMS
				p.outageWaitMS = OutageFirstWaitMS * 2
			}
		}
		cause := ClassifyFailureCauseWithProfiles(errMsg, provider, "", profiles, nowMS)
		ps.LastFailure = &BrainFailure{
			RunID:    runID,
			Error:    errMsg,
			At:       nowWall,
			Reason:   string(cause.Reason),
			Provider: cause.Provider,
		}
	}
	queued := len(ps.Pending)
	state := "idle"
	if ps.CurrentRunID != "" {
		state = "thinking"
	}
	_ = SavePerceptionState(p.store, agentID, ps)
	listeners := append([]BrainStateListener(nil), p.brainStateListeners...)
	p.mu.Unlock()
	for _, fn := range listeners {
		fn(agentID, state, queued)
	}
}

func (p *PerceptionEngine) ForgetForeseen(agentID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	out := make([]PendingItem, 0, len(ps.Pending))
	changed := false
	for _, it := range ps.Pending {
		if !it.Foreseen {
			out = append(out, it)
		} else {
			changed = true
		}
	}
	if !changed {
		return
	}
	ps.Pending = out
	_ = SavePerceptionState(p.store, agentID, ps)
}

func (p *PerceptionEngine) ReadElsewhere(agentID string, keys []string) {
	if len(keys) == 0 {
		return
	}
	readSet := make(map[string]bool, len(keys))
	for _, k := range keys {
		readSet[k] = true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	ps.ReadKeys = append(ps.ReadKeys, keys...)
	cust := InCustody(ps)
	kept := make([]PendingItem, 0, len(ps.Pending))
	for _, it := range ps.Pending {
		itKeys := it.Keys()
		inC := false
		allRead := len(itKeys) > 0
		for _, k := range itKeys {
			if cust[k] {
				inC = true
			}
			if !readSet[k] {
				allRead = false
			}
		}
		if inC || !allRead {
			kept = append(kept, it)
		}
	}
	ps.Pending = kept
	_ = SavePerceptionState(p.store, agentID, ps)
}

func (p *PerceptionEngine) TakeOver(agentID string) []PendingItem {
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	cust := InCustody(ps)
	now := p.simNowMS()
	var kept, seen []PendingItem
	for _, it := range ps.Pending {
		key := StimulusKeySHA256(it.SessionKey, it.ID)
		if cust[key] {
			kept = append(kept, it)
			continue
		}
		if it.Timestamp <= now && !it.Foreseen && it.Deadline == nil && !it.Idle {
			seen = append(seen, it)
		}
	}
	ps.Pending = kept
	ps.Steers = nil
	ps.PlayerAt = now
	_ = SavePerceptionState(p.store, agentID, ps)
	listeners := append([]func(string, []string, []string){}, p.onRead...)
	p.mu.Unlock()
	if len(seen) > 0 {
		var ks, ss []string
		for _, it := range seen {
			ks = append(ks, it.Keys()...)
			ss = append(ss, it.SessionKey)
		}
		for _, fn := range listeners {
			fn(agentID, ks, ss)
		}
	}
	if p.limiter != nil {
		p.limiter.StopAgent(agentID, "a person plays them")
	}
	return seen
}

func (p *PerceptionEngine) BrainState(agentID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.brainStates[agentID]; s != "" {
		return s
	}
	if p.store != nil {
		ps := LoadPerceptionState(p.store, agentID)
		if ps.CurrentRunID != "" || ps.Active != nil || len(ps.Deliveries) > 0 {
			return "thinking"
		}
	}
	return "idle"
}

// RunInput returns the active turn's stimulus keys and session keys (`perception.ts:965-976`).
func (p *PerceptionEngine) RunInput(agentID string) (keys []string, sessionKeys []string) {
	if p == nil || p.store == nil || agentID == "" {
		return nil, nil
	}
	ps := LoadPerceptionState(p.store, agentID)
	if ps.Active != nil && ps.Active.Mode == "followup" {
		return append([]string(nil), ps.Active.Keys...), append([]string(nil), ps.Active.SessionKeys...)
	}
	for _, d := range ps.Deliveries {
		if d.Mode == "followup" {
			return append([]string(nil), d.Keys...), append([]string(nil), d.SessionKeys...)
		}
	}
	return append([]string(nil), ps.BrainKeys...), append([]string(nil), ps.BrainChats...)
}

func (p *PerceptionEngine) Decisions(w DecisionWindow) ([]RecordedDecision, error) {
	if p.decisionDB == nil {
		return nil, nil
	}
	return p.decisionDB.Window(w)
}
