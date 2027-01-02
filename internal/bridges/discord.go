package bridges

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

// SlashCommand describes an optional dynamic slash command managed alongside reserved /link
// (`bridges/discord.ts:319-410`).
type SlashCommand struct {
	Name        string
	Description string
	AcceptsArgs bool
	Handler     func(userID, userName, args string) (string, error)
}

var (
	discordLogOnce     sync.Once
	discordActiveMu    sync.Mutex
	discordActiveList  []*DiscordBridge
)

func installDiscordCloseCodeLogger() {
	discordLogOnce.Do(func() {
		prev := discordgo.Logger
		discordgo.Logger = func(msgL, caller int, format string, a ...interface{}) {
			for _, arg := range a {
				var ce *websocket.CloseError
				if err, ok := arg.(error); ok && errors.As(err, &ce) && ce != nil {
					if _, fatal := discordRefusals[ce.Code]; fatal {
						discordActiveMu.Lock()
						targets := append([]*DiscordBridge(nil), discordActiveList...)
						discordActiveMu.Unlock()
						for _, b := range targets {
							b.HandleCloseCode(ce.Code)
						}
					}
				}
			}
			if prev != nil {
				prev(msgL, caller, format, a...)
			}
		}
	})
}

func registerActiveDiscordBridge(b *DiscordBridge) {
	installDiscordCloseCodeLogger()
	discordActiveMu.Lock()
	defer discordActiveMu.Unlock()
	for _, cur := range discordActiveList {
		if cur == b {
			return
		}
	}
	discordActiveList = append(discordActiveList, b)
}

func unregisterActiveDiscordBridge(b *DiscordBridge) {
	discordActiveMu.Lock()
	defer discordActiveMu.Unlock()
	for i, cur := range discordActiveList {
		if cur == b {
			discordActiveList = append(discordActiveList[:i], discordActiveList[i+1:]...)
			return
		}
	}
}

const maxRememberedSpeakers = 500

var (
	reLinkCode = regexp.MustCompile(`^\s*([A-Za-z0-9]{6})\s*$`)
	// Fatal Discord gateway close codes (`REFUSALS` in `bridges/discord.ts:43-47`).
	discordRefusals = map[int]string{
		4004: "Discord refused the token.",
		4013: "Discord refused the bot's intents.",
		4014: "Discord refused the Message Content intent: switch it on under Bot in the Developer Portal.",
	}
)

type rememberedChannel struct {
	names map[string]string // lowercase name -> userID ("" = ambiguous collision)
	order []string          // FIFO cap at maxRememberedSpeakers
}

// DiscordBridge connects Discord channels to the Kazusa world simulation
// and implements BridgeTransport for CoreBridge (webhooks, /link, Remove, PicturesOf, Readable).
type DiscordBridge struct {
	mu       sync.Mutex
	session  *discordgo.Session
	store    *store.Store
	world    *sim.World
	core     *CoreBridge
	links    map[string]string              // discordChannelID -> worldLocationID
	webhooks map[string]*discordgo.Webhook  // discordChannelID -> Kazusa webhook
	speakers map[string]*rememberedChannel  // discordChannelID -> remembered names (500 LRU)
	posters  map[string]map[string]bool     // discordChannelID -> lowercase character names posted here
	lastErr      string
	token        string
	reconnecting bool
	onLost       func(reason string)
	commands     map[string]SlashCommand
}

// SetCommands replaces the bridge's dynamic slash command catalog (reserving /link) and
// bulk-overwrites global commands immediately if connected (`bridges/discord.ts:319-352`).
func (b *DiscordBridge) SetCommands(cmds []SlashCommand) {
	b.mu.Lock()
	next := make(map[string]SlashCommand, len(cmds))
	for _, c := range cmds {
		name := strings.TrimSpace(strings.ToLower(c.Name))
		if name == "" || name == "link" {
			continue
		}
		c.Name = name
		next[name] = c
	}
	b.commands = next
	sess := b.session
	b.mu.Unlock()
	if sess != nil {
		b.syncSlashCommands(sess, next)
	}
}

