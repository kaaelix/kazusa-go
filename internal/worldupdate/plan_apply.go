package worldupdate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

type Outcome string

const (
	OutcomeAdded       Outcome = "added"
	OutcomeUpdated     Outcome = "updated"
	OutcomeMerged      Outcome = "merged"
	OutcomeConflict    Outcome = "conflict"
	OutcomeRemoved     Outcome = "removed"
	OutcomeOrphaned    Outcome = "orphaned"
	OutcomeKeptDeleted Outcome = "kept-deleted"
	OutcomeForgotten   Outcome = "forgotten"
)

type Change struct {
	Path             string         `json:"path"`
	Outcome          Outcome        `json:"outcome"`
	From             string         `json:"from,omitempty"`
	Conflicts        []PartConflict `json:"conflicts,omitempty"`
	Text             *string        `json:"text,omitempty"`
	CopyFromTemplate bool           `json:"copyFromTemplate,omitempty"`
	Reason           string         `json:"reason,omitempty"`
	BeforeThisUpdate bool           `json:"beforeThisUpdate,omitempty"`
}

type Area struct {
	Area       string          `json:"area"`
	Counts     map[Outcome]int `json:"counts"`
	Characters int             `json:"characters,omitempty"`
}

type Plan struct {
	Renames           map[string]string `json:"renames"`
	PendingRenames    map[string]string `json:"pendingRenames"`
	Areas             []Area            `json:"areas"`
	Changes           []Change          `json:"changes"`
	KeptTheirs        int               `json:"keptTheirs"`
	NewCharacters     []string          `json:"newCharacters"`
	RemovedCharacters []string          `json:"removedCharacters"`
	Arranged          int               `json:"arranged"`
	ArrangedMoved     int               `json:"arrangedMoved"`
}

type ReportConflict struct {
	Path    string         `json:"path"`
	Parts   []PartConflict `json:"parts"`
	Written string         `json:"written"`
}

type ReportOrphan struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type Report struct {
	From              string            `json:"from"`
	To                string            `json:"to"`
	Version           string            `json:"version"`
	Layout            string            `json:"layout"`
	Counts            map[Outcome]int   `json:"counts"`
	Conflicts         []ReportConflict  `json:"conflicts"`
	Orphaned          []ReportOrphan    `json:"orphaned"`
	KeptDeleted       []string          `json:"keptDeleted"`
	NewCharacters     []string          `json:"newCharacters"`
	RemovedCharacters []string          `json:"removedCharacters"`
	Renames           map[string]string `json:"renames"`
}

var (
	reOlder     = regexp.MustCompile(`^(shared/wiki|workspaces/[^/]+/wiki)/(entities/characters|entities/places|entities/concepts|groups)/([^/]+)$`)
	reCharPage  = regexp.MustCompile(`^shared/wiki/(?:entities/)?characters/([^/]+)\.md$`)
	rePlacePage = regexp.MustCompile(`^shared/wiki/(?:entities/places|concepts)/([^/]+)\.md$`)
	reCardPage  = regexp.MustCompile(`^workspaces/[^/]+/wiki/(?:entities/places|concepts)/([^/]+)\.md$`)
	rePersonal  = regexp.MustCompile(`^workspaces/[^/]+/(wiki/|MEMORY\.md$)`)
	reSharedID  = regexp.MustCompile(`^shared/wiki/(?:.+/)?([^/]+)\.md$`)
	reCardFile  = regexp.MustCompile(`^workspaces/([^/]+)/(IDENTITY|SOUL)\.md$`)
	reMapLine   = regexp.MustCompile(`(?m)^map:.*$`)
	reNameLine  = regexp.MustCompile(`(?m)^name:.*$`)
	rePageID    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
)

func UpgradedPath(file string) string {
	m := reOlder.FindStringSubmatch(file)
	if len(m) != 4 {
		return file
	}
	folder := "concepts"
	if m[2] == "entities/characters" {
		folder = "characters"
	}
	return m[1] + "/" + folder + "/" + m[3]
}

