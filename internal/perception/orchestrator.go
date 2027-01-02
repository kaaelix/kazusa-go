package perception

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/core"
)

const GuidanceLifecycle = "task-lifecycle"

// ActiveTaskRef is the minimal active activity view needed by `perception.ts`.
type ActiveTaskRef struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	Description string `json:"description"`
	EndAt       string `json:"endAt"`
}

func (t *ActiveTaskRef) EndAtMS() (int64, bool) {
	if t == nil || t.EndAt == "" {
		return 0, false
	}
	parsed, err := time.Parse(time.RFC3339, t.EndAt)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339Nano, t.EndAt)
		if err != nil {
			return 0, false
		}
	}
	return parsed.UnixMilli(), true
}

func (t *ActiveTaskRef) DecisionActivity() *DecisionActivity {
	if t == nil {
		return nil
	}
	endMS, _ := t.EndAtMS()
	return &DecisionActivity{
		Type:        t.Type,
		Description: t.Description,
		EndAt:       endMS,
	}
}

// Guidance carries skill names and their inlined text for a delivery.
type Guidance struct {
	Names []string
	Text  string
}

// BrainStateListener observes `"idle" | "thinking"` and pending queue size transitions.
type BrainStateListener func(agentID, brain string, queued int)

// BrainStateSnapshot mirrors the return value of `getBrainState`.
type BrainStateSnapshot struct {
	Brain   string        `json:"brain"` // "idle" | "thinking"
	Queued  int           `json:"queued"`
	Failure *BrainFailure `json:"failure,omitempty"`
}

// ReplyFacts mirrors the minimal facts needed by `weigh` in `perception.ts`.
type ReplyFacts struct {
	About   string       // "" | "silence"
	Habit   Habit
	Weights ReplyWeights
	Again   AgainConfig
	Counts  ReplyCounts
}

// DecisionRequest carries assembled context for `EvaluateDecision`.
type DecisionRequest struct {
	AgentID       string
	Question      string // "wake_decision" | "attention_allocation"
	ActiveTask    *ActiveTaskRef
	BrainStatus   string // "idle" | "busy_thinking"
	BrainContext  string
	QueuedReview  bool
	CurrentSpeech *CurrentSpeech
	Incoming      []PendingItem
	PendingQueue  []PendingItem
}

// DecisionAnswer represents one choice or score returned by a decision model.
type DecisionAnswer struct {
	Type   string  // "choice" | "score"
	Choice string  // when Type == "choice"
	Score  float64 // when Type == "score"
}

// DecisionResult mirrors the outcome of `evaluateDecision` in `perception.ts`.
type DecisionResult struct {
	OK              bool
	Reason          string
	Answers         map[string]DecisionAnswer
	Reply           *ReplyFacts
	QuietIn         string
	LatencyAnchors  []float64
}

// PerceptionHooks holds optional runtime callbacks matching `PerceptionDeps` in `perception.ts`.
type PerceptionHooks struct {
	ModelsReady      func() bool
	Played           func(agentID string) bool
	Onstage          func(agentID string) bool
	IsSystemAgent    func(agentID string) bool
	Realtime         func(agentID string, item PendingItem) bool
	ClockSpeed       func() float64
	TaskLookup       func(agentID string) *ActiveTaskRef
	Confirm          func(agentID string, item PendingItem) (text string, ok bool)
	Adopted          func(d Delivery) (bool, error)
	EvaluateDecision func(ctx context.Context, req DecisionRequest) DecisionResult
	Warm             func(agentID, message string)
	Prepare          func(ctx context.Context, d Delivery) error
	TurnOver         func(agentID string)
	OnDecision       func(agentID string, d AttentionDecision, trace DecisionTrace, rec *DecisionRecord)
	GuidanceText     func(agentID, skillName string) string
	IdleCheckInText  func(agentID string) string
	Simulation       func() SimulationSettings
	Random           func() float64
	Logger           func(format string, args ...any)
}

// SetModelsReady installs the startup model-readiness gate (`models/ready.ts`, #291).
func (p *PerceptionEngine) SetModelsReady(fn func() bool) {
	p.mu.Lock()
	p.hooks.ModelsReady = fn
	p.mu.Unlock()
}

func (p *PerceptionEngine) SetHooks(h PerceptionHooks) {
	p.mu.Lock()
	p.hooks = h
	p.mu.Unlock()
}

// FormatSessionHeader mirrors `formatSessionHeader` in `context-engine/format.ts`.
func FormatSessionHeader(sessionKey string) string {
	parts := strings.Split(sessionKey, ":")
	if len(parts) >= 3 && parts[0] == "agent" {
		return strings.Join(parts[2:], ":")
	}
	return sessionKey
}

// CheckInKey mirrors `checkIn` in kazusa-ref `perception/perception.ts`.
func CheckInKey(agentID, taskID, endAtISO string) (id, sessionKey string) {
	return fmt.Sprintf("task-deadline:%s:%s", taskID, endAtISO), fmt.Sprintf("agent:%s:tasks", agentID)
}

// Unheard mirrors `unheard` in kazusa-ref `perception/perception.ts`.
func Unheard(ps PerceptionState, sessionKey string, timestamp int64) bool {
	conv := FormatSessionHeader(sessionKey)
	for _, entry := range ps.TunedOut {
		if entry.Conversation == conv && timestamp <= entry.At {
			return true
		}
	}
	return false
}

func formatSimTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("Mon 2006-01-02 15:04")
}

// FormatDeliveryMessageFull mirrors `formatDeliveryMessage` in kazusa-ref `perception/perception.ts`.
func FormatDeliveryMessageFull(bundle []PendingItem, simTimeMS int64, guidance string) string {
	var chatLines, silenceLines, sightingLines, checkIns []string
	for _, it := range bundle {
		switch {
		case it.IsChatLine():
			chatLines = append(chatLines, fmt.Sprintf("- [%s %s] (%s): %s",
				core.PersonLabel(it.SenderName, it.Sender),
				formatSimTime(it.Timestamp),
				FormatSessionHeader(it.SessionKey),
				it.Text,
			))
		case it.Silence != nil:
			silenceLines = append(silenceLines, fmt.Sprintf("- (%s): %s", FormatSessionHeader(it.SessionKey), it.Text))
		case it.Deadline == nil && !it.Idle && !strings.Contains(it.SessionKey, ":chat:"):
			sightingLines = append(sightingLines, fmt.Sprintf("- [%s] %s", formatSimTime(it.Timestamp), it.Text))
		case it.Deadline != nil:
			checkIns = append(checkIns, it.Text)
		}
	}
	for _, it := range bundle {
		if it.Idle {
			checkIns = append(checkIns, it.Text)
		}
	}
	var parts []string
	if len(chatLines) > 0 {
		parts = append(parts, strings.Join(chatLines, "\n"))
	}
	if len(silenceLines) > 0 {
		parts = append(parts, strings.Join(silenceLines, "\n"))
	}
	if len(sightingLines) > 0 {
		parts = append(parts, strings.Join(sightingLines, "\n"))
	}
	parts = append(parts, checkIns...)
	if guidance != "" {
		parts = append(parts, guidance)
	}
	return fmt.Sprintf("[%s]\n%s", formatSimTime(simTimeMS), strings.Join(parts, "\n\n"))
}

// DeliveryOf mirrors `deliveryOf` in `perception/perception.ts` with deterministic SHA-256 IDs.
func DeliveryOf(agentID string, bundle []PendingItem, mode string, simTimeMS, wallTimeMS int64, guidance *Guidance) Delivery {
	keys := make([]string, 0, len(bundle))
	ids := make([]string, 0, len(bundle))
	seenSess := make(map[string]bool)
	var sessionKeys []string
	for _, it := range bundle {
		keys = append(keys, it.Keys()...)
		ids = append(ids, it.ID)
		if it.Deadline == nil && strings.Contains(it.SessionKey, ":chat:") && !seenSess[it.SessionKey] {
			seenSess[it.SessionKey] = true
			sessionKeys = append(sessionKeys, it.SessionKey)
		}
	}
	sortedKeys := append([]string(nil), keys...)
	sort.Strings(sortedKeys)
	rawID, _ := json.Marshal([]any{agentID, sortedKeys})
	sum := sha256.Sum256(rawID)
	d := Delivery{
		ID:          hex.EncodeToString(sum[:]),
		AgentID:     agentID,
		Mode:        mode,
		IDs:         ids,
		Keys:        keys,
		SessionKeys: sessionKeys,
		CreatedAt:   wallTimeMS,
	}
	var gText string
	if guidance != nil && len(guidance.Names) > 0 {
		d.Guidance = append([]string(nil), guidance.Names...)
		gText = guidance.Text
	}
	d.Message = FormatDeliveryMessageFull(bundle, simTimeMS, gText)
	return d
}