func (b *DiscordBridge) syncSlashCommands(dg *discordgo.Session, cmds map[string]SlashCommand) {
	if dg == nil || dg.State == nil || dg.State.User == nil {
		return
	}
	catalog := make([]*discordgo.ApplicationCommand, 0, len(cmds)+1)
	catalog = append(catalog, &discordgo.ApplicationCommand{
		Name:        "link",
		Description: "Link your Discord account to Kazusa, with the code it shows you",
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:        discordgo.ApplicationCommandOptionString,
				Name:        "code",
				Description: "The six-letter code from Kazusa's Settings, Chat apps",
				Required:    true,
			},
		},
	})
	for _, c := range cmds {
		ac := &discordgo.ApplicationCommand{
			Name:        c.Name,
			Description: c.Description,
		}
		if c.AcceptsArgs {
			ac.Options = []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "args",
					Description: "Command arguments",
					Required:    false,
				},
			}
		}
		catalog = append(catalog, ac)
	}
	if _, err := dg.ApplicationCommandBulkOverwrite(dg.State.User.ID, "", catalog); err != nil {
		log.Printf("[discord] couldn't register bot commands: %v", err)
	}
}

// SetOnLost registers a post-connect fatal disconnect callback matching `handlers.lost(reason)` in `bridges/discord.ts:494`.
func (b *DiscordBridge) SetOnLost(fn func(reason string)) {
	b.mu.Lock()
	b.onLost = fn
	b.mu.Unlock()
}

// HandleCloseCode inspects a Discord gateway close code; for fatal refusals (4004/4013/4014)
// it records the refusal, closes the session, and invokes the `onLost` callback (`bridges/discord.ts:490-496`).
func (b *DiscordBridge) HandleCloseCode(code int) bool {
	msg, fatal := discordRefusals[code]
	if !fatal {
		return false
	}
	b.mu.Lock()
	b.lastErr = msg
	sess := b.session
	b.session = nil
	cb := b.onLost
	b.mu.Unlock()
	if sess != nil {
		_ = sess.Close()
	}
	if cb != nil {
		cb(msg)
	} else {
		log.Printf("[discord] fatal gateway close (%d): %s", code, msg)
	}
	return true
}

func (b *DiscordBridge) onDisconnect(s *discordgo.Session, _ *discordgo.Disconnect) {
	if s == nil {
		return
	}
	// Check if discordgo already closed due to a fatal auth/intent refusal.
	b.mu.Lock()
	last := b.lastErr
	cb := b.onLost
	same := b.session == s
	tok := b.token
	alreadyReconn := b.reconnecting
	for code, msg := range discordRefusals {
		if strings.Contains(last, fmt.Sprintf("%d", code)) || last == msg {
			b.mu.Unlock()
			if cb != nil {
				cb(msg)
			}
			return
		}
	}
	if !same || tok == "" || alreadyReconn {
		b.mu.Unlock()
		return
	}
	b.reconnecting = true
	b.mu.Unlock()

	// Guard against discordgo zombie heartbeat loops (`websocket: close sent`):
	// if discordgo hasn't recovered the session within 10s, reopen cleanly.
	go func() {
		defer func() {
			b.mu.Lock()
			b.reconnecting = false
			b.mu.Unlock()
		}()
		time.Sleep(10 * time.Second)
		b.mu.Lock()
		stillSame := b.session == s && b.token == tok
		b.mu.Unlock()
		if !stillSame || s.DataReady {
			return
		}
		log.Println("[discord] gateway still disconnected after 10s; reopening session cleanly")
		if err := b.Start(tok); err != nil {
			log.Printf("[discord] reconnect failed: %v", err)
		}
	}()
}

func NewDiscordBridge(st *store.Store, w *sim.World) *DiscordBridge {
	b := &DiscordBridge{
		store:    st,
		world:    w,
		links:    make(map[string]string),
		webhooks: make(map[string]*discordgo.Webhook),
		speakers: make(map[string]*rememberedChannel),
		posters:  make(map[string]map[string]bool),
	}
	_ = st.GetWorldJSON("discord_links", &b.links)
	b.core = NewCoreBridge(BridgeDeps{
		ChatExists: func(chatID string) bool { return chatID != "" },
		PostAsGuest: func(chatID, gID, gName, text, _ string, _ *IncomingPicture) error {
			_, _, simTime := w.State()
			_, err := st.AppendMessage(simTime, chatID, gID+":"+gName, text)
			w.Broadcast("message", []string{gName}, map[string]any{
				"location": chatID,
				"sender":   gID,
				"content":  text,
			})
			return err
		},
		Warn: func(msg string) { log.Println("[discord]", msg) },
	})
	b.core.SetTransport(b)
	b.syncCoreLinksLocked()
	return b
}

