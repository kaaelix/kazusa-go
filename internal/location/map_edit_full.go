package location

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
	"gopkg.in/yaml.v3"
)

var (
	reIndentedOrDash = regexp.MustCompile(`^(\s+\S|-(\s|$))`)
	reH1InOpening    = regexp.MustCompile(`(?m)^(\s*# +)(.+?)(\s*)$`)
)

func parseYAMLMap(s string) (map[string]any, bool) {
	var m map[string]any
	if err := yaml.Unmarshal([]byte(s), &m); err != nil || m == nil {
		return nil, false
	}
	return m, true
}

func yamlScalar(v string) string {
	b, _ := yaml.Marshal(v)
	return strings.TrimRight(string(b), "\n")
}

func yamlBlock(key string, v any) []string {
	b, _ := yaml.Marshal(map[string]any{key: v})
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// WithKey mirrors `withKey` in kazusa-ref `location/map-edit.ts`.
// Replaces or removes one top-level frontmatter key and verifies no other keys were altered.
func fmtFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func sameYAMLValue(a, b any) bool {
	ab, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return reflect.DeepEqual(a, b)
	}
	return bytes.Equal(ab, bb)
}

func marshalNoEscape(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return string(bytes.TrimSuffix(buf.Bytes(), []byte("\n")))
}

func WithKey(text, key string, lines []string, hasLines bool) (string, error) {
	m := reOpeningFM.FindStringSubmatchIndex(text)
	if m == nil {
		return "", &PlaceEditError{Status: 409, Message: "A place page has no front matter."}
	}
	nl := "\n"
	if strings.Contains(text[m[0]:m[1]], "\r\n") {
		nl = "\r\n"
	}
	front := strings.Split(strings.ReplaceAll(text[m[2]:m[3]], "\r\n", "\n"), "\n")
	keyRe := regexp.MustCompile(`^` + regexp.QuoteMeta(key) + `:(\s|$)`)
	start := -1
	for i, line := range front {
		if keyRe.MatchString(line) {
			start = i
			break
		}
	}
	if start == -1 {
		if hasLines {
			front = append(front, lines...)
		}
	} else {
		end := start + 1
		for end < len(front) && reIndentedOrDash.MatchString(front[end]) {
			end++
		}
		repl := []string{}
		if hasLines {
			repl = lines
		}
		next := make([]string, 0, len(front)-(end-start)+len(repl))
		next = append(next, front[:start]...)
		next = append(next, repl...)
		next = append(next, front[end:]...)
		front = next
	}
	out := "---" + nl + strings.Join(front, nl) + nl + "---" + nl + text[m[1]:]

	before, okB := parseYAMLMap(strings.ReplaceAll(text[m[2]:m[3]], "\r\n", "\n"))
	after, okA := parseYAMLMap(strings.Join(front, "\n"))
	var wanted any
	wantPresent := hasLines && len(lines) > 0
	if wantPresent {
		if wm, ok := parseYAMLMap(strings.Join(lines, "\n")); ok {
			wanted, wantPresent = wm[key]
		} else {
			wantPresent = false
		}
	}
	afterVal, afterPresent := after[key]
	if !okB || !okA || afterPresent != wantPresent || (wantPresent && !sameYAMLValue(afterVal, wanted)) {
		return "", &PlaceEditError{
			Status:  409,
			Message: fmt.Sprintf("A place page's `%s` is written in a way the map editor can't change safely; edit it in the Wiki.", key),
		}
	}
	for k, v := range before {
		if k == key {
			continue
		}
		av, ok := after[k]
		if !ok || !sameYAMLValue(v, av) {
			return "", &PlaceEditError{
				Status:  409,
				Message: fmt.Sprintf("A place page's `%s` is written in a way the map editor can't change safely; edit it in the Wiki.", key),
			}
		}
	}
	for k := range after {
		if k == key {
			continue
		}
		if _, ok := before[k]; !ok {
			return "", &PlaceEditError{
				Status:  409,
				Message: fmt.Sprintf("A place page's `%s` is written in a way the map editor can't change safely; edit it in the Wiki.", key),
			}
		}
	}
	return out, nil
}

// OptionalString distinguishes omitted JSON fields (`Set == false`) from explicit `null` (`Set == true, Value == nil`)
// and string values (`Set == true, Value != nil`), matching TypeScript `string | null | undefined`.
type OptionalString struct {
	Set   bool
	Value *string
}

