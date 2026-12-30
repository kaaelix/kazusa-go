package location

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
	"gopkg.in/yaml.v3"
)

func markdownUnder(root string) []string {
	var found []string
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
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".md") {
			found = append(found, p)
		}
		return nil
	})
	sort.Strings(found)
	return found
}

// PageEditRecord tracks a file rewrite for atomic rollback.
type PageEditRecord struct {
	Path   string
	Before string
	After  string
}

func undoPageEdits(edits []PageEditRecord, base string) {
	for _, e := range edits {
		_ = WritePlaceAtomic(filepath.Join(base, filepath.FromSlash(e.Path)), e.Before)
	}
}

func rewriteAllPages(files []string, base string, change func(text, file string) string) ([]PageEditRecord, error) {
	var edits []PageEditRecord
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		before := string(raw)
		after := change(before, file)
		if after != before {
			edits = append(edits, PageEditRecord{
				Path:   wikilayout.ToPosixRel(base, file),
				Before: before,
				After:  after,
			})
		}
	}
	for i, e := range edits {
		if err := WritePlaceAtomic(filepath.Join(base, filepath.FromSlash(e.Path)), e.After); err != nil {
			undoPageEdits(edits[:i], base)
			return nil, err
		}
	}
	return edits, nil
}

// OrRestore runs `mend` and restores `file` to `text` if `mend` returns an error.
func OrRestore[T any](file, text string, mend func() (T, error)) (T, error) {
	res, err := mend()
	if err != nil {
		_ = WritePlaceAtomic(file, text)
		return res, err
	}
	return res, nil
}

func placeFieldOf(file string) (placeID, parent string) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return "", ""
	}
	m := reOpeningFM.FindStringSubmatch(string(raw))
	if len(m) < 2 {
		return "", ""
	}
	var fm struct {
		PlaceID string `yaml:"place_id"`
		Parent  string `yaml:"parent"`
	}
	if err := yaml.Unmarshal([]byte(m[1]), &fm); err != nil {
		return "", ""
	}
	return fm.PlaceID, fm.Parent
}

// PlaceFile mirrors `placeFile` in kazusa-ref `location/pages.ts`.
func PlaceFile(wikiDir, id string) (string, bool) {
	dirs := wikilayout.PlaceDirs(wikiDir)
	for _, dir := range dirs {
		named := filepath.Join(dir, id+".md")
		if pid, _ := placeFieldOf(named); pid == id {
			return named, true
		}
	}
	for _, dir := range dirs {
		for _, f := range markdownUnder(dir) {
			if pid, _ := placeFieldOf(f); pid == id {
				return f, true
			}
		}
	}
	return "", false
}

// RenamePlacePages mirrors `renamePlacePages` in kazusa-ref `location/pages.ts`.
func RenamePlacePages(wikiDir string, workspaces []string, from, to, cwd string) ([]string, error) {
	if !IsValidPlaceID(to) {
		return nil, fmt.Errorf("%q can't be a place id: use lowercase letters, digits, _ or -.", to)
	}
	source, ok := PlaceFile(wikiDir, from)
	if !ok {
		return nil, fmt.Errorf("No place page for %s.", from)
	}
	target := filepath.Join(filepath.Dir(source), to+".md")
	_, existsTo := PlaceFile(wikiDir, to)
	_, statErr := os.Stat(target)
	if existsTo || statErr == nil {
		return nil, fmt.Errorf("There is already a place called %s.", to)
	}
	for _, f := range markdownUnder(wikiDir) {
		if filepath.Base(f) == to+".md" {
			return nil, fmt.Errorf("There is already a page called %s (%s).", to, wikilayout.ToPosixRel(wikiDir, f))
		}
	}
	raw, err := os.ReadFile(source)
	if err != nil {
		return nil, err
	}
	renames := map[string]string{from: to}
	if err := WritePlaceAtomic(target, RenamedText(string(raw), renames)); err != nil {
		return nil, err
	}
	_ = os.Remove(source)

	var others []string
	for _, f := range markdownUnder(wikiDir) {
		if f != target {
			others = append(others, f)
		}
	}
	change := func(text, _ string) string { return RenamedText(text, renames) }
	edits, err := rewriteAllPages(others, cwd, change)
	if err != nil {
		return nil, err
	}
	var changed []string
	for _, e := range edits {
		changed = append(changed, e.Path)
	}
	for _, ws := range workspaces {
		root := filepath.Join(ws, "wiki")
		card := ""
		for _, f := range markdownUnder(root) {
			if filepath.Base(f) == from+".md" {
				card = f
				break
			}
		}
		if card == "" {
			card = filepath.Join(root, "concepts", from+".md")
		}
		moved := filepath.Join(filepath.Dir(card), to+".md")
		if rawCard, err := os.ReadFile(card); err == nil {
			if _, mErr := os.Stat(moved); mErr != nil {
				if err := WritePlaceAtomic(moved, RenamedText(string(rawCard), renames)); err == nil {
					_ = os.Remove(card)
					changed = append(changed, wikilayout.ToPosixRel(cwd, moved))
				}
			}
		}
		wsEdits, err := rewriteAllPages(markdownUnder(root), cwd, change)
		if err != nil {
			return nil, err
		}
		for _, e := range wsEdits {
			changed = append(changed, e.Path)
		}
	}
	return changed, nil
}

