package memory

import (
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

type ParsedNote = markdown.Note
type HistoryLine = markdown.HistoryLine
type TieredLinks = markdown.TieredLinks

type RichPage struct {
	markdown.Page
}

// ParseRichPage delegates to markdown.ParsePage, which now implements full kazusa-ref `memory/page.ts` parsing.
func ParseRichPage(raw, relPath string) RichPage {
	return RichPage{
		Page: markdown.ParsePage(raw, relPath),
	}
}