func SomeString(s string) OptionalString { return OptionalString{Set: true, Value: &s} }
func NullString() OptionalString         { return OptionalString{Set: true, Value: nil} }

func (o *OptionalString) UnmarshalJSON(data []byte) error {
	o.Set = true
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		o.Value = nil
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	o.Value = &s
	return nil
}

func (o OptionalString) MarshalJSON() ([]byte, error) {
	if !o.Set || o.Value == nil {
		return []byte("null"), nil
	}
	return json.Marshal(*o.Value)
}

// WithPositionStrict mirrors `withPosition` in kazusa-ref `location/map-edit.ts:129-145`.
// If `plane` is omitted (`!plane.Set`) it keeps the existing plane; explicit `null` or `""` removes plane.
func WithPositionStrict(text string, x, y float64, plane OptionalString) (string, error) {
	m := reOpeningFM.FindStringSubmatchIndex(text)
	if m == nil {
		return "", &PlaceEditError{Status: 409, Message: "This place's page has front matter that doesn't read; fix it in the Wiki first."}
	}
	fm, ok := parseYAMLMap(strings.ReplaceAll(text[m[2]:m[3]], "\r\n", "\n"))
	if !ok {
		return "", &PlaceEditError{Status: 409, Message: "This place's page has front matter that doesn't read; fix it in the Wiki first."}
	}
	kept := ""
	if mp, ok := fm["map"].(map[string]any); ok {
		if pl, ok := mp["plane"].(string); ok {
			kept = pl
		}
	}
	usePlane := kept
	if plane.Set {
		if plane.Value == nil {
			usePlane = ""
		} else {
			usePlane = *plane.Value
		}
	}
	planePart := ""
	if usePlane != "" {
		planePart = "plane: " + yamlScalar(usePlane) + ", "
	}
	return WithKey(text, "map", []string{fmt.Sprintf("map: { %sx: %s, y: %s }", planePart, fmtFloat(x), fmtFloat(y))}, true)
}

// WithNameStrict mirrors `withName` in kazusa-ref `location/map-edit.ts`.
// Keeps the old name as an alias and updates the H1 heading if it matched.
func WithNameStrict(text, id, name string) (string, error) {
	m := reOpeningFM.FindStringSubmatchIndex(text)
	if m == nil {
		return "", &PlaceEditError{Status: 409, Message: fmt.Sprintf("%s's page has front matter that doesn't read; fix it in the Wiki first.", id)}
	}
	fm, ok := parseYAMLMap(strings.ReplaceAll(text[m[2]:m[3]], "\r\n", "\n"))
	if !ok {
		return "", &PlaceEditError{Status: 409, Message: fmt.Sprintf("%s's page has front matter that doesn't read; fix it in the Wiki first.", id)}
	}
	old := ""
	if s, ok := fm["name"].(string); ok {
		old = strings.TrimSpace(s)
	}
	if old == name {
		return text, nil
	}
	var listed []string
	switch v := fm["aliases"].(type) {
	case []any:
		for _, item := range v {
			listed = append(listed, fmt.Sprintf("%v", item))
		}
	case string:
		listed = []string{v}
	}
	var aliases []string
	for _, a := range listed {
		if !strings.EqualFold(a, name) {
			aliases = append(aliases, a)
		}
	}
	if old != "" && !strings.EqualFold(old, name) {
		hasOld := false
		for _, a := range aliases {
			if strings.EqualFold(a, old) {
				hasOld = true
				break
			}
		}
		if !hasOld {
			aliases = append(aliases, old)
		}
	}
	nb := marshalNoEscape(name)
	next, err := WithKey(text, "name", []string{"name: " + nb}, true)
	if err != nil {
		return "", err
	}
	next, err = WithKey(next, "aliases", yamlBlock("aliases", aliases), len(aliases) > 0)
	if err != nil {
		return "", err
	}
	m2 := reOpeningFM.FindStringSubmatchIndex(next)
	body := next[m2[1]:]
	opening := strings.Split(body, "\n## ")[0]
	if loc := reH1InOpening.FindStringSubmatchIndex(opening); loc != nil && opening[loc[4]:loc[5]] == old {
		body = body[:loc[4]] + name + body[loc[5]:]
		return next[:m2[1]] + body, nil
	}
	return next, nil
}

// PlaceCreateSpec describes a new place created by `ApplyPlaceEdit`.
type PlaceCreateSpec struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Parent       string   `json:"parent,omitempty"`
	EntryMinutes *float64 `json:"entryMinutes,omitempty"`
	Plane        string   `json:"plane,omitempty"`
	X            float64  `json:"x"`
	Y            float64  `json:"y"`
}

