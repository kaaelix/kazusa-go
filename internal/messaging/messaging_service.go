package messaging

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
)

const (
	RecentLinesLimit = 300
	CompanyLines     = 2000
	OpenUnreadLimit  = 10
	OpenReadLimit    = 5
	BurstMS          = int64(90_000)
	ExchangeGapMS    = int64(20 * 60_000)
	OpenChatMS       = int64(60 * 60_000)
	OwnLinesMS       = int64(10 * 60_000)
	SilenceNoticeMS  = int64(3 * 60_000)
)

// ChatConversation stores authoritative routing metadata for a direct, group, or huddle chat.
type ChatConversation struct {
	ID         string           `json:"id"`
	Kind       string           `json:"kind"` // "direct" | "group" | "huddle"
	Members    []string         `json:"members"`
	Title      string           `json:"title,omitempty"`
	PlaceID    string           `json:"placeId,omitempty"`
	Joinable   bool             `json:"joinable,omitempty"`
	MergedInto string           `json:"mergedInto,omitempty"`
	JoinedAt   map[string]int64 `json:"joinedAt,omitempty"`
}

type ChatSummary struct {
	SessionKey string   `json:"sessionKey"`
	Kind       string   `json:"kind"`
	Title      string   `json:"title,omitempty"`
	Members    []string `json:"members"`
	PlaceID    string   `json:"placeId,omitempty"`
	Joinable   bool     `json:"joinable,omitempty"`
}

func MakeChatSummary(chat ChatConversation, agentID string) ChatSummary {
	sk := fmt.Sprintf("agent:%s:chat:%s", agentID, chat.ID)
	if isOutsider(agentID) {
		sk = "chat:" + chat.ID
		if chat.Kind == "direct" {
			for _, m := range chat.Members {
				if m != agentID {
					sk = "chat:direct:" + m
					break
				}
			}
		}
	} else if chat.Kind == "direct" {
		for _, m := range chat.Members {
			if m != agentID {
				sk = fmt.Sprintf("agent:%s:chat:direct:%s", agentID, m)
				break
			}
		}
	}
	title := chat.Title
	if chat.Kind == "direct" && title == "" {
		for _, m := range chat.Members {
			if m != agentID {
				title = m
				break
			}
		}
	}
	return ChatSummary{
		SessionKey: sk,
		Kind:       chat.Kind,
		Title:      title,
		Members:    nonNilStrings(chat.Members),
		PlaceID:    chat.PlaceID,
		Joinable:   chat.Joinable,
	}
}

type ObservedConversation struct {
	Chat    ChatConversation `json:"chat"`
	Members []string         `json:"members"`
	Ended   bool             `json:"ended"`
	Latest  *MessageDelivery `json:"latest,omitempty"`
}

type ObserveSelection struct {
	IDs  []string
	Kind string // "text" | "huddle"
}

type PlaceRef struct {
	PlaceID string
	Title   string
}

type JustLeftEntry struct {
	ID     string
	Toward string
	At     int64
}

// ConversationOverError mirrors `class ConversationOver extends Error` in kazusa-ref `messaging/messaging.ts:184`.
type ConversationOverError struct {
	Msg string
}

func (e *ConversationOverError) Error() string { return e.Msg }

type MessagingDeps struct {
	Store         *MessageStore
	Friends       *FriendsManager
	NowSimMS      func() int64
	PlaceOf       func(agentID string) (PlaceRef, bool)
	WayOf         func(agentID string) (PlaceRef, bool)
	NameOf        func(agentID string) string
	ConsoleMember func() string
	OnReceive     func(agentID string, stim perception.Stimulus)
	Awaiting      func(agentID string, stim perception.Stimulus)
	JustLeft       func(agentID string) []JustLeftEntry
	SkillText      func(section, agentID string, vars map[string]any) string
	FriendsChanged func(agentID, who string, change FriendChange)
}

type ReceiptView struct {
	ID     string `json:"id"`
	ReadAt *int64 `json:"readAt,omitempty"`
}

type FaceView struct {
	Name string `json:"name"`
}

type StickerView struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

type PictureView struct {
	URL string `json:"url"`
}

type VoiceView struct {
	Sound string `json:"sound,omitempty"`
}

type ClientMessageView struct {
	ID         string        `json:"id"`
	RequestID  string        `json:"requestId"`
	Sequence   int64         `json:"sequence"`
	SenderID   string        `json:"senderId"`
	SenderName string        `json:"senderName"`
	Text       string        `json:"text"`
	Type       string        `json:"type,omitempty"`
	Face       *FaceView     `json:"face,omitempty"`
	Sticker    *StickerView  `json:"sticker,omitempty"`
	Picture    *PictureView  `json:"picture,omitempty"`
	Voice      *VoiceView    `json:"voice,omitempty"`
	Timestamp  int64         `json:"timestamp"`
	CreatedAt  *int64        `json:"createdAt,omitempty"`
	Receipts   []ReceiptView `json:"receipts,omitempty"`
}

func ClientMessage(d MessageDelivery, createdAt *int64) ClientMessageView {
	var receipts []ReceiptView
	for _, c := range d.Copies {
		if c.Role == "user" {
			receipts = append(receipts, ReceiptView{ID: c.AgentID, ReadAt: c.ReadAt})
		}
	}
	v := ClientMessageView{
		ID:         d.ID,
		RequestID:  d.Params.RequestID,
		Sequence:   d.Sequence,
		SenderID:   d.Sender,
		SenderName: d.SenderName,
		Text:       d.Params.Text,
		Timestamp:  d.Timestamp,
		CreatedAt:  createdAt,
		Receipts:   receipts,
	}
	if d.Params.Type != "" && d.Params.Type != "speech" {
		switch d.Params.Type {
		case "sticker":
			if d.Params.Sticker != nil && d.Params.Sticker.Name != "" {
				v.Type = d.Params.Type
			}
		case "picture":
			if d.Params.Picture != "" {
				v.Type = d.Params.Type
			}
		case "voice":
			if d.Params.Voice != nil {
				v.Type = d.Params.Type
			}
		default:
			v.Type = d.Params.Type
		}
	}
	if d.Params.Face != nil && d.Params.Face.Name != "" {
		v.Face = &FaceView{Name: d.Params.Face.Name}
	}
	if d.Params.Sticker != nil && d.Params.Sticker.Name != "" {
		// Match kazusa-ref `stickers/stickers.ts:249-259` (`stickerUrl`): `/kazusa/sticker?id=...&name=...&v=...`.
		q := url.Values{}
		q.Set("id", d.Sender)
		q.Set("name", d.Params.Sticker.Name)
		if d.Params.Sticker.V != "" {
			q.Set("v", d.Params.Sticker.V)
		}
		v.Sticker = &StickerView{
			Name: d.Params.Sticker.Name,
			URL:  "/kazusa/sticker?" + q.Encode(),
		}
	}
	if d.Params.Picture != "" {
		u := d.Params.Picture
		if !strings.HasPrefix(u, "/") && !strings.HasPrefix(u, "http") {
			u = "/kazusa/sent-picture?id=" + url.QueryEscape(u)
		}
		v.Picture = &PictureView{URL: u}
	}
	if d.Params.Voice != nil {
		v.Voice = &VoiceView{Sound: d.Params.Voice.Sound}
	}
	return v
}

type MessageJournalRow struct {
	SimTime int64          `json:"simTime"`
	Kind    string         `json:"kind"`
	Actors  []string       `json:"actors"`
	ChatID  string         `json:"chatId"`
	Payload map[string]any `json:"payload"`
}

func MessageJournal(d MessageDelivery) MessageJournalRow {
	seen := map[string]bool{d.Sender: true}
	actors := []string{d.Sender}
	for _, a := range d.Audience {
		if !seen[a] {
			seen[a] = true
			actors = append(actors, a)
		}
	}
	preview := ReadAs(d.Params.Type, d.Params.Text, stickerName(d.Params.Sticker), voiceSound(d.Params.Voice))
	preview = truncateUTF16(preview, 100)
	return MessageJournalRow{
		SimTime: d.Timestamp,
		Kind:    "message.sent",
		Actors:  actors,
		ChatID:  d.ChatID,
		Payload: map[string]any{
			"messageId": d.ID,
			"sequence":  d.Sequence,
			"senderId":  d.Sender,
			"preview":   preview,
		},
	}
}

func stickerName(s *MessageSticker) string {
	if s == nil {
		return ""
	}
	return s.Name
}

func voiceSound(v *MessageVoice) string {
	if v == nil {
		return ""
	}
	return v.Sound
}

type MessagesResponse struct {
	Messages   []ClientMessageView `json:"messages"`
	NextCursor *int64              `json:"nextCursor,omitempty"`
	HasMore    bool                `json:"hasMore"`
}

type SendRequest struct {
	SessionKey string
	Members    []string
	Title      string
	Aloud      bool
	RequestID  string
	Text       string
	Type       string
	Face       *MessageFace
	Sticker    *MessageSticker
	Voice      *MessageVoice
	Picture    string
}

type SendMessageResult struct {
	MessageID  string            `json:"messageId"`
	Status     string            `json:"status"`
	SessionKey string            `json:"sessionKey"`
	Recipients []string          `json:"recipients"`
	ChatID     string            `json:"chatId"`
	Message    ClientMessageView `json:"message"`
	Duplicate  bool              `json:"-"`
}

type ManageChatParams struct {
	Action     string   `json:"action"` // "add_members" | "remove_members" | "leave" | "rename" | "join"
	SessionKey string   `json:"sessionKey"`
	Members    []string `json:"members,omitempty"`
	Title      string   `json:"title,omitempty"`
}

type OpenedChat struct {
	SessionKey string     `json:"sessionKey"`
	Kind       string     `json:"kind"`
	Title      string     `json:"title,omitempty"`
	Unread     int        `json:"unread"`
	Keys       []string   `json:"keys"`
	Lines      []ChatLine `json:"lines"`
}

type InboxRow struct {
	SessionKey string            `json:"sessionKey"`
	Kind       string            `json:"kind"`
	Title      string            `json:"title,omitempty"`
	Others     []string          `json:"others"`
	Last       ChatLine          `json:"last"`
	Unread     int               `json:"unread"`
	Awaiting   *ReceivedMessage  `json:"awaiting,omitempty"`
}

