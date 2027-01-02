package stats

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/google/uuid"
)

const (
	WorldKey    = "world"
	Outfit      = "outfit"
	UsualOutfit = "usual"
)

// OutfitStat builds the built-in outfit choice stat for a character's non-usual outfits
// (mirrors `outfitStat` in `@kazusa/client/src/stats.ts:163-177`).
func OutfitStat(outfits []ChoiceValue) StatDef {
	vals := make([]ChoiceValue, 0, len(outfits)+1)
	vals = append(vals, ChoiceValue{Name: UsualOutfit, Description: "your usual clothes"})
	vals = append(vals, outfits...)
	return StatDef{
		Name:        Outfit,
		Description: "What you are wearing.",
		On:          "character",
		ChangedBy:   "character",
		Shown:       "everyone",
		Kind:        "choice",
		Values:      vals,
		Initial:     UsualOutfit,
	}
}

// StatsOf returns the world catalog prepended with a character's outfit stat when they have outfits
// (mirrors `statsOf` in `@kazusa/client/src/stats.ts:189-193`).
func StatsOf(catalog []StatDef, outfits []ChoiceValue) []StatDef {
	if len(outfits) == 0 {
		return catalog
	}
	out := make([]StatDef, 0, len(catalog)+1)
	out = append(out, OutfitStat(outfits))
	out = append(out, catalog...)
	return out
}

var (
	ErrStaleCatalog      = errors.New("stats catalog changed since it was read")
	ErrUnreadableCatalog = errors.New("stats catalog file cannot be read")
)

type ChoiceValue struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

type FullBand struct {
	Name        string  `json:"name"`
	Min         float64 `json:"min"`
	Description string  `json:"description,omitempty"`
}

type StatDef struct {
	Name        string        `json:"name"`
	Description string        `json:"description"`
	On          string        `json:"on"`        // "character" | "pair" | "world"
	Shown       string        `json:"shown"`     // "self" | "everyone" | "nobody"
	ChangedBy   string        `json:"changedBy"` // "character" | "reviewed" | "manual"
	Kind        string        `json:"kind"`      // "number" | "choice"
	Min         float64       `json:"min,omitempty"`
	Max         float64       `json:"max,omitempty"`
	Step        float64       `json:"step,omitempty"`
	Initial     any           `json:"initial"`
	Bands       []FullBand    `json:"bands,omitempty"`
	Values      []ChoiceValue `json:"values,omitempty"`
}

// MarshalJSON ensures number stats always emit `min` and `max` even when 0 (matching NumberStatSchema).
func (d StatDef) MarshalJSON() ([]byte, error) {
	if d.Kind == "number" {
		type numberWire struct {
			Name        string     `json:"name"`
			Description string     `json:"description"`
			On          string     `json:"on"`
			Shown       string     `json:"shown"`
			ChangedBy   string     `json:"changedBy"`
			Kind        string     `json:"kind"`
			Min         float64    `json:"min"`
			Max         float64    `json:"max"`
			Step        float64    `json:"step,omitempty"`
			Initial     any        `json:"initial"`
			Bands       []FullBand `json:"bands,omitempty"`
		}
		return json.Marshal(numberWire{
			Name: d.Name, Description: d.Description, On: d.On, Shown: d.Shown, ChangedBy: d.ChangedBy,
			Kind: d.Kind, Min: d.Min, Max: d.Max, Step: d.Step, Initial: d.Initial, Bands: d.Bands,
		})
	}
	type choiceWire struct {
		Name        string        `json:"name"`
		Description string        `json:"description"`
		On          string        `json:"on"`
		Shown       string        `json:"shown"`
		ChangedBy   string        `json:"changedBy"`
		Kind        string        `json:"kind"`
		Initial     any           `json:"initial"`
		Values      []ChoiceValue `json:"values,omitempty"`
	}
	return json.Marshal(choiceWire{
		Name: d.Name, Description: d.Description, On: d.On, Shown: d.Shown, ChangedBy: d.ChangedBy,
		Kind: d.Kind, Initial: d.Initial, Values: d.Values,
	})
}

type StatEntry struct {
	Value any    `json:"value"`
	At    int64  `json:"at"`
	By    string `json:"by"`
}