// WeighDecision mirrors `weigh` in `perception/perception.ts`.
func WeighDecision(
	facts ReplyFacts,
	answers map[string]DecisionAnswer,
	task *ActiveTaskRef,
	item PendingItem,
	simNowMS int64,
) (AttentionDecision, DecisionTrace, bool) {
	scores := make(map[string]string, len(answers))
	noteMap := map[string]any{
		"chat":     FormatSessionHeader(item.SessionKey),
		"habit":    facts.Habit,
		"texts":    facts.Counts.Texts,
		"live":     facts.Counts.Live,
		"asleep":   facts.Counts.Asleep,
		"player":   facts.Counts.Player,
		"outsider": facts.Counts.Outsider,
	}
	if facts.Counts.HasAgo {
		noteMap["ago"] = facts.Counts.Ago
	}
	if facts.Counts.HasMinLeft {
		noteMap["minutesLeft"] = facts.Counts.MinutesLeft
	}
	if facts.Counts.Group != nil {
		noteMap["group"] = facts.Counts.Group
	}
	for k, a := range answers {
		if a.Type == "choice" {
			scores[k] = a.Choice
			noteMap[k] = a.Choice
		}
	}
	noteBytes, _ := json.Marshal(noteMap)
	baseTrace := DecisionTrace{Source: "model", Note: string(noteBytes)}

	if facts.About == "silence" {
		if item.Silence == nil {
			return AttentionDecision{}, DecisionTrace{}, false
		}
		minutes, ok := Patience(scores, facts.Habit, facts.Again, item.Silence.Looks)
		if !ok {
			baseTrace.Choice = "LEAVE_IT"
			return AttentionDecision{Action: AttentionIgnore}, baseTrace, true
		}
		busyHands := scores["free"] == "NO" || facts.Counts.Asleep
		due := item.Silence.Since + int64(math.Round(minutes*60_000))
		over := simNowMS
		if endMS, hasEnd := task.EndAtMS(); hasEnd {
			over = endMS
		}
		lookAt := due
		if busyHands {
			alt := simNowMS + FirstSilenceMS
			if over > simNowMS {
				alt = over
			}
			if alt > lookAt {
				lookAt = alt
			}
		}
		if lookAt > simNowMS {
			baseTrace.Choice = "WAIT"
			baseTrace.LookAt = &lookAt
			return AttentionDecision{Action: AttentionQueueNext}, baseTrace, true
		}
		baseTrace.Choice = "LOOK"
		return AttentionDecision{Action: AttentionSteer}, baseTrace, true
	}

	verdict, ok := WeighReply(scores, facts.Habit, facts.Counts, facts.Weights)
	if !ok {
		return AttentionDecision{}, DecisionTrace{}, false
	}
	real := scores["need"] == "ASK" || scores["need"] == "STUCK"
	owed := real ||
		(facts.Counts.Player && scores["need"] != "NOTHING") ||
		(facts.Counts.Outsider && facts.Counts.Group != nil && facts.Counts.Group.Named && verdict.When != "rest")
	baseTrace.Owed = owed

	switch verdict.When {
	case "rest":
		baseTrace.Choice = "REST"
		baseTrace.Rests = true
		if !real && !facts.Counts.Player && !facts.Counts.Outsider && scores["duty"] != "YES" {
			baseTrace.Closes = &CloseSpec{
				MS:    int64(math.Round(facts.Weights.Closed * 60_000)),
				Holds: facts.Weights.Holds,
			}
		}
		return AttentionDecision{Action: AttentionIgnore}, baseTrace, true
	case "break":
		baseTrace.Choice = "BREAK"
		if endMS, hasEnd := task.EndAtMS(); hasEnd && endMS > simNowMS {
			return AttentionDecision{Action: AttentionDefer}, baseTrace, true
		}
		return AttentionDecision{Action: AttentionSteer}, baseTrace, true
	case "now", "later":
		baseTrace.Choice = strings.ToUpper(verdict.When)
		return AttentionDecision{
			Action:  AttentionSteer,
			DelayMS: int64(math.Round(verdict.Minutes * 60_000)),
		}, baseTrace, true
	default:
		return AttentionDecision{}, DecisionTrace{}, false
	}
}

func (p *PerceptionEngine) clockSpeed() float64 {
	if p.hooks.ClockSpeed != nil {
		return p.hooks.ClockSpeed()
	}
	return 1
}

func (p *PerceptionEngine) isSystemAgent(agentID string) bool {
	return p.hooks.IsSystemAgent != nil && p.hooks.IsSystemAgent(agentID)
}

func (p *PerceptionEngine) lookupTask(agentID string) *ActiveTaskRef {
	if p.hooks.TaskLookup != nil {
		return p.hooks.TaskLookup(agentID)
	}
	return nil
}

func (p *PerceptionEngine) notifyBrainState(agentID, brain string, queued int) {
	p.mu.Lock()
	listeners := append([]BrainStateListener(nil), p.brainStateListeners...)
	p.mu.Unlock()
	for _, fn := range listeners {
		fn(agentID, brain, queued)
	}
}

// OnBrainStateChange subscribes to brain state transitions and returns an unsubscribe func.
func (p *PerceptionEngine) OnBrainStateChange(fn BrainStateListener) func() {
	p.mu.Lock()
	p.brainStateListeners = append(p.brainStateListeners, fn)
	idx := len(p.brainStateListeners) - 1
	p.mu.Unlock()
	return func() {
		p.mu.Lock()
		if idx < len(p.brainStateListeners) {
			p.brainStateListeners[idx] = nil
		}
		p.mu.Unlock()
	}
}

// GetBrainState mirrors `getBrainState` in `perception/perception.ts`.
func (p *PerceptionEngine) GetBrainState(agentID string) BrainStateSnapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	brain := "idle"
	if ps.CurrentRunID != "" || ps.Active != nil {
		brain = "thinking"
	}
	return BrainStateSnapshot{
		Brain:   brain,
		Queued:  len(ps.Pending),
		Failure: ps.LastFailure,
	}
}

// Attending captures the prompt text currently processed by the character's brain.
func (p *PerceptionEngine) Attending(agentID, text string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	maxChars := p.cfg.MaxBatchChars
	if maxChars > 0 && len(text) > maxChars {
		text = text[len(text)-maxChars:]
	}
	ps.BrainContext = text
	_ = SavePerceptionState(p.store, agentID, ps)
}

// CheckIn queues an idle check-in unless the character's activity is still running.
func (p *PerceptionEngine) CheckIn(agentID string) bool {
	task := p.lookupTask(agentID)
	simNow := p.simNowMS()
	if endMS, ok := task.EndAtMS(); ok && endMS > simNow {
		return false
	}
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	var waiting *PendingItem
	for i := range ps.Pending {
		if ps.Pending[i].Idle && !ps.Pending[i].Resume {
			cp := ps.Pending[i]
			waiting = &cp
			break
		}
	}
	p.mu.Unlock()

	id := fmt.Sprintf("task-idle:%s:%d", agentID, simNow)
	text := "You have finished what you were doing. Decide what to do next."
	if p.hooks.IdleCheckInText != nil {
		if custom := p.hooks.IdleCheckInText(agentID); custom != "" {
			text = custom
		}
	}
	ts := simNow
	if waiting != nil {
		id = waiting.ID
		text = waiting.Text
		ts = waiting.Timestamp
	}
	p.Receive(agentID, PendingItem{
		ID:         id,
		SessionKey: "agent:" + agentID + ":tasks",
		Sender:     "kazusa:taskman",
		Text:       text,
		Idle:       true,
		Timestamp:  ts,
	})
	if waiting != nil {
		p.DrainState(agentID)
	}
	return true
}

