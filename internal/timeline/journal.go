package timeline

import (
	"fmt"
	"strings"
)

// ValidJournalKinds mirrors `JOURNAL_KINDS` in `@kazusa/client`.
var ValidJournalKinds = map[string]bool{
	"task.started":         true,
	"task.delayed":         true,
	"task.stopped":         true,
	"message.sent":         true,
	"chat.created":         true,
	"chat.renamed":         true,
	"chat.members_changed": true,
	"clock.changed":        true,
	"attention.decided":    true,
	"location.noticed":     true,
	"memory.consolidated":  true,
}

type JournalEvent struct {
	ID      string         `json:"id"`
	Seq     int64          `json:"seq"`
	SimTime float64        `json:"simTime"`
	Kind    string         `json:"kind"`
	ChatID  string         `json:"chatId,omitempty"`
	PlaceID string         `json:"placeId,omitempty"`
	Actors  []string       `json:"actors,omitempty"`
	Payload map[string]any `json:"payload,omitempty"`
}

// JournalKey identifies a journal event deterministically across live SSE and SQLite reads.
func JournalKey(ev JournalEvent) string {
	entity := ""
	if v, ok := ev.Payload["taskId"].(string); ok && v != "" {
		entity = v
	} else if v, ok := ev.Payload["messageId"].(string); ok && v != "" {
		entity = v
	} else if v, ok := ev.Payload["tunedOut"].(string); ok && v != "" {
		entity = v
	}
	return fmt.Sprintf("%s:%s:%.0f:%s", ev.Kind, strings.Join(ev.Actors, ","), ev.SimTime, entity)
}

// WithJournalSeq computes FNV-1a sequence numbers and stable id matching Kazusa's `withJournalSeq` (#279).
func WithJournalSeq(ev JournalEvent) JournalEvent {
	var hash uint32 = 0x811c9dc5
	key := JournalKey(ev)
	for i := 0; i < len(key); i++ {
		hash ^= uint32(key[i])
		hash *= 0x01000193
	}
	ev.ID = key
	ev.Seq = int64(ev.SimTime)*1000 + int64(hash%1000)
	return ev
}
