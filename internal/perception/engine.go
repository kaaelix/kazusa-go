package perception

import (
	"fmt"
	"strings"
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
	return &PerceptionEngine{
		cfg:         cfg,
		store:       st,
		decisionDB:  decDB,
		slots:       slots,
		limiter:     limiter,
		simNowMS:    simNowMS,
		wallNowMS:   func() int64 { return time.Now().UnixMilli() },
		custody:         make(map[string]bool),
		brainStates:     make(map[string]string),
		readinessTimers: make(map[string]*time.Timer),
		steerCancels:    make(map[string]func()),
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

	nowSim := p.simNowMS()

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
			if item.Timestamp-lastAt <= BurstWindowMS && prev.Action == "" {
				prev.Text = prev.Text + "\n" + item.Text
				prev.BurstKeys = append(prev.BurstKeys, key)
				prev.BurstAt = item.Timestamp
				if item.ByPlayer {
					prev.ByPlayer = true
				}
				ps.Pending = pruneStaleChatter(ps.Pending, nowSim, p.cfg.StaleChatterMS)
				_ = SavePerceptionState(p.store, agentID, ps)
				return true
			}
			break
		}
	}

	ps.Pending = append(ps.Pending, item)
	ps.Pending = pruneStaleChatter(ps.Pending, nowSim, p.cfg.StaleChatterMS)
	if len(ps.Pending) > p.cfg.MaxBatchSize*2 {
		ps.Pending = ps.Pending[len(ps.Pending)-p.cfg.MaxBatchSize*2:]
	}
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

// Deadline injects a task deadline check-in stimulus.
func (p *PerceptionEngine) Deadline(agentID, taskID, endAtISO, note string) {
	nowSim := p.simNowMS()
	text := note
	if text == "" {
		text = fmt.Sprintf("Your activity (%s) has ended.", taskID)
	}
	p.Receive(agentID, PendingItem{
		ID:         fmt.Sprintf("deadline:%s:%d", taskID, nowSim),
		SessionKey: "agent:" + agentID + ":tasks",
		Sender:     "clock",
		Text:       text,
		Timestamp:  nowSim,
		Deadline:   &DeadlineMeta{TaskID: taskID, EndAt: endAtISO},
	})
}

// IdleWake injects an idle check-in wake stimulus.
func (p *PerceptionEngine) IdleWake(agentID, reason string) {
	nowSim := p.simNowMS()
	p.Receive(agentID, PendingItem{
		ID:         fmt.Sprintf("idle:%d", nowSim),
		SessionKey: "agent:" + agentID + ":tasks",
		Sender:     "clock",
		Text:       reason,
		Timestamp:  nowSim,
		Idle:       true,
	})
}

// HoldBack enforces the `LetGo` window after a character leaves a chat.
// Returns (held=true, reminder) when the send should be held back.
func (p *PerceptionEngine) HoldBack(agentID, sessionKey string) (bool, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	lg, ok := ps.LetGo[sessionKey]
	if !ok {
		return false, ""
	}
	nowSim := p.simNowMS()
	if nowSim >= lg.Until || lg.Holds <= 0 {
		delete(ps.LetGo, sessionKey)
		_ = SavePerceptionState(p.store, agentID, ps)
		return false, ""
	}
	lg.Holds--
	ps.LetGo[sessionKey] = lg
	_ = SavePerceptionState(p.store, agentID, ps)
	return true, "You recently stepped away from this chat. Only send if something truly changed."
}