// Speaking cancels waiting steer deliveries when the character starts typing/speaking.
func (p *PerceptionEngine) Speaking(agentID string) {
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	var kept []Delivery
	var cancels []func()
	for _, d := range ps.Deliveries {
		if d.Mode == "steer" {
			if fn, ok := p.steerCancels[d.ID]; ok {
				cancels = append(cancels, fn)
				delete(p.steerCancels, d.ID)
			}
			continue
		}
		kept = append(kept, d)
	}
	if len(kept) != len(ps.Deliveries) {
		ps.Deliveries = kept
		_ = SavePerceptionState(p.store, agentID, ps)
	}
	p.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// OnScreen returns chat lines in the conversation the character is actively typing into.
func (p *PerceptionEngine) OnScreen(agentID string, items []PendingItem) []PendingItem {
	if p.speech == nil {
		return nil
	}
	cur := p.speech.Current(agentID)
	if cur == nil || cur.SessionKey == "" {
		return nil
	}
	chat := FormatSessionHeader(cur.SessionKey)
	if strings.HasPrefix(chat, "chat:huddle:") {
		return nil
	}
	var out []PendingItem
	for _, it := range items {
		if it.IsChatLine() && !it.IsHuddle() && FormatSessionHeader(it.SessionKey) == chat {
			out = append(out, it)
		}
	}
	return out
}

// Unfinished reports whether the sender of any non-huddle chat line is still typing.
func (p *PerceptionEngine) Unfinished(agentID string, items []PendingItem) bool {
	if p.speech == nil {
		return false
	}
	for _, it := range items {
		if it.IsChatLine() && !it.IsHuddle() && p.speech.PeerTyping(agentID, it.SessionKey) {
			return true
		}
	}
	return false
}

// Held reports whether an item is being held briefly for the rest of its sender's burst.
func (p *PerceptionEngine) Held(agentID string, item PendingItem, nowMS int64) bool {
	if item.HeldAt == 0 {
		return false
	}
	waited := nowMS - item.HeldAt
	return waited < HoldSettleMS || (waited < BurstWindowMS && p.Unfinished(agentID, []PendingItem{item}))
}

// IsReady reports whether an approved stimulus's delay or deferred activity has elapsed.
func (p *PerceptionEngine) IsReady(item PendingItem, task *ActiveTaskRef, nowMS int64) bool {
	if item.Timestamp > nowMS {
		return false
	}
	if item.Until == nil {
		return true
	}
	if item.Until.NotBefore > 0 && item.Until.NotBefore <= nowMS {
		return true
	}
	if item.Until.TaskID == "" {
		return item.Until.NotBefore == 0
	}
	if task == nil || task.ID != item.Until.TaskID {
		return true
	}
	endMS, ok := task.EndAtMS()
	return !ok || endMS <= nowMS
}

// ArmReadiness schedules a speed-aware timer to re-drain once the earliest item becomes due.
func (p *PerceptionEngine) ArmReadiness(agentID string, items []PendingItem, at *int64) {
	p.mu.Lock()
	if prev, ok := p.readinessTimers[agentID]; ok {
		prev.Stop()
		delete(p.readinessTimers, agentID)
	}
	if p.disposed {
		p.mu.Unlock()
		return
	}
	nowSim := p.simNowMS()
	speed := p.clockSpeed()
	earliest := int64(0)
	has := false
	consider := func(ts int64) {
		if !has || ts < earliest {
			earliest = ts
			has = true
		}
	}
	for _, it := range items {
		if it.Until != nil && it.Until.NotBefore > 0 {
			consider(it.Until.NotBefore)
		}
		if it.Timestamp > nowSim {
			consider(it.Timestamp)
		}
	}
	if at != nil {
		consider(*at)
	}
	if !has {
		p.mu.Unlock()
		return
	}
	waitMS := p.cfg.ReadinessPollMS
	if waitMS <= 0 {
		waitMS = 30_000
	}
	if speed > 0 {
		scaled := int64(math.Ceil(float64(earliest-nowSim) / speed))
		if scaled < 0 {
			scaled = 0
		}
		if scaled < waitMS {
			waitMS = scaled
		}
	}
	p.readinessTimers[agentID] = time.AfterFunc(time.Duration(waitMS)*time.Millisecond, func() {
		p.mu.Lock()
		delete(p.readinessTimers, agentID)
		disposed := p.disposed
		p.mu.Unlock()
		if !disposed {
			p.DrainState(agentID)
		}
	})
	p.mu.Unlock()
}

// HoldBackAt enforces the `LetGo` window, never holding back when a person or real need is owed newer than spokeAt.
func (p *PerceptionEngine) HoldBackAt(agentID, sessionKey string, spokeAt *int64) bool {
	chat := FormatSessionHeader(sessionKey)
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	left, ok := ps.LetGo[chat]
	if !ok || left.Until <= p.simNowMS() || left.Holds <= 0 {
		p.mu.Unlock()
		return false
	}
	if ps.Owed != nil {
		if owed, hasOwed := ps.Owed[chat]; hasOwed && (spokeAt == nil || *spokeAt < owed) {
			p.mu.Unlock()
			return false
		}
	}
	left.Holds--
	ps.LetGo[chat] = left
	_ = SavePerceptionState(p.store, agentID, ps)
	logFn := p.hooks.Logger
	p.mu.Unlock()
	if logFn != nil {
		logFn("perception: held back a send from %s to %s (%d left)", agentID, chat, left.Holds)
	}
	return true
}

// StopFollowing removes the character from a tuned-out conversation and drops unheard non-custody lines.
func (p *PerceptionEngine) StopFollowing(agentID string, ps *PerceptionState, bundle []PendingItem, conversation string) []PendingItem {
	convs := p.convs
	if convs == nil {
		return bundle
	}
	p.mu.Unlock()
	tunedOK := convs.TuneOut(agentID, conversation)
	p.mu.Lock()
	if !tunedOK {
		return bundle
	}
	*ps = LoadPerceptionState(p.store, agentID)
	now := p.simNowMS()
	tuned := make([]TunedOutEntry, 0, len(ps.TunedOut)+1)
	for _, e := range ps.TunedOut {
		if e.Conversation != conversation {
			tuned = append(tuned, e)
		}
	}
	tuned = append(tuned, TunedOutEntry{Conversation: conversation, At: now})
	if len(tuned) > 8 {
		tuned = tuned[len(tuned)-8:]
	}
	ps.TunedOut = tuned

	cust := InCustody(*ps)
	gone := make(map[string]bool)
	markGone := func(items []PendingItem) {
		for _, it := range items {
			if !Unheard(*ps, it.SessionKey, it.Timestamp) {
				continue
			}
			ks := it.Keys()
			inC := false
			for _, k := range ks {
				if cust[k] {
					inC = true
					break
				}
			}
			if !inC {
				for _, k := range ks {
					gone[k] = true
				}
			}
		}
	}
	markGone(bundle)
	markGone(ps.Pending)

	newPending := make([]PendingItem, 0, len(ps.Pending))
	for _, it := range ps.Pending {
		if !gone[StimulusKeySHA256(it.SessionKey, it.ID)] {
			newPending = append(newPending, it)
		}
	}
	ps.Pending = newPending

	out := make([]PendingItem, 0, len(bundle))
	for _, it := range bundle {
		if !gone[StimulusKeySHA256(it.SessionKey, it.ID)] {
			out = append(out, it)
		}
	}
	return out
}

// Recover reconciles interrupted handoffs at startup, dropping offstage foreseen items and clearing transient state.
func (p *PerceptionEngine) Recover() {
	agentIDs := p.store.ListAgentIDs("perception")
	var read []Delivery
	for _, agentID := range agentIDs {
		p.mu.Lock()
		ps := LoadPerceptionState(p.store, agentID)
		if p.hooks.Onstage != nil && !p.hooks.Onstage(agentID) {
			kept := make([]PendingItem, 0, len(ps.Pending))
			for _, it := range ps.Pending {
				if !it.Foreseen {
					kept = append(kept, it)
				}
			}
			ps.Pending = kept
		}
		deliveriesCopy := append([]Delivery(nil), ps.Deliveries...)
		adoptedFn := p.hooks.Adopted
		p.mu.Unlock()

		var doneIDs map[string]bool
		var remainIDs map[string]bool
		if len(deliveriesCopy) > 0 && adoptedFn != nil {
			doneIDs = make(map[string]bool)
			remainIDs = make(map[string]bool)
			for _, d := range deliveriesCopy {
				done, err := adoptedFn(d)
				if err != nil {
					remainIDs[d.ID] = true
					continue
				}
				if done {
					doneIDs[d.ID] = true
					read = append(read, d)
				}
			}
		}

		p.mu.Lock()
		ps = LoadPerceptionState(p.store, agentID)
		if p.hooks.Onstage != nil && !p.hooks.Onstage(agentID) {
			kept := make([]PendingItem, 0, len(ps.Pending))
			for _, it := range ps.Pending {
				if !it.Foreseen {
					kept = append(kept, it)
				}
			}
			ps.Pending = kept
		}
		if adoptedFn != nil && (len(doneIDs) > 0 || len(remainIDs) > 0) {
			var remain []Delivery
			keySet := make(map[string]bool)
			for _, d := range ps.Deliveries {
				if remainIDs[d.ID] {
					remain = append(remain, d)
				} else if doneIDs[d.ID] {
					for _, k := range d.Keys {
						keySet[k] = true
					}
				}
			}
			if len(keySet) > 0 {
				kept := make([]PendingItem, 0, len(ps.Pending))
				for _, it := range ps.Pending {
					if !keySet[StimulusKeySHA256(it.SessionKey, it.ID)] {
						kept = append(kept, it)
					}
				}
				ps.Pending = kept
			}
			ps.Deliveries = remain
			if len(ps.Deliveries) == 0 {
				ps.Stopped = false
			}
		}
		if len(ps.Deliveries) > 0 {
			ps.Stopped = true
		}
		ps.CurrentRunID = ""
		ps.Active = nil
		ps.BrainContext = ""
		ps.Guidance = nil
		ps.BrainKeys = nil
		ps.BrainChats = nil
		ps.Carried = nil
		_ = SavePerceptionState(p.store, agentID, ps)
		p.mu.Unlock()
	}
	for _, d := range read {
		p.notifyRead(d.AgentID, d.Keys, d.SessionKeys)
	}
}

// Resume drains every non-stopped agent that still has pending items (called when clock unpauses).
func (p *PerceptionEngine) Resume() {
	for _, agentID := range p.store.ListAgentIDs("perception") {
		p.mu.Lock()
		ps := LoadPerceptionState(p.store, agentID)
		should := len(ps.Pending) > 0 && !ps.Stopped
		p.mu.Unlock()
		if should {
			_ = p.Drain(agentID)
		}
	}
}

// Settle reconciles a single unconfirmed delivery against Adopted and re-drains.
func (p *PerceptionEngine) Settle(failed Delivery) {
	if p.hooks.Adopted == nil {
		return
	}
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, failed.AgentID)
	idx := -1
	for i, d := range ps.Deliveries {
		if d.ID == failed.ID && d.Mode == failed.Mode && d.Message == failed.Message {
			idx = i
			break
		}
	}
	if idx < 0 {
		p.mu.Unlock()
		return
	}
	target := ps.Deliveries[idx]
	adoptedFn := p.hooks.Adopted
	turnOver := p.hooks.TurnOver
	retryMS := p.cfg.HandoffRetryMS
	if retryMS <= 0 {
		retryMS = 30_000
	}
	p.mu.Unlock()

	done, err := adoptedFn(target)
	if err != nil {
		if p.hooks.Logger != nil {
			p.hooks.Logger("perception settle adopted error for %s: %v", failed.AgentID, err)
		}
		time.AfterFunc(time.Duration(retryMS)*time.Millisecond, func() {
			p.Settle(failed)
		})
		return
	}

	var read *Delivery
	p.mu.Lock()
	ps = LoadPerceptionState(p.store, failed.AgentID)
	idx = -1
	for i, d := range ps.Deliveries {
		if d.ID == failed.ID && d.Mode == failed.Mode && d.Message == failed.Message {
			idx = i
			break
		}
	}
	if idx >= 0 {
		d := ps.Deliveries[idx]
		if done {
			cp := d
			read = &cp
			keySet := make(map[string]bool, len(d.Keys))
			for _, k := range d.Keys {
				keySet[k] = true
			}
			kept := make([]PendingItem, 0, len(ps.Pending))
			for _, it := range ps.Pending {
				if !keySet[StimulusKeySHA256(it.SessionKey, it.ID)] {
					kept = append(kept, it)
				}
			}
			ps.Pending = kept
		}
		ps.Deliveries = append(ps.Deliveries[:idx], ps.Deliveries[idx+1:]...)
		if len(ps.Deliveries) == 0 {
			ps.Stopped = false
		}
		_ = SavePerceptionState(p.store, failed.AgentID, ps)
	}
	p.mu.Unlock()

	if !done && target.Mode == "followup" && turnOver != nil {
		turnOver(failed.AgentID)
	}
	if read != nil {
		p.notifyRead(read.AgentID, read.Keys, read.SessionKeys)
	}
	_ = p.Drain(failed.AgentID)
}

