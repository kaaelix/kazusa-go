package stage

import (
	"sync"
	"time"
)

// AwayMS mirrors `AWAY_MS` in kazusa-ref `stage/absence.ts`.
const AwayMS = 30 * time.Minute

// Absence releases a played character back to its model after a person has had
// no page open for AwayMS (`stage/absence.ts`).
type Absence struct {
	mu     sync.Mutex
	open   map[string]int
	timers map[string]*time.Timer
	left   func(person string)
	away   time.Duration
}

func NewAbsence(left func(person string), away time.Duration) *Absence {
	if away <= 0 {
		away = AwayMS
	}
	return &Absence{
		open:   make(map[string]int),
		timers: make(map[string]*time.Timer),
		left:   left,
		away:   away,
	}
}

// Expect starts counting for a person who currently has no open page.
func (a *Absence) Expect(person string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.expectLocked(person)
}

func (a *Absence) expectLocked(person string) {
	if a.open[person] > 0 {
		return
	}
	if _, exists := a.timers[person]; exists {
		return
	}
	a.timers[person] = time.AfterFunc(a.away, func() {
		a.mu.Lock()
		delete(a.timers, person)
		cb := a.left
		a.mu.Unlock()
		if cb != nil {
			cb(person)
		}
	})
}

// IsGone reports true when the person has no open page and no active countdown.
func (a *Absence) IsGone(person string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, counting := a.timers[person]
	return a.open[person] == 0 && !counting
}

// Here marks a page opened for `person` and returns an idempotent close callback.
func (a *Absence) Here(person string) func() {
	a.mu.Lock()
	if t, ok := a.timers[person]; ok {
		t.Stop()
		delete(a.timers, person)
	}
	a.open[person]++
	a.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			if a.open[person] <= 1 {
				delete(a.open, person)
				a.expectLocked(person)
				a.mu.Unlock()
				return
			}
			a.open[person]--
			a.mu.Unlock()
		})
	}
}

// Close stops all pending countdown timers.
func (a *Absence) Close() {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, t := range a.timers {
		t.Stop()
		delete(a.timers, k)
	}
}