type FullRecord struct {
	Own    map[string]StatEntry            `json:"own"`
	Toward map[string]map[string]StatEntry `json:"toward"`
}

type StatTarget struct {
	Name   string
	Toward string
}

type LabelledPerson struct {
	ID    string
	Label string
}

type PresentPerson struct {
	Label   string
	Catalog []StatDef
	Record  *FullRecord
}

type StatsView struct {
	Catalog []StatDef
	Record  *FullRecord
	World   *FullRecord
	Toward  []LabelledPerson
	Present []PresentPerson
}

type StatChange struct {
	Stat   StatDef `json:"stat"`
	Toward string  `json:"toward,omitempty"`
	Value  any     `json:"value"`
}

func CatalogRevision(catalog []StatDef) string {
	if catalog == nil {
		catalog = []StatDef{}
	}
	b, _ := json.Marshal(catalog)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:16]
}

// CatalogFile caches and atomically persists `shared/stats.json` (`stats/catalog.ts`).
type CatalogFile struct {
	mu     sync.Mutex
	path   string
	warn   func(string)
	stamp  string
	loaded []StatDef
	failed bool
	has    bool
}

func NewCatalogFile(file string, warn func(string)) *CatalogFile {
	if warn == nil {
		warn = func(string) {}
	}
	return &CatalogFile{path: file, warn: warn}
}

var (
	reStatName     = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	reSignedDelta  = regexp.MustCompile(`^[+-](?:\d|\.\d)`)
	reChoiceWord   = regexp.MustCompile(`^[^\r\n:]{1,64}$`)
	ErrInvalidCatalog = errors.New("invalid stat catalog")
)

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

// ValidateCatalog validates a catalog matching `StatCatalogSchema` in `@kazusa/client/src/stats.ts:11-160`.
func ValidateCatalog(catalog []StatDef) error {
	if len(catalog) > 64 {
		return fmt.Errorf("%w: at most 64 stats allowed", ErrInvalidCatalog)
	}
	seen := make(map[string]bool, len(catalog))
	for _, d := range catalog {
		if !reStatName.MatchString(d.Name) {
			return fmt.Errorf("%w: invalid stat name %q", ErrInvalidCatalog, d.Name)
		}
		if d.Name == Outfit {
			return fmt.Errorf("%w: %q is reserved", ErrInvalidCatalog, Outfit)
		}
		if seen[d.Name] {
			return fmt.Errorf("%w: duplicate stat %q", ErrInvalidCatalog, d.Name)
		}
		seen[d.Name] = true
		if strings.TrimSpace(d.Description) == "" {
			return fmt.Errorf("%w: stat %q requires a description", ErrInvalidCatalog, d.Name)
		}
		if d.On != "character" && d.On != "pair" && d.On != "world" {
			return fmt.Errorf("%w: stat %q has invalid on %q", ErrInvalidCatalog, d.Name, d.On)
		}
		if d.Shown != "everyone" && d.Shown != "self" && d.Shown != "nobody" {
			return fmt.Errorf("%w: stat %q has invalid shown %q", ErrInvalidCatalog, d.Name, d.Shown)
		}
		if d.ChangedBy != "character" && d.ChangedBy != "reviewed" && d.ChangedBy != "manual" {
			return fmt.Errorf("%w: stat %q has invalid changedBy %q", ErrInvalidCatalog, d.Name, d.ChangedBy)
		}
		if d.On == "world" && d.ChangedBy != "manual" {
			return fmt.Errorf("%w: world stat %q must have changedBy=manual", ErrInvalidCatalog, d.Name)
		}
		if d.On == "pair" && (d.ChangedBy == "character" || d.Shown == "everyone") {
			return fmt.Errorf("%w: pair stat %q cannot be changedBy=character or shown=everyone", ErrInvalidCatalog, d.Name)
		}
		switch d.Kind {
		case "choice":
			if len(d.Values) < 2 {
				return fmt.Errorf("%w: choice stat %q needs at least 2 values", ErrInvalidCatalog, d.Name)
			}
			vSeen := make(map[string]bool, len(d.Values))
			for _, cv := range d.Values {
				if !reChoiceWord.MatchString(cv.Name) || vSeen[cv.Name] {
					return fmt.Errorf("%w: choice stat %q has invalid or duplicate value %q", ErrInvalidCatalog, d.Name, cv.Name)
				}
				vSeen[cv.Name] = true
			}
			if initStr, ok := d.Initial.(string); !ok || !vSeen[initStr] {
				return fmt.Errorf("%w: choice stat %q initial must match one of its values", ErrInvalidCatalog, d.Name)
			}
		case "number":
			initVal, initOK := toFloat(d.Initial)
			if !isFinite(d.Min) || !isFinite(d.Max) || !initOK || !isFinite(initVal) {
				return fmt.Errorf("%w: number stat %q bounds and initial must be finite", ErrInvalidCatalog, d.Name)
			}
			if d.Max <= d.Min {
				return fmt.Errorf("%w: number stat %q max must exceed min", ErrInvalidCatalog, d.Name)
			}
			if initVal < d.Min || initVal > d.Max {
				return fmt.Errorf("%w: number stat %q initial must be within [min, max]", ErrInvalidCatalog, d.Name)
			}
			if d.Step != 0 && (!isFinite(d.Step) || d.Step <= 0) {
				return fmt.Errorf("%w: number stat %q step must be positive", ErrInvalidCatalog, d.Name)
			}
			if len(d.Bands) > 0 {
				bSeen := make(map[string]bool, len(d.Bands))
				for i, b := range d.Bands {
					if !reChoiceWord.MatchString(b.Name) || bSeen[b.Name] || !isFinite(b.Min) {
						return fmt.Errorf("%w: number stat %q has invalid band %q", ErrInvalidCatalog, d.Name, b.Name)
					}
					bSeen[b.Name] = true
					if i > 0 && b.Min <= d.Bands[i-1].Min {
						return fmt.Errorf("%w: number stat %q bands must be strictly ascending", ErrInvalidCatalog, d.Name)
					}
					if b.Min > d.Max {
						return fmt.Errorf("%w: number stat %q band %q exceeds max", ErrInvalidCatalog, d.Name, b.Name)
					}
				}
				if d.Bands[0].Min > d.Min {
					return fmt.Errorf("%w: number stat %q first band min must be <= min", ErrInvalidCatalog, d.Name)
				}
			}
		default:
			return fmt.Errorf("%w: stat %q has invalid kind %q", ErrInvalidCatalog, d.Name, d.Kind)
		}
	}
	return nil
}