// PlaceMapCoordPatch describes a map position update (`!Plane.Set` keeps existing plane; `null`/`""` removes it).
type PlaceMapCoordPatch struct {
	X     float64        `json:"x"`
	Y     float64        `json:"y"`
	Plane OptionalString `json:"plane,omitempty"`
}

// PlaceUpdateSpec describes updates to an existing place (`!Parent.Set` keeps existing parent; `null`/`""` removes it).
type PlaceUpdateSpec struct {
	Name         *string             `json:"name,omitempty"`
	Parent       OptionalString      `json:"parent,omitempty"`
	EntryMinutes *float64            `json:"entryMinutes,omitempty"`
	Map          *PlaceMapCoordPatch `json:"map,omitempty"`
}

// PlaceRoadSpec describes creating/updating/removing a road between two places.
type PlaceRoadSpec struct {
	A    string         `json:"a"`
	B    string         `json:"b"`
	On   string         `json:"on"`
	Ways []markdown.Way `json:"ways"`
	Note string         `json:"note,omitempty"`
}

// PlaceEditSpec mirrors `PlaceEdit` in kazusa-ref `location/map-edit.ts`.
type PlaceEditSpec struct {
	Create []PlaceCreateSpec          `json:"create"`
	Update map[string]PlaceUpdateSpec `json:"update"`
	Roads  []PlaceRoadSpec            `json:"roads"`
	Remove []string                   `json:"remove"`
}

