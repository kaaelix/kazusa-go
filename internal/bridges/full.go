package bridges

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/f1yingbanana/kazusa-go/internal/world"
)

const (
	WatchingMsg       = "You're only watching in Kazusa, so nobody said that. Play as someone there to speak here."
	PictureUnseenMsg  = "A picture in that couldn't be looked at, so nobody saw any of it. Try it again, or another picture."
	PartlySaidMsg     = "Only part of that was said in Kazusa; the rest couldn't be. Say the rest again."
	NoManageMessages  = "The bot can't take your own messages down after saying them as your character. In Discord, allow it Manage Messages in the channel's permissions."
	MissingChatMsg    = "This chat isn't in this world, so nothing written in the channel goes anywhere. Link the channel from another chat, or unlink it."
	MaxBridgePictures = 4
	MaxBridgeText     = 2_000
	MaxPostedDedup    = 5_000
	TypingEvery       = 8 * time.Second
	DefaultTypingTTL  = 30 * time.Second
)

var (
	ErrMissingPermission = errors.New("Missing permission")
	reDiscordClyde       = regexp.MustCompile(`(?i)(discord|clyde)`)
	reKeptAsIs           = regexp.MustCompile("(?i)(```[\\s\\S]*?```|`[^`]*`|\\b[a-z][\\w+.-]*://\\S+|<[^>]*>)")
	reGuestStrip         = regexp.MustCompile("[`\\[\\]<>]")
	reWhitespace         = regexp.MustCompile(`\s+`)
	reDiscordSnowflake   = regexp.MustCompile(`^[0-9]{17,20}$`)
)

// ValidChannelID validates a Discord channel snowflake (`bridges/register.ts`).
func ValidChannelID(id string) bool {
	return reDiscordSnowflake.MatchString(strings.TrimSpace(id))
}

type NotDeliveredError struct{ Reason string }

func (e NotDeliveredError) Error() string { return e.Reason }

type BridgeLink struct {
	Platform  string `json:"platform"` // "discord"
	ChannelID string `json:"channelId"`
}

type IncomingPicture struct {
	URL         string `json:"url"`
	ContentType string `json:"contentType,omitempty"`
}

type IncomingLine struct {
	ChannelID string
	MessageID string
	AuthorID  string
	Author    string
	Text      string
	Pictures  []IncomingPicture
}

type OutgoingFile struct {
	Name string
	Data []byte
}

type OutgoingLine struct {
	Name      string
	AvatarURL string
	Text      string
	File      *OutgoingFile
}

type PlatformAccount struct {
	ID   string
	Name string
}

type ChannelCheck struct {
	Name    string `json:"name,omitempty"`
	Server  string `json:"server,omitempty"`
	Problem string `json:"problem,omitempty"`
}

type LinkedPerson struct {
	Person    string
	ActorID   string
	ActorName string
}

// GuestID mirrors `guestId` in kazusa-ref `bridges/bridge.ts`.
func GuestID(platform, id string) string {
	sum := sha256.Sum256([]byte(platform + ":" + id))
	hex48 := hex.EncodeToString(sum[:])[:12]
	n := new(big.Int)
	n.SetString(hex48, 16)
	b36 := n.Text(36)
	for len(b36) < 10 {
		b36 = "0" + b36
	}
	return "guest:" + platform + "-" + b36
}

// GuestName mirrors `guestName` in kazusa-ref `bridges/bridge.ts`.
func GuestName(name string) string {
	s := reGuestStrip.ReplaceAllString(name, "")
	s = strings.TrimSpace(reWhitespace.ReplaceAllString(s, " "))
	runes := []rune(s)
	if len(runes) > 32 {
		s = strings.TrimSpace(string(runes[:32]))
	}
	if s == "" {
		return "Someone"
	}
	return s
}

// WebhookName mirrors `webhookName` in kazusa-ref `bridges/discord.ts`.
func WebhookName(name string) string {
	safe := reDiscordClyde.ReplaceAllStringFunc(name, func(w string) string {
		if len(w) <= 1 {
			return w
		}
		return w[:1] + "\u200d" + w[1:]
	})
	safe = strings.TrimSpace(safe)
	runes := []rune(safe)
	if len(runes) > 80 {
		safe = string(runes[:80])
	}
	if safe == "" {
		return "Someone"
	}
	return safe
}

