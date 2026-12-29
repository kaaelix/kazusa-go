package httpapi

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

type queuedStimulus struct {
	chatID      string
	sessionKey  string
	deliveryIDs []string
	charID      string
	planID      string
	senderID    string
	senderName  string
	text        string
	simMS       int64
	isGroup     bool
	byPlayer    bool
	baseURL     string
	apiKey      string
	model       string
	floorIdx    int
}

// persistedDeferredStimulus mirrors kazusa-ref `perception/perception.ts:1881-1891`
// (`action: "QUEUE_NEXT"`, `until: { taskId }`) so DEFERred DMs survive restarts
// and automatically resume once the blocking activity ends or dueSimMS arrives.
type persistedDeferredStimulus struct {
	ChatID      string   `json:"chatId"`
	SessionKey  string   `json:"sessionKey"`
	DeliveryIDs []string `json:"deliveryIds,omitempty"`
	SenderID    string   `json:"senderId"`
	SenderName  string   `json:"senderName"`
	Text        string   `json:"text"`
	SimMS       int64    `json:"simMs"`
	DueSimMS    int64    `json:"dueSimMs"`
	TaskID      string   `json:"taskId,omitempty"`
	IsGroup     bool     `json:"isGroup,omitempty"`
	ByPlayer    bool     `json:"byPlayer,omitempty"`
}

type coalesceBucket struct {
	items []queuedStimulus
	timer *time.Timer
}

// turnScheduler implements real coalesceWindowMs + midTurnGatherMs batching
// matching kazusa-ref `perception/perception.ts` & `perception/types.ts`.
type turnScheduler struct {
	mu            sync.Mutex
	pending       map[string]*coalesceBucket // key: charID + "\x00" + chatID
	active        map[string]bool            // key: charID
	midTurn       map[string]*coalesceBucket // key: charID
	coalesceDelay time.Duration              // 0 => derive from perception.CoalesceDelayMS
	midTurnDelay  time.Duration              // 0 => derive from perception.DefaultConfig().MidTurnGatherMS
	flushFn       func(batch []queuedStimulus)
	steerCheckFn  func(q queuedStimulus) // mid-speech STEER evaluator
}

func newTurnScheduler(flush func(batch []queuedStimulus)) *turnScheduler {
	return &turnScheduler{
		pending: make(map[string]*coalesceBucket),
		active:  make(map[string]bool),
		midTurn: make(map[string]*coalesceBucket),
		flushFn: flush,
	}
}

func (ts *turnScheduler) isTurnActive(charID string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.active[charID]
}

func (ts *turnScheduler) markStart(charID string) {
	ts.mu.Lock()
	ts.active[charID] = true
	ts.mu.Unlock()
}

func (ts *turnScheduler) markEnd(charID string) {
	ts.mu.Lock()
	delete(ts.active, charID)
	mb := ts.midTurn[charID]
	if mb != nil && len(mb.items) > 0 {
		delay := ts.midTurnDelay
		if delay <= 0 {
			// Matches perception/perception.ts:1599: use configured midTurnGatherMs directly without hardcoded cap.
			delay = time.Duration(perception.DefaultConfig().MidTurnGatherMS) * time.Millisecond
		}
		if mb.timer != nil {
			mb.timer.Stop()
		}
		mb.timer = time.AfterFunc(delay, func() {
			ts.drainMidTurn(charID)
		})
	}
	ts.mu.Unlock()
}

func (ts *turnScheduler) drainMidTurn(charID string) {
	ts.mu.Lock()
	mb := ts.midTurn[charID]
	if mb == nil || len(mb.items) == 0 {
		delete(ts.midTurn, charID)
		ts.mu.Unlock()
		return
	}
	batch := mb.items
	delete(ts.midTurn, charID)
	ts.mu.Unlock()
	if ts.flushFn != nil {
		ts.flushFn(batch)
	}
}

