package messaging

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/perception"
)

type SpeechBubble struct {
	Text    string          `json:"text"`
	Type    string          `json:"type,omitempty"`
	Face    *MessageFace    `json:"face,omitempty"`
	Sticker *MessageSticker `json:"sticker,omitempty"`
	Voice   *MessageVoice   `json:"voice,omitempty"`
}

type SpeechParams struct {
	RequestID  string         `json:"requestId"`
	SessionKey string         `json:"sessionKey,omitempty"`
	Members    []string       `json:"members,omitempty"`
	Title      string         `json:"title,omitempty"`
	Aloud      bool           `json:"aloud,omitempty"`
	Messages   []SpeechBubble `json:"messages"`
}

type OutboxPlan struct {
	ID         string       `json:"id"`
	Sender     string       `json:"sender"`
	SenderName string       `json:"senderName"`
	Params     SpeechParams `json:"params"`
}

type OutboxStore interface {
	Save(plan OutboxPlan) error
	Get(id string) (OutboxPlan, bool)
	Delete(id string) error
	List() []OutboxPlan
}

// SQLiteOutbox persists unfinished multi-bubble plans inside the MessageStore SQLite DB.
type SQLiteOutbox struct {
	mu    sync.Mutex
	store *MessageStore
}

func NewSQLiteOutbox(ms *MessageStore) (*SQLiteOutbox, error) {
	if ms == nil {
		return nil, errors.New("message store required")
	}
	ms.mu.Lock()
	_, err := ms.db.Exec(`CREATE TABLE IF NOT EXISTS outbox_plans (id TEXT PRIMARY KEY, body TEXT NOT NULL)`)
	ms.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &SQLiteOutbox{store: ms}, nil
}

func (o *SQLiteOutbox) Save(plan OutboxPlan) error {
	raw, err := json.Marshal(plan)
	if err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	o.store.mu.Lock()
	defer o.store.mu.Unlock()
	_, err = o.store.db.Exec(`INSERT OR REPLACE INTO outbox_plans (id, body) VALUES (?, ?)`, plan.ID, string(raw))
	return err
}

func (o *SQLiteOutbox) Get(id string) (OutboxPlan, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.store.mu.Lock()
	defer o.store.mu.Unlock()
	var raw string
	if err := o.store.db.QueryRow(`SELECT body FROM outbox_plans WHERE id = ?`, id).Scan(&raw); err != nil {
		return OutboxPlan{}, false
	}
	var p OutboxPlan
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return OutboxPlan{}, false
	}
	return p, true
}

func (o *SQLiteOutbox) Delete(id string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.store.mu.Lock()
	defer o.store.mu.Unlock()
	_, err := o.store.db.Exec(`DELETE FROM outbox_plans WHERE id = ?`, id)
	return err
}

func (o *SQLiteOutbox) List() []OutboxPlan {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.store.mu.Lock()
	defer o.store.mu.Unlock()
	rows, err := o.store.db.Query(`SELECT body FROM outbox_plans ORDER BY id`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []OutboxPlan
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err == nil {
			var p OutboxPlan
			if json.Unmarshal([]byte(raw), &p) == nil {
				out = append(out, p)
			}
		}
	}
	return out
}

type SpeechResult struct {
	Status     string   `json:"status"` // "delivered" | "pending" | "interrupted"
	ChatID     string   `json:"chatId,omitempty"`
	SessionKey string   `json:"sessionKey"`
	Recipients []string `json:"recipients"`
	MessageIDs []string `json:"messageIds"`
	Said       []string `json:"said"`
	Unsaid     []string `json:"unsaid"`
	Heard      string   `json:"heard,omitempty"`
	Meanwhile  string   `json:"meanwhile,omitempty"`
	Unheard    string   `json:"unheard,omitempty"`
	Ended      string   `json:"ended,omitempty"`
}

type SpeechHandoff struct {
	Message string
	AtPause bool
}

type CurrentSpeech struct {
	SessionKey string   `json:"sessionKey,omitempty"`
	Medium     string   `json:"medium,omitempty"`
	State      string   `json:"state"` // "waiting_for_floor" | "composing"
	Said       []string `json:"said"`
	Unsaid     []string `json:"unsaid"`
}

