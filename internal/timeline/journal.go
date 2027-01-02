package timeline

import (
	"fmt"
	"strings"
)

// ValidTimelineKinds mirrors `TIMELINE_KINDS` in `@kazusa/client` (#293):
// replaces `message.sent` with `message.spoken` and `message.texted`.
var ValidTimelineKinds = map[string]bool{
	"task.started":         true,
	"task.delayed":         true,
	"task.stopped":         true,
	"message.spoken":       true,
	"message.texted":       true,
	"chat.created":         true,
	"chat.renamed":         true,
	"chat.members_changed": true,
	"clock.changed":        true,
	"attention.decided":    true,
	"location.noticed":     true,
	"memory.consolidated":  true,
}

// TimelineKindOf mirrors `timelineKindOf` in `@kazusa/client` (#293).
func TimelineKindOf(ev JournalEvent) string {
	if ev.Kind != "message.sent" {
		return ev.Kind
	}
	if strings.HasPrefix(ev.ChatID, "huddle:") {
		return "message.spoken"
	}
	return "message.texted"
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
// Priority matches `kazusa-ref/realtime.ts:42-51`: `lines` -> `tunedOut` -> `taskId` -> `messageId`.
func JournalKey(ev JournalEvent) string {
	entity := ""
	if rawLines, ok := ev.Payload["lines"]; ok {
		var ids []string
		switch lines := rawLines.(type) {
		case []map[string]any:
			for _, ln := range lines {
				if mid, ok := ln["messageId"].(string); ok && mid != "" {
					ids = append(ids, mid)
				}
			}
		case []any:
			for _, item := range lines {
				if ln, ok := item.(map[string]any); ok {
					if mid, ok := ln["messageId"].(string); ok && mid != "" {
						ids = append(ids, mid)
					}
				}
			}
		}
		if len(ids) > 0 {
			entity = strings.Join(ids, ",")
		}
	}
	if entity == "" {
		if v, ok := ev.Payload["tunedOut"].(string); ok && v != "" {
			entity = v
		} else if v, ok := ev.Payload["taskId"].(string); ok && v != "" {
			entity = v
		} else if v, ok := ev.Payload["messageId"].(string); ok && v != "" {
			entity = v
		}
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
