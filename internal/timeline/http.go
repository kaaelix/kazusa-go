package timeline

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
)

type QueryWindow struct {
	Before  *int64
	After   *int64
	Limit   int
	Actors  []string
	Without []string
	Said    string // "spoken" | "texted" | "" (#293)
}

type TimelineResponse struct {
	Events     []JournalEvent `json:"events"`
	NextCursor *int64         `json:"nextCursor,omitempty"`
	HasMore    bool           `json:"hasMore"`
}

type Sources struct {
	Ledger    func(w QueryWindow) []JournalEvent
	Messages  func(w QueryWindow) []JournalEvent
	Decisions func(w QueryWindow) []JournalEvent
	OwnerID   string
}

// RegisterHTTP mounts `GET /kazusa/timeline`, merging ledger, message, and decision rows
// newest-first with deduplication and cursor pagination (`timeline/http.ts`).
func RegisterHTTP(mux *http.ServeMux, isOwner func(*http.Request) bool, src Sources) {
	mux.HandleFunc("GET /kazusa/timeline", func(w http.ResponseWriter, r *http.Request) {
		qs := r.URL.Query()
		var before, after *int64
		if b := qs.Get("before"); b != "" {
			if n, err := strconv.ParseInt(b, 10, 64); err == nil {
				before = &n
			}
		}
		if a := qs.Get("after"); a != "" {
			if n, err := strconv.ParseInt(a, 10, 64); err == nil {
				after = &n
			}
		}
		limit := 50
		if l := qs.Get("limit"); l != "" {
			if n, err := strconv.Atoi(l); err == nil && n > 0 {
				limit = n
			}
		}
		if limit > 500 {
			limit = 500
		}
		var actors, kinds []string
		if raw := qs.Get("actors"); raw != "" {
			for _, p := range strings.Split(raw, ",") {
				if t := strings.TrimSpace(p); t != "" {
					actors = append(actors, t)
				}
			}
		}
		hasKindsFilter := false
		if raw := qs.Get("kinds"); raw != "" {
			hasKindsFilter = true
			for _, p := range strings.Split(raw, ",") {
				if t := strings.TrimSpace(p); t != "" && ValidTimelineKinds[t] {
					kinds = append(kinds, t)
				}
			}
		}
		wants := func(kind string) bool {
			return !hasKindsFilter || slices.Contains(kinds, kind)
		}
		spoken := wants("message.spoken")
		texted := wants("message.texted")
		owner := isOwner != nil && isOwner(r)
		win := QueryWindow{Before: before, After: after, Limit: limit + 1, Actors: actors}
		if !owner && src.OwnerID != "" {
			win.Without = []string{src.OwnerID}
		}

		var raw []JournalEvent
		if src.Ledger != nil {
			raw = append(raw, src.Ledger(win)...)
		}
		if (spoken || texted) && src.Messages != nil {
			msgWin := win
			if !(spoken && texted) {
				if spoken {
					msgWin.Said = "spoken"
				} else {
					msgWin.Said = "texted"
				}
			}
			raw = append(raw, src.Messages(msgWin)...)
		}
		if wants("attention.decided") && src.Decisions != nil {
			raw = append(raw, src.Decisions(win)...)
		}

		var filtered []JournalEvent
		for _, e := range raw {
			if !wants(TimelineKindOf(e)) {
				continue
			}
			if before != nil && int64(e.SimTime) >= *before {
				continue
			}
			if after != nil && int64(e.SimTime) <= *after {
				continue
			}
			if len(actors) > 0 {
				hit := false
				for _, a := range e.Actors {
					if slices.Contains(actors, a) {
						hit = true
						break
					}
				}
				if !hit {
					continue
				}
			}
			if !owner && src.OwnerID != "" && slices.Contains(e.Actors, src.OwnerID) {
				continue
			}
			filtered = append(filtered, WithJournalSeq(e))
		}
		sort.Slice(filtered, func(i, j int) bool {
			if filtered[i].SimTime != filtered[j].SimTime {
				return filtered[i].SimTime > filtered[j].SimTime
			}
			return filtered[i].Seq > filtered[j].Seq
		})

		seen := make(map[string]bool)
		unique := make([]JournalEvent, 0, len(filtered))
		for _, e := range filtered {
			k := JournalKey(e)
			if seen[k] {
				continue
			}
			seen[k] = true
			unique = append(unique, e)
		}
		hasMore := len(unique) > limit
		if hasMore {
			unique = unique[:limit]
		}
		var next *int64
		if hasMore && len(unique) > 0 {
			t := int64(unique[len(unique)-1].SimTime)
			next = &t
		}
		for i := range unique {
			unique[i] = normalizeTimelineEvent(unique[i])
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(TimelineResponse{
			Events:     unique,
			NextCursor: next,
			HasMore:    hasMore,
		})
	})
}

// normalizeTimelineEvent ensures required array fields in JournalEvent payloads never serialize as JSON null
// (including historical SQLite ledger/decision rows written with nil Go slices) matching @kazusa/client Zod schemas.
func normalizeTimelineEvent(e JournalEvent) JournalEvent {
	if e.Actors == nil {
		e.Actors = []string{}
	}
	if e.Payload == nil {
		e.Payload = map[string]any{}
	}
	ensureArray := func(p map[string]any, keys ...string) map[string]any {
		var cp map[string]any
		for _, k := range keys {
			v, exists := p[k]
			if !exists || v == nil {
				if cp == nil {
					cp = make(map[string]any, len(p)+len(keys))
					for mk, mv := range p {
						cp[mk] = mv
					}
				}
				cp[k] = []any{}
			}
		}
		if cp != nil {
			return cp
		}
		return p
	}
	switch e.Kind {
	case "memory.consolidated":
		e.Payload = ensureArray(e.Payload, "pages", "newPages")
	case "attention.decided":
		e.Payload = ensureArray(e.Payload, "lines")
	case "location.noticed":
		p := make(map[string]any, len(e.Payload)+6)
		for mk, mv := range e.Payload {
			p[mk] = mv
		}
		// Migrate legacy pre-parity SQLite ledger rows (`place`/`kind`/`others`) into
		// upstream `LocationNoticedEventSchema` (`packages/client/src/index.ts:2700-2720`).
		if v, _ := p["placeId"].(string); v == "" {
			if legacy, _ := p["place"].(string); legacy != "" {
				p["placeId"] = legacy
			} else if e.PlaceID != "" {
				p["placeId"] = e.PlaceID
			} else {
				p["placeId"] = ""
			}
		}
		if e.PlaceID == "" {
			if v, _ := p["placeId"].(string); v != "" {
				e.PlaceID = v
			}
		}
		if v, _ := p["moment"].(string); v == "" {
			if legacy, _ := p["kind"].(string); legacy != "" {
				p["moment"] = legacy
			} else {
				p["moment"] = "arrive"
			}
		}
		if sub, ok := p["subjects"]; !ok || sub == nil {
			if legacy, ok := p["others"]; ok && legacy != nil {
				p["subjects"] = legacy
			} else {
				p["subjects"] = []any{}
			}
		} else if arr, ok := sub.([]any); ok && len(arr) == 0 {
			if legacy, ok := p["others"].([]any); ok && len(legacy) > 0 {
				p["subjects"] = legacy
			}
		}
		if _, ok := p["word"].(string); !ok {
			p["word"] = "unlikely"
		}
		if _, ok := p["probability"].(float64); !ok {
			p["probability"] = 0.15
		}
		if _, ok := p["roll"].(float64); !ok {
			p["roll"] = 0.0
		}
		if _, ok := p["source"].(string); !ok {
			p["source"] = "fallback"
		}
		delete(p, "place")
		delete(p, "kind")
		delete(p, "others")
		e.Payload = p
	case "chat.created":
		e.Payload = ensureArray(e.Payload, "members")
	case "chat.members_changed":
		e.Payload = ensureArray(e.Payload, "added", "removed")
	}
	return e
}