type activeSpeech struct {
	mu              sync.Mutex
	planID          string
	cancel          context.CancelFunc
	hurry           chan struct{}
	hurryOnce       sync.Once
	ended           chan struct{}
	endOnce         sync.Once
	planned         []string
	said            []string
	sessionKey      string
	medium          string
	composing       string
	waitingForFloor bool
	yielding        bool
	meanwhile       string
	interrupted     bool
}

func (s *activeSpeech) markHurry() {
	s.hurryOnce.Do(func() { close(s.hurry) })
}

func (s *activeSpeech) markEnded() {
	s.endOnce.Do(func() { close(s.ended) })
}

// SpeechHooks holds optional timing, outbox, and floor-judgment hooks for Speak/Play.
type SpeechHooks struct {
	Outbox      OutboxStore
	Rates       ComposingRates
	JudgeSpeech func(agentID string, facts *FloorFacts) FloorChoice
	SleepSim    func(ctx context.Context, ms int64, hurry <-chan struct{}) (paced bool)
	Speaking    func(agentID string, speaking bool)
}

func (m *Service) SetSpeechHooks(h SpeechHooks) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if h.Rates.Speaking.Letters == 0 {
		h.Rates = DefaultComposingRates()
	}
	m.speechHooks = h
}

func (m *Service) getSpeechHooks() SpeechHooks {
	m.mu.Lock()
	defer m.mu.Unlock()
	h := m.speechHooks
	if h.Rates.Speaking.Letters == 0 {
		h.Rates = DefaultComposingRates()
	}
	return h
}

func bubbleReadAs(b SpeechBubble) string {
	return ReadAs(b.Type, b.Text, stickerName(b.Sticker), voiceSound(b.Voice))
}

func (m *Service) Speak(ctx context.Context, sender, senderName string, params SpeechParams, roster map[string]bool, unpaced bool) (SpeechResult, error) {
	if params.RequestID == "" {
		return SpeechResult{}, errors.New("requestId required")
	}
	plan := OutboxPlan{
		ID:         MessagingID([]string{sender, params.RequestID}),
		Sender:     sender,
		SenderName: senderName,
		Params:     params,
	}
	return m.play(ctx, plan, true, roster, unpaced)
}

func (m *Service) FlushOutbox(ctx context.Context, roster map[string]bool) int {
	hooks := m.getSpeechHooks()
	if hooks.Outbox == nil {
		return 0
	}
	count := 0
	for _, p := range hooks.Outbox.List() {
		if ctx.Err() != nil {
			break
		}
		m.mu.Lock()
		active := false
		for _, q := range m.speeches {
			for _, sp := range q {
				if sp.planID == p.ID {
					active = true
					break
				}
			}
			if active {
				break
			}
		}
		m.mu.Unlock()
		if active {
			continue
		}
		latest, ok := hooks.Outbox.Get(p.ID)
		if !ok {
			continue
		}
		if _, err := m.play(ctx, latest, false, roster, true); err == nil {
			count++
		}
	}
	return count
}

// liveChatLocked follows any merge chain and returns the chat only if it still has members.
func (m *Service) liveChatLocked(chatID string) (ChatConversation, bool) {
	chat, ok := m.chats[chatID]
	if !ok {
		return ChatConversation{}, false
	}
	for chat.MergedInto != "" {
		next, exists := m.chats[chat.MergedInto]
		if !exists {
			return ChatConversation{}, false
		}
		chat = next
	}
	if len(chat.Members) == 0 {
		return ChatConversation{}, false
	}
	return chat, true
}

// conversationForLocked mirrors `conversationFor` in kazusa-ref `messaging/messaging.ts:2685-2705`:
// after the first bubble, follow a moved speaker to their current huddle at the same placeId
// instead of re-joining the old huddle via addrSession.
func (m *Service) conversationForLocked(sender, firstChatID string) (ChatConversation, bool) {
	chat, ok := m.liveChatLocked(firstChatID)
	if !ok {
		return ChatConversation{}, false
	}
	if chat.Kind != "huddle" || slices.Contains(chat.Members, sender) {
		return chat, true
	}
	for _, other := range m.chats {
		if other.Kind == "huddle" && other.PlaceID == chat.PlaceID && slices.Contains(other.Members, sender) {
			return other, true
		}
	}
	return chat, true
}

