package memory

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/google/uuid"
)

const maxWriteAttempts = 3

var (
	reNotesHeading = regexp.MustCompile(`(?m)^## Notes[ \t]*\r?\n+`)
	reOpeningFM    = regexp.MustCompile(`^---\r?\n(?:([\s\S]*?)\r?\n)?---[ \t]*(?:\r?\n|$)`)
	reH1Line       = regexp.MustCompile(`^\s*# .+\r?\n`)
	reH2Start      = regexp.MustCompile(`(?m)^## `)
	reMultiSpace   = regexp.MustCompile(`\s+`)
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func marshalNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return string(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}

func oneLine(s string) string {
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(s, " "))
}

// ApplyOperation applies a pure transform atomically with optimistic concurrency retry.
func ApplyOperation(file string, op func(current string, exists bool) string) error {
	for attempt := 0; attempt < maxWriteAttempts; attempt++ {
		raw, err := os.ReadFile(file)
		exists := false
		if err == nil {
			exists = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		before := string(raw)
		beforeHash := ""
		if exists {
			beforeHash = sha256Hex(before)
		}

		next := op(before, exists)

		curRaw, curErr := os.ReadFile(file)
		curHash := ""
		if curErr == nil {
			curHash = sha256Hex(string(curRaw))
		} else if !errors.Is(curErr, os.ErrNotExist) {
			return curErr
		}
		if curHash != beforeHash {
			continue
		}

		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return err
		}
		tmp := filepath.Join(filepath.Dir(file), "."+filepath.Base(file)+"."+uuid.NewString()+".tmp")
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		if _, err := f.WriteString(next); err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
			return err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, file); err != nil {
			_ = os.Remove(tmp)
			return err
		}
		recorder.NoteWrite(file, next)
		return nil
	}
	return fmt.Errorf("%s kept changing; try again.", filepath.Base(file))
}

type NewNote struct {
	Date      string
	Source    string
	Certainty string
	Text      string
}

// WithNote prepends a note under `## Notes`, creating the section if missing.
func WithNote(raw string, note NewNote) string {
	line := fmt.Sprintf("- %s (%s, %s): %s", note.Date, note.Source, note.Certainty, oneLine(note.Text))
	if loc := reNotesHeading.FindStringIndex(raw); loc != nil {
		return raw[:loc[1]] + line + "\n" + raw[loc[1]:]
	}
	return strings.TrimRight(raw, " \t\r\n") + "\n\n## Notes\n\n" + line + "\n"
}

// WithPlan appends a plan line under `## Plans recorded for <date>`.
func WithPlan(raw, date, plan string) string {
	title := "## Plans recorded for " + date
	at := strings.Index(raw, title)
	line := "- " + oneLine(plan)
	if at < 0 {
		return strings.TrimRight(raw, " \t\r\n") + "\n\n" + title + "\n\n" + line + "\n"
	}
	rest := raw[at+len(title):]
	next := reH2Start.FindStringIndex(rest)
	end := len(raw)
	sep := ""
	if next != nil {
		end = at + len(title) + next[0]
		sep = "\n"
	}
	section := strings.TrimRight(raw[at:end], " \t\r\n")
	return raw[:at] + section + "\n" + line + "\n" + sep + raw[end:]
}

// NewPage creates a new wiki markdown page skeleton; optional personID sets `peer_id` for a visitor.
func NewPage(name, learned string, personID ...string) string {
	nb := marshalNoEscape(name)
	lb := marshalNoEscape(learned)
	peer := ""
	if len(personID) > 0 && personID[0] != "" {
		pb := marshalNoEscape(personID[0])
		peer = "peer_id: " + pb + "\n"
	}
	return fmt.Sprintf("---\nname: %s\nlearned: %s\n%s---\n\n# %s\n", nb, lb, peer, name)
}

// WithField updates or appends a single YAML frontmatter key preserving the rest of the file.
func WithField(raw, field, value string) string {
	m := reOpeningFM.FindStringSubmatchIndex(raw)
	line := field + ": " + value
	if m == nil {
		return "---\n" + line + "\n---\n\n" + raw
	}
	nl := "\n"
	if strings.Contains(raw[m[0]:m[1]], "\r\n") {
		nl = "\r\n"
	}
	var lines []string
	if m[2] >= 0 {
		lines = strings.Split(strings.ReplaceAll(raw[m[2]:m[3]], "\r\n", "\n"), "\n")
	}
	keyRe := regexp.MustCompile(`^` + regexp.QuoteMeta(field) + `:(?:\s|$)`)
	start := -1
	for i, entry := range lines {
		if keyRe.MatchString(entry) {
			start = i
			break
		}
	}
	if start == -1 {
		lines = append(lines, line)
	} else {
		end := start + 1
		for probe := start + 1; probe < len(lines); probe++ {
			e := lines[probe]
			if strings.TrimSpace(e) == "" {
				continue
			}
			if strings.HasPrefix(e, " ") || strings.HasPrefix(e, "\t") || e == "-" || strings.HasPrefix(e, "- ") || strings.HasPrefix(e, "-\t") {
				end = probe + 1
				continue
			}
			break
		}
		updated := append([]string(nil), lines[:start]...)
		updated = append(updated, line)
		updated = append(updated, lines[end:]...)
		lines = updated
	}
	return "---" + nl + strings.Join(lines, nl) + nl + "---" + nl + raw[m[1]:]
}

// LeadOf extracts the text between H1 and the first `##` heading.
func LeadOf(raw string) string {
	openingLen := 0
	if m := reOpeningFM.FindStringIndex(raw); m != nil {
		openingLen = m[1]
	}
	body := raw[openingLen:]
	titleLen := 0
	if tm := reH1Line.FindStringIndex(body); tm != nil {
		titleLen = tm[1]
	}
	rest := body[titleLen:]
	if sec := reH2Start.FindStringIndex(rest); sec != nil {
		return strings.TrimSpace(rest[:sec[0]])
	}
	return strings.TrimSpace(rest)
}