type ChatFacts struct {
	SessionKey   string         `json:"sessionKey"`
	Kind         string         `json:"kind"`
	Title        string         `json:"title,omitempty"`
	MemberCount  int            `json:"memberCount"`
	LastSpokeAt  *int64         `json:"lastSpokeAt"`
	JoinedAt     *int64         `json:"joinedAt,omitempty"`
	Unanswered   int            `json:"unanswered"`
	WaitingSince *int64         `json:"waitingSince"`
	UnansweredBy map[string]int `json:"unansweredBy,omitempty"`
}

type GroupTraffic struct {
	Lines int `json:"lines"`
	Mine  int `json:"mine"`
}

type OpenChat struct {
	SessionKey   string `json:"sessionKey"`
	With         string `json:"with"`
	Messages     int    `json:"messages"`
	BothWrote    bool   `json:"bothWrote"`
	LastFromThem bool   `json:"lastFromThem"`
	LastAt       int64  `json:"lastAt"`
	Newest       string `json:"newest"`
}

type Huddle struct {
	Address string   `json:"address"`
	Members []string `json:"members"`
}

type TypingSpeech struct {
	Text  string    `json:"text"`
	Face  *FaceView `json:"face,omitempty"`
	From  int64     `json:"from"`
	Until int64     `json:"until"`
}

type TypingEvent struct {
	Type       string        `json:"type"` // "typing"
	ChatID     string        `json:"chatId"`
	SessionKey string        `json:"-"`
	SenderID   string        `json:"senderId"`
	SenderName string        `json:"senderName"`
	IsTyping   bool          `json:"isTyping"`
	Mode       string        `json:"mode"` // "typing" | "speaking"
	Recording  bool          `json:"recording,omitempty"`
	ExpiresAt  int64         `json:"expiresAt,omitempty"`
	Speech     *TypingSpeech `json:"speech,omitempty"`
}

type ReadEvent struct {
	Type       string   `json:"type"` // "read"
	ChatID     string   `json:"chatId"`
	ReaderID   string   `json:"readerId"`
	ReadAt     int64    `json:"readAt"`
	MessageIDs []string `json:"messageIds"`
}

type MessagingEvent struct {
	Type     string           `json:"type"` // "message" | "typing" | "chats" | "read"
	Delivery *MessageDelivery `json:"delivery,omitempty"`
	Typing   *TypingEvent     `json:"typing,omitempty"`
	Read     *ReadEvent       `json:"read,omitempty"`
	ChatID   string           `json:"chatId,omitempty"`
	Audience []string         `json:"audience,omitempty"`
	Members  []string         `json:"members,omitempty"`
	Previous []string         `json:"previous,omitempty"`
}

// Service is the complete Go port of kazusa-ref `Messaging` (`messaging/messaging.ts`).
type Service struct {
	deps      MessagingDeps
	mu        sync.Mutex
	chats     map[string]ChatConversation
	leaving   map[string]bool
	faces     map[string]string
	typing    map[string]TypingEvent
	unheardBy   map[string][]string
	goneNow     map[string][]JustLeftEntry
	recentLeft  map[string][]JustLeftEntry
	speeches    map[string][]*activeSpeech
	speechHooks SpeechHooks
	sequence    int64
	listeners map[int]func(MessagingEvent)
	nextSub   int
	floors    *Floors
}

func NewService(deps MessagingDeps) *Service {
	if deps.NowSimMS == nil {
		deps.NowSimMS = func() int64 { return time.Now().UnixMilli() }
	}
	var seq int64
	chats := make(map[string]ChatConversation)
	if deps.Store != nil {
		seq = deps.Store.LastSequence()
		for _, c := range deps.Store.LoadChatMetas() {
			chats[c.ID] = c
		}
		for _, id := range deps.Store.ListChatIDs() {
			if _, exists := chats[id]; exists {
				continue
			}
			kind := "group"
			if strings.HasPrefix(id, "direct:") {
				kind = "direct"
			} else if strings.HasPrefix(id, "huddle:") {
				kind = "huddle"
			}
			members := deps.Store.AudienceOf(id)
			if len(members) == 0 {
				continue
			}
			chats[id] = ChatConversation{
				ID:      id,
				Kind:    kind,
				Members: members,
			}
		}
	}
	return &Service{
		deps:      deps,
		chats:     chats,
		leaving:   make(map[string]bool),
		faces:     make(map[string]string),
		typing:    make(map[string]TypingEvent),
		unheardBy:  make(map[string][]string),
		goneNow:    make(map[string][]JustLeftEntry),
		recentLeft: make(map[string][]JustLeftEntry),
		speeches:   make(map[string][]*activeSpeech),
		sequence:  seq,
		listeners: make(map[int]func(MessagingEvent)),
		floors:    NewFloors(),
	}
}

func (m *Service) OnEvent(fn func(MessagingEvent)) func() {
	m.mu.Lock()
	id := m.nextSub
	m.nextSub++
	m.listeners[id] = fn
	m.mu.Unlock()
	return func() {
		m.mu.Lock()
		delete(m.listeners, id)
		m.mu.Unlock()
	}
}

func (m *Service) emit(ev MessagingEvent) {
	m.mu.Lock()
	subs := make([]func(MessagingEvent), 0, len(m.listeners))
	for _, fn := range m.listeners {
		subs = append(subs, fn)
	}
	m.mu.Unlock()
	for _, fn := range subs {
		fn(ev)
	}
}

func (m *Service) SetSkillText(fn func(section, agentID string, vars map[string]any) string) {
	m.mu.Lock()
	m.deps.SkillText = fn
	m.mu.Unlock()
}

func (m *Service) SetJustLeft(fn func(agentID string) []JustLeftEntry) {
	m.mu.Lock()
	m.deps.JustLeft = fn
	m.mu.Unlock()
}

func (m *Service) refusal(key, sender string, vars map[string]any) string {
	m.mu.Lock()
	fn := m.deps.SkillText
	m.mu.Unlock()
	return renderRefusal(fn, key, sender, vars)
}

func (m *Service) refusalLocked(key, sender string, vars map[string]any) string {
	return renderRefusal(m.deps.SkillText, key, sender, vars)
}

func renderRefusal(fn func(section, agentID string, vars map[string]any) string, key, sender string, vars map[string]any) string {
	if fn != nil {
		if txt := strings.TrimSpace(fn("kazusa-results#"+key, sender, vars)); txt != "" {
			return txt
		}
	}
	who, _ := vars["who"].(string)
	place, _ := vars["place"].(string)
	id, _ := vars["id"].(string)
	switch key {
	case "conversation-over":
		return "That conversation is over. `speak` to start a new one here."
	case "turned-away":
		return who + " turned away before you finished, so they didn't hear the rest."
	case "aloud-on-the-way":
		return "You've set off, so nobody is close enough to hear you until you get there."
	case "aloud-self":
		return "You named yourself, so this did not run. Name the people you are talking to, or leave `to` out."
	case "aloud-not-there":
		return "You aren't there, so nobody in it can hear you."
	case "aloud-not-here":
		return who + " isn't here with you, so they can't hear you. Text them with `send_message`, or go where they are."
	case "aloud-gone":
		return who + " has already left, so they can't hear you. Text them with `send_message`, or go after them."
	case "aloud-gone-toward":
		return who + " has already left, heading toward " + place + ", so they can't hear you. Text them with `send_message`, or go after them."
	case "aloud-unheard":
		return who + " didn't hear you: they're in another conversation over there."
	case "chat-not-joinable":
		return "That chat isn't open to join, so this did not run."
	case "chat-join-first":
		return "You aren't in that group, so this did not run. It's open to anyone: join it with `manage_chat` (action `join`) first."
	case "chat-unavailable":
		return "That chat is gone or you aren't in it, so this did not run. `list_chats` shows the chats you are in."
	case "conversation-leave-only":
		return "An in-person conversation can only be left, so this did not run."
	case "guest-unreachable":
		return who + " writes in from outside and can only be reached inside the chats they message into."
	case "friend-needed":
		return "You and " + who + " aren't friends, so this did not go through. Send a friend request with `manage_friend` (`" + id + "`)."
	case "friend-waiting":
		return who + " hasn't accepted your friend request yet, so this did not go through."
	case "friend-unanswered":
		return "You haven't accepted " + who + "'s friend request, so this did not go through. Accept it with `manage_friend` (action `add`, `" + id + "`) to send them a message."
	case "friend-gone":
		return "You're not on " + who + "'s friends list any more, so this did not go through."
	default:
		return key
	}
}

// notHereLocked reads `m.goneNow[sender]` while `m.mu` is already held.
func (m *Service) notHereLocked(sender, other string) string {
	whoName := m.nameOf(other)
	for _, g := range m.goneNow[sender] {
		if g.ID == other {
			if g.Toward != "" {
				return m.refusalLocked("aloud-gone-toward", sender, map[string]any{"who": whoName, "place": g.Toward})
			}
			return m.refusalLocked("aloud-gone", sender, map[string]any{"who": whoName})
		}
	}
	return m.refusalLocked("aloud-not-here", sender, map[string]any{"who": whoName})
}

// notHere mirrors `notHere` in kazusa-ref `messaging/messaging.ts:1759-1768`.
func (m *Service) notHere(sender, other string) string {
	m.mu.Lock()
	list := append([]JustLeftEntry(nil), m.goneNow[sender]...)
	m.mu.Unlock()
	whoName := m.nameOf(other)
	for _, g := range list {
		if g.ID == other {
			if g.Toward != "" {
				return m.refusal("aloud-gone-toward", sender, map[string]any{"who": whoName, "place": g.Toward})
			}
			return m.refusal("aloud-gone", sender, map[string]any{"who": whoName})
		}
	}
	return m.refusal("aloud-not-here", sender, map[string]any{"who": whoName})
}

