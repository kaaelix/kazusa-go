package messaging

import (
	"context"
	"sort"
	"sync"
)

type FloorChoice string

const (
	FloorCutIn FloorChoice = "CUT_IN"
	FloorNext  FloorChoice = "NEXT"
	FloorWait  FloorChoice = "WAIT"
)

type FloorFacts struct {
	Speaking []string `json:"speaking"`
	Turn     string   `json:"turn,omitempty"`
	Waiting  int      `json:"waiting"`
}

type FloorClaim struct {
	AgentID string
	PlanID  string
	Choice  FloorChoice // "NEXT" or "WAIT"
}

type floorWaiter struct {
	claim FloorClaim
	order int64
	grant chan struct{}
	once  sync.Once
}

func (w *floorWaiter) wake() {
	w.once.Do(func() { close(w.grant) })
}

type roomFloor struct {
	speaking map[string]string // planID -> agentID
	turnID   string
	turnPlan string
	turnOpen bool
	waiting  []*floorWaiter
}

// Floors is a 100% port of `Floors` in kazusa-ref `messaging/floor.ts`.
type Floors struct {
	mu    sync.Mutex
	rooms map[string]*roomFloor
	order int64
}

func NewFloors() *Floors {
	return &Floors{rooms: make(map[string]*roomFloor)}
}

func (f *Floors) getRoomLocked(chatID string) *roomFloor {
	r, ok := f.rooms[chatID]
	if !ok {
		r = &roomFloor{speaking: make(map[string]string)}
		f.rooms[chatID] = r
	}
	return r
}

func (f *Floors) Contested(chatID, agentID, planID string) *FloorFacts {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rooms[chatID]
	if !ok {
		return nil
	}
	others := 0
	for _, w := range r.waiting {
		if w.claim.PlanID != planID {
			others++
		}
	}
	seenSp := make(map[string]bool)
	speaking := make([]string, 0)
	hasOtherPlan := false
	for p, a := range r.speaking {
		if p != planID {
			hasOtherPlan = true
			if a != agentID && !seenSp[a] {
				seenSp[a] = true
				speaking = append(speaking, a)
			}
		}
	}
	if !hasOtherPlan && others == 0 && (!r.turnOpen || r.turnPlan == planID) {
		return nil
	}
	facts := &FloorFacts{
		Speaking: speaking,
		Waiting:  others,
	}
	if r.turnOpen && r.turnID != agentID {
		facts.Turn = r.turnID
	}
	return facts
}

func (f *Floors) CutIn(chatID, agentID, planID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.getRoomLocked(chatID)
	r.speaking[planID] = agentID
	r.turnID = agentID
	r.turnPlan = planID
	r.turnOpen = true
}

// Take waits for the floor using NEXT > current turn > WAIT priority, respecting ctx and release.
func (f *Floors) Take(ctx context.Context, chatID string, claim FloorClaim, release <-chan struct{}) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	r := f.getRoomLocked(chatID)
	if release != nil {
		select {
		case <-release:
			r.speaking[claim.PlanID] = claim.AgentID
			f.mu.Unlock()
			return nil
		default:
		}
	}
	f.order++
	w := &floorWaiter{
		claim: claim,
		order: f.order,
		grant: make(chan struct{}),
	}
	r.waiting = append(r.waiting, w)
	f.nextLocked(chatID)
	f.mu.Unlock()

	select {
	case <-w.grant:
		return nil
	case <-ctx.Done():
		// Guard against simultaneous grant + cancel so r.speaking never leaks.
		select {
		case <-w.grant:
			return nil
		default:
		}
		f.mu.Lock()
		stillWaiting := false
		for _, cand := range r.waiting {
			if cand == w {
				stillWaiting = true
				break
			}
		}
		if !stillWaiting {
			f.mu.Unlock()
			return nil
		}
		f.removeWaiterLocked(chatID, w)
		f.nextLocked(chatID)
		f.mu.Unlock()
		return ctx.Err()
	case <-release:
		f.mu.Lock()
		f.removeWaiterLocked(chatID, w)
		rr := f.getRoomLocked(chatID)
		rr.speaking[claim.PlanID] = claim.AgentID
		w.wake()
		f.mu.Unlock()
		return nil
	}
}

func (f *Floors) Done(chatID, planID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rooms[chatID]
	if !ok {
		return
	}
	delete(r.speaking, planID)
	f.nextLocked(chatID)
}

func (f *Floors) EndTurn(chatID, planID string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.rooms[chatID]
	if !ok {
		return
	}
	if r.turnPlan == planID {
		r.turnOpen = false
	}
	delete(r.speaking, planID)
	f.nextLocked(chatID)
}

func (f *Floors) removeWaiterLocked(chatID string, target *floorWaiter) {
	r, ok := f.rooms[chatID]
	if !ok {
		return
	}
	out := r.waiting[:0]
	for _, w := range r.waiting {
		if w != target {
			out = append(out, w)
		}
	}
	r.waiting = out
}

func (f *Floors) nextLocked(chatID string) {
	r, ok := f.rooms[chatID]
	if !ok {
		return
	}
	if len(r.speaking) == 0 {
		turnPlan := ""
		if r.turnOpen {
			turnPlan = r.turnPlan
		}
		var nextCandidates []*floorWaiter
		var turnCandidate *floorWaiter
		var waitCandidates []*floorWaiter
		for _, w := range r.waiting {
			if w.claim.Choice == FloorNext && w.claim.PlanID != turnPlan {
				nextCandidates = append(nextCandidates, w)
			}
			if turnPlan != "" && w.claim.PlanID == turnPlan && turnCandidate == nil {
				turnCandidate = w
			}
			if w.claim.Choice == FloorWait {
				waitCandidates = append(waitCandidates, w)
			}
		}
		byOrder := func(list []*floorWaiter) *floorWaiter {
			if len(list) == 0 {
				return nil
			}
			sort.Slice(list, func(i, j int) bool { return list[i].order < list[j].order })
			return list[0]
		}
		var winner *floorWaiter
		if w := byOrder(nextCandidates); w != nil {
			winner = w
		} else if turnCandidate != nil {
			winner = turnCandidate
		} else if turnPlan == "" {
			winner = byOrder(waitCandidates)
		}
		if winner != nil {
			f.removeWaiterLocked(chatID, winner)
			r.speaking[winner.claim.PlanID] = winner.claim.AgentID
			r.turnID = winner.claim.AgentID
			r.turnPlan = winner.claim.PlanID
			r.turnOpen = true
			winner.wake()
			return
		}
	}
	if len(r.speaking) == 0 && len(r.waiting) == 0 && !r.turnOpen {
		delete(f.rooms, chatID)
	}
}
