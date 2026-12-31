package messaging

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const ObservedPageSize = 50

type ObservedChatsQuery struct {
	IDs    []string
	Type   string // "text" | "huddle"
	Kind   string // "direct" | "group"
	Member string
	AnyOf  []string
	Query  string
	Named  []string
	Before string
	Limit  int
}

type ObservedLastMessage struct {
	Text       string `json:"text"`
	Timestamp  int64  `json:"timestamp"`
	Sequence   int64  `json:"sequence"`
	SenderID   string `json:"senderId"`
	SenderName string `json:"senderName"`
	Type       string `json:"type,omitempty"`
}

type ObservedChatView struct {
	ID          string               `json:"id"`
	Type        string               `json:"type"`
	Name        string               `json:"name"`
	Members     []string             `json:"members"`
	PlaceID     string               `json:"placeId,omitempty"`
	Joinable    bool                 `json:"joinable,omitempty"`
	Ended       bool                 `json:"ended,omitempty"`
	LastMessage *ObservedLastMessage `json:"lastMessage,omitempty"`
	Gone        map[string]string    `json:"gone,omitempty"`
}

type ObservedChatsResponse struct {
	Chats      []ObservedChatView `json:"chats"`
	HasMore    bool               `json:"hasMore"`
	NextCursor string             `json:"nextCursor,omitempty"`
}

type ClientChatView struct {
	ID          string               `json:"id"`
	SessionKey  string               `json:"sessionKey"`
	Type        string               `json:"type"`
	Name        string               `json:"name"`
	Members     []string             `json:"members"`
	PlaceID     string               `json:"placeId,omitempty"`
	Joinable    bool                 `json:"joinable,omitempty"`
	LastMessage *ObservedLastMessage `json:"lastMessage,omitempty"`
	Gone        map[string]string    `json:"gone,omitempty"`
}

// MatchesObserved mirrors `matchesObserved` in kazusa-ref `messaging/http.ts`.
func MatchesObserved(oc ObservedConversation, q ObservedChatsQuery) bool {
	if q.Kind != "" && oc.Chat.Kind != q.Kind {
		return false
	}
	if q.Member != "" && !slices.Contains(oc.Members, q.Member) {
		return false
	}
	if len(q.AnyOf) > 0 {
		anyHit := false
		for _, id := range oc.Members {
			if slices.Contains(q.AnyOf, id) {
				anyHit = true
				break
			}
		}
		if !anyHit {
			return false
		}
	}
	needle := strings.ToLower(strings.TrimSpace(q.Query))
	if needle == "" {
		return true
	}
	if strings.Contains(strings.ToLower(oc.Chat.Title), needle) {
		return true
	}
	if oc.Latest != nil && strings.Contains(strings.ToLower(oc.Latest.Params.Text), needle) {
		return true
	}
	for _, id := range oc.Members {
		if strings.Contains(strings.ToLower(id), needle) || slices.Contains(q.Named, id) {
			return true
		}
	}
	return false
}

// CursorOf returns `sequence:chatId`, matching kazusa-ref `cursorOf`.
func CursorOf(oc ObservedConversation) string {
	var seq int64
	if oc.Latest != nil {
		seq = oc.Latest.Sequence
	}
	return fmt.Sprintf("%d:%s", seq, oc.Chat.ID)
}

// ObservedPage slices a newest-first list after `before` cursor.
func ObservedPage(listed []ObservedConversation, before string, limit int) ObservedChatsResponse {
	if limit <= 0 {
		limit = ObservedPageSize
	}
	start := 0
	if before != "" {
		if seqStr, id, ok := strings.Cut(before, ":"); ok {
			seq, _ := strconv.ParseInt(seqStr, 10, 64)
			start = len(listed)
			for i, item := range listed {
				var at int64
				if item.Latest != nil {
					at = item.Latest.Sequence
				}
				if at < seq || (at == seq && item.Chat.ID > id) {
					start = i
					break
				}
			}
		}
	}
	end := start + limit
	if end > len(listed) {
		end = len(listed)
	}
	page := listed[start:end]
	chats := make([]ObservedChatView, len(page))
	for i, item := range page {
		chats[i] = ObservedChat(item)
	}
	hasMore := start+limit < len(listed)
	resp := ObservedChatsResponse{Chats: chats, HasMore: hasMore}
	if hasMore && len(page) > 0 {
		resp.NextCursor = CursorOf(page[len(page)-1])
	}
	return resp
}

func nonNilStrings(in []string) []string {
	out := make([]string, len(in))
	copy(out, in)
	return out
}

