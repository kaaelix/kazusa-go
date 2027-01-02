package taskman

import (
	"regexp"
	"strings"
	"unicode"
)

const MaxTurnNoteChars = 400

var (
	reNoReply      = regexp.MustCompile(`\bNO_REPLY\b`)
	reSpeechMarkup = regexp.MustCompile(`\[(?:face|sticker)\s*=|` + "`(?:speak|send_message)`" + `|\b(?:speak|send_message|start_task|delay_task)[({]|"(?:speak|send_message|start_task|delay_task)"\s*:|<\|?[\w"]*\|>`)
)

// WithoutSilent strips `NO_REPLY` from closing text (`taskman/notes.ts` #272).
func WithoutSilent(raw string) string {
	return strings.TrimSpace(reNoReply.ReplaceAllString(raw, ""))
}

// ClosingOf classifies a non-tool closing assistant reply into `"typed"`, `"note"`, `"silent"`, or `""` (#272).
func ClosingOf(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	if reSpeechMarkup.MatchString(raw) {
		return "typed"
	}
	if hasLetterOrDigit(WithoutSilent(raw)) {
		return "note"
	}
	return "silent"
}

type TurnNote struct {
	RunID string `json:"runId"`
	AtMS  int64  `json:"at"`
	Text  string `json:"text"`
}

func hasLetterOrDigit(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// NoteFromClosingText mirrors `noteOf` in kazusa-ref `taskman/notes.ts`.
func NoteFromClosingText(raw string) (string, bool) {
	clean := reNoReply.ReplaceAllString(raw, "")
	clean = strings.Join(strings.Fields(clean), " ")
	if clean == "" || !hasLetterOrDigit(clean) || reSpeechMarkup.MatchString(clean) {
		return "", false
	}
	runes := []rune(clean)
	if len(runes) > MaxTurnNoteChars {
		return strings.TrimSpace(string(runes[:MaxTurnNoteChars-1])) + "…", true
	}
	return clean, true
}

func EndedOnUnsaidSpeech(raw string) bool {
	return reSpeechMarkup.MatchString(raw)
}

// NotesWithin keeps the first note plus the newest notes fitting within `maxTokens`.
func NotesWithin(notes []TurnNote, maxTokens int, cost func(TurnNote) int) []TurnNote {
	if len(notes) == 0 {
		return []TurnNote{}
	}
	first := notes[0]
	room := maxTokens - cost(first)
	if room < 0 {
		last := notes[len(notes)-1]
		if cost(last) <= maxTokens {
			return []TurnNote{last}
		}
		return []TurnNote{}
	}
	var rev []TurnNote
	for i := len(notes) - 1; i >= 1; i-- {
		sz := cost(notes[i])
		if sz > room {
			break
		}
		rev = append(rev, notes[i])
		room -= sz
	}
	out := make([]TurnNote, 0, 1+len(rev))
	out = append(out, first)
	for i := len(rev) - 1; i >= 0; i-- {
		out = append(out, rev[i])
	}
	return out
}
