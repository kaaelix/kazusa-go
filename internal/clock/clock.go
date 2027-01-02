package clock

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"
)

// NEVER is before any valid simulation timestamp, for events that have not happened yet
// (not 0, since worlds can start before 1970). Mirrors `NEVER` in `clock/types.ts:7`.
const NEVER int64 = -8_640_000_000_000_000

// Hold mirrors `ClockHoldSchema` in kazusa-ref `packages/client/src/index.ts:534-540`:
// `{ provider: string, problem: "credit" | "key", at: number }`.
type Hold struct {
	Provider string `json:"provider"`
	Problem  string `json:"problem"` // "credit" | "key"
	At       int64  `json:"at"`
}

// Snapshot mirrors `ClockSnapshot` in kazusa-ref `clock/types.ts`.
type Snapshot struct {
	SimTime   int64   `json:"simTime"`
	Speed     float64 `json:"speed"`
	Formatted string  `json:"formatted"`
	Hold      *Hold   `json:"hold,omitempty"`
}

// PersistedRecord mirrors `ClockPersistedRecord` in `clock/types.ts`.
type PersistedRecord struct {
	SimTime int64   `json:"simTime"`
	Speed   float64 `json:"speed"`
	Hold    *Hold   `json:"hold,omitempty"`
	Ran     bool    `json:"ran,omitempty"`
}

// Store is the persistence boundary for Clock.
type Store interface {
	Load() (PersistedRecord, bool, error)
	Save(rec PersistedRecord) error
}

// State is the wire format returned by `/kazusa/world` and `/kazusa/clock`.
type State struct {
	SimTime   int64   `json:"simTime"`
	Speed     float64 `json:"speed"`
	UpdatedAt int64   `json:"updatedAt"`
	Hold      *Hold   `json:"hold,omitempty"`
}

type Listener func(snapshot, previous Snapshot)

type Options struct {
	Store          Store
	InitialTime    int64
	HasInitialTime bool
	DefaultSpeed   *float64
	StartPaused    bool
	LoadedSave     bool
	NowWallMS      func() int64
}

// Clock is a full port of `Clock` in kazusa-ref `clock/clock.ts`.
type Clock struct {
	mu          sync.Mutex
	store       Store
	startPaused bool
	loadedSave  bool
	hasStart    bool
	start       int64
	nowWallMS   func() int64

	simTime     int64
	anchorTime  int64
	speed       float64
	hold        *Hold
	ran         bool
	initialized bool
	listeners   map[int]Listener
	nextSub     int
}

func New(opts Options) (*Clock, error) {
	speed := 1.0
	if opts.DefaultSpeed != nil {
		if *opts.DefaultSpeed < 0 || math.IsNaN(*opts.DefaultSpeed) || math.IsInf(*opts.DefaultSpeed, 0) {
			return nil, fmt.Errorf("Simulation speed cannot be negative: %v", *opts.DefaultSpeed)
		}
		speed = *opts.DefaultSpeed
	}
	wall := opts.NowWallMS
	if wall == nil {
		wall = func() int64 { return time.Now().UnixMilli() }
	}
	now := wall()
	sim := now
	hasStart := false
	if opts.HasInitialTime || opts.InitialTime > 0 {
		sim = opts.InitialTime
		hasStart = true
	}
	if opts.StartPaused {
		speed = 0
	}
	return &Clock{
		store:       opts.Store,
		startPaused: opts.StartPaused,
		loadedSave:  opts.LoadedSave,
		hasStart:    hasStart,
		start:       opts.InitialTime,
		nowWallMS:   wall,
		simTime:     sim,
		anchorTime:  now,
		speed:       speed,
		listeners:   make(map[int]Listener),
	}, nil
}

func formatUTC(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("Monday, Jan 2, 2006, 03:04:05 PM")
}

func (c *Clock) Init() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.initialized {
		return nil
	}
	var loaded bool
	var rec PersistedRecord
	if c.store != nil {
		var err error
		rec, loaded, err = c.store.Load()
		if err != nil {
			return err
		}
	}
	if loaded {
		c.simTime = rec.SimTime
		c.speed = rec.Speed
		c.ran = rec.Ran || rec.Speed > 0
		if rec.Speed == 0 && !c.loadedSave && rec.Hold != nil && rec.Hold.Provider != "" && (rec.Hold.Problem == "credit" || rec.Hold.Problem == "key") {
			c.hold = rec.Hold
		} else {
			c.hold = nil
		}
		c.anchorTime = c.nowWallMS()
	}
	if c.startPaused {
		c.speed = 0
	}
	holdChanged := (rec.Hold == nil) != (c.hold == nil) || (rec.Hold != nil && c.hold != nil && *rec.Hold != *c.hold)
	if !loaded || rec.Speed != c.speed || holdChanged {
		if err := c.persistLocked(); err != nil {
			return err
		}
	}
	c.initialized = true
	return nil
}

