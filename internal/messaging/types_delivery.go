package messaging

import (
	"math"
	"strings"
)

type MessageFace struct {
	Name string `json:"name"`
	Seen string `json:"seen,omitempty"`
}

type MessageSticker struct {
	Name string `json:"name"`
	V    string `json:"v,omitempty"`
	Seen string `json:"seen,omitempty"`
}

type MessageVoice struct {
	Sound string `json:"sound,omitempty"`
}

type SendMessageParams struct {
	RequestID string          `json:"requestId"`
	Text      string          `json:"text"`
	Type      string          `json:"type,omitempty"` // "speech" | "action" | "sticker" | "picture" | "voice"
	Face      *MessageFace    `json:"face,omitempty"`
	Sticker   *MessageSticker `json:"sticker,omitempty"`
	Voice     *MessageVoice   `json:"voice,omitempty"`
	Picture   string          `json:"picture,omitempty"`
}

type MessageCopy struct {
	AgentID    string `json:"agentId"`
	SessionKey string `json:"sessionKey"`
	SessionID  string `json:"sessionId,omitempty"`
	Role       string `json:"role"` // "assistant" | "user"
	MessageID  string `json:"messageId,omitempty"`
	Published  bool   `json:"published,omitempty"`
	Notified   bool   `json:"notified,omitempty"`
	ReadAt     *int64 `json:"readAt,omitempty"`
}

type MessageDelivery struct {
	ID         string            `json:"id"`
	Sequence   int64             `json:"sequence"`
	Sender     string            `json:"sender"`
	SenderName string            `json:"senderName"`
	ChatID     string            `json:"chatId"`
	Audience   []string          `json:"audience"`
	Params     SendMessageParams `json:"params"`
	Timestamp  int64             `json:"timestamp"`
	Copies     []MessageCopy     `json:"copies"`
	ByPlayer   bool              `json:"byPlayer,omitempty"`
	Settled    bool              `json:"settled,omitempty"`
}

type ChatLine struct {
	ID         string `json:"id"`
	SessionKey string `json:"sessionKey"`
	Sender     string `json:"sender"`
	SenderName string `json:"senderName"`
	Timestamp  int64  `json:"timestamp"`
	Text       string `json:"text"`
}

// HeardAsParams renders a message's params as its listener heard/saw them.
func HeardAsParams(p SendMessageParams) string {
	stickerName := ""
	if p.Sticker != nil {
		stickerName = p.Sticker.Name
	}
	voiceSound := ""
	if p.Voice != nil {
		voiceSound = p.Voice.Sound
	}
	faceSeen := ""
	if p.Face != nil {
		faceSeen = p.Face.Seen
	}
	return HeardAs(p.Type, p.Text, stickerName, voiceSound, faceSeen)
}

// DeliveryLineCost estimates tokens for a rendered delivery line using UTF-16 code units (`chunks.ts:39-42`).
func DeliveryLineCost(d MessageDelivery) int {
	heard := HeardAsParams(d.Params)
	return int(math.Ceil(float64(utf16Len(d.Sender)+utf16Len(heard)+9) / 4.0))
}

// DeliveryChunkLine formats one line inside a chunk's text for embedding (`SenderName: heardAs`).
func DeliveryChunkLine(d MessageDelivery) string {
	return d.SenderName + ": " + HeardAsParams(d.Params)
}

// IsDeliverySettled reports whether every copy is written, published, and (for recipients) notified.
func IsDeliverySettled(d MessageDelivery) bool {
	if d.Settled {
		return true
	}
	for _, c := range d.Copies {
		if c.MessageID == "" || !c.Published {
			return false
		}
		if c.Role != "assistant" && !c.Notified {
			return false
		}
	}
	return true
}

// UnreadBy returns recipient agent ids whose copy has no ReadAt timestamp yet.
func UnreadBy(d MessageDelivery) []string {
	var out []string
	for _, c := range d.Copies {
		if c.Role == "user" && c.ReadAt == nil {
			out = append(out, c.AgentID)
		}
	}
	return out
}

// CopyAddress returns a character's default sessionKey address for a chat.
func CopyAddress(agentID, chatID string, audience []string) (string, bool) {
	if !strings.HasPrefix(chatID, "direct:") {
		return "agent:" + agentID + ":chat:" + chatID, true
	}
	var others []string
	for _, m := range audience {
		if m != agentID {
			others = append(others, m)
		}
	}
	if len(others) == 1 {
		return "agent:" + agentID + ":chat:direct:" + others[0], true
	}
	return "", false
}