func renamedPath(file string, renames map[string]string, upgraded bool) string {
	re := regexp.MustCompile(`^(.*\/wiki\/entities\/places\/)([^/]+)\.md$`)
	if upgraded {
		re = regexp.MustCompile(`^(.*\/wiki\/(?:entities\/places|concepts)\/)([^/]+)\.md$`)
	}
	m := re.FindStringSubmatch(file)
	if len(m) != 3 {
		return file
	}
	if to, ok := renames[m[2]]; ok && to != "" {
		return m[1] + to + ".md"
	}
	return file
}

func AreaOf(file string) (area, character string) {
	parts := strings.Split(file, "/")
	prefixLen := 1
	if parts[0] == "workspaces" && len(parts) > 1 {
		character = parts[1]
		prefixLen = 2
	}
	prefix := append([]string(nil), parts[:prefixLen]...)
	if character != "" {
		prefix = []string{"workspaces", "*"}
	}
	rest := parts[prefixLen:]
	if len(rest) == 0 {
		return file, character
	}
	keep := 1
	if rest[0] == "wiki" {
		keep = 2
		if len(rest) > 1 && rest[1] == "entities" {
			keep = 3
		}
	}
	if keep > len(rest) {
		keep = len(rest)
	}
	return strings.Join(append(prefix, rest[:keep]...), "/"), character
}

func areasOf(changes []Change) []Area {
	type agg struct {
		counts map[Outcome]int
		chars  map[string]bool
	}
	by := make(map[string]*agg)
	for _, ch := range changes {
		a, c := AreaOf(ch.Path)
		e, ok := by[a]
		if !ok {
			e = &agg{counts: make(map[Outcome]int), chars: make(map[string]bool)}
			by[a] = e
		}
		e.counts[ch.Outcome]++
		if c != "" {
			e.chars[c] = true
		}
	}
	total := func(m map[Outcome]int) int {
		sum := 0
		for _, n := range m {
			sum += n
		}
		return sum
	}
	out := make([]Area, 0, len(by))
	for a, e := range by {
		out = append(out, Area{Area: a, Counts: e.counts, Characters: len(e.chars)})
	}
	sort.Slice(out, func(i, j int) bool { return total(out[i].Counts) > total(out[j].Counts) })
	return out
}

func ownerOf(file string) Owner {
	if rePersonal.MatchString(file) {
		return OwnerPersonal
	}
	return OwnerWorld
}

func isPlace(file, text string) bool {
	return strings.Contains(file, "/entities/places/") || (text != "" && wikilayout.HasPlace(text))
}

func renamesOf(template Tree) map[string]string {
	raw, ok := template.Text("package.json")
	if !ok {
		return map[string]string{}
	}
	var pkg struct {
		Kazusa struct {
			Renames map[string]string `json:"renames"`
		} `json:"kazusa"`
	}
	if err := json.Unmarshal([]byte(raw), &pkg); err != nil || len(pkg.Kazusa.Renames) == 0 {
		return map[string]string{}
	}
	pages := make(map[string]bool)
	for f := range template.IDs() {
		if m := reSharedID.FindStringSubmatch(f); len(m) == 2 {
			pages[m[1]] = true
		}
	}
	out := make(map[string]string)
	for from, to := range pkg.Kazusa.Renames {
		if !pages[from] && rePageID.MatchString(to) {
			out[from] = to
		}
	}
	return out
}

func mapped(files []string, where func(string) string) map[string]string {
	rank := func(f string) int {
		at := where(f)
		if at == f {
			return 0
		}
		if filepath.Base(at) == filepath.Base(f) {
			return 1
		}
		return 2
	}
	sorted := append([]string(nil), files...)
	sort.SliceStable(sorted, func(i, j int) bool { return rank(sorted[i]) < rank(sorted[j]) })
	out := make(map[string]string, len(sorted))
	for _, f := range sorted {
		at := where(f)
		if _, exists := out[at]; exists {
			out[f] = f
		} else {
			out[at] = f
		}
	}
	return out
}

func mapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

var (
	publishedMu sync.Mutex
	publishedID = map[string]string{}
)

