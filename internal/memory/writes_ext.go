package memory

import (
	"regexp"
	"sort"
	"strings"
	"unicode"
)

type ViewEdit struct {
	Add     string
	Replace string
	HasWith bool
	With    string
}

type ViewEditResult struct {
	Raw     string
	Missing string // "thread" | "note" | "line" | "with" | ""
}

// WithLead replaces a page's lead between H1 and the first `##` section.
func WithLead(raw, lead string) string {
	opening := ""
	body := raw
	if m := reOpeningFM.FindStringIndex(raw); m != nil {
		opening = raw[:m[1]]
		body = raw[m[1]:]
	}
	title := ""
	rest := body
	if tm := reH1Line.FindStringIndex(body); tm != nil {
		title = strings.TrimRight(body[:tm[1]], " \t\r\n") + "\n\n"
		rest = body[tm[1]:]
	} else {
		title = "\n"
	}
	tail := ""
	if sec := reH2Start.FindStringIndex(rest); sec != nil {
		tail = "\n" + rest[sec[0]:]
	}
	return opening + title + strings.TrimSpace(lead) + "\n" + tail
}

// PlansOn extracts the bullet plan lines recorded under `## Plans recorded for <date>`
// in `MEMORY.md` (`plansOn` in kazusa-ref `memory/writes.ts:75-89`).
func PlansOn(raw, date string) []string {
	if raw == "" || date == "" {
		return []string{}
	}
	title := "## Plans recorded for " + date
	at := strings.Index(raw, title)
	if at < 0 {
		return []string{}
	}
	rest := raw[at+len(title):]
	if next := reH2Start.FindStringIndex(rest); next != nil {
		rest = rest[:next[0]]
	}
	plans := make([]string, 0)
	for _, line := range strings.Split(strings.ReplaceAll(rest, "\r\n", "\n"), "\n") {
		t := strings.Join(strings.Fields(line), " ")
		if t == "" {
			continue
		}
		if strings.HasPrefix(t, "- ") || strings.HasPrefix(t, "* ") {
			item := strings.TrimSpace(t[2:])
			if item != "" {
				plans = append(plans, item)
			}
		} else if len(plans) > 0 && (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) {
			// Join wrapped continuation lines onto the preceding bullet (`memory/writes.ts:75-89`).
			plans[len(plans)-1] = plans[len(plans)-1] + " " + t
		}
	}
	return plans
}

type flatMap struct {
	flat string
	from []int
	to   []int
}

func makeMatchable(text string) flatMap {
	var b strings.Builder
	var from, to []int
	runes := []rune(text)
	for i, r := range runes {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			lr := unicode.ToLower(r)
			b.WriteRune(lr)
			from = append(from, i)
			to = append(to, i+1)
		} else if unicode.IsSpace(r) && b.Len() > 0 && !strings.HasSuffix(b.String(), " ") {
			b.WriteByte(' ')
			from = append(from, i)
			to = append(to, i+1)
		}
	}
	return flatMap{flat: b.String(), from: from, to: to}
}

func flatText(text string) string {
	return strings.TrimSpace(makeMatchable(text).flat)
}

// SectionOf returns the body of a `## <title>` section, or "".
func SectionOf(raw, title string) string {
	re := regexp.MustCompile(`(?im)^## ` + regexp.QuoteMeta(title) + `[ \t]*\r?\n`)
	loc := re.FindStringIndex(raw)
	if loc == nil {
		return ""
	}
	rest := raw[loc[1]:]
	if next := reH2Start.FindStringIndex(rest); next != nil {
		return rest[:next[0]]
	}
	return rest
}

func sectionBody(raw, title string) string {
	return SectionOf(raw, title)
}

func isNoSpaceScript(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Thai)
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

// joinedWords mirrors `joined` in kazusa-ref `memory/writes.ts`.
// Letters/digits join across a boundary unless either side is a spaceless script (CJK/Thai).
func joinedWords(a, b rune) bool {
	if a == 0 || b == 0 {
		return false
	}
	return isWordRune(a) && isWordRune(b) && !isNoSpaceScript(a) && !isNoSpaceScript(b)
}