func (p *PerceptionEngine) notifyRead(agentID string, keys, sessionKeys []string) {
	p.mu.Lock()
	listeners := append([]func(string, []string, []string){}, p.onRead...)
	p.mu.Unlock()
	for _, fn := range listeners {
		fn(agentID, keys, sessionKeys)
	}
}

// ChooseGuidance picks `task-lifecycle` guidance when the character has no active task.
func (p *PerceptionEngine) ChooseGuidance(agentID string, ps PerceptionState, mode string) *Guidance {
	if p.isSystemAgent(agentID) {
		return nil
	}
	now := p.simNowMS()
	task := p.lookupTask(agentID)
	endMS, hasEnd := task.EndAtMS()
	needsActivity := task == nil || (hasEnd && endMS <= now)
	if !needsActivity {
		return nil
	}
	given := make(map[string]bool)
	if mode == "steer" {
		for _, n := range ps.Guidance {
			given[n] = true
		}
		for _, d := range ps.Deliveries {
			for _, n := range d.Guidance {
				given[n] = true
			}
		}
		for _, c := range ps.Carried {
			for _, n := range c.Guidance {
				given[n] = true
			}
		}
	}
	if given[GuidanceLifecycle] {
		return nil
	}
	text := ""
	if p.hooks.GuidanceText != nil {
		text = p.hooks.GuidanceText(agentID, GuidanceLifecycle)
	}
	return &Guidance{Names: []string{GuidanceLifecycle}, Text: text}
}

// Carry hands a steer delivery to an in-flight speech send so it lands at the next tool boundary.
func (p *PerceptionEngine) Carry(agentID string, ps *PerceptionState, bundle []PendingItem, guidance *Guidance) bool {
	if p.speech == nil || len(bundle) == 0 {
		return false
	}
	d := DeliveryOf(agentID, bundle, "steer", p.simNowMS(), p.wallNowMS(), guidance)
	allPause := true
	for _, it := range bundle {
		if !it.AtPause {
			allPause = false
			break
		}
	}
	if !p.speech.Interrupt(agentID, &SpeechHandoff{Message: d.Message, AtPause: allPause}) {
		return false
	}
	ps.Carried = append(ps.Carried, d)
	return true
}

// CarryOne acquires p.mu, loads state, carries a single steer stimulus into ps.Carried, and persists.
func (p *PerceptionEngine) CarryOne(agentID string, item PendingItem) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	ps := LoadPerceptionState(p.store, agentID)
	guidance := p.ChooseGuidance(agentID, ps, "steer")
	if !p.Carry(agentID, &ps, []PendingItem{item}, guidance) {
		return false
	}
	_ = SavePerceptionState(p.store, agentID, ps)
	return true
}

// Thinking marks carried deliveries as shown to the model and emits read notifications.
func (p *PerceptionEngine) Thinking(agentID string) {
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	var shown []Delivery
	for i := range ps.Carried {
		if !ps.Carried[i].Shown {
			ps.Carried[i].Shown = true
			shown = append(shown, ps.Carried[i])
		}
	}
	if len(shown) > 0 {
		_ = SavePerceptionState(p.store, agentID, ps)
	}
	p.mu.Unlock()
	for _, d := range shown {
		p.notifyRead(d.AgentID, d.Keys, d.SessionKeys)
	}
}

// Thought adopts carried deliveries once a model call completes.
func (p *PerceptionEngine) Thought(agentID string) {
	p.mu.Lock()
	ps := LoadPerceptionState(p.store, agentID)
	var unread []Delivery
	if len(ps.Carried) > 0 {
		for _, d := range ps.Carried {
			p.Adopt(&ps, d)
			if !d.Shown {
				unread = append(unread, d)
			}
		}
		ps.Carried = nil
		_ = SavePerceptionState(p.store, agentID, ps)
	}
	p.mu.Unlock()
	for _, d := range unread {
		p.notifyRead(d.AgentID, d.Keys, d.SessionKeys)
	}
}

// Adopt moves a delivery out of pending/deliveries into the active brain context.
func (p *PerceptionEngine) Adopt(ps *PerceptionState, d Delivery) {
	keySet := make(map[string]bool, len(d.Keys))
	for _, k := range d.Keys {
		keySet[k] = true
	}
	kept := make([]PendingItem, 0, len(ps.Pending))
	for _, it := range ps.Pending {
		if !keySet[StimulusKeySHA256(it.SessionKey, it.ID)] {
			kept = append(kept, it)
		}
	}
	ps.Pending = kept
	if len(ps.Deliveries) > 0 {
		del := make([]Delivery, 0, len(ps.Deliveries))
		for _, cur := range ps.Deliveries {
			if cur.ID != d.ID {
				del = append(del, cur)
			}
		}
		ps.Deliveries = del
	}
	if ps.CurrentRunID == "" {
		ps.CurrentRunID = "external"
	}
	steer := d.Mode == "steer"
	if !steer {
		ps.TurnAt = p.simNowMS()
	}
	gSet := make(map[string]bool)
	var guidance []string
	if steer {
		for _, n := range ps.Guidance {
			if !gSet[n] {
				gSet[n] = true
				guidance = append(guidance, n)
			}
		}
	}
	for _, n := range d.Guidance {
		if !gSet[n] {
			gSet[n] = true
			guidance = append(guidance, n)
		}
	}
	ps.Guidance = guidance
	if steer {
		ps.BrainKeys = append(ps.BrainKeys, d.Keys...)
	} else {
		ps.BrainKeys = append([]string(nil), d.Keys...)
	}
	cSet := make(map[string]bool)
	var chats []string
	if steer {
		for _, c := range ps.BrainChats {
			if !cSet[c] {
				cSet[c] = true
				chats = append(chats, c)
			}
		}
	}
	for _, c := range d.SessionKeys {
		if !cSet[c] {
			cSet[c] = true
			chats = append(chats, c)
		}
	}
	ps.BrainChats = chats
	ctxText := d.Message
	if steer && ps.BrainContext != "" {
		ctxText = ps.BrainContext + "\n" + d.Message
	}
	if maxChars := p.cfg.MaxBatchChars; maxChars > 0 && len(ctxText) > maxChars {
		ctxText = ctxText[len(ctxText)-maxChars:]
	}
	ps.BrainContext = ctxText
}