// wentBeforeTheEnd mirrors `wentBeforeTheEnd` in kazusa-ref `messaging/messaging.ts:1776-1796` (#286).
func (m *Service) wentBeforeTheEnd(sender string, listeners []string) string {
	if len(listeners) == 0 {
		return ""
	}
	last := listeners[len(listeners)-1]
	var here string
	hasHere := false
	if m.deps.PlaceOf != nil {
		if p, ok := m.deps.PlaceOf(sender); ok && p.PlaceID != "" {
			here = p.PlaceID
			hasHere = true
		}
	}
	var stayed []string
	if hasHere && m.deps.PlaceOf != nil {
		for _, l := range listeners {
			if lp, ok := m.deps.PlaceOf(l); ok && lp.PlaceID == here {
				stayed = append(stayed, l)
			}
		}
	}
	if len(stayed) > 0 {
		return m.refusal("turned-away", sender, map[string]any{"who": m.namesOf(stayed)})
	}
	m.mu.Lock()
	justLeftFn := m.deps.JustLeft
	var fallback []JustLeftEntry
	if justLeftFn == nil && hasHere {
		nowMS := m.deps.NowSimMS()
		for _, e := range m.recentLeft[here] {
			if nowMS-e.At <= 10*60*1000 {
				fallback = append(fallback, e)
			}
		}
	}
	m.mu.Unlock()
	var gone []JustLeftEntry
	if justLeftFn != nil {
		gone = justLeftFn(sender)
	} else {
		gone = fallback
	}
	m.mu.Lock()
	m.goneNow[sender] = gone
	m.mu.Unlock()
	return m.notHere(sender, last)
}

func (m *Service) nameOf(id string) string {
	if m.deps.NameOf != nil {
		if n := m.deps.NameOf(id); n != "" {
			return n
		}
	}
	return id
}