func (b *DiscordBridge) Core() *CoreBridge {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.core
}

func (b *DiscordBridge) SetCore(core *CoreBridge) {
	b.mu.Lock()
	b.core = core
	if core != nil {
		core.SetTransport(b)
		b.syncCoreLinksLocked()
	}
	b.mu.Unlock()
}

func (b *DiscordBridge) syncCoreLinksLocked() {
	if b.core == nil {
		return
	}
	mapped := make(map[string]BridgeLink, len(b.links))
	for chID, locID := range b.links {
		mapped[locID] = BridgeLink{Platform: "discord", ChannelID: chID}
	}
	b.core.SetLinks(mapped)
}

func (b *DiscordBridge) Start(token string) error {
	if token == "" {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session != nil {
		_ = b.session.Close()
	}
	dg, err := discordgo.New("Bot " + token)
	if err != nil {
		return fmt.Errorf("discord init: %w", err)
	}
	dg.AddHandler(b.onMessage)
	dg.AddHandler(b.onInteraction)
	dg.AddHandler(b.onDisconnect)
	registerActiveDiscordBridge(b)
	dg.Identify.Intents = discordgo.IntentsGuilds | discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages | discordgo.IntentMessageContent
	if err := dg.Open(); err != nil {
		unregisterActiveDiscordBridge(b)
		msg := classifyDiscordOpenError(err)
		b.lastErr = msg
		return fmt.Errorf("%s", msg)
	}
	b.lastErr = ""
	b.syncSlashCommands(dg, b.commands)
	b.session = dg
	b.token = token
	log.Println("[discord] bridge connected (CoreBridge transport active)")
	return nil
}

func (b *DiscordBridge) Stop() {
	unregisterActiveDiscordBridge(b)
	b.mu.Lock()
	b.token = ""
	sess := b.session
	b.session = nil
	b.webhooks = make(map[string]*discordgo.Webhook)
	b.speakers = make(map[string]*rememberedChannel)
	b.posters = make(map[string]map[string]bool)
	b.lastErr = ""
	core := b.core
	b.mu.Unlock()
	if sess != nil {
		_ = sess.Close()
	}
	if core != nil {
		core.SetTransport(nil)
	}
}

func (b *DiscordBridge) LinkChannel(channelID, locationID string) error {
	b.mu.Lock()
	// Remove any previous channel mapped to the same chat/location so 1:1 links stay clean.
	for ch, loc := range b.links {
		if loc == locationID && ch != channelID {
			delete(b.links, ch)
		}
	}
	b.links[channelID] = locationID
	err := b.store.SetWorldJSON("discord_links", b.links)
	b.syncCoreLinksLocked()
	b.mu.Unlock()
	return err
}

func (b *DiscordBridge) UnlinkChat(chatID string) error {
	b.mu.Lock()
	for ch, loc := range b.links {
		if loc == chatID {
			delete(b.links, ch)
		}
	}
	err := b.store.SetWorldJSON("discord_links", b.links)
	b.syncCoreLinksLocked()
	b.mu.Unlock()
	return err
}

func (b *DiscordBridge) LinksByChat() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]string, len(b.links))
	for ch, loc := range b.links {
		out[loc] = ch
	}
	return out
}

func (b *DiscordBridge) Status() map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	user := ""
	if b.session != nil && b.session.State != nil && b.session.State.User != nil {
		user = b.session.State.User.Username
	}
	linksCopy := make(map[string]string, len(b.links))
	for k, v := range b.links {
		linksCopy[k] = v
	}
	return map[string]any{
		"connected": b.session != nil,
		"user":      user,
		"error":     b.lastErr,
		"links":     linksCopy,
	}
}

