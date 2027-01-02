package memory

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

const (
	CardMaxChars   = 20_000
	LongPageTokens = 8_000
)

type LintFinding struct {
	Level   string `json:"level"` // "error" | "warning"
	Page    string `json:"page"`
	Message string `json:"message"`
}

// PageTokens estimates rough token count across text, weighing CJK scripts as ~1 token/rune
// and Latin/other scripts as ~4 chars/token (matching OpenClaw estimateTokens).
func PageTokens(text string) int {
	if text == "" {
		return 0
	}
	var cjk, other int
	for _, r := range text {
		if isCJK(r) {
			cjk++
		} else {
			other++
		}
	}
	return cjk + (other+3)/4
}

// PageTokensOf estimates tokens over a page's lead and sections.
func PageTokensOf(page markdown.Page) int {
	parts := make([]string, 0, 1+len(page.Sections))
	parts = append(parts, page.Lead)
	for _, s := range page.Sections {
		parts = append(parts, s.Text)
	}
	return PageTokens(strings.Join(parts, "\n\n"))
}

func isCJK(r rune) bool {
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r)
}

func formatWithCommas(n int) string {
	s := fmt.Sprintf("%d", n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		b.WriteString(s[i : i+3])
		if i+3 < len(s) {
			b.WriteByte(',')
		}
	}
	return b.String()
}

func lengthWarning(page markdown.Page, card bool) string {
	tokens := PageTokensOf(page)
	about := fmt.Sprintf("about %s tokens", formatWithCommas(tokens))
	pageLen := page.Length
	if pageLen == 0 {
		var body strings.Builder
		body.WriteString(page.Lead)
		for _, s := range page.Sections {
			body.WriteString("\n\n")
			body.WriteString(s.Text)
		}
		pageLen = utf8.RuneCountInString(body.String())
	}
	if card && page.Kind == "person" && strings.HasPrefix(page.RelPath, "characters/") && pageLen > CardMaxChars {
		return fmt.Sprintf(
			"%s characters (%s): a character's turn gets only the first %s of their page, so the rest never reaches them. Move what they needn't carry to linked pages.",
			formatWithCommas(pageLen), about, formatWithCommas(CardMaxChars),
		)
	}
	if tokens > LongPageTokens {
		return fmt.Sprintf(
			"%s: long for a page read in a character's context. Splitting it into linked pages lets each part come up when it matters.",
			about,
		)
	}
	return ""
}