func (ts *turnScheduler) enqueue(q queuedStimulus, delay time.Duration) {
	ts.mu.Lock()
	if ts.active[q.charID] {
		mb := ts.midTurn[q.charID]
		if mb == nil {
			mb = &coalesceBucket{}
			ts.midTurn[q.charID] = mb
		}
		mb.items = append(mb.items, q)
		steerFn := ts.steerCheckFn
		ts.mu.Unlock()
		// Evaluate STEER vs QUEUE_NEXT while active speech is underway (`perception.ts:1586-1635`).
		if steerFn != nil {
			go steerFn(q)
		}
		return
	}
	key := q.charID + "\x00" + q.chatID
	b := ts.pending[key]
	if b == nil {
		b = &coalesceBucket{}
		ts.pending[key] = b
	}
	b.items = append(b.items, q)
	if b.timer != nil {
		b.timer.Stop()
	}
	if ts.coalesceDelay > 0 {
		delay = ts.coalesceDelay
	}
	b.timer = time.AfterFunc(delay, func() {
		ts.mu.Lock()
		cur := ts.pending[key]
		if cur == nil || len(cur.items) == 0 {
			delete(ts.pending, key)
			ts.mu.Unlock()
			return
		}
		batch := cur.items
		delete(ts.pending, key)
		// If the character entered a turn meanwhile, hold the batch for mid-turn drain.
		if ts.active[q.charID] {
			mb := ts.midTurn[q.charID]
			if mb == nil {
				mb = &coalesceBucket{}
				ts.midTurn[q.charID] = mb
			}
			mb.items = append(mb.items, batch...)
			ts.mu.Unlock()
			return
		}
		ts.mu.Unlock()
		if ts.flushFn != nil {
			ts.flushFn(batch)
		}
	})
	ts.mu.Unlock()
}

// mergeStimuli collapses a coalesced batch into one combined prompt string & latest metadata.
func mergeStimuli(batch []queuedStimulus) queuedStimulus {
	last := batch[len(batch)-1]
	if len(batch) == 1 {
		return last
	}
	var parts []string
	var ids []string
	seenID := make(map[string]bool)
	for _, it := range batch {
		for _, id := range it.deliveryIDs {
			if id != "" && !seenID[id] {
				seenID[id] = true
				ids = append(ids, id)
			}
		}
		txt := strings.TrimSpace(it.text)
		if txt == "" {
			continue
		}
		if last.isGroup && it.senderName != "" {
			parts = append(parts, fmt.Sprintf("[%s]: %s", it.senderName, txt))
		} else {
			parts = append(parts, txt)
		}
	}
	last.text = strings.Join(parts, "\n")
	last.deliveryIDs = ids
	return last
}

// markStimuliRead mirrors `messaging/register.ts:587-597` + `perception/perception.ts:2739 & 1893-1898`:
// marks messages as read in MessagingService whenever the recipient's brain sees or lets go of them.
func (s *Server) markStimuliRead(charID, sessionKey string, deliveryIDs []string) {
	if s.msgSvc == nil || charID == "" || sessionKey == "" || len(deliveryIDs) == 0 {
		return
	}
	keys := make([]string, 0, len(deliveryIDs))
	for _, id := range deliveryIDs {
		if id != "" {
			keys = append(keys, perception.StimulusKeySHA256(sessionKey, id))
		}
	}
	if len(keys) > 0 {
		s.msgSvc.MarkRead(charID, keys, []string{sessionKey})
	}
}

// formatIncomingDeliveryLine mirrors `perception/perception.ts:484` (`formatDeliveryMessage`):
// `- [<SenderName> (<senderId>) <SimTime>] (<chat:direct:...>): <text>`
func formatIncomingDeliveryLine(senderID, senderName, sessionKey, text string, simMS int64) string {
	hdr := sessionKey
	if _, after, ok := strings.Cut(sessionKey, ":chat:"); ok && after != "" {
		hdr = "chat:" + after
	}
	label := senderID
	if senderName != "" && senderName != senderID {
		label = fmt.Sprintf("%s (%s)", senderName, senderID)
	}
	return fmt.Sprintf("[%s]\n- [%s %s] (%s): %s",
		contextengine.FormatSimTime(simMS),
		label,
		contextengine.FormatSimTime(simMS),
		hdr,
		strings.TrimSpace(text),
	)
}