func classifyDiscordOpenError(err error) string {
	var ce *websocket.CloseError
	if errors.As(err, &ce) && ce != nil {
		if msg, ok := discordRefusals[ce.Code]; ok {
			return msg
		}
	}
	s := err.Error()
	for code, msg := range discordRefusals {
		if strings.Contains(s, fmt.Sprintf("%d", code)) {
			return msg
		}
	}
	return "discord open: " + s
}

func (b *DiscordBridge) rememberLocked(channelID, userID string, names ...string) {
	if channelID == "" || userID == "" {
		return
	}
	rc := b.speakers[channelID]
	if rc == nil {
		rc = &rememberedChannel{names: make(map[string]string)}
		b.speakers[channelID] = rc
	}
	for _, raw := range names {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if prev, exists := rc.names[name]; exists {
			// Ambiguous name shared by two different Discord users maps to "" and pings nobody (`bridges/discord.ts:242`).
			if prev != "" && prev != userID {
				rc.names[name] = ""
			}
			continue
		}
		rc.names[name] = userID
		rc.order = append(rc.order, name)
		for len(rc.order) > maxRememberedSpeakers {
			oldest := rc.order[0]
			rc.order = rc.order[1:]
			delete(rc.names, oldest)
		}
	}
}

func (b *DiscordBridge) webhookFor(s *discordgo.Session, channelID string) (*discordgo.Webhook, error) {
	b.mu.Lock()
	if wh := b.webhooks[channelID]; wh != nil {
		b.mu.Unlock()
		return wh, nil
	}
	b.mu.Unlock()
	existing, err := s.ChannelWebhooks(channelID)
	if err != nil {
		return nil, err
	}
	appID := ""
	if s.State != nil && s.State.User != nil {
		appID = s.State.User.ID
	}
	for _, w := range existing {
		match := (appID != "" && w.ApplicationID == appID) || (appID == "" && w.Name == "Kazusa")
		if match && w.Token != "" {
			b.mu.Lock()
			if cur := b.webhooks[channelID]; cur != nil {
				b.mu.Unlock()
				return cur, nil
			}
			b.webhooks[channelID] = w
			b.mu.Unlock()
			return w, nil
		}
	}
	created, err := s.WebhookCreate(channelID, "Kazusa", "")
	if err != nil {
		return nil, err
	}
	if created == nil || created.Token == "" {
		return nil, fmt.Errorf("discord created webhook without token")
	}
	b.mu.Lock()
	b.webhooks[channelID] = created
	b.mu.Unlock()
	return created, nil
}

// Post implements BridgeTransport using per-channel Kazusa webhooks (`bridges/discord.ts`).
func (b *DiscordBridge) Post(channelID string, line OutgoingLine) error {
	b.mu.Lock()
	s := b.session
	b.mu.Unlock()
	if s == nil {
		return fmt.Errorf("discord not connected")
	}
	send := func() error {
		wh, err := b.webhookFor(s, channelID)
		if err != nil {
			return err
		}
		b.mu.Lock()
		// Record character poster name so `@Character` never pings a Discord user (`bridges/discord.ts:247`).
		if poster := strings.ToLower(strings.TrimSpace(line.Name)); poster != "" {
			if b.posters[channelID] == nil {
				b.posters[channelID] = make(map[string]bool)
			}
			b.posters[channelID][poster] = true
		}
		var spkCopy map[string]string
		if rc := b.speakers[channelID]; rc != nil && len(rc.names) > 0 {
			chPosters := b.posters[channelID]
			spkCopy = make(map[string]string, len(rc.names))
			for k, v := range rc.names {
				if v != "" && !chPosters[k] {
					spkCopy[k] = v
				}
			}
		}
		b.mu.Unlock()
		text, mentionedIDs := WithMentions(line.Text, spkCopy)
		if len(mentionedIDs) > 100 {
			mentionedIDs = mentionedIDs[:100]
		}
		allowed := &discordgo.MessageAllowedMentions{Parse: []discordgo.AllowedMentionType{}}
		if len(mentionedIDs) > 0 {
			allowed.Users = mentionedIDs
		}
		params := &discordgo.WebhookParams{
			Content:         text,
			Username:        WebhookName(line.Name),
			AvatarURL:       line.AvatarURL,
			AllowedMentions: allowed,
		}
		if line.File != nil {
			params.Files = []*discordgo.File{{Name: line.File.Name, Reader: bytes.NewReader(line.File.Data)}}
		}
		_, err = s.WebhookExecute(wh.ID, wh.Token, true, params)
		return err
	}
	err := send()
	if err != nil {
		var restErr *discordgo.RESTError
		if errors.As(err, &restErr) && restErr.Response != nil &&
			(restErr.Response.StatusCode == http.StatusNotFound || restErr.Response.StatusCode == http.StatusUnauthorized) {
			b.mu.Lock()
			delete(b.webhooks, channelID)
			b.mu.Unlock()
			return send()
		}
	}
	return err
}