func publishedBlobID(file string, raw []byte, own string) string {
	rule, ok := world.LookupReleaseRule(file)
	if !ok || (rule.Kind != "picture" && rule.Kind != "voice") {
		return own
	}
	publishedMu.Lock()
	if id, cached := publishedID[own]; cached {
		publishedMu.Unlock()
		return id
	}
	publishedMu.Unlock()
	id := own
	if plain, err := world.PlainArt(file, raw); err == nil {
		id = BlobID(plain)
	}
	publishedMu.Lock()
	publishedID[own] = id
	publishedMu.Unlock()
	return id
}

func withUnsent(theirs, mine, sent map[string]any) (map[string]any, bool) {
	out := make(map[string]any, len(theirs)+len(mine))
	for k, v := range theirs {
		out[k] = v
	}
	for k, v := range mine {
		next, hasNext := theirs[k]
		was, hasWas := sent[k]
		vm, vIsMap := v.(map[string]any)
		wm, wIsMap := was.(map[string]any)
		nm, nIsMap := next.(map[string]any)
		if vIsMap && hasWas && wIsMap && hasNext && nIsMap {
			inner, ok := withUnsent(nm, vm, wm)
			if !ok {
				return nil, false
			}
			out[k] = inner
		} else if reflect.DeepEqual(next, was) {
			out[k] = v
		} else if !reflect.DeepEqual(v, was) {
			return nil, false
		}
	}
	return out, true
}

type liveSideInfo struct {
	id        string
	isWhole   bool
	hasWhole  bool
	updatedTo func(release string) (string, bool)
}

func inspectLiveSide(file string, raw []byte, tHash, bHash string) liveSideInfo {
	own := BlobID(raw)
	if own == tHash || own == bHash {
		return liveSideInfo{id: own}
	}
	if sent, ok := world.ReleasedSettings(file, string(raw)); ok {
		var mine, was map[string]any
		if json.Unmarshal(raw, &mine) == nil && json.Unmarshal([]byte(sent), &was) == nil {
			mergedSelf, okSelf := withUnsent(was, mine, was)
			return liveSideInfo{
				id:       BlobID([]byte(sent)),
				isWhole:  okSelf && reflect.DeepEqual(mergedSelf, was),
				hasWhole: true,
				updatedTo: func(release string) (string, bool) {
					var theirs map[string]any
					if json.Unmarshal([]byte(release), &theirs) != nil {
						return "", false
					}
					next, ok := withUnsent(theirs, mine, was)
					if !ok {
						return "", false
					}
					b, err := json.MarshalIndent(next, "", "  ")
					if err != nil {
						return "", false
					}
					return string(b) + "\n", true
				},
			}
		}
	}
	return liveSideInfo{id: publishedBlobID(file, raw, own)}
}