// Reserve persists a delivery, clears `letGo` for handed-over chats, schedules `NextSilenceLook`,
// and triggers `Warm`/`Prepare`/`slots.Dispatch` for followup turns.
func (p *PerceptionEngine) Reserve(agentID string, ps *PerceptionState, bundle []PendingItem, mode string) Delivery {
	guidance := p.ChooseGuidance(agentID, *ps, mode)
	simNow := p.simNowMS()
	d := DeliveryOf(agentID, bundle, mode, simNow, p.wallNowMS(), guidance)
	if mode == "followup" {
		warmFn := p.hooks.Warm
		if warmFn != nil {
			go warmFn(agentID, d.Message)
		}
		if p.hooks.Prepare != nil {
			lctx := p.lifetimeCtx
			if lctx == nil {
				lctx = context.Background()
			}
			go func() { _ = p.hooks.Prepare(lctx, d) }()
		}
		p.slots.Dispatch(agentID)
	} else if mode == "steer" {
		baseCtx := p.lifetimeCtx
		if baseCtx == nil {
			baseCtx = context.Background()
		}
		_, cancel := context.WithCancel(baseCtx)
		p.steerCancels[d.ID] = cancel
	}
	ps.Deliveries = append(ps.Deliveries, d)
	for _, it := range bundle {
		delete(ps.LetGo, FormatSessionHeader(it.SessionKey))
		if it.Silence != nil {
			later := NextSilenceLook(it, simNow)
			laterKey := StimulusKeySHA256(later.SessionKey, later.ID)
			filtered := make([]PendingItem, 0, len(ps.Pending)+1)
			for _, existing := range ps.Pending {
				if StimulusKeySHA256(existing.SessionKey, existing.ID) != laterKey {
					filtered = append(filtered, existing)
				}
			}
			ps.Pending = append(filtered, later)
		}
	}
	_ = SavePerceptionState(p.store, agentID, *ps)
	return d
}

// Classify mirrors `classify` in kazusa-ref `perception/perception.ts`.
func (p *PerceptionEngine) Classify(
	ctx context.Context,
	agentID string,
	ps PerceptionState,
	task *ActiveTaskRef,
	bundle []PendingItem,
	busy bool,
	queuedReview bool,
) (AttentionDecision, DecisionTrace) {
	allGroup := len(bundle) > 0
	hasSilence := false
	for _, it := range bundle {
		if !strings.Contains(it.SessionKey, ":chat:group:") {
			allGroup = false
		}
		if it.Silence != nil {
			hasSilence = true
		}
	}
	fallback := AttentionQueueNext
	if allGroup {
		fallback = AttentionDefer
	}
	admit := func(note string) (AttentionDecision, DecisionTrace) {
		act := fallback
		if hasSilence {
			act = AttentionIgnore
		}
		return AttentionDecision{Action: act}, DecisionTrace{Source: "fallback", Note: note}
	}
	if p.hooks.EvaluateDecision == nil {
		return admit("no decision runtime")
	}
	timeoutMS := p.cfg.DecisionTimeoutMS
	if timeoutMS <= 0 {
		timeoutMS = 30_000
	}
	dctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()

	question := "wake_decision"
	status := "idle"
	if busy {
		question = "attention_allocation"
		status = "busy_thinking"
	}
	var speech *CurrentSpeech
	if busy && p.speech != nil {
		speech = p.speech.Current(agentID)
	}
	var queue []PendingItem
	bundleKeys := make(map[string]bool, len(bundle))
	for _, it := range bundle {
		bundleKeys[StimulusKeySHA256(it.SessionKey, it.ID)] = true
	}
	// Match perception/perception.ts:2228-2231: only items with Action != "" or present in Deliveries.
	delKeys := make(map[string]bool)
	for _, d := range ps.Deliveries {
		for _, k := range d.Keys {
			delKeys[k] = true
		}
	}
	for _, it := range ps.Pending {
		k := StimulusKeySHA256(it.SessionKey, it.ID)
		if !bundleKeys[k] && (it.Action != "" || delKeys[k]) {
			queue = append(queue, it)
		}
	}
	if len(queue) > 16 {
		queue = queue[len(queue)-16:]
	}
	res := p.hooks.EvaluateDecision(dctx, DecisionRequest{
		AgentID:       agentID,
		Question:      question,
		ActiveTask:    task,
		BrainStatus:   status,
		BrainContext:  ps.BrainContext,
		QueuedReview:  queuedReview,
		CurrentSpeech: speech,
		Incoming:      bundle,
		PendingQueue:  queue,
	})
	if dctx.Err() != nil {
		return admit(dctx.Err().Error())
	}

	var about PendingItem
	if len(bundle) > 0 {
		about = bundle[0]
		for _, it := range bundle {
			if it.Silence != nil {
				about = it
				break
			}
		}
	}

	var dec AttentionDecision
	var trace DecisionTrace
	if res.Reply != nil {
		if !res.OK {
			return admit("decision unavailable: " + res.Reason)
		}
		var ok bool
		dec, trace, ok = WeighDecision(*res.Reply, res.Answers, task, about, p.simNowMS())
		if !ok {
			return admit("unusable scores")
		}
	} else {
		if !res.OK {
			return admit("decision unavailable: " + res.Reason)
		}
		ans, ok := res.Answers[question]
		if !ok || ans.Type != "choice" {
			return admit("no choice answer to " + question)
		}
		trace = DecisionTrace{Source: "model", Choice: ans.Choice}
		switch ans.Choice {
		case "IGNORE":
			dec = AttentionDecision{Action: AttentionIgnore}
		case "DEFER":
			dec = AttentionDecision{Action: AttentionDefer}
		case "QUEUE_NEXT":
			if !busy {
				return admit("unusable answer QUEUE_NEXT to " + question)
			}
			dec = AttentionDecision{Action: AttentionQueueNext}
		case "STEER":
			if !busy {
				return admit("unusable answer STEER to " + question)
			}
			dec = AttentionDecision{Action: AttentionSteer}
		case "WAKE":
			if busy {
				return admit("unusable answer WAKE to " + question)
			}
			if queuedReview {
				dec = AttentionDecision{Action: AttentionSteer}
			} else if lat, hasLat := res.Answers["response_latency"]; hasLat && lat.Type == "score" {
				s := lat.Score
				trace.LatencyScore = &s
				dec = AttentionDecision{
					Action:  AttentionSteer,
					DelayMS: LatencyMS(lat.Score, res.LatencyAnchors, p.hooks.Random),
				}
			} else {
				return admit("unusable answer WAKE to " + question)
			}
		default:
			return admit("unusable answer " + ans.Choice + " to " + question)
		}
	}

	if res.QuietIn != "" {
		if fol, ok := res.Answers["still_following"]; ok && fol.Type == "choice" && fol.Choice == "TUNED_OUT" {
			wholly := len(bundle) > 0
			for _, it := range bundle {
				if FormatSessionHeader(it.SessionKey) != res.QuietIn {
					wholly = false
					break
				}
			}
			if !(wholly && dec.Action == AttentionSteer) {
				trace.TunedOut = res.QuietIn
			}
		}
	}
	return dec, trace
}