func isASCIIWordOrDot(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.'
}

func isASCIIWord(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_'
}

// WithMentions mirrors `withMentions` in kazusa-ref `bridges/discord.ts` without RE2 lookarounds.
func WithMentions(text string, names map[string]string) (string, []string) {
	if len(names) == 0 {
		return truncateDiscord(text), nil
	}
	keys := make([]string, 0, len(names))
	lowerMap := make(map[string]string, len(names))
	for k, id := range names {
		if k == "" {
			continue
		}
		lk := strings.ToLower(k)
		keys = append(keys, k)
		lowerMap[lk] = id
	}
	sort.Slice(keys, func(i, j int) bool { return len([]rune(keys[i])) > len([]rune(keys[j])) })

	users := make(map[string]bool)
	replaceSeg := func(seg string) string {
		runes := []rune(seg)
		var out strings.Builder
		i := 0
		for i < len(runes) {
			if runes[i] == '@' && (i == 0 || !isASCIIWordOrDot(runes[i-1])) {
				matched := false
				for _, name := range keys {
					nr := []rune(name)
					if i+1+len(nr) > len(runes) {
						continue
					}
					if i+1+len(nr) < len(runes) && isASCIIWord(runes[i+1+len(nr)]) {
						continue
					}
					if strings.EqualFold(string(runes[i+1:i+1+len(nr)]), name) {
						id := lowerMap[strings.ToLower(name)]
						if id != "" {
							users[id] = true
							out.WriteString("<@" + id + ">")
						} else {
							out.WriteString(string(runes[i : i+1+len(nr)]))
						}
						i += 1 + len(nr)
						matched = true
						break
					}
				}
				if matched {
					continue
				}
			}
			out.WriteRune(runes[i])
			i++
		}
		return out.String()
	}

	locs := reKeptAsIs.FindAllStringIndex(text, -1)
	var b strings.Builder
	pos := 0
	for _, loc := range locs {
		if loc[0] > pos {
			b.WriteString(replaceSeg(text[pos:loc[0]]))
		}
		b.WriteString(text[loc[0]:loc[1]])
		pos = loc[1]
	}
	if pos < len(text) {
		b.WriteString(replaceSeg(text[pos:]))
	}
	out := truncateDiscord(b.String())
	var ids []string
	for id := range users {
		if strings.Contains(out, "<@"+id+">") {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	return out, ids
}

func truncateDiscord(s string) string {
	runes := []rune(s)
	if len(runes) <= MaxBridgeText {
		return s
	}
	cut := MaxBridgeText - 1
	sub := string(runes[:cut])
	if open := strings.LastIndex(sub, "<@"); open >= 0 && !strings.Contains(sub[open:], ">") {
		sub = sub[:open]
	}
	return strings.TrimRightFunc(sub, unicode.IsSpace) + "…"
}

var acceptedPictureTypes = map[string]bool{
	"image/webp": true, "image/png": true, "image/jpeg": true, "image/gif": true, "image/avif": true,
}

func PicturesOf(attachments []IncomingPicture) []IncomingPicture {
	var out []IncomingPicture
	for _, a := range attachments {
		ct := strings.TrimSpace(strings.Split(a.ContentType, ";")[0])
		if acceptedPictureTypes[ct] {
			out = append(out, IncomingPicture{URL: a.URL, ContentType: ct})
		}
	}
	return out
}

// Readable replaces `<@id>` mentions with `@Name` and prefixes reply target (`bridges/discord.ts`).
func Readable(content string, mentions map[string]string, refAuthorName string, refIsWebhook bool) string {
	text := content
	for id, name := range mentions {
		if name == "" {
			name = "someone"
		}
		text = strings.ReplaceAll(text, "<@"+id+">", "@"+name)
		text = strings.ReplaceAll(text, "<@!"+id+">", "@"+name)
	}
	if refAuthorName == "" || strings.TrimSpace(text) == "" {
		return text
	}
	if refIsWebhook {
		refAuthorName = strings.ReplaceAll(refAuthorName, "\u200d", "")
	}
	tag := "@" + refAuthorName
	if strings.HasPrefix(strings.ToLower(text), strings.ToLower(tag)) {
		rest := text[len(tag):]
		if rest == "" || !isASCIIWord(rune(rest[0])) {
			return text
		}
	}
	return tag + " " + text
}

// WorldOnGitHub mirrors `worldOnGitHub` & `rawUrl` in `bridges/pictures.ts`.
type WorldOnGitHub struct {
	Repo   string
	Commit string
	Root   string
}

func RawGitHubURL(w WorldOnGitHub, file string) string {
	rel, err := filepath.Rel(w.Root, file)
	if err != nil || rel == "" || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return ""
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s", w.Repo, w.Commit, strings.Join(parts, "/"))
}

func LookupWorldOnGitHub(worldDir string) (WorldOnGitHub, bool) {
	gb, ok := world.FindGit(worldDir)
	if !ok {
		return WorldOnGitHub{}, false
	}
	origin := world.OriginOf(gb, worldDir)
	repo := world.GithubRepo(origin)
	if repo == "" {
		return WorldOnGitHub{}, false
	}
	commit := world.CommitOf(gb, worldDir, "play")
	if commit == "" {
		commit = world.CommitOf(gb, worldDir, "HEAD")
	}
	if commit == "" {
		return WorldOnGitHub{}, false
	}
	return WorldOnGitHub{Repo: repo, Commit: commit, Root: worldDir}, true
}

// BridgeTransport abstracts Discord or a test fake.
type BridgeTransport interface {
	Post(channelID string, line OutgoingLine) error
	Remove(channelID, messageID string) error
	MarkUndelivered(line IncomingLine, reason string)
	Check(channelID string) ChannelCheck
}

type BridgeDeps struct {
	ChatExists      func(chatID string) bool
	PersonOf        func(accountID string) *LinkedPerson
	PostAsCharacter func(chatID string, linked LinkedPerson, text, requestID string, pic *IncomingPicture) (msgID string, err error)
	PostAsGuest     func(chatID, guestID, guestName, text, requestID string, pic *IncomingPicture) error
	LinkAccount     func(person string, acc PlatformAccount) bool
	Warn            func(msg string)
}

type linkCode struct {
	person string
	until  time.Time
}

// TypingTransport is an optional extension of BridgeTransport that supports typing indicators.
type TypingTransport interface {
	SendTyping(channelID string)
}

type chatTypists struct {
	channelID string
	who       map[string]time.Time // actorID -> expiry (zero = until explicit StopTyping)
	stop      chan struct{}
}

type cachedCheck struct {
	res ChannelCheck
	at  time.Time
}

type channelQueue struct {
	ch      chan func()
	wg      sync.WaitGroup
	pending int
}

type pendingPost struct {
	done chan struct{}
	ok   bool
}

// CoreBridge mirrors the platform-agnostic state machine in `bridges/bridge.ts`.
type CoreBridge struct {
	mu        sync.Mutex
	deps      BridgeDeps
	transport BridgeTransport
	links     map[string]BridgeLink // chatID -> link
	codes     map[string]linkCode
	postings  map[string]*pendingPost
	posted    map[string]bool
	postedOrd []string
	notes     map[string]string
	checks    map[string]cachedCheck
	queues    map[string]*channelQueue
	typists   map[string]*chatTypists
}

func NewCoreBridge(deps BridgeDeps) *CoreBridge {
	return &CoreBridge{
		deps:     deps,
		links:    make(map[string]BridgeLink),
		codes:    make(map[string]linkCode),
		postings: make(map[string]*pendingPost),
		posted:   make(map[string]bool),
		notes:    make(map[string]string),
		checks:   make(map[string]cachedCheck),
		queues:   make(map[string]*channelQueue),
		typists:  make(map[string]*chatTypists),
	}
}

func (b *CoreBridge) SetTransport(t BridgeTransport) {
	b.mu.Lock()
	b.transport = t
	b.mu.Unlock()
}

func (b *CoreBridge) SetLinks(links map[string]BridgeLink) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for cid := range b.notes {
		if links[cid].ChannelID != b.links[cid].ChannelID {
			delete(b.notes, cid)
		}
	}
	for cid := range b.checks {
		if links[cid].ChannelID != b.links[cid].ChannelID {
			delete(b.checks, cid)
		}
	}
	for cid, ct := range b.typists {
		if links[cid].ChannelID != ct.channelID {
			close(ct.stop)
			delete(b.typists, cid)
		}
	}
	b.links = make(map[string]BridgeLink, len(links))
	for k, v := range links {
		b.links[k] = v
	}
}

// CheckCached returns a cached ChannelCheck within maxAge (`checkLinks(maxAgeMs)` in `bridges/bridge.ts`).
func (b *CoreBridge) CheckCached(chatID, channelID string, maxAge time.Duration) ChannelCheck {
	b.mu.Lock()
	tr := b.transport
	if maxAge > 0 {
		if c, ok := b.checks[chatID]; ok && time.Since(c.at) < maxAge {
			b.mu.Unlock()
			return c.res
		}
	}
	b.mu.Unlock()
	if tr == nil {
		return ChannelCheck{Problem: "Bot is not connected."}
	}
	res := tr.Check(channelID)
	b.mu.Lock()
	b.checks[chatID] = cachedCheck{res: res, at: time.Now()}
	b.mu.Unlock()
	return res
}

// Typing starts or refreshes an 8-second typing keep-alive loop for a linked chat (`bridges/bridge.ts:795-830`).
func (b *CoreBridge) Typing(chatID, actorID string, ttl time.Duration) {
	if chatID == "" || actorID == "" {
		return
	}
	b.mu.Lock()
	lk, linked := b.links[chatID]
	tr := b.transport
	if !linked || lk.ChannelID == "" || tr == nil {
		b.mu.Unlock()
		return
	}
	tt, ok := tr.(TypingTransport)
	if !ok {
		b.mu.Unlock()
		return
	}
	exp := time.Time{}
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}
	if ct, exists := b.typists[chatID]; exists {
		ct.who[actorID] = exp
		b.mu.Unlock()
		return
	}
	ct := &chatTypists{
		channelID: lk.ChannelID,
		who:       map[string]time.Time{actorID: exp},
		stop:      make(chan struct{}),
	}
	b.typists[chatID] = ct
	b.mu.Unlock()

	go func() {
		tt.SendTyping(ct.channelID)
		tk := time.NewTicker(TypingEvery)
		defer tk.Stop()
		for {
			select {
			case <-ct.stop:
				return
			case <-tk.C:
				now := time.Now()
				b.mu.Lock()
				for id, until := range ct.who {
					if !until.IsZero() && now.After(until) {
						delete(ct.who, id)
					}
				}
				empty := len(ct.who) == 0
				if empty && b.typists[chatID] == ct {
					delete(b.typists, chatID)
				}
				curTr := b.transport
				b.mu.Unlock()
				if empty {
					return
				}
				if curTT, ok := curTr.(TypingTransport); ok {
					curTT.SendTyping(ct.channelID)
				}
			}
		}
	}()
}

