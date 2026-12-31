package stories

import (
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
)

// Mark tracks how far a character (or `*` for everyone) has looked back by message sequence.
type Mark struct {
	Through int64 `json:"through"`
	At      int64 `json:"at,omitempty"`
}

const everyoneMarkKey = "*"

// MarkEntry is one key/value row returned by `MarkStore.Entries`.
type MarkEntry struct {
	Key   string
	Value Mark
}

// MarkStore persists look-back sequence marks (`looked-back` retained keyed store).
type MarkStore interface {
	Lookup(key string) (Mark, bool, error)
	Register(key string, value Mark) error
	Entries() ([]MarkEntry, error)
}

// MessageReader is the subset of `messaging.MessageStore` used by `stories`.
type MessageReader interface {
	Since(sequence int64, limit int) []messaging.MessageDelivery
	LastSequence() int64
	ChunkHolding(chatID string, sequence int64, includeOpen bool) (*messaging.Chunk, bool)
	ChunkLines(participant string, chunk messaging.Chunk) []messaging.MessageDelivery
}

// Heard holds in-memory waiting lines and cached sequence marks across passes.
type Heard struct {
	mu      sync.Mutex
	Waiting map[string][]Line
	Marks   map[string]int64
	HasRead bool
	Read    int64
}

func NothingHeard() *Heard {
	return &Heard{
		Waiting: make(map[string][]Line),
		Marks:   make(map[string]int64),
	}
}

// ListenDeps supplies everything `Listen` needs (`ListenDeps` in `stories/listen.ts`).
type ListenDeps struct {
	Heard      *Heard
	Marks      MarkStore
	Messages   MessageReader
	Characters func() map[string]bool
	NameOf     func(id string) string
	NamesOf    func(id string) []string
	PlaceName  func(id string) string
	Now        func() int64
}

const (
	listenBatch     = 200
	listenSettleMS  = int64(10 * 60_000)
	listenStaleMS   = int64(48 * 3_600_000)
	listenLineChars = 220
	listenNameChars = 40
	listenCrowdSize = 20
)

type listenerLine struct {
	agentID string
	line    Line
}

func heardTextOf(p messaging.SendMessageParams) string {
	stickerName := ""
	if p.Sticker != nil {
		if p.Sticker.Seen != "" {
			stickerName = p.Sticker.Seen
		} else {
			stickerName = p.Sticker.Name
		}
	}
	voiceSound := ""
	if p.Voice != nil {
		voiceSound = p.Voice.Sound
	}
	faceSeen := ""
	if p.Face != nil {
		faceSeen = p.Face.Seen
	}
	return messaging.HeardAs(p.Type, p.Text, stickerName, voiceSound, faceSeen)
}

func linesOfMessage(deps ListenDeps, msg messaging.MessageDelivery, listeners []string) []listenerLine {
	words := flatS(heardTextOf(msg.Params))
	if words == "" || len(listeners) == 0 {
		return nil
	}
	unread := make(map[string]bool)
	for _, cp := range msg.Copies {
		if cp.Role == "user" && cp.ReadAt == nil {
			unread[cp.AgentID] = true
		}
	}
	medium := messaging.MediumOf(msg.ChatID)
	crowd := medium == messaging.ChatMediumText && len(msg.Audience) > listenCrowdSize
	var who []string
	for _, id := range listeners {
		if id == msg.Sender || (!unread[id] && (!crowd || contextengine.NamesThem(words, deps.NamesOf(id)))) {
			who = append(who, id)
		}
	}
	if len(who) == 0 {
		return nil
	}
	speaker := sliceRunesN(flatS(msg.SenderName), listenNameChars)
	if strings.HasPrefix(msg.Sender, "guest:") {
		speaker += " (visitor)"
	}
	said := sliceRunesN(words, listenLineChars)
	placeID := ""
	placeName := ""
	if medium == messaging.ChatMediumInPerson {
		if ch, ok := deps.Messages.ChunkHolding(msg.ChatID, msg.Sequence, true); ok && ch.Place != "" {
			placeID = ch.Place
			placeName = deps.PlaceName(ch.Place)
		}
	}
	var members []memory.Speaker
	if !crowd {
		for _, id := range msg.Audience {
			if !strings.HasPrefix(id, "guest:") {
				members = append(members, memory.Speaker{ID: id, Name: deps.NameOf(id)})
			}
		}
	}
	out := make([]listenerLine, 0, len(who))
	for _, agentID := range who {
		prefix := speaker
		if agentID == msg.Sender {
			prefix = "ME"
		}
		var company []memory.Speaker
		for _, m := range members {
			if m.ID != agentID {
				company = append(company, m)
			}
		}
		out = append(out, listenerLine{
			agentID: agentID,
			line: Line{
				Sequence:   msg.Sequence,
				ChatID:     msg.ChatID,
				At:         msg.Timestamp,
				Own:        agentID == msg.Sender,
				Sender:     msg.Sender,
				SenderName: msg.SenderName,
				Text:       prefix + ": " + said,
				Medium:     medium,
				Crowd:      crowd,
				PlaceID:    placeID,
				Place:      placeName,
				Company:    company,
			},
		})
	}
	return out
}