// DrainState is a full Go port of `drainState` in kazusa-ref `perception/perception.ts`.
// It returns a reserved Delivery ready to dispatch, or nil when nothing is ready yet.
func (p *PerceptionEngine) DrainState(agentID string) *Delivery {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disposed {
		return nil
	}
	ps := LoadPerceptionState(p.store, agentID)
	for !ps.Stopped {
		if p.hooks.Played != nil && p.hooks.Played(agentID) {
			seen := clearForLocked(&ps, p.simNowMS())
			_ = SavePerceptionState(p.store, agentID, ps)
			if len(seen) > 0 {
				var ks, ss []string
				for _, it := range seen {
					ks = append(ks, it.Keys()...)
					ss = append(ss, it.SessionKey)
				}
				go p.notifyRead(agentID, ks, ss)
			}
			return nil
		}
		// Match #291 (`perception/perception.ts:1544`): wait until model catalog is read (console included).
		if p.hooks.ModelsReady != nil && !p.hooks.ModelsReady() {
			return nil
		}
		sys := p.isSystemAgent(agentID)
		if p.clockSpeed() <= 0 && !sys {
			return nil
		}
		if p.hooks.Onstage != nil && !p.hooks.Onstage(agentID) {
			return nil
		}
		task := p.lookupTask(agentID)
		taskID, taskEndISO := "", ""
		var taskEndMS int64
		if task != nil {
			taskID = task.ID
			taskEndISO = task.EndAt
			taskEndMS, _ = task.EndAtMS()
		}
		now := p.simNowMS()
		reserved := InCustody(ps)

		filtered := make([]PendingItem, 0, len(ps.Pending))
		for _, it := range ps.Pending {
			if reserved[StimulusKeySHA256(it.SessionKey, it.ID)] || IsCurrentStimulus(it, taskID, taskEndISO, taskEndMS, now) {
				filtered = append(filtered, it)
			}
		}
		ps.Pending = filtered

		moot := MootChatter(ps.Pending, reserved, now, p.cfg.StaleChatterMS)
		if len(moot) > 0 {
			mootSet := make(map[string]bool, len(moot))
			for _, it := range moot {
				for _, k := range it.Keys() {
					mootSet[k] = true
				}
			}
			kept := make([]PendingItem, 0, len(ps.Pending))
			for _, it := range ps.Pending {
				if !mootSet[StimulusKeySHA256(it.SessionKey, it.ID)] {
					kept = append(kept, it)
				}
			}
			ps.Pending = kept
		}

		available := make([]PendingItem, 0, len(ps.Pending))
		for _, it := range ps.Pending {
			if !reserved[StimulusKeySHA256(it.SessionKey, it.ID)] {
				available = append(available, it)
			}
		}
		busy := ps.CurrentRunID != "" || ps.Active != nil || len(ps.Deliveries) > 0

		var unjudged, looking []PendingItem
		for _, it := range available {
			if it.Action == "" && it.Timestamp <= now && ((busy && it.Silence == nil) || (!busy && !p.Held(agentID, it, now))) {
				unjudged = append(unjudged, it)
			}
			if it.Silence != nil && it.Action != "" && !it.Foreseen {
				looking = append(looking, it)
			}
		}
		happened := batchCap(unjudged, p.cfg.MaxBatchSize, p.cfg.MaxBatchChars)

		if p.hooks.Confirm != nil {
			confirmFn := p.hooks.Confirm
			unconfirmed := make(map[string]bool)
			checkConfirm := func(items []PendingItem) {
				for i := range items {
					it := items[i]
					if !it.Foreseen && it.Silence == nil {
						continue
					}
					p.mu.Unlock()
					text, ok := confirmFn(agentID, it)
					p.mu.Lock()
					if ok {
						items[i].Text = text
						items[i].Foreseen = false
						ik := StimulusKeySHA256(it.SessionKey, it.ID)
						for j := range ps.Pending {
							if StimulusKeySHA256(ps.Pending[j].SessionKey, ps.Pending[j].ID) == ik {
								ps.Pending[j].Text = text
								ps.Pending[j].Foreseen = false
							}
						}
						for j := range unjudged {
							if StimulusKeySHA256(unjudged[j].SessionKey, unjudged[j].ID) == ik {
								unjudged[j].Text = text
								unjudged[j].Foreseen = false
							}
						}
						for j := range available {
							if StimulusKeySHA256(available[j].SessionKey, available[j].ID) == ik {
								available[j].Text = text
								available[j].Foreseen = false
							}
						}
					} else {
						unconfirmed[StimulusKeySHA256(it.SessionKey, it.ID)] = true
					}
				}
			}
			checkConfirm(happened)
			checkConfirm(looking)
			if len(unconfirmed) > 0 {
				kept := make([]PendingItem, 0, len(ps.Pending))
				for _, it := range ps.Pending {
					if !unconfirmed[StimulusKeySHA256(it.SessionKey, it.ID)] {
						kept = append(kept, it)
					}
				}
				ps.Pending = kept
				_ = SavePerceptionState(p.store, agentID, ps)
				continue
			}
		}

		// Match perception/perception.ts:1600-1606 & 1990-2040: pace slowed characters before scoring.
		if !sys && p.paceLocked(agentID, &ps, task, available, now) {
			_ = SavePerceptionState(p.store, agentID, ps)
			continue
		}

		scored := false
		if !sys {
			for _, it := range unjudged {
				if it.IsScored() {
					scored = true
					break
				}
			}
			if !scored {
				for _, it := range available {
					if it.ReviewAfterRun && it.IsScored() {
						scored = true
						break
					}
				}
			}
		}
		if scored && busy {
			typing := p.OnScreen(agentID, unjudged)
			typingSet := make(map[string]bool, len(typing))
			for _, it := range typing {
				typingSet[StimulusKeySHA256(it.SessionKey, it.ID)] = true
			}
			parkedAny := false
			for i := range ps.Pending {
				it := &ps.Pending[i]
				if it.Action == "" && it.Timestamp <= now && it.Silence == nil && it.IsScored() && !typingSet[StimulusKeySHA256(it.SessionKey, it.ID)] {
					it.Action = "QUEUE_NEXT"
					it.ReviewAfterRun = true
					parkedAny = true
				}
			}
			if parkedAny {
				_ = SavePerceptionState(p.store, agentID, ps)
				continue
			}
		}

		var reviewed []PendingItem
		if !busy {
			for _, it := range available {
				if it.ReviewAfterRun && it.Timestamp <= now && !p.Held(agentID, it, now) && p.IsReady(it, task, now) {
					reviewed = append(reviewed, it)
				}
			}
		}
		queuedReview := len(reviewed) > 0
		var review []PendingItem
		if queuedReview {
			combined := append(append([]PendingItem(nil), reviewed...), happened...)
			review = batchCap(combined, p.cfg.MaxBatchSize, p.cfg.MaxBatchChars)
		}

		midTurn := busy && !queuedReview && !sys
		var typedInto []PendingItem
		if midTurn {
			var onScr []PendingItem
			for _, it := range p.OnScreen(agentID, unjudged) {
				if !it.Foreseen {
					onScr = append(onScr, it)
				}
			}
			typedInto = batchCap(onScr, p.cfg.MaxBatchSize, p.cfg.MaxBatchChars)
		}
		var first *PendingItem
		if midTurn && len(happened) > 0 {
			oldest := happened[0]
			for _, it := range happened[1:] {
				if it.Timestamp < oldest.Timestamp {
					oldest = it
				}
			}
			first = &oldest
		}
		var gatherUntil *int64
		gathering := false
		if first != nil {
			gu := first.Timestamp + p.cfg.MidTurnGatherMS
			gatherUntil = &gu
			gathering = gu > now
		}

		due := happened
		if queuedReview {
			due = review
		}
		var others []PendingItem
		for _, it := range due {
			if it.Silence == nil {
				others = append(others, it)
			}
		}
		next := due
		if len(others) > 0 {
			next = others
		}
		chatNow := ""
		if scored && !busy {
			for _, it := range next {
				if it.IsScored() {
					chatNow = it.SessionKey
					break
				}
			}
		}
		var fresh []PendingItem
		switch {
		case chatNow != "":
			for _, it := range next {
				if it.IsScored() && it.SessionKey == chatNow {
					fresh = append(fresh, it)
				}
			}
		case queuedReview:
			fresh = next
		case len(typedInto) > 0:
			fresh = typedInto
		case gathering:
			fresh = nil
		case first != nil:
			for _, it := range next {
				if it.SessionKey == first.SessionKey {
					fresh = append(fresh, it)
				}
			}
		default:
			fresh = next
		}

		if len(fresh) > 0 && ps.CurrentRunID != "" {
			var steers []PendingItem
			for _, it := range available {
				if it.Action == "STEER" {
					steers = append(steers, it)
				}
			}
			steers = batchCap(steers, p.cfg.MaxBatchSize, p.cfg.MaxBatchChars)
			if len(steers) > 0 && p.Carry(agentID, &ps, steers, p.ChooseGuidance(agentID, ps, "steer")) {
				_ = SavePerceptionState(p.store, agentID, ps)
				continue
			}
		}

		if len(fresh) == 0 {
			if ps.CurrentRunID != "" {
				var steers []PendingItem
				for _, it := range available {
					if it.Action == "STEER" {
						steers = append(steers, it)
					}
				}
				steers = batchCap(steers, p.cfg.MaxBatchSize, p.cfg.MaxBatchChars)
				if len(steers) > 0 {
					if p.Carry(agentID, &ps, steers, p.ChooseGuidance(agentID, ps, "steer")) {
						_ = SavePerceptionState(p.store, agentID, ps)
						continue
					}
					hasSteerInFlight := false
					for _, d := range ps.Deliveries {
						if d.Mode == "steer" {
							hasSteerInFlight = true
							break
						}
					}
					if !hasSteerInFlight {
						if gathering {
							p.mu.Unlock()
							p.ArmReadiness(agentID, futureItems(available, now), gatherUntil)
							p.mu.Lock()
						}
						del := p.Reserve(agentID, &ps, steers, "steer")
						return &del
					}
				}
			}
			_ = SavePerceptionState(p.store, agentID, ps)
			if busy || len(available) == 0 {
				var at *int64
				if gathering {
					at = gatherUntil
				}
				p.mu.Unlock()
				p.ArmReadiness(agentID, futureItems(available, now), at)
				p.mu.Lock()
				return nil
			}
			anyReady := false
			anyHeld := false
			for _, it := range available {
				if p.Held(agentID, it, now) {
					anyHeld = true
				}
				if it.Timestamp <= now && !p.Held(agentID, it, now) && (sys || p.IsReady(it, task, now)) {
					anyReady = true
				}
			}
			if !anyReady {
				var at *int64
				if anyHeld {
					v := now + HoldSettleMS
					at = &v
				}
				p.mu.Unlock()
				p.ArmReadiness(agentID, available, at)
				p.mu.Lock()
				return nil
			}
			var dueNow []PendingItem
			for _, it := range available {
				if it.Timestamp <= now {
					dueNow = append(dueNow, it)
				}
			}
			waiting := BatchUrgentFirst(dueNow, p.cfg.MaxBatchSize, p.cfg.MaxBatchChars)
			if !sys && !p.takeSlotLocked(agentID, waiting) {
				_ = SavePerceptionState(p.store, agentID, ps)
				return nil
			}
			del := p.Reserve(agentID, &ps, waiting, "followup")
			return &del
		}

		allAuto := sys
		if !allAuto && !busy {
			allCheckIn := true
			for _, it := range fresh {
				if it.Deadline == nil && !it.Idle {
					allCheckIn = false
					break
				}
			}
			allAuto = allCheckIn
		}
		var dec AttentionDecision
		var trace DecisionTrace
		unfinishedBefore := !busy && p.Unfinished(agentID, fresh)
		if allAuto {
			dec = AttentionDecision{Action: AttentionSteer}
			trace = DecisionTrace{Source: "automatic"}
		} else {
			lctx := p.lifetimeCtx
			if lctx == nil {
				lctx = context.Background()
			}
			p.mu.Unlock()
			dec, trace = p.Classify(lctx, agentID, ps, task, fresh, busy, queuedReview)
			p.mu.Lock()
			if p.disposed {
				return nil
			}
			ps = LoadPerceptionState(p.store, agentID)
		}

		if trace.LookAt != nil {
			freshKeys := itemKeySet(fresh)
			for i := range ps.Pending {
				if freshKeys[StimulusKeySHA256(ps.Pending[i].SessionKey, ps.Pending[i].ID)] {
					ps.Pending[i].Timestamp = *trace.LookAt
					ps.Pending[i].Foreseen = true
				}
			}
			_ = SavePerceptionState(p.store, agentID, ps)
			continue
		}

		if trace.Rests && (unfinishedBefore || p.Unfinished(agentID, fresh)) {
			canHold := true
			for _, it := range fresh {
				if it.HeldAt != 0 && now-it.HeldAt >= BurstWindowMS {
					canHold = false
					break
				}
			}
			if canHold {
				heldAt := p.simNowMS()
				freshKeys := itemKeySet(fresh)
				for i := range ps.Pending {
					if freshKeys[StimulusKeySHA256(ps.Pending[i].SessionKey, ps.Pending[i].ID)] && ps.Pending[i].HeldAt == 0 {
						ps.Pending[i].HeldAt = heldAt
					}
				}
				_ = SavePerceptionState(p.store, agentID, ps)
				continue
			}
		}

		if trace.Owed {
			if ps.Owed == nil {
				ps.Owed = make(map[string]int64)
			}
			for _, it := range fresh {
				chat := FormatSessionHeader(it.SessionKey)
				ts := it.Timestamp
				if it.BurstAt > 0 {
					ts = it.BurstAt
				}
				if ts > ps.Owed[chat] {
					ps.Owed[chat] = ts
				}
			}
		}
		if trace.Closes != nil {
			at := p.simNowMS()
			kept := make(map[string]LetGo)
			for k, v := range ps.LetGo {
				if v.Until > at {
					kept[k] = v
				}
			}
			for _, it := range fresh {
				kept[FormatSessionHeader(it.SessionKey)] = LetGo{
					At:    at,
					Until: at + trace.Closes.MS,
					Holds: trace.Closes.Holds,
				}
			}
			ps.LetGo = kept
		}

		tunedOut := trace.TunedOut
		heard := fresh
		if tunedOut != "" {
			_ = SavePerceptionState(p.store, agentID, ps)
			heard = p.StopFollowing(agentID, &ps, fresh, tunedOut)
		}
		left := tunedOut != "" && len(heard) != len(fresh)

		if dec.DelayMS > 0 && p.hooks.Realtime != nil {
			for _, it := range heard {
				if p.hooks.Realtime(agentID, it) {
					dec.DelayMS = 0
					break
				}
			}
		}
		if !left {
			trace.TunedOut = ""
		}

		curTask := p.lookupTask(agentID)
		curID, curEndISO := "", ""
		var curEndMS int64
		if curTask != nil {
			curID = curTask.ID
			curEndISO = curTask.EndAt
			curEndMS, _ = curTask.EndAtMS()
		}
		curNow := p.simNowMS()
		var current []PendingItem
		staleKeys := make(map[string]bool)
		for _, it := range heard {
			if IsCurrentStimulus(it, curID, curEndISO, curEndMS, curNow) {
				it.ReviewAfterRun = false
				current = append(current, it)
			} else {
				staleKeys[StimulusKeySHA256(it.SessionKey, it.ID)] = true
			}
		}
		if len(staleKeys) > 0 {
			kept := make([]PendingItem, 0, len(ps.Pending))
			for _, it := range ps.Pending {
				if !staleKeys[StimulusKeySHA256(it.SessionKey, it.ID)] {
					kept = append(kept, it)
				}
			}
			ps.Pending = kept
		}
		var activeTask *ActiveTaskRef
		if curTask != nil && curEndMS > curNow {
			activeTask = curTask
		}
		var rec *DecisionRecord
		if rec = WorthKeeping(agentID, string(dec.Action), trace.TunedOut, heard, activeTask.DecisionActivity(), curNow, p.wallNowMS(), conversationIDOf); rec != nil && p.decisionDB != nil {
			_ = p.decisionDB.Record(agentID, *rec)
		}
		if p.hooks.OnDecision != nil {
			p.hooks.OnDecision(agentID, dec, trace, rec)
		}

		answered := make(map[string]bool)
		if dec.Action == AttentionSteer && p.hooks.Confirm != nil {
			confirmFn := p.hooks.Confirm
			for _, it := range append(append([]PendingItem(nil), current...), looking...) {
				if it.Silence != nil {
					p.mu.Unlock()
					_, ok := confirmFn(agentID, it)
					p.mu.Lock()
					if !ok {
						answered[StimulusKeySHA256(it.SessionKey, it.ID)] = true
					}
				}
			}
			if len(answered) > 0 {
				kept := make([]PendingItem, 0, len(ps.Pending))
				for _, it := range ps.Pending {
					if !answered[StimulusKeySHA256(it.SessionKey, it.ID)] {
						kept = append(kept, it)
					}
				}
				ps.Pending = kept
				_ = SavePerceptionState(p.store, agentID, ps)
				curAnswered := false
				for _, it := range current {
					if answered[StimulusKeySHA256(it.SessionKey, it.ID)] {
						curAnswered = true
						break
					}
				}
				if curAnswered {
					continue
				}
			}
		}

		if dec.Action == AttentionSteer && len(current) > 0 && !busy && dec.DelayMS > 0 {
			notBefore := p.simNowMS() + dec.DelayMS
			curKeys := itemKeySet(current)
			for i := range ps.Pending {
				if curKeys[StimulusKeySHA256(ps.Pending[i].SessionKey, ps.Pending[i].ID)] {
					ps.Pending[i].Action = "QUEUE_NEXT"
					ps.Pending[i].ReviewAfterRun = false
					u := &PendingUntil{NotBefore: notBefore}
					if activeTask != nil {
						u.TaskID = activeTask.ID
					}
					ps.Pending[i].Until = u
				}
			}
			_ = SavePerceptionState(p.store, agentID, ps)
			continue
		}

		if dec.Action == AttentionSteer && len(current) > 0 && busy {
			curKeys := itemKeySet(current)
			for i := range ps.Pending {
				if curKeys[StimulusKeySHA256(ps.Pending[i].SessionKey, ps.Pending[i].ID)] {
					ps.Pending[i].Action = "STEER"
					ps.Pending[i].ReviewAfterRun = false
				}
			}
			_ = SavePerceptionState(p.store, agentID, ps)
			continue
		}

		if dec.Action == AttentionSteer && len(current) > 0 {
			curKeys := itemKeySet(current)
			for i := range ps.Pending {
				if curKeys[StimulusKeySHA256(ps.Pending[i].SessionKey, ps.Pending[i].ID)] {
					ps.Pending[i].ReviewAfterRun = false
				}
			}
			var approvedSteer, approvedOther []PendingItem
			for _, it := range available {
				k := StimulusKeySHA256(it.SessionKey, it.ID)
				if !IsCurrentStimulus(it, curID, curEndISO, curEndMS, curNow) || it.Action == "" || it.ReviewAfterRun || answered[k] || curKeys[k] {
					continue
				}
				if it.Action == "STEER" {
					approvedSteer = append(approvedSteer, it)
				} else {
					approvedOther = append(approvedOther, it)
				}
			}
			all := append(append(append([]PendingItem(nil), current...), approvedSteer...), approvedOther...)
			admitted := BatchWithPlayers(all, p.cfg.MaxBatchSize, p.cfg.MaxBatchChars)
			admKeys := itemKeySet(admitted)
			for i := range ps.Pending {
				k := StimulusKeySHA256(ps.Pending[i].SessionKey, ps.Pending[i].ID)
				if curKeys[k] && !admKeys[k] {
					ps.Pending[i].Action = "QUEUE_NEXT"
				}
			}
			if !sys && !p.takeSlotLocked(agentID, admitted) {
				for i := range ps.Pending {
					k := StimulusKeySHA256(ps.Pending[i].SessionKey, ps.Pending[i].ID)
					if admKeys[k] && ps.Pending[i].Action == "" {
						ps.Pending[i].Action = "QUEUE_NEXT"
					}
				}
				_ = SavePerceptionState(p.store, agentID, ps)
				return nil
			}
			del := p.Reserve(agentID, &ps, admitted, "followup")
			return &del
		}

		ignored := make(map[string]bool)
		curKeys := itemKeySet(current)
		for i := range ps.Pending {
			it := &ps.Pending[i]
			k := StimulusKeySHA256(it.SessionKey, it.ID)
			if !curKeys[k] {
				continue
			}
			it.ReviewAfterRun = busy && strings.Contains(it.SessionKey, ":chat:") && (dec.Action == AttentionQueueNext || dec.Action == AttentionDefer)
			switch {
			case dec.Action == AttentionDefer:
				it.Action = "QUEUE_NEXT"
				if activeTask != nil {
					it.Until = &PendingUntil{TaskID: activeTask.ID}
				}
			case dec.Action == AttentionQueueNext || it.Deadline != nil || it.Idle:
				it.Action = "QUEUE_NEXT"
			default:
				for _, ik := range it.Keys() {
					ignored[ik] = true
				}
			}
		}
		if len(ignored) > 0 {
			kept := make([]PendingItem, 0, len(ps.Pending))
			for _, it := range ps.Pending {
				if !ignored[StimulusKeySHA256(it.SessionKey, it.ID)] {
					kept = append(kept, it)
				}
			}
			ps.Pending = kept
		}
		_ = SavePerceptionState(p.store, agentID, ps)
		if trace.Rests && len(ignored) > 0 {
			var ks, ss []string
			seenS := make(map[string]bool)
			for k := range ignored {
				ks = append(ks, k)
			}
			for _, it := range current {
				if !seenS[it.SessionKey] {
					seenS[it.SessionKey] = true
					ss = append(ss, it.SessionKey)
				}
			}
			go p.notifyRead(agentID, ks, ss)
		}
	}
	return nil
}

