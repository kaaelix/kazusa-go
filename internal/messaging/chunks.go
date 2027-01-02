package messaging

import (
	"math"
	"strings"
)

const (
	EpisodeTokens            = 350
	EpisodeSilenceInPersonMS = int64(15 * 60_000)
	EpisodeSilenceTextMS     = int64(3_600_000)
	ChunkOverlap             = 3
)

type ChatMedium string

const (
	ChatMediumInPerson ChatMedium = "in person"
	ChatMediumText     ChatMedium = "text"
)

func MediumOf(chatID string) ChatMedium {
	if strings.HasPrefix(chatID, "huddle:") {
		return ChatMediumInPerson
	}
	return ChatMediumText
}

func SilenceOf(m ChatMedium) int64 {
	if m == ChatMediumInPerson {
		return EpisodeSilenceInPersonMS
	}
	return EpisodeSilenceTextMS
}

// LineCost estimates tokens for `[sender HH:mm] text` using UTF-16 code units (`chunks.ts:39-42`).
func LineCost(sender, text string) int {
	return int(math.Ceil(float64(utf16Len(sender)+utf16Len(text)+9) / 4.0))
}

// FormatChunkLine formats one line inside a chunk's text.
func FormatChunkLine(senderName, text string) string {
	return senderName + ": " + text
}

type ChunkLine struct {
	ID         string
	Sequence   int64
	Timestamp  int64
	Sender     string
	SenderName string
	Text       string
}

type TailShape struct {
	ClosedChunks int
	Minutes      int64
	MaxTokens    int
}

// TailStart mirrors `tailStart` in kazusa-ref `messaging/chunks.ts`.
func TailStart(db *MessageDB, chatID string, keep int) int64 {
	if db == nil {
		return math.MinInt64
	}
	chunk, err := db.LastClosed(chatID)
	if err != nil || chunk == nil {
		return math.MinInt64
	}
	acrossSilence := MediumOf(chatID) == ChatMediumText
	after := chunk.LastSequence
	for kept := 0; kept < keep && chunk != nil && (acrossSilence || chunk.Closed == "size"); kept++ {
		after = chunk.FirstSequence - 1
		prev, err := db.ChunkBefore(chunk.ChatID, chunk.N)
		if err != nil {
			break
		}
		chunk = prev
	}
	return after
}

// TailOf mirrors `tailOf` in kazusa-ref `messaging/chunks.ts`.
func TailOf(lines []ChunkLine, afterSeq, nowMS int64, shape TailShape) []ChunkLine {
	since := nowMS - shape.Minutes*60_000
	var wanted []ChunkLine
	for _, l := range lines {
		if l.Sequence > afterSeq || l.Timestamp >= since {
			wanted = append(wanted, l)
		}
	}
	rev := make([]ChunkLine, 0)
	tokens := 0
	for i := len(wanted) - 1; i >= 0; i-- {
		tokens += LineCost(wanted[i].Sender, wanted[i].Text)
		if tokens > shape.MaxTokens {
			break
		}
		rev = append(rev, wanted[i])
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev
}