// PlaceEditOutcome mirrors the return value of `applyPlaceEdit`.
type PlaceEditOutcome struct {
	Changed []string `json:"changed"`
	Renamed []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"renamed"`
	Skipped []string `json:"skipped"`
	Remove  []string `json:"remove"`
}

func withConnections(text, id string, keep func(items []map[string]any) []map[string]any) (string, error) {
	m := reOpeningFM.FindStringSubmatchIndex(text)
	if m == nil {
		return "", &PlaceEditError{Status: 409, Message: fmt.Sprintf("%s's page has front matter that doesn't read; fix it in the Wiki first.", id)}
	}
	fm, ok := parseYAMLMap(strings.ReplaceAll(text[m[2]:m[3]], "\r\n", "\n"))
	if !ok {
		return "", &PlaceEditError{Status: 409, Message: fmt.Sprintf("%s's page has front matter that doesn't read; fix it in the Wiki first.", id)}
	}
	var items []map[string]any
	if raw, ok := fm["connections"].([]any); ok {
		for _, it := range raw {
			if mm, ok := it.(map[string]any); ok {
				items = append(items, mm)
			}
		}
	}
	next := keep(items)
	if reflect.DeepEqual(next, items) {
		return text, nil
	}
	return WithKey(text, "connections", yamlBlock("connections", next), len(next) > 0)
}

func newPlaceText(p PlaceCreateSpec) string {
	em := 1.0
	if p.EntryMinutes != nil {
		em = *p.EntryMinutes
	}
	fm := map[string]any{
		"name":          p.Name,
		"place_id":      p.ID,
		"entry_minutes": em,
	}
	if p.Parent != "" {
		fm["parent"] = p.Parent
	}
	b, _ := yaml.Marshal(fm)
	planePart := ""
	if p.Plane != "" {
		planePart = "plane: " + yamlScalar(p.Plane) + ", "
	}
	return fmt.Sprintf("---\n%smap: { %sx: %s, y: %s }\n---\n\n# %s\n", string(b), planePart, fmtFloat(p.X), fmtFloat(p.Y), p.Name)
}

// ApplyPlaceEdit mirrors `applyPlaceEdit` in kazusa-ref `location/map-edit.ts`.
func ApplyPlaceEdit(wikiDir string, wm *FullWorldMap, edit PlaceEditSpec, cwd string) (PlaceEditOutcome, error) {
	// Validate IDs up front to prevent path traversal (`create[].id` -> filepath.Join(dir, id+".md")).
	for _, c := range edit.Create {
		if !IsValidPlaceID(c.ID) {
			return PlaceEditOutcome{}, &PlaceEditError{Status: 400, Message: fmt.Sprintf("Invalid place id %q.", c.ID)}
		}
		if c.Parent != "" && !IsValidPlaceID(c.Parent) {
			return PlaceEditOutcome{}, &PlaceEditError{Status: 400, Message: fmt.Sprintf("Invalid parent id %q.", c.Parent)}
		}
	}
	for id, u := range edit.Update {
		if !IsValidPlaceID(id) {
			return PlaceEditOutcome{}, &PlaceEditError{Status: 400, Message: fmt.Sprintf("Invalid place id %q.", id)}
		}
		if u.Parent.Set && u.Parent.Value != nil && *u.Parent.Value != "" && !IsValidPlaceID(*u.Parent.Value) {
			return PlaceEditOutcome{}, &PlaceEditError{Status: 400, Message: fmt.Sprintf("Invalid parent id %q.", *u.Parent.Value)}
		}
	}
	for _, id := range edit.Remove {
		if !IsValidPlaceID(id) {
			return PlaceEditOutcome{}, &PlaceEditError{Status: 400, Message: fmt.Sprintf("Invalid place id %q.", id)}
		}
	}
	places := map[string]Place{}
	if wm != nil {
		places = wm.Places
	}
	created := map[string]PlaceCreateSpec{}
	for _, p := range edit.Create {
		if _, dup := created[p.ID]; dup {
			return PlaceEditOutcome{}, &PlaceEditError{Status: 400, Message: "Two new places have the same id."}
		}
		created[p.ID] = p
	}
	taken := map[string]bool{}
	_ = filepath.WalkDir(wikiDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p != wikiDir && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".md") {
			taken[strings.TrimSuffix(d.Name(), ".md")] = true
		}
		return nil
	})
	for id := range created {
		_, onMap := places[id]
		if onMap || taken[id] {
			return PlaceEditOutcome{}, &PlaceEditError{
				Status:  409,
				Message: fmt.Sprintf("There is already a page called %s. Give the new place another name.", id),
			}
		}
	}
	exists := func(id string) bool {
		_, a := places[id]
		_, b := created[id]
		return a || b
	}
	skipped := map[string]bool{}
	parents := map[string]string{}
	for id, p := range places {
		parents[id] = p.Parent
	}
	for id, p := range created {
		if p.Parent != "" && !exists(p.Parent) {
			return PlaceEditOutcome{}, &PlaceEditError{Status: 409, Message: fmt.Sprintf("%s isn't on the map anymore.", p.Parent)}
		}
		parents[id] = p.Parent
	}
	activeUpdates := map[string]PlaceUpdateSpec{}
	for id, u := range edit.Update {
		if !exists(id) {
			skipped[id] = true
			continue
		}
		if u.Parent.Set && u.Parent.Value != nil && *u.Parent.Value != "" && !exists(*u.Parent.Value) {
			skipped[*u.Parent.Value] = true
			continue
		}
		if u.Parent.Set {
			if u.Parent.Value == nil {
				parents[id] = ""
			} else {
				parents[id] = *u.Parent.Value
			}
		}
		activeUpdates[id] = u
	}
	for id := range parents {
		seen := map[string]bool{id: true}
		for up := parents[id]; up != ""; up = parents[up] {
			if seen[up] {
				return PlaceEditOutcome{}, &PlaceEditError{Status: 400, Message: fmt.Sprintf("%s would end up inside itself. Move it somewhere else first.", id)}
			}
			seen[up] = true
		}
	}
	for _, road := range edit.Roads {
		if road.A == road.B || (road.On != road.A && road.On != road.B) {
			return PlaceEditOutcome{}, &PlaceEditError{
				Status:  400,
				Message: fmt.Sprintf("A road joins two places and is written on one of them: %s, %s, on %s.", road.A, road.B, road.On),
			}
		}
	}

	fileOf := map[string]string{}
	texts := map[string]string{}
	readPage := func(id string) (string, string, error) {
		file, ok := fileOf[id]
		if !ok {
			file, ok = PlaceFile(wikiDir, id)
			if !ok {
				return "", "", &PlaceEditError{Status: 409, Message: fmt.Sprintf("%s's page isn't in the wiki.", id)}
			}
			fileOf[id] = file
		}
		if t, ok := texts[file]; ok {
			return file, t, nil
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			return "", "", err
		}
		return file, string(raw), nil
	}
	change := func(id string, fn func(string) (string, error)) error {
		file, t, err := readPage(id)
		if err != nil {
			return err
		}
		next, err := fn(t)
		if err != nil {
			return err
		}
		texts[file] = next
		return nil
	}

	dir := wikilayout.NewPlaceDir(wikiDir)
	fresh := map[string]bool{}
	for id, p := range created {
		file := filepath.Join(dir, id+".md")
		fileOf[id] = file
		fresh[file] = true
		texts[file] = newPlaceText(p)
	}

	outcome := PlaceEditOutcome{
		Changed: []string{},
		Renamed: []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}{},
		Skipped: []string{},
		Remove:  []string{},
	}
	for id, u := range activeUpdates {
		if u.Name != nil {
			_, before, err := readPage(id)
			if err != nil {
				return PlaceEditOutcome{}, err
			}
			if err := change(id, func(t string) (string, error) { return WithNameStrict(t, id, *u.Name) }); err != nil {
				return PlaceEditOutcome{}, err
			}
			_, after, _ := readPage(id)
			if _, isNew := created[id]; after != before && !isNew {
				outcome.Renamed = append(outcome.Renamed, struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				}{ID: id, Name: *u.Name})
			}
		}
		if u.Parent.Set {
			if err := change(id, func(t string) (string, error) {
				if u.Parent.Value == nil || *u.Parent.Value == "" {
					return WithKey(t, "parent", nil, false)
				}
				return WithKey(t, "parent", []string{"parent: " + yamlScalar(*u.Parent.Value)}, true)
			}); err != nil {
				return PlaceEditOutcome{}, err
			}
		}
		if u.EntryMinutes != nil {
			if err := change(id, func(t string) (string, error) {
				return WithKey(t, "entry_minutes", []string{"entry_minutes: " + fmtFloat(*u.EntryMinutes)}, true)
			}); err != nil {
				return PlaceEditOutcome{}, err
			}
		}
		if u.Map != nil {
			if err := change(id, func(t string) (string, error) {
				return WithPositionStrict(t, u.Map.X, u.Map.Y, u.Map.Plane)
			}); err != nil {
				return PlaceEditOutcome{}, err
			}
		}
	}

	for _, road := range edit.Roads {
		if !exists(road.A) || !exists(road.B) || !exists(road.On) {
			if !exists(road.A) {
				skipped[road.A] = true
			}
			if !exists(road.B) {
				skipped[road.B] = true
			}
			if !exists(road.On) {
				skipped[road.On] = true
			}
			continue
		}
		drop := func(other string) func([]map[string]any) []map[string]any {
			return func(items []map[string]any) []map[string]any {
				var out []map[string]any
				for _, it := range items {
					if fmt.Sprintf("%v", it["to"]) != other {
						out = append(out, it)
					}
				}
				return out
			}
		}
		if err := change(road.A, func(t string) (string, error) { return withConnections(t, road.A, drop(road.B)) }); err != nil {
			return PlaceEditOutcome{}, err
		}
		if err := change(road.B, func(t string) (string, error) { return withConnections(t, road.B, drop(road.A)) }); err != nil {
			return PlaceEditOutcome{}, err
		}
		if len(road.Ways) == 0 {
			continue
		}
		to := road.B
		if road.On == road.B {
			to = road.A
		}
		ways := make([]map[string]any, len(road.Ways))
		for i, w := range road.Ways {
			ways[i] = map[string]any{"by": w.By, "minutes": w.Minutes}
		}
		entry := map[string]any{"to": to, "ways": ways}
		if road.Note != "" {
			entry["note"] = road.Note
		}
		if err := change(road.On, func(t string) (string, error) {
			return withConnections(t, road.On, func(items []map[string]any) []map[string]any {
				return append(items, entry)
			})
		}); err != nil {
			return PlaceEditOutcome{}, err
		}
	}

	for file, text := range texts {
		isNew := fresh[file]
		if !isNew {
			if raw, err := os.ReadFile(file); err == nil && string(raw) == text {
				continue
			}
		}
		if isNew {
			if _, err := os.Stat(file); err == nil {
				return PlaceEditOutcome{}, &PlaceEditError{Status: 409, Message: fmt.Sprintf("%s already exists.", filepath.Base(file))}
			}
		}
		if err := WritePlaceAtomic(file, text); err != nil {
			return PlaceEditOutcome{}, err
		}
		outcome.Changed = append(outcome.Changed, wikilayout.ToPosixRel(cwd, file))
	}
	for _, id := range edit.Remove {
		if _, ok := places[id]; ok {
			outcome.Remove = append(outcome.Remove, id)
		} else {
			skipped[id] = true
		}
	}
	for id := range skipped {
		outcome.Skipped = append(outcome.Skipped, id)
	}
	return outcome, nil
}