// CoerceStat validates/clamps a value for `def` matching `coerceStat` in `@kazusa/client/src/stats.ts:290-308`.
func CoerceStat(def StatDef, raw any) (any, bool) {
	if raw == nil {
		return nil, false
	}
	if def.Kind == "choice" {
		s, ok := raw.(string)
		if !ok {
			return nil, false
		}
		for _, cv := range def.Values {
			if cv.Name == s {
				return cv.Name, true
			}
		}
		return nil, false
	}
	v, ok := toFloat(raw)
	if !ok || !isFinite(v) {
		return nil, false
	}
	if def.Max > def.Min {
		if v < def.Min {
			v = def.Min
		}
		if v > def.Max {
			v = def.Max
		}
	}
	return v, true
}

// WornOutfit returns the currently worn non-usual outfit if declared (`wornOutfit` in `@kazusa/client/src/stats.ts:196-203`).
func WornOutfit(raw string, declared []string) string {
	if raw == "" || raw == UsualOutfit || len(declared) == 0 {
		return ""
	}
	for _, d := range declared {
		if d == raw {
			return raw
		}
	}
	return ""
}

func valuesEqual(def StatDef, a, b any) bool {
	if def.Kind == "choice" {
		sa, okA := a.(string)
		sb, okB := b.(string)
		return okA && okB && sa == sb
	}
	fa, okA := toFloat(a)
	fb, okB := toFloat(b)
	return okA && okB && isFinite(fa) && isFinite(fb) && fa == fb
}