func (c *Clock) timeLocked() int64 {
	if c.speed == 0 {
		return c.simTime
	}
	return c.simTime + int64(math.Round(float64(c.nowWallMS()-c.anchorTime)*c.speed))
}

func (c *Clock) snapshotLocked() Snapshot {
	t := c.timeLocked()
	var h *Hold
	if c.hold != nil {
		cp := *c.hold
		h = &cp
	}
	return Snapshot{
		SimTime:   t,
		Speed:     c.speed,
		Formatted: formatUTC(t),
		Hold:      h,
	}
}

func (c *Clock) Time() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.timeLocked()
}

func (c *Clock) Now() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.snapshotLocked()
}

func (c *Clock) HasRun() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	snap := c.snapshotLocked()
	return snap.Speed > 0 || c.ran || (c.hasStart && snap.SimTime > c.start)
}

func (c *Clock) OnChange(fn Listener) func() {
	c.mu.Lock()
	id := c.nextSub
	c.nextSub++
	c.listeners[id] = fn
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		delete(c.listeners, id)
		c.mu.Unlock()
	}
}

func (c *Clock) persistLocked() error {
	if c.store == nil {
		return nil
	}
	return c.store.Save(PersistedRecord{
		SimTime: c.timeLocked(),
		Speed:   c.speed,
		Hold:    c.hold,
		Ran:     c.ran || c.speed > 0,
	})
}

func (c *Clock) notify(prev, cur Snapshot) {
	c.mu.Lock()
	list := make([]Listener, 0, len(c.listeners))
	for _, fn := range c.listeners {
		list = append(list, fn)
	}
	c.mu.Unlock()
	for _, fn := range list {
		func() {
			defer func() { _ = recover() }()
			fn(cur, prev)
		}()
	}
}

func (c *Clock) SetSpeed(speed float64) (Snapshot, error) {
	if math.IsNaN(speed) || math.IsInf(speed, 0) || speed < 0 {
		return Snapshot{}, fmt.Errorf("Simulation speed must be a non-negative finite number: %v", speed)
	}
	c.mu.Lock()
	prev := c.snapshotLocked()
	oldSim, oldAnchor, oldSpeed, oldHold, oldRan := c.simTime, c.anchorTime, c.speed, c.hold, c.ran
	c.simTime = c.timeLocked()
	c.anchorTime = c.nowWallMS()
	c.speed = speed
	if speed > 0 {
		c.hold = nil
		c.ran = true
	}
	if err := c.persistLocked(); err != nil {
		c.simTime, c.anchorTime, c.speed, c.hold, c.ran = oldSim, oldAnchor, oldSpeed, oldHold, oldRan
		c.mu.Unlock()
		return Snapshot{}, err
	}
	cur := c.snapshotLocked()
	c.mu.Unlock()
	c.notify(prev, cur)
	return cur, nil
}

func (c *Clock) SetHold(h Hold) (*Snapshot, error) {
	c.mu.Lock()
	if c.hold != nil {
		c.mu.Unlock()
		return nil, nil
	}
	prev := c.snapshotLocked()
	oldSim, oldAnchor, oldSpeed := c.simTime, c.anchorTime, c.speed
	c.simTime = c.timeLocked()
	c.anchorTime = c.nowWallMS()
	c.speed = 0
	cp := h
	c.hold = &cp
	if err := c.persistLocked(); err != nil {
		c.simTime, c.anchorTime, c.speed = oldSim, oldAnchor, oldSpeed
		c.hold = nil
		c.mu.Unlock()
		return nil, err
	}
	cur := c.snapshotLocked()
	c.mu.Unlock()
	c.notify(prev, cur)
	return &cur, nil
}

// ClearHold releases an active provider/problem hold without auto-resuming speed.
func (c *Clock) ClearHold() {
	c.mu.Lock()
	if c.hold == nil {
		c.mu.Unlock()
		return
	}
	prev := c.snapshotLocked()
	oldHold := c.hold
	c.hold = nil
	if err := c.persistLocked(); err != nil {
		c.hold = oldHold
		c.mu.Unlock()
		return
	}
	cur := c.snapshotLocked()
	c.mu.Unlock()
	c.notify(prev, cur)
}

// Persist flushes the current simulation anchor to persistent storage (`clock/register.ts` before_prompt_build).
func (c *Clock) Persist() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.simTime = c.timeLocked()
	c.anchorTime = c.nowWallMS()
	return c.persistLocked()
}

// Close flushes the final wall-clock anchor on graceful shutdown (`clock/register.ts` gateway_stop).
func (c *Clock) Close() error {
	return c.Persist()
}