// PlanUpdate computes a full three-way update plan without modifying disk (`world-update/plan.ts`).
func PlanUpdate(live string, template, base Tree, layout string) Plan {
	renames := renamesOf(template)
	twoFolders := func(t Tree) bool {
		for f := range t.IDs() {
			if strings.HasPrefix(f, "shared/wiki/characters/") {
				return true
			}
		}
		return false
	}
	upgrade := twoFolders(template) && !twoFolders(base)
	inConcepts := twoFolders(template)
	where := func(f string) string {
		if upgrade {
			f = UpgradedPath(f)
		}
		return renamedPath(f, renames, inConcepts)
	}

	liveFiles := mapped(FilesOf(live), where)
	baseOriginal := mapped(mapKeys(base.IDs()), where)
	tIDs := template.IDs()
	bIDs := base.IDs()

	folds := func(id string) bool {
		if !upgrade {
			return false
		}
		if _, ok := tIDs["shared/wiki/characters/"+id+".md"]; !ok {
			return false
		}
		_, hasID := tIDs["workspaces/"+id+"/IDENTITY.md"]
		_, hasSoul := tIDs["workspaces/"+id+"/SOUL.md"]
		return !hasID && !hasSoul
	}
	readLive := func(f string) string {
		raw, err := os.ReadFile(filepath.Join(live, filepath.FromSlash(f)))
		if err != nil {
			return ""
		}
		return string(raw)
	}
	asFolded := func(file, text string, cardRead func(string) string) string {
		if !upgrade || !strings.HasPrefix(file, "shared/wiki/") || !strings.HasSuffix(file, ".md") {
			return text
		}
		rel := strings.TrimPrefix(file, "shared/wiki/")
		if rel == "INDEX.md" {
			return text
		}
		kind := characters.FoldKindFromPath(rel)
		id := strings.TrimSuffix(filepath.Base(rel), ".md")
		var card characters.Card
		if kind == characters.FoldKindPerson && folds(id) {
			card.Identity = cardRead("workspaces/" + id + "/IDENTITY.md")
			card.Soul = cardRead("workspaces/" + id + "/SOUL.md")
		}
		return characters.ConvertPage(text, kind, id, card)
	}
	foldedCard := func(f string) bool {
		m := reCardFile.FindStringSubmatch(f)
		return len(m) == 3 && folds(m[1])
	}
	liveText := func(f string) string {
		orig := liveFiles[f]
		return location.RenamedText(asFolded(orig, readLive(orig), readLive), renames)
	}
	baseText := func(f string) (string, bool) {
		orig := baseOriginal[f]
		txt, ok := base.Text(orig)
		if !ok {
			return "", false
		}
		return location.RenamedText(asFolded(orig, txt, func(c string) string {
			s, _ := base.Text(c)
			return s
		}), renames), true
	}
	templateText := func(f string) string { s, _ := template.Text(f); return s }
	cardNamed := func(file, text string) string {
		m := reCardPage.FindStringSubmatch(file)
		if len(m) != 2 {
			return text
		}
		page, ok := template.Text("shared/wiki/concepts/" + m[1] + ".md")
		if !ok {
			page, ok = template.Text("shared/wiki/entities/places/" + m[1] + ".md")
		}
		if !ok {
			return text
		}
		if nameLine := reNameLine.FindString(page); nameLine != "" {
			return reNameLine.ReplaceAllString(text, nameLine)
		}
		return text
	}

	allSet := make(map[string]bool)
	for f := range liveFiles {
		allSet[f] = true
	}
	for f := range tIDs {
		allSet[f] = true
	}
	for f := range baseOriginal {
		allSet[f] = true
	}
	all := make([]string, 0, len(allSet))
	for f := range allSet {
		all = append(all, f)
	}
	sort.Strings(all)

	charsIn := func(m map[string]string) map[string]bool {
		out := make(map[string]bool)
		for f := range m {
			if cm := reCharPage.FindStringSubmatch(f); len(cm) == 2 {
				out[cm[1]] = true
			}
		}
		return out
	}
	before := charsIn(liveFiles)
	after := charsIn(tIDs)
	inBase := charsIn(baseOriginal)
	ofDeleted := func(f string) bool {
		id := ""
		if cm := reCharPage.FindStringSubmatch(f); len(cm) == 2 {
			id = cm[1]
		} else if strings.HasPrefix(f, "workspaces/") {
			parts := strings.Split(f, "/")
			if len(parts) > 1 {
				id = parts[1]
			}
		}
		return id != "" && inBase[id] && !before[id]
	}

	var changes []Change
	keptTheirs := 0
	arranged := 0
	arrangedMoved := 0

	for _, file := range all {
		origL, inL := liveFiles[file]
		tHash, inT := tIDs[file]
		origB, inB := baseOriginal[file]
		bHash := ""
		if inB {
			bHash = bIDs[origB]
		}
		from := ""
		if inL && origL != file {
			from = origL
		}
		md := strings.HasSuffix(file, ".md")

		if file == "package.json" {
			if !inT || !inL {
				continue
			}
			next := templateText(file)
			if next != readLive(file) {
				changes = append(changes, Change{Path: file, Outcome: OutcomeUpdated, Text: &next})
			}
			continue
		}
		if !inT && !inL {
			continue
		}
		if inT && !inL {
			if ofDeleted(file) || (inB && tHash != bHash) {
				changes = append(changes, Change{Path: file, Outcome: OutcomeKeptDeleted})
			} else if !inB {
				changes = append(changes, Change{Path: file, Outcome: OutcomeAdded, CopyFromTemplate: true})
			}
			continue
		}
		if !inT && inL && foldedCard(file) {
			changes = append(changes, Change{Path: file, Outcome: OutcomeRemoved, From: from})
			continue
		}
		if !inT && inL {
			if !inB {
				if from != "" {
					txt := cardNamed(file, liveText(file))
					changes = append(changes, Change{Path: file, Outcome: OutcomeUpdated, From: from, Text: &txt})
				}
				continue
			}
			unchanged := false
			if md {
				if bt, ok := baseText(file); ok {
					unchanged = SameMarkdown(liveText(file), bt, "fm:map")
				}
			} else {
				raw, _ := os.ReadFile(filepath.Join(live, filepath.FromSlash(origL)))
				here := inspectLiveSide(file, raw, tHash, bHash)
				unchanged = here.id == bHash && (!here.hasWhole || here.isWhole)
			}
			if unchanged {
				changes = append(changes, Change{Path: file, Outcome: OutcomeRemoved, From: from})
			} else {
				changes = append(changes, Change{Path: file, Outcome: OutcomeOrphaned, From: from, Reason: "the creator removed it; it changed here"})
			}
			continue
		}

		policy := MergePolicy{Owner: ownerOf(file), Layout: layout}
		if md {
			t := templateText(file)
			l := liveText(file)
			b, hasB := "", false
			if inB {
				b, hasB = baseText(file)
			}
			lm, tm, bm := reMapLine.FindString(l), reMapLine.FindString(t), reMapLine.FindString(b)
			if rePlacePage.MatchString(file) && lm != "" && lm != bm {
				arranged++
				if tm != bm && tm != lm {
					arrangedMoved++
				}
			}
			if SameMarkdown(l, t) && from == "" {
				continue
			}
			var basePtr *string
			if hasB {
				basePtr = &b
			}
			merged := MergeMarkdown(basePtr, t, l, policy)
			keptTheirs += merged.KeptTheirs
			if SameMarkdown(merged.Text, l) && from == "" && len(merged.Conflicts) == 0 {
				continue
			}
			outcome := OutcomeMerged
			if len(merged.Conflicts) > 0 {
				outcome = OutcomeConflict
			} else if hasB && SameMarkdown(l, b, "fm:map") {
				outcome = OutcomeUpdated
			}
			txt := merged.Text
			changes = append(changes, Change{
				Path: file, Outcome: outcome, From: from, Text: &txt, Conflicts: merged.Conflicts,
			})
			continue
		}

		raw, _ := os.ReadFile(filepath.Join(live, filepath.FromSlash(origL)))
		here := inspectLiveSide(file, raw, tHash, bHash)
		if here.id == tHash && from == "" {
			continue
		}
		if here.id == bHash {
			if here.updatedTo != nil {
				if nextTxt, ok := here.updatedTo(templateText(file)); ok {
					changes = append(changes, Change{Path: file, Outcome: OutcomeUpdated, From: from, Text: &nextTxt})
					continue
				}
			} else {
				changes = append(changes, Change{Path: file, Outcome: OutcomeUpdated, From: from, CopyFromTemplate: true})
				continue
			}
		}
		if tHash != bHash {
			changes = append(changes, Change{Path: file, Outcome: OutcomeConflict, From: from, Conflicts: []PartConflict{{Part: "file"}}})
		}
	}

	// Match `world-update/plan.ts:555-605`: detect character place cards whose place no longer exists (`forgotten`/`orphaned`).
	removedSet := make(map[string]bool)
	for _, ch := range changes {
		if ch.Outcome == OutcomeRemoved {
			removedSet[ch.Path] = true
		}
	}
	textOf := func(f string) string {
		if _, ok := liveFiles[f]; ok {
			return liveText(f)
		}
		return templateText(f)
	}
	finalPlaces := make(map[string]bool)
	for _, f := range all {
		if !rePlacePage.MatchString(f) || removedSet[f] {
			continue
		}
		_, inL := liveFiles[f]
		_, inT := tIDs[f]
		if !inL && !inT {
			continue
		}
		if isPlace(f, textOf(f)) {
			finalPlaces[strings.TrimSuffix(filepath.Base(f), ".md")] = true
		}
	}
	wasPlace := func(id string) bool {
		for _, cand := range []string{
			"shared/wiki/entities/places/" + id + ".md",
			"shared/wiki/concepts/" + id + ".md",
		} {
			if _, ok := baseOriginal[cand]; ok {
				if bt, ok := baseText(cand); ok && isPlace(cand, bt) {
					return true
				}
			}
		}
		return false
	}

	planned := make(map[string]Change, len(changes))
	for _, ch := range changes {
		planned[ch.Path] = ch
	}
	reCharPlaceCard := regexp.MustCompile(`^workspaces/[^/]+/wiki/(?:entities/places|concepts)/([^/]+)\.md$`)
	for f, origL := range liveFiles {
		m := reCharPlaceCard.FindStringSubmatch(f)
		if len(m) < 2 {
			continue
		}
		pid := m[1]
		if finalPlaces[pid] {
			continue
		}
		if _, inTmpl := tIDs[f]; inTmpl {
			continue
		}
		txt := liveText(f)
		if !isPlace(f, txt) && !wasPlace(pid) {
			continue
		}
		ownWords := false
		for _, part := range ParseDoc(txt).Body {
			if part.Key != "title" {
				ownWords = true
				break
			}
		}
		bt, hasB := baseText(f)
		seed := hasB && SameMarkdown(txt, bt, "fm:map")
		from := ""
		if origL != f {
			from = origL
		}
		if ownWords && !seed {
			if wasPlace(pid) {
				planned[f] = Change{Path: f, Outcome: OutcomeOrphaned, From: from, Reason: "its place no longer exists"}
			} else {
				planned[f] = Change{Path: f, Outcome: OutcomeOrphaned, From: from, Reason: "its place was already gone before this update", BeforeThisUpdate: true}
			}
		} else {
			planned[f] = Change{Path: f, Outcome: OutcomeForgotten, From: from}
		}
	}

	for f, origL := range liveFiles {
		if _, exists := planned[f]; exists || !strings.HasSuffix(f, ".md") {
			continue
		}
		txt := liveText(f)
		if txt != readLive(origL) {
			cp := txt
			planned[f] = Change{Path: f, Outcome: OutcomeUpdated, Text: &cp}
		}
	}

	finalChanges := make([]Change, 0, len(planned))
	for _, ch := range planned {
		finalChanges = append(finalChanges, ch)
	}
	sort.Slice(finalChanges, func(i, j int) bool { return finalChanges[i].Path < finalChanges[j].Path })

	pendingRenames := make(map[string]string)
	for from, to := range renames {
		for _, orig := range liveFiles {
			u := orig
			if upgrade {
				u = UpgradedPath(u)
			}
			if renamedPath(u, map[string]string{from: to}, inConcepts) != u {
				pendingRenames[from] = to
				break
			}
		}
	}

	var newChars, remChars []string
	for id := range after {
		if !before[id] && !inBase[id] {
			newChars = append(newChars, id)
		}
	}
	for id := range inBase {
		if !after[id] && before[id] {
			remChars = append(remChars, id)
		}
	}
	sort.Strings(newChars)
	sort.Strings(remChars)

	return Plan{
		Renames: renames, PendingRenames: pendingRenames, Areas: areasOf(finalChanges),
		Changes: finalChanges, KeptTheirs: keptTheirs,
		NewCharacters: newChars, RemovedCharacters: remChars,
		Arranged: arranged, ArrangedMoved: arrangedMoved,
	}
}

