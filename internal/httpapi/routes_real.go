package httpapi

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
	"github.com/f1yingbanana/kazusa-go/internal/timeline"
)

func splitCSVParam(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func (s *Server) allRosterMap() map[string]bool {
	meta := s.loadWorldMeta()
	roster := map[string]bool{"owner": true, meta.UserID: true}
	if chars, err := s.store.ListCharacters(); err == nil {
		for _, c := range chars {
			roster[c.ID] = true
		}
	}
	return roster
}

// castRosterMap returns the playable cast (excluding the system console agent),
// matching `castOf(getConfig())` in kazusa-ref `messaging/http.ts:595,615`.
func (s *Server) castRosterMap() map[string]bool {
	consoleAgent := s.consoleIDs().Agent
	roster := map[string]bool{}
	if chars, err := s.store.ListCharacters(); err == nil {
		for _, c := range chars {
			if consoleAgent != "" && c.ID == consoleAgent {
				continue
			}
			roster[c.ID] = true
		}
	}
	return roster
}

// canonicalSendSessionKey builds a messaging.Service-valid sessionKey for sender -> chatID.
func (s *Server) canonicalSendSessionKey(sender, chatID string) string {
	meta := s.loadWorldMeta()
	isHuman := sender == "owner" || sender == meta.UserID || strings.HasPrefix(sender, "user:")
	if s.msgSvc != nil && s.msgSvc.HasChat(chatID) {
		kind, _ := s.msgSvc.KindOf(chatID)
		if kind == "direct" {
			for _, mem := range s.msgSvc.MembersOf(chatID) {
				if mem != sender {
					if isHuman {
						return "chat:direct:" + mem
					}
					return "agent:" + sender + ":chat:direct:" + mem
				}
			}
		}
		if isHuman {
			return "chat:" + chatID
		}
		return "agent:" + sender + ":chat:" + chatID
	}
	if strings.HasPrefix(chatID, "direct:") {
		target := strings.TrimPrefix(chatID, "direct:")
		if isHuman {
			return "chat:direct:" + target
		}
		// Character replying to user/owner or another character.
		peer := target
		if peer == sender {
			peer = meta.UserID
		}
		return "agent:" + sender + ":chat:direct:" + peer
	}
	if strings.HasPrefix(chatID, "group:") || strings.HasPrefix(chatID, "huddle:") {
		if isHuman {
			return "chat:" + chatID
		}
		return "agent:" + sender + ":chat:" + chatID
	}
	return "chat:direct:" + chatID
}

// syncLegacyChatsToV4 idempotently mirrors chats & messages from store.Store into
// the schema v4 messaging.Service (data/messaging_v4.sqlite) on startup.
func (s *Server) syncLegacyChatsToV4() {
	if s.msgSvc == nil {
		return
	}
	var synced bool
	if s.store.GetWorldJSON("messaging_v4_synced_v2", &synced) && synced {
		return
	}
	meta := s.loadWorldMeta()
	chatsMu.Lock()
	chats := s.loadChats()
	chatsMu.Unlock()
	roster := map[string]bool{meta.UserID: true, "owner": true}
	chars, _ := s.store.ListCharacters()
	for _, c := range chars {
		roster[c.ID] = true
	}
	migrated := 0
	for _, ch := range chats {
		if ch.Type == "group" {
			_, _ = s.msgSvc.CreateOpenGroup(ch.Name)
		}
		rows, _ := s.store.RecentMessages(ch.ID, 100)
		// Reverse to chronological order before replaying.
		for i, j := 0, len(rows)-1; i < j; i, j = i+1, j-1 {
			rows[i], rows[j] = rows[j], rows[i]
		}
		for _, m := range rows {
			sender := m.ActorID
			if sender == "owner" && strings.HasPrefix(meta.UserID, "user:") {
				sender = meta.UserID
			}
			sk := s.canonicalSendSessionKey(sender, ch.ID)
			if _, err := s.msgSvc.Send(sender, s.actorName(sender), messaging.SendRequest{
				RequestID:  fmt.Sprintf("legacy-%d", m.ID),
				SessionKey: sk,
				Text:       m.Content,
			}, roster, false); err != nil {
				log.Printf("[messaging-v4] sync skip chat=%s sender=%s sk=%s: %v", ch.ID, sender, sk, err)
			} else {
				migrated++
			}
		}
	}
	log.Printf("[messaging-v4] migrated %d legacy messages into messaging_v4.sqlite", migrated)
	_ = s.store.SetWorldJSON("messaging_v4_synced_v2", true)
}

type persistedChat struct {
	ID         string   `json:"id"`
	SessionKey string   `json:"sessionKey"`
	Type       string   `json:"type"` // "direct" | "group" | "huddle"
	Name       string   `json:"name"`
	Members    []string `json:"members"`
	PlaceID    string   `json:"placeId,omitempty"`
}

var chatsMu sync.Mutex

func (s *Server) loadChats() []persistedChat {
	var chats []persistedChat
	_ = s.store.GetWorldJSON("kazusa_chats", &chats)
	if len(chats) == 0 {
		// Seed direct chats for existing characters so the UI shows real conversations.
		chars, _ := s.store.ListCharacters()
		for _, c := range chars {
			chats = append(chats, persistedChat{
				ID:         "direct:" + c.ID,
				SessionKey: "agent:" + c.ID + ":chat:direct:owner",
				Type:       "direct",
				Name:       c.Name,
				Members:    []string{"owner", c.ID},
			})
		}
	}
	return chats
}

func (s *Server) saveChats(chats []persistedChat) error {
	return s.store.SetWorldJSON("kazusa_chats", chats)
}

func (s *Server) actorName(id string) string {
	if id == "owner" || id == "" {
		return "Owner"
	}
	if name, ok := s.store.GetCharacterName(id); ok {
		return name
	}
	return id
}

func (s *Server) loadLLMConfig(prov string) (baseURL, apiKey, model string) {
	if prov == "" {
		prov = s.cfg.DefaultProv
	}
	spec, hasSpec := providers.BuiltinCatalog[prov]
	apiKey, baseURL, model, ok := s.store.GetProviderKey(prov)
	if !ok && prov == s.cfg.DefaultProv {
		apiKey = s.cfg.DefaultKey
	}
	if baseURL == "" {
		if prov == s.cfg.DefaultProv && s.cfg.DefaultBaseURL != "" {
			baseURL = s.cfg.DefaultBaseURL
		} else if hasSpec {
			baseURL = spec.BaseURL
		}
	}
	if model == "" {
		if prov == s.cfg.DefaultProv && s.cfg.DefaultModel != "" {
			model = s.cfg.DefaultModel
		} else if hasSpec {
			model = spec.DefaultModel
		}
	}
	return baseURL, apiKey, model
}

func (s *Server) buildWorldModelFromWiki() *memory.WorldModel {
	wm := &memory.WorldModel{
		Pages: map[string]markdown.Page{},
	}
	if s.wikiDir == "" {
		return wm
	}
	_ = filepath.WalkDir(s.wikiDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		rel, _ := filepath.Rel(s.wikiDir, path)
		p := markdown.ParsePage(string(raw), filepath.ToSlash(rel))
		if p.ID == "" {
			p.ID = strings.TrimSuffix(d.Name(), ".md")
		}
		wm.Pages[p.ID] = p
		return nil
	})
	return wm
}