// StopTyping removes actorID from a linked chat's typing indicator loop, stopping it when empty.
func (b *CoreBridge) StopTyping(chatID, actorID string) {
	if chatID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	ct, exists := b.typists[chatID]
	if !exists {
		return
	}
	if actorID == "" {
		close(ct.stop)
		delete(b.typists, chatID)
		return
	}
	delete(ct.who, actorID)
	if len(ct.who) == 0 {
		close(ct.stop)
		delete(b.typists, chatID)
	}
}

func (b *CoreBridge) enqueue(channelID string, fn func()) {
	b.mu.Lock()
	q, ok := b.queues[channelID]
	if !ok {
		q = &channelQueue{ch: make(chan func(), 128)}
		b.queues[channelID] = q
		go func(chID string, cq *channelQueue) {
			for job := range cq.ch {
				job()
				cq.wg.Done()
				b.mu.Lock()
				cq.pending--
				if cq.pending == 0 {
					if b.queues[chID] == cq {
						delete(b.queues, chID)
					}
					close(cq.ch)
					b.mu.Unlock()
					return
				}
				b.mu.Unlock()
			}
		}(channelID, q)
	}
	q.pending++
	q.wg.Add(1)
	b.mu.Unlock()
	q.ch <- fn
}

// AwaitPosted waits for the specified queued delivery IDs and returns true only if none failed.
func (b *CoreBridge) AwaitPosted(ids ...string) bool {
	if len(ids) == 0 {
		b.Settled()
		return true
	}
	allOK := true
	for _, id := range ids {
		if id == "" {
			continue
		}
		b.mu.Lock()
		p, ok := b.postings[id]
		b.mu.Unlock()
		if !ok {
			continue
		}
		<-p.done
		if !p.ok {
			allOK = false
		}
		b.mu.Lock()
		if b.postings[id] == p {
			delete(b.postings, id)
		}
		b.mu.Unlock()
	}
	return allOK
}

