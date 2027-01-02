package perception

import (
	"math"
	"sync"
	"time"
)

const (
	HeadStartOneToOneMS = 600_000.0
	HeadStartGroupMS    = 120_000.0
)

type StimulusPriority struct {
	ByPlayer bool
	OneToOne bool
}

// HeadStartMs mirrors `headStartMs` in kazusa-ref `perception/brain-slots.ts`.
func HeadStartMs(items []StimulusPriority) float64 {
	best := 0.0
	for _, it := range items {
		if !it.ByPlayer {
			continue
		}
		hs := HeadStartGroupMS
		if it.OneToOne {
			hs = HeadStartOneToOneMS
		}
		if hs > best {
			best = hs
		}
	}
	return best
}

type slotWaiter struct {
	rank     float64
	seq      uint64
	onGrant  func()
	onCancel func()
}

// BrainSlots limits concurrent LLM brain runs across the cast with fair player head-starts.
type BrainSlots struct {
	mu                 sync.Mutex
	chosen             *int
	chosenPlayersFirst *bool
	nextSeq            uint64
	held               map[string]int
	dispatching        map[string]struct{}
	waiting            map[string]slotWaiter
	now                func() float64
}

func NewBrainSlots(nowFn func() float64) *BrainSlots {
	if nowFn == nil {
		start := time.Now()
		nowFn = func() float64 {
			return float64(time.Since(start).Microseconds()) / 1000.0
		}
	}
	return &BrainSlots{
		held:        make(map[string]int),
		dispatching: make(map[string]struct{}),
		waiting:     make(map[string]slotWaiter),
		now:         nowFn,
	}
}

func (b *BrainSlots) Acquire(agentID string, limit int, onGrant func(), headStart float64) bool {
	return b.AcquireCancelable(agentID, limit, onGrant, nil, headStart)
}

// AcquireCancelable works like Acquire (`perception/brain-slots.ts:44-62`), while also invoking
// the superseded waiter's onCancel callback if a newer request replaces an existing waiter for
// the same agentID (preventing orphaned Go goroutines from leaking until timeout).
func (b *BrainSlots) AcquireCancelable(agentID string, limit int, onGrant, onCancel func(), headStart float64) bool {
	b.mu.Lock()
	if n, ok := b.held[agentID]; ok {
		b.held[agentID] = n + 1
		b.mu.Unlock()
		return true
	}
	if len(b.held) < limit && len(b.waiting) == 0 {
		b.held[agentID] = 1
		b.mu.Unlock()
		return true
	}
	rank := b.now() - headStart
	var prevCancel func()
	if prev, ok := b.waiting[agentID]; ok {
		rank = math.Min(prev.rank, rank)
		prevCancel = prev.onCancel
	}
	b.nextSeq++
	b.waiting[agentID] = slotWaiter{rank: rank, seq: b.nextSeq, onGrant: onGrant, onCancel: onCancel}
	b.mu.Unlock()
	if prevCancel != nil {
		prevCancel()
	}
	return false
}

// HasSlotOrWaiting returns true when agentID currently holds a brain slot or is queued for one.
func (b *BrainSlots) HasSlotOrWaiting(agentID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.held[agentID]; ok {
		return true
	}
	_, ok := b.waiting[agentID]
	return ok
}

// CancelWait removes agentID from the waiting queue (e.g. when sent offstage) and invokes its onCancel.
func (b *BrainSlots) CancelWait(agentID string) {
	b.mu.Lock()
	prev, ok := b.waiting[agentID]
	if ok {
		delete(b.waiting, agentID)
	}
	b.mu.Unlock()
	if ok && prev.onCancel != nil {
		prev.onCancel()
	}
}

func (b *BrainSlots) Dispatch(agentID string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.held[agentID]; ok {
		b.dispatching[agentID] = struct{}{}
	}
}

func (b *BrainSlots) IsDispatching(agentID string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.dispatching[agentID]
	return ok
}

func (b *BrainSlots) Limit(configured int) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.chosen != nil {
		return *b.chosen
	}
	return configured
}

func (b *BrainSlots) PlayersFirst(configured bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.chosenPlayersFirst != nil {
		return *b.chosenPlayersFirst
	}
	return configured
}

func (b *BrainSlots) Release(agentID string, limit int) {
	b.mu.Lock()
	if n := b.held[agentID]; n > 1 {
		b.held[agentID] = n - 1
		b.mu.Unlock()
		return
	}
	delete(b.held, agentID)
	delete(b.dispatching, agentID)
	callbacks := b.popGrantsLocked(limit)
	b.mu.Unlock()
	for _, fn := range callbacks {
		if fn != nil {
			fn()
		}
	}
}

func (b *BrainSlots) ChooseLimit(limit *int, configured int) {
	b.mu.Lock()
	b.chosen = limit
	effective := configured
	if b.chosen != nil {
		effective = *b.chosen
	}
	callbacks := b.popGrantsLocked(effective)
	b.mu.Unlock()
	for _, fn := range callbacks {
		if fn != nil {
			fn()
		}
	}
}

func (b *BrainSlots) ChoosePlayersFirst(enabled *bool) {
	b.mu.Lock()
	b.chosenPlayersFirst = enabled
	b.mu.Unlock()
}

func (b *BrainSlots) popGrantsLocked(limit int) []func() {
	var grants []func()
	for len(b.held) < limit && len(b.waiting) > 0 {
		var bestID string
		var bestWaiter slotWaiter
		first := true
		for id, w := range b.waiting {
			if first || w.rank < bestWaiter.rank || (w.rank == bestWaiter.rank && w.seq < bestWaiter.seq) {
				bestID = id
				bestWaiter = w
				first = false
			}
		}
		delete(b.waiting, bestID)
		b.held[bestID] = 1
		grants = append(grants, bestWaiter.onGrant)
	}
	return grants
}
