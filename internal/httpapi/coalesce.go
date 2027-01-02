package httpapi

import (
	"context"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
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
	judged      bool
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
	Judged      bool     `json:"judged,omitempty"`
}

type coalesceBucket struct {
	items   []queuedStimulus
	timer   *time.Timer
	readyAt time.Time
}

// turnScheduler implements real coalesceWindowMs + midTurnGatherMs batching
// matching kazusa-ref `perception/perception.ts` & `perception/types.ts`.
type turnScheduler struct {
	mu            sync.Mutex
	pending       map[string]*coalesceBucket // key: charID + "\x00" + chatID
	active        map[string]int             // ref-count per charID so overlapping turns never clear early
	midTurn       map[string]*coalesceBucket // key: charID
	coalesceDelay time.Duration              // 0 => derive from perception.CoalesceDelayMS
	midTurnDelay  time.Duration              // 0 => derive from perception.DefaultConfig().MidTurnGatherMS
	flushFn       func(batch []queuedStimulus)
	steerCheckFn  func(q queuedStimulus) // mid-speech STEER evaluator
}

func newTurnScheduler(flush func(batch []queuedStimulus)) *turnScheduler {
	return &turnScheduler{
		pending: make(map[string]*coalesceBucket),
		active:  make(map[string]int),
		midTurn: make(map[string]*coalesceBucket),
		flushFn: flush,
	}
}

func (ts *turnScheduler) isTurnActive(charID string) bool {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.active[charID] > 0
}

func (ts *turnScheduler) markStart(charID string) {
	ts.mu.Lock()
	ts.active[charID]++
	ts.mu.Unlock()
}

func (ts *turnScheduler) markEnd(charID string) {
	ts.mu.Lock()
	if ts.active[charID] > 1 {
		ts.active[charID]--
		ts.mu.Unlock()
		return
	}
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
		// Group mid-turn items by chatID so cross-chat deliveries never merge IDs under the wrong sessionKey.
		order := make([]string, 0, len(batch))
		byChat := make(map[string][]queuedStimulus)
		for _, it := range batch {
			if _, ok := byChat[it.chatID]; !ok {
				order = append(order, it.chatID)
			}
			byChat[it.chatID] = append(byChat[it.chatID], it)
		}
		for _, cid := range order {
			ts.flushFn(byChat[cid])
		}
	}
}

