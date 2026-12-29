package stage

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/core"
)

// PlayedChars mirrors `PLAYED_CHARS` in kazusa-ref `stage/hand-back.ts`.
const PlayedChars = 8_000

// PlayedMessage is a minimal message log record for hand-back reconstruction.
type PlayedMessage struct {
	Sender    string
	ByPlayer  bool
	Timestamp int64
	Audience  []string
	Text      string
}

type HandBackDeps struct {
	MessageLog func(afterMS int64, limit int, actors []string) []PlayedMessage
	NameOf     func(id string) string
	MovedSince func(id string, sinceMS int64) bool
	IdleWake   func(id string)
	LookBack   func(id string, lines string)
}

// HandBack returns a character to its model after a person releases them (`stage/hand-back.ts`).
func HandBack(deps HandBackDeps, id string, sinceMS int64) {
	var said []PlayedMessage
	if deps.MessageLog != nil {
		for _, m := range deps.MessageLog(sinceMS-1, 500, []string{id}) {
			if m.Sender == id && m.ByPlayer {
				said = append(said, m)
			}
		}
	}
	moved := deps.MovedSince != nil && deps.MovedSince(id, sinceMS)
	if len(said) == 0 && !moved {
		if deps.IdleWake != nil {
			deps.IdleWake(id)
		}
		return
	}
	shown := ""
	if len(said) > 0 {
		sort.Slice(said, func(i, j int) bool { return said[i].Timestamp < said[j].Timestamp })
		names := make(map[string]string)
		label := func(who string) string {
			if v, ok := names[who]; ok {
				return v
			}
			n := who
			if deps.NameOf != nil {
				n = deps.NameOf(who)
			}
			lbl := core.PersonLabel(n, who)
			names[who] = lbl
			return lbl
		}
		all := make([]string, 0, len(said))
		for _, m := range said {
			var to []string
			for _, who := range m.Audience {
				if who != id {
					to = append(to, label(who))
				}
			}
			stamp := time.UnixMilli(m.Timestamp).UTC().Format("Mon 2006-01-02 15:04")
			all = append(all, fmt.Sprintf("- [%s] to %s: %s", stamp, strings.Join(to, ", "), m.Text))
		}
		for i := len(all) - 1; i >= 0; i-- {
			line := all[i]
			if len(shown)+len(line) > PlayedChars {
				break
			}
			if shown == "" {
				shown = line
			} else {
				shown = line + "\n" + shown
			}
		}
	}
	if deps.LookBack != nil {
		deps.LookBack(id, shown)
	}
}