func (m *Service) play(parentCtx context.Context, plan OutboxPlan, live bool, roster map[string]bool, unpaced bool) (SpeechResult, error) {
	hooks := m.getSpeechHooks()
	sender, senderName, params := plan.Sender, plan.SenderName, plan.Params
	inPlace := params.Aloud || strings.Contains(params.SessionKey, ":chat:huddle:")

	type preparedBubble struct {
		index string
		SpeechBubble
	}
	var bubbles []preparedBubble
	for at, raw := range params.Messages {
		kept := raw
		if !inPlace {
			kept.Face = nil
		}
		switch {
		case raw.Type == "sticker" && inPlace:
			continue
		case raw.Type == "voice" && inPlace:
			bubbles = append(bubbles, preparedBubble{
				index:        fmt.Sprint(at),
				SpeechBubble: SpeechBubble{Text: raw.Text, Type: "speech"},
			})
		case raw.Type == "action" && !inPlace:
			kept.Text = bubbleReadAs(raw)
			kept.Type = "speech"
			bubbles = append(bubbles, preparedBubble{index: fmt.Sprint(at), SpeechBubble: kept})
		default:
			bubbles = append(bubbles, preparedBubble{index: fmt.Sprint(at), SpeechBubble: kept})
		}
	}

	planned := make([]string, len(bubbles))
	for i, b := range bubbles {
		planned[i] = bubbleReadAs(b.SpeechBubble)
	}
	spCtx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	mediumInit := "typing"
	if inPlace {
		mediumInit = "speaking"
	}
	sp := &activeSpeech{
		planID:     plan.ID,
		cancel:     cancel,
		hurry:      make(chan struct{}),
		ended:      make(chan struct{}),
		planned:    planned,
		medium:     mediumInit,
		sessionKey: params.SessionKey,
	}

	paced := live && !unpaced
	if live && !unpaced {
		if hooks.Speaking != nil {
			hooks.Speaking(sender, true)
			defer hooks.Speaking(sender, false)
		}
		m.mu.Lock()
		ahead := make([]*activeSpeech, len(m.speeches[sender]))
		copy(ahead, m.speeches[sender])
		m.speeches[sender] = append(m.speeches[sender], sp)
		m.mu.Unlock()
		for _, prev := range ahead {
			select {
			case <-prev.ended:
			case <-spCtx.Done():
				m.removeSpeech(sender, sp)
				sp.markEnded()
				sp.mu.Lock()
				wasInt := sp.interrupted
				mw := sp.meanwhile
				sp.mu.Unlock()
				if wasInt {
					return SpeechResult{
						Status:    "interrupted",
						Said:      []string{},
						Unsaid:    append([]string(nil), planned...),
						Meanwhile: mw,
					}, nil
				}
				return SpeechResult{}, parentCtx.Err()
			}
		}
	}

	defer func() {
		if hooks.Outbox != nil && (parentCtx.Err() == nil || sp.interrupted) {
			_ = hooks.Outbox.Delete(plan.ID)
		}
		m.removeSpeech(sender, sp)
		sp.markEnded()
	}()

	if live && hooks.Outbox != nil {
		if err := hooks.Outbox.Save(plan); err != nil {
			return SpeechResult{}, err
		}
	}

	var sent []SendMessageResult
	var cut string
	hasCut := false
	var listeners []string
	over := false
	judged := false
	choice := FloorNext
	turns := make(map[string]bool)
	defer func() {
		for chatID := range turns {
			m.floors.EndTurn(chatID, plan.ID)
		}
	}()

	addrSession := params.SessionKey
	addrMembers := params.Members
	addrTitle := params.Title
	addrAloud := params.Aloud

	type sayingState struct {
		chatID     string
		sessionKey string
		medium     string
		text       string
		index      string
		face       *MessageFace
		startedAt  int64
		ms         int64
	}
	var saying *sayingState
	defer func() {
		if saying != nil {
			_ = m.SetTyping(sender, senderName, saying.sessionKey, false, saying.medium)
			if saying.medium == "speaking" {
				m.floors.Done(saying.chatID, plan.ID)
			}
		}
	}()

	for _, b := range bubbles {
		reqID := MessagingID([]string{params.RequestID, b.index})
		req := SendRequest{
			SessionKey: addrSession,
			Members:    addrMembers,
			Title:      addrTitle,
			Aloud:      addrAloud,
			RequestID:  reqID,
			Text:       b.Text,
			Type:       b.Type,
			Face:       b.Face,
			Sticker:    b.Sticker,
			Voice:      b.Voice,
		}
		if paced && b.Type != "action" {
			if _, already := m.AcceptedSend(sender, reqID); !already {
				var chat ChatConversation
				var chatEvs []MessagingEvent
				var err error
				m.mu.Lock()
				if len(sent) > 0 {
					if c, ok := m.conversationForLocked(sender, sent[0].ChatID); ok {
						chat = c
					} else {
						err = &ConversationOverError{Msg: m.refusalLocked("conversation-over", sender, nil)}
					}
				} else {
					chat, chatEvs, err = m.resolveChatLocked(sender, req, roster)
				}
				m.mu.Unlock()
				if err != nil {
					var convOver *ConversationOverError
					if live && errors.As(err, &convOver) && (saying != nil || len(sent) > 0) {
						over = true
						break
					}
					return SpeechResult{}, err
				}
				for _, cev := range chatEvs {
					m.emit(cev)
				}
				sk := MakeChatSummary(chat, sender).SessionKey
				addrSession = sk
				addrMembers = nil
				addrTitle = ""
				addrAloud = false
				req.SessionKey = sk
				req.Members = nil
				req.Title = ""
				req.Aloud = false
				listeners = listeners[:0]
				for _, mem := range chat.Members {
					if mem != sender {
						listeners = append(listeners, mem)
					}
				}
				sp.mu.Lock()
				sp.sessionKey = sk
				sp.mu.Unlock()
				if len(sent) == 0 && hooks.Outbox != nil {
					saved := plan
					saved.Params.SessionKey = sk
					saved.Params.Members = nil
					saved.Params.Title = ""
					saved.Params.Aloud = false
					_ = hooks.Outbox.Save(saved)
				}
				med := "typing"
				if chat.Kind == "huddle" {
					med = "speaking"
				}
				sp.mu.Lock()
				sp.medium = med
				sp.mu.Unlock()
				if med == "speaking" {
					facts := m.floors.Contested(chat.ID, sender, plan.ID)
					if !judged {
						select {
						case <-sp.hurry:
							choice = FloorCutIn
						default:
							if facts != nil && hooks.JudgeSpeech != nil {
								choice = hooks.JudgeSpeech(sender, facts)
							} else {
								choice = FloorNext
							}
						}
						judged = true
					}
					if choice == FloorCutIn && len(turns) == 0 {
						m.floors.CutIn(chat.ID, sender, plan.ID)
					} else {
						sp.mu.Lock()
						sp.waitingForFloor = true
						sp.mu.Unlock()
						takeChoice := choice
						if takeChoice == FloorCutIn {
							takeChoice = FloorNext
						}
						err := m.floors.Take(spCtx, chat.ID, FloorClaim{AgentID: sender, PlanID: plan.ID, Choice: takeChoice}, sp.hurry)
						sp.mu.Lock()
						sp.waitingForFloor = false
						sp.mu.Unlock()
						if err != nil {
							sp.mu.Lock()
							wasInt := sp.interrupted
							sp.mu.Unlock()
							if !wasInt && parentCtx.Err() != nil {
								return SpeechResult{}, parentCtx.Err()
							}
							break
						}
					}
					turns[chat.ID] = true
				}
				compMed := Medium(med)
				if b.Voice != nil {
					compMed = MediumSpeaking
				}
				ms := ComposingMs(b.Text, b.Sticker != nil, compMed, hooks.Rates)
				saying = &sayingState{
					chatID:     chat.ID,
					sessionKey: sk,
					medium:     med,
					text:       b.Text,
					index:      b.index,
					face:       b.Face,
					startedAt:  m.deps.NowSimMS(),
					ms:         ms,
				}
				sp.mu.Lock()
				sp.composing = med
				sp.mu.Unlock()
				var speechInfo *TypingSpeech
				if med == "speaking" && b.Sticker == nil {
					var fv *FaceView
					if b.Face != nil && b.Face.Name != "" {
						fv = &FaceView{Name: b.Face.Name}
					}
					speechInfo = &TypingSpeech{
						Text:  b.Text,
						Face:  fv,
						From:  saying.startedAt,
						Until: saying.startedAt + ms,
					}
				}
				// Matches messaging.ts:2466: character typing never lapses on its own (cleared on send/abort).
				_ = m.SetTypingFull(sender, senderName, sk, true, med, speechInfo, false, b.Voice != nil)
				if hooks.SleepSim != nil {
					paced = hooks.SleepSim(spCtx, ms, sp.hurry)
				}
			}
		}

		if spCtx.Err() != nil {
			sp.mu.Lock()
			wasInt := sp.interrupted
			sp.mu.Unlock()
			if !wasInt && parentCtx.Err() != nil {
				return SpeechResult{}, parentCtx.Err()
			}
			if saying != nil && saying.medium == "speaking" && wasInt {
				frac := 0.0
				if saying.ms > 0 {
					frac = float64(m.deps.NowSimMS()-saying.startedAt) / float64(saying.ms)
				}
				if heard := CutOff(saying.text, frac, hooks.Rates); heard != "" {
					m.mu.Lock()
					liveC, okLive := m.liveChatLocked(saying.chatID)
					stillIn := okLive && slices.Contains(liveC.Members, sender)
					m.mu.Unlock()
					if stillIn {
						cutReq := SendRequest{
							SessionKey: saying.sessionKey,
							RequestID:  MessagingID([]string{params.RequestID, saying.index, "cut"}),
							Text:       heard,
							Face:       saying.face,
						}
						if res, err := m.Send(sender, senderName, cutReq, roster, false); err == nil {
							sent = append(sent, res)
							if heard != saying.text {
								cut = heard
								hasCut = true
							}
							sp.mu.Lock()
							sp.said = append(sp.said, heard)
							sp.mu.Unlock()
						} else {
							log.Printf("[messaging] cut-off send failed for %s: %v", sender, err)
						}
					}
				}
			}
			break
		}

		res, err := m.Send(sender, senderName, req, roster, false)
		if err != nil {
			var convOver *ConversationOverError
			if live && errors.As(err, &convOver) && (saying != nil || len(sent) > 0) {
				over = true
				break
			}
			return SpeechResult{}, err
		}
		sent = append(sent, res)
		listeners = append([]string(nil), res.Recipients...)
		addrSession = res.SessionKey
		addrMembers = nil
		addrTitle = ""
		addrAloud = false
		readLine := bubbleReadAs(b.SpeechBubble)
		sp.mu.Lock()
		sp.said = append(sp.said, readLine)
		sp.sessionKey = res.SessionKey
		sp.composing = ""
		sp.mu.Unlock()
		if saying != nil {
			if saying.medium == "speaking" {
				m.floors.Done(saying.chatID, plan.ID)
			}
			saying = nil
		}
		sp.mu.Lock()
		yield := sp.yielding
		sp.mu.Unlock()
		if yield {
			break
		}
	}

	whole := len(sent)
	if hasCut {
		whole--
	}
	if whole < 0 {
		whole = 0
	}
	var said, unsaid []string
	for i := 0; i < whole && i < len(bubbles); i++ {
		said = append(said, bubbleReadAs(bubbles[i].SpeechBubble))
	}
	if hasCut {
		said = append(said, cut)
	}
	for i := whole; i < len(bubbles); i++ {
		unsaid = append(unsaid, bubbleReadAs(bubbles[i].SpeechBubble))
	}
	status := "delivered"
	if len(unsaid) > 0 {
		status = "interrupted"
	}
	sk := addrSession
	if sk == "" {
		sk = params.SessionKey
	}
	chatID := ""
	var recips []string
	var msgIDs []string
	if len(sent) > 0 {
		chatID = sent[0].ChatID
		sk = sent[0].SessionKey
		recips = sent[len(sent)-1].Recipients
	}
	for _, r := range sent {
		msgIDs = append(msgIDs, r.MessageID)
	}
	sp.mu.Lock()
	meanwhile := sp.meanwhile
	sp.mu.Unlock()
	m.mu.Lock()
	unheardList := m.unheardBy[sender]
	delete(m.unheardBy, sender)
	m.mu.Unlock()
	unheard := ""
	if len(unheardList) > 0 {
		unheard = m.namesOf(unheardList) + " did not hear you"
	}
	ended := ""
	if over {
		ended = m.wentBeforeTheEnd(sender, listeners)
	}
	return SpeechResult{
		Status:     status,
		ChatID:     chatID,
		SessionKey: sk,
		Recipients: recips,
		MessageIDs: msgIDs,
		Said:       said,
		Unsaid:     unsaid,
		Heard:      cut,
		Meanwhile:  meanwhile,
		Unheard:    unheard,
		Ended:      ended,
	}, nil
}