func (m *Service) namesOf(ids []string) string {
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = m.nameOf(id)
	}
	if len(names) <= 1 {
		if len(names) == 0 {
			return ""
		}
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

func (m *Service) validateMembersLocked(members []string, roster map[string]bool) error {
	if len(members) > 100 {
		return errors.New("A chat supports at most 100 members.")
	}
	people := 0
	for _, mem := range members {
		if isGuest(mem) {
			return errors.New(m.refusalLocked("guest-unreachable", mem, map[string]any{"who": m.nameOf(mem)}))
		}
		if m.leaving[mem] {
			return fmt.Errorf("Unknown character agent: %s.", mem)
		}
		if roster != nil && !isUser(mem) && !roster[mem] {
			return fmt.Errorf("Unknown character agent: %s.", mem)
		}
		if isUser(mem) {
			people++
		}
	}
	if people > 0 && m.deps.ConsoleMember != nil {
		cm := m.deps.ConsoleMember()
		if cm != "" && (len(members) != 2 || people != 1 || !slices.Contains(members, cm)) {
			return errors.New("Only the system agent talks with people outside the world.")
		}
	}
	return nil
}

func (m *Service) saveChatLocked(chat ChatConversation) *MessagingEvent {
	prev, existed := m.chats[chat.ID]
	if m.deps.Store != nil {
		if err := m.deps.Store.SaveChatMeta(chat); err != nil {
			return nil
		}
	}
	m.chats[chat.ID] = chat
	if existed {
		for _, old := range prev.Members {
			if !slices.Contains(chat.Members, old) {
				delete(m.faces, chat.ID+":"+old)
				for key, ev := range m.typing {
					if ev.ChatID == chat.ID && ev.SenderID == old {
						delete(m.typing, key)
					}
				}
			}
		}
	}
	if !existed || !slices.Equal(prev.Members, chat.Members) || prev.Title != chat.Title || prev.Joinable != chat.Joinable {
		seen := make(map[string]bool)
		var aud []string
		for _, id := range append(append([]string(nil), prev.Members...), chat.Members...) {
			if !seen[id] {
				seen[id] = true
				aud = append(aud, id)
			}
		}
		var prevMembers []string
		if existed {
			prevMembers = append([]string(nil), prev.Members...)
		}
		return &MessagingEvent{
			Type:     "chats",
			ChatID:   chat.ID,
			Audience: aud,
			Members:  append([]string(nil), chat.Members...),
			Previous: prevMembers,
		}
	}
	return nil
}

func (m *Service) requireFriends(sender string, others []string) error {
	if m.deps.Friends == nil {
		return nil
	}
	for _, other := range others {
		if m.deps.Friends.CanText(sender, other) {
			continue
		}
		between := m.deps.Friends.Between(sender, other)
		who := m.nameOf(other)
		switch {
		case between.Asked != nil && between.Asked.By == sender:
			return &NotFriendsError{Msg: m.refusalLocked("friend-waiting", sender, map[string]any{"who": who, "id": other})}
		case between.Asked != nil && !between.Asked.Declined:
			return &NotFriendsError{Msg: m.refusalLocked("friend-unanswered", sender, map[string]any{"who": who, "id": other})}
		case between.EndedBy != "" && between.EndedBy != sender:
			return &NotFriendsError{Msg: m.refusalLocked("friend-gone", sender, map[string]any{"who": who, "id": other})}
		default:
			return &NotFriendsError{Msg: m.refusalLocked("friend-needed", sender, map[string]any{"who": who, "id": other})}
		}
	}
	return nil
}

// ManageFriendInput mirrors MANAGE_FRIEND in kazusa-ref `messaging/messaging.ts:994-1060`.
type ManageFriendInput struct {
	Action  string // "add" | "delete"
	Who     string
	Message string
}

// ManageFriend adds or removes a friend and writes the corresponding shared or private notice
// into messaging_v4.sqlite, matching kazusa-ref `messaging/messaging.ts:994-1060` 1:1.
func (m *Service) ManageFriend(agentID string, in ManageFriendInput, roster map[string]bool) (FriendChange, error) {
	if m.deps.Friends == nil {
		return "", errors.New("This world has no friend lists.")
	}
	if !IsValidParticipantID(agentID) {
		return "", errors.New("Invalid participant id.")
	}
	who := strings.TrimSpace(in.Who)
	if !IsValidAgentID(who) {
		return "", errors.New("Invalid agent id.")
	}
	if who == agentID {
		return "", errors.New("That's you.")
	}
	act := strings.TrimSpace(in.Action)
	if act != "add" && act != "delete" {
		return "", errors.New("Invalid friend action.")
	}

	members := []string{agentID, who}
	sort.Strings(members)

	if utf16Len(in.Message) > 200 {
		return "", errors.New("Friend message must be at most 200 characters.")
	}
	words := strings.Join(strings.Fields(in.Message), " ")
	words = strings.ReplaceAll(words, `"`, `'`)
	saying := ""
	if words != "" {
		saying = `: "` + words + `"`
	}
	name := m.nameOf(who)
	told := map[FriendChange]string{
		FriendAskedChange: "sends a friend request" + saying,
		FriendAccepted:    "accepts the friend request" + saying,
		FriendDeleted:     "deletes " + name + " as a friend",
		FriendDeclined:    "turns down " + name + "'s friend request",
		FriendWithdrawn:   "takes back the friend request to " + name,
	}

	m.mu.Lock()
	if err := m.validateMembersLocked(members, roster); err != nil {
		m.mu.Unlock()
		return "", err
	}
	var events []MessagingEvent
	var noticeDel MessageDelivery
	tell := func(ch FriendChange) error {
		text, ok := told[ch]
		if !ok || text == "" {
			return nil
		}
		shared := ch == FriendAskedChange || ch == FriendAccepted
		id := "direct:" + MessagingID(members)
		chat, exists := m.chats[id]
		if !exists {
			// A new empty chat in the other's list would give away a decline/delete/withdraw.
			if !shared {
				return nil
			}
			chat = ChatConversation{
				ID:      id,
				Kind:    "direct",
				Members: members,
			}
			if ce := m.saveChatLocked(chat); ce != nil {
				events = append(events, *ce)
			}
		}
		var only []string
		if !shared {
			only = []string{agentID}
		}
		del, evs, err := m.tellLocked(chat, agentID, []string{"friend", uuid.NewString()}, text, only)
		if err != nil {
			return err
		}
		noticeDel = del
		events = append(events, evs...)
		return nil
	}

	var ch FriendChange
	var err error
	if act == "add" {
		ch, err = m.deps.Friends.AddWithTell(agentID, who, tell)
	} else {
		ch, err = m.deps.Friends.RemoveWithTell(agentID, who, tell)
	}
	m.mu.Unlock()
	if err != nil {
		return "", err
	}

	for _, ev := range events {
		m.emit(ev)
	}
	if noticeDel.ID != "" {
		m.notifyDelivery(noticeDel)
	}
	if m.deps.FriendsChanged != nil {
		m.deps.FriendsChanged(agentID, who, ch)
	}
	m.emit(MessagingEvent{Type: "friends", Members: []string{agentID, who}})
	return ch, nil
}

func (m *Service) CreateOpenGroup(title string) (string, error) {
	named := strings.TrimSpace(title)
	if named == "" {
		return "", errors.New("An open group needs a title.")
	}
	if utf16Len(named) > 160 {
		named = truncateUTF16(named, 160)
	}
	m.mu.Lock()
	chat := ChatConversation{
		ID:       "group:" + NewChatID(),
		Kind:     "group",
		Members:  []string{},
		Title:    named,
		Joinable: true,
	}
	ev := m.saveChatLocked(chat)
	m.mu.Unlock()
	if ev != nil {
		m.emit(*ev)
	}
	return chat.ID, nil
}

func (m *Service) SetJoinable(chatID string, joinable bool) error {
	m.mu.Lock()
	chat, ok := m.chats[chatID]
	if !ok || chat.Kind != "group" {
		m.mu.Unlock()
		return errors.New("No such group chat.")
	}
	if chat.Joinable == joinable {
		m.mu.Unlock()
		return nil
	}
	chat.Joinable = joinable
	ev := m.saveChatLocked(chat)
	m.mu.Unlock()
	if ev != nil {
		m.emit(*ev)
	}
	return nil
}

func (m *Service) CreateGroup(agentID string, others []string, title string, roster map[string]bool) (ChatSummary, error) {
	m.mu.Lock()
	chat, ev, err := m.textChatLocked(agentID, others, title, roster)
	m.mu.Unlock()
	if err != nil {
		return ChatSummary{}, err
	}
	if ev != nil {
		m.emit(*ev)
	}
	return MakeChatSummary(chat, agentID), nil
}

func (m *Service) textChatLocked(sender string, others []string, title string, roster map[string]bool) (ChatConversation, *MessagingEvent, error) {
	if slices.Contains(others, sender) {
		return ChatConversation{}, nil, errors.New("Exclude yourself from members; the sender is added automatically.")
	}
	members := append([]string{sender}, others...)
	sort.Strings(members)
	if err := m.validateMembersLocked(members, roster); err != nil {
		return ChatConversation{}, nil, err
	}
	if err := m.requireFriends(sender, others); err != nil {
		return ChatConversation{}, nil, err
	}
	kind := "group"
	chatID := "group:" + NewChatID()
	if len(others) == 1 {
		kind = "direct"
		chatID = "direct:" + MessagingID(members)
	}
	if existing, ok := m.chats[chatID]; ok {
		if !slices.Contains(existing.Members, sender) {
			return ChatConversation{}, nil, errors.New("You are no longer a member of this chat.")
		}
		return existing, nil, nil
	}
	chatTitle := ""
	if kind == "group" {
		chatTitle = title
	}
	chat := ChatConversation{
		ID:      chatID,
		Kind:    kind,
		Members: members,
		Title:   chatTitle,
	}
	ev := m.saveChatLocked(chat)
	return chat, ev, nil
}

func (m *Service) HasChat(chatID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.chats[chatID]
	return ok
}

func (m *Service) MembersOf(chatID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	chat, ok := m.chats[chatID]
	if !ok {
		return nil
	}
	return append([]string(nil), chat.Members...)
}

func (m *Service) KindOf(chatID string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	chat, ok := m.chats[chatID]
	if !ok {
		return "", false
	}
	return chat.Kind, true
}

func (m *Service) IsHuddle(agentID, sessionKey string) bool {
	chatID, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	chat, ok := m.chats[chatID]
	return ok && chat.Kind == "huddle" && slices.Contains(chat.Members, agentID)
}

func (m *Service) ListChats(agentID, query string) []ChatSummary {
	m.mu.Lock()
	defer m.mu.Unlock()
	q := strings.ToLower(strings.TrimSpace(query))
	var out []ChatSummary
	for _, chat := range m.chats {
		if !slices.Contains(chat.Members, agentID) {
			continue
		}
		s := MakeChatSummary(chat, agentID)
		if q != "" {
			hay := strings.ToLower(s.SessionKey + " " + s.Title + " " + strings.Join(s.Members, " "))
			if !strings.Contains(hay, q) {
				continue
			}
		}
		out = append(out, s)
	}
	return out
}

func (m *Service) LastName(id string) (string, bool) {
	if m.deps.Store == nil {
		return "", false
	}
	return m.deps.Store.LastName(id)
}

func (m *Service) VisitorNamed(agentID, name string) (memory.Speaker, bool) {
	if m.deps.Store == nil {
		return memory.Speaker{}, false
	}
	return m.deps.Store.VisitorNamed(agentID, name)
}

func (m *Service) EverMet(id string) []string {
	if m.deps.Store == nil {
		return nil
	}
	return m.deps.Store.CompanyOf(id)
}

func (m *Service) GetChatHistory(chatID, userID string, before *int64, limit int) MessagesResponse {
	if limit < 1 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	return m.historyPage(chatID, before, limit, userID)
}

func (m *Service) ObserveChatHistory(chatID string, before *int64, limit int) MessagesResponse {
	if limit < 1 {
		limit = 30
	}
	if limit > 100 {
		limit = 100
	}
	return m.historyPage(chatID, before, limit, "")
}

func (m *Service) historyPage(chatID string, before *int64, limit int, participant string) MessagesResponse {
	if m.deps.Store == nil {
		return MessagesResponse{}
	}
	page := m.deps.Store.Page(chatID, participant, before, limit)
	msgs := make([]ClientMessageView, len(page.Messages))
	for i, sd := range page.Messages {
		ca := sd.CreatedAt
		msgs[i] = ClientMessage(sd.Value, &ca)
	}
	var next *int64
	if page.HasMore && len(page.Messages) > 0 {
		seq := page.Messages[0].Value.Sequence
		next = &seq
	}
	return MessagesResponse{
		Messages:   msgs,
		NextCursor: next,
		HasMore:    page.HasMore,
	}
}

func (m *Service) ObserveChats(viewers []string, sel ObserveSelection) []ObservedConversation {
	m.mu.Lock()
	var candidates []ChatConversation
	if len(sel.IDs) > 0 {
		seen := make(map[string]bool)
		for _, id := range sel.IDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			if c, ok := m.chats[id]; ok {
				candidates = append(candidates, c)
			}
		}
	} else {
		wantHuddle := sel.Kind == "huddle"
		for _, c := range m.chats {
			if (c.Kind == "huddle") == wantHuddle {
				candidates = append(candidates, c)
			}
		}
	}
	m.mu.Unlock()

	named := len(sel.IDs) > 0
	var out []ObservedConversation
	for _, chat := range candidates {
		skip := false
		for _, v := range viewers {
			if slices.Contains(chat.Members, v) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		ended := len(chat.Members) == 0 && !chat.Joinable
		if ended && chat.Kind == "huddle" && !named {
			continue
		}
		var latest *MessageDelivery
		if m.deps.Store != nil {
			if sd, ok := m.deps.Store.Latest(chat.ID, ""); ok {
				val := sd.Value
				latest = &val
			}
		}
		if ended && latest == nil {
			continue
		}
		members := append([]string(nil), chat.Members...)
		if ended && m.deps.Store != nil {
			members = m.deps.Store.AudienceOf(chat.ID)
		}
		out = append(out, ObservedConversation{
			Chat:    chat,
			Members: members,
			Ended:   ended,
			Latest:  latest,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		var si, sj int64
		if out[i].Latest != nil {
			si = out[i].Latest.Sequence
		}
		if out[j].Latest != nil {
			sj = out[j].Latest.Sequence
		}
		if si != sj {
			return si > sj
		}
		return out[i].Chat.ID < out[j].Chat.ID
	})
	return out
}

func (m *Service) acceptLocked(sender, senderName string, chat ChatConversation, id string, params SendMessageParams, byPlayer bool, only []string) (MessageDelivery, []MessagingEvent, error) {
	ts := m.deps.NowSimMS()
	owners := []string{sender}
	source := chat.Members
	if only != nil {
		source = only
	}
	for _, mem := range source {
		if mem != sender && !slices.Contains(owners, mem) {
			owners = append(owners, mem)
		}
	}
	var copies []MessageCopy
	for _, agentID := range owners {
		if isOutsider(agentID) {
			continue
		}
		role := "user"
		if agentID == sender {
			role = "assistant"
		}
		copies = append(copies, MessageCopy{
			AgentID:    agentID,
			SessionKey: MakeChatSummary(chat, agentID).SessionKey,
			Role:       role,
			MessageID:  id + ":" + agentID,
			Published:  true,
			Notified:   role == "user",
		})
	}
	m.sequence++
	del := MessageDelivery{
		ID:         id,
		Sequence:   m.sequence,
		Sender:     sender,
		SenderName: senderName,
		ChatID:     chat.ID,
		Audience:   owners,
		Params:     params,
		Timestamp:  ts,
		Copies:     copies,
		ByPlayer:   byPlayer,
		Settled:    true,
	}
	if m.deps.Store != nil {
		if err := m.deps.Store.Register(del.ID, del, chat.PlaceID, nil); err != nil {
			m.sequence--
			return MessageDelivery{}, nil, err
		}
	}
	if params.Face != nil && params.Face.Name != "" {
		m.faces[chat.ID+":"+sender] = params.Face.Name
	}
	events := []MessagingEvent{{Type: "message", Delivery: &del}}
	for key, ev := range m.typing {
		if ev.ChatID == chat.ID && ev.SenderID == sender {
			delete(m.typing, key)
			ev.IsTyping = false
			ev.Speech = nil
			evCopy := ev
			events = append(events, MessagingEvent{Type: "typing", Typing: &evCopy, Audience: owners})
		}
	}
	return del, events, nil
}

func (m *Service) announceLocked(chat ChatConversation, actor string, keyParts []string, text string) []MessagingEvent {
	if !slices.Contains(chat.Members, actor) {
		return nil
	}
	if len(chat.Members) < 2 && !chat.Joinable {
		return nil
	}
	del, evs, err := m.tellLocked(chat, actor, keyParts, text, nil)
	if err != nil || del.ID == "" {
		return nil
	}
	return evs
}

func (m *Service) tellLocked(chat ChatConversation, actor string, keyParts []string, text string, only []string) (MessageDelivery, []MessagingEvent, error) {
	reqID := MessagingID(append([]string{"notice"}, keyParts...))
	id := MessagingID([]string{actor, reqID})
	if m.deps.Store != nil {
		if _, exists := m.deps.Store.Lookup(id); exists {
			return MessageDelivery{}, nil, nil
		}
	}
	return m.acceptLocked(actor, m.nameOf(actor), chat, id, SendMessageParams{
		RequestID: reqID,
		Text:      text,
		Type:      "action",
	}, false, only)
}

// notifyDelivery dispatches AwaitAnswer and OnReceive outside m.mu for one newly accepted delivery,
// matching `notifyCopy` in kazusa-ref `messaging/messaging.ts:3522-3565`.
func (m *Service) notifyDelivery(del MessageDelivery) {
	isHuddle := strings.HasPrefix(del.ChatID, "huddle:")
	opening := false
	if isHuddle && m.deps.Store != nil {
		opening = m.deps.Store.LinesUpTo(del.ChatID, del.Sequence) <= 10
	}
	for _, c := range del.Copies {
		if c.Role == "assistant" {
			m.AwaitAnswer(del, c)
		}
		if c.Role == "user" && c.ReadAt == nil && m.deps.OnReceive != nil {
			oneToOne := true
			for _, a := range del.Audience {
				if a != del.Sender && a != c.AgentID {
					oneToOne = false
					break
				}
			}
			m.deps.OnReceive(c.AgentID, perception.Stimulus{
				MessageID:  del.ID,
				SessionKey: c.SessionKey,
				Sender:     del.Sender,
				SenderName: del.SenderName,
				Text:       HeardAsParams(del.Params),
				Timestamp:  del.Timestamp,
				ByPlayer:   del.ByPlayer,
				Outsider:   isOutsider(del.Sender),
				OneToOne:   oneToOne,
				Opening:    opening,
			})
		}
	}
}

func (m *Service) emitAndNotify(evs []MessagingEvent) {
	for _, ev := range evs {
		m.emit(ev)
	}
	for _, ev := range evs {
		if ev.Type == "message" && ev.Delivery != nil {
			m.notifyDelivery(*ev.Delivery)
		}
	}
}

func (m *Service) Send(sender, senderName string, req SendRequest, roster map[string]bool, byPlayer bool) (SendMessageResult, error) {
	if strings.TrimSpace(req.RequestID) == "" {
		return SendMessageResult{}, errors.New("requestId required")
	}
	msgType := req.Type
	if msgType == "" {
		msgType = "speech"
	}
	params := SendMessageParams{
		RequestID: req.RequestID,
		Text:      req.Text,
		Type:      msgType,
		Face:      req.Face,
		Sticker:   req.Sticker,
		Voice:     req.Voice,
		Picture:   req.Picture,
	}
	id := MessagingID([]string{sender, req.RequestID})

	// Match messaging.ts:2149-2160: read JustLeft outside m.mu on aloud sends targeting named people.
	if req.Aloud && req.SessionKey == "" && len(req.Members) > 0 {
		m.mu.Lock()
		justLeftFn := m.deps.JustLeft
		placeFn := m.deps.PlaceOf
		var fallback []JustLeftEntry
		if justLeftFn == nil && placeFn != nil {
			if p, ok := placeFn(sender); ok {
				nowMS := m.deps.NowSimMS()
				for _, e := range m.recentLeft[p.PlaceID] {
					if nowMS-e.At <= 10*60*1000 {
						fallback = append(fallback, e)
					}
				}
			}
		}
		m.mu.Unlock()
		var gone []JustLeftEntry
		if justLeftFn != nil {
			gone = justLeftFn(sender)
		} else {
			gone = fallback
		}
		m.mu.Lock()
		m.goneNow[sender] = gone
		m.mu.Unlock()
	}

	m.mu.Lock()
	var del MessageDelivery
	var events []MessagingEvent
	var chat ChatConversation
	hasChat := false
	isDuplicate := false
	if m.deps.Store != nil {
		if existing, ok := m.deps.Store.Lookup(id); ok {
			eb, _ := json.Marshal(existing.Params)
			pb, _ := json.Marshal(params)
			if string(eb) != string(pb) {
				m.mu.Unlock()
				return SendMessageResult{}, errors.New("Request ID already belongs to a different message.")
			}
			del = *existing
			isDuplicate = true
			if c, ok := m.chats[del.ChatID]; ok {
				chat = c
				hasChat = true
			}
		}
	}
	if del.ID == "" {
		var chatEvs []MessagingEvent
		var err error
		chat, chatEvs, err = m.resolveChatLocked(sender, req, roster)
		if err != nil {
			m.mu.Unlock()
			return SendMessageResult{}, err
		}
		if err := m.validateMembersLocked(chat.Members, roster); err != nil {
			m.mu.Unlock()
			return SendMessageResult{}, err
		}
		hasChat = true
		events = append(events, chatEvs...)
		var accEvs []MessagingEvent
		del, accEvs, err = m.acceptLocked(sender, senderName, chat, id, params, byPlayer, nil)
		if err != nil {
			m.mu.Unlock()
			return SendMessageResult{}, err
		}
		events = append(events, accEvs...)
	}
	m.mu.Unlock()

	m.emitAndNotify(events)

	sk := ""
	if hasChat {
		sk = MakeChatSummary(chat, sender).SessionKey
	} else if len(del.Copies) > 0 {
		sk = del.Copies[0].SessionKey
	}
	recipients := []string{}
	for _, mem := range del.Audience {
		if mem != del.Sender {
			recipients = append(recipients, mem)
		}
	}
	return SendMessageResult{
		MessageID:  del.ID,
		Status:     "delivered",
		SessionKey: sk,
		Recipients: recipients,
		ChatID:     del.ChatID,
		Message:    ClientMessage(del, nil),
		Duplicate:  isDuplicate,
	}, nil
}

func (m *Service) PostAsGuest(chatID, guest, name, text, requestID, picture string) (string, error) {
	if !isGuest(guest) {
		return "", fmt.Errorf("Not a guest: %s.", guest)
	}
	if !strings.HasPrefix(chatID, "group:") {
		return "", errors.New("No such group chat.")
	}
	id := MessagingID([]string{guest, requestID})
	m.mu.Lock()
	if m.deps.Store != nil {
		if _, exists := m.deps.Store.Lookup(id); exists {
			m.mu.Unlock()
			return id, nil
		}
	}
	chat, ok := m.chats[chatID]
	if !ok || chat.Kind != "group" {
		m.mu.Unlock()
		return "", errors.New("No such group chat.")
	}
	msgType := "speech"
	if picture != "" {
		msgType = "picture"
	}
	_, evs, err := m.acceptLocked(guest, name, chat, id, SendMessageParams{
		RequestID: requestID,
		Text:      text,
		Type:      msgType,
		Picture:   picture,
	}, false, nil)
	m.mu.Unlock()
	if err != nil {
		return "", err
	}
	m.emitAndNotify(evs)
	return id, nil
}

func (m *Service) resolveChatLocked(sender string, req SendRequest, roster map[string]bool) (ChatConversation, []MessagingEvent, error) {
	if req.SessionKey != "" {
		parsed, err := ParseChatSession(req.SessionKey)
		if err != nil {
			return ChatConversation{}, nil, err
		}
		chatID, err := CanonicalConversationID(sender, req.SessionKey)
		if err != nil {
			return ChatConversation{}, nil, err
		}
		existing, exists := m.chats[chatID]
		if parsed.Kind == "huddle" {
			var ptr *ChatConversation
			if exists {
				c := existing
				ptr = &c
			}
			return m.joinHuddleLocked(sender, ptr)
		}
		if exists {
			if !slices.Contains(existing.Members, sender) {
				if existing.Kind == "group" && existing.Joinable {
					return ChatConversation{}, nil, errors.New(m.refusalLocked("chat-join-first", sender, nil))
				}
				return ChatConversation{}, nil, errors.New(m.refusalLocked("chat-unavailable", sender, nil))
			}
			if parsed.Kind == "direct" {
				if err := m.requireFriends(sender, []string{parsed.PeerOrGroupID}); err != nil {
					return ChatConversation{}, nil, err
				}
			}
			return existing, nil, nil
		}
		if parsed.Kind == "direct" {
			if parsed.PeerOrGroupID == sender {
				return ChatConversation{}, nil, errors.New("Exclude yourself from members; the sender is added automatically.")
			}
			members := []string{sender, parsed.PeerOrGroupID}
			sort.Strings(members)
			if err := m.validateMembersLocked(members, roster); err != nil {
				return ChatConversation{}, nil, err
			}
			if err := m.requireFriends(sender, []string{parsed.PeerOrGroupID}); err != nil {
				return ChatConversation{}, nil, err
			}
			chat := ChatConversation{ID: chatID, Kind: "direct", Members: members}
			ev := m.saveChatLocked(chat)
			if ev != nil {
				return chat, []MessagingEvent{*ev}, nil
			}
			return chat, nil, nil
		}
		return ChatConversation{}, nil, errors.New(m.refusalLocked("chat-unavailable", sender, nil))
	}
	if req.Aloud {
		return m.startHuddleLocked(sender, req.Members)
	}
	chat, ev, err := m.textChatLocked(sender, req.Members, req.Title, roster)
	if ev != nil {
		return chat, []MessagingEvent{*ev}, err
	}
	return chat, nil, err
}

func (m *Service) standingPlace(who string, alone bool) (PlaceRef, error) {
	if m.deps.PlaceOf != nil {
		if p, ok := m.deps.PlaceOf(who); ok {
			return p, nil
		}
	}
	if alone && m.deps.WayOf != nil {
		if p, ok := m.deps.WayOf(who); ok {
			return p, nil
		}
	}
	return PlaceRef{}, errors.New(m.refusalLocked("aloud-on-the-way", who, nil))
}

func (m *Service) joinedAtMap(chat ChatConversation, members, joining []string) map[string]int64 {
	now := m.deps.NowSimMS()
	out := make(map[string]int64, len(members))
	for id, ts := range chat.JoinedAt {
		if slices.Contains(members, id) {
			out[id] = ts
		}
	}
	for _, id := range joining {
		out[id] = now
	}
	return out
}

func (m *Service) leaveHuddleLocked(chat ChatConversation, who string, keyParts []string, text string) []MessagingEvent {
	evs := m.announceLocked(chat, who, keyParts, text)
	var members []string
	for _, mem := range chat.Members {
		if mem != who {
			members = append(members, mem)
		}
	}
	if len(members) < 2 {
		members = []string{}
	}
	chat.Members = members
	if ce := m.saveChatLocked(chat); ce != nil {
		evs = append(evs, *ce)
	}
	return evs
}

func (m *Service) leaveOtherHuddlesLocked(who, keep string) []MessagingEvent {
	var evs []MessagingEvent
	for _, chat := range m.chats {
		if chat.Kind != "huddle" || chat.ID == keep || !slices.Contains(chat.Members, who) {
			continue
		}
		if len(chat.Members) == 1 {
			chat.Members = []string{}
			if ce := m.saveChatLocked(chat); ce != nil {
				evs = append(evs, *ce)
			}
			continue
		}
		evs = append(evs, m.leaveHuddleLocked(chat, who, []string{"drift", who, chat.ID, keep, fmt.Sprint(m.deps.NowSimMS())}, "moves to another conversation")...)
	}
	return evs
}

func (m *Service) startHuddleLocked(sender string, others []string) (ChatConversation, []MessagingEvent, error) {
	if slices.Contains(others, sender) {
		return ChatConversation{}, nil, errors.New(m.refusalLocked("aloud-self", sender, nil))
	}
	place, err := m.standingPlace(sender, len(others) == 0)
	if err != nil {
		return ChatConversation{}, nil, err
	}
	for _, other := range others {
		if m.deps.PlaceOf == nil {
			continue
		}
		op, ok := m.deps.PlaceOf(other)
		if !ok || op.PlaceID != place.PlaceID {
			return ChatConversation{}, nil, errors.New(m.notHereLocked(sender, other))
		}
	}
	huddleOf := func(who string) (ChatConversation, bool) {
		for _, c := range m.chats {
			if c.Kind == "huddle" && c.PlaceID == place.PlaceID && slices.Contains(c.Members, who) {
				return c, true
			}
		}
		return ChatConversation{}, false
	}
	mine, hasMine := huddleOf(sender)
	var theirs ChatConversation
	hasTheirs := false
	for _, o := range others {
		if c, ok := huddleOf(o); ok {
			if !hasMine || c.ID != mine.ID {
				theirs = c
				hasTheirs = true
			}
			break
		}
	}
	var free []string
	for _, o := range others {
		if _, ok := huddleOf(o); !ok {
			free = append(free, o)
		}
	}
	thereID := ""
	if hasTheirs {
		thereID = theirs.ID
	} else if hasMine {
		thereID = mine.ID
	}
	var unheard []string
	for _, o := range others {
		if c, ok := huddleOf(o); ok && c.ID != thereID {
			unheard = append(unheard, o)
		}
	}
	m.unheardBy[sender] = unheard

	var target ChatConversation
	var evs []MessagingEvent
	joining := append([]string(nil), free...)
	if hasTheirs {
		evs = append(evs, m.leaveOtherHuddlesLocked(sender, theirs.ID)...)
		target = theirs
		target.Members = append(append([]string(nil), theirs.Members...), sender)
		joining = append(joining, sender)
	} else if hasMine {
		target = mine
	} else {
		title := "Talking at " + place.Title
		if strings.HasPrefix(place.PlaceID, "way:") {
			title = place.Title
		}
		target = ChatConversation{
			ID:      "huddle:" + NewChatID(),
			Kind:    "huddle",
			Members: []string{sender},
			Title:   title,
			PlaceID: place.PlaceID,
		}
		joining = append(joining, sender)
		evs = append(evs, m.leaveOtherHuddlesLocked(sender, target.ID)...)
	}
	seen := make(map[string]bool)
	var members []string
	for _, id := range append(append([]string(nil), target.Members...), free...) {
		if !seen[id] {
			seen[id] = true
			members = append(members, id)
		}
	}
	sort.Strings(members)
	target.Members = members
	target.JoinedAt = m.joinedAtMap(target, members, joining)
	if ce := m.saveChatLocked(target); ce != nil {
		evs = append(evs, *ce)
	}
	for _, o := range free {
		evs = append(evs, m.leaveOtherHuddlesLocked(o, target.ID)...)
	}
	return target, evs, nil
}

func (m *Service) joinHuddleLocked(sender string, addressed *ChatConversation) (ChatConversation, []MessagingEvent, error) {
	chat := addressed
	for chat != nil && chat.MergedInto != "" {
		next, ok := m.chats[chat.MergedInto]
		if !ok {
			chat = nil
			break
		}
		chat = &next
	}
	if chat == nil || len(chat.Members) == 0 {
		return ChatConversation{}, nil, &ConversationOverError{Msg: m.refusalLocked("conversation-over", sender, nil)}
	}
	if slices.Contains(chat.Members, sender) {
		return *chat, nil, nil
	}
	if m.deps.PlaceOf != nil {
		p, ok := m.deps.PlaceOf(sender)
		if !ok || p.PlaceID != chat.PlaceID {
			return ChatConversation{}, nil, errors.New(m.refusalLocked("aloud-not-there", sender, nil))
		}
	}
	evs := m.leaveOtherHuddlesLocked(sender, chat.ID)
	members := append(append([]string(nil), chat.Members...), sender)
	sort.Strings(members)
	joined := *chat
	joined.Members = members
	joined.JoinedAt = m.joinedAtMap(joined, members, []string{sender})
	if ev := m.saveChatLocked(joined); ev != nil {
		evs = append(evs, *ev)
	}
	return joined, evs, nil
}

func (m *Service) HuddlesAt(placeID string) []Huddle {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Huddle
	for _, c := range m.chats {
		if c.Kind == "huddle" && c.PlaceID == placeID && len(c.Members) > 0 {
			out = append(out, Huddle{Address: HuddleAddress(c.ID), Members: append([]string(nil), c.Members...)})
		}
	}
	return out
}

func (m *Service) RenamePlace(from, to string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, c := range m.chats {
		if c.Kind == "huddle" && c.PlaceID == from {
			c.PlaceID = to
			m.chats[id] = c
			if m.deps.Store != nil {
				_ = m.deps.Store.SaveChatMeta(c)
			}
		}
	}
}

func (m *Service) TuneOut(agentID, sessionKey string) (*ChatSummary, bool) {
	chatID, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return nil, false
	}
	m.mu.Lock()
	chat, ok := m.chats[chatID]
	if !ok || chat.Kind != "huddle" || !slices.Contains(chat.Members, agentID) {
		m.mu.Unlock()
		return nil, false
	}
	var members []string
	for _, mem := range chat.Members {
		if mem != agentID {
			members = append(members, mem)
		}
	}
	if len(members) == 0 {
		m.mu.Unlock()
		return nil, false
	}
	var evs []MessagingEvent
	if len(members) == 1 {
		aside := "lets the talk drop and turns back to other things"
		if m.deps.SkillText != nil {
			if txt := strings.TrimSpace(m.deps.SkillText("kazusa-deliveries#tuned-out-aside", agentID, nil)); txt != "" {
				aside = txt
			}
		}
		evs = m.leaveHuddleLocked(chat, agentID, []string{"tune-out", agentID, chat.ID, fmt.Sprint(m.deps.NowSimMS())}, aside)
	} else {
		chat.Members = members
		if ce := m.saveChatLocked(chat); ce != nil {
			evs = append(evs, *ce)
		}
	}
	m.mu.Unlock()
	m.emitAndNotify(evs)
	s := MakeChatSummary(chat, agentID)
	return &s, true
}

func (m *Service) LeavePlace(who, placeID, toward string, at int64) {
	m.mu.Lock()
	saying := append([]*activeSpeech(nil), m.speeches[who]...)
	m.mu.Unlock()
	for _, sp := range saying {
		sp.markHurry()
	}
	for _, sp := range saying {
		<-sp.ended
	}
	m.mu.Lock()
	var evs []MessagingEvent
	text := "has left"
	if toward != "" {
		text = "has left, heading toward " + toward
	}
	for _, c := range m.chats {
		if c.Kind != "huddle" || c.PlaceID != placeID || !slices.Contains(c.Members, who) {
			continue
		}
		evs = append(evs, m.leaveHuddleLocked(c, who, []string{"leave", who, c.ID, fmt.Sprint(at)}, text)...)
	}
	if placeID != "" {
		kept := m.recentLeft[placeID][:0]
		for _, e := range m.recentLeft[placeID] {
			if e.ID != who && at-e.At <= 10*60*1000 {
				kept = append(kept, e)
			}
		}
		m.recentLeft[placeID] = append(kept, JustLeftEntry{ID: who, Toward: toward, At: at})
	}
	m.mu.Unlock()
	m.emitAndNotify(evs)
}

func (m *Service) ManageChat(agentID string, params ManageChatParams, roster map[string]bool) (ChatSummary, error) {
	m.mu.Lock()
	var evs []MessagingEvent
	if params.Action == "join" {
		chatID, err := CanonicalConversationID(agentID, params.SessionKey)
		if err != nil {
			m.mu.Unlock()
			return ChatSummary{}, err
		}
		chat, ok := m.chats[chatID]
		if !ok || chat.Kind != "group" || !chat.Joinable {
			m.mu.Unlock()
			return ChatSummary{}, errors.New(m.refusalLocked("chat-not-joinable", agentID, nil))
		}
		if slices.Contains(chat.Members, agentID) {
			m.mu.Unlock()
			return MakeChatSummary(chat, agentID), nil
		}
		updated := chat
		updated.Members = append(append([]string(nil), chat.Members...), agentID)
		sort.Strings(updated.Members)
		if err := m.validateMembersLocked(updated.Members, roster); err != nil {
			m.mu.Unlock()
			return ChatSummary{}, err
		}
		if ce := m.saveChatLocked(updated); ce != nil {
			evs = append(evs, *ce)
		}
		evs = append(evs, m.announceLocked(updated, agentID, []string{chat.ID, agentID, "join", fmt.Sprint(m.deps.NowSimMS())}, "joins the chat")...)
		m.mu.Unlock()
		for _, ev := range evs {
			m.emit(ev)
		}
		return MakeChatSummary(updated, agentID), nil
	}

	chatID, err := CanonicalConversationID(agentID, params.SessionKey)
	if err != nil {
		m.mu.Unlock()
		return ChatSummary{}, err
	}
	chat, ok := m.chats[chatID]
	if !ok || !slices.Contains(chat.Members, agentID) {
		m.mu.Unlock()
		return ChatSummary{}, fmt.Errorf("%s is not a member of this chat", agentID)
	}
	if chat.Kind == "huddle" {
		if params.Action != "leave" {
			m.mu.Unlock()
			return ChatSummary{}, errors.New(m.refusalLocked("conversation-leave-only", agentID, nil))
		}
		evs = m.leaveHuddleLocked(chat, agentID, []string{"step-back", agentID, chat.ID, fmt.Sprint(m.deps.NowSimMS())}, "steps back from the conversation")
		updated := m.chats[chat.ID]
		m.mu.Unlock()
		for _, ev := range evs {
			m.emit(ev)
		}
		return MakeChatSummary(updated, agentID), nil
	}
	if chat.Kind != "group" {
		m.mu.Unlock()
		return ChatSummary{}, errors.New("Direct chats have fixed membership; create a new group instead.")
	}

	members := append([]string(nil), chat.Members...)
	title := chat.Title
	changeText := ""
	going := false
	switch params.Action {
	case "add_members":
		if err := m.validateMembersLocked(params.Members, roster); err != nil {
			m.mu.Unlock()
			return ChatSummary{}, err
		}
		var added []string
		for _, id := range params.Members {
			if !slices.Contains(members, id) {
				added = append(added, id)
				members = append(members, id)
			}
		}
		if err := m.validateMembersLocked(members, roster); err != nil {
			m.mu.Unlock()
			return ChatSummary{}, err
		}
		if err := m.requireFriends(agentID, added); err != nil {
			m.mu.Unlock()
			return ChatSummary{}, err
		}
		sort.Strings(members)
		if len(added) > 0 {
			changeText = "adds " + m.namesOf(added) + " to the chat"
		}
	case "remove_members":
		var removed, kept []string
		for _, mem := range members {
			if slices.Contains(params.Members, mem) {
				removed = append(removed, mem)
			} else {
				kept = append(kept, mem)
			}
		}
		members = kept
		if len(removed) > 0 {
			changeText = "removes " + m.namesOf(removed) + " from the chat"
			going = true
		}
	case "leave":
		var kept []string
		for _, mem := range members {
			if mem != agentID {
				kept = append(kept, mem)
			}
		}
		members = kept
		changeText = "leaves the chat"
		going = true
	case "rename":
		if params.Title != chat.Title {
			title = params.Title
			changeText = fmt.Sprintf("renames the chat to \"%s\"", params.Title)
		}
	default:
		m.mu.Unlock()
		return ChatSummary{}, fmt.Errorf("unknown manage action: %s", params.Action)
	}
	updated := chat
	updated.Members = members
	updated.Title = title
	key := append([]string{chat.ID, agentID, params.Action}, members...)
	key = append(key, fmt.Sprint(m.deps.NowSimMS()))
	if changeText != "" && going {
		evs = append(evs, m.announceLocked(chat, agentID, key, changeText)...)
	}
	if ce := m.saveChatLocked(updated); ce != nil {
		evs = append(evs, *ce)
	}
	if changeText != "" && !going {
		evs = append(evs, m.announceLocked(updated, agentID, key, changeText)...)
	}
	m.mu.Unlock()
	m.emitAndNotify(evs)
	return MakeChatSummary(updated, agentID), nil
}

// LeaveGroups removes `who` from every group before deletion and returns a settle callback
// (pass deleted=false to restore them).
func (m *Service) LeaveGroups(who string) func(deleted bool) {
	m.mu.Lock()
	m.leaving[who] = true
	var left []string
	var evs []MessagingEvent
	for _, c := range m.chats {
		if c.Kind != "group" || !slices.Contains(c.Members, who) {
			continue
		}
		evs = append(evs, m.announceLocked(c, who, []string{uuid.NewString()}, "leaves the chat")...)
		left = append(left, c.ID)
		var kept []string
		for _, mem := range c.Members {
			if mem != who {
				kept = append(kept, mem)
			}
		}
		c.Members = kept
		if ce := m.saveChatLocked(c); ce != nil {
			evs = append(evs, *ce)
		}
	}
	m.mu.Unlock()
	m.emitAndNotify(evs)
	return func(deleted bool) {
		m.mu.Lock()
		delete(m.leaving, who)
		var backEvs []MessagingEvent
		if !deleted {
			for _, id := range left {
				c, ok := m.chats[id]
				if !ok || slices.Contains(c.Members, who) {
					continue
				}
				c.Members = append(append([]string(nil), c.Members...), who)
				sort.Strings(c.Members)
				if ce := m.saveChatLocked(c); ce != nil {
					backEvs = append(backEvs, *ce)
				}
				backEvs = append(backEvs, m.announceLocked(c, who, []string{uuid.NewString()}, "joins the chat")...)
			}
		}
		m.mu.Unlock()
		m.emitAndNotify(backEvs)
	}
}

func (m *Service) ReadChat(agentID, sessionKey string) (*OpenedChat, bool) {
	chatID, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return nil, false
	}
	m.mu.Lock()
	chat, ok := m.chats[chatID]
	m.mu.Unlock()
	if !ok || !slices.Contains(chat.Members, agentID) {
		return nil, false
	}
	ledger := MakeChatSummary(chat, agentID).SessionKey
	aloud := chat.Kind == "huddle"
	var unread []MessageDelivery
	if !aloud && m.deps.Store != nil {
		for _, d := range m.deps.Store.UnreadFrom(agentID, chatID) {
			if d.Sender == agentID {
				continue
			}
			for _, c := range d.Copies {
				if c.AgentID == agentID && c.Role == "user" && c.ReadAt == nil {
					unread = append(unread, d)
					break
				}
			}
		}
	}
	var lines []MessageDelivery
	if !aloud && m.deps.Store != nil {
		if len(unread) > 0 {
			start := len(unread) - OpenUnreadLimit
			if start < 0 {
				start = 0
			}
			lines = unread[start:]
		} else {
			p := m.deps.Store.Page(chatID, agentID, nil, OpenReadLimit)
			for _, sd := range p.Messages {
				lines = append(lines, sd.Value)
			}
		}
	}
	var keys []string
	for _, d := range unread {
		for _, c := range d.Copies {
			if c.AgentID == agentID && c.Role == "user" {
				keys = append(keys, perception.StimulusKeySHA256(c.SessionKey, d.ID))
				break
			}
		}
	}
	if len(keys) > 0 {
		m.MarkRead(agentID, keys, []string{ledger})
	}
	outLines := make([]ChatLine, len(lines))
	for i, d := range lines {
		outLines[i] = ChatLine{
			ID:         d.ID,
			SessionKey: ledger,
			Sender:     d.Sender,
			SenderName: d.SenderName,
			Timestamp:  d.Timestamp,
			Text:       HeardAsParams(d.Params),
		}
	}
	title := chat.Title
	if chat.Kind != "group" {
		title = ""
	}
	return &OpenedChat{
		SessionKey: ledger,
		Kind:       chat.Kind,
		Title:      title,
		Unread:     len(unread),
		Keys:       keys,
		Lines:      outLines,
	}, true
}