// Settled waits for all queued outgoing posts across all channels to finish (`bridges/bridge.ts:833`).
func (b *CoreBridge) Settled() {
	b.mu.Lock()
	qs := make([]*channelQueue, 0, len(b.queues))
	for _, q := range b.queues {
		qs = append(qs, q)
	}
	b.mu.Unlock()
	for _, q := range qs {
		q.wg.Wait()
	}
}

func (b *CoreBridge) NoteOf(chatID string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.notes[chatID]
}

// MakeCode creates a 6-char unambiguous link code valid for 10 minutes.
func (b *CoreBridge) MakeCode(person string, now time.Time) (string, time.Time) {
	const letters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b.mu.Lock()
	defer b.mu.Unlock()
	for c, e := range b.codes {
		if e.person == person || e.until.Before(now) {
			delete(b.codes, c)
		}
	}
	var code string
	for {
		buf := make([]byte, 6)
		_, _ = rand.Read(buf)
		out := make([]byte, 6)
		for i, by := range buf {
			out[i] = letters[int(by)%len(letters)]
		}
		code = string(out)
		if _, exists := b.codes[code]; !exists {
			break
		}
	}
	until := now.Add(10 * time.Minute)
	b.codes[code] = linkCode{person: person, until: until}
	return code, until
}

