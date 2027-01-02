package messaging

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

const (
	MaxSoundLen  = 40
	MaxLineChars = 4000
	MaxBubbles   = 32
	chatIDChars  = "0123456789abcdefghijklmnopqrstuvwxyz"
)

var (
	reAgentID       = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	reParticipantID = regexp.MustCompile(`^(?:user:|guest:)?[a-z0-9][a-z0-9_-]*$`)
	reChatSession   = regexp.MustCompile(`^(?:agent:((?:user:)?[a-z0-9][a-z0-9_-]*):)?chat:(direct|group|huddle):((?:user:)?[a-z0-9][a-z0-9_-]*)$`)
	reFaceTag       = regexp.MustCompile(`^\[face=([^\][]+)\]\s*`)
	reFaceOnly      = regexp.MustCompile(`^\[face=[^\][]+\]$`)
	reStickerOnly   = regexp.MustCompile(`^\[sticker=([^\][]+)\]$`)
	reVoiceTag      = regexp.MustCompile(`^\[voice(?:=([^\][]*))?\]\s*`)
	reVoiceOnly     = regexp.MustCompile(`^\[voice(?:=[^\][]*)?\]$`)
	reVoicesAll     = regexp.MustCompile(`\[voice(?:=[^\][]*)?\]\s*`)
	reOwnTag        = regexp.MustCompile(`^\[(?:face=|sticker=|voice[=\]])`)
	reLaterTag      = regexp.MustCompile(`^\[(?:face=[^\][]+|voice(?:=[^\][]*)?)\]`)
	reChatPrefix    = regexp.MustCompile(`^agent:(?:user:)?[a-z0-9][a-z0-9_-]*:chat:`)
	reActionWhole   = regexp.MustCompile(`(?s)^\*(?P<body>[^\s*](?:.*[^\s*])?)\*$`)
	reAsterisked    = regexp.MustCompile(`\*{1,2}([^\s*][^*\n]*?[^\s*]|[^\s*])\*{1,2}`)
	reSoundMade     = regexp.MustCompile(`(?i)\b(?:(?:sigh|gasp|pant|laugh|yawn|sniff|cough|groan|hum)(?:s|ed|ing)?|humm(?:ed|ing)|laughter|giggly|breathy|(?:giggl|chuckl|sniffl|breath)(?:es?|ed|ing)|breaths?|breathless(?:ly)?|footsteps?)\b|^(?:ため息|溜息|笑い?|泣く?|咳|あくび|深呼吸|足音|叹气|嘆氣|한숨|웃음|하품|기침)$`)
	reQuotedBubble  = regexp.MustCompile(`^\s*["“]([^"“”]+)["”]\s*$`)
	reStickerStart  = regexp.MustCompile(`^(\[sticker=[^\][]+\])\s*(\S[\s\S]*)$`)
	reStickerEnd    = regexp.MustCompile(`^([\s\S]*\S)\s*(\[sticker=[^\][]+\])$`)
	reEllipsisPair  = regexp.MustCompile(`(\.{3}|…)\s*(?:\.{3}|…)`)
	reDoubleSpace   = regexp.MustCompile(`[ \t]{2,}`)
	reNormHyphen    = regexp.MustCompile(`[\s_]+`)
)

func IsValidAgentID(id string) bool       { return len(id) <= 128 && reAgentID.MatchString(id) }
func IsValidParticipantID(id string) bool { return len(id) <= 128 && reParticipantID.MatchString(id) }
func IsValidChatSession(s string) bool    { return len(s) <= 512 && reChatSession.MatchString(s) }