func (m *Service) MarkRead(agentID string, keys, sessionKeys []string) {
	if len(keys) == 0 || len(sessionKeys) == 0 || m.deps.Store == nil {
		return
	}
	shown := make(map[string]bool, len(keys))
	for _, k := range keys {
		shown[k] = true
	}
	chats := make(map[string]bool, len(sessionKeys))
	chatIDs := make(map[string]bool)
	for _, sk := range sessionKeys {
		chats[sk] = true
		if cid, err := CanonicalConversationID(agentID, sk); err == nil {
			chatIDs[cid] = true
		}
	}
	readAt := m.deps.NowSimMS()
	var events []MessagingEvent
	// Serialize UnreadFrom -> modify -> Register under m.mu so concurrent MarkRead calls
	// cannot overwrite each other's ReadAt copy timestamps.
	m.mu.Lock()
	for cid := range chatIDs {
		cands := m.deps.Store.UnreadFrom(agentID, cid)
		var upTo int64
		hasUpTo := false
		type entry struct {
			del  MessageDelivery
			idx  int
			seen bool
		}
		var unread []entry
		for _, d := range cands {
			idx := -1
			for i, c := range d.Copies {
				if c.AgentID == agentID && c.Role == "user" && chats[c.SessionKey] {
					idx = i
					break
				}
			}
			if idx < 0 {
				continue
			}
			seen := shown[perception.StimulusKeySHA256(d.Copies[idx].SessionKey, d.ID)]
			if seen && (!hasUpTo || d.Sequence > upTo) {
				upTo = d.Sequence
				hasUpTo = true
			}
			if d.Copies[idx].ReadAt == nil {
				unread = append(unread, entry{del: d, idx: idx, seen: seen})
			}
		}
		if !hasUpTo {
			continue
		}
		var ids []string
		audSet := make(map[string]bool)
		for _, e := range unread {
			if e.del.Sequence > upTo {
				continue
			}
			// In a huddle, only explicitly seen lines are marked read; in text chats, everything up to upTo is read.
			if !e.seen && strings.Contains(e.del.Copies[e.idx].SessionKey, ":chat:huddle:") {
				continue
			}
			r := readAt
			e.del.Copies[e.idx].ReadAt = &r
			_ = m.deps.Store.Register(e.del.ID, e.del, "", nil)
			ids = append(ids, e.del.ID)
			for _, a := range e.del.Audience {
				audSet[a] = true
			}
		}
		if len(ids) > 0 {
			aud := make([]string, 0, len(audSet))
			for a := range audSet {
				aud = append(aud, a)
			}
			sort.Strings(aud)
			events = append(events, MessagingEvent{
				Type:     "read",
				Read:     &ReadEvent{Type: "read", ChatID: cid, ReaderID: agentID, ReadAt: readAt, MessageIDs: ids},
				Audience: aud,
			})
		}
	}
	m.mu.Unlock()
	for _, ev := range events {
		m.emit(ev)
	}
}