// Dispose cancels all readiness timers, clears listeners, and halts further drains.
func (p *PerceptionEngine) Dispose() {
	p.mu.Lock()
	p.disposed = true
	cancelLife := p.lifetimeCancel
	p.onRead = nil
	p.brainStateListeners = nil
	for id, t := range p.readinessTimers {
		t.Stop()
		delete(p.readinessTimers, id)
	}
	cancels := make([]func(), 0, len(p.steerCancels))
	for id, fn := range p.steerCancels {
		cancels = append(cancels, fn)
		delete(p.steerCancels, id)
	}
	p.mu.Unlock()
	if cancelLife != nil {
		cancelLife()
	}
	for _, fn := range cancels {
		fn()
	}
}

func (p *PerceptionEngine) takeSlotLocked(agentID string, admitted []PendingItem) bool {
	prios := make([]StimulusPriority, 0, len(admitted))
	for _, it := range admitted {
		prios = append(prios, StimulusPriority{ByPlayer: it.ByPlayer, OneToOne: it.OneToOne})
	}
	hs := 0.0
	if p.slots.PlayersFirst(p.cfg.AnswerPlayersFirst) {
		hs = HeadStartMs(prios)
	}
	limit := p.slots.Limit(p.cfg.MaxConcurrentBrains)
	return p.slots.Acquire(agentID, limit, func() {
		dispatched := p.Drain(agentID)
		if !dispatched && !p.slots.IsDispatching(agentID) {
			p.slots.Release(agentID, p.slots.Limit(p.cfg.MaxConcurrentBrains))
		}
	}, hs)
}