// wholeAtRune mirrors `wholeAt` in kazusa-ref `memory/writes.ts`.
// Returns the rune index of the first whole-word match, or the first substring match, or -1.
func wholeAtRune(text, words string) int {
	if words == "" {
		return -1
	}
	tRunes := []rune(text)
	wRunes := []rune(words)
	if len(wRunes) > len(tRunes) {
		return -1
	}
	first := -1
	for i := 0; i <= len(tRunes)-len(wRunes); i++ {
		match := true
		for j := 0; j < len(wRunes); j++ {
			if tRunes[i+j] != wRunes[j] {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		if first < 0 {
			first = i
		}
		var prev, next rune
		if i > 0 {
			prev = tRunes[i-1]
		}
		if i+len(wRunes) < len(tRunes) {
			next = tRunes[i+len(wRunes)]
		}
		if !joinedWords(prev, wRunes[0]) && !joinedWords(wRunes[len(wRunes)-1], next) {
			return i
		}
	}
	return first
}

func saidWhole(text, words string) bool {
	at := wholeAtRune(text, words)
	if at < 0 {
		return false
	}
	tRunes := []rune(text)
	wRunes := []rune(words)
	var prev, next rune
	if at > 0 {
		prev = tRunes[at-1]
	}
	if at+len(wRunes) < len(tRunes) {
		next = tRunes[at+len(wRunes)]
	}
	return !joinedWords(prev, wRunes[0]) && !joinedWords(wRunes[len(wRunes)-1], next)
}

var (
	reClosesSentence = regexp.MustCompile(`[.!?…。！？]["')\]」』）]*$`)
	reTrailingPunct  = regexp.MustCompile(`^[.!?…,;:。！？，；：]*["')\]」』）]*`)
	reListMarkerTail = regexp.MustCompile(`(?:^|\n)[ \t]*(?:[-*+]|\d+[.)])$`)
	reSpaceBeforeNL  = regexp.MustCompile(`[ \t]+\n`)
	reTripleNL       = regexp.MustCompile(`\n{3,}`)
)

// WithViewEdit mirrors `withViewEdit` in kazusa-ref `memory/writes.ts` (100% parity).
func WithViewEdit(raw string, edit ViewEdit) ViewEditResult {
	lead := LeadOf(raw)
	missing := ""

	if strings.TrimSpace(edit.Replace) != "" {
		target := flatText(edit.Replace)
		view := makeMatchable(lead)
		atRune := wholeAtRune(view.flat, target)
		if atRune < 0 || target == "" {
			prefix := target
			if len([]rune(prefix)) > 60 {
				prefix = string([]rune(prefix)[:60])
			}
			switch {
			case prefix != "" && strings.Contains(flatText(sectionBody(raw, "Open threads")), prefix):
				missing = "thread"
			case prefix != "" && strings.Contains(flatText(sectionBody(raw, "Notes")), prefix):
				missing = "note"
			default:
				missing = "line"
			}
		} else if !edit.HasWith {
			missing = "with"
		} else {
			targetLen := len([]rune(target))
			leadRunes := []rune(lead)
			start := view.from[atRune]
			end := view.to[atRune+targetLen-1]
			now := strings.TrimSpace(edit.With)
			// Trim closing punctuation when replacing with a complete sentence or removing.
			if now == "" || reClosesSentence.MatchString(now) {
				tail := string(leadRunes[end:])
				if m := reTrailingPunct.FindString(tail); m != "" {
					end += len([]rune(m))
				}
			}
			if now != "" {
				lead = string(leadRunes[:start]) + now + string(leadRunes[end:])
			} else {
				before := strings.TrimRight(string(leadRunes[:start]), " \t")
				after := strings.TrimLeft(string(leadRunes[end:]), " \t")
				if after == "" || strings.HasPrefix(after, "\n") {
					if loc := reListMarkerTail.FindStringIndex(before); loc != nil {
						before = before[:loc[0]]
					}
				}
				joint := ""
				if before != "" && after != "" && !strings.HasSuffix(before, "\n") && !strings.HasPrefix(after, "\n") {
					joint = " "
				}
				s := before + joint + after
				s = reSpaceBeforeNL.ReplaceAllString(s, "\n")
				s = reTripleNL.ReplaceAllString(s, "\n\n")
				lead = strings.TrimSpace(s)
			}
		}
	}

	if added := strings.TrimSpace(edit.Add); added != "" {
		if !saidWhole(flatText(lead), flatText(added)) {
			if lead != "" {
				lead = lead + "\n\n" + added
			} else {
				lead = added
			}
		}
	}

	out := raw
	if lead != LeadOf(raw) {
		out = WithLead(raw, lead)
	}
	return ViewEditResult{Raw: out, Missing: missing}
}

// WithSection replaces one `## <title>` section body or inserts it before `## Notes`.
func WithSection(raw, title, body string) string {
	re := regexp.MustCompile(`(?im)^## ` + regexp.QuoteMeta(title) + `[ \t]*$`)
	block := "## " + title + "\n\n" + strings.TrimSpace(body) + "\n"
	if loc := re.FindStringIndex(raw); loc != nil {
		after := raw[loc[0]+3:]
		next := reH2Start.FindStringIndex(after)
		end := len(raw)
		sep := ""
		if next != nil {
			end = loc[0] + 3 + next[0]
			sep = "\n"
		}
		return raw[:loc[0]] + block + sep + raw[end:]
	}
	reNotes := regexp.MustCompile(`(?m)^## Notes[ \t]*$`)
	if loc := reNotes.FindStringIndex(raw); loc != nil {
		return raw[:loc[0]] + block + "\n" + raw[loc[0]:]
	}
	return strings.TrimRight(raw, " \t\r\n") + "\n\n" + block
}

// WithNoteCap keeps the newest `cap` notes and always preserves `(always known, ...)`.
func WithNoteCap(raw string, capN int) string {
	loc := reNotesHeading.FindStringIndex(raw)
	if loc == nil {
		return raw
	}
	start := loc[1]
	next := reH2Start.FindStringIndex(raw[start:])
	end := len(raw)
	sep := ""
	if next != nil {
		end = start + next[0]
		sep = "\n"
	}
	var notes [][]string
	for _, line := range strings.Split(strings.ReplaceAll(raw[start:end], "\r\n", "\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) && len(notes) > 0 {
			notes[len(notes)-1] = append(notes[len(notes)-1], line)
		} else {
			notes = append(notes, []string{line})
		}
	}
	if len(notes) <= capN {
		return raw
	}
	sort.SliceStable(notes, func(i, j int) bool {
		di, dj := "", ""
		if len(notes[i][0]) >= 12 {
			di = notes[i][0][2:12]
		}
		if len(notes[j][0]) >= 12 {
			dj = notes[j][0][2:12]
		}
		return di > dj
	})
	var kept []string
	for i, n := range notes {
		if i < capN || strings.Contains(n[0], " (always known, ") {
			kept = append(kept, strings.Join(n, "\n"))
		}
	}
	return raw[:start] + strings.Join(kept, "\n") + "\n" + sep + raw[end:]
}

var rePlanHeading = regexp.MustCompile(`(?m)^## Plans recorded for (\d{4}-\d{2}-\d{2})[^\n]*$`)
var rePlanSection = regexp.MustCompile(`(?m)^## Plans recorded for (\d{4}-\d{2}-\d{2})[^\n]*\n[\s\S]*?(?:^## |\z)`)

func WithPlanHeadings(raw string, heading func(date string) string) string {
	return rePlanHeading.ReplaceAllStringFunc(raw, func(line string) string {
		m := rePlanHeading.FindStringSubmatch(line)
		if len(m) > 1 {
			return "## " + heading(m[1])
		}
		return line
	})
}

func WithoutPlansBefore(raw, date string) string {
	// Loop until fixed point so consecutive expired plan sections are all removed (`memory/writes.ts`).
	cur := raw
	for {
		next := rePlanSection.ReplaceAllStringFunc(cur, func(sec string) string {
			m := rePlanHeading.FindStringSubmatch(sec)
			if len(m) > 1 && m[1] < date {
				if strings.HasSuffix(sec, "## ") {
					return "## "
				}
				return ""
			}
			return sec
		})
		if next == cur {
			return cur
		}
		cur = next
	}
}