// registerRealRoutes replaces stub handlers with live SQLite + engine-backed implementations
// matching @kazusa/client Zod schemas.
func (s *Server) registerRealRoutes(mux *http.ServeMux) {
	operator := map[string]string{"id": s.loadWorldMeta().UserID, "name": s.loadWorldMeta().UserName}

	// ---- real chats & observed chats (backed by messaging_v4.sqlite, matching messaging/http.ts) ----
	mux.HandleFunc("GET /kazusa/chats", func(w http.ResponseWriter, r *http.Request) {
		meta := s.loadWorldMeta()
		viewerID, isOwner := s.viewerPersonID(r)
		var player any
		pc := s.playingActorFor(viewerID)
		if pc != nil {
			player = pc
		}
		// Visitors only watch (`watchesOnly` in `messaging/http.ts`): return empty personal chats immediately.
		if v, ok := AuthViewerFromContext(r.Context()); ok && v.Role == "visitor" {
			httphelper.SendJSON(w, http.StatusOK, map[string]any{
				"operator": operator,
				"player":   nil,
				"chats":    []any{},
			})
			return
		}
		out := make([]any, 0, 8)
		if s.msgSvc != nil {
			q := r.URL.Query().Get("query")
			var viewers []string
			if isOwner {
				viewers = append(viewers, operator["id"])
			}
			if pc != nil && pc.ID != "" && pc.ID != operator["id"] {
				viewers = append(viewers, pc.ID)
			}
			isConsole := func(members []string) bool {
				if len(members) != 2 {
					return false
				}
				consoleMem := s.consoleIDs().Member
				if consoleMem == "" {
					consoleMem = meta.SystemAgent
				}
				hasOp, hasSys := false, false
				for _, m := range members {
					if m == operator["id"] {
						hasOp = true
					}
					if m == consoleMem || m == meta.SystemAgent {
						hasSys = true
					}
				}
				return hasOp && hasSys
			}
			seen := make(map[string]bool)
			roster := s.castRosterMap()
			for _, viewer := range viewers {
				sums := s.msgSvc.ListChats(viewer, q)
				for _, sum := range sums {
					// Match messaging/http.ts:386-387: operator's own list is strictly their console chat,
					// and non-owners never see chats containing user: outsiders.
					if viewer == operator["id"] && !isConsole(sum.Members) {
						continue
					}
					if !isOwner && audienceHasUser(sum.Members) {
						continue
					}
					cc := messaging.ClientChat(sum, viewer)
					if seen[cc.ID] {
						continue
					}
					cc.Gone = s.msgSvc.WithGone(cc.Members, roster)
					if cc.Name == "" && cc.Type == "direct" {
						for _, mem := range cc.Members {
							if mem != viewer {
								if gname, ok := cc.Gone[mem]; ok && gname != "" {
									cc.Name = gname
								} else {
									cc.Name = s.actorName(mem)
								}
								break
							}
						}
					}
					hist := s.msgSvc.GetChatHistory(cc.ID, viewer, nil, 1)
					if len(hist.Messages) > 0 {
						lm := hist.Messages[0]
						cc.LastMessage = &messaging.ObservedLastMessage{
							Text: lm.Text, Timestamp: lm.Timestamp, Sequence: lm.Sequence,
							SenderID: lm.SenderID, SenderName: lm.SenderName, Type: lm.Type,
						}
					}
					seen[cc.ID] = true
					out = append(out, cc)
				}
			}
		}
		// Collaborator sees their own person as operator (`messaging/http.ts:357-419`).
		opResp := operator
		if !isOwner {
			if v, ok := AuthViewerFromContext(r.Context()); ok && v.Person != nil {
				opResp = map[string]string{"id": v.Person.ID, "name": v.Person.Name}
			}
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"operator": opResp,
			"player":   player,
			"chats":    out,
		})
	})
	mux.HandleFunc("GET /kazusa/observe/chats", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ids := splitCSVParam(q.Get("ids"))
		kindType := strings.TrimSpace(q.Get("type")) // "text" | "huddle"
		filter := messaging.ObservedChatsQuery{
			IDs:    ids,
			Type:   kindType,
			Kind:   strings.TrimSpace(q.Get("kind")),
			Member: strings.TrimSpace(q.Get("member")),
			AnyOf:  splitCSVParam(q.Get("anyOf")),
			Query:  strings.TrimSpace(q.Get("query")),
			Named:  splitCSVParam(q.Get("named")),
			Before: strings.TrimSpace(q.Get("before")),
		}
		if s.msgSvc != nil {
			viewerID, isOwner := s.viewerPersonID(r)
			var excludeViewers []string
			if pc := s.playingActorFor(viewerID); pc != nil && pc.ID != "" {
				excludeViewers = append(excludeViewers, pc.ID)
			}
			if isOwner {
				excludeViewers = append(excludeViewers, operator["id"])
			}
			obs := s.msgSvc.ObserveChats(excludeViewers, messaging.ObserveSelection{
				IDs:  ids,
				Kind: kindType,
			})
			filtered := make([]messaging.ObservedConversation, 0, len(obs))
			isConsoleMembers := func(members []string) bool {
				meta := s.loadWorldMeta()
				if meta.SystemAgent == "" || len(members) != 2 {
					return false
				}
				hasSys, hasUsr := false, false
				for _, m := range members {
					if m == meta.SystemAgent {
						hasSys = true
					}
					if isUserID(m) {
						hasUsr = true
					}
				}
				return hasSys && hasUsr
			}
			for _, oc := range obs {
				if isOwner {
					if isConsoleMembers(oc.Members) {
						continue
					}
				} else if audienceHasUser(oc.Members) {
					continue
				}
				if messaging.MatchesObserved(oc, filter) {
					filtered = append(filtered, oc)
				}
			}
			// Match messaging/http.ts:467-470: ids or huddle returns all unpaginated; otherwise respect limit.
			roster := s.castRosterMap()
			if len(ids) > 0 || kindType == "huddle" {
				views := make([]messaging.ObservedChatView, 0, len(filtered))
				for _, oc := range filtered {
					ov := messaging.ObservedChat(oc)
					ov.Gone = s.msgSvc.WithGone(ov.Members, roster)
					views = append(views, ov)
				}
				httphelper.SendJSON(w, http.StatusOK, map[string]any{
					"chats": views,
				})
				return
			}
			limit := 50
			if rawLim := strings.TrimSpace(q.Get("limit")); rawLim != "" {
				if n, err := strconv.Atoi(rawLim); err == nil && n > 0 && n <= 200 {
					limit = n
				}
			}
			page := messaging.ObservedPage(filtered, filter.Before, limit)
			if page.Chats == nil {
				page.Chats = []messaging.ObservedChatView{}
			}
			for i := range page.Chats {
				page.Chats[i].Gone = s.msgSvc.WithGone(page.Chats[i].Members, roster)
			}
			httphelper.SendJSON(w, http.StatusOK, page)
			return
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"chats":   []any{},
			"hasMore": false,
		})
	})

	// ---- real messages & observed messages (schema v4 cursor pagination via messaging.Service) ----
	makeMsgsHandler := func(observe bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			chatID := r.URL.Query().Get("chatId")
			if chatID == "" {
				chatID = r.URL.Query().Get("chat")
			}
			if chatID == "" {
				chatID = r.URL.Query().Get("channel")
			}
			if chatID == "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "chatId is required"})
				return
			}
			limit := 50
			if raw := r.URL.Query().Get("limit"); raw != "" {
				if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 100 {
					limit = n
				}
			}
			var before *int64
			if raw := r.URL.Query().Get("before"); raw != "" {
				if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
					before = &n
				}
			}
			if s.msgSvc != nil {
				var page messaging.MessagesResponse
				if chatID != "" {
					viewerID, isOwner := s.viewerPersonID(r)
					if !isOwner && s.msgSvc.HasChat(chatID) && audienceHasUser(s.msgSvc.MembersOf(chatID)) {
						httphelper.SendJSON(w, http.StatusNotFound, map[string]any{"error": "No chat called " + chatID + "."})
						return
					}
					if observe {
						page = s.msgSvc.ObserveChatHistory(chatID, before, limit)
					} else {
						if viewerID == "" {
							// Visitors fall through to ObserveChatHistory on non-user chats (`messaging/http.ts:420-441`).
							page = s.msgSvc.ObserveChatHistory(chatID, before, limit)
						} else {
							actor := viewerID
							if pc := s.playingActorFor(viewerID); pc != nil {
								inAsOp := false
								if isOwner {
									for _, m := range s.msgSvc.MembersOf(chatID) {
										if m == operator["id"] {
											inAsOp = true
											break
										}
									}
								}
								if !inAsOp {
									actor = pc.ID
								}
							}
							page = s.msgSvc.GetChatHistory(chatID, actor, before, limit)
						}
					}
				}
				if page.Messages == nil {
					page.Messages = []messaging.ClientMessageView{}
				}
				httphelper.SendJSON(w, http.StatusOK, page)
				return
			}
			rows, _ := s.store.RecentMessages(chatID, limit)
			msgs := make([]map[string]any, 0, len(rows))
			for _, m := range rows {
				msgs = append(msgs, map[string]any{
					"id":         fmt.Sprintf("msg-%d", m.ID),
					"requestId":  fmt.Sprintf("req-%d", m.ID),
					"sequence":   m.ID,
					"senderId":   m.ActorID,
					"senderName": s.actorName(m.ActorID),
					"text":       m.Content,
					"timestamp":  int64(m.SimTime * 1000),
				})
			}
			httphelper.SendJSON(w, http.StatusOK, map[string]any{
				"messages": msgs,
				"hasMore":  false,
			})
		}
	}
	mux.HandleFunc("GET /kazusa/messages", makeMsgsHandler(false))
	mux.HandleFunc("GET /kazusa/observe/messages", makeMsgsHandler(true))

	// ---- real POST /kazusa/send (matches @kazusa/client SendPayloadSchema: sessionKey / members / aloud) ----
	mux.HandleFunc("POST /kazusa/send", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID     string   `json:"chatId"`
			SessionKey string   `json:"sessionKey"`
			RequestID  string   `json:"requestId"`
			Text       string   `json:"text"`
			Sticker    string   `json:"sticker"`
			Type       string   `json:"type"`
			Aloud      bool     `json:"aloud"`
			Members    []string `json:"members"`
			Title      *string  `json:"title"`
			SenderID   string   `json:"senderId"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 64_000); err != nil || (strings.TrimSpace(body.Text) == "" && strings.TrimSpace(body.Sticker) == "") {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "text or sticker is required"})
			return
		}
		if strings.TrimSpace(body.Sticker) != "" && body.Type == "" {
			body.Type = "sticker"
		}
		meta := s.loadWorldMeta()
		if body.RequestID == "" {
			body.RequestID = fmt.Sprintf("req-%d", time.Now().UnixNano())
		}
		// Resolve who is sending: console chats always send as operator (user:sensei);
		// other chats send as the played character when playing one, else operator.
		viewerID, isOwner := s.viewerPersonID(r)
		targetsConsole := false
		cMem := s.consoleIDs().Member
		if meta.SystemAgent != "" {
			for _, m := range body.Members {
				if m == meta.SystemAgent || (cMem != "" && m == cMem) {
					targetsConsole = true
					break
				}
			}
			if strings.Contains(body.SessionKey, meta.SystemAgent) || strings.Contains(body.ChatID, meta.SystemAgent) || (cMem != "" && (strings.Contains(body.SessionKey, cMem) || strings.Contains(body.ChatID, cMem))) {
				targetsConsole = true
			}
			if !targetsConsole && s.msgSvc != nil && body.ChatID != "" && s.msgSvc.HasChat(body.ChatID) {
				for _, m := range s.msgSvc.MembersOf(body.ChatID) {
					if m == meta.SystemAgent || (cMem != "" && m == cMem) || isUserID(m) {
						targetsConsole = true
						break
					}
				}
			}
		}
		if !isOwner && targetsConsole {
			httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Only the owner can talk with the console operator."})
			return
		}
		// Match messaging/http.ts:254,278,491-503: never trust client-supplied senderId;
		// owner must be playing a character to send into non-console chats (409 WatchingError otherwise).
		sender := ""
		if targetsConsole && isOwner {
			sender = meta.UserID
		} else if pc := s.playingActorFor(viewerID); pc != nil {
			sender = pc.ID
		} else {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "Pick a character to play before doing that."})
			return
		}
		body.SenderID = sender

		chatID := body.ChatID
		sessionKey := strings.TrimSpace(body.SessionKey)
		if sessionKey == "" && len(body.Members) == 0 && !body.Aloud {
			if chatID != "" {
				sessionKey = s.canonicalSendSessionKey(sender, chatID)
			} else {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Must provide sessionKey, members, or aloud."})
				return
			}
		}
		titleStr := ""
		if body.Title != nil {
			titleStr = *body.Title
		}
		_, _, simSec := s.world.State()
		simMS := int64(simSec * 1000)
		broadcastChatID := chatID
		sendStatus := "delivered"
		var msgObj map[string]any
		var seq int64
		sendText := body.Text
		msgType := body.Type
		if msgType == "" {
			msgType = "speech"
		}
		if s.msgSvc != nil {
			cleanMembers := make([]string, 0, len(body.Members))
			for _, m := range body.Members {
				m = strings.TrimSpace(m)
				if m == "" || m == sender || m == "owner" {
					continue
				}
				cleanMembers = append(cleanMembers, m)
			}
			var sendSticker *messaging.MessageSticker
			if stName := strings.TrimSpace(body.Sticker); stName != "" {
				body.Type = "sticker"
				msgType = "sticker"
				if ws := s.safeWorkspaceDir(sender); ws != "" {
					sset := stickers.ReadStickers(ws)
					if st, ok := sset.Stickers[stName]; ok {
						sendSticker = &messaging.MessageSticker{Name: st.Name, V: st.Version, Seen: st.Look}
						if strings.TrimSpace(sendText) == "" {
							sendText = stickers.StickerText(s.actorName(sender), st)
						}
					}
				}
				if sendSticker == nil {
					sendSticker = &messaging.MessageSticker{Name: stName}
				}
				if strings.TrimSpace(sendText) == "" {
					sendText = "[sticker=" + stName + "]"
				}
			}
			sendRoster := s.allRosterMap()
			if !isOwner {
				sendRoster = s.castRosterMap()
			}
			res, err := s.msgSvc.Send(sender, s.actorName(sender), messaging.SendRequest{
				RequestID:  body.RequestID,
				SessionKey: sessionKey,
				Members:    cleanMembers,
				Title:      titleStr,
				Aloud:      body.Aloud,
				Type:       body.Type,
				Sticker:    sendSticker,
				Text:       sendText,
			}, sendRoster, true)
			if err != nil {
				log.Printf("[messaging-v4] send err sender=%s chat=%s sk=%s members=%v: %v", sender, chatID, sessionKey, body.Members, err)
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			broadcastChatID = res.ChatID
			if res.Status != "" {
				sendStatus = res.Status
			}
			if res.SessionKey != "" {
				sessionKey = res.SessionKey
			}
			seq = res.Message.Sequence
			msgObj = map[string]any{
				"id":         res.Message.ID,
				"requestId":  res.Message.RequestID,
				"sequence":   res.Message.Sequence,
				"senderId":   res.Message.SenderID,
				"senderName": res.Message.SenderName,
				"text":       res.Message.Text,
				"timestamp":  res.Message.Timestamp,
			}
			if res.Message.Type != "" {
				msgObj["type"] = res.Message.Type
			}
			if res.Message.Sticker != nil {
				msgObj["sticker"] = res.Message.Sticker
			}
			if res.Duplicate || sendStatus == "duplicate" {
				httphelper.SendJSON(w, http.StatusOK, map[string]any{
					"chatId":     broadcastChatID,
					"sessionKey": sessionKey,
					"message":    msgObj,
					"status":     sendStatus,
				})
				return
			}
			s.recordMessageFamiliarity(sender, s.msgSvc.MembersOf(broadcastChatID), simMS)
			_, _ = s.store.AppendMessage(simSec, broadcastChatID, sender, sendText)
		} else {
			var err error
			seq, err = s.store.AppendMessage(simSec, chatID, sender, body.Text)
			if err != nil {
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			msgObj = map[string]any{
				"id":         fmt.Sprintf("msg-%d", seq),
				"requestId":  body.RequestID,
				"sequence":   seq,
				"senderId":   sender,
				"senderName": s.actorName(sender),
				"text":       body.Text,
				"timestamp":  simMS,
			}
		}
		if s.msgDB != nil {
			_, _ = s.msgDB.Append(messaging.StoredMessage{
				ID:        fmt.Sprintf("msg-%d", seq),
				ChatID:    broadcastChatID,
				Sender:    sender,
				Text:      sendText,
				Type:      msgType,
				Timestamp: simMS,
			})
		}
		s.world.Broadcast("chat.created", []string{sender}, map[string]any{"chatId": broadcastChatID})
		s.world.Broadcast("message.sent", []string{sender}, map[string]any{
			"chatId": broadcastChatID, "message": msgObj,
		})

		// Match messaging/http.ts:504: firstOwnerMessage fires unconditionally for owner sends.
		if isOwner {
			s.milestonesMgr().Reach("firstOwnerMessage")
		}
		// Trigger real multi-character LLM replies (direct OR group/huddle turn-taking).
		// Always queue perception.Receive for ALL recipients (including offstage), and dispatch live turns for onstage AI/console recipients.
		var allRecipients []string
		roster := s.allRosterMap()
		if s.msgSvc != nil && s.msgSvc.HasChat(broadcastChatID) {
			for _, mem := range s.msgSvc.MembersOf(broadcastChatID) {
				if mem == "" || mem == "owner" || mem == meta.UserID || mem == sender || strings.HasPrefix(mem, "user:") {
					continue
				}
				allRecipients = append(allRecipients, mem)
			}
		} else if strings.HasPrefix(broadcastChatID, "direct:") {
			cand := strings.TrimPrefix(broadcastChatID, "direct:")
			if cand != "" && cand != "owner" && cand != meta.UserID && cand != "general" && roster[cand] {
				allRecipients = append(allRecipients, cand)
			}
		} else {
			chatsMu.Lock()
			allChats := s.loadChats()
			chatsMu.Unlock()
			var members []string
			for _, c := range allChats {
				if c.ID == chatID {
					members = append(members, c.Members...)
					break
				}
			}
			var mentioned, others []string
			for _, m := range members {
				if m == "" || m == "owner" || m == meta.UserID || m == body.SenderID {
					continue
				}
				name := s.actorName(m)
				shortName := ""
				var aliases []string
				if s.wikiDir != "" {
					if card, ok := characters.ReadCharacterCard(s.wikiDir, m); ok {
						if card.Page.Name != "" {
							name = card.Page.Name
						}
						shortName = card.Page.ShortName
						aliases = card.Page.Aliases
					}
				}
				names := contextengine.NamesOf(m, name, shortName, aliases)
				if contextengine.AddressesThem(body.Text, "group", len(members), names) {
					mentioned = append(mentioned, m)
				} else {
					others = append(others, m)
				}
			}
			allRecipients = append(allRecipients, mentioned...)
			allRecipients = append(allRecipients, others...)
		}
		if len(allRecipients) > 0 {
			isGroup := len(allRecipients) > 1 || !strings.HasPrefix(broadcastChatID, "direct:")
			// Matches messaging/http.ts:502: player-initiated when sender is a played character (`actor.id !== operator.id`).
			isPlayer := sender != meta.UserID
			var msgDelIDs []string
			if msgObj != nil {
				if mid, ok := msgObj["id"].(string); ok && mid != "" {
					msgDelIDs = []string{mid}
				}
			}
			baseURL, apiKey, model := s.loadLLMConfig("")
			go func(cid string, targets []string, reqID, senderID, senderName, userText string, bURL, key, mdl string, curSimMS int64, grp, byPl bool, delIDs []string) {
				aiFloorIdx := 0
				for idx, charID := range targets {
					planID := fmt.Sprintf("%s-%d", reqID, idx)
					sk := s.canonicalSendSessionKey(charID, cid)
					itemID := fmt.Sprintf("msg-%d", seq)
					if len(delIDs) > 0 {
						itemID = delIDs[0]
					}
					item := perception.PendingItem{
						ID:         itemID,
						SessionKey: sk,
						Sender:     senderID,
						SenderName: senderName,
						Text:       userText,
						Timestamp:  curSimMS,
						ByPlayer:   byPl,
						OneToOne:   !grp,
					}
					// Route user/owner DMs targeting a worn face to the console brain (`core.BrainFor`).
					if !grp && meta.SystemAgent != "" && (senderID == meta.UserID || senderID == "owner" || strings.HasPrefix(senderID, "user:")) {
						cIDs := s.consoleIDs()
						charID = core.BrainFor(cIDs, charID, sk)
					}
					if (byPl || senderID == meta.UserID || senderID == "owner") && s.cont != nil {
						s.cont.Reset(charID)
					}
					// Always persist into perception inbox (so offstage/paused characters receive it when back onstage/unpaused).
					if s.perception != nil {
						s.perception.Receive(charID, item)
					}
					isSys := s.isConsoleTurn(charID, cid, sk)
					if s.stage != nil && !s.stage.IsAIControlled(charID) && !isSys {
						continue
					}
					if s.llm == nil || bURL == "" || mdl == "" {
						continue
					}
					curFloorIdx := aiFloorIdx
					aiFloorIdx++
					q := queuedStimulus{
						chatID: cid, sessionKey: sk, deliveryIDs: delIDs,
						charID: charID, planID: planID,
						senderID: senderID, senderName: senderName, text: userText,
						simMS: curSimMS, isGroup: grp, byPlayer: byPl,
						baseURL: bURL, apiKey: key, model: mdl, floorIdx: curFloorIdx,
					}
					if s.turnQ != nil && (!byPl || grp || s.turnQ.isTurnActive(charID)) {
						s.turnQ.enqueue(q, s.coalesceDelayFor(charID, item))
						continue
					}
					s.processCoalescedBatch([]queuedStimulus{q})
				}
			}(broadcastChatID, allRecipients, body.RequestID, body.SenderID, s.actorName(body.SenderID), sendText, baseURL, apiKey, model, simMS, isGroup, isPlayer, msgDelIDs)
		}

		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"chatId":     broadcastChatID,
			"sessionKey": sessionKey,
			"message":    msgObj,
			"status":     sendStatus,
		})
	})

	// ---- real chat management ----
	mux.HandleFunc("POST /kazusa/chats/open", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Title string `json:"title"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 8_000); err != nil || strings.TrimSpace(body.Title) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "title is required"})
			return
		}
		chatID := fmt.Sprintf("group:%d", time.Now().UnixMilli())
		if s.msgSvc != nil {
			if gid, err := s.msgSvc.CreateOpenGroup(body.Title); err == nil && gid != "" {
				chatID = gid
			}
		}
		chatsMu.Lock()
		chats := s.loadChats()
		chats = append(chats, persistedChat{
			ID:         chatID,
			SessionKey: "agent:owner:chat:" + chatID,
			Type:       "group",
			Name:       strings.TrimSpace(body.Title),
			Members:    []string{"owner"},
		})
		_ = s.saveChats(chats)
		chatsMu.Unlock()
		s.world.Broadcast("chat.created", []string{"owner"}, map[string]any{"chatId": chatID, "name": body.Title})
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"chatId": chatID})
	})
	mux.HandleFunc("POST /kazusa/chats/manage", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID     string   `json:"chatId"`
			SessionKey string   `json:"sessionKey"`
			Action     string   `json:"action"` // rename | add_members | remove_members | leave | join (plus add | remove)
			Title      string   `json:"title"`
			Member     string   `json:"member"`
			Members    []string `json:"members"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
			return
		}
		if strings.TrimSpace(body.SessionKey) == "" && strings.TrimSpace(body.ChatID) == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "sessionKey or chatId required"})
			return
		}
		act := strings.TrimSpace(body.Action)
		members := append([]string(nil), body.Members...)
		if body.Member != "" && len(members) == 0 {
			members = []string{body.Member}
		}
		switch act {
		case "add":
			act = "add_members"
		case "remove":
			act = "remove_members"
		}
		viewerID, isOwner := s.viewerPersonID(r)
		meta := s.loadWorldMeta()
		cMem := s.consoleIDs().Member
		if !isOwner && meta.SystemAgent != "" {
			for _, m := range members {
				if m == meta.SystemAgent || (cMem != "" && m == cMem) || isUserID(m) {
					httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Only the owner can include the console operator."})
					return
				}
			}
			if strings.Contains(body.SessionKey, meta.SystemAgent) || strings.Contains(body.ChatID, meta.SystemAgent) || (cMem != "" && (strings.Contains(body.SessionKey, cMem) || strings.Contains(body.ChatID, cMem))) {
				httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Only the owner can manage the console chat."})
				return
			}
			if s.msgSvc != nil && body.ChatID != "" && s.msgSvc.HasChat(body.ChatID) {
				for _, m := range s.msgSvc.MembersOf(body.ChatID) {
					if m == meta.SystemAgent || (cMem != "" && m == cMem) || isUserID(m) {
						httphelper.SendJSON(w, http.StatusForbidden, map[string]any{"error": "Only the owner can manage the console chat."})
						return
					}
				}
			}
		}
		actor := ""
		if pc := s.playingActorFor(viewerID); pc != nil {
			actor = pc.ID
		} else {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "Pick a character to play before doing that."})
			return
		}
		sk := strings.TrimSpace(body.SessionKey)
		if sk == "" {
			sk = s.canonicalSendSessionKey(actor, body.ChatID)
		}
		if s.msgSvc != nil {
			manageRoster := s.allRosterMap()
			if !isOwner {
				manageRoster = s.castRosterMap()
			}
			sum, err := s.msgSvc.ManageChat(actor, messaging.ManageChatParams{
				Action:     act,
				SessionKey: sk,
				Title:      strings.TrimSpace(body.Title),
				Members:    members,
			}, manageRoster)
			if err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
			cc := messaging.ClientChat(sum, actor)
			httphelper.SendJSON(w, http.StatusOK, map[string]any{"chat": cc})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"ok": true})
	})
	mux.HandleFunc("POST /kazusa/chats/settings", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChatID   string `json:"chatId"`
			Joinable *bool  `json:"joinable"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil || body.ChatID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "chatId is required"})
			return
		}
		if s.msgSvc != nil && body.Joinable != nil {
			if err := s.msgSvc.SetJoinable(body.ChatID, *body.Joinable); err != nil {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
				return
			}
		}
		_ = s.store.SetWorldJSON("chat_settings:"+body.ChatID, body)
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// ---- real friends (`messaging/http.ts:588-618`) ----
	mux.HandleFunc("GET /kazusa/friends", func(w http.ResponseWriter, r *http.Request) {
		charID := strings.TrimSpace(r.URL.Query().Get("character"))
		if charID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing required character query parameter."})
			return
		}
		castMap := s.castRosterMap()
		var others []string
		if castMap[charID] {
			others = make([]string, 0, len(castMap))
			for id := range castMap {
				others = append(others, id)
			}
			sort.Strings(others)
		}
		if s.friends == nil {
			friends := make([]string, 0, len(others))
			for _, id := range others {
				if id != charID {
					friends = append(friends, id)
				}
			}
			httphelper.SendJSON(w, http.StatusOK, messaging.FriendList{
				Friends: friends, Incoming: []string{}, Outgoing: []string{},
				Starting: []string{}, Settled: []string{}, Ended: []string{},
			})
			return
		}
		fl := s.friends.ListOf(charID, others)
		if fl.Friends == nil {
			fl.Friends = []string{}
		}
		if fl.Incoming == nil {
			fl.Incoming = []string{}
		}
		if fl.Outgoing == nil {
			fl.Outgoing = []string{}
		}
		if fl.Starting == nil {
			fl.Starting = []string{}
		}
		if fl.Settled == nil {
			fl.Settled = []string{}
		}
		if fl.Ended == nil {
			fl.Ended = []string{}
		}
		httphelper.SendJSON(w, http.StatusOK, fl)
	})
	mux.HandleFunc("POST /kazusa/friends/manage", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Who     string `json:"who"`
			Action  string `json:"action"` // add | delete
			Message string `json:"message"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json"})
			return
		}
		target := strings.TrimSpace(body.Who)
		if target == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "who required"})
			return
		}
		if body.Action != "add" && body.Action != "delete" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid friend action."})
			return
		}
		viewerID, _ := s.viewerPersonID(r)
		pc := s.playingActorFor(viewerID)
		if pc == nil {
			httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": "Pick a character to play before doing that."})
			return
		}
		var change messaging.FriendChange
		var err error
		if s.msgSvc != nil {
			change, err = s.msgSvc.ManageFriend(pc.ID, messaging.ManageFriendInput{
				Action:  body.Action,
				Who:     target,
				Message: body.Message,
			}, s.castRosterMap())
		} else if s.friends != nil {
			if body.Action == "delete" {
				change, err = s.friends.Remove(pc.ID, target)
			} else {
				change, err = s.friends.Add(pc.ID, target)
			}
			if err == nil {
				s.world.Broadcast("friends", []string{pc.ID, target}, map[string]any{"pair": []string{pc.ID, target}})
			}
		} else {
			err = fmt.Errorf("This world has no friend lists.")
		}
		if err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"change": string(change)})
	})
	mux.HandleFunc("POST /kazusa/friends/start", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Pair    []string `json:"pair"`
			Friends *bool    `json:"friends"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 8_000); err != nil || len(body.Pair) != 2 || body.Friends == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "pair and friends are required"})
			return
		}
		a, b := strings.TrimSpace(body.Pair[0]), strings.TrimSpace(body.Pair[1])
		if a == "" || b == "" || a == b {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "pair must contain two distinct characters"})
			return
		}
		castMap := s.castRosterMap()
		if !castMap[a] || !castMap[b] {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "Only characters can be friends."})
			return
		}
		var err error
		if s.msgSvc != nil {
			err = s.msgSvc.SetStartingFriends(a, b, *body.Friends)
		} else if s.friends != nil {
			err = s.friends.SetStart(a, b, *body.Friends)
			if err == nil && s.world != nil {
				s.world.Broadcast("friends", []string{a, b}, map[string]any{"pair": []string{a, b}})
			}
		} else {
			err = fmt.Errorf("This world has no friend lists.")
		}
		if err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	// ---- real timeline via timeline.RegisterHTTP (`timeline/http.ts`) ----
	timeline.RegisterHTTP(mux, s.isOwnerRequest, timeline.Sources{
		OwnerID: operator["id"],
		Ledger: func(win timeline.QueryWindow) []timeline.JournalEvent {
			if s.ledger == nil {
				return nil
			}
			validTimelineKind := map[string]bool{
				"task.started": true, "task.delayed": true, "task.stopped": true,
				"message.sent": true, "chat.created": true, "chat.renamed": true,
				"chat.members_changed": true, "clock.changed": true,
				"attention.decided": true, "location.noticed": true, "memory.consolidated": true,
			}
			meta := s.loadWorldMeta()
			chars, _ := s.store.ListCharacters()
			var out []timeline.JournalEvent
			for _, c := range chars {
				if meta.SystemAgent != "" && c.ID == meta.SystemAgent {
					continue
				}
				if len(win.Without) > 0 {
					excluded := false
					for _, w := range win.Without {
						if w == c.ID {
							excluded = true
							break
						}
					}
					if excluded {
						continue
					}
				}
				if len(win.Actors) > 0 {
					wanted := false
					for _, a := range win.Actors {
						if a == c.ID {
							wanted = true
							break
						}
					}
					if !wanted {
						continue
					}
				}
				for _, r := range s.ledger.Journal(c.ID) {
					if !validTimelineKind[r.Kind] {
						continue
					}
					if win.Before != nil && r.SimTime >= *win.Before {
						continue
					}
					if win.After != nil && r.SimTime <= *win.After {
						continue
					}
					out = append(out, timeline.JournalEvent{
						SimTime: float64(r.SimTime),
						Kind:    r.Kind,
						Actors:  []string{c.ID},
						Payload: r.Payload,
					})
				}
			}
			sort.Slice(out, func(i, j int) bool {
				return out[i].SimTime > out[j].SimTime
			})
			if win.Limit > 0 && len(out) > win.Limit {
				out = out[:win.Limit]
			}
			return out
		},
		Messages: func(win timeline.QueryWindow) []timeline.JournalEvent {
			var out []timeline.JournalEvent
			if s.msgStore != nil {
				deliveries := s.msgStore.Log(messaging.LogWindow{
					Before:  win.Before,
					After:   win.After,
					Limit:   win.Limit,
					Actors:  win.Actors,
					Without: win.Without,
					Said:    win.Said,
				})
				out = make([]timeline.JournalEvent, 0, len(deliveries))
				for _, d := range deliveries {
					actors := make([]string, 0, len(d.Audience)+1)
					seenAct := make(map[string]bool, len(d.Audience)+1)
					if d.Sender != "" {
						actors = append(actors, d.Sender)
						seenAct[d.Sender] = true
					}
					for _, mem := range d.Audience {
						if mem != "" && !seenAct[mem] {
							seenAct[mem] = true
							actors = append(actors, mem)
						}
					}
					msgType := d.Params.Type
					if msgType == "" {
						msgType = "speech"
					}
					out = append(out, timeline.JournalEvent{
						SimTime: float64(d.Timestamp),
						Kind:    "message.sent",
						ChatID:  d.ChatID,
						Actors:  actors,
						Payload: map[string]any{
							"chatId":     d.ChatID,
							"messageId":  d.ID,
							"sequence":   d.Sequence,
							"senderId":   d.Sender,
							"senderName": d.SenderName,
							"type":       msgType,
							"preview":    d.Params.Text,
						},
					})
				}
				return out
			}
			if s.msgSvc != nil {
				obs := s.msgSvc.ObserveChats(nil, messaging.ObserveSelection{})
				for _, oc := range obs {
					hist := s.msgSvc.ObserveChatHistory(oc.Chat.ID, nil, win.Limit)
					for _, m := range hist.Messages {
						ts := m.Timestamp
						if ts == 0 && m.CreatedAt != nil {
							ts = *m.CreatedAt
						}
						actors := make([]string, 0, len(oc.Members)+1)
						seenAct := make(map[string]bool, len(oc.Members)+1)
						if m.SenderID != "" {
							actors = append(actors, m.SenderID)
							seenAct[m.SenderID] = true
						}
						for _, mem := range oc.Members {
							if mem != "" && !seenAct[mem] {
								seenAct[mem] = true
								actors = append(actors, mem)
							}
						}
						out = append(out, timeline.JournalEvent{
							SimTime: float64(ts),
							Kind:    "message.sent",
							ChatID:  oc.Chat.ID,
							Actors:  actors,
							Payload: map[string]any{
								"chatId":     oc.Chat.ID,
								"messageId":  m.ID,
								"sequence":   m.Sequence,
								"senderId":   m.SenderID,
								"senderName": m.SenderName,
								"type":       m.Type,
								"preview":    m.Text,
							},
						})
					}
				}
				return out
			}
			chatsMu.Lock()
			chats := s.loadChats()
			chatsMu.Unlock()
			for _, c := range chats {
				rows, _ := s.store.RecentMessages(c.ID, win.Limit)
				for _, m := range rows {
					out = append(out, timeline.JournalEvent{
						SimTime: float64(int64(m.SimTime * 1000)),
						Kind:    "message.sent",
						Actors:  []string{m.ActorID},
						Payload: map[string]any{
							"chatId":    c.ID,
							"messageId": fmt.Sprintf("msg-%d", m.ID),
							"sequence":  m.ID,
							"senderId":  m.ActorID,
							"preview":   m.Content,
						},
					})
				}
			}
			return out
		},
		Decisions: func(win timeline.QueryWindow) []timeline.JournalEvent {
			if s.perception == nil {
				return nil
			}
			dwin := perception.DecisionWindow{
				Before:  win.Before,
				After:   win.After,
				Limit:   win.Limit,
				Actors:  win.Actors,
				Without: win.Without,
			}
			recs, err := s.perception.Decisions(dwin)
			if err != nil {
				return nil
			}
			out := make([]timeline.JournalEvent, 0, len(recs))
			for _, d := range recs {
				lines := d.Record.Lines
				if lines == nil {
					lines = []perception.PassedLine{}
				}
				payload := map[string]any{
					"outcome": d.Record.Outcome,
					"lines":   lines,
				}
				if d.Record.TunedOut != "" {
					payload["tunedOut"] = d.Record.TunedOut
				}
				if d.Record.Activity != nil {
					payload["activity"] = d.Record.Activity
				}
				out = append(out, timeline.JournalEvent{
					SimTime: float64(d.Record.SimTime),
					Kind:    "attention.decided",
					Actors:  []string{d.AgentID},
					Payload: payload,
				})
			}
			return out
		},
	})

	// ---- simulation settings (`simulation/settings.ts`, #280) ----
	mux.HandleFunc("GET /kazusa/simulation/settings", func(w http.ResponseWriter, _ *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, s.simulationSettings().Read())
	})
	mux.HandleFunc("POST /kazusa/simulation/settings/save", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Overrides *perception.SimulationOverrides `json:"overrides"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 16_000); err != nil || body.Overrides == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "overrides is required"})
			return
		}
		resp, err := s.simulationSettings().Save(*body.Overrides)
		if err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, resp)
	})

	// ---- real brain/trace reading TraceRing ----
	perception.RegisterBrainTraceHTTP(mux, perception.BrainTraceHTTPDeps{
		AgentIDs: func() []string {
			chars, _ := s.store.ListCharacters()
			ids := make([]string, 0, len(chars))
			for _, c := range chars {
				ids = append(ids, c.ID)
			}
			return ids
		},
		IsSystemAgent: func(agentID string) bool {
			meta := s.loadWorldMeta()
			return meta.SystemAgent != "" && agentID == meta.SystemAgent
		},
		IsViewerOwner: s.isOwnerRequest,
		FailureOf: func(agentID string) *perception.RunFailure {
			if s.perception != nil {
				if bs := s.perception.GetBrainState(agentID); bs.Failure != nil {
					return &perception.RunFailure{
						RunID:    bs.Failure.RunID,
						Error:    bs.Failure.Error,
						At:       bs.Failure.At,
						Reason:   bs.Failure.Reason,
						Provider: bs.Failure.Provider,
					}
				}
			}
			if f, ok := decisionFailures.Of(agentID); ok {
				return &perception.RunFailure{
					Error:    f.Error,
					At:       f.At,
					Reason:   f.Reason,
					Provider: f.Provider,
				}
			}
			return nil
		},
		ClosingsOf: func(agentID string) []perception.Closing {
			return s.closingsStore().Lookup(agentID)
		},
		RunNowOf: func(agentID string) (*perception.BrainRunView, string) {
			if s.limiter == nil || s.perception == nil {
				return nil, ""
			}
			bs := s.perception.GetBrainState(agentID)
			if bs.Brain != "waiting" && bs.Brain != "thinking" {
				return nil, ""
			}
			v := s.limiter.BrainRunNow(agentID, bs.Brain)
			return &v, s.limiter.CurrentBrainRun(agentID)
		},
		ReadTranscriptRows: func(agentID string, _ string) []perception.TranscriptRow {
			if s.traces == nil {
				return nil
			}
			list := s.traces.List()
			var rows []perception.TranscriptRow
			for idx, t := range list {
				if t.AgentID != agentID {
					continue
				}
				runID := t.RunID
				if runID == "" {
					runID = fmt.Sprintf("trace-%d-%d", t.SimTimeMS, idx)
				}
				if strings.TrimSpace(t.Prompt) != "" {
					rows = append(rows, perception.TranscriptRow{
						EntryID: runID + ":prompt",
						TS:      t.SimTimeMS,
						RunID:   runID,
						Role:    "user",
						Content: t.Prompt,
					})
				}
				var usage *perception.BrainUsage
				if t.InputTok > 0 || t.OutputTok > 0 {
					usage = &perception.BrainUsage{
						Input:  t.InputTok,
						Output: t.OutputTok,
						Total:  t.InputTok + t.OutputTok,
					}
				}
				var content any = t.Reason
				if t.ErrMsg == "" && t.Choice != "" && t.Choice != "RESPOND" && !strings.HasPrefix(t.Choice, "TOOL:") {
					content = fmt.Sprintf("[%s] %s", t.Choice, t.Reason)
				}
				if t.Thinking != "" || len(t.ToolCalls) > 0 {
					blocks := make([]map[string]any, 0, 2+len(t.ToolCalls))
					if t.Thinking != "" {
						blocks = append(blocks, map[string]any{"type": "thinking", "thinking": t.Thinking})
					}
					for _, tc := range t.ToolCalls {
						var args any = tc.Input
						if tc.Input != "" && json.Valid([]byte(tc.Input)) {
							var decoded any
							if json.Unmarshal([]byte(tc.Input), &decoded) == nil {
								args = decoded
							}
						}
						blocks = append(blocks, map[string]any{"type": "toolCall", "id": tc.ID, "name": tc.Name, "arguments": args})
					}
					if s, ok := content.(string); ok && s != "" && len(t.ToolCalls) == 0 {
						blocks = append(blocks, map[string]any{"type": "text", "text": s})
					}
					content = blocks
				}
				rows = append(rows, perception.TranscriptRow{
					EntryID: runID + ":call",
					TS:      t.SimTimeMS,
					RunID:   runID,
					Role:    "assistant",
					Prov:    t.Provider,
					Model:   t.Model,
					Content: content,
					ErrMsg:  t.ErrMsg,
					IsError: t.ErrMsg != "",
					Usage:   usage,
				})
				for _, tc := range t.ToolCalls {
					if tc.Result != "" || tc.IsError {
						rows = append(rows, perception.TranscriptRow{
							EntryID: runID + ":tr:" + tc.ID,
							TS:      t.SimTimeMS,
							RunID:   runID,
							Role:    "toolResult",
							CallID:  tc.ID,
							Content: tc.Result,
							IsError: tc.IsError,
						})
					}
				}
			}
			return rows
		},
	})

	// ---- real wiki/lint reading world + every non-system character's personal wiki (`memory/register.ts:1845-1858`) ----
	mux.HandleFunc("GET /kazusa/wiki/lint", func(w http.ResponseWriter, _ *http.Request) {
		findings := make([]map[string]any, 0)
		appendFindings := func(raw []memory.LintFinding, agent string) {
			for _, f := range raw {
				lvl := f.Level
				if lvl != "error" && lvl != "warning" {
					lvl = "warning"
				}
				entry := map[string]any{
					"level":   lvl,
					"page":    f.Page,
					"message": f.Message,
				}
				if agent != "" {
					entry["agent"] = agent
				}
				findings = append(findings, entry)
			}
		}
		mi := s.ensureFullMemoryIndex()
		var wm *memory.WorldModel
		if mi != nil {
			wm = mi.World()
		} else {
			wm = s.buildWorldModelFromWiki()
		}
		// Match kazusa-ref `memory/register.ts:1036-1044`: collect page IDs held
		// personally by non-system characters before calling LintWorld so pages
		// known privately via character wikis don't trigger false "nobody knows it" warnings.
		held := make(map[string]bool)
		type personalItem struct {
			agent    string
			findings []memory.LintFinding
		}
		var personalItems []personalItem
		if mi != nil {
			meta := s.loadWorldMeta()
			chars, _ := s.store.ListCharacters()
			for _, c := range chars {
				if meta.SystemAgent != "" && c.ID == meta.SystemAgent {
					continue
				}
				pmap := mi.Personal(c.ID)
				if len(pmap) == 0 {
					continue
				}
				plist := make([]markdown.Page, 0, len(pmap))
				for pid, p := range pmap {
					held[pid] = true
					plist = append(plist, p)
				}
				if pf := memory.LintPersonal(c.ID, plist, wm); len(pf) > 0 {
					personalItems = append(personalItems, personalItem{agent: c.ID, findings: pf})
				}
			}
		}
		appendFindings(s.lintWorldWithHeld(wm, held), "")
		for _, item := range personalItems {
			appendFindings(item.findings, item.agent)
		}
		sort.Slice(findings, func(i, j int) bool {
			return findings[i]["page"].(string) < findings[j]["page"].(string)
		})
		httphelper.SendJSON(w, http.StatusOK, map[string]any{"findings": findings})
	})

	// GET /kazusa/character/past is registered via characters.RegisterCharactersHTTP in routes_wired.go.
}

func (s *Server) lintWorldWithHeld(wm *memory.WorldModel, held map[string]bool) []memory.LintFinding {
	out := memory.LintWorld(wm, held)
	if s.wikiDir != "" {
		for _, mf := range location.LintMap(s.wikiDir) {
			out = append(out, memory.LintFinding{
				Level:   mf.Level,
				Page:    mf.Page,
				Message: mf.Message,
			})
		}
	}
	return out
}

// lintWiki mirrors kazusa-ref `memory/register.ts:1032-1045`.
func (s *Server) lintWiki(agentID string) []memory.LintFinding {
	mi := s.ensureFullMemoryIndex()
	var wm *memory.WorldModel
	if mi != nil {
		wm = mi.World()
	} else {
		wm = s.buildWorldModelFromWiki()
	}
	if agentID != "" {
		if mi == nil {
			return nil
		}
		pmap := mi.Personal(agentID)
		plist := make([]markdown.Page, 0, len(pmap))
		for _, p := range pmap {
			plist = append(plist, p)
		}
		return memory.LintPersonal(agentID, plist, wm)
	}
	held := make(map[string]bool)
	if mi != nil {
		meta := s.loadWorldMeta()
		chars, _ := s.store.ListCharacters()
		for _, c := range chars {
			if meta.SystemAgent != "" && c.ID == meta.SystemAgent {
				continue
			}
			for pid := range mi.Personal(c.ID) {
				held[pid] = true
			}
		}
	}
	return s.lintWorldWithHeld(wm, held)
}