func (m *Service) Inbox(agentID string, since, ownSince int64) []InboxRow {
	m.mu.Lock()
	var mine []ChatConversation
	for _, c := range m.chats {
		if slices.Contains(c.Members, agentID) {
			mine = append(mine, c)
		}
	}
	m.mu.Unlock()
	if m.deps.Store == nil {
		return nil
	}
	var rows []InboxRow
	for _, chat := range mine {
		latest, ok := m.deps.Store.Latest(chat.ID, agentID)
		if !ok {
			continue
		}
		threshold := since
		if latest.Value.Sender == agentID {
			threshold = ownSince
		}
		if latest.Value.Timestamp < threshold {
			continue
		}
		unreadCount := 0
		for _, d := range m.deps.Store.UnreadFrom(agentID, chat.ID) {
			if d.Sender == agentID {
				continue
			}
			isRead := false
			for _, c := range d.Copies {
				if c.AgentID == agentID && c.ReadAt != nil {
					isRead = true
					break
				}
			}
			if !isRead {
				unreadCount++
			}
		}
		conv := m.deps.Store.Conversation(agentID, chat.ID, &since)
		var others []string
		for _, mem := range chat.Members {
			if mem != agentID {
				others = append(others, mem)
			}
		}
		title := chat.Title
		if chat.Kind != "group" {
			title = ""
		}
		rows = append(rows, InboxRow{
			SessionKey: MakeChatSummary(chat, agentID).SessionKey,
			Kind:       chat.Kind,
			Title:      title,
			Others:     others,
			Last: ChatLine{
				ID:         latest.Value.ID,
				Sender:     latest.Value.Sender,
				SenderName: latest.Value.SenderName,
				Timestamp:  latest.Value.Timestamp,
				Text:       HeardAsParams(latest.Value.Params),
			},
			Unread:   unreadCount,
			Awaiting: conv.LastRead,
		})
	}
	sort.Slice(rows, func(i, j int) bool {
		return rows[i].Last.Timestamp > rows[j].Last.Timestamp
	})
	return rows
}

