package location

import (
	"container/heap"
	"math"
	"sort"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

type Leg struct {
	PlaceID string `json:"placeId"`
	At      int64  `json:"at"`
}

type TripPurpose struct {
	Description string `json:"description"`
	Minutes     int    `json:"minutes"`
}

type Trip struct {
	TaskID       string       `json:"taskId"`
	Purpose      *TripPurpose `json:"purpose,omitempty"`
	To           string       `json:"to"`
	DepartAt     int64        `json:"departAt"`
	ArriveAt     int64        `json:"arriveAt"`
	Legs         []Leg        `json:"legs"`
	UsualMinutes float64      `json:"usualMinutes"`
}

type LocationRecord struct {
	PlaceID string   `json:"placeId"`
	Since   int64    `json:"since"`
	Trip    *Trip    `json:"trip,omitempty"`
	Noticed []string `json:"noticed,omitempty"`
}

type Position struct {
	Kind    string `json:"kind"` // "at" or "traveling"
	PlaceID string `json:"placeId,omitempty"`
	Since   int64  `json:"since,omitempty"`
	From    string `json:"from,omitempty"`
	Near    string `json:"near,omitempty"`
	Trip    *Trip  `json:"trip,omitempty"`
}

type PlaceNode struct {
	ID           string                `json:"id"`
	Name         string                `json:"name"`
	Aliases      []string              `json:"aliases,omitempty"`
	Parent       string                `json:"parent,omitempty"`
	Summary      string                `json:"summary"`
	EntryMinutes float64               `json:"entryMinutes"`
	Connections  []markdown.Connection `json:"connections,omitempty"`
}

type WorldMap struct {
	Places map[string]PlaceNode
}

func NewWorldMap() *WorldMap {
	return &WorldMap{Places: make(map[string]PlaceNode)}
}

func (m *WorldMap) AddPlace(p PlaceNode) {
	m.Places[p.ID] = p
}

func (m *WorldMap) PlaceLabel(id string) string {
	if p, ok := m.Places[id]; ok && p.Name != "" {
		return p.Name
	}
	return id
}

func (m *WorldMap) ResolvePlace(query string) (string, bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return "", false
	}
	if _, ok := m.Places[q]; ok {
		return q, true
	}
	for id, p := range m.Places {
		if strings.ToLower(p.Name) == q {
			return id, true
		}
		for _, a := range p.Aliases {
			if strings.ToLower(a) == q {
				return id, true
			}
		}
	}
	return "", false
}

// PositionAt computes the pure position of a character at sim timestamp `at` (ms).
func PositionAt(rec LocationRecord, at int64) Position {
	if rec.Trip == nil || at < rec.Trip.DepartAt {
		return Position{Kind: "at", PlaceID: rec.PlaceID, Since: rec.Since}
	}
	if at >= rec.Trip.ArriveAt {
		return Position{Kind: "at", PlaceID: rec.Trip.To, Since: rec.Trip.ArriveAt}
	}
	near := rec.PlaceID
	bestDiff := int64(math.MaxInt64)
	for _, leg := range rec.Trip.Legs {
		d := leg.At - at
		if d < 0 {
			d = -d
		}
		if d < bestDiff {
			bestDiff = d
			near = leg.PlaceID
		}
	}
	return Position{
		Kind: "traveling",
		From: rec.PlaceID,
		Near: near,
		Trip: rec.Trip,
	}
}

type edge struct {
	to      string
	minutes float64
}

func (m *WorldMap) neighbors(id string) []edge {
	p, ok := m.Places[id]
	if !ok {
		return nil
	}
	best := make(map[string]float64)
	add := func(to string, minutes float64) {
		if to == "" || to == id {
			return
		}
		if _, exists := m.Places[to]; !exists {
			return
		}
		if cur, seen := best[to]; !seen || minutes < cur {
			best[to] = minutes
		}
	}
	for _, c := range p.Connections {
		if len(c.Ways) > 0 {
			add(c.To, c.Ways[0].Minutes)
		}
	}
	for oid, other := range m.Places {
		if oid == id {
			continue
		}
		for _, c := range other.Connections {
			if c.To == id && len(c.Ways) > 0 {
				add(oid, c.Ways[0].Minutes)
			}
		}
		if other.Parent == id {
			add(oid, other.EntryMinutes)
		}
	}
	if p.Parent != "" {
		add(p.Parent, p.EntryMinutes)
	}
	out := make([]edge, 0, len(best))
	for to, mins := range best {
		out = append(out, edge{to: to, minutes: mins})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].to < out[j].to })
	return out
}

type pqItem struct {
	id   string
	dist float64
}
type minHeap []pqItem

func (h minHeap) Len() int { return len(h) }
func (h minHeap) Less(i, j int) bool {
	if h[i].dist != h[j].dist {
		return h[i].dist < h[j].dist
	}
	return h[i].id < h[j].id
}
func (h minHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *minHeap) Push(x any)        { *h = append(*h, x.(pqItem)) }
func (h *minHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

// RouteBetween finds the shortest travel legs between `from` and `to`.
func (m *WorldMap) RouteBetween(from, to string, departAt int64) (Trip, bool) {
	if from == to {
		return Trip{
			To:       to,
			DepartAt: departAt,
			ArriveAt: departAt,
			Legs:     []Leg{{PlaceID: to, At: departAt}},
		}, true
	}
	dist := map[string]float64{from: 0}
	prev := map[string]string{}
	pq := &minHeap{{id: from, dist: 0}}
	heap.Init(pq)

	for pq.Len() > 0 {
		cur := heap.Pop(pq).(pqItem)
		if cur.id == to {
			break
		}
		if cur.dist > dist[cur.id] {
			continue
		}
		for _, e := range m.neighbors(cur.id) {
			nd := cur.dist + e.minutes
			if old, ok := dist[e.to]; !ok || nd < old {
				dist[e.to] = nd
				prev[e.to] = cur.id
				heap.Push(pq, pqItem{id: e.to, dist: nd})
			}
		}
	}

	totalMin, ok := dist[to]
	if !ok {
		return Trip{}, false
	}
	var path []string
	for cur := to; cur != ""; cur = prev[cur] {
		path = append(path, cur)
		if cur == from {
			break
		}
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	legs := make([]Leg, len(path))
	for i, pid := range path {
		legs[i] = Leg{
			PlaceID: pid,
			At:      departAt + int64(dist[pid]*60_000),
		}
	}
	return Trip{
		To:           to,
		DepartAt:     departAt,
		ArriveAt:     departAt + int64(totalMin*60_000),
		Legs:         legs,
		UsualMinutes: totalMin,
	}, true
}