var reCardName = regexp.MustCompile(`(?m)^(---\r?\n[\s\S]*?)^name:.*$`)

// RenameCards mirrors `renameCards` in kazusa-ref `location/pages.ts`.
func RenameCards(workspaces []string, id, name, cwd string) []string {
	var changed []string
	nb, _ := json.Marshal(name)
	line := "name: " + string(nb)
	for _, ws := range workspaces {
		for _, dir := range []string{"concepts", filepath.Join("entities", "places")} {
			card := filepath.Join(ws, "wiki", dir, id+".md")
			raw, err := os.ReadFile(card)
			if err != nil {
				continue
			}
			text := string(raw)
			next := reCardName.ReplaceAllString(text, "${1}"+line)
			if next == text {
				continue
			}
			if err := WritePlaceAtomic(card, next); err == nil {
				changed = append(changed, wikilayout.ToPosixRel(cwd, card))
			}
		}
	}
	return changed
}

// RemovePlacePages mirrors `removePlacePages` in kazusa-ref `location/pages.ts`.
func RemovePlacePages(wikiDir string, workspaces []string, id, file, cwd string, keepAs *string) (parent string, changed []string, err error) {
	source := file
	if source == "" {
		var ok bool
		source, ok = PlaceFile(wikiDir, id)
		if !ok {
			return "", nil, fmt.Errorf("No place page for %s.", id)
		}
	}
	raw, err := os.ReadFile(source)
	if err != nil {
		return "", nil, fmt.Errorf("No place page for %s.", id)
	}
	text := string(raw)
	_, p := placeFieldOf(source)
	if p != id {
		parent = p
	}
	if keepAs == nil {
		_ = os.Remove(source)
	} else if err := WritePlaceAtomic(source, *keepAs); err != nil {
		return "", nil, err
	}
	if _, stillExists := PlaceFile(wikiDir, id); stillExists {
		return "", []string{}, nil
	}
	page := markdown.ParsePage(text, source)
	changed, err = OrRestore(source, text, func() ([]string, error) {
		var others []string
		for _, f := range markdownUnder(wikiDir) {
			if f != source {
				others = append(others, f)
			}
		}
		mended, err := rewriteAllPages(others, cwd, func(s, _ string) string {
			return WithoutPlace(s, id, parent)
		})
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		var out []string
		for _, e := range mended {
			if !seen[e.Path] {
				seen[e.Path] = true
				out = append(out, e.Path)
			}
		}
		if keepAs != nil {
			return out, nil
		}
		wikis := append([]string{wikiDir}, func() []string {
			w := make([]string, len(workspaces))
			for i, ws := range workspaces {
				w[i] = filepath.Join(ws, "wiki")
			}
			return w
		}()...)
		for _, wiki := range wikis {
			files := markdownUnder(wiki)
			hasSameID := false
			for _, f := range files {
				if filepath.Base(f) == id+".md" {
					hasSameID = true
					break
				}
			}
			if hasSameID {
				continue
			}
			unlinked, uErr := rewriteAllPages(files, cwd, func(s, _ string) string {
				return WithoutLinks(s, id, page.Name, page.Aliases)
			})
			if uErr != nil {
				undoPageEdits(mended, cwd)
				return nil, uErr
			}
			for _, e := range unlinked {
				if !seen[e.Path] {
					seen[e.Path] = true
					out = append(out, e.Path)
				}
			}
		}
		return out, nil
	})
	return parent, changed, err
}

// UnlinkPage scrubs incoming `[[id]]` links across world and personal wikis when a non-place page is deleted
// (`unlinkPage` in kazusa-ref `location/pages.ts`).
func UnlinkPage(wikiDir string, workspaces []string, id, name string, aliases []string, cwd string) ([]string, error) {
	wikis := make([]string, 0, len(workspaces)+1)
	if wikiDir != "" {
		wikis = append(wikis, wikiDir)
	}
	for _, ws := range workspaces {
		if ws != "" {
			wikis = append(wikis, filepath.Join(ws, "wiki"))
		}
	}
	seen := make(map[string]bool)
	var changed []string
	for _, wiki := range wikis {
		files := markdownUnder(wiki)
		hasSameID := false
		for _, f := range files {
			if filepath.Base(f) == id+".md" {
				hasSameID = true
				break
			}
		}
		if hasSameID {
			continue
		}
		edits, err := rewriteAllPages(files, cwd, func(s, _ string) string {
			return WithoutLinks(s, id, name, aliases)
		})
		if err != nil {
			return changed, err
		}
		for _, e := range edits {
			if !seen[e.Path] {
				seen[e.Path] = true
				changed = append(changed, e.Path)
			}
		}
	}
	return changed, nil
}