func batchCap(items []PendingItem, maxCount, maxChars int) []PendingItem {
	var out []PendingItem
	chars := 0
	count := 0
	for _, it := range items {
		if (maxCount > 0 && count >= maxCount) || (maxChars > 0 && chars+len(it.Text) > maxChars) {
			break
		}
		out = append(out, it)
		if !it.Paced {
			count++
		}
		chars += len(it.Text)
	}
	return out
}

func futureItems(items []PendingItem, now int64) []PendingItem {
	var out []PendingItem
	for _, it := range items {
		if it.Timestamp > now {
			out = append(out, it)
		}
	}
	return out
}

func itemKeySet(items []PendingItem) map[string]bool {
	set := make(map[string]bool, len(items))
	for _, it := range items {
		set[StimulusKeySHA256(it.SessionKey, it.ID)] = true
	}
	return set
}

// paceLocked mirrors `pace()` in kazusa-ref `perception/perception.ts:1990-2040`.
func (p *PerceptionEngine) paceLocked(agentID string, ps *PerceptionState, task *ActiveTaskRef, available []PendingItem, now int64) bool {
	if p.hooks.Simulation == nil {
		return false
	}
	cfg := p.hooks.Simulation()
	paceRec := PaceRecord{PlayerAt: ps.PlayerAt, TurnAt: ps.TurnAt}
	if p.store != nil {
		var stored PaceRecord
		if p.store.GetAgentJSON(agentID, "pace", &stored) {
			if stored.PlayerAt > paceRec.PlayerAt {
				paceRec.PlayerAt = stored.PlayerAt
			}
			if stored.TurnAt > paceRec.TurnAt {
				paceRec.TurnAt = stored.TurnAt
			}
		}
	}
	if paceRec.PlayerAt == 0 {
		paceRec.PlayerAt = now
		ps.PlayerAt = now
	}
	sleeping := false
	var taskEndMS int64
	if task != nil {
		sleeping = task.Type == "sleeping"
		taskEndMS, _ = task.EndAtMS()
	}
	notBefore, slowed := SlowedUntil(paceRec, cfg, sleeping, taskEndMS, now)
	never := false
	if s, ok := cfg.SlowAfterHours.(string); ok && s == "never" {
		never = true
	}
	availKeys := itemKeySet(available)
	changed := false
	for i := range ps.Pending {
		it := &ps.Pending[i]
		if !availKeys[StimulusKeySHA256(it.SessionKey, it.ID)] {
			continue
		}
		if it.Paced {
			if !slowed {
				if !never {
					continue
				}
				it.Paced = false
				it.Action = ""
				it.Until = nil
			} else if it.Until == nil || it.Until.NotBefore != notBefore {
				it.Until = &PendingUntil{NotBefore: notBefore}
			} else {
				continue
			}
		} else if it.Action != "" || it.Foreseen || it.Timestamp > now {
			continue
		} else if it.Silence != nil {
			look := int64(clock.NEVER)
			if slowed {
				look = notBefore
			}
			senderPS := LoadPerceptionState(p.store, it.Sender)
			senderPace := PaceRecord{PlayerAt: senderPS.PlayerAt, TurnAt: senderPS.TurnAt}
			if p.store != nil {
				var sStored PaceRecord
				if p.store.GetAgentJSON(it.Sender, "pace", &sStored) {
					if sStored.PlayerAt > senderPace.PlayerAt {
						senderPace.PlayerAt = sStored.PlayerAt
					}
					if sStored.TurnAt > senderPace.TurnAt {
						senderPace.TurnAt = sStored.TurnAt
					}
				}
			}
			senderSleeping := false
			var senderEndMS int64
			if sTask := p.lookupTask(it.Sender); sTask != nil {
				senderSleeping = sTask.Type == "sleeping"
				senderEndMS, _ = sTask.EndAtMS()
			}
			if sNB, sSlow := SlowedUntil(senderPace, cfg, senderSleeping, senderEndMS, now); sSlow && sNB > now {
				turnAt := senderPace.TurnAt
				if turnAt == 0 {
					turnAt = clock.NEVER
				}
				if turnAt < it.Silence.Since {
					if cand := sNB + FirstSilenceMS; cand > look {
						look = cand
					}
				}
			}
			if look <= now {
				continue
			}
			it.Timestamp = look
			it.Foreseen = true
		} else if slowed && !it.Prompt && it.Deadline == nil && !it.Idle {
			it.Paced = true
			it.Action = "QUEUE_NEXT"
			it.Until = &PendingUntil{NotBefore: notBefore}
		} else {
			continue
		}
		changed = true
	}
	return changed
}

// conversationIDOf mirrors `conversationId` in kazusa-ref `messaging/conversations.ts:687-697`.
func conversationIDOf(_, sessionKey string) string {
	if _, after, ok := strings.Cut(sessionKey, ":chat:"); ok && after != "" {
		return after
	}
	return FormatSessionHeader(sessionKey)
}

func clearForLocked(ps *PerceptionState, now int64) []PendingItem {
	cust := InCustody(*ps)
	kept := make([]PendingItem, 0, len(ps.Pending))
	var seen []PendingItem
	for _, it := range ps.Pending {
		if cust[StimulusKeySHA256(it.SessionKey, it.ID)] {
			kept = append(kept, it)
			continue
		}
		if it.Timestamp <= now && !it.Foreseen && it.Deadline == nil && !it.Idle {
			seen = append(seen, it)
		}
	}
	ps.Pending = kept
	return seen
}