func (c *Clock) Advance(minutes float64) (Snapshot, error) {
	if math.IsNaN(minutes) || math.IsInf(minutes, 0) || minutes <= 0 {
		return Snapshot{}, fmt.Errorf("Advance duration must be positive: %v", minutes)
	}
	c.mu.Lock()
	prev := c.snapshotLocked()
	oldSim, oldAnchor, oldRan := c.simTime, c.anchorTime, c.ran
	c.simTime = c.timeLocked() + int64(math.Round(minutes*60_000))
	c.anchorTime = c.nowWallMS()
	c.ran = true
	if err := c.persistLocked(); err != nil {
		c.simTime, c.anchorTime, c.ran = oldSim, oldAnchor, oldRan
		c.mu.Unlock()
		return Snapshot{}, err
	}
	cur := c.snapshotLocked()
	c.mu.Unlock()
	c.notify(prev, cur)
	return cur, nil
}

func (c *Clock) ToState() State {
	s := c.Now()
	return State{
		SimTime:   s.SimTime,
		Speed:     s.Speed,
		UpdatedAt: c.nowWallMS(),
		Hold:      s.Hold,
	}
}

// SleepSim waits until simMS of simulation time elapses, respecting speed changes,
// pause holds, ctx cancellation, release, and hurry channels (`clock/clock.ts`).
func SleepSim(ctx context.Context, c *Clock, simMS int64, release, hurry <-chan struct{}, poll time.Duration) (bool, error) {
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	target := c.Now().SimTime + simMS
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if hurry != nil {
			select {
			case <-hurry:
				return false, nil
			default:
			}
		}
		snap := c.Now()
		remaining := target - snap.SimTime
		if remaining <= 0 {
			return true, nil
		}
		wait := poll
		if snap.Speed > 0 {
			wallMS := time.Duration(math.Ceil(float64(remaining)/snap.Speed)) * time.Millisecond
			if wallMS < wait {
				wait = wallMS
			}
		}
		var releaseCh <-chan struct{}
		if snap.Speed <= 0 {
			releaseCh = release
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, ctx.Err()
		case <-hurry:
			timer.Stop()
			return false, nil
		case <-releaseCh:
			timer.Stop()
			return false, nil
		case <-timer.C:
		}
	}
}

// UntilRunning blocks while the simulation clock is paused (`speed <= 0`), returning when
// the clock resumes or ctx is cancelled. Mirrors `untilRunning` in `clock/clock.ts:322-331`.
func UntilRunning(ctx context.Context, c *Clock, poll time.Duration) error {
	if c == nil {
		return nil
	}
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	for c.Now().Speed <= 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return nil
}

// DefaultCapabilities mirrors `DEFAULT_CAPABILITIES` in `clock/http.ts`.
var DefaultCapabilities = map[string]string{
	"clock": "live", "chats": "live", "observe": "live", "characters": "live",
	"status": "live", "timeline": "live", "desires": "live", "stats": "live",
	"stage": "live", "models": "live", "context": "live", "general": "live",
	"wiki": "live", "brain": "live", "usage": "live", "scene": "live",
	"simulation": "live",
}

// RegisterHTTP mounts `POST /kazusa/clock` matching `clock/http.ts`.
func (c *Clock) RegisterHTTP(mux *http.ServeMux, onPlay func()) {
	mux.HandleFunc("POST /kazusa/clock", func(w http.ResponseWriter, r *http.Request) {
		if err := c.Init(); err != nil {
			writeClockJSON(w, 500, map[string]any{"error": err.Error()})
			return
		}
		var body struct {
			Action  string   `json:"action"`
			Speed   *float64 `json:"speed"`
			Minutes *float64 `json:"minutes"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			writeClockJSON(w, 400, map[string]any{"error": err.Error()})
			return
		}
		var err error
		status := 500
		switch body.Action {
		case "set_speed":
			if body.Speed == nil {
				writeClockJSON(w, 400, map[string]any{"error": "speed is required"})
				return
			}
			if math.IsNaN(*body.Speed) || math.IsInf(*body.Speed, 0) || *body.Speed < 0 {
				status = 400
			}
			_, err = c.SetSpeed(*body.Speed)
			if err == nil && *body.Speed > 0 && onPlay != nil {
				onPlay()
			}
		case "advance":
			if body.Minutes == nil {
				writeClockJSON(w, 400, map[string]any{"error": "minutes is required"})
				return
			}
			if math.IsNaN(*body.Minutes) || math.IsInf(*body.Minutes, 0) || *body.Minutes <= 0 {
				status = 400
			}
			_, err = c.Advance(*body.Minutes)
		default:
			writeClockJSON(w, 400, map[string]any{"error": "unknown clock action"})
			return
		}
		if err != nil {
			writeClockJSON(w, status, map[string]any{"error": err.Error()})
			return
		}
		writeClockJSON(w, 200, map[string]any{"clock": c.ToState()})
	})
}

func writeClockJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