// SendTyping broadcasts a Discord typing indicator on a linked channel (`bridges/discord.ts`).
func (b *DiscordBridge) SendTyping(channelID string) {
	b.mu.Lock()
	s := b.session
	b.mu.Unlock()
	if s == nil || channelID == "" {
		return
	}
	_ = s.ChannelTyping(channelID)
}

// Remove deletes a replaced user message, returning ErrMissingPermission on HTTP 403.
func (b *DiscordBridge) Remove(channelID, messageID string) error {
	b.mu.Lock()
	s := b.session
	b.mu.Unlock()
	if s == nil {
		return nil
	}
	err := s.ChannelMessageDelete(channelID, messageID)
	if err == nil {
		return nil
	}
	var restErr *discordgo.RESTError
	if errors.As(err, &restErr) && restErr.Response != nil {
		if restErr.Response.StatusCode == http.StatusForbidden {
			return ErrMissingPermission
		}
		if restErr.Response.StatusCode == http.StatusNotFound {
			return nil
		}
	}
	return err
}

// MarkUndelivered reacts and optionally notifies the author best-effort.
func (b *DiscordBridge) MarkUndelivered(line IncomingLine, reason string) {
	b.mu.Lock()
	s := b.session
	b.mu.Unlock()
	if s == nil {
		return
	}
	_ = s.MessageReactionAdd(line.ChannelID, line.MessageID, "🚫")
	if reason != "" && line.AuthorID != "" {
		if ch, err := s.UserChannelCreate(line.AuthorID); err == nil {
			_, _ = s.ChannelMessageSend(ch.ID, reason)
		}
	}
}

// Check verifies the bot can read the channel and reports its name/server or problem.
func (b *DiscordBridge) Check(channelID string) ChannelCheck {
	b.mu.Lock()
	s := b.session
	b.mu.Unlock()
	if s == nil {
		return ChannelCheck{Problem: "Bot is not connected."}
	}
	ch, err := s.Channel(channelID)
	if err != nil {
		var restErr *discordgo.RESTError
		if errors.As(err, &restErr) && restErr.Response != nil {
			if restErr.Response.StatusCode == http.StatusForbidden {
				return ChannelCheck{Problem: "Bot doesn't have permission to view this channel."}
			}
			if restErr.Response.StatusCode == http.StatusNotFound {
				return ChannelCheck{Problem: "Discord couldn't find that channel."}
			}
		}
		return ChannelCheck{Problem: fmt.Sprintf("Cannot see channel %s: %v", channelID, err)}
	}
	if ch.Type != discordgo.ChannelTypeGuildText && ch.Type != discordgo.ChannelTypeGuildNews {
		return ChannelCheck{Name: ch.Name, Problem: "Only text and announcement channels can be linked."}
	}
	// Invalidate cached webhook before probing (`bridges/discord.ts:622`).
	b.mu.Lock()
	delete(b.webhooks, channelID)
	b.mu.Unlock()
	if _, werr := b.webhookFor(s, channelID); werr != nil {
		var restErr *discordgo.RESTError
		if errors.As(werr, &restErr) && restErr.Response != nil && restErr.Response.StatusCode == http.StatusForbidden {
			return ChannelCheck{Name: ch.Name, Problem: "Bot needs Manage Webhooks permission in this channel."}
		}
		return ChannelCheck{Name: ch.Name, Problem: fmt.Sprintf("Cannot manage webhooks in this channel: %v", werr)}
	}
	server := ""
	if ch.GuildID != "" {
		if g, err := s.Guild(ch.GuildID); err == nil {
			server = g.Name
		}
	}
	return ChannelCheck{Name: ch.Name, Server: server}
}