// ClientChat maps a ChatSummary into the client API shape.
func ClientChat(s ChatSummary, viewer string) ClientChatView {
	id, err := CanonicalConversationID(viewer, s.SessionKey)
	if err != nil {
		id = s.SessionKey
	}
	return ClientChatView{
		ID:         id,
		SessionKey: s.SessionKey,
		Type:       s.Kind,
		Name:       s.Title,
		Members:    nonNilStrings(s.Members),
		PlaceID:    s.PlaceID,
		Joinable:   s.Joinable,
	}
}

// ObservedChat maps an ObservedConversation into the read-only observer API shape (no sessionKey).
func ObservedChat(oc ObservedConversation) ObservedChatView {
	v := ObservedChatView{
		ID:       oc.Chat.ID,
		Type:     oc.Chat.Kind,
		Name:     oc.Chat.Title,
		Members:  nonNilStrings(oc.Members),
		PlaceID:  oc.Chat.PlaceID,
		Joinable: oc.Chat.Joinable,
		Ended:    oc.Ended,
	}
	if oc.Latest != nil {
		lm := &ObservedLastMessage{
			Text:       oc.Latest.Params.Text,
			Timestamp:  oc.Latest.Timestamp,
			Sequence:   oc.Latest.Sequence,
			SenderID:   oc.Latest.Sender,
			SenderName: oc.Latest.SenderName,
		}
		if oc.Latest.Params.Type != "" && oc.Latest.Params.Type != "speech" {
			lm.Type = oc.Latest.Params.Type
		}
		v.LastMessage = lm
	}
	return v
}