func (m *Service) removeSpeech(sender string, sp *activeSpeech) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.speeches[sender]
	for i, cur := range q {
		if cur == sp {
			q = append(q[:i], q[i+1:]...)
			break
		}
	}
	if len(q) == 0 {
		delete(m.speeches, sender)
	} else {
		m.speeches[sender] = q
	}
}

func (m *Service) Interrupt(agentID string, handoff *SpeechHandoff) bool {
	m.mu.Lock()
	q := append([]*activeSpeech(nil), m.speeches[agentID]...)
	m.mu.Unlock()
	if len(q) == 0 {
		return false
	}
	cur := q[0]
	cur.mu.Lock()
	if handoff != nil {
		if cur.meanwhile == "" {
			cur.meanwhile = handoff.Message
		} else {
			cur.meanwhile += "\n\n" + handoff.Message
		}
	}
	pauseYield := handoff != nil && handoff.AtPause && cur.composing == "speaking"
	if pauseYield {
		cur.yielding = true
	} else {
		cur.interrupted = true
	}
	cur.mu.Unlock()
	if !pauseYield {
		cur.cancel()
	}
	for _, w := range q[1:] {
		w.mu.Lock()
		w.interrupted = true
		w.mu.Unlock()
		w.cancel()
	}
	return true
}