func Lines(text string) []string {
	raw := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []string
	for _, l := range raw {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

func TidyBubble(line string) string {
	if m := reQuotedBubble.FindStringSubmatch(line); len(m) > 1 {
		return m[1]
	}
	return line
}

// FaceLines splits a line at `[face=<mood>]` / `[voice=<sound>]` tags appearing after non-whitespace,
// matching `faceLines` in kazusa-ref `messaging/conversations.ts:365-375` without splitting existing newlines.
func FaceLines(line string) []string {
	var out []string
	start := 0
	seenNonSpace := false
	for i := 0; i < len(line); {
		if line[i] == '[' && seenNonSpace {
			if m := reLaterTag.FindStringIndex(line[i:]); m != nil && m[0] == 0 {
				// Trim trailing whitespace before the tag (matching `\s*(?=...)`).
				end := i
				for end > start {
					r := rune(line[end-1])
					if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
						end--
					} else {
						break
					}
				}
				if end > start {
					out = append(out, line[start:end])
				}
				start = i
				seenNonSpace = true
				i += m[1]
				continue
			}
		}
		if line[i] < 0x80 {
			if !unicode.IsSpace(rune(line[i])) {
				seenNonSpace = true
			}
			i++
		} else {
			r, sz := rune(0), 1
			for _, rr := range line[i:] {
				r = rr
				break
			}
			sz = len(string(r))
			if !unicode.IsSpace(r) {
				seenNonSpace = true
			}
			i += sz
		}
	}
	out = append(out, line[start:])
	return out
}

func StickerBubbles(line string) []string {
	trimmed := strings.TrimSpace(line)
	if m := reStickerStart.FindStringSubmatch(trimmed); len(m) == 3 {
		return append([]string{m[1]}, StickerBubbles(m[2])...)
	}
	if m := reStickerEnd.FindStringSubmatch(trimmed); len(m) == 3 {
		return append(StickerBubbles(m[1]), m[2])
	}
	return []string{line}
}

func TidyBubbles(lines []string, aloud bool) []string {
	var out []string
	tag := ""
	for _, raw := range lines {
		l := raw
		if aloud {
			l = reVoicesAll.ReplaceAllString(l, "")
		}
		l = TidyBubble(l)
		for _, fl := range FaceLines(l) {
			for _, sl := range StickerBubbles(fl) {
				whole := strings.TrimSpace(sl)
				if reFaceOnly.MatchString(whole) {
					if aloud {
						tag = whole
					}
					continue
				}
				if reVoiceOnly.MatchString(whole) {
					tag = whole
					continue
				}
				if whole == "" {
					continue
				}
				words := whole
				if !aloud && tag != "" {
					words = reFaceTag.ReplaceAllString(whole, "")
				}
				if tag != "" && !reOwnTag.MatchString(words) {
					out = append(out, tag+" "+words)
				} else {
					out = append(out, sl)
				}
				tag = ""
			}
		}
	}
	return out
}

func isEmojiPresentationRune(r rune) bool {
	return (r >= 0x1F004 && r <= 0x1F004) ||
		r == 0x1F0CF ||
		(r >= 0x1F18E && r <= 0x1F18E) ||
		(r >= 0x1F191 && r <= 0x1F19A) ||
		(r >= 0x1F201 && r <= 0x1F251) ||
		(r >= 0x1F300 && r <= 0x1FAFF) ||
		r == 0x231A || r == 0x231B ||
		(r >= 0x23E9 && r <= 0x23F3) ||
		(r >= 0x23F8 && r <= 0x23FA) ||
		r == 0x25FD || r == 0x25FE ||
		r == 0x2614 || r == 0x2615 ||
		(r >= 0x2648 && r <= 0x2653) ||
		r == 0x267F || r == 0x2693 || r == 0x26A1 ||
		r == 0x26AA || r == 0x26AB ||
		r == 0x26BD || r == 0x26BE ||
		r == 0x26C4 || r == 0x26C5 ||
		r == 0x26CE || r == 0x26D4 ||
		r == 0x26EA || r == 0x26F2 || r == 0x26F3 ||
		r == 0x26F5 || r == 0x26FA || r == 0x26FD ||
		r == 0x2705 || r == 0x270A || r == 0x270B ||
		r == 0x2728 || r == 0x274C || r == 0x274E ||
		(r >= 0x2753 && r <= 0x2755) || r == 0x2757 ||
		(r >= 0x2795 && r <= 0x2797) ||
		r == 0x27B0 || r == 0x27BF ||
		r == 0x2B1B || r == 0x2B1C || r == 0x2B50 || r == 0x2B55
}

func isTextPictographicCandidate(r rune) bool {
	if isEmojiPresentationRune(r) {
		return true
	}
	// Preserve symbols like ♪, ♫, ♡, ♥, ☆, ★, ✓, ✦, ✿, ♂, ♀ unless followed by FE0F/ZWJ/modifier.
	return (r >= 0x2600 && r <= 0x27BF) ||
		(r >= 0x25AA && r <= 0x25FE) ||
		r == 0x2934 || r == 0x2935 ||
		(r >= 0x2B05 && r <= 0x2B07) ||
		r == 0x3030 || r == 0x303D || r == 0x3297 || r == 0x3299 ||
		(r >= 0x1F170 && r <= 0x1F18D)
}

func isEmojiJoinTail(r rune) bool {
	return r == 0xFE0F || r == 0x200D ||
		(r >= 0x1F3FB && r <= 0x1F3FF) ||
		(r >= 0xE0020 && r <= 0xE007F)
}

func isRegionalOrModifier(r rune) bool {
	return (r >= 0x1F1E6 && r <= 0x1F1FF) || (r >= 0x1F3FB && r <= 0x1F3FF)
}

func consumeSingleEmoji(rs []rune, i int) int {
	n := len(rs)
	if i >= n {
		return i
	}
	r := rs[i]
	// Keycap combining mark (optionally preceded by FE0F).
	if r == 0x20E3 {
		return i + 1
	}
	if r == 0xFE0F && i+1 < n && rs[i+1] == 0x20E3 {
		return i + 2
	}
	if isRegionalOrModifier(r) {
		return i + 1
	}
	drawAsEmoji := isEmojiPresentationRune(r) || (isTextPictographicCandidate(r) && i+1 < n && isEmojiJoinTail(rs[i+1]))
	if !drawAsEmoji {
		return i
	}
	j := i + 1
	for j < n && (rs[j] == 0xFE0F || (rs[j] >= 0x1F3FB && rs[j] <= 0x1F3FF) || (rs[j] >= 0xE0020 && rs[j] <= 0xE007F)) {
		j++
	}
	for j+1 < n && rs[j] == 0x200D && isTextPictographicCandidate(rs[j+1]) {
		j += 2
		for j < n && (rs[j] == 0xFE0F || (rs[j] >= 0x1F3FB && rs[j] <= 0x1F3FF) || (rs[j] >= 0xE0020 && rs[j] <= 0xE007F)) {
			j++
		}
	}
	return j
}

func wordsOverAfterEmoji(rs []rune, idx int) bool {
	for idx < len(rs) && (rs[idx] == ' ' || rs[idx] == '\t') {
		idx++
	}
	if idx >= len(rs) {
		return true
	}
	switch rs[idx] {
	case '!', '?', '.', ',', '…', '。', '、', '！', '？':
		return true
	}
	return false
}

func stripVoiceEmojis(s string) string {
	rs := []rune(s)
	var out []rune
	n := len(rs)
	for i := 0; i < n; {
		// Check for a run of `[ \t]*EMOJI`.
		spEnd := i
		for spEnd < n && (rs[spEnd] == ' ' || rs[spEnd] == '\t') {
			spEnd++
		}
		if end := consumeSingleEmoji(rs, spEnd); end > spEnd {
			rowEnd := end
			for {
				ns := rowEnd
				for ns < n && (rs[ns] == ' ' || rs[ns] == '\t') {
					ns++
				}
				ne := consumeSingleEmoji(rs, ns)
				if ne > ns {
					rowEnd = ne
					continue
				}
				break
			}
			if !wordsOverAfterEmoji(rs, rowEnd) {
				// Keep spaces from the row, strip only emojis (`EMOJIS` pass).
				for k := i; k < rowEnd; {
					if ke := consumeSingleEmoji(rs, k); ke > k {
						k = ke
						continue
					}
					out = append(out, rs[k])
					k++
				}
			}
			i = rowEnd
			continue
		}
		out = append(out, rs[i])
		i++
	}
	return string(out)
}

// utf16Len returns JavaScript `string.length` (UTF-16 code units).
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// truncateUTF16 truncates s without exceeding maxUnits UTF-16 code units or splitting a rune.
func truncateUTF16(s string, maxUnits int) string {
	if utf16Len(s) <= maxUnits {
		return s
	}
	units := 0
	for i, r := range s {
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if units+w > maxUnits {
			return s[:i]
		}
		units += w
	}
	return s
}

func isJSSpace(r rune) bool {
	return unicode.IsSpace(r) || r == 0xFEFF
}

func trimJS(s string) string {
	return strings.TrimFunc(s, isJSSpace)
}

func endsWithWordChar(s string) bool {
	s = strings.TrimRightFunc(s, isJSSpace)
	if s == "" {
		return false
	}
	runes := []rune(s)
	last := runes[len(runes)-1]
	return unicode.IsLetter(last) || unicode.IsNumber(last)
}

func startsWithLowerOrDigit(s string) bool {
	s = strings.TrimLeftFunc(s, isJSSpace)
	if s == "" {
		return false
	}
	first := []rune(s)[0]
	return unicode.IsLower(first) || unicode.Is(unicode.Lo, first) || unicode.IsNumber(first)
}

// SpokenWords mirrors `spokenWords` in kazusa-ref `messaging/conversations.ts:280-299`:
// strips standalone stage directions (`*...*`), CJK sound cues, and emoji that TTS should not read aloud,
// while keeping short inline emphasis `*word*` / `**word**`.
func SpokenWords(text string) string {
	var b strings.Builder
	b.Grow(len(text))
	lastIdx := 0
	for _, loc := range reAsterisked.FindAllStringIndex(text, -1) {
		b.WriteString(text[lastIdx:loc[0]])
		all := text[loc[0]:loc[1]]
		inner := strings.Trim(all, "*")
		before := text[:loc[0]]
		after := text[loc[1]:]
		alone := !endsWithWordChar(before) && !startsWithLowerOrDigit(after)
		if !alone && !reSoundMade.MatchString(inner) && len(strings.Fields(inner)) <= 2 {
			b.WriteString(inner)
		}
		lastIdx = loc[1]
	}
	b.WriteString(text[lastIdx:])
	res := stripVoiceEmojis(b.String())
	res = reEllipsisPair.ReplaceAllString(res, "$1")
	res = reDoubleSpace.ReplaceAllString(res, " ")
	res = trimJS(res)
	for _, r := range res {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return res
		}
	}
	return ""
}