const reportRelPath = ".state/kazusa/world-update/report.json"

func OpenReport(live string, plan Plan, layout, from, to, version string) (Report, error) {
	counts := make(map[Outcome]int)
	var conflicts []ReportConflict
	var orphaned []ReportOrphan
	var keptDel []string
	for _, ch := range plan.Changes {
		counts[ch.Outcome]++
		switch ch.Outcome {
		case OutcomeConflict:
			var raw []byte
			if ch.Text != nil {
				raw = []byte(*ch.Text)
			} else {
				raw, _ = os.ReadFile(filepath.Join(live, filepath.FromSlash(ch.Path)))
			}
			conflicts = append(conflicts, ReportConflict{Path: ch.Path, Parts: ch.Conflicts, Written: BlobID(raw)})
		case OutcomeOrphaned:
			orphaned = append(orphaned, ReportOrphan{Path: ch.Path, Reason: ch.Reason})
		case OutcomeKeptDeleted:
			keptDel = append(keptDel, ch.Path)
		}
	}
	rep := Report{
		From: from, To: to, Version: version, Layout: layout,
		Counts: counts, Conflicts: conflicts, Orphaned: orphaned, KeptDeleted: keptDel,
		NewCharacters: plan.NewCharacters, RemovedCharacters: plan.RemovedCharacters, Renames: plan.Renames,
	}
	p := filepath.Join(live, filepath.FromSlash(reportRelPath))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return Report{}, err
	}
	b, _ := json.MarshalIndent(rep, "", " ")
	if err := os.WriteFile(p, append(b, '\n'), 0o644); err != nil {
		return Report{}, err
	}
	return rep, nil
}