// classifyProviderFailure mirrors `providers/pause.ts` credit/key exhaustion detection.
// Transient rate-limits (429 without quota), 5xx errors, and timeouts return ok=false.
func classifyProviderFailure(errMsg string) (reason, message string, ok bool) {
	low := strings.ToLower(strings.TrimSpace(errMsg))
	if low == "" {
		return "", "", false
	}
	switch {
	case strings.Contains(low, "402"),
		strings.Contains(low, "payment required"),
		strings.Contains(low, "insufficient_quota"),
		strings.Contains(low, "insufficient credit"),
		strings.Contains(low, "credit balance"),
		strings.Contains(low, "billing"):
		return "credit", "Provider reported exhausted credit or billing limit: " + clipErr(errMsg), true
	case strings.Contains(low, "401"),
		strings.Contains(low, "unauthorized"),
		strings.Contains(low, "invalid api key"),
		strings.Contains(low, "invalid_api_key"),
		strings.Contains(low, "auth_permanent"):
		return "key", "Provider rejected its API key: " + clipErr(errMsg), true
	default:
		return "", "", false
	}
}

func clipErr(s string) string {
	s = strings.TrimSpace(s)
	if rs := []rune(s); len(rs) > 160 {
		return string(rs[:160]) + "..."
	}
	return s
}