type WrittenBubble struct {
	Text    string `json:"text"`
	Type    string `json:"type"` // "speech" | "action" | "sticker" | "voice"
	Face    string `json:"face,omitempty"`
	Sticker string `json:"sticker,omitempty"`
	Sound   string `json:"sound,omitempty"`
}

func normTagName(v string) string {
	return reNormHyphen.ReplaceAllString(strings.ToLower(strings.TrimSpace(v)), "-")
}

// Written mirrors `written` in kazusa-ref `messaging/conversations.ts`.
func Written(line string, moods []string, aloud bool) WrittenBubble {
	whole := strings.TrimSpace(line)
	if m := reStickerOnly.FindStringSubmatch(whole); len(m) > 1 {
		s := normTagName(m[1])
		return WrittenBubble{Type: "sticker", Sticker: s, Text: s}
	}
	if !aloud {
		if m := reVoiceTag.FindStringSubmatch(whole); len(m) > 0 {
			text := whole[len(m[0]):]
			if text == "" {
				return WrittenBubble{Type: "speech", Text: line}
			}
			sound := strings.TrimSpace(m[1])
			if r := []rune(sound); len(r) > MaxSoundLen {
				sound = strings.TrimSpace(string(r[:MaxSoundLen]))
			}
			return WrittenBubble{Type: "voice", Sound: sound, Text: text}
		}
	}
	face := ""
	text := line
	if m := reFaceTag.FindStringSubmatch(whole); len(m) > 1 {
		face = normTagName(m[1])
		text = whole[len(m[0]):]
	}
	if text == "" {
		return WrittenBubble{Type: "speech", Text: line}
	}
	out := WrittenBubble{Type: "speech", Text: text}
	if aloud {
		if m := reActionWhole.FindStringSubmatch(strings.TrimSpace(text)); len(m) > 1 {
			out.Type = "action"
			out.Text = m[1]
		}
	}
	if face != "" {
		for _, allowed := range moods {
			if allowed == face {
				out.Face = face
				break
			}
		}
	}
	return out
}