func (cf *CatalogFile) loadLocked() {
	fi, err := os.Stat(cf.path)
	if err != nil {
		cf.has = false
		cf.loaded = nil
		cf.failed = false
		cf.stamp = ""
		return
	}
	stamp := fmt.Sprintf("%d:%d", fi.ModTime().UnixNano(), fi.Size())
	if cf.has && cf.stamp == stamp {
		return
	}
	cf.has = true
	cf.stamp = stamp
	raw, err := os.ReadFile(cf.path)
	if err != nil {
		cf.failed = true
		cf.loaded = nil
		cf.warn(fmt.Sprintf("States: can't read %s: %v", cf.path, err))
		return
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		cf.failed = true
		cf.loaded = nil
		cf.warn(fmt.Sprintf("States: can't read %s: %v", cf.path, err))
		return
	}
	var out []StatDef
	seen := make(map[string]bool, len(entries))
	for _, e := range entries {
		var peek struct {
			On   string `json:"on"`
			Name string `json:"name"`
		}
		_ = json.Unmarshal(e, &peek)
		if peek.On == "player" {
			cf.warn(fmt.Sprintf(`States: "%s" is a state of the player; it is left out, as the person plays characters now.`, peek.Name))
			continue
		}
		var d StatDef
		if err := json.Unmarshal(e, &d); err != nil {
			cf.failed = true
			cf.loaded = nil
			cf.warn(fmt.Sprintf("States: invalid stat entry in %s: %v", cf.path, err))
			return
		}
		if strings.TrimSpace(d.Name) == "" || (d.On != "character" && d.On != "pair" && d.On != "world") || (d.Kind != "number" && d.Kind != "choice") || seen[d.Name] {
			cf.failed = true
			cf.loaded = nil
			cf.warn(fmt.Sprintf("States: malformed or duplicate stat %q in %s", d.Name, cf.path))
			return
		}
		seen[d.Name] = true
		out = append(out, d)
	}
	if err := ValidateCatalog(out); err != nil {
		cf.failed = true
		cf.loaded = nil
		cf.warn(fmt.Sprintf("States: invalid catalog in %s: %v", cf.path, err))
		return
	}
	cf.failed = false
	cf.loaded = out
}

func (cf *CatalogFile) Read() []StatDef {
	cf.mu.Lock()
	defer cf.mu.Unlock()
	cf.loadLocked()
	return append([]StatDef(nil), cf.loaded...)
}

func (cf *CatalogFile) Readable() bool {
	cf.mu.Lock()
	defer cf.mu.Unlock()
	cf.loadLocked()
	return !cf.failed
}

func (cf *CatalogFile) Write(catalog []StatDef) error {
	cf.mu.Lock()
	defer cf.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(cf.path), 0o755); err != nil {
		return err
	}
	if catalog == nil {
		catalog = []StatDef{}
	}
	b, err := json.MarshalIndent(catalog, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := cf.path + "." + uuid.NewString() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, cf.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	cf.has = false
	cf.stamp = ""
	return nil
}

func EntryOf(rec *FullRecord, t StatTarget) (StatEntry, bool) {
	if rec == nil {
		return StatEntry{}, false
	}
	if t.Toward == "" {
		e, ok := rec.Own[t.Name]
		return e, ok
	}
	m, ok := rec.Toward[t.Toward]
	if !ok {
		return StatEntry{}, false
	}
	e, ok := m[t.Name]
	return e, ok
}

func WithEntry(rec *FullRecord, t StatTarget, entry *StatEntry) FullRecord {
	out := FullRecord{
		Own:    make(map[string]StatEntry),
		Toward: make(map[string]map[string]StatEntry),
	}
	if rec != nil {
		for k, v := range rec.Own {
			out.Own[k] = v
		}
		for p, m := range rec.Toward {
			cp := make(map[string]StatEntry, len(m))
			for k, v := range m {
				cp[k] = v
			}
			out.Toward[p] = cp
		}
	}
	if t.Toward == "" {
		if entry == nil {
			delete(out.Own, t.Name)
		} else {
			out.Own[t.Name] = *entry
		}
		return out
	}
	m := out.Toward[t.Toward]
	if m == nil {
		m = make(map[string]StatEntry)
	}
	if entry == nil {
		delete(m, t.Name)
	} else {
		m[t.Name] = *entry
	}
	if len(m) == 0 {
		delete(out.Toward, t.Toward)
	} else {
		out.Toward[t.Toward] = m
	}
	return out
}

func StatValue(def StatDef, entry *StatEntry) any {
	if entry != nil && entry.Value != nil {
		if v, ok := CoerceStat(def, entry.Value); ok {
			return v
		}
	}
	return def.Initial
}