func (b *CoreBridge) Redeem(code string, acc PlatformAccount, now time.Time) string {
	key := strings.ToUpper(strings.TrimSpace(code))
	b.mu.Lock()
	entry, ok := b.codes[key]
	if !ok || entry.until.Before(now) {
		delete(b.codes, key)
		b.mu.Unlock()
		return "That code isn't one Kazusa made, or it's over ten minutes old. Make a new one under Settings, Chat apps."
	}
	delete(b.codes, key)
	b.mu.Unlock()
	if b.deps.LinkAccount == nil || !b.deps.LinkAccount(entry.person, acc) {
		return "You can't play in this world any more, so your account wasn't linked."
	}
	return "Linked. What you write in a linked channel is now said by whoever you play in Kazusa."
}

// Incoming routes a platform line to a linked group or direct chat (`incoming` in `bridge.ts`).
func (b *CoreBridge) Incoming(line IncomingLine) {
	b.mu.Lock()
	chatID := ""
	for cid, lk := range b.links {
		if lk.ChannelID == line.ChannelID {
			chatID = cid
			break
		}
	}
	tr := b.transport
	b.mu.Unlock()
	text := strings.TrimSpace(line.Text)
	if chatID == "" || (text == "" && len(line.Pictures) == 0) {
		return
	}
	if b.deps.ChatExists != nil && !b.deps.ChatExists(chatID) {
		return
	}
	var linked *LinkedPerson
	if b.deps.PersonOf != nil {
		linked = b.deps.PersonOf(line.AuthorID)
	}
	pics := line.Pictures
	if len(pics) > 4 {
		pics = pics[:4]
	}
	if linked != nil {
		if linked.ActorID == "" {
			if tr != nil {
				tr.MarkUndelivered(line, WatchingMsg)
			}
			return
		}
		var postedIDs []string
		if b.deps.PostAsCharacter != nil {
			postedParts := 0
			if len(pics) > 0 {
				for i := range pics {
					reqID := fmt.Sprintf("discord:%s:p%d", line.MessageID, i)
					mid, err := b.deps.PostAsCharacter(chatID, *linked, "", reqID, &pics[i])
					if err != nil {
						if tr != nil {
							msg := PictureUnseenMsg
							if postedParts > 0 {
								msg = PartlySaidMsg
							}
							tr.MarkUndelivered(line, msg)
						}
						return
					}
					if mid != "" {
						postedIDs = append(postedIDs, mid)
					}
					postedParts++
				}
				if text != "" {
					mid, err := b.deps.PostAsCharacter(chatID, *linked, text, "discord:"+line.MessageID, nil)
					if err != nil {
						if tr != nil {
							msg := PartlySaidMsg
							if postedParts == 0 {
								msg = PictureUnseenMsg
							}
							tr.MarkUndelivered(line, msg)
						}
						return
					}
					if mid != "" {
						postedIDs = append(postedIDs, mid)
					}
				}
			} else {
				mid, err := b.deps.PostAsCharacter(chatID, *linked, text, "discord:"+line.MessageID, nil)
				if err != nil {
					if tr != nil {
						tr.MarkUndelivered(line, "Could not deliver that message right now.")
					}
					return
				}
				if mid != "" {
					postedIDs = append(postedIDs, mid)
				}
			}
		}
		// Only remove the original Discord message when every queued repost actually succeeded (`bridges/bridge.ts:336`).
		if !b.AwaitPosted(postedIDs...) {
			return
		}
		if tr != nil {
			err := tr.Remove(line.ChannelID, line.MessageID)
			if errors.Is(err, ErrMissingPermission) {
				b.mu.Lock()
				b.notes[chatID] = NoManageMessages
				b.mu.Unlock()
			} else if err == nil {
				b.mu.Lock()
				delete(b.notes, chatID)
				b.mu.Unlock()
			}
		}
		return
	}
	if !strings.HasPrefix(chatID, "group:") {
		if tr != nil {
			tr.MarkUndelivered(line, "")
		}
		return
	}
	if b.deps.PostAsGuest != nil {
		oneLine := strings.ReplaceAll(strings.TrimSpace(reWhitespace.ReplaceAllString(text, " ")), "\n", " ")
		gID := GuestID("discord", line.AuthorID)
		gName := GuestName(line.Author)
		if len(pics) > 0 {
			postedParts := 0
			for i := range pics {
				if err := b.deps.PostAsGuest(chatID, gID, gName, "", fmt.Sprintf("discord:%s:p%d", line.MessageID, i), &pics[i]); err != nil {
					if tr != nil {
						msg := PictureUnseenMsg
						if postedParts > 0 {
							msg = PartlySaidMsg
						}
						tr.MarkUndelivered(line, msg)
					}
					return
				}
				postedParts++
			}
			if oneLine != "" {
				if err := b.deps.PostAsGuest(chatID, gID, gName, oneLine, "discord:"+line.MessageID, nil); err != nil && tr != nil {
					tr.MarkUndelivered(line, PartlySaidMsg)
				}
			}
		} else if err := b.deps.PostAsGuest(chatID, gID, gName, oneLine, "discord:"+line.MessageID, nil); err != nil && tr != nil {
			tr.MarkUndelivered(line, err.Error())
		}
	}
}

