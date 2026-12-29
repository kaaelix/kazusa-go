package characters

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
)

// CharacterCard holds a character's raw wiki page and parsed representation.
type CharacterCard struct {
	Text string        `json:"text"`
	Page markdown.Page `json:"page"`
}

// CharacterVoice holds a character's own-eyes layer for end-of-turn reminders.
type CharacterVoice struct {
	Name string `json:"name"`
	Who  string `json:"who"`
}

// CharacterPagePath mirrors `characterPagePath` in kazusa-ref `characters/card.ts`.
func CharacterPagePath(wikiDir, id string) string {
	return wikilayout.CharacterFile(wikiDir, id)
}

// ReadCharacterCard loads a character's World Wiki page using the active wiki layout.
// Mirrors `readCharacterCard` in kazusa-ref `characters/card.ts`.
func ReadCharacterCard(wikiDir, id string) (CharacterCard, bool) {
	p := CharacterPagePath(wikiDir, id)
	raw, err := os.ReadFile(p)
	if err != nil {
		return CharacterCard{}, false
	}
	rel, err := filepath.Rel(wikiDir, p)
	if err != nil {
		rel = filepath.Base(p)
	}
	text := string(raw)
	return CharacterCard{
		Text: text,
		Page: markdown.ParsePage(text, filepath.ToSlash(rel)),
	}, true
}

// Voice mirrors `characterVoice` in kazusa-ref `characters/card.ts`.
// Extracts sections whose `Known by:` contains only the character themselves;
// falls back to `page.Lead` when none match.
func Voice(page markdown.Page) (CharacterVoice, bool) {
	var parts []string
	for _, sec := range page.Sections {
		if len(sec.KnownBy) == 0 {
			continue
		}
		onlySelf := true
		for _, k := range sec.KnownBy {
			if k != page.ID {
				onlySelf = false
				break
			}
		}
		if onlySelf {
			parts = append(parts, sec.Title+"\n\n"+strings.TrimSpace(sec.Text))
		}
	}
	who := strings.Join(parts, "\n\n")
	if who == "" {
		who = strings.TrimSpace(page.Lead)
	}
	if who == "" {
		return CharacterVoice{}, false
	}
	return CharacterVoice{Name: page.Name, Who: who}, true
}