func (m *Service) CurrentSpeech(agentID string) (*CurrentSpeech, bool) {
	m.mu.Lock()
	q := m.speeches[agentID]
	var cur *activeSpeech
	if len(q) > 0 {
		cur = q[0]
	}
	m.mu.Unlock()
	if cur == nil {
		return nil, false
	}
	cur.mu.Lock()
	defer cur.mu.Unlock()
	st := "composing"
	if cur.waitingForFloor {
		st = "waiting_for_floor"
	}
	var unsaid []string
	if len(cur.said) < len(cur.planned) {
		unsaid = append([]string(nil), cur.planned[len(cur.said):]...)
	}
	return &CurrentSpeech{
		SessionKey: cur.sessionKey,
		Medium:     cur.medium,
		State:      st,
		Said:       append([]string(nil), cur.said...),
		Unsaid:     unsaid,
	}, true
}

func (m *Service) AcceptedSend(sender, requestID string) (SendMessageParams, bool) {
	if m.deps.Store == nil {
		return SendMessageParams{}, false
	}
	id := MessagingID([]string{sender, requestID})
	d, ok := m.deps.Store.Lookup(id)
	if !ok {
		return SendMessageParams{}, false
	}
	return d.Params, true
}

func (m *Service) IsPeerTyping(agentID, sessionKey string) bool {
	cid, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return false
	}
	for _, ev := range m.GetTyping("") {
		if ev.ChatID == cid && ev.SenderID != agentID && ev.IsTyping && ev.Mode == "typing" {
			return true
		}
	}
	return false
}