// StatStride mirrors `statStride` in kazusa-ref `packages/client/src/stats.ts:389-399`.
func StatStride(def StatDef) float64 {
	if def.Kind != "number" || len(def.Bands) < 2 {
		return 1
	}
	step := def.Step
	if step <= 0 {
		step = 1
	}
	gaps := make([]float64, 0, len(def.Bands)-1)
	for i := 1; i < len(def.Bands); i++ {
		gaps = append(gaps, def.Bands[i].Min-def.Bands[i-1].Min)
	}
	sort.Float64s(gaps)
	med := gaps[len(gaps)/2]
	return math.Max(1, math.Round(med/step))
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		if !isFinite(x) {
			return 0, false
		}
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		t := strings.TrimSpace(x)
		if t == "" || strings.ContainsAny(t, "xX") {
			return 0, false
		}
		f, err := strconv.ParseFloat(t, 64)
		if err != nil || !isFinite(f) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func bandsAt(def StatDef, value float64) (at, below, above *FullBand) {
	idx := -1
	for i := range def.Bands {
		if value >= def.Bands[i].Min {
			idx = i
		}
	}
	if idx >= 0 {
		at = &def.Bands[idx]
	}
	if idx > 0 {
		below = &def.Bands[idx-1]
	}
	if idx >= 0 && idx+1 < len(def.Bands) {
		above = &def.Bands[idx+1]
	}
	return at, below, above
}

// StatStanding mirrors `statStanding` in kazusa-ref `packages/client/src/stats.ts:364-379`.
func StatStanding(def StatDef, value any) string {
	word, _ := StatWordAndMeaning(def, value)
	if def.Kind == "choice" {
		return word
	}
	num, ok := toFloat(value)
	if !ok {
		return word
	}
	at, below, above := bandsAt(def, num)
	if at == nil {
		return word
	}
	step := def.Step
	if step <= 0 {
		step = 1
	}
	moved := func(by float64) float64 {
		v := num + by
		if def.Max > def.Min {
			if v < def.Min {
				v = def.Min
			}
			if v > def.Max {
				v = def.Max
			}
		}
		return v
	}
	if above != nil && moved(step) >= above.Min {
		return fmt.Sprintf("%s, close to %s", at.Name, above.Name)
	}
	if below != nil && moved(-step) < at.Min {
		return fmt.Sprintf("%s, close to %s", at.Name, below.Name)
	}
	return at.Name
}

func StatWordAndMeaning(def StatDef, value any) (word, meaning string) {
	if def.Kind == "choice" {
		s := fmt.Sprint(value)
		for _, cv := range def.Values {
			if cv.Name == s {
				return cv.Name, cv.Description
			}
		}
		return s, ""
	}
	num, ok := toFloat(value)
	if !ok {
		return fmt.Sprint(value), ""
	}
	if len(def.Bands) == 0 {
		return fmt.Sprintf("%s/%s", strconv.FormatFloat(num, 'f', -1, 64), strconv.FormatFloat(def.Max, 'f', -1, 64)), ""
	}
	at, _, _ := bandsAt(def, num)
	if at == nil {
		return fmt.Sprintf("%s/%s", strconv.FormatFloat(num, 'f', -1, 64), strconv.FormatFloat(def.Max, 'f', -1, 64)), ""
	}
	return at.Name, at.Description
}

// StatMoved mirrors `statMoved` in kazusa-ref `packages/client/src/stats.ts:409-426`:
// a number stat with bands moves strictly one `step` up or down.
func StatMoved(def StatDef, current, raw any) (any, bool) {
	if raw == nil {
		return nil, false
	}
	if def.Kind == "choice" {
		want, ok := raw.(string)
		if !ok {
			return nil, false
		}
		for _, cv := range def.Values {
			if cv.Name == want {
				return cv.Name, true
			}
		}
		return nil, false
	}
	cur, ok := toFloat(current)
	if !ok {
		cur, _ = toFloat(def.Initial)
	}
	step := def.Step
	if step <= 0 {
		step = 1
	}
	word := ""
	if s, ok := raw.(string); ok {
		word = strings.TrimSpace(strings.ToLower(s))
	}
	var next float64
	if len(def.Bands) > 0 {
		switch word {
		case "up":
			next = cur + step
		case "down":
			next = cur - step
		default:
			return nil, false
		}
	} else if word != "" && reSignedDelta.MatchString(word) && !strings.ContainsAny(word, "xX") {
		d, err := strconv.ParseFloat(word, 64)
		if err != nil || !isFinite(d) {
			return nil, false
		}
		next = cur + d
	} else {
		v, ok := toFloat(raw)
		if !ok || !isFinite(v) {
			return nil, false
		}
		next = v
	}
	if !isFinite(next) {
		return nil, false
	}
	if def.Max > def.Min {
		if next < def.Min {
			next = def.Min
		}
		if next > def.Max {
			next = def.Max
		}
	}
	return next, true
}

func OwnChoices(catalog []StatDef) []StatDef {
	var out []StatDef
	for _, d := range catalog {
		if d.On == "character" && d.ChangedBy == "character" {
			out = append(out, d)
		}
	}
	return out
}

func Reviewed(catalog []StatDef) []StatDef {
	var out []StatDef
	for _, d := range catalog {
		if d.On != "world" && d.ChangedBy == "reviewed" {
			out = append(out, d)
		}
	}
	return out
}

// ReviewText formats reviewed character & pair states for night reflection (`reviewText` in `stats/stats.ts:242-279`).
func ReviewText(catalog []StatDef, rec *FullRecord, people []LabelledPerson) string {
	reviewed := Reviewed(catalog)
	var own, pair []StatDef
	for _, d := range reviewed {
		if d.On == "character" {
			own = append(own, d)
		} else if d.On == "pair" && len(people) > 0 {
			pair = append(pair, d)
		}
	}
	if len(own) == 0 && len(pair) == 0 {
		return ""
	}
	stands := func(d StatDef, towardID string) string {
		var ep *StatEntry
		if e, ok := EntryOf(rec, StatTarget{Name: d.Name, Toward: towardID}); ok {
			ep = &e
		}
		return d.Name + ": " + StatStanding(d, StatValue(d, ep))
	}
	var out []string
	var defs []string
	for _, d := range own {
		defs = append(defs, DescribeStat(d))
	}
	for _, d := range pair {
		defs = append(defs, DescribeStat(d))
	}
	out = append(out, strings.Join(defs, "\n"))
	if len(own) > 0 {
		parts := make([]string, len(own))
		for i, d := range own {
			parts[i] = stands(d, "")
		}
		out = append(out, "Yours now: "+strings.Join(parts, "; "))
	}
	if len(pair) > 0 {
		for _, p := range people {
			parts := make([]string, len(pair))
			for i, d := range pair {
				parts[i] = stands(d, p.ID)
			}
			out = append(out, fmt.Sprintf("Toward %s: %s", p.Label, strings.Join(parts, "; ")))
		}
	}
	return strings.Join(out, "\n")
}

func DescribeStat(d StatDef) string {
	var vals string
	switch {
	case d.Kind == "choice":
		parts := make([]string, 0, len(d.Values))
		for _, v := range d.Values {
			if v.Description != "" {
				parts = append(parts, v.Name+" ("+v.Description+")")
			} else {
				parts = append(parts, v.Name)
			}
		}
		vals = "One of: " + strings.Join(parts, ", ") + "."
	case len(d.Bands) > 0:
		parts := make([]string, 0, len(d.Bands))
		for _, b := range d.Bands {
			if b.Description != "" {
				parts = append(parts, b.Name+" ("+b.Description+")")
			} else {
				parts = append(parts, b.Name)
			}
		}
		stride := StatStride(d)
		how := `To move it a step, give "up" or "down".`
		if stride >= 2 {
			how = fmt.Sprintf(`It moves in small steps, about %v from one of these to the next: give "up" or "down" for a step.`, stride)
		}
		vals = "From lowest to highest: " + strings.Join(parts, ", ") + ". " + how
	default:
		vals = fmt.Sprintf(`A number from %v to %v: give the new number, or a change like "-3".`, d.Min, d.Max)
	}
	return d.Name + ": " + d.Description + " " + vals
}

func ChangesParameter(catalog []StatDef) map[string]any {
	own := OwnChoices(catalog)
	if len(own) == 0 {
		return nil
	}
	descs := make([]string, len(own))
	names := make([]string, len(own))
	for i, d := range own {
		descs[i] = DescribeStat(d)
		names[i] = d.Name
	}
	return map[string]any{
		"type":                 "object",
		"description":          strings.Join(descs, "\n"),
		"propertyNames":        map[string]any{"enum": names},
		"additionalProperties": map[string]any{"type": []string{"string", "number"}},
	}
}

func OwnChanges(catalog []StatDef, rec *FullRecord, changes map[string]any) []StatChange {
	var out []StatChange
	for _, d := range OwnChoices(catalog) {
		raw, ok := changes[d.Name]
		if !ok {
			continue
		}
		var ep *StatEntry
		if e, found := EntryOf(rec, StatTarget{Name: d.Name}); found {
			ep = &e
		}
		cur := StatValue(d, ep)
		next, ok := StatMoved(d, cur, raw)
		if !ok || valuesEqual(d, next, cur) {
			continue
		}
		out = append(out, StatChange{Stat: d, Value: next})
	}
	return out
}

func ReviewedChanges(catalog []StatDef, rec *FullRecord, ownVals map[string]any, towardVals map[string]map[string]any, people []string) []StatChange {
	var out []StatChange
	rev := Reviewed(catalog)
	apply := func(vals map[string]any, toward string) {
		wantOn := "character"
		if toward != "" {
			wantOn = "pair"
		}
		for _, d := range rev {
			if d.On != wantOn {
				continue
			}
			raw, ok := vals[d.Name]
			if !ok {
				continue
			}
			var ep *StatEntry
			if e, found := EntryOf(rec, StatTarget{Name: d.Name, Toward: toward}); found {
				ep = &e
			}
			cur := StatValue(d, ep)
			next, ok := StatMoved(d, cur, raw)
			if !ok || fmt.Sprint(next) == fmt.Sprint(cur) {
				continue
			}
			out = append(out, StatChange{Stat: d, Toward: toward, Value: next})
		}
	}
	if ownVals != nil {
		apply(ownVals, "")
	}
	allowed := make(map[string]bool, len(people))
	for _, p := range people {
		allowed[p] = true
	}
	ids := make([]string, 0, len(towardVals))
	for id := range towardVals {
		if allowed[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		apply(towardVals[id], id)
	}
	return out
}

// StatsTextFull mirrors `statsText` in kazusa-ref `stats/stats.ts`.
func StatsTextFull(view StatsView) string {
	var named []StatDef
	seen := make(map[string]bool)
	says := func(d StatDef, val any, own bool) string {
		if !seen[d.Name] {
			seen[d.Name] = true
			named = append(named, d)
		}
		word, meaning := StatWordAndMeaning(d, val)
		if own {
			word = StatStanding(d, val)
		}
		if meaning != "" {
			return fmt.Sprintf("%s: %s (%s)", d.Name, word, meaning)
		}
		return fmt.Sprintf("%s: %s", d.Name, word)
	}
	var lines []string
	var ownParts []string
	for _, d := range view.Catalog {
		if d.Shown == "nobody" || d.On != "character" {
			continue
		}
		var ep *StatEntry
		if e, ok := EntryOf(view.Record, StatTarget{Name: d.Name}); ok {
			ep = &e
		}
		ownParts = append(ownParts, says(d, StatValue(d, ep), true))
	}
	if len(ownParts) > 0 {
		lines = append(lines, strings.Join(ownParts, "; "))
	}
	for _, p := range view.Toward {
		var parts []string
		for _, d := range view.Catalog {
			if d.Shown == "nobody" || d.On != "pair" {
				continue
			}
			var ep *StatEntry
			if e, ok := EntryOf(view.Record, StatTarget{Name: d.Name, Toward: p.ID}); ok {
				ep = &e
			}
			parts = append(parts, says(d, StatValue(d, ep), true))
		}
		if len(parts) > 0 {
			lines = append(lines, fmt.Sprintf("Toward %s: %s", p.Label, strings.Join(parts, "; ")))
		}
	}
	for _, pres := range view.Present {
		var vis []string
		for _, d := range pres.Catalog {
			if d.On != "character" || d.Shown != "everyone" {
				continue
			}
			var ep *StatEntry
			if e, ok := EntryOf(pres.Record, StatTarget{Name: d.Name}); ok {
				ep = &e
			}
			val := StatValue(d, ep)
			if valuesEqual(d, val, d.Initial) {
				continue
			}
			vis = append(vis, says(d, val, false))
		}
		if len(vis) > 0 {
			lines = append(lines, fmt.Sprintf("%s: %s", pres.Label, strings.Join(vis, "; ")))
		}
	}
	var worldParts []string
	for _, d := range view.Catalog {
		if d.Shown == "nobody" || d.On != "world" {
			continue
		}
		var ep *StatEntry
		if e, ok := EntryOf(view.World, StatTarget{Name: d.Name}); ok {
			ep = &e
		}
		worldParts = append(worldParts, says(d, StatValue(d, ep), true))
	}
	if len(worldParts) > 0 {
		lines = append(lines, "The world: "+strings.Join(worldParts, "; "))
	}
	if len(lines) == 0 {
		return ""
	}
	lines = append(lines, "What these are:")
	for _, d := range named {
		lines = append(lines, fmt.Sprintf("- %s: %s", d.Name, d.Description))
	}
	return strings.Join(lines, "\n")
}

type HTTPDeps struct {
	Cast        func() []string
	Catalog     func() []StatDef
	Records     func() map[string]FullRecord
	Outfits     func(id string) []ChoiceValue
	SaveCatalog func(catalog []StatDef, base string) error
	SetValue    func(subject, name, toward string, value any, by string) error
}

func RegisterHTTP(mux *http.ServeMux, deps HTTPDeps) {
	readResp := func() map[string]any {
		cat := deps.Catalog()
		stored := deps.Records()
		recs := make(map[string]FullRecord)
		outfits := make(map[string][]ChoiceValue)
		for _, id := range deps.Cast() {
			if r, ok := stored[id]; ok {
				recs[id] = r
			}
			if deps.Outfits != nil {
				if ofs := deps.Outfits(id); len(ofs) > 0 {
					outfits[id] = ofs
				}
			}
		}
		worldOwn := map[string]StatEntry{}
		if w, ok := stored[WorldKey]; ok && w.Own != nil {
			worldOwn = w.Own
		}
		if cat == nil {
			cat = []StatDef{}
		}
		return map[string]any{
			"catalog":  cat,
			"revision": CatalogRevision(cat),
			"records":  recs,
			"world":    worldOwn,
			"outfits":  outfits,
		}
	}

	mux.HandleFunc("GET /kazusa/stats", func(w http.ResponseWriter, _ *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, readResp())
	})
	mux.HandleFunc("POST /kazusa/stats/catalog", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Catalog *[]StatDef `json:"catalog"`
			Base    *string    `json:"base"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 512_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if body.Catalog == nil || body.Base == nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "catalog and base are required"})
			return
		}
		if err := ValidateCatalog(*body.Catalog); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		if err := deps.SaveCatalog(*body.Catalog, *body.Base); err != nil {
			if errors.Is(err, ErrStaleCatalog) || errors.Is(err, ErrUnreadableCatalog) {
				httphelper.SendJSON(w, http.StatusConflict, map[string]any{"error": err.Error()})
				return
			}
			httphelper.SendJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, readResp())
	})
	mux.HandleFunc("POST /kazusa/stats/set", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			CharacterID *string `json:"characterId"`
			Subject     *string `json:"subject"`
			Name        string  `json:"name"`
			Toward      *string `json:"toward"`
			Value       any     `json:"value"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 64_000); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		subj := ""
		if body.CharacterID != nil {
			if strings.TrimSpace(*body.CharacterID) == "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "characterId must not be empty"})
				return
			}
			subj = *body.CharacterID
		} else if body.Subject != nil {
			if strings.TrimSpace(*body.Subject) == "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "subject must not be empty"})
				return
			}
			subj = *body.Subject
		}
		toward := ""
		if body.Toward != nil {
			if strings.TrimSpace(*body.Toward) == "" {
				httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": "toward must not be empty"})
				return
			}
			toward = *body.Toward
		}
		if err := deps.SetValue(subj, body.Name, toward, body.Value, "user"); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		httphelper.SendJSON(w, http.StatusOK, readResp())
	})
}
