package memory

import "github.com/f1yingbanana/kazusa-go/internal/markdown"

// Said is a stretch of a chat a page comes from (`<chat>#<first>-<last>`).
type Said = markdown.Said

// Speaker identifies who said something by id and display name.
type Speaker = markdown.Speaker

// SaidIn parses `<chat>#<first>-<last>` entries, skipping unreadable ones.
func SaidIn(listed []string) []Said {
	return markdown.SaidIn(listed)
}
