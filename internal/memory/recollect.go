package memory

import (
	"fmt"
	"regexp"
	"time"
)

const (
	MaxNoteSources = 3
	EpisodePages   = 3
	DayMS          = int64(86_400_000)
)

var reNoteSpeaker = regexp.MustCompile(`^(?:told by|overheard) (.+)$`)

type NoteSourceCue struct {
	ID       string   `json:"id"`
	Words    string   `json:"words"`
	FromMS   int64    `json:"fromMs"`
	ToMS     int64    `json:"toMs"`
	Speakers []string `json:"speakers,omitempty"`
}

// ExtractNoteSourceCues mirrors `wikiCues` in kazusa-ref `memory/recollect.ts`.
func ExtractNoteSourceCues(entityID string, notes []NewNote, limit int) []NoteSourceCue {
	if limit <= 0 {
		limit = MaxNoteSources
	}
	var out []NoteSourceCue
	for _, n := range notes {
		if len(out) >= limit {
			break
		}
		t, err := time.Parse("2006-01-02", n.Date)
		if err != nil {
			continue
		}
		from := t.UTC().UnixMilli()
		var speakers []string
		if m := reNoteSpeaker.FindStringSubmatch(n.Source); len(m) > 1 {
			speakers = []string{m[1], "user:" + m[1]}
		}
		out = append(out, NoteSourceCue{
			ID:       fmt.Sprintf("%s#%d", entityID, len(out)),
			Words:    n.Text,
			FromMS:   from,
			ToMS:     from + DayMS,
			Speakers: speakers,
		})
	}
	return out
}