func (m *Service) Answering(agentID, sessionKey string, keys []string) (heard []string, lastRead string) {
	if m.deps.Store == nil {
		return nil, ""
	}
	cid, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return nil, ""
	}
	turn := make(map[string]bool, len(keys))
	for _, k := range keys {
		turn[k] = true
	}
	var bestSeq int64
	page := m.deps.Store.Page(cid, agentID, nil, RecentLinesLimit)
	for _, sd := range page.Messages {
		d := sd.Value
		if turn[perception.StimulusKeySHA256(sessionKey, d.ID)] {
			heard = append(heard, d.ID)
		}
		if d.Sender != agentID && d.Sequence > bestSeq {
			for _, c := range d.Copies {
				if c.AgentID == agentID && c.ReadAt != nil {
					bestSeq = d.Sequence
					lastRead = d.ID
					break
				}
			}
		}
	}
	return heard, lastRead
}

func (m *Service) Huddles(agentID string, withOthers bool) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, c := range m.chats {
		if c.Kind == "huddle" && slices.Contains(c.Members, agentID) && (!withOthers || len(c.Members) > 1) {
			out = append(out, MakeChatSummary(c, agentID).SessionKey)
		}
	}
	return out
}

func (m *Service) VoicedAt(agentID string, since int64) []int64 {
	if m.deps.Store == nil {
		return nil
	}
	return m.deps.Store.VoicedAt(agentID, since)
}