func (m *Service) ChatFacts(agentID string, sessionKeys []string) []ChatFacts {
	seen := make(map[string]bool)
	var out []ChatFacts
	for _, sk := range sessionKeys {
		if seen[sk] {
			continue
		}
		seen[sk] = true
		cid, err := CanonicalConversationID(agentID, sk)
		if err != nil {
			continue
		}
		m.mu.Lock()
		chat, ok := m.chats[cid]
		m.mu.Unlock()
		if !ok || !slices.Contains(chat.Members, agentID) {
			continue
		}
		conv := ConversationState{}
		if m.deps.Store != nil {
			conv = m.deps.Store.Conversation(agentID, chat.ID, nil)
		}
		var joined *int64
		if ts, ok := chat.JoinedAt[agentID]; ok {
			t := ts
			joined = &t
		}
		title := chat.Title
		if chat.Kind == "direct" {
			title = ""
		}
		out = append(out, ChatFacts{
			SessionKey:   MakeChatSummary(chat, agentID).SessionKey,
			Kind:         chat.Kind,
			Title:        title,
			MemberCount:  len(chat.Members),
			LastSpokeAt:  conv.LastSpokeAt,
			JoinedAt:     joined,
			Unanswered:   conv.Unanswered,
			WaitingSince: conv.WaitingSince,
			UnansweredBy: conv.UnansweredBy,
		})
	}
	return out
}

