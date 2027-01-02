package sim

import (
	"context"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type StreamEvent struct {
	Seq     int64          `json:"seq"`
	SimTime float64        `json:"simTime"`
	Kind    string         `json:"kind"`
	Actors  []string       `json:"actors,omitempty"`
	Payload map[string]any `json:"payload,omitempty"`
}

type World struct {
	mu      sync.RWMutex
	store   *store.Store
	running bool
	speed   float64
	simTime float64
	seq     int64

	subsMu sync.Mutex
	subs   map[chan StreamEvent]struct{}
}

func NewWorld(st *store.Store) *World {
	w := &World{
		store:   st,
		running: false, // start paused until operator presses play
		speed:   0.0,
		simTime: 0,
		subs:    make(map[chan StreamEvent]struct{}),
	}
	var saved struct {
		Running bool    `json:"running"`
		Speed   float64 `json:"speed"`
		SimTime float64 `json:"simTime"`
	}
	if st.GetWorldJSON("clock", &saved) {
		w.running = saved.Running
		if saved.Speed >= 0 {
			w.speed = saved.Speed
		}
		w.simTime = saved.SimTime
	}
	return w
}

func (w *World) State() (running bool, speed, simTime float64) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.running, w.speed, w.simTime
}

func (w *World) SetClock(running *bool, speed *float64) {
	w.mu.Lock()
	if running != nil {
		w.running = *running
	}
	if speed != nil && *speed >= 0 {
		w.speed = *speed
	}
	r, sp, st := w.running, w.speed, w.simTime
	w.mu.Unlock()

	_ = w.store.SetWorldJSON("clock", map[string]any{
		"running": r,
		"speed":   sp,
		"simTime": st,
	})
	w.Broadcast("clock", nil, map[string]any{"running": r, "speed": sp})
}

// SyncFromClock keeps sim.World aligned with internal/clock state changes (set_speed, advance, hold).
func (w *World) SyncFromClock(running bool, speed, simTimeSec float64) {
	w.mu.Lock()
	w.running = running
	if speed >= 0 {
		w.speed = speed
	}
	w.simTime = simTimeSec
	r, sp, st := w.running, w.speed, w.simTime
	w.mu.Unlock()

	_ = w.store.SetWorldJSON("clock", map[string]any{
		"running": r,
		"speed":   sp,
		"simTime": st,
	})
	w.Broadcast("clock", nil, map[string]any{"running": r, "speed": sp, "simTime": st})
}

func (w *World) Subscribe() (<-chan StreamEvent, func()) {
	ch := make(chan StreamEvent, 64)
	w.subsMu.Lock()
	w.subs[ch] = struct{}{}
	w.subsMu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			w.subsMu.Lock()
			delete(w.subs, ch)
			close(ch)
			w.subsMu.Unlock()
		})
	}
}

func (w *World) Broadcast(kind string, actors []string, payload map[string]any) {
	w.mu.Lock()
	w.seq++
	ev := StreamEvent{
		Seq:     w.seq,
		SimTime: w.simTime,
		Kind:    kind,
		Actors:  actors,
		Payload: payload,
	}
	w.mu.Unlock()

	w.subsMu.Lock()
	for ch := range w.subs {
		select {
		case ch <- ev:
		default:
			// Drop for slow consumers so memory stays bounded.
		}
	}
	w.subsMu.Unlock()
}

// Run starts the simulation tick loop until ctx is canceled.
func (w *World) Run(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	saveCount := 0
	for {
		select {
		case <-ctx.Done():
			w.persistClock()
			return
		case <-ticker.C:
			w.mu.Lock()
			if w.running && w.speed > 0 {
				w.simTime += w.speed
			}
			running, speed, simTime := w.running, w.speed, w.simTime
			w.mu.Unlock()

			if running && speed > 0 {
				saveCount++
				if saveCount%15 == 0 {
					w.persistClock()
				}
				w.Broadcast("tick", nil, map[string]any{
					"running": running,
					"speed":   speed,
					"simTime": simTime,
				})
			}
		}
	}
}

func (w *World) persistClock() {
	r, sp, st := w.State()
	_ = w.store.SetWorldJSON("clock", map[string]any{
		"running": r,
		"speed":   sp,
		"simTime": st,
	})
}