// LintWorld validates links, references, group types, legacy fields, duplicates, collisions,
// and token lengths across a WorldModel. Matches kazusa-ref `memory/lint.ts`.
func LintWorld(wm *WorldModel, heldPersonally ...map[string]bool) []LintFinding {
	var held map[string]bool
	if len(heldPersonally) > 0 {
		held = heldPersonally[0]
	}
	findings := make([]LintFinding, 0)
	add := func(level, pageID, msg string) {
		findings = append(findings, LintFinding{
			Level:   level,
			Page:    "world/" + pageID,
			Message: msg,
		})
	}

	upgraded := wm.Upgraded()
	for _, id := range wm.order {
		page := wm.Pages[id]
		for _, prob := range page.Problems {
			add("error", page.ID, prob)
		}
		if long := lengthWarning(page, true); long != "" {
			add("warning", page.ID, long)
		}
		checkRef := func(field, val string) {
			if val != "" {
				if _, ok := wm.Resolve(val); !ok {
					add("error", page.ID, fmt.Sprintf("`%s` %q resolves to no page", field, val))
				}
			}
		}
		checkRef("parent", page.Frontmatter.Parent)
		checkRef("home", page.Frontmatter.Home)

		if upgraded {
			if page.Frontmatter.Parent != "" && !page.Place {
				add("warning", page.ID, "`parent` is only read on a place: link to what it belongs to instead")
			}
			for _, kg := range page.Frontmatter.Known {
				if kg.Ref == "" {
					continue
				}
				targetID, ok := wm.Resolve(kg.Ref)
				if !ok {
					add("error", page.ID, fmt.Sprintf("`known` %q resolves to no page", kg.Ref))
				} else if target := wm.Pages[targetID]; !target.Group && target.Kind != "person" {
					add("error", page.ID, fmt.Sprintf("`known` names %s, which isn't a group or person", target.Name))
				}
			}
			for _, ig := range page.Frontmatter.In {
				if ig.Ref == "" {
					continue
				}
				targetID, ok := wm.Resolve(ig.Ref)
				if !ok {
					add("error", page.ID, fmt.Sprintf("`in` %q resolves to no page", ig.Ref))
				} else if target := wm.Pages[targetID]; !target.Group {
					add("error", page.ID, fmt.Sprintf("`in` names %s, which isn't a group (`group: true`)", target.Name))
				}
			}
			if len(page.Frontmatter.In) > 0 && page.Kind != "person" {
				add("warning", page.ID, "`in` is only read on a character's page")
			}
			older := ""
			switch {
			case page.Frontmatter.Renown != "":
				older = "renown"
			case len(page.Frontmatter.KnownBy) > 0:
				older = "known_by"
			case len(page.Frontmatter.LegacyGroups) > 0:
				older = "groups"
			}
			if older != "" {
				add("warning", page.ID, fmt.Sprintf("`%s` is from the older format and isn't read: say who knows it in `known`", older))
			}
		}

		for _, link := range page.Links {
			if _, ok := wm.Resolve(link); !ok {
				add("warning", page.ID, fmt.Sprintf("link to unknown page %q", link))
			}
		}
		for _, sec := range page.Sections {
			for _, who := range sec.KnownBy {
				if who != page.ID {
					add("error", page.ID, fmt.Sprintf("%q is `Known by:` someone else: only a character's own page has parts only they know; what others know goes in their own wikis", sec.Title))
					break
				}
			}
		}
		if upgraded &&
			page.Kind == "concept" &&
			len(page.Frontmatter.Known) == 0 &&
			page.Frontmatter.Everyone == "" &&
			!page.Group &&
			!page.Place &&
			!held[page.ID] {
			add("warning", page.ID, "nobody knows it: no `known`, and no character has their own page of it")
		}
		if page.Lead == "" && page.Summary == "" {
			add("warning", page.ID, "no summary or lead")
		}
	}

	if !upgraded && len(wm.Pages) > 0 {
		findings = append(findings, LintFinding{
			Level:   "warning",
			Page:    "world",
			Message: "This world is in the older format: a new release of its template can bring it into the new one",
		})
	}
	for _, d := range wm.Duplicates {
		add("error", d.ID, fmt.Sprintf("two pages share this id (%s, %s): one hides the other, so rename one", d.First, d.Second))
	}
	for _, c := range wm.Collisions() {
		add("warning", c.Owners[0], fmt.Sprintf("alias %q also on %s", c.Alias, strings.Join(c.Owners[1:], ", ")))
	}
	return findings
}

// LintPersonal validates a character's personal wiki pages against the WorldModel.
// Matches kazusa-ref `lintPersonal`.
func LintPersonal(agentID string, pages []markdown.Page, wm *WorldModel) []LintFinding {
	findings := make([]LintFinding, 0)
	for _, page := range pages {
		label := agentID + "/" + page.ID
		for _, prob := range page.Problems {
			findings = append(findings, LintFinding{
				Level:   "warning",
				Page:    label,
				Message: prob,
			})
		}
		if long := lengthWarning(page, false); long != "" {
			findings = append(findings, LintFinding{
				Level:   "warning",
				Page:    label,
				Message: long,
			})
		}
		if (page.Kind == "person" || page.Place) && page.Frontmatter.PersonID == "" {
			if _, ok := wm.Pages[page.ID]; !ok {
				findings = append(findings, LintFinding{
					Level:   "warning",
					Page:    label,
					Message: fmt.Sprintf("no world %s page with this id", page.Kind),
				})
			}
		}
	}
	return findings
}