func (m *Service) Traffic(agentID, sessionKey string, simTime int64) (*GroupTraffic, bool) {
	cid, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return nil, false
	}
	m.mu.Lock()
	chat, ok := m.chats[cid]
	m.mu.Unlock()
	if !ok || chat.Kind != "group" || !slices.Contains(chat.Members, agentID) || m.deps.Store == nil {
		return nil, false
	}
	page := m.deps.Store.Page(chat.ID, agentID, nil, 100)
	lines := 0
	for _, sd := range page.Messages {
		if simTime-sd.Value.Timestamp <= OpenChatMS {
			lines++
		}
	}
	return &GroupTraffic{
		Lines: lines,
		Mine:  m.deps.Store.SentSince(agentID, chat.ID, simTime-OwnLinesMS),
	}, true
}

func (m *Service) Phone(agentID string, simTime int64) []OpenChat {
	m.mu.Lock()
	var directs []ChatConversation
	for _, c := range m.chats {
		if c.Kind == "direct" && slices.Contains(c.Members, agentID) {
			directs = append(directs, c)
		}
	}
	m.mu.Unlock()
	if m.deps.Store == nil {
		return nil
	}
	var out []OpenChat
	for _, chat := range directs {
		other := ""
		for _, mem := range chat.Members {
			if mem != agentID {
				other = mem
				break
			}
		}
		if other == "" || isUser(other) {
			continue
		}
		latest, ok := m.deps.Store.Latest(chat.ID, agentID)
		if !ok || simTime-latest.Value.Timestamp > OpenChatMS {
			continue
		}
		ex := m.deps.Store.Exchange(agentID, chat.ID, ExchangeGapMS)
		msgs := 1
		both := false
		if ex != nil {
			msgs = ex.Messages
			both = ex.Answered && ex.Heard
		}
		out = append(out, OpenChat{
			SessionKey:   MakeChatSummary(chat, agentID).SessionKey,
			With:         other,
			Messages:     msgs,
			BothWrote:    both,
			LastFromThem: latest.Value.Sender == other,
			LastAt:       latest.Value.Timestamp,
			Newest:       HeardAsParams(latest.Value.Params),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastAt > out[j].LastAt
	})
	return out
}

func (m *Service) RecentLines(agentID string, sessionKeys []string, now int64, except []string, shape TailShape) []ChatLine {
	if m.deps.Store == nil {
		return nil
	}
	m.deps.Store.CloseQuiet(now)
	skip := make(map[string]bool, len(except))
	for _, e := range except {
		skip[e] = true
	}
	seenSK := make(map[string]bool)
	var out []ChatLine
	for _, sk := range sessionKeys {
		if seenSK[sk] {
			continue
		}
		seenSK[sk] = true
		cid, err := CanonicalConversationID(agentID, sk)
		if err != nil {
			continue
		}
		after := int64(math.MinInt64)
		if c, ok := m.deps.Store.LastClosed(cid); ok {
			acrossSilence := MediumOf(cid) == ChatMediumText
			after = c.LastSequence
			cur := c
			for kept := 0; kept < shape.ClosedChunks && cur != nil && (acrossSilence || cur.Closed == "size"); kept++ {
				after = cur.FirstSequence - 1
				if prev, ok := m.deps.Store.ChunkBefore(cur.ChatID, cur.FirstSequence); ok {
					cur = prev
				} else {
					cur = nil
				}
			}
		}
		page := m.deps.Store.Page(cid, agentID, nil, RecentLinesLimit)
		var took []ChunkLine
		for _, sd := range page.Messages {
			d := sd.Value
			own := d.Sender == agentID
			read := false
			for _, c := range d.Copies {
				if c.AgentID == agentID && c.ReadAt != nil {
					read = true
					break
				}
			}
			if (!own && !read) || skip[perception.StimulusKeySHA256(sk, d.ID)] {
				continue
			}
			took = append(took, ChunkLine{
				ID:         d.ID,
				Sequence:   d.Sequence,
				Timestamp:  d.Timestamp,
				Sender:     d.Sender,
				SenderName: d.SenderName,
				Text:       HeardAsParams(d.Params),
			})
		}
		for _, cl := range TailOf(took, after, now, shape) {
			out = append(out, ChatLine{
				ID:         cl.ID,
				SessionKey: sk,
				Sender:     cl.Sender,
				SenderName: cl.SenderName,
				Timestamp:  cl.Timestamp,
				Text:       cl.Text,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Timestamp != out[j].Timestamp {
			return out[i].Timestamp < out[j].Timestamp
		}
		return out[i].SessionKey < out[j].SessionKey
	})
	return out
}

func (m *Service) Episodes(agentID string, query EpisodeSearchQuery, budget int) []Episode {
	if m.deps.Store == nil {
		return nil
	}
	return FindEpisodes(m.deps.Store, agentID, query, budget)
}

func (m *Service) SetTyping(agentID, agentName, sessionKey string, isTyping bool, mode string) error {
	return m.SetTypingFull(agentID, agentName, sessionKey, isTyping, mode, nil, true, false)
}

// SetTypingFull mirrors `setTyping` in kazusa-ref `messaging/messaging.ts:677-713`.
func (m *Service) SetTypingFull(agentID, agentName, sessionKey string, isTyping bool, mode string, speech *TypingSpeech, lapses bool, recording bool) error {
	cid, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return err
	}
	if mode != "speaking" {
		mode = "typing"
	}
	m.mu.Lock()
	chat, ok := m.chats[cid]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("no chat %s", cid)
	}
	key := cid + ":" + agentID
	ev := TypingEvent{
		Type:       "typing",
		ChatID:     cid,
		SessionKey: sessionKey,
		SenderID:   agentID,
		SenderName: agentName,
		IsTyping:   isTyping,
		Mode:       mode,
	}
	if isTyping && lapses {
		ev.ExpiresAt = time.Now().Add(8 * time.Second).UnixMilli()
	}
	if isTyping && mode == "typing" && recording {
		ev.Recording = true
	}
	if isTyping && mode == "speaking" && speech != nil {
		ev.Speech = speech
	}
	if isTyping {
		m.typing[key] = ev
	} else {
		delete(m.typing, key)
	}
	aud := append([]string(nil), chat.Members...)
	m.mu.Unlock()
	m.emit(MessagingEvent{Type: "typing", Typing: &ev, Audience: aud})
	return nil
}

// GetComposingChats mirrors `getComposingChats` in kazusa-ref `messaging/messaging.ts`.
func (m *Service) GetComposingChats(agentID string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UnixMilli()
	var out []string
	for k, ev := range m.typing {
		if ev.ExpiresAt > 0 && ev.ExpiresAt <= now {
			delete(m.typing, k)
			continue
		}
		if ev.SenderID == agentID && ev.IsTyping {
			out = append(out, ev.ChatID)
		}
	}
	sort.Strings(out)
	return out
}

func (m *Service) GetTyping(viewerID string) []TypingEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now().UnixMilli()
	var out []TypingEvent
	for k, ev := range m.typing {
		if ev.ExpiresAt > 0 && ev.ExpiresAt <= now {
			delete(m.typing, k)
			continue
		}
		if viewerID != "" {
			chat, ok := m.chats[ev.ChatID]
			if !ok || !slices.Contains(chat.Members, viewerID) {
				continue
			}
		}
		out = append(out, ev)
	}
	return out
}

// ClearTyping clears active typing/speaking indicators for agentID in sessionKey (`messaging.ts:727`).
func (m *Service) ClearTyping(agentID, sessionKey string) {
	cid, err := CanonicalConversationID(agentID, sessionKey)
	if err != nil {
		return
	}
	m.mu.Lock()
	var evs []MessagingEvent
	for k, ev := range m.typing {
		if ev.ChatID == cid && ev.SenderID == agentID {
			delete(m.typing, k)
			ev.IsTyping = false
			ev.Speech = nil
			cp := ev
			var aud []string
			if c, ok := m.chats[cid]; ok {
				aud = append([]string(nil), c.Members...)
			}
			evs = append(evs, MessagingEvent{Type: "typing", Typing: &cp, Audience: aud})
		}
	}
	m.mu.Unlock()
	for _, ev := range evs {
		m.emit(ev)
	}
}

// ShownFace returns the last face mood shown by agentID in chatID (`messaging.ts:847`).
func (m *Service) ShownFace(chatID, agentID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.faces[chatID+":"+agentID]
}

// ChatOf returns a copy of the conversation metadata by ID (`messaging.ts:1426`).
func (m *Service) ChatOf(chatID string) (ChatConversation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.chats[chatID]
	if !ok {
		return ChatConversation{}, false
	}
	c.Members = append([]string(nil), c.Members...)
	return c, true
}

// SetStartingFriends sets whether two characters start as friends (#294, `messaging.ts:1074`).
func (m *Service) SetStartingFriends(a, b string, areFriends bool) error {
	if m.deps.Friends == nil {
		return errors.New("This world has no friend lists.")
	}
	if err := m.deps.Friends.SetStart(a, b, areFriends); err != nil {
		return err
	}
	m.emitAndNotify([]MessagingEvent{{Type: "friends", Members: []string{a, b}}})
	return nil
}

// FriendsOf returns the friend list for agentID among others (`messaging.ts:1074`).
func (m *Service) FriendsOf(agentID string, others []string) FriendList {
	if m.deps.Friends == nil {
		return FriendList{
			Friends:  nonNilStrings(others),
			Incoming: []string{},
			Outgoing: []string{},
			Starting: []string{},
			Settled:  []string{},
			Ended:    []string{},
		}
	}
	return m.deps.Friends.ListOf(agentID, others)
}

// MessageLog proxies `MessageStore.Log` (`messaging.ts:1379`).
func (m *Service) MessageLog(w LogWindow) []MessageDelivery {
	if m.deps.Store == nil {
		return []MessageDelivery{}
	}
	return m.deps.Store.Log(w)
}