func (m *Service) TextedWith(agentID string, since int64) []string {
	if m.deps.Store == nil {
		return nil
	}
	var out []string
	for _, cid := range m.deps.Store.SharedSince(agentID, since, "direct:") {
		m.mu.Lock()
		c, ok := m.chats[cid]
		m.mu.Unlock()
		if ok {
			out = append(out, MakeChatSummary(c, agentID).SessionKey)
		}
	}
	return out
}

func (m *Service) TalkedInPerson(agentID string, since int64) []string {
	if m.deps.Store == nil {
		return nil
	}
	var out []string
	for _, cid := range m.deps.Store.SharedSince(agentID, since, "huddle:") {
		if isOutsider(agentID) {
			out = append(out, "chat:"+cid)
		} else {
			out = append(out, "agent:"+agentID+":chat:"+cid)
		}
	}
	return out
}

func (m *Service) Company(agentID string, from, to int64) []Company {
	if m.deps.Store == nil {
		return nil
	}
	after := from - 1
	before := to + 1
	rows := m.deps.Store.Log(LogWindow{
		After:  &after,
		Before: &before,
		Actors: []string{agentID},
		Limit:  CompanyLines,
	})
	msgs := make([]CompanyLine, len(rows))
	for i, r := range rows {
		msgs[i] = CompanyLine{
			ChatID:     r.ChatID,
			Sender:     r.Sender,
			SenderName: r.SenderName,
			Timestamp:  r.Timestamp,
		}
	}
	return CompanyIn(agentID, msgs, func(chatID string) (CompanyChat, bool) {
		m.mu.Lock()
		c, ok := m.chats[chatID]
		m.mu.Unlock()
		if !ok {
			return CompanyChat{}, false
		}
		return CompanyChat{Kind: c.Kind, Members: c.Members}, true
	})
}

func (m *Service) AwaitAnswer(del MessageDelivery, senderCopy MessageCopy) {
	if m.deps.Awaiting == nil || m.deps.Store == nil || del.ByPlayer || isOutsider(senderCopy.AgentID) {
		return
	}
	m.mu.Lock()
	chat, ok := m.chats[del.ChatID]
	m.mu.Unlock()
	if !ok || chat.Kind != "direct" {
		return
	}
	other := ""
	for _, mem := range chat.Members {
		if mem != senderCopy.AgentID {
			other = mem
			break
		}
	}
	if other == "" || isUser(other) || !slices.Contains(del.Audience, other) {
		return
	}
	looks := m.deps.Store.UnansweredBursts(senderCopy.AgentID, chat.ID, BurstMS) - 1
	if looks < 0 {
		looks = 0
	}
	m.deps.Awaiting(senderCopy.AgentID, perception.Stimulus{
		MessageID:  fmt.Sprintf("silence:%s:%d", del.ID, looks),
		SessionKey: senderCopy.SessionKey,
		Sender:     other,
		Text:       "nothing new",
		Timestamp:  del.Timestamp + SilenceNoticeMS,
		Silence:    true,
	})
}

// StillSilent returns the timestamp of the silent private text if nobody replied in it
// and the two participants haven't talked in person since.
func (m *Service) StillSilent(agentID, sessionKey, messageID, other string) (int64, bool) {
	if m.deps.Store == nil {
		return 0, false
	}
	cid, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return 0, false
	}
	m.mu.Lock()
	chat, ok := m.chats[cid]
	m.mu.Unlock()
	if !ok || !slices.Contains(chat.Members, agentID) {
		return 0, false
	}
	latest, ok := m.deps.Store.Latest(chat.ID, agentID)
	if !ok || latest.Value.ID != messageID {
		return 0, false
	}
	for _, h := range m.deps.Store.SharedSince(agentID, latest.Value.Timestamp, "huddle:") {
		if m.deps.Store.Together(agentID, other, h, latest.Value.Timestamp) {
			return 0, false
		}
	}
	return latest.Value.Timestamp, true
}
