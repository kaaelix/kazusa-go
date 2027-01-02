package memory

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
)

// WikiKind matches `WikiKind` ("person" | "concept" | "day").
type WikiKind string

const (
	WikiKindPerson  WikiKind = "person"
	WikiKindConcept WikiKind = "concept"
	WikiKindDay     WikiKind = "day"
	WikiKindStory   WikiKind = "story"
)

// PageDirectoryMap mirrors `PAGE_DIRECTORY` in kazusa-ref `memory/source.ts`.
var PageDirectoryMap = map[WikiKind]string{
	WikiKindPerson:  "characters",
	WikiKindConcept: "concepts",
	WikiKindDay:     "days",
	WikiKindStory:   "stories",
}

var olderDirectoryMap = map[WikiKind]string{
	WikiKindPerson:  filepath.Join("entities", "characters"),
	WikiKindConcept: "concepts",
	WikiKindDay:     "days",
	WikiKindStory:   "stories",
}

// PageDirectory mirrors `pageDirectory` in kazusa-ref `memory/source.ts`.
func PageDirectory(root string, kind WikiKind, place bool) string {
	_, charsErr := os.Stat(filepath.Join(root, "characters"))
	_, entErr := os.Stat(filepath.Join(root, "entities"))
	older := charsErr != nil && entErr == nil
	if !older {
		if d, ok := PageDirectoryMap[kind]; ok {
			return d
		}
		return PageDirectoryMap[WikiKindConcept]
	}
	if place {
		return filepath.Join("entities", "places")
	}
	if d, ok := olderDirectoryMap[kind]; ok {
		return d
	}
	return olderDirectoryMap[WikiKindConcept]
}

// WikiSourceResponse mirrors `WikiSourceResponse` in kazusa-ref `memory/source.ts`.
type WikiSourceResponse struct {
	ID     string  `json:"id"`
	Path   string  `json:"path"`
	Text   string  `json:"text"`
	Exists bool    `json:"exists"`
	Hash   *string `json:"hash"`
}

// SourceConflict mirrors `SourceConflict` in kazusa-ref `memory/source.ts`.
type SourceConflict struct {
	Current WikiSourceResponse
}

func (e *SourceConflict) Error() string {
	if e.Current.Exists {
		return "This page changed since you opened it."
	}
	return "This page was removed since you opened it."
}

func findSourcePage(root, id string) string {
	name := id + ".md"
	var found string
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p != root && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && d.Name() == name {
			found = p
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// ReadSource mirrors `readSource` in kazusa-ref `memory/source.ts`.
func ReadSource(root, id string, kind WikiKind) WikiSourceResponse {
	if kind == "" {
		kind = WikiKindConcept
	}
	file := findSourcePage(root, id)
	if file == "" {
		file = filepath.Join(root, PageDirectory(root, kind, false), id+".md")
	}
	rel, err := filepath.Rel(root, file)
	if err != nil {
		rel = filepath.Base(file)
	}
	rel = filepath.ToSlash(rel)

	raw, err := os.ReadFile(file)
	if err != nil {
		return WikiSourceResponse{
			ID:     id,
			Path:   rel,
			Text:   "",
			Exists: false,
			Hash:   nil,
		}
	}
	text := string(raw)
	h := sha256Hex(text)
	return WikiSourceResponse{
		ID:     id,
		Path:   rel,
		Text:   text,
		Exists: true,
		Hash:   &h,
	}
}

// SaveSourceInput configures `SaveSource`.
type SaveSourceInput struct {
	ID      string
	Kind    WikiKind
	Text    string
	HasBase bool
	Base    *string
}

func sameHashPtr(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

// SaveSource mirrors `saveSource` in kazusa-ref `memory/source.ts`.
// With HasBase, writes only when current hash matches Base (otherwise returns *SourceConflict).
func SaveSource(root string, input SaveSourceInput, onWrite func(file, text string)) (WikiSourceResponse, error) {
	current := ReadSource(root, input.ID, input.Kind)
	if input.HasBase && !sameHashPtr(input.Base, current.Hash) {
		return WikiSourceResponse{}, &SourceConflict{Current: current}
	}
	file := filepath.Join(root, filepath.FromSlash(current.Path))
	text := input.Text
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return WikiSourceResponse{}, err
	}
	tmp := filepath.Join(filepath.Dir(file), "."+filepath.Base(file)+"."+uuid.NewString()+".tmp")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return WikiSourceResponse{}, err
	}
	if _, err := f.WriteString(text); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return WikiSourceResponse{}, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return WikiSourceResponse{}, err
	}
	if err := os.Rename(tmp, file); err != nil {
		_ = os.Remove(tmp)
		return WikiSourceResponse{}, err
	}
	if onWrite != nil {
		onWrite(file, text)
	}
	return ReadSource(root, input.ID, input.Kind), nil
}

// DeleteSourceInput configures `DeleteSource`.
type DeleteSourceInput struct {
	ID      string
	HasBase bool
	Base    *string
}

// DeleteSource mirrors `deleteSource` in kazusa-ref `memory/source.ts`.
func DeleteSource(root string, input DeleteSourceInput) (WikiSourceResponse, error) {
	current := ReadSource(root, input.ID, WikiKindConcept)
	if !current.Exists || (input.HasBase && !sameHashPtr(input.Base, current.Hash)) {
		return WikiSourceResponse{}, &SourceConflict{Current: current}
	}
	if err := os.Remove(filepath.Join(root, filepath.FromSlash(current.Path))); err != nil {
		return WikiSourceResponse{}, err
	}
	return current, nil
}