// MarkOutgoingDedup records a delivery id to prevent double-posting across restarts/listeners.
func (b *CoreBridge) MarkOutgoingDedup(deliveryID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.posted[deliveryID] {
		return false
	}
	b.posted[deliveryID] = true
	b.postedOrd = append(b.postedOrd, deliveryID)
	if len(b.postedOrd) > MaxPostedDedup {
		oldest := b.postedOrd[0]
		b.postedOrd = b.postedOrd[1:]
		delete(b.posted, oldest)
	}
	return true
}

// Outgoing forwards an in-world message to its linked external bridge channel in per-channel FIFO order.
func (b *CoreBridge) Outgoing(chatID, deliveryID string, line OutgoingLine) {
	if chatID == "" || (strings.TrimSpace(line.Text) == "" && line.File == nil) {
		return
	}
	b.mu.Lock()
	lk, ok := b.links[chatID]
	tr := b.transport
	warn := b.deps.Warn
	b.mu.Unlock()
	if !ok || lk.ChannelID == "" || tr == nil {
		return
	}
	if deliveryID != "" && !b.MarkOutgoingDedup(deliveryID) {
		return
	}
	chID := lk.ChannelID
	var pp *pendingPost
	if deliveryID != "" {
		pp = &pendingPost{done: make(chan struct{})}
		b.mu.Lock()
		b.postings[deliveryID] = pp
		b.mu.Unlock()
	}
	b.enqueue(chID, func() {
		okPost := false
		defer func() {
			if pp != nil {
				pp.ok = okPost
				close(pp.done)
			}
		}()
		b.mu.Lock()
		curLk, curOK := b.links[chatID]
		curTr := b.transport
		b.mu.Unlock()
		if !curOK || curLk.ChannelID != chID || curTr != tr {
			return
		}
		if err := curTr.Post(chID, line); err != nil {
			if warn != nil {
				warn(fmt.Sprintf("bridge post to %s failed: %v", chID, err))
			}
			return
		}
		okPost = true
	})
}
