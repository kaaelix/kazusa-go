package core

import (
	"container/list"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
)

// --- realtime.ts ---

type JournalIdentity struct {
	SimTime float64
	Kind    string
	Actors  []string
	Payload map[string]any
}

// JournalKey mirrors `journalKey` in kazusa-ref `realtime.ts`.
func JournalKey(e JournalIdentity) string {
	entityID := ""
	if lines, ok := e.Payload["lines"].([]any); ok {
		var ids []string
		for _, item := range lines {
			if m, ok := item.(map[string]any); ok {
				if m["messageId"] == nil {
					ids = append(ids, "undefined")
				} else {
					ids = append(ids, fmt.Sprintf("%v", m["messageId"]))
				}
			}
		}
		entityID = strings.Join(ids, ",")
	} else if lines, ok := e.Payload["lines"].([]map[string]any); ok {
		var ids []string
		for _, m := range lines {
			if m["messageId"] == nil {
				ids = append(ids, "undefined")
			} else {
				ids = append(ids, fmt.Sprintf("%v", m["messageId"]))
			}
		}
		entityID = strings.Join(ids, ",")
	}
	if entityID == "" {
		if s, ok := e.Payload["tunedOut"].(string); ok && s != "" {
			entityID = s
		} else if s, ok := e.Payload["taskId"].(string); ok && s != "" {
			entityID = s
		} else if s, ok := e.Payload["messageId"].(string); ok && s != "" {
			entityID = s
		}
	}
	return fmt.Sprintf("%s:%s:%s:%s", e.Kind, strings.Join(e.Actors, ","), strconv.FormatFloat(e.SimTime, 'f', -1, 64), entityID)
}

// JournalSeq mirrors `withJournalSeq` FNV-1a sequence calculation in `realtime.ts`.
func JournalSeq(e JournalIdentity) int64 {
	var hash uint32 = 0x811c9dc5
	for _, r := range JournalKey(e) {
		hash ^= uint32(r)
		hash *= 0x01000193
	}
	return int64(math.Floor(e.SimTime))*1000 + int64(hash%1000)
}

// Broadcaster mirrors `KazusaRealtimeBroadcaster` in `realtime.ts`.
type Broadcaster struct {
	mu        sync.RWMutex
	nextID    int
	listeners map[int]func(event map[string]any)
}

func NewBroadcaster() *Broadcaster {
	return &Broadcaster{listeners: make(map[int]func(event map[string]any))}
}

func (b *Broadcaster) Subscribe(fn func(event map[string]any)) func() {
	b.mu.Lock()
	b.nextID++
	id := b.nextID
	b.listeners[id] = fn
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		delete(b.listeners, id)
		b.mu.Unlock()
	}
}

func (b *Broadcaster) Broadcast(event map[string]any) {
	b.mu.RLock()
	fns := make([]func(event map[string]any), 0, len(b.listeners))
	for _, fn := range b.listeners {
		fns = append(fns, fn)
	}
	b.mu.RUnlock()
	for _, fn := range fns {
		func() {
			defer func() { _ = recover() }()
			fn(event)
		}()
	}
}

// --- state.ts ---

const DefaultStateCacheLimit = 4096

var (
	ByCharacterNamespaces = []string{
		"brain-closings", "desires", "familiarity", "inbox", "location", "memory",
		"pace", "records", "stage", "stats", "tasks", "turn-notes",
	}
	ByScopeNamespaces = []string{"contextSettings", "models"}
)

// StateCacheStats mirrors `StateCacheStats` in `state.ts`.
type StateCacheStats struct {
	Namespace string `json:"namespace"`
	Entries   int    `json:"entries"`
	Bytes     int    `json:"bytes"`
	Hits      int64  `json:"hits"`
	Misses    int64  `json:"misses"`
	Evictions int64  `json:"evictions"`
}

type cacheItem struct {
	key string
	val any
}

// StateCache is a bounded LRU write-through cache matching `cachedStore` in `state.ts`.
type StateCache struct {
	mu        sync.Mutex
	namespace string
	limit     int
	order     *list.List
	items     map[string]*list.Element
	hits      int64
	misses    int64
	evictions int64
	full      bool
	warn      func(string)
}

func NewStateCache(namespace string, limit int, warn func(string)) *StateCache {
	if limit <= 0 {
		limit = DefaultStateCacheLimit
	}
	return &StateCache{
		namespace: namespace,
		limit:     limit,
		order:     list.New(),
		items:     make(map[string]*list.Element),
		warn:      warn,
	}
}

func (c *StateCache) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		c.misses++
		return nil, false
	}
	c.hits++
	c.order.MoveToBack(el)
	return el.Value.(cacheItem).val, true
}

func (c *StateCache) Set(key string, val any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		el.Value = cacheItem{key: key, val: val}
		c.order.MoveToBack(el)
		return
	}
	el := c.order.PushBack(cacheItem{key: key, val: val})
	c.items[key] = el
	if c.order.Len() > c.limit {
		front := c.order.Front()
		c.order.Remove(front)
		delete(c.items, front.Value.(cacheItem).key)
		c.evictions++
		if !c.full {
			c.full = true
			if c.warn != nil {
				c.warn(fmt.Sprintf("Kazusa state cache %q reached %d keys; the least recently used are dropped.", c.namespace, c.limit))
			}
		}
	}
}

func (c *StateCache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.items[key]; ok {
		c.order.Remove(el)
		delete(c.items, key)
	}
}

func (c *StateCache) Reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.order.Init()
	c.items = make(map[string]*list.Element)
	c.hits, c.misses, c.evictions = 0, 0, 0
	c.full = false
}

func (c *StateCache) Stats() StateCacheStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	totalBytes := 0
	for k, el := range c.items {
		b, _ := json.Marshal(el.Value.(cacheItem).val)
		totalBytes += len(k) + len(b)
	}
	return StateCacheStats{
		Namespace: c.namespace,
		Entries:   c.order.Len(),
		Bytes:     totalBytes,
		Hits:      c.hits,
		Misses:    c.misses,
		Evictions: c.evictions,
	}
}