func (s *Server) processCoalescedBatch(batch []queuedStimulus) {
	if len(batch) == 0 {
		return
	}
	m := mergeStimuli(batch)
	sk := m.sessionKey
	if sk == "" {
		sk = s.canonicalSendSessionKey(m.charID, m.chatID)
	}
	meta := s.loadWorldMeta()
	isSysAgent := meta.SystemAgent != "" && m.charID == meta.SystemAgent
	// Match perception/perception.ts:1482-1485: while the world clock is paused, normal characters
	// hold incoming stimuli in their perception inbox until the clock resumes; only systemAgent answers.
	if !isSysAgent {
		spd := 0.0
		if s.clk != nil {
			spd = s.clk.Now().Speed
		} else if running, sp, _ := s.world.State(); running {
			spd = sp
		}
		if spd <= 0 {
			return
		}
	}
	// Match perception/perception.ts:1543-1545 & 1703-1706:
	// systemAgent (e.g. ARONA) bypasses attention decision rubric & HoldBack completely.
	if s.perception != nil && !isSysAgent {
		verdict := s.decideIncoming(context.Background(), m.charID, m.chatID, m.senderName, m.text, m.simMS, m.isGroup, m.byPlayer && !m.isGroup)
		if verdict.Choice == "DEFER" && (verdict.Asleep || !m.byPlayer) || (!m.byPlayer && verdict.Choice == "IGNORE") {
			out := "ignored"
			if verdict.Choice == "DEFER" {
				out = "deferred"
				deferMS := int64(verdict.DeferMinutes) * 60_000
				if deferMS <= 0 {
					deferMS = 5 * 60_000
				}
				dueSimMS := m.simMS + deferMS
				var curTask taskman.ActiveTask
				taskID := ""
				if s.store != nil && s.store.GetAgentJSON(m.charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(m.simMS) {
					taskID = curTask.ID
				}
				s.saveDeferredStimulus(m.charID, persistedDeferredStimulus{
					ChatID:      m.chatID,
					SessionKey:  sk,
					DeliveryIDs: m.deliveryIDs,
					SenderID:    m.senderID,
					SenderName:  m.senderName,
					Text:        m.text,
					SimMS:       m.simMS,
					DueSimMS:    dueSimMS,
					TaskID:      taskID,
					IsGroup:     m.isGroup,
					ByPlayer:    m.byPlayer,
				})
				s.perception.Deadline(m.charID, "batch-defer", time.UnixMilli(dueSimMS).UTC().Format(time.RFC3339), m.text)
				// Schedule real wakeup timer so deferred stimuli are re-evaluated once dueSimMS arrives.
				m.sessionKey = sk
				s.scheduleDeferredWake(m, deferMS)
			} else if verdict.Rests {
				// Matches perception/perception.ts:1893-1898: a text let go by REST is seen and marked read.
				s.markStimuliRead(m.charID, sk, m.deliveryIDs)
			}
			items := make([]perception.PendingItem, 0, len(batch))
			for _, b := range batch {
				items = append(items, perception.PendingItem{
					ID: b.planID, SessionKey: sk, Sender: b.senderID, SenderName: b.senderName,
					Text: b.text, Timestamp: b.simMS, ByPlayer: b.byPlayer, OneToOne: !b.isGroup,
				})
			}
			s.perception.RecordIgnored(m.charID, out, items, m.chatID)
			return
		}
		// Apply rubric response latency delay (`when: "later"` / `verdict.DelayMS`) scaled by clock speed.
		if !m.byPlayer && verdict.DelayMS > 0 {
			spd := 1.0
			if s.clk != nil {
				if sp := s.clk.Now().Speed; sp > 0 {
					spd = sp
				}
			}
			wait := time.Duration(float64(verdict.DelayMS)/spd) * time.Millisecond
			if wait > 15*time.Second {
				wait = 15 * time.Second
			}
			if wait > 50*time.Millisecond {
				time.Sleep(wait)
			}
		}
		if m.byPlayer || verdict.Choice == "RESPOND" {
			s.perception.MarkOwed(m.charID, sk, m.simMS)
		}
		// Pending items are already being handled by this turnQueue execution; do not call
		// Drain() here (which would fire a second concurrent `runCharacterTurn` via deliver).
		s.perception.ConsumePending(m.charID)
	}
	// Matches perception/perception.ts:2739 & messaging/register.ts:587-597:
	// what the brain is shown is marked read immediately so the sender sees a read receipt.
	s.markStimuliRead(m.charID, sk, m.deliveryIDs)
	// Match perception/perception.ts:2286-2356: floor locking applies to in-person huddles only, never phone groups.
	isHuddleFloor := strings.HasPrefix(m.chatID, "huddle:")
	if isHuddleFloor && s.floors != nil {
		choice := messaging.FloorWait
		if m.floorIdx == 0 {
			choice = messaging.FloorNext
		} else if s.perception != nil && s.llm != nil && m.baseURL != "" && m.model != "" {
			// Matches perception/perception.ts judgeSpeech: ask whether this responder cuts in, goes next, or waits.
			jctx, jcancel := context.WithTimeout(context.Background(), 30*time.Second)
			fj := s.perception.JudgeSpeech(jctx, s.llm, m.baseURL, m.apiKey, m.model, s.actorName(m.charID), m.senderName, m.text)
			jcancel()
			switch fj {
			case perception.FloorCutIn:
				choice = messaging.FloorNext
				if s.turns != nil {
					s.turns.ReopenActivityChoice(m.charID)
				}
			case perception.FloorNext:
				choice = messaging.FloorNext
			default:
				choice = messaging.FloorWait
			}
		}
		fctx, fcancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := s.floors.Take(fctx, m.chatID, messaging.FloorClaim{AgentID: m.charID, PlanID: m.planID, Choice: choice}, nil)
		fcancel()
		if err != nil {
			return
		}
	}
	turnPrompt := m.text
	if sk != "" && m.senderID != "" && !strings.HasPrefix(m.chatID, "tasks:") {
		turnPrompt = formatIncomingDeliveryLine(m.senderID, m.senderName, sk, m.text, m.simMS)
	}
	s.runCharacterTurn(m.chatID, m.charID, m.planID, turnPrompt, m.baseURL, m.apiKey, m.model, m.simMS, m.isGroup, m.byPlayer)
	if isHuddleFloor && s.floors != nil {
		s.floors.EndTurn(m.chatID, m.planID)
	}
}

// scheduleHandoffSettle mirrors `handoffRetryMs` (30s) in `perception/perception.ts`:
// settles an unconfirmed delivery after a short real-time delay via `perception.Settle`.
func (s *Server) scheduleHandoffSettle(d perception.Delivery) {
	if s.perception == nil {
		return
	}
	retryMS := perception.DefaultConfig().HandoffRetryMS
	if retryMS <= 0 {
		retryMS = 30_000
	}
	time.AfterFunc(time.Duration(retryMS)*time.Millisecond, func() {
		s.perception.Settle(d)
	})
}

func (s *Server) coalesceDelayFor(charID string, item perception.PendingItem) time.Duration {
	cfgWin := perception.DefaultConfig().CoalesceWindowMS
	if cfgWin <= 0 {
		cfgWin = 2_500
	}
	// Matches perception/perception.ts:715-733:
	// 1. Console / in-person huddle uses short burst window min(coalesceWindowMs, 250ms).
	meta := s.loadWorldMeta()
	inPerson := charID == meta.SystemAgent || strings.Contains(item.SessionKey, ":chat:huddle:")
	if inPerson {
		w := cfgWin
		if w > 250 {
			w = 250
		}
		return time.Duration(w) * time.Millisecond
	}
	// 2. Active on-screen chat (character currently composing in this chat) uses ON_SCREEN_* windows.
	if s.msgSvc != nil {
		if cur, ok := s.msgSvc.CurrentSpeech(charID); ok && cur != nil && cur.SessionKey != "" {
			if cur.SessionKey == item.SessionKey || strings.HasSuffix(cur.SessionKey, strings.TrimPrefix(item.SessionKey, "agent:"+charID)) {
				w := perception.OnScreenCoalesceMS
				if s.msgSvc.IsPeerTyping(charID, item.SessionKey) {
					w = perception.OnScreenTypingCoalesceMS
				}
				if w > cfgWin {
					w = cfgWin
				}
				return time.Duration(w) * time.Millisecond
			}
		}
	}
	if s.perception == nil {
		return time.Duration(cfgWin) * time.Millisecond
	}
	ms := s.perception.CoalesceDelayMS(charID, item)
	if ms <= 0 {
		ms = cfgWin
	}
	return time.Duration(ms) * time.Millisecond
}

// evaluateMidSpeechSteer checks if an incoming stimulus during active speech should STEER
// (calling `s.msgSvc.Interrupt` with a `SpeechHandoff`) or wait as QUEUE_NEXT.
func (s *Server) evaluateMidSpeechSteer(q queuedStimulus) {
	if s.msgSvc == nil {
		return
	}
	cur, ok := s.msgSvc.CurrentSpeech(q.charID)
	if !ok || cur == nil {
		return
	}
	v := s.decideSteer(context.Background(), q.charID, q.chatID, q.senderName, q.text, q.simMS, cur, q.byPlayer && !q.isGroup)
	if v.Choice == "STEER" {
		msg := fmt.Sprintf("%s: %s", q.senderName, q.text)
		if s.msgSvc.Interrupt(q.charID, &messaging.SpeechHandoff{
			Message: msg,
			AtPause: false,
		}) && s.turnQ != nil {
			// Remove steered stimulus from midTurn so markEnd doesn't run a duplicate turn.
			s.turnQ.mu.Lock()
			if mb := s.turnQ.midTurn[q.charID]; mb != nil {
				kept := mb.items[:0]
				for _, it := range mb.items {
					if it.planID != q.planID {
						kept = append(kept, it)
					}
				}
				mb.items = kept
			}
			s.turnQ.mu.Unlock()
		}
	}
}

// scheduleDeferredWake arms a real timer scaled by clock speed so a DEFERred stimulus
// is automatically re-enqueued once its sim-time delay has elapsed.
func (s *Server) scheduleDeferredWake(q queuedStimulus, deferSimMS int64) {
	if s.turnQ == nil || deferSimMS <= 0 {
		return
	}
	spd := 1.0
	if s.clk != nil {
		if sp := s.clk.Now().Speed; sp > 0 {
			spd = sp
		}
	} else if s.world != nil {
		if _, sp, _ := s.world.State(); sp > 0 {
			spd = sp
		}
	}
	realWait := time.Duration(float64(deferSimMS)/spd) * time.Millisecond
	if realWait < 500*time.Millisecond {
		realWait = 500 * time.Millisecond
	}
	time.AfterFunc(realWait, func() {
		if s.stage != nil && !s.stage.IsAIControlled(q.charID) {
			return
		}
		s.drainDeferredStimuliFor(q.charID, "")
	})
}

var deferredMu sync.Mutex

func (s *Server) saveDeferredStimulus(charID string, item persistedDeferredStimulus) {
	if s.store == nil || charID == "" || item.ChatID == "" {
		return
	}
	deferredMu.Lock()
	defer deferredMu.Unlock()
	var list []persistedDeferredStimulus
	_ = s.store.GetAgentJSON(charID, "deferred_stimuli", &list)
	list = append(list, item)
	if len(list) > 20 {
		list = list[len(list)-20:]
	}
	_ = s.store.SetAgentJSON(charID, "deferred_stimuli", list)
}

// drainDeferredStimuliFor re-enqueues persisted DEFERred chat messages for charID
// once their blocking task finishes or their dueSimMS has arrived (`perception.ts:1881-1891`).
func (s *Server) drainDeferredStimuliFor(charID, finishedTaskID string) int {
	if s.store == nil || s.turnQ == nil || charID == "" {
		return 0
	}
	if s.stage != nil && !s.stage.IsAIControlled(charID) {
		return 0
	}
	bURL, key, mdl := s.loadLLMConfig("")
	if bURL == "" || mdl == "" {
		return 0
	}
	nowMS := s.currentSimMS()
	deferredMu.Lock()
	var list []persistedDeferredStimulus
	if !s.store.GetAgentJSON(charID, "deferred_stimuli", &list) || len(list) == 0 {
		deferredMu.Unlock()
		return 0
	}
	var ready, keep []persistedDeferredStimulus
	for _, it := range list {
		taskDone := finishedTaskID != "" && it.TaskID == finishedTaskID
		timeDue := it.DueSimMS <= nowMS
		if taskDone || timeDue {
			ready = append(ready, it)
		} else {
			keep = append(keep, it)
		}
	}
	if len(ready) > 0 {
		_ = s.store.SetAgentJSON(charID, "deferred_stimuli", keep)
	}
	deferredMu.Unlock()
	if len(ready) == 0 {
		return 0
	}
	for i, it := range ready {
		s.turnQ.enqueue(queuedStimulus{
			chatID:      it.ChatID,
			sessionKey:  it.SessionKey,
			deliveryIDs: it.DeliveryIDs,
			charID:      charID,
			planID:      fmt.Sprintf("defer-%s-%d-%d", charID, nowMS, i),
			senderID:    it.SenderID,
			senderName:  it.SenderName,
			text:        it.Text,
			simMS:       nowMS,
			isGroup:     it.IsGroup,
			byPlayer:    it.ByPlayer,
			baseURL:     bURL,
			apiKey:      key,
			model:       mdl,
		}, 250*time.Millisecond)
	}
	return len(ready)
}

// drainAllDeferredStimuli re-enqueues due deferred stimuli across all characters after restart or clock resume.
func (s *Server) drainAllDeferredStimuli() {
	if s.store == nil {
		return
	}
	for _, id := range s.store.ListAgentIDs("deferred_stimuli") {
		s.drainDeferredStimuliFor(id, "")
	}
}

// buildDialogueContext formats activity ledger, gap-stamped chat tail, inbox rows,
// and earlier episode chunks using kazusa-ref `context-engine/config.ts` DIALOGUE constants.
func (s *Server) buildDialogueContext(charID, activeChatID, userText string, curSimMS int64) (activityBlock, tailBlock, inboxBlock, episodeBlock string, tailLines []contextengine.RecordLine) {
	d := contextengine.Dialogue
	actCutoff := contextengine.LedgerCutoff(curSimMS, d.ActivityHours, d.ActivityGridHours)
	wordsFrom := contextengine.LedgerCutoff(curSimMS, d.ActivityWordsHours, d.ActivityGridHours)

	// 1. Activity ledger (16h floored to 4h grid via core.LedgerStore) + active task notes via taskman.NotesOf & NotesWithin.
	var actRecs []contextengine.RecordLine
	if s.ledger != nil {
		for _, lr := range s.ledger.ReadRows(charID, "tasks", actCutoff, 60) {
			actRecs = append(actRecs, contextengine.RecordLine{
				SessionKey: lr.SessionKey,
				Timestamp:  lr.Timestamp,
				Text:       lr.Text,
			})
		}
	}
	var curTask taskman.ActiveTask
	if s.store.GetAgentJSON(charID, "task", &curTask) && curTask.ID != "" && curTask.StartedAtMS >= actCutoff {
		txt := taskman.SummaryLine(curTask)
		saved := taskman.NotesOf(s.store, charID, curTask.ID)
		picked := taskman.NotesWithin(saved, d.NotesTokens, func(n taskman.TurnNote) int {
			return contextengine.EstimateTokens(n.Text)
		})
		if len(picked) > 0 {
			var noteLines []string
			for _, n := range picked {
				noteLines = append(noteLines, "- "+strings.TrimSpace(n.Text))
			}
			txt += "\n" + strings.Join(noteLines, "\n")
		}
		actRecs = append(actRecs, contextengine.RecordLine{
			SessionKey: "agent:" + charID + ":tasks",
			Timestamp:  curTask.StartedAtMS,
			Text:       txt,
		})
	}
	if len(actRecs) > 0 {
		activityBlock, _ = contextengine.RenderLedgerRecords(actRecs, curSimMS, actCutoff, d.TailChatTokens, d.ActivityTrimTo, nil, wordsFrom, nil)
	}
	// Include in-person company & huddles via messaging.Service (`context-engine/register.ts:363-393`).
	if s.msgSvc != nil && curTask.ID != "" {
		if comp := s.msgSvc.Company(charID, curTask.StartedAtMS, curSimMS); len(comp) > 0 {
			var names []string
			for _, cp := range comp {
				names = append(names, s.actorName(cp.ID))
			}
			activityBlock += "\nWith you during this activity: " + strings.Join(names, ", ")
		}
	}

	// 2. Chat tail within TailMinutes=60 & TailChatTokens=2000 (including active huddles & talkedInPerson).
	tailCutoff := curSimMS - int64(d.TailMinutes)*60_000
	shownText := make(map[string]bool)
	if s.msgSvc != nil {
		sk := s.canonicalSendSessionKey(charID, activeChatID)
		tailKeys := []string{sk}
		for _, hk := range s.msgSvc.Huddles(charID, true) {
			tailKeys = append(tailKeys, hk)
		}
		for _, tk := range s.msgSvc.TalkedInPerson(charID, curSimMS-int64(d.TailOtherChatsMinutes)*60_000) {
			tailKeys = append(tailKeys, tk)
		}
		lines := s.msgSvc.RecentLines(charID, tailKeys, curSimMS, nil, messaging.TailShape{
			ClosedChunks: d.TailClosedChunks,
			Minutes:      int64(d.TailMinutes),
			MaxTokens:    d.TailChatTokens,
		})
		for _, cl := range lines {
			shownText[strings.TrimSpace(cl.Text)] = true
			tailLines = append(tailLines, contextengine.RecordLine{
				SessionKey: cl.SessionKey,
				Timestamp:  cl.Timestamp,
				Sender:     cl.Sender,
				SenderName: cl.SenderName,
				Text:       cl.Text,
			})
		}
	}
	if len(tailLines) == 0 {
		rawHist, _ := s.store.RecentMessages(activeChatID, 30)
		for i := len(rawHist) - 1; i >= 0; i-- {
			h := rawHist[i]
			tsMS := int64(h.SimTime * 1000)
			if tsMS > 0 && tsMS < tailCutoff && len(tailLines) >= 6 {
				continue
			}
			shownText[strings.TrimSpace(h.Content)] = true
			tailLines = append(tailLines, contextengine.RecordLine{
				SessionKey: "agent:" + charID + ":chat:" + activeChatID,
				Timestamp:  tsMS,
				Sender:     h.ActorID,
				SenderName: s.actorName(h.ActorID),
				Text:       h.Content,
			})
		}
	}
	if len(tailLines) > 0 {
		tailBlock, _ = contextengine.RenderLedgerRecords(tailLines, curSimMS, 0, d.TailTokens, d.ActivityTrimTo, nil, 0, nil)
	}

	// 3. Other chats / Inbox via messaging.Service.Inbox (`InboxRows=8`, `InboxHours=16`, `InboxOwnHours=1`).
	inboxCutoff := curSimMS - int64(d.InboxHours)*3_600_000
	ownCutoff := curSimMS - int64(d.InboxOwnHours)*3_600_000
	var inboxLines []string
	if s.msgSvc != nil {
		for _, row := range s.msgSvc.Inbox(charID, inboxCutoff, ownCutoff) {
			if len(inboxLines) >= d.InboxRows {
				break
			}
			addr := row.SessionKey
			if _, after, ok := strings.Cut(addr, ":chat:"); ok && after != "" {
				addr = "chat:" + after
			}
			names := make([]string, 0, len(row.Others))
			for _, oid := range row.Others {
				names = append(names, s.actorName(oid))
			}
			label := strings.TrimSpace(row.Title)
			switch {
			case label != "" && len(names) > 0:
				label = fmt.Sprintf("%s (%s, %s)", label, strings.Join(names, ", "), addr)
			case label != "":
				label = fmt.Sprintf("%s (%s)", label, addr)
			case len(names) > 0:
				label = fmt.Sprintf("%s (%s)", strings.Join(names, ", "), addr)
			default:
				label = addr
			}
			badge := ""
			if row.Unread > 0 {
				badge = fmt.Sprintf(" [%d unread, unreplied]", row.Unread)
			} else if row.Last.Sender != charID {
				badge = " (unreplied)"
			}
			clip := contextengine.ClipLine(row.Last.Text, d.InboxLineTokens)
			inboxLines = append(inboxLines, fmt.Sprintf("- %s%s [%s] %s: %s", label, badge, contextengine.FormatClock(row.Last.Timestamp, curSimMS), row.Last.SenderName, clip))
		}
	}
	if len(inboxLines) == 0 {
		chatsMu.Lock()
		allChats := s.loadChats()
		chatsMu.Unlock()
		for _, ch := range allChats {
			if ch.ID == activeChatID || len(inboxLines) >= d.InboxRows {
				continue
			}
			last, _ := s.store.RecentMessages(ch.ID, 1)
			if len(last) == 0 {
				continue
			}
			m := last[0]
			tsMS := int64(m.SimTime * 1000)
			cutoff := inboxCutoff
			if m.ActorID == charID {
				cutoff = ownCutoff
			}
			if tsMS > 0 && tsMS < cutoff {
				continue
			}
			clip := contextengine.ClipLine(m.Content, d.InboxLineTokens)
			inboxLines = append(inboxLines, fmt.Sprintf("- %s (%s): %s: %s", ch.Name, contextengine.FormatClock(tsMS, curSimMS), s.actorName(m.ActorID), clip))
		}
	}
	inboxBlock = strings.Join(inboxLines, "\n")

	// 4. Earlier episodes via messaging.Service.Episodes + MessageDB FTS5 chunks (`EpisodeHours=72`, `EpisodeCount=4`, `EpisodeTokens=1200`).
	if s.msgSvc != nil && strings.TrimSpace(userText) != "" {
		maxEp := d.EpisodeCount
		eps := s.msgSvc.Episodes(charID, messaging.EpisodeSearchQuery{
			Texts:   []string{userText},
			Recency: &messaging.EpisodeRecency{Now: curSimMS, Since: curSimMS - int64(d.EpisodeHours)*3_600_000},
			Limits:  &messaging.EpisodeLimits{MaxEpisodes: &maxEp},
		}, d.EpisodeTokens)
		var epParts []string
		for _, ep := range eps {
			var ls []string
			for _, ln := range ep.Lines {
				if t := strings.TrimSpace(ln.Text); t != "" && !shownText[t] {
					ls = append(ls, fmt.Sprintf("%s: %s", ln.SenderName, t))
				}
			}
			if len(ls) > 0 {
				epParts = append(epParts, fmt.Sprintf("[%s]\n%s", ep.ChatID, strings.Join(ls, "\n")))
			}
		}
		episodeBlock = strings.Join(epParts, "\n\n")
	}
	if episodeBlock == "" && s.msgDB != nil && strings.TrimSpace(userText) != "" {
		_ = s.msgDB.CloseQuiet(curSimMS)
		epCutoff := curSimMS - int64(d.EpisodeHours)*3_600_000
		if found, err := s.msgDB.SearchChunks(userText, charID, d.EpisodeCount*2); err == nil && len(found) > 0 {
			var epParts []string
			spent := 0
			for _, fc := range found {
				if fc.Chunk.LastAt > 0 && fc.Chunk.LastAt < epCutoff {
					continue
				}
				txt := strings.TrimSpace(fc.Chunk.Text)
				if txt == "" || shownText[txt] {
					continue
				}
				tok := contextengine.EstimateTokens(txt)
				if spent+tok > d.EpisodeTokens {
					break
				}
				spent += tok
				epParts = append(epParts, fmt.Sprintf("[%s %s]\n%s", fc.Chunk.ChatID, contextengine.FormatClock(fc.Chunk.FirstAt, curSimMS), txt))
				if len(epParts) >= d.EpisodeCount {
					break
				}
			}
			episodeBlock = strings.Join(epParts, "\n\n")
		}
	}
	return activityBlock, tailBlock, inboxBlock, episodeBlock, tailLines
}