// Listen reads newly settled messages since the last pass (`listen` in `stories/listen.ts`).
func Listen(deps ListenDeps) error {
	now := deps.Now()
	deps.Heard.mu.Lock()
	if !deps.Heard.HasRead {
		kept, err := deps.Marks.Entries()
		if err != nil {
			deps.Heard.mu.Unlock()
			return err
		}
		var everyone *Mark
		for _, e := range kept {
			deps.Heard.Marks[e.Key] = e.Value.Through
			if e.Key == everyoneMarkKey {
				cp := e.Value
				everyone = &cp
			}
		}
		if everyone != nil {
			at := everyone.At
			if at == 0 {
				at = now
			}
			if at >= now-listenStaleMS {
				deps.Heard.Read = everyone.Through
			} else {
				deps.Heard.Read = deps.Messages.LastSequence()
			}
		} else {
			deps.Heard.Read = deps.Messages.LastSequence()
		}
		deps.Heard.HasRead = true
	}
	characters := deps.Characters()
	for id := range deps.Heard.Waiting {
		if !characters[id] {
			delete(deps.Heard.Waiting, id)
		}
	}
	for _, msg := range deps.Messages.Since(deps.Heard.Read, listenBatch) {
		if msg.Timestamp > now-listenSettleMS {
			break
		}
		deps.Heard.Read = msg.Sequence
		seenL := make(map[string]bool)
		var listeners []string
		addL := func(id string) {
			if !seenL[id] && characters[id] && msg.Sequence > deps.Heard.Marks[id] {
				seenL[id] = true
				listeners = append(listeners, id)
			}
		}
		addL(msg.Sender)
		for _, id := range msg.Audience {
			addL(id)
		}
		for _, ll := range linesOfMessage(deps, msg, listeners) {
			lines := append(deps.Heard.Waiting[ll.agentID], ll.line)
			for len(lines) > 0 && lines[0].At < ll.line.At-listenStaleMS {
				lines = lines[1:]
			}
			deps.Heard.Waiting[ll.agentID] = lines
		}
	}
	through := deps.Heard.Read
	for _, lines := range deps.Heard.Waiting {
		if len(lines) > 0 && lines[0].Sequence-1 < through {
			through = lines[0].Sequence - 1
		}
	}
	deps.Heard.mu.Unlock()
	return deps.Marks.Register(everyoneMarkKey, Mark{Through: through, At: now})
}

// LookedThrough records that `agentID` looked back through `through` (`lookedThrough`).
func LookedThrough(heard *Heard, marks MarkStore, agentID string, through int64) error {
	heard.mu.Lock()
	heard.Marks[agentID] = through
	var left []Line
	for _, l := range heard.Waiting[agentID] {
		if l.Sequence > through {
			left = append(left, l)
		}
	}
	if len(left) > 0 {
		heard.Waiting[agentID] = left
	} else {
		delete(heard.Waiting, agentID)
	}
	heard.mu.Unlock()
	return marks.Register(agentID, Mark{Through: through})
}