func ParseWrittenBubble(raw string) WrittenBubble {
	return Written(TidyBubble(raw), nil, true)
}

func ReadAs(msgType, text, stickerName, voiceSound string) string {
	switch msgType {
	case "voice":
		if voiceSound != "" {
			return "[voice=" + voiceSound + "] " + text
		}
		return "[voice] " + text
	case "action":
		return "*" + text + "*"
	case "sticker":
		if stickerName != "" {
			return "[sticker=" + stickerName + "]"
		}
		return "[sticker=" + text + "]"
	case "picture":
		return "[picture: " + text + "]"
	default:
		return text
	}
}

func HeardAs(msgType, text, stickerName, voiceSound, faceSeen string) string {
	line := ReadAs(msgType, text, stickerName, voiceSound)
	if faceSeen != "" {
		return faceSeen + " " + line
	}
	return line
}

func MessagingID(parts []string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(parts)
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func NewChatID() string {
	var b [10]byte
	max := big.NewInt(int64(len(chatIDChars)))
	for i := range b {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			b[i] = chatIDChars[0]
			continue
		}
		b[i] = chatIDChars[n.Int64()]
	}
	return string(b[:])
}

type ParsedChatSession struct {
	Owner         string
	Kind          string
	PeerOrGroupID string
}

func ParseChatSession(sessionKey string) (ParsedChatSession, error) {
	if len(sessionKey) > 512 {
		return ParsedChatSession{}, fmt.Errorf("invalid chat session key: too long")
	}
	m := reChatSession.FindStringSubmatch(sessionKey)
	if len(m) != 4 {
		return ParsedChatSession{}, fmt.Errorf("invalid chat session key: %s", sessionKey)
	}
	return ParsedChatSession{Owner: m[1], Kind: m[2], PeerOrGroupID: m[3]}, nil
}

