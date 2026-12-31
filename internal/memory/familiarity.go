package memory

import (
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

const (
	hourMS          = 3_600_000.0
	minAgeHours     = 1.0 / 60.0
	familiarChatMax = 6
)

type Uses struct {
	Recent []int64 `json:"recent"`
	Count  int     `json:"count"`
	First  int64   `json:"first"`
	Since  int64   `json:"since"`
}

type FamiliarityRecord map[string]Uses

type FamiliarityConfig struct {
	Decay        float64 `json:"decay"`
	RecentKeep   int     `json:"recent"`
	EpisodeHours float64 `json:"episodeHours"`
}

func DefaultFamiliarityConfig() FamiliarityConfig {
	// Matches kazusa-ref `memory/config.ts:15-20` (`MEMORY_CONFIG.familiarity`).
	return FamiliarityConfig{
		Decay:        0.5,
		RecentKeep:   4,
		EpisodeHours: 24,
	}
}

// PageIDOf returns the wiki page id for an entity (strips leading "user:" or "guest:").
func PageIDOf(id string) string {
	if strings.HasPrefix(id, "user:") {
		return strings.TrimPrefix(id, "user:")
	}
	return strings.TrimPrefix(id, "guest:")
}

func isOutsider(id string) bool {
	return strings.HasPrefix(id, "user:") || strings.HasPrefix(id, "guest:")
}

// MessageUse describes who becomes familiar with whom after a message.
type MessageUse struct {
	AgentID string
	IDs     []string
}

// UsesOfMessage matches kazusa-ref `usesOfMessage`: every recipient knows the sender
// a little better, and the sender knows each member of a small chat (<= FAMILIAR_CHAT_SIZE).
// Outsiders (user:/guest:) keep no familiarity.
func UsesOfMessage(sender string, audience []string) []MessageUse {
	others := make([]string, 0, len(audience))
	for _, id := range audience {
		if id != sender {
			others = append(others, id)
		}
	}
	var out []MessageUse
	for _, id := range others {
		if !isOutsider(id) {
			out = append(out, MessageUse{AgentID: id, IDs: []string{sender}})
		}
	}
	if len(others) <= familiarChatMax && !isOutsider(sender) {
		out = append(out, MessageUse{AgentID: sender, IDs: others})
	}
	return out
}

// WithUse updates ACT-R usage timestamps for an entity or place at sim time `at` (ms).
// Returns `rec` itself (without mutating) when nothing changes (within the hour of last use).
func WithUse(rec FamiliarityRecord, id string, at int64, cfg FamiliarityConfig) FamiliarityRecord {
	if rec == nil {
		rec = make(FamiliarityRecord)
	}
	prev, ok := rec[id]
	if ok && len(prev.Recent) > 0 {
		last := prev.Recent[len(prev.Recent)-1]
		if at-last < int64(hourMS) {
			return rec
		}
		if float64(at-prev.Since) < cfg.EpisodeHours*hourMS {
			nextRec := cloneFamiliarityRecord(rec)
			next := prev
			next.Recent = append([]int64(nil), prev.Recent...)
			next.Recent[len(next.Recent)-1] = at
			nextRec[id] = next
			return nextRec
		}
	}
	recent := append([]int64(nil), prev.Recent...)
	recent = append(recent, at)
	if cfg.RecentKeep > 0 && len(recent) > cfg.RecentKeep {
		recent = recent[len(recent)-cfg.RecentKeep:]
	}
	first := prev.First
	if !ok {
		first = at
	}
	nextRec := cloneFamiliarityRecord(rec)
	nextRec[id] = Uses{
		Recent: recent,
		Count:  prev.Count + 1,
		First:  first,
		Since:  at,
	}
	return nextRec
}

func cloneFamiliarityRecord(rec FamiliarityRecord) FamiliarityRecord {
	out := make(FamiliarityRecord, len(rec)+1)
	for k, v := range rec {
		out[k] = v
	}
	return out
}

func sameFamiliarityRecord(a, b FamiliarityRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for k, va := range a {
		vb, ok := b[k]
		if !ok || va.Count != vb.Count || va.First != vb.First || va.Since != vb.Since || len(va.Recent) != len(vb.Recent) {
			return false
		}
		for i := range va.Recent {
			if va.Recent[i] != vb.Recent[i] {
				return false
			}
		}
	}
	return true
}

// Activation computes ACT-R base-level activation ln(sum(age^-d)) using Petrov's hybrid approximation.
func Activation(u Uses, nowMS int64, decay float64) float64 {
	age := func(at int64) float64 {
		return math.Max(minAgeHours, float64(nowMS-at)/hourMS)
	}
	var sum float64
	for _, at := range u.Recent {
		sum += math.Pow(age(at), -decay)
	}
	older := u.Count - len(u.Recent)
	if older > 0 && len(u.Recent) > 0 {
		from := age(u.First)
		to := age(u.Recent[0])
		if from > to && decay != 1 {
			sum += (float64(older) * (math.Pow(from, 1-decay) - math.Pow(to, 1-decay))) / ((1 - decay) * (from - to))
		} else {
			sum += float64(older) * math.Pow(to, -decay)
		}
	}
	if sum <= 0 {
		return -999
	}
	return math.Log(sum)
}

const (
	storyOneUse       = 15.0
	storyTenfold      = 25.0
	storyRecalled     = 5.0
	storyRecalledMost = 20.0
	storyFewestWhole  = 3
)

// StoryActivation mirrors `storyActivation` in kazusa-ref `memory/familiarity.ts`.
func StoryActivation(page markdown.Page, uses *Uses, nowMS int64, decay float64) float64 {
	last := page.Seen
	if last == "" {
		last = page.Date
	}
	age := 24.0
	if len(last) >= 10 {
		if t, err := time.Parse(time.RFC3339, last[:10]+"T12:00:00Z"); err == nil {
			age = math.Max(1.0, float64(nowMS-t.UnixMilli())/hourMS)
		}
	}
	strength := storyOneUse
	if page.Strength != nil {
		strength = *page.Strength
	}
	weight := math.Pow(10, (decay*(strength-storyOneUse))/storyTenfold)
	recallSum := 0.0
	if uses != nil {
		recallSum = math.Exp(Activation(*uses, nowMS, decay))
	}
	total := weight*math.Pow(age, -decay) + recallSum
	if total <= 0 {
		return -999
	}
	return math.Log(total)
}

// StoriesInMind mirrors `StoriesInMind` in kazusa-ref `memory/familiarity.ts`.
type StoriesInMind struct {
	Ease  map[string]float64
	Whole map[string]bool
}

// WholeStories mirrors `wholeStories` in kazusa-ref `memory/familiarity.ts`.
func WholeStories(stories []markdown.Page, rec FamiliarityRecord, ease map[string]float64) map[string]bool {
	if len(stories) == 0 {
		return map[string]bool{}
	}
	most := int(math.Ceil(float64(len(stories)) / 3.0))
	if most < storyFewestWhole {
		most = storyFewestWhole
	}
	if most > len(stories) {
		most = len(stories)
	}
	topIDs := func(valFn func(p markdown.Page) float64) []string {
		type scored struct {
			id  string
			val float64
		}
		arr := make([]scored, len(stories))
		for i, p := range stories {
			arr[i] = scored{id: p.ID, val: valFn(p)}
		}
		sort.Slice(arr, func(i, j int) bool {
			if arr[i].val != arr[j].val {
				return arr[i].val > arr[j].val
			}
			return arr[i].id > arr[j].id
		})
		out := make([]string, most)
		for i := 0; i < most; i++ {
			out[i] = arr[i].id
		}
		return out
	}
	big := make(map[string]bool, most)
	for _, id := range topIDs(func(p markdown.Page) float64 {
		str := 0.0
		if p.Strength != nil {
			str = *p.Strength
		}
		cnt := 0
		if u, ok := rec[p.ID]; ok {
			cnt = u.Count
		}
		return str + math.Min(storyRecalledMost, storyRecalled*math.Log2(1+float64(cnt)))
	}) {
		big[id] = true
	}
	whole := make(map[string]bool)
	for _, id := range topIDs(func(p markdown.Page) float64 {
		if v, ok := ease[p.ID]; ok {
			return v
		}
		return math.Inf(-1)
	}) {
		if big[id] {
			whole[id] = true
		}
	}
	return whole
}

// Stories mirrors `familiarity.stories` in kazusa-ref `memory/familiarity.ts`.
func (s *FamiliarityService) Stories(agentID string, now int64, pages []markdown.Page) StoriesInMind {
	var stories []markdown.Page
	for _, p := range pages {
		if p.Kind == "story" {
			stories = append(stories, p)
		}
	}
	if len(stories) == 0 {
		return StoriesInMind{Ease: map[string]float64{}, Whole: map[string]bool{}}
	}
	rec, _ := s.store.Lookup(agentID)
	if rec == nil {
		rec = make(FamiliarityRecord)
	}
	ease := make(map[string]float64, len(stories))
	for _, p := range stories {
		var u *Uses
		if recU, ok := rec[p.ID]; ok {
			cp := recU
			u = &cp
		}
		ease[p.ID] = StoryActivation(p, u, now, s.config.Decay)
	}
	return StoriesInMind{
		Ease:  ease,
		Whole: WholeStories(stories, rec, ease),
	}
}

var isoDatePrefixRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}`)

// fromPage returns when their own page last moved (seen, or its newest note) as epoch ms at 12:00:00Z.
func fromPage(page markdown.Page) (int64, bool) {
	dates := make([]string, 0, 1+len(page.Notes))
	if isoDatePrefixRe.MatchString(page.Seen) {
		dates = append(dates, page.Seen)
	}
	for _, n := range page.Notes {
		if isoDatePrefixRe.MatchString(n.Date) {
			dates = append(dates, n.Date)
		}
	}
	if len(dates) == 0 {
		return 0, false
	}
	sort.Strings(dates)
	latest := dates[len(dates)-1]
	t, err := time.Parse(time.RFC3339, latest[:10]+"T12:00:00Z")
	if err != nil {
		return 0, false
	}
	return t.UnixMilli(), true
}

// FamiliarityStore is the keyed persistence backend for FamiliarityService.
type FamiliarityStore interface {
	Lookup(agentID string) (FamiliarityRecord, bool)
	Register(agentID string, rec FamiliarityRecord) error
}

// FamiliarityService tracks ACT-R familiarity per character, matching kazusa-ref `createFamiliarity`.
type FamiliarityService struct {
	store  FamiliarityStore
	config FamiliarityConfig
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
}

func NewFamiliarityService(store FamiliarityStore, cfg FamiliarityConfig) *FamiliarityService {
	return &FamiliarityService{
		store:  store,
		config: cfg,
		locks:  make(map[string]*sync.Mutex),
	}
}

func (s *FamiliarityService) agentLock(agentID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[agentID]
	if !ok {
		l = &sync.Mutex{}
		s.locks[agentID] = l
	}
	return l
}

// Use records that agentId did something with ids at sim timestamp `at` (ms).
// Writes are serialized per agent; self is skipped and ids are normalized via PageIDOf.
func (s *FamiliarityService) Use(agentID string, ids []string, at int64) error {
	l := s.agentLock(agentID)
	l.Lock()
	defer l.Unlock()

	before, _ := s.store.Lookup(agentID)
	if before == nil {
		before = make(FamiliarityRecord)
	}
	after := before
	seen := make(map[string]bool, len(ids))
	selfID := PageIDOf(agentID)
	for _, rawID := range ids {
		id := PageIDOf(rawID)
		if id == selfID || seen[id] {
			continue
		}
		seen[id] = true
		after = WithUse(after, id, at, s.config)
	}
	if !sameFamiliarityRecord(before, after) {
		return s.store.Register(agentID, after)
	}
	return nil
}

// Since returns page ids the character did something with since `since` (ms), latest first.
// Includes a 1-hour lookback (`since - HOUR_MS`) because writes within the hour are coalesced.
func (s *FamiliarityService) Since(agentID string, since int64) []string {
	rec, _ := s.store.Lookup(agentID)
	if len(rec) == 0 {
		return nil
	}
	type item struct {
		id string
		at int64
	}
	cutoff := since - int64(hourMS)
	var hits []item
	for id, u := range rec {
		at := u.First
		if len(u.Recent) > 0 {
			at = u.Recent[len(u.Recent)-1]
		}
		if at > cutoff {
			hits = append(hits, item{id: id, at: at})
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].at != hits[j].at {
			return hits[i].at > hits[j].at
		}
		return hits[i].id < hits[j].id
	})
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.id
	}
	return out
}

// Scores returns ACT-R activation by page id at `now` (ms), combining recorded uses
// and when each personal page last moved (`seen` or newest note date <= now).
func (s *FamiliarityService) Scores(agentID string, now int64, pages []markdown.Page) map[string]float64 {
	rec, _ := s.store.Lookup(agentID)
	if rec == nil {
		rec = make(FamiliarityRecord)
	}
	latest := make(map[string]int64)
	for _, p := range pages {
		if at, ok := fromPage(p); ok && at <= now {
			latest[p.ID] = at
		}
	}
	allIDs := make(map[string]bool, len(rec)+len(latest))
	for id := range rec {
		allIDs[id] = true
	}
	for id := range latest {
		allIDs[id] = true
	}
	scores := make(map[string]float64, len(allIDs))
	for id := range allIDs {
		usesRec := rec
		if pageAt, ok := latest[id]; ok {
			usesRec = WithUse(rec, id, pageAt, s.config)
		}
		if own, ok := usesRec[id]; ok {
			scores[id] = Activation(own, now, s.config.Decay)
		}
	}
	return scores
}

type RankedEntity struct {
	ID         string  `json:"id"`
	Activation float64 `json:"activation"`
}

func TopFamiliar(rec FamiliarityRecord, nowMS int64, decay float64, limit int) []RankedEntity {
	if len(rec) == 0 {
		return nil
	}
	list := make([]RankedEntity, 0, len(rec))
	for id, u := range rec {
		list = append(list, RankedEntity{
			ID:         id,
			Activation: Activation(u, nowMS, decay),
		})
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].Activation > list[j].Activation
	})
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	return list
}