func ApplyUpdate(live string, template Tree, plan Plan, base Tree) error {
	kept := make(map[string]bool)
	var toCopy []string
	for _, ch := range plan.Changes {
		if ch.Outcome != OutcomeRemoved && ch.Outcome != OutcomeForgotten {
			kept[ch.Path] = true
		}
		if ch.CopyFromTemplate {
			toCopy = append(toCopy, ch.Path)
		}
	}
	for _, ch := range plan.Changes {
		if ch.From != "" && kept[ch.Path] && !ch.CopyFromTemplate && ch.Text == nil {
			dst := filepath.Join(live, filepath.FromSlash(ch.Path))
			_ = os.MkdirAll(filepath.Dir(dst), 0o755)
			if err := os.Rename(filepath.Join(live, filepath.FromSlash(ch.From)), dst); err != nil {
				return err
			}
		}
	}
	if err := template.Copy(toCopy, live); err != nil {
		return err
	}
	for _, ch := range plan.Changes {
		if !ch.CopyFromTemplate && ch.Text != nil {
			dst := filepath.Join(live, filepath.FromSlash(ch.Path))
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(dst, []byte(*ch.Text), 0o644); err != nil {
				return err
			}
		}
	}
	emptied := make(map[string]bool)
	for _, ch := range plan.Changes {
		if ch.From != "" && !kept[ch.From] {
			_ = os.Remove(filepath.Join(live, filepath.FromSlash(ch.From)))
			emptied[filepath.Dir(filepath.FromSlash(ch.From))] = true
		}
		if !kept[ch.Path] {
			_ = os.Remove(filepath.Join(live, filepath.FromSlash(ch.Path)))
			emptied[filepath.Dir(filepath.FromSlash(ch.Path))] = true
		}
	}
	dirs := make([]string, 0, len(emptied))
	for d := range emptied {
		dirs = append(dirs, d)
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		for at := d; at != "" && at != "."; at = filepath.Dir(at) {
			full := filepath.Join(live, at)
			es, err := os.ReadDir(full)
			if err != nil || len(es) > 0 {
				break
			}
			_ = os.Remove(full)
		}
	}
	memoriesIn := func(t Tree) map[string]string {
		out := make(map[string]string)
		ids := t.IDs()
		keys := make([]string, 0, len(ids))
		for f := range ids {
			keys = append(keys, f)
		}
		sort.Strings(keys)
		for _, f := range keys {
			bid := ids[f]
			if strings.HasPrefix(f, "workspaces/") {
				parts := strings.Split(f, "/")
				if len(parts) >= 3 && (parts[2] == "wiki" || parts[2] == "MEMORY.md") {
					out[parts[1]] += f + " " + bid + "\n"
				}
			}
		}
		return out
	}
	before := memoriesIn(base)
	for id, mem := range memoriesIn(template) {
		if mem != before[id] {
			_ = world.DropStart(filepath.Join(live, "workspaces", id))
		}
	}
	return nil
}

func ReadReport(live string) (*Report, error) {
	p := filepath.Join(live, filepath.FromSlash(reportRelPath))
	raw, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rep Report
	if err := json.Unmarshal(raw, &rep); err != nil {
		return nil, err
	}
	return &rep, nil
}

func FinishUpdate(live string) (Report, error) {
	rep, err := ReadReport(live)
	if err != nil {
		return Report{}, err
	}
	if rep == nil {
		return Report{}, os.ErrNotExist
	}
	_ = os.Remove(filepath.Join(live, filepath.FromSlash(reportRelPath)))
	return *rep, nil
}