func OwnChatSession(participantID, sessionKey string) (string, error) {
	p, err := ParseChatSession(sessionKey)
	if err != nil {
		return "", err
	}
	if p.Owner != "" && p.Owner != participantID {
		return "", fmt.Errorf("use your own chat session key")
	}
	if isOutsider(participantID) {
		return fmt.Sprintf("chat:%s:%s", p.Kind, p.PeerOrGroupID), nil
	}
	return fmt.Sprintf("agent:%s:chat:%s:%s", participantID, p.Kind, p.PeerOrGroupID), nil
}

func CanonicalConversationID(participantID, sessionKey string) (string, error) {
	p, err := ParseChatSession(sessionKey)
	if err != nil {
		return "", err
	}
	if p.Owner != "" && p.Owner != participantID {
		return "", fmt.Errorf("use your own chat session key")
	}
	if p.Kind == "direct" {
		pair := []string{participantID, p.PeerOrGroupID}
		sort.Strings(pair)
		return "direct:" + MessagingID(pair), nil
	}
	return p.Kind + ":" + p.PeerOrGroupID, nil
}

func ChatAddress(sessionKey string) string {
	if loc := reChatPrefix.FindStringIndex(sessionKey); loc != nil {
		return sessionKey[loc[1]-len("chat:"):]
	}
	return sessionKey
}

func HuddleAddress(chatID string) string {
	return "chat:huddle:" + strings.TrimPrefix(chatID, "huddle:")
}

// ConversationID yields deterministic canonical chat IDs matching `CanonicalConversationID`.
func ConversationID(kind string, participants []string) string {
	cp := append([]string(nil), participants...)
	sort.Strings(cp)
	if kind == "direct" && len(cp) == 2 {
		return "direct:" + MessagingID(cp)
	}
	return fmt.Sprintf("chat:%s:%s", kind, strings.Join(cp, "+"))
}
