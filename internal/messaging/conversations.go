package messaging

import (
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
	reLaterTag      = regexp.MustCompile(`(\S)\s*(\[(?:face=[^\][]+|voice(?:=[^\][]*)?)\])`)
	reActionWhole   = regexp.MustCompile(`(?s)^\*([^\s*].*[^\s*]|[^\s*])\*$`)
	reAsterisked    = regexp.MustCompile(`\*{1,2}([^\s*][^*\n]*?[^\s*]|[^\s*])\*{1,2}`)
	reSoundMade     = regexp.MustCompile(`(?i)\b(?:(?:sigh|gasp|pant|laugh|yawn|sniff|cough|groan|hum|giggle|chuckle|snicker|cackle|sob|cry|weep|whisper|mutter|mumble|whimper|shudder|shiver|smile|grin|smirk|blush|frown|pout|nod|shake|shrug|wave|wink|blink|stare|glare|flinch|freeze|pause|hesitate|stretch|rub|scratch|tap|clap|snap|clear)(?:s|ed|ing|es)?|humm(?:ed|ing)|laughter|giggly|breathy|(?:giggl|chuckl|sniffl|breath)(?:es?|ed|ing)|breaths?|breathless(?:ly)?|footsteps?)\b|(?:ため息|溜息|笑[いっう]|くすくす|ふふ|はぁ|はあ|あっ|うっ|咳|くしゃみ|あくび|涙|泣[きくい]|頷[きく]|苦笑|微笑|照れ|赤面|震え|息切れ|深呼吸|小声|囁|つぶや|呟)`)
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

func FaceLines(line string) []string {
	split := reLaterTag.ReplaceAllString(line, "$1\n$2")
	return strings.Split(split, "\n")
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

func isVoiceEmoji(r rune) bool {
	// Match EMOJIS in kazusa-ref `messaging/conversations.ts`: strip Extended_Pictographic emojis
	// while preserving musical/heart text symbols (`♪`, `♫`, `♡`, `♥`, `☆`, `★`).
	switch r {
	case 0x266A, 0x266B, 0x266C, 0x2669, 0x2661, 0x2665, 0x2605, 0x2606:
		return false
	}
	return (r >= 0x1F300 && r <= 0x1FAFF) ||
		(r >= 0x2600 && r <= 0x27BF) ||
		r == 0xFE0F || r == 0x200D || r == 0x20E3
}

func endsWithWordChar(s string) bool {
	s = strings.TrimRightFunc(s, unicode.IsSpace)
	if s == "" {
		return false
	}
	runes := []rune(s)
	last := runes[len(runes)-1]
	return unicode.IsLetter(last) || unicode.IsNumber(last)
}

func startsWithLowerOrDigit(s string) bool {
	s = strings.TrimLeftFunc(s, unicode.IsSpace)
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
	res := b.String()
	var cleaned strings.Builder
	cleaned.Grow(len(res))
	for _, r := range res {
		if isVoiceEmoji(r) {
			continue
		}
		cleaned.WriteRune(r)
	}
	res = reEllipsisPair.ReplaceAllString(cleaned.String(), "$1")
	res = reDoubleSpace.ReplaceAllString(res, " ")
	res = strings.TrimSpace(res)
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
	b, _ := json.Marshal(parts)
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
	if idx := strings.Index(sessionKey, ":chat:"); idx >= 0 {
		return sessionKey[idx+1:]
	}
	return sessionKey
}

func HuddleAddress(chatID string) string {
	return "chat:huddle:" + strings.TrimPrefix(chatID, "huddle:")
}

// ConversationID yields deterministic chat IDs for DMs, groups, and location huddles.
func ConversationID(kind string, participants []string) string {
	cp := append([]string(nil), participants...)
	sort.Strings(cp)
	return fmt.Sprintf("chat:%s:%s", kind, strings.Join(cp, "+"))
}