// MarkLetGo closes a chat for `ms` sim milliseconds with `holds` send reminders.
func (p *PerceptionEngine) MarkLetGo(agentID, sessionKey string, ms int64, holds int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	ps.LetGo[sessionKey] = LetGo{Until: p.simNowMS() + ms, Holds: holds}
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
	if atMS > ps.Owed[chat] {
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
	var keep []PendingItem
	for _, it := range ps.Pending {
		if it.Foreseen {
			keep = append(keep, it)
		}
	}
	ps.Pending = keep
	_ = SavePerceptionState(p.store, agentID, ps)
}

// RecordIgnored saves an attention decision for the timeline (matching `decision-database.ts`).
func (p *PerceptionEngine) RecordIgnored(agentID, outcome string, items []PendingItem, tunedOut string) {
	var lines []PassedLine
	for _, it := range items {
		if !it.WorthShowing() {
			continue
		}
		lines = append(lines, PassedLine{
			MessageID: it.ID,
			ChatID:    it.SessionKey,
			Sender:    it.Sender,
			Excerpt:   ExcerptOf(it.Text),
			Count:     1 + len(it.BurstKeys),
		})
	}
	if len(lines) == 0 && tunedOut == "" {
		return
	}
	if p.decisionDB != nil {
		_ = p.decisionDB.Record(agentID, DecisionRecord{
			SimTime:  p.simNowMS(),
			WallTime: p.wallNowMS(),
			Outcome:  outcome,
			Lines:    lines,
			TunedOut: tunedOut,
		})
	}
}

// FormatDeliveryMessage mirrors `formatDeliveryMessage` in kazusa-ref `perception/perception.ts`.
func FormatDeliveryMessage(items []PendingItem) string {
	var b strings.Builder
	for i, it := range items {
		if i > 0 {
			b.WriteString("\n\n")
		}
		who := it.Sender
		if it.SenderName != "" {
			who = fmt.Sprintf("%s (%s)", it.SenderName, it.Sender)
		}
		fmt.Fprintf(&b, "[%s | %s]\n%s", it.SessionKey, who, it.Text)
	}
	return b.String()
}

// CoalesceDelayMS picks the right coalesce wait depending on whether peer is typing / on screen.
func (p *PerceptionEngine) CoalesceDelayMS(agentID string, item PendingItem) int64 {
	if item.ByPlayer && item.OneToOne {
		if p.speech != nil && p.speech.PeerTyping(agentID, item.SessionKey) {
			return OnScreenTypingCoalesceMS
		}
		return OnScreenCoalesceMS
	}
	if item.Deadline != nil {
		return 0
	}
	return p.cfg.CoalesceWindowMS
}

// Drain flushes ready pending items for `agentID` through `BrainSlots` and `deliver`.
func (p *PerceptionEngine) Drain(agentID string) bool {
	p.mu.Lock()
	isSys := p.hooks.IsSystemAgent != nil && p.hooks.IsSystemAgent(agentID)
	if !isSys {
		if p.hooks.ClockSpeed != nil && p.hooks.ClockSpeed() <= 0 {
			p.mu.Unlock()
			return false
		}
		if p.hooks.Onstage != nil && !p.hooks.Onstage(agentID) {
			p.mu.Unlock()
			return false
		}
		if p.hooks.Played != nil && p.hooks.Played(agentID) {
			p.mu.Unlock()
			return false
		}
	}
	ps := LoadPerceptionState(p.store, agentID)
	nowWall := p.wallNowMS()
	if ps.Outage.Until > nowWall || len(ps.Pending) == 0 || ps.Active != nil {
		p.mu.Unlock()
		return false
	}

	nowSim := p.simNowMS()
	confirmFn := p.hooks.Confirm
	var ready []PendingItem
	var keep []PendingItem
	droppedForeseen := false
	chars := 0
	for _, it := range ps.Pending {
		if it.Foreseen && it.Timestamp > nowSim {
			keep = append(keep, it)
			continue
		}
		if it.Until != nil && it.Until.NotBefore > nowSim {
			keep = append(keep, it)
			continue
		}
		if it.Foreseen && confirmFn != nil {
			txt, ok := confirmFn(agentID, it)
			if !ok {
				droppedForeseen = true
				continue
			}
			it.Text = txt
			it.Foreseen = false
		}
		if len(ready) >= p.cfg.MaxBatchSize || (chars > 0 && chars+len(it.Text) > p.cfg.MaxBatchChars) {
			keep = append(keep, it)
			continue
		}
		ready = append(ready, it)
		chars += len(it.Text)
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
	ps.CurrentTurnAt = nowWall
	_ = SavePerceptionState(p.store, agentID, ps)
	deliver := p.deliver
	listeners := append([]func(string, []string, []string){}, p.onRead...)
	p.mu.Unlock()

	p.slots.Dispatch(agentID)
	for _, fn := range listeners {
		fn(agentID, del.Keys, del.SessionKeys)
	}
	if deliver != nil {
		if err := deliver(del); err != nil {
			p.NoteRunOutcome(agentID, del.ID, false, err.Error(), "")
			p.Ended(agentID, del.ID, true)
			return false
		}
	}
	return true
}

func (p *PerceptionEngine) Started(agentID, runID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	ps.CurrentRunID = runID
	p.brainStates[agentID] = "thinking"
	_ = SavePerceptionState(p.store, agentID, ps)
}

func (p *PerceptionEngine) Ended(agentID, runID string, stopped bool) {
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	if ps.Active != nil && (ps.Active.ID == runID || runID == "" || ps.CurrentRunID == runID) {
		if !stopped {
			ps.ReadKeys = append(ps.ReadKeys, ps.Active.Keys...)
		} else {
			ps.Quarantined = append(ps.Quarantined, *ps.Active)
		}
		ps.Active = nil
	}
	if ps.CurrentRunID == runID {
		ps.CurrentRunID = ""
	}
	p.brainStates[agentID] = "idle"
	_ = SavePerceptionState(p.store, agentID, ps)
	limit := p.slots.Limit(p.cfg.MaxConcurrentBrains)
	p.mu.Unlock()

	p.slots.Release(agentID, limit)
}

func (p *PerceptionEngine) NoteRunOutcome(agentID, runID string, success bool, errMsg, provider string) {
	p.NoteRunOutcomeWithProfiles(agentID, runID, success, errMsg, provider, nil, 0)
}

func (p *PerceptionEngine) NoteRunOutcomeWithProfiles(agentID, runID string, success bool, errMsg, provider string, profiles map[string]*providers.ProfileStats, nowMS int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	if success {
		ps.Outage = NoBrainOutage()
		ps.LastFailure = nil
	} else {
		nowWall := p.wallNowMS()
		if nowMS <= 0 {
			nowMS = nowWall
		}
		ps.Outage = ps.Outage.RecordFailure(nowWall)
		cause := ClassifyFailureCauseWithProfiles(errMsg, provider, "", profiles, nowMS)
		ps.LastFailure = &BrainFailure{
			RunID:    runID,
			Error:    errMsg,
			At:       nowWall,
			Reason:   string(cause.Reason),
			Provider: cause.Provider,
		}
	}
	_ = SavePerceptionState(p.store, agentID, ps)
}

func (p *PerceptionEngine) ForgetForeseen(agentID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	out := ps.Pending[:0]
	for _, it := range ps.Pending {
		if !it.Foreseen {
			out = append(out, it)
		}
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
	_ = SavePerceptionState(p.store, agentID, ps)
	p.mu.Unlock()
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
	return "idle"
}

// RunInput returns the active turn's stimulus keys and session keys (`Perception.runInput`).
func (p *PerceptionEngine) RunInput(agentID string) (keys []string, sessionKeys []string) {
	if p == nil || p.store == nil || agentID == "" {
		return nil, nil
	}
	ps := LoadPerceptionState(p.store, agentID)
	seenK := make(map[string]bool)
	seenS := make(map[string]bool)
	add := func(ks, sks []string) {
		for _, k := range ks {
			if k != "" && !seenK[k] {
				seenK[k] = true
				keys = append(keys, k)
			}
		}
		for _, sk := range sks {
			if sk != "" && !seenS[sk] {
				seenS[sk] = true
				sessionKeys = append(sessionKeys, sk)
			}
		}
	}
	if ps.Active != nil {
		add(ps.Active.Keys, ps.Active.SessionKeys)
	}
	for _, d := range ps.Deliveries {
		add(d.Keys, d.SessionKeys)
	}
	return keys, sessionKeys
}

func (p *PerceptionEngine) Decisions(w DecisionWindow) ([]RecordedDecision, error) {
	if p.decisionDB == nil {
		return nil, nil
	}
	return p.decisionDB.Window(w)
}