func (b *DiscordBridge) onInteraction(s *discordgo.Session, ic *discordgo.InteractionCreate) {
	if ic.Type != discordgo.InteractionApplicationCommand {
		return
	}
	cmdName := ic.ApplicationCommandData().Name
	userID, userName := "", ""
	if ic.Member != nil && ic.Member.User != nil {
		userID = ic.Member.User.ID
		userName = ic.Member.User.Username
	} else if ic.User != nil {
		userID = ic.User.ID
		userName = ic.User.Username
	}
	if cmdName != "link" {
		b.mu.Lock()
		cmd, ok := b.commands[cmdName]
		b.mu.Unlock()
		if !ok || cmd.Handler == nil {
			return
		}
		args := ""
		for _, opt := range ic.ApplicationCommandData().Options {
			if opt.Name == "args" {
				args = opt.StringValue()
			}
		}
		reply, err := cmd.Handler(userID, userName, args)
		if err != nil {
			log.Printf("[discord] /%s failed: %v", cmdName, err)
			reply = "The command could not be completed."
		}
		_ = s.InteractionRespond(ic.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{
				Content: reply,
				Flags:   discordgo.MessageFlagsEphemeral,
			},
		})
		return
	}
	code := ""
	for _, opt := range ic.ApplicationCommandData().Options {
		if opt.Name == "code" {
			code = opt.StringValue()
		}
	}
	reply := "Linking is unavailable."
	b.mu.Lock()
	core := b.core
	b.mu.Unlock()
	if core != nil {
		reply = core.Redeem(code, PlatformAccount{ID: userID, Name: userName}, time.Now())
	}
	_ = s.InteractionRespond(ic.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: reply,
			Flags:   discordgo.MessageFlagsEphemeral,
		},
	})
}

func (b *DiscordBridge) onMessage(s *discordgo.Session, m *discordgo.MessageCreate) {
	if m.Author == nil || m.Author.Bot || m.WebhookID != "" {
		return
	}
	authorName := m.Author.Username
	if m.Author.GlobalName != "" {
		authorName = m.Author.GlobalName
	}
	if m.Member != nil && m.Member.Nick != "" {
		authorName = m.Member.Nick
	}
	// Match bridges/discord.ts:34: strict 6-char alphanumeric LINK_CODE in DMs (`m.GuildID == ""`).
	if m.GuildID == "" {
		match := reLinkCode.FindStringSubmatch(m.Content)
		if len(match) < 2 {
			return
		}
		b.mu.Lock()
		core := b.core
		b.mu.Unlock()
		if core != nil {
			reply := core.Redeem(match[1], PlatformAccount{ID: m.Author.ID, Name: authorName}, time.Now())
			_, _ = s.ChannelMessageSend(m.ChannelID, reply)
		}
		return
	}
	mentions := make(map[string]string, len(m.Mentions))
	for _, u := range m.Mentions {
		name := u.GlobalName
		if name == "" {
			name = u.Username
		}
		mentions[u.ID] = name
	}
	refAuthor := ""
	refWebhook := false
	if m.ReferencedMessage != nil && m.ReferencedMessage.Author != nil {
		refWebhook = m.ReferencedMessage.WebhookID != ""
		refAuthor = m.ReferencedMessage.Author.GlobalName
		if refAuthor == "" {
			refAuthor = m.ReferencedMessage.Author.Username
		}
	}
	atts := make([]IncomingPicture, 0, len(m.Attachments))
	for _, a := range m.Attachments {
		atts = append(atts, IncomingPicture{URL: a.URL, ContentType: a.ContentType})
	}
	line := IncomingLine{
		ChannelID: m.ChannelID,
		MessageID: m.ID,
		AuthorID:  m.Author.ID,
		Author:    authorName,
		Text:      Readable(m.Content, mentions, refAuthor, refWebhook),
		Pictures:  PicturesOf(atts),
	}
	b.mu.Lock()
	b.rememberLocked(m.ChannelID, m.Author.ID, authorName, m.Author.Username, m.Author.GlobalName)
	for _, u := range m.Mentions {
		b.rememberLocked(m.ChannelID, u.ID, u.GlobalName, u.Username)
	}
	core := b.core
	b.mu.Unlock()
	if core != nil {
		core.Incoming(line)
	}
}