func splitCSV(v string) []string {
	if v == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// ViewerContext identifies the caller on messaging HTTP endpoints.
type ViewerContext struct {
	Role     string // "owner" | "collaborator" | "visitor"
	PersonID string
	ActorID  string
	Name     string
}

// PictureDescriber produces a text description for a picture sent via `/kazusa/sent-picture/send`.
type PictureDescriber interface {
	Describe(picture, caption string) (string, error)
}

// HTTPOptions supplies optional integrations for RegisterHTTPRoutes.
type HTTPOptions struct {
	Pictures      PictureDescriber
	ConsoleMember func() string
	SkipSSE       bool
	Operator      func(ViewerContext) map[string]string
	Player        func(ViewerContext) any
}

// WithGone fills Gone[memberId] = LastName(memberId) for any non-outsider member missing from roster.
func (m *Service) WithGone(members []string, active map[string]bool) map[string]string {
	if active == nil {
		return nil
	}
	var gone map[string]string
	for _, id := range members {
		if isOutsider(id) || active[id] {
			continue
		}
		if gone == nil {
			gone = make(map[string]string)
		}
		name, ok := m.LastName(id)
		if !ok || name == "" {
			name = id
		}
		gone[id] = name
	}
	return gone
}

// RegisterHTTPRoutes registers the full kazusa-ref `messaging/http.ts` routes on a ServeMux.
func (m *Service) RegisterHTTPRoutes(mux *http.ServeMux, viewerOf func(*http.Request) ViewerContext, roster func(ViewerContext) map[string]bool, opts ...HTTPOptions) {
	var opt HTTPOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	refuseConsole := func(v ViewerContext, members []string, sessionKey string) error {
		if v.Role == "owner" || opt.ConsoleMember == nil {
			return nil
		}
		cm := opt.ConsoleMember()
		if cm == "" {
			return nil
		}
		for _, id := range members {
			if id == cm || isUser(id) {
				return fmt.Errorf("Only the world's owner talks with the system agent.")
			}
		}
		if sessionKey != "" {
			if p, err := ParseChatSession(sessionKey); err == nil {
				if p.PeerOrGroupID == cm || isUser(p.PeerOrGroupID) {
					return fmt.Errorf("Only the world's owner talks with the system agent.")
				}
			}
		}
		return nil
	}
	mux.HandleFunc("GET /kazusa/chats", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		if v.ActorID == "" && v.Role == "visitor" {
			writeJSON(w, 200, map[string]any{"chats": []ClientChatView{}})
			return
		}
		q := r.URL.Query().Get("query")
		actor := v.ActorID
		if actor == "" {
			actor = v.PersonID
		}
		summaries := m.ListChats(actor, q)
		chats := make([]ClientChatView, 0, len(summaries))
		for _, s := range summaries {
			if v.Role != "owner" && slices.ContainsFunc(s.Members, isUser) {
				continue
			}
			cc := ClientChat(s, actor)
			if roster != nil {
				cc.Gone = m.WithGone(cc.Members, roster(v))
			}
			hist := m.GetChatHistory(cc.ID, actor, nil, 1)
			if len(hist.Messages) > 0 {
				lm := hist.Messages[0]
				cc.LastMessage = &ObservedLastMessage{
					Text:       lm.Text,
					Timestamp:  lm.Timestamp,
					Sequence:   lm.Sequence,
					SenderID:   lm.SenderID,
					SenderName: lm.SenderName,
					Type:       lm.Type,
				}
			}
			chats = append(chats, cc)
		}
		op := map[string]string{"id": v.PersonID, "name": v.Name}
		if opt.Operator != nil {
			if o := opt.Operator(v); o != nil {
				op = o
			}
		}
		if op["id"] == "" {
			op["id"] = "owner"
		}
		if op["name"] == "" {
			op["name"] = "Owner"
		}
		var pl any
		if opt.Player != nil {
			pl = opt.Player(v)
		}
		writeJSON(w, 200, map[string]any{"operator": op, "player": pl, "chats": chats})
	})

	mux.HandleFunc("GET /kazusa/messages", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		chatID := r.URL.Query().Get("chatId")
		if chatID == "" {
			writeJSON(w, 400, map[string]any{"error": "chatId required"})
			return
		}
		var before *int64
		if b := r.URL.Query().Get("before"); b != "" {
			if n, err := strconv.ParseInt(b, 10, 64); err == nil && n > 0 {
				before = &n
			}
		}
		limit := 30
		if l := r.URL.Query().Get("limit"); l != "" {
			if n, err := strconv.Atoi(l); err == nil {
				limit = n
			}
		}
		if v.Role == "visitor" || (v.Role != "owner" && slices.ContainsFunc(m.MembersOf(chatID), isUser)) {
			if v.Role != "owner" && slices.ContainsFunc(m.MembersOf(chatID), isUser) {
				writeJSON(w, 404, map[string]any{"error": "No chat called " + chatID + "."})
				return
			}
			writeJSON(w, 200, m.ObserveChatHistory(chatID, before, limit))
			return
		}
		actor := v.ActorID
		if actor == "" {
			actor = v.PersonID
		}
		writeJSON(w, 200, m.GetChatHistory(chatID, actor, before, limit))
	})

	mux.HandleFunc("GET /kazusa/observe/chats", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		qs := r.URL.Query()
		q := ObservedChatsQuery{
			IDs:    splitCSV(qs.Get("ids")),
			Type:   qs.Get("type"),
			Kind:   qs.Get("kind"),
			Member: qs.Get("member"),
			AnyOf:  splitCSV(qs.Get("anyOf")),
			Query:  qs.Get("query"),
			Named:  splitCSV(qs.Get("named")),
			Before: qs.Get("before"),
		}
		if l := qs.Get("limit"); l != "" {
			if n, err := strconv.Atoi(l); err == nil && n >= 1 && n <= 200 {
				q.Limit = n
			}
		}
		var viewers []string
		if v.Role != "visitor" && v.ActorID != "" {
			viewers = []string{v.ActorID}
		}
		sel := ObserveSelection{Kind: q.Type}
		if sel.Kind == "" {
			sel.Kind = "text"
		}
		if len(q.IDs) > 0 {
			sel = ObserveSelection{IDs: q.IDs}
		}
		var filtered []ObservedConversation
		for _, item := range m.ObserveChats(viewers, sel) {
			if v.Role != "owner" && slices.ContainsFunc(item.Members, isUser) {
				continue
			}
			if MatchesObserved(item, q) {
				filtered = append(filtered, item)
			}
		}
		if len(q.IDs) > 0 || q.Type == "huddle" {
			views := make([]ObservedChatView, len(filtered))
			for i, it := range filtered {
				ov := ObservedChat(it)
				if roster != nil {
					ov.Gone = m.WithGone(ov.Members, roster(v))
				}
				views[i] = ov
			}
			writeJSON(w, 200, ObservedChatsResponse{Chats: views})
			return
		}
		page := ObservedPage(filtered, q.Before, q.Limit)
		if roster != nil {
			rm := roster(v)
			for i := range page.Chats {
				page.Chats[i].Gone = m.WithGone(page.Chats[i].Members, rm)
			}
		}
		writeJSON(w, 200, page)
	})

	mux.HandleFunc("GET /kazusa/observe/messages", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		chatID := r.URL.Query().Get("chatId")
		if chatID == "" {
			writeJSON(w, 400, map[string]any{"error": "chatId required"})
			return
		}
		if v.Role != "owner" && slices.ContainsFunc(m.MembersOf(chatID), isUser) {
			writeJSON(w, 404, map[string]any{"error": "No chat called " + chatID + "."})
			return
		}
		var before *int64
		if b := r.URL.Query().Get("before"); b != "" {
			if n, err := strconv.ParseInt(b, 10, 64); err == nil && n > 0 {
				before = &n
			}
		}
		limit := 30
		if l := r.URL.Query().Get("limit"); l != "" {
			if n, err := strconv.Atoi(l); err == nil {
				limit = n
			}
		}
		writeJSON(w, 200, m.ObserveChatHistory(chatID, before, limit))
	})

	mux.HandleFunc("POST /kazusa/send", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		if v.ActorID == "" {
			writeJSON(w, 403, map[string]any{"error": "watching only"})
			return
		}
		var req SendRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		if err := refuseConsole(v, req.Members, req.SessionKey); err != nil {
			writeJSON(w, 403, map[string]any{"error": err.Error()})
			return
		}
		var rmap map[string]bool
		if roster != nil {
			rmap = roster(v)
		}
		name := v.Name
		if name == "" {
			name = v.ActorID
		}
		res, err := m.Send(v.ActorID, name, req, rmap, v.ActorID != v.PersonID)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, 200, res)
	})

	if opt.Pictures != nil {
		mux.HandleFunc("POST /kazusa/sent-picture/send", func(w http.ResponseWriter, r *http.Request) {
			v := viewerOf(r)
			if v.ActorID == "" {
				writeJSON(w, 403, map[string]any{"error": "watching only"})
				return
			}
			var body struct {
				Picture    string   `json:"picture"`
				Caption    string   `json:"caption"`
				RequestID  string   `json:"requestId"`
				SessionKey string   `json:"sessionKey"`
				Members    []string `json:"members"`
				Title      string   `json:"title"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				writeJSON(w, 400, map[string]any{"error": err.Error()})
				return
			}
			if body.Picture == "" || strings.Contains(body.Picture, "/") || strings.Contains(body.Picture, "..") {
				writeJSON(w, 400, map[string]any{"error": "No such picture."})
				return
			}
			if err := refuseConsole(v, body.Members, body.SessionKey); err != nil {
				writeJSON(w, 403, map[string]any{"error": err.Error()})
				return
			}
			var text string
			if earlier, ok := m.AcceptedSend(v.ActorID, body.RequestID); ok && earlier.Type == "picture" && earlier.Picture == body.Picture {
				text = earlier.Text
			} else {
				var err error
				text, err = opt.Pictures.Describe(body.Picture, body.Caption)
				if err != nil {
					writeJSON(w, 500, map[string]any{"error": err.Error()})
					return
				}
			}
			var rmap map[string]bool
			if roster != nil {
				rmap = roster(v)
			}
			name := v.Name
			if name == "" {
				name = v.ActorID
			}
			byPlayer := v.ActorID != v.PersonID
			res, err := m.Send(v.ActorID, name, SendRequest{
				SessionKey: body.SessionKey,
				Members:    body.Members,
				Title:      body.Title,
				RequestID:  body.RequestID,
				Type:       "picture",
				Picture:    body.Picture,
				Text:       text,
			}, rmap, byPlayer)
			if err != nil {
				writeJSON(w, 400, map[string]any{"error": err.Error()})
				return
			}
			resp := map[string]any{
				"chatId":     res.ChatID,
				"sessionKey": res.SessionKey,
				"message":    res.Message,
				"status":     res.Status,
			}
			if words := strings.TrimSpace(body.Caption); words != "" {
				if capRes, err := m.Send(v.ActorID, name, SendRequest{
					SessionKey: res.SessionKey,
					RequestID:  body.RequestID + ":caption",
					Text:       words,
				}, rmap, byPlayer); err == nil {
					resp["caption"] = capRes.Message
				}
			}
			writeJSON(w, 200, resp)
		})
	}

	mux.HandleFunc("POST /kazusa/chats/manage", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		if v.ActorID == "" {
			writeJSON(w, 403, map[string]any{"error": "watching only"})
			return
		}
		var params ManageChatParams
		if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		var rmap map[string]bool
		if roster != nil {
			rmap = roster(v)
		}
		sum, err := m.ManageChat(v.ActorID, params, rmap)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"chat": ClientChat(sum, v.ActorID)})
	})

	mux.HandleFunc("POST /kazusa/chats/open", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Title string `json:"title"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		id, err := m.CreateOpenGroup(body.Title)
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"chatId": id})
	})

	mux.HandleFunc("POST /kazusa/chats/settings", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID   string `json:"chatId"`
			Joinable bool   `json:"joinable"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		if err := m.SetJoinable(body.ChatID, body.Joinable); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /kazusa/friends", func(w http.ResponseWriter, r *http.Request) {
		character := r.URL.Query().Get("character")
		if character == "" {
			writeJSON(w, 400, map[string]any{"error": "character required"})
			return
		}
		var others []string
		if roster != nil {
			for id := range roster(viewerOf(r)) {
				others = append(others, id)
			}
		}
		if m.deps.Friends == nil {
			writeJSON(w, 200, FriendList{Friends: others})
			return
		}
		writeJSON(w, 200, m.deps.Friends.ListOf(character, others))
	})

	mux.HandleFunc("POST /kazusa/friends/manage", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		if v.ActorID == "" {
			writeJSON(w, 403, map[string]any{"error": "watching only"})
			return
		}
		var body struct {
			Action string `json:"action"` // "add" | "remove"
			Who    string `json:"who"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		if m.deps.Friends == nil {
			writeJSON(w, 400, map[string]any{"error": "This world has no friend lists."})
			return
		}
		var change FriendChange
		var err error
		if body.Action == "add" {
			change, err = m.deps.Friends.Add(v.ActorID, body.Who)
		} else {
			change, err = m.deps.Friends.Remove(v.ActorID, body.Who)
		}
		if err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"change": change})
	})

	mux.HandleFunc("GET /kazusa/agents", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		type agentItem struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		agents := make([]agentItem, 0)
		if roster != nil {
			for id := range roster(v) {
				agents = append(agents, agentItem{ID: id, Name: m.nameOf(id)})
			}
		}
		writeJSON(w, 200, map[string]any{"agents": agents})
	})

	mux.HandleFunc("POST /kazusa/typing", func(w http.ResponseWriter, r *http.Request) {
		v := viewerOf(r)
		if v.ActorID == "" {
			writeJSON(w, 403, map[string]any{"error": "watching only"})
			return
		}
		var body struct {
			SessionKey string `json:"sessionKey"`
			IsTyping   bool   `json:"isTyping"`
			Mode       string `json:"mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		if err := m.SetTyping(v.ActorID, v.Name, body.SessionKey, body.IsTyping, body.Mode); err != nil {
			writeJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"success": true})
	})

	if !opt.SkipSSE {
		mux.HandleFunc("GET /kazusa/events", func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, 500, map[string]any{"error": "streaming unsupported"})
			return
		}
		v := viewerOf(r)
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")

		ch := make(chan MessagingEvent, 64)
		unsub := m.OnEvent(func(ev MessagingEvent) {
			select {
			case ch <- ev:
			default:
			}
		})
		defer unsub()

		initPayload, _ := json.Marshal(map[string]any{"type": "connected", "typing": m.GetTyping(v.ActorID)})
		_, _ = fmt.Fprintf(w, "event: connected\ndata: %s\n\n", initPayload)
		flusher.Flush()

		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-ch:
				aud := ev.Audience
				if ev.Type == "message" && ev.Delivery != nil {
					aud = ev.Delivery.Audience
				}
				own := v.ActorID != "" && slices.Contains(aud, v.ActorID) && (v.Role == "owner" || !slices.ContainsFunc(aud, isUser))
				if !own && slices.ContainsFunc(aud, isUser) {
					continue
				}
				var payload any
				evType := ev.Type
				if ev.Type == "message" && ev.Delivery != nil {
					msg := map[string]any{"type": "message", "chatId": ev.Delivery.ChatID, "message": ClientMessage(*ev.Delivery, nil)}
					if own {
						payload = msg
					} else {
						evType = "observed"
						payload = map[string]any{"type": "observed", "event": msg}
					}
				} else if ev.Type == "read" && ev.Read != nil {
					if !own {
						continue
					}
					payload = ev.Read
				} else if ev.Type == "typing" && ev.Typing != nil {
					if own {
						payload = ev.Typing
					} else {
						evType = "observed"
						payload = map[string]any{"type": "observed", "event": ev.Typing}
					}
				} else if ev.Type == "chats" {
					msg := map[string]any{"type": "chats", "chatId": ev.ChatID}
					if own {
						payload = msg
					} else {
						evType = "observed"
						payload = map[string]any{"type": "observed", "event": msg}
					}
				}
				if payload == nil {
					continue
				}
				b, _ := json.Marshal(payload)
				_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, b)
				flusher.Flush()
			}
		}
		})
	}
}