func (ts *turnScheduler) enqueue(q queuedStimulus, delay time.Duration) {
	ts.mu.Lock()
	if ts.active[q.charID] > 0 {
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
	if ts.coalesceDelay > 0 {
		delay = ts.coalesceDelay
	}
	// Match perception/perception.ts:766-787: keep the fixed first-arrival window
	// so continuous traffic cannot starve a character. Only tighten if the new item is due sooner.
	newReadyAt := time.Now().Add(delay)
	if b.timer != nil && !newReadyAt.Before(b.readyAt) {
		ts.mu.Unlock()
		return
	}
	if b.timer != nil {
		b.timer.Stop()
	}
	b.readyAt = newReadyAt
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
		if ts.active[q.charID] > 0 {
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
	allJudged := true
	for _, it := range batch {
		if !it.judged {
			allJudged = false
		}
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
	last.judged = allJudged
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
	label := core.PersonLabel(senderName, senderID)
	return fmt.Sprintf("[%s]\n- [%s %s] (%s): %s",
		contextengine.FormatSimTime(simMS),
		label,
		contextengine.FormatSimTime(simMS),
		hdr,
		strings.TrimSpace(text),
	)
}

// formatIncomingDeliveryBatch mirrors `perception/perception.ts:496-512`:
// each chat item keeps its own sender/timestamp line, and silence checks omit self-sender framing.
func formatIncomingDeliveryBatch(batch []queuedStimulus, fallbackSK string, fallbackSimMS int64) string {
	if len(batch) == 0 {
		return ""
	}
	if len(batch) == 1 {
		it := batch[0]
		sk := it.sessionKey
		if sk == "" {
			sk = fallbackSK
		}
		if strings.HasPrefix(it.planID, "silence-") {
			hdr := sk
			if _, after, ok := strings.Cut(sk, ":chat:"); ok && after != "" {
				hdr = "chat:" + after
			}
			return fmt.Sprintf("[%s]\n- (%s): %s", contextengine.FormatSimTime(it.simMS), hdr, strings.TrimSpace(it.text))
		}
		return formatIncomingDeliveryLine(it.senderID, it.senderName, sk, it.text, it.simMS)
	}
	lines := make([]string, 0, len(batch))
	for _, it := range batch {
		txt := strings.TrimSpace(it.text)
		if txt == "" {
			continue
		}
		sk := it.sessionKey
		if sk == "" {
			sk = fallbackSK
		}
		hdr := sk
		if _, after, ok := strings.Cut(sk, ":chat:"); ok && after != "" {
			hdr = "chat:" + after
		}
		if strings.HasPrefix(it.planID, "silence-") {
			lines = append(lines, fmt.Sprintf("- (%s): %s", hdr, txt))
			continue
		}
		lines = append(lines, fmt.Sprintf("- [%s %s] (%s): %s",
			core.PersonLabel(it.senderName, it.senderID),
			contextengine.FormatSimTime(it.simMS),
			hdr,
			txt,
		))
	}
	if len(lines) == 0 {
		return ""
	}
	return fmt.Sprintf("[%s]\n%s", contextengine.FormatSimTime(fallbackSimMS), strings.Join(lines, "\n"))
}

// classifyProviderFailure mirrors `providers/pause.ts` credit/key exhaustion detection.
// Transient rate-limits (429 without quota), 5xx errors, and timeouts return ok=false.
// Matches structured HTTP status codes (e.g. `HTTP 402`, `HTTP 401`) rather than bare digits.
func classifyProviderFailure(errMsg string) (reason, message string, ok bool) {
	low := strings.ToLower(strings.TrimSpace(errMsg))
	if low == "" {
		return "", "", false
	}
	hasHTTP := func(code string) bool {
		return strings.Contains(low, "http "+code) ||
			strings.Contains(low, "http/"+code) ||
			strings.Contains(low, "status "+code) ||
			strings.Contains(low, "status: "+code) ||
			strings.Contains(low, "status="+code) ||
			strings.Contains(low, "code "+code) ||
			strings.Contains(low, "code: "+code)
	}
	switch {
	case hasHTTP("402"),
		strings.Contains(low, "payment required"),
		strings.Contains(low, "insufficient_quota"),
		strings.Contains(low, "insufficient credit"),
		strings.Contains(low, "credit balance"),
		strings.Contains(low, "billing_not_active"),
		strings.Contains(low, "billing hard limit"):
		return "credit", "Provider reported exhausted credit or billing limit: " + clipErr(errMsg), true
	case hasHTTP("401"),
		strings.Contains(low, "unauthorized"),
		strings.Contains(low, "invalid api key"),
		strings.Contains(low, "invalid_api_key"),
		strings.Contains(low, "auth_permanent"),
		strings.Contains(low, "authentication_error"):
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
	// Any incoming message in this chat ends a pending silence follow-up timer.
	if m.senderID != "" && m.senderID != m.charID && !strings.HasPrefix(m.planID, "silence-") {
		s.cancelSilenceFollowup(m.charID, m.chatID)
	}
	sk := m.sessionKey
	if sk == "" {
		sk = s.canonicalSendSessionKey(m.charID, m.chatID)
	}
	isSysAgent := s.isConsoleTurn(m.charID, m.chatID, sk)
	// Match #291 (`perception/perception.ts:1544`): wait until models are ready (console included).
	if s.modelsReady != nil && !s.modelsReady() {
		s.saveDeferredStimulus(m.charID, persistedDeferredStimulus{
			ChatID:      m.chatID,
			SessionKey:  sk,
			DeliveryIDs: m.deliveryIDs,
			SenderID:    m.senderID,
			SenderName:  m.senderName,
			Text:        m.text,
			SimMS:       m.simMS,
			DueSimMS:    m.simMS,
			IsGroup:     m.isGroup,
			ByPlayer:    m.byPlayer,
			Judged:      m.judged,
		})
		return
	}
	// Match perception/perception.ts:1482-1485 & 1537-1538: while the world clock is paused,
	// normal characters persist incoming stimuli until clock resume instead of dropping them.
	if !isSysAgent && (s.stage == nil || s.stage.Get(m.charID).PlayedBy == "") {
		spd := 0.0
		if s.clk != nil {
			spd = s.clk.Now().Speed
		} else if running, sp, _ := s.world.State(); running {
			spd = sp
		}
		if spd <= 0 {
			s.saveDeferredStimulus(m.charID, persistedDeferredStimulus{
				ChatID:      m.chatID,
				SessionKey:  sk,
				DeliveryIDs: m.deliveryIDs,
				SenderID:    m.senderID,
				SenderName:  m.senderName,
				Text:        m.text,
				SimMS:       m.simMS,
				DueSimMS:    m.simMS,
				IsGroup:     m.isGroup,
				ByPlayer:    m.byPlayer,
				Judged:      m.judged,
			})
			return
		}
	}
	fromPlayer := m.byPlayer || strings.HasPrefix(m.senderID, "user:") || strings.HasPrefix(m.senderID, "guest:")
	if fromPlayer && !isSysAgent {
		s.notePlayerContact(m.charID, m.simMS)
	}
	// Match perception/perception.ts:1973-2045 (#280): slowed characters hold non-prompt stimuli
	// unjudged until their next paced turn, saving both decision & LLM calls.
	if !isSysAgent && !fromPlayer {
		if notBefore, slowed := s.slowedUntil(m.charID, m.simMS); slowed && notBefore > m.simMS {
			_, senderSlowed := s.slowedUntil(m.senderID, m.simMS)
			prompt := s.isHuddleOpening(m.chatID) || !senderSlowed
			if !prompt {
				s.saveDeferredStimulus(m.charID, persistedDeferredStimulus{
					ChatID:      m.chatID,
					SessionKey:  sk,
					DeliveryIDs: m.deliveryIDs,
					SenderID:    m.senderID,
					SenderName:  m.senderName,
					Text:        m.text,
					SimMS:       m.simMS,
					DueSimMS:    notBefore,
					IsGroup:     m.isGroup,
					ByPlayer:    m.byPlayer,
				})
				m.sessionKey = sk
				s.scheduleDeferredWake(m, notBefore-m.simMS)
				return
			}
		}
	}
	// Match perception/perception.ts:1543-1545, 1703-1706 & 1897-1948:
	// systemAgent (e.g. ARONA) bypasses attention decision rubric & HoldBack completely;
	// items already judged (DEFER/latency wakeup or silence LOOK) deliver without re-judging.
	if s.perception != nil && !isSysAgent && !m.judged {
		verdict := s.decideIncoming(context.Background(), m.charID, m.chatID, m.senderID, m.senderName, m.text, m.simMS, m.isGroup, m.byPlayer)
		if verdict.Choice == "DEFER" || (verdict.Choice == "IGNORE" && (!m.byPlayer || verdict.Rests)) {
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
					Judged:      true,
				})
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
			tuned := ""
			if verdict.TunedOut {
				tuned = m.chatID
			}
			s.perception.RecordIgnored(m.charID, out, items, tuned)
			return
		}
		// Apply rubric response latency delay (`when: "later"` / `verdict.DelayMS`) for non-huddles via real wakeup timer.
		if !m.byPlayer && !strings.HasPrefix(m.chatID, "huddle:") && verdict.DelayMS > 0 {
			if verdict.DelayMS > 5_000 {
				dueSimMS := m.simMS + verdict.DelayMS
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
					Judged:      true,
				})
				m.sessionKey = sk
				s.scheduleDeferredWake(m, verdict.DelayMS)
				return
			}
			spd := 1.0
			if s.clk != nil {
				if sp := s.clk.Now().Speed; sp > 0 {
					spd = sp
				}
			}
			wait := time.Duration(float64(verdict.DelayMS)/spd) * time.Millisecond
			if wait > 50*time.Millisecond {
				time.Sleep(wait)
			}
		}
		// Match perception/perception.ts:2321-2326: TuneOut applies independently of DEFER/IGNORE.
		if s.perception != nil && verdict.TunedOut {
			s.perception.RecordIgnored(m.charID, "ignored", nil, m.chatID)
		}
		// Match perception/perception.ts:2380-2385: mark owed strictly when player/urgent/needed.
		if m.byPlayer || verdict.Owed {
			s.perception.MarkOwed(m.charID, sk, m.simMS)
		}
	}
	// Always consume matching pending items from PerceptionEngine before delivering via turnQ
	// (including console/judged items) so a concurrent tick Drain() cannot double-deliver.
	if s.perception != nil {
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
		} else {
			fj := s.judgeSpeechWithRubric(m.charID, m.chatID, m.senderID, m.senderName, m.text, m.simMS, m.baseURL, m.apiKey, m.model)
			switch fj {
			case perception.FloorCutIn:
				choice = messaging.FloorCutIn
				if s.turns != nil {
					s.turns.ReopenActivityChoice(m.charID)
				}
			case perception.FloorNext:
				choice = messaging.FloorNext
			default:
				choice = messaging.FloorWait
			}
		}
		// Match messaging/floor.ts:101-117 & 183-195: CUT_IN calls cutIn() directly, never take().
		if choice == messaging.FloorCutIn {
			s.floors.CutIn(m.chatID, m.charID, m.planID)
		} else {
			fctx, fcancel := context.WithTimeout(context.Background(), 30*time.Second)
			err := s.floors.Take(fctx, m.chatID, messaging.FloorClaim{AgentID: m.charID, PlanID: m.planID, Choice: choice}, nil)
			fcancel()
			if err != nil {
				log.Printf("[floor] Take timed out/failed for %s in %s: %v — delivering turn anyway", m.charID, m.chatID, err)
			}
		}
	}
	turnPrompt := m.text
	if sk != "" && m.senderID != "" && !strings.HasPrefix(m.chatID, "tasks:") {
		turnPrompt = formatIncomingDeliveryBatch(batch, sk, m.simMS)
	}
	// Match perception/perception.ts:2567-2615,2758-2763: inject task-lifecycle guidance
	// on chat/huddle turns when the character has no active/unfinished task.
	if !isSysAgent && !strings.HasPrefix(m.chatID, "tasks:") {
		var curTask taskman.ActiveTask
		hasActive := s.store != nil && s.store.GetAgentJSON(m.charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(m.simMS)
		if !hasActive {
			if lc, ok := s.skillTextLoader(m.charID).LoadBody("task-lifecycle"); ok && strings.TrimSpace(lc) != "" {
				turnPrompt += "\n\n" + strings.TrimSpace(lc)
			}
		}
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
	retryMS := s.pluginPerceptionConfig().HandoffRetryMS
	if retryMS <= 0 {
		retryMS = 30_000
	}
	time.AfterFunc(time.Duration(retryMS)*time.Millisecond, func() {
		s.perception.Settle(d)
	})
}

func (s *Server) coalesceDelayFor(charID string, item perception.PendingItem) time.Duration {
	cfgWin := s.pluginPerceptionConfig().CoalesceWindowMS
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
	// 2. Active on-screen chat (non-huddle phone chat currently open/composing) uses ON_SCREEN_* windows.
	if s.msgSvc != nil && item.IsChatLine() && !item.IsHuddle() {
		if cur, ok := s.msgSvc.CurrentSpeech(charID); ok && cur != nil && cur.SessionKey != "" {
			if perception.FormatSessionHeader(cur.SessionKey) == perception.FormatSessionHeader(item.SessionKey) {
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

// evaluateMidSpeechSteer runs `attention_allocation` (`IGNORE` | `STEER` | `QUEUE_NEXT` | `DEFER`)
// whenever a stimulus arrives during an active turn — both mid-thought (`CurrentSpeech == nil`)
// and mid-speech (`CurrentSpeech != nil`), matching `perception/perception.ts:2057,2154-2162`.
func (s *Server) evaluateMidSpeechSteer(q queuedStimulus) {
	if s.msgSvc == nil {
		return
	}
	sk := q.sessionKey
	if sk == "" {
		sk = s.canonicalSendSessionKey(q.charID, q.chatID)
	}
	if s.isConsoleTurn(q.charID, q.chatID, sk) {
		return
	}
	cur, _ := s.msgSvc.CurrentSpeech(q.charID)
	// Match perception/perception.ts:1614-1627: only steer immediately for the chat currently on screen.
	if cur != nil && cur.SessionKey != "" && !strings.Contains(sk, ":chat:huddle:") {
		if perception.FormatSessionHeader(cur.SessionKey) != perception.FormatSessionHeader(sk) {
			return
		}
	}
	v := s.decideAttentionAllocation(context.Background(), q.charID, q.chatID, q.senderID, q.senderName, q.text, q.simMS, cur, q.isGroup, q.byPlayer && !q.isGroup)
	// Bail out if the item was already drained/removed while the decision call was in flight.
	stillPending := false
	if s.turnQ != nil {
		s.turnQ.mu.Lock()
		if mb := s.turnQ.midTurn[q.charID]; mb != nil {
			for _, it := range mb.items {
				if it.planID == q.planID {
					stillPending = true
					break
				}
			}
		}
		s.turnQ.mu.Unlock()
	}
	if !stillPending {
		return
	}
	removeFromMidTurn := func() {
		if s.turnQ == nil {
			return
		}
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
	switch v.Choice {
	case "STEER":
		if cur == nil {
			return
		}
		// Match perception/perception.ts:2660-2690: prefer CarryOne so mid-speech steers
		// live in ps.Carried and survive if the interrupted turn fails before reading them.
		carried := false
		if s.perception != nil {
			carried = s.perception.CarryOne(q.charID, perception.PendingItem{
				ID: q.planID, SessionKey: sk, Sender: q.senderID, SenderName: q.senderName,
				Text: q.text, Timestamp: q.simMS, ByPlayer: q.byPlayer, OneToOne: !q.isGroup,
			})
		}
		if !carried {
			msg := formatIncomingDeliveryLine(q.senderID, q.senderName, sk, q.text, q.simMS)
			carried = s.msgSvc.Interrupt(q.charID, &messaging.SpeechHandoff{
				Message: msg,
				AtPause: false,
			})
		}
		if carried {
			s.markStimuliRead(q.charID, sk, q.deliveryIDs)
			if s.turns != nil {
				s.turns.ReopenActivityChoice(q.charID)
			}
			removeFromMidTurn()
		}
	case "IGNORE":
		if q.byPlayer {
			return
		}
		removeFromMidTurn()
		if s.perception != nil {
			s.perception.RecordIgnored(q.charID, "ignored", []perception.PendingItem{{
				ID: q.planID, SessionKey: sk, Sender: q.senderID, SenderName: q.senderName,
				Text: q.text, Timestamp: q.simMS, ByPlayer: q.byPlayer, OneToOne: !q.isGroup,
			}}, "")
		}
	case "DEFER":
		if q.byPlayer && !v.Asleep {
			return
		}
		removeFromMidTurn()
		deferMS := int64(v.DeferMinutes) * 60_000
		if deferMS <= 0 {
			deferMS = 5 * 60_000
		}
		var curTask taskman.ActiveTask
		taskID := ""
		if s.store != nil && s.store.GetAgentJSON(q.charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(q.simMS) {
			taskID = curTask.ID
		}
		s.saveDeferredStimulus(q.charID, persistedDeferredStimulus{
			ChatID: q.chatID, SessionKey: sk, DeliveryIDs: q.deliveryIDs,
			SenderID: q.senderID, SenderName: q.senderName, Text: q.text,
			SimMS: q.simMS, DueSimMS: q.simMS + deferMS, TaskID: taskID,
			IsGroup: q.isGroup, ByPlayer: q.byPlayer, Judged: true,
		})
		q.sessionKey = sk
		s.scheduleDeferredWake(q, deferMS)
	}
}

func (s *Server) cancelSilenceFollowup(charID, chatID string) {
	if charID == "" || chatID == "" {
		return
	}
	key := charID + "\x00" + chatID
	s.silenceMu.Lock()
	if t, ok := s.silenceTimers[key]; ok {
		t.Stop()
		delete(s.silenceTimers, key)
	}
	s.silenceMu.Unlock()
}

// scheduleSilenceFollowup arms a silence check timer after charID sends a DM (`perception.ts:1950,2218`).
// When nobody answers within FirstSilenceMS / Patience, the character evaluates `left` rubric and
// either drops it (`LEAVE_IT`), waits longer (`WAIT`), or wakes to follow up (`LOOK`) + schedules NextSilenceLook.
func (s *Server) scheduleSilenceFollowup(charID, chatID, sessionKey, msgID, text string, sinceMS int64, looks int, delaySimMS int64) {
	if s.turnQ == nil || charID == "" || !strings.HasPrefix(chatID, "direct:") {
		return
	}
	againMax := len(perception.DefaultAgainConfig().Minutes)
	if pr := s.loadPerceptionRubric(charID); pr != nil && len(pr.Again.Minutes) > 0 {
		againMax = len(pr.Again.Minutes)
	}
	if looks >= againMax {
		return
	}
	if delaySimMS <= 0 {
		delaySimMS = perception.FirstSilenceMS
	}
	spd := 0.0
	if s.clk != nil {
		spd = s.clk.Now().Speed
	} else if s.world != nil {
		if running, sp, _ := s.world.State(); running {
			spd = sp
		}
	}
	if spd <= 0 {
		return
	}
	realWait := time.Duration(float64(delaySimMS)/spd) * time.Millisecond
	if realWait < 2*time.Second {
		realWait = 2 * time.Second
	}
	key := charID + "\x00" + chatID
	s.silenceMu.Lock()
	if s.silenceTimers == nil {
		s.silenceTimers = make(map[string]*time.Timer)
	}
	if prev, ok := s.silenceTimers[key]; ok {
		prev.Stop()
	}
	s.silenceTimers[key] = time.AfterFunc(realWait, func() {
		s.silenceMu.Lock()
		delete(s.silenceTimers, key)
		s.silenceMu.Unlock()
		if s.stage != nil && !s.stage.IsAIControlled(charID) {
			return
		}
		if s.clk != nil && s.clk.Now().Speed <= 0 {
			return
		}
		// Verify nobody has replied since charID's last text.
		if s.msgSvc != nil {
			h := s.msgSvc.GetChatHistory(chatID, charID, nil, 5)
			if len(h.Messages) == 0 {
				return
			}
			last := h.Messages[len(h.Messages)-1]
			if last.SenderID != charID {
				return
			}
		}
		nowMS := s.currentSimMS()
		// Match perception/perception.ts:2012-2026: don't wonder at a slowed friend's silence
		// before that friend has had a turn + FIRST_SILENCE_MS.
		if peerID := strings.TrimPrefix(chatID, "direct:"); peerID != "" && peerID != chatID {
			if pNB, pSlow := s.slowedUntil(peerID, nowMS); pSlow && pNB > nowMS {
				var pPace perception.PaceRecord
				hasP := s.store != nil && s.store.GetAgentJSON(peerID, "pace", &pPace)
				if !hasP || pPace.TurnAt < sinceMS {
					waitUntil := pNB + perception.FirstSilenceMS
					if waitUntil > nowMS {
						s.scheduleSilenceFollowup(charID, chatID, sessionKey, msgID, text, sinceMS, looks, waitUntil-nowMS)
						return
					}
				}
			}
		}
		sv := s.decideSilence(context.Background(), charID, chatID, text, sinceMS, nowMS, looks)
		// Match perception/perception.ts:1885-1896: re-confirm after the decision returns so a reply
		// arriving while decideSilence was in flight cancels the follow-up.
		if s.msgSvc != nil {
			h := s.msgSvc.GetChatHistory(chatID, charID, nil, 5)
			if len(h.Messages) == 0 || h.Messages[len(h.Messages)-1].SenderID != charID {
				return
			}
		}
		switch sv.Action {
		case "WAIT":
			if sv.LookAt > nowMS {
				s.scheduleSilenceFollowup(charID, chatID, sessionKey, msgID, text, sinceMS, looks, sv.LookAt-nowMS)
			}
		case "LOOK":
			bURL, apiKey, mdl := s.loadLLMConfig("")
			if bURL == "" || mdl == "" {
				return
			}
			nextItem := perception.NextSilenceLook(perception.PendingItem{
				ID: msgID, SessionKey: sessionKey, Sender: charID, SenderName: s.actorName(charID), Text: text,
				Silence: &perception.SilenceMeta{MessageID: msgID, Looks: looks, Since: sinceMS},
			}, nowMS)
			minsSilent := int(math.Max(1, math.Round(float64(nowMS-sinceMS)/60_000.0)))
			s.turnQ.enqueue(queuedStimulus{
				chatID:     chatID,
				sessionKey: sessionKey,
				charID:     charID,
				planID:     fmt.Sprintf("silence-%s-%d", msgID, looks),
				senderID:   charID,
				senderName: s.actorName(charID),
				text:       fmt.Sprintf("[No reply yet after %d sim minutes to your last message in this chat. Follow up only if it still feels natural, or let it rest.]", minsSilent),
				simMS:      nowMS,
				isGroup:    false,
				byPlayer:   false,
				baseURL:    bURL,
				apiKey:     apiKey,
				model:      mdl,
				judged:     true,
			}, 250*time.Millisecond)
			if nextItem.Silence != nil {
				s.scheduleSilenceFollowup(charID, chatID, sessionKey, nextItem.Silence.MessageID, text, nowMS, nextItem.Silence.Looks, perception.FirstSilenceMS)
			}
		}
	})
	s.silenceMu.Unlock()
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
	if s.clk != nil && s.clk.Now().Speed <= 0 {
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
			judged:      it.Judged,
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
