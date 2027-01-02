package messaging

import (
	"context"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

// Engine runs autonomous multi-agent perception, movement, desires, and LLM turns.
type Engine struct {
	cfg           config.Config
	store         *store.Store
	world         *sim.World
	llm           *providers.Client
	worldMap      *location.WorldMap
	stage         *stage.Manager
	traces        *perception.TraceRing
	floors        *Floors
	desiresCfg    desires.Config
	famCfg        memory.FamiliarityConfig
	memIndex      *memory.IndexDB
	perception    *perception.PerceptionEngine
	statsCatalog  *stats.CatalogFile
	wikiDir       string
	workspacesDir string
	turnRunner    func(ctx context.Context, c store.Character, nearby []store.Character, simMS int64)

	mu       sync.Mutex
	inFlight map[string]bool
	lastTurn map[string]time.Time
	wakeCh   chan struct{}
}

// Wake interrupts the idle simulation wait so newly queued deadlines, trips,
// clock changes, or messages are evaluated immediately.
func (e *Engine) Wake() {
	if e == nil {
		return
	}
	e.mu.Lock()
	ch := e.wakeCh
	e.mu.Unlock()
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// AttachRuntime wires FTS5 memory recall, PerceptionEngine, and stats catalog into autonomous turns.
func (e *Engine) AttachRuntime(memIdx *memory.IndexDB, perc *perception.PerceptionEngine, statsCat *stats.CatalogFile, workspacesDir string) {
	e.mu.Lock()
	e.memIndex = memIdx
	e.perception = perc
	e.statsCatalog = statsCat
	e.workspacesDir = workspacesDir
	e.mu.Unlock()
}

// SetTurnRunner lets httpapi route autonomous RunLoop turns through the unified
// 15-hook, 21-tool internal/runtime turn pipeline.
func (e *Engine) SetTurnRunner(fn func(ctx context.Context, c store.Character, nearby []store.Character, simMS int64)) {
	e.mu.Lock()
	e.turnRunner = fn
	e.mu.Unlock()
}

func NewEngine(
	cfg config.Config,
	st *store.Store,
	w *sim.World,
	llm *providers.Client,
	wm *location.WorldMap,
	stg *stage.Manager,
	tr *perception.TraceRing,
	wikiDir string,
) *Engine {
	return &Engine{
		cfg:        cfg,
		store:      st,
		world:      w,
		llm:        llm,
		worldMap:   wm,
		stage:      stg,
		traces:     tr,
		floors:     NewFloors(),
		desiresCfg: desires.DefaultConfig(),
		famCfg:     memory.DefaultFamiliarityConfig(),
		wikiDir:    wikiDir,
		inFlight:   make(map[string]bool),
		lastTurn:   make(map[string]time.Time),
		wakeCh:     make(chan struct{}, 1),
	}
}

// nextWait computes how long RunLoop should sleep until the next active trip arrival,
// task deadline, or fallback readiness poll (perception.DefaultConfig().ReadinessPollMS).
func (e *Engine) nextWait(simMS int64, speed float64) time.Duration {
	fallback := time.Duration(perception.DefaultConfig().ReadinessPollMS) * time.Millisecond
	if fallback <= 0 {
		fallback = 30 * time.Second
	}
	if speed <= 0 {
		return fallback
	}
	best := fallback
	chars, err := e.store.ListCharacters()
	if err != nil {
		return best
	}
	for _, c := range chars {
		var locRec location.LocationRecord
		if e.store.GetAgentJSON(c.ID, "location", &locRec) && locRec.Trip != nil && locRec.Trip.ArriveAt > simMS {
			wall := time.Duration(float64(locRec.Trip.ArriveAt-simMS)/speed) * time.Millisecond
			if wall < 250*time.Millisecond {
				wall = 250 * time.Millisecond
			}
			if wall < best {
				best = wall
			}
		}
	}
	return best
}

// RunLoop waits on an event wakeup channel and dynamic trip/readiness deadlines
// instead of blind fixed polling.
func (e *Engine) RunLoop(ctx context.Context) {
	for {
		running, speed, simSec := e.world.State()
		if running && speed > 0 {
			e.stepAll(ctx, int64(simSec*1000))
		}
		wait := e.nextWait(int64(simSec*1000), speed)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-e.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (e *Engine) stepAll(ctx context.Context, simMS int64) {
	chars, err := e.store.ListCharacters()
	if err != nil || len(chars) == 0 {
		return
	}

	// Only count onstage, AI-controlled characters as physically present in a scene.
	byPlace := make(map[string][]store.Character)
	for _, c := range chars {
		if c.Location == "" {
			continue
		}
		if e.stage != nil && !e.stage.IsAIControlled(c.ID) {
			continue
		}
		byPlace[c.Location] = append(byPlace[c.Location], c)
	}

	for _, c := range chars {
		// Unplaced NPCs and the system agent's console rooms never start autonomous chatter.
		if c.Location == "" || c.Location == "console_room" || c.Location == "shittim_classroom" {
			continue
		}
		// Resolve arrivals on active trips first.
		var locRec location.LocationRecord
		if e.store.GetAgentJSON(c.ID, "location", &locRec) && locRec.Trip != nil && simMS >= locRec.Trip.ArriveAt {
			locRec.PlaceID = locRec.Trip.To
			locRec.Since = locRec.Trip.ArriveAt
			locRec.Trip = nil
			_ = e.store.SetAgentJSON(c.ID, "location", locRec)
			_ = e.store.MoveCharacter(c.ID, locRec.PlaceID)
			e.world.Broadcast("arrive", []string{c.ID}, map[string]any{"placeId": locRec.PlaceID})
			if e.perception != nil {
				e.perception.Deadline(c.ID, "arrive:"+locRec.PlaceID, time.UnixMilli(locRec.Since).UTC().Format(time.RFC3339), "You arrived at "+locRec.PlaceID+".")
			}
		}

		// Skip AI turn if character is offstage or currently controlled by a player.
		if e.stage != nil && !e.stage.IsAIControlled(c.ID) {
			continue
		}

		// Skip LLM step if no provider key is configured.
		if _, _, _, ok := e.resolveProvider(); !ok {
			continue
		}

		// Compute real desire depletion & finished task signals instead of hardcoded false.
		var desRec desires.DesireRecord
		var desPtr *desires.DesireRecord
		if e.store.GetAgentJSON(c.ID, "desires", &desRec) {
			desPtr = &desRec
		}
		desireDepleted := false
		for _, v := range desires.LevelsAt(e.desiresCfg, desPtr, simMS) {
			if v < 30 {
				desireDepleted = true
				break
			}
		}
		hasRecentMsg := false
		if msgs, err := e.store.RecentMessages("direct:"+c.ID, 1); err == nil && len(msgs) > 0 {
			// Match AppendMessage (stores ms in SimTime).
			ts := int64(msgs[0].SimTime)
			if ts < 1_000_000_000 {
				ts = int64(msgs[0].SimTime * 1000)
			}
			hasRecentMsg = msgs[0].ActorID != c.ID && simMS-ts < 300_000
		}

		nearby := byPlace[c.Location]
		if !perception.ShouldWakeForTurn(len(nearby), hasRecentMsg, desireDepleted) {
			continue
		}

		e.mu.Lock()
		busy := e.inFlight[c.ID]
		cool := time.Since(e.lastTurn[c.ID]) < 60*time.Second
		if !busy && !cool {
			e.inFlight[c.ID] = true
			e.lastTurn[c.ID] = time.Now()
		}
		e.mu.Unlock()
		if busy || cool {
			continue
		}

		charCopy := c
		nearbyCopy := append([]store.Character(nil), nearby...)
		go func() {
			defer func() {
				e.mu.Lock()
				delete(e.inFlight, charCopy.ID)
				e.mu.Unlock()
			}()
			e.runTurn(ctx, charCopy, nearbyCopy, simMS)
		}()
	}
}

func (e *Engine) TriggerTurn(ctx context.Context, charID string) (perception.TurnDecision, error) {
	chars, err := e.store.ListCharacters()
	if err != nil {
		return perception.TurnDecision{}, err
	}
	var target *store.Character
	byPlace := make(map[string][]store.Character)
	for i := range chars {
		byPlace[chars[i].Location] = append(byPlace[chars[i].Location], chars[i])
		if chars[i].ID == charID {
			target = &chars[i]
		}
	}
	if target == nil {
		return perception.TurnDecision{}, fmt.Errorf("character %q not found", charID)
	}
	_, _, simSec := e.world.State()
	return e.executeTurn(ctx, *target, byPlace[target.Location], int64(simSec*1000))
}

func (e *Engine) runTurn(ctx context.Context, c store.Character, nearby []store.Character, simMS int64) {
	e.mu.Lock()
	runner := e.turnRunner
	e.mu.Unlock()
	if runner != nil {
		runner(ctx, c, nearby, simMS)
		return
	}
	if _, err := e.executeTurn(ctx, c, nearby, simMS); err != nil {
		log.Printf("[sim] turn %s: %v", c.ID, err)
	}
}

func (e *Engine) executeTurn(ctx context.Context, c store.Character, nearby []store.Character, simMS int64) (perception.TurnDecision, error) {
	baseURL, apiKey, model, ok := e.resolveProvider()
	if !ok {
		return perception.TurnDecision{}, fmt.Errorf("no LLM provider configured")
	}

	var cardPtr *characters.CharacterCard
	if card, found := characters.ReadCharacterCard(e.wikiDir, c.ID); found {
		cardPtr = &card
	}

	var place store.Place
	for _, p := range func() []store.Place { ps, _ := e.store.ListPlaces(); return ps }() {
		if p.ID == c.Location {
			place = p
			break
		}
	}

	var locRec location.LocationRecord
	if !e.store.GetAgentJSON(c.ID, "location", &locRec) {
		locRec = location.LocationRecord{PlaceID: c.Location, Since: simMS}
	}
	pos := location.PositionAt(locRec, simMS)

	var desRec desires.DesireRecord
	var desPtr *desires.DesireRecord
	if e.store.GetAgentJSON(c.ID, "desires", &desRec) {
		desPtr = &desRec
	}
	levels := desires.LevelsAt(e.desiresCfg, desPtr, simMS)

	var activeTask *taskman.ActiveTask
	var t taskman.ActiveTask
	if e.store.GetAgentJSON(c.ID, "task", &t) && !t.IsFinished(simMS) {
		activeTask = &t
	}

	var fam memory.FamiliarityRecord
	_ = e.store.GetAgentJSON(c.ID, "familiarity", &fam)
	topFam := memory.TopFamiliar(fam, simMS, e.famCfg.Decay, 6)

	mems, _ := e.store.SearchMemories(c.ID, "", 5)
	if e.memIndex != nil {
		if hits, err := e.memIndex.SearchFTS("world", c.Location, 3); err == nil {
			for _, h := range hits {
				text := h.Summary
				if text == "" {
					text = h.Body
				}
				mems = append(mems, store.MemoryNote{
					AgentID:   c.ID,
					Topic:     h.Name,
					Content:   contextengine.ClipLine(text, 80),
					SimTimeMS: simMS,
					Score:     h.Score,
				})
			}
		}
	}
	if e.statsCatalog != nil {
		if cat := e.statsCatalog.Read(); len(cat) > 0 {
			var srec stats.FullRecord
			if e.store.GetAgentJSON(c.ID, "stats", &srec) {
				if txt := stats.StatsTextFull(stats.StatsView{Catalog: cat, Record: &srec}); txt != "" {
					mems = append(mems, store.MemoryNote{
						AgentID:   c.ID,
						Topic:     "state",
						Content:   txt,
						SimTimeMS: simMS,
					})
				}
			}
		}
	}
	msgs, _ := e.store.RecentMessages(c.Location, 8)

	promptMsgs := contextengine.BuildMessages(contextengine.TurnInput{
		Character:      c,
		Card:           cardPtr,
		Place:          place,
		Position:       pos,
		Nearby:         nearby,
		Desires:        levels,
		DesiresCfg:     e.desiresCfg,
		ActiveTask:     activeTask,
		Familiar:       topFam,
		Memories:       mems,
		RecentMessages: msgs,
		SimTimeMS:      simMS,
	})

	raw, err := e.llm.ChatCompletion(ctx, baseURL, apiKey, model, promptMsgs, 512)
	if err != nil {
		return perception.TurnDecision{}, err
	}
	outTok := len(raw) / 4
	_ = e.store.RecordUsage(e.cfg.DefaultProv, model, 0, outTok)
	_ = e.store.RecordUsageBucket(store.UsageBucket{
		AgentID:      c.ID,
		Provider:     e.cfg.DefaultProv,
		Model:        model,
		Kind:         "chat",
		Calls:        1,
		OutputTokens: outTok,
		Unpriced:     1,
	})

	dec := perception.ParseDecision(raw)
	if e.traces != nil {
		e.traces.Add(perception.BrainTrace{
			AgentID:   c.ID,
			SimTimeMS: simMS,
			Choice:    string(dec.Action),
			Reason:    c.Location,
		})
	}
	switch dec.Action {
	case perception.ActionSpeak:
		if dec.Say != "" {
			_, _ = e.store.AppendMessage(float64(simMS)/1000.0, c.Location, c.ID, dec.Say)
			_ = e.store.AppendMemory(c.ID, c.Location, dec.Say, simMS)
			for _, other := range nearby {
				if other.ID != c.ID {
					fam = memory.WithUse(fam, other.ID, simMS, e.famCfg)
				}
			}
			_ = e.store.SetAgentJSON(c.ID, "familiarity", fam)
			e.world.Broadcast("message", []string{c.ID}, map[string]any{
				"location": c.Location,
				"content":  dec.Say,
			})
		}
	case perception.ActionMove:
		if dec.MoveTo != "" {
			if targetID, exists := e.worldMap.ResolvePlace(dec.MoveTo); exists {
				if trip, ok := e.worldMap.RouteBetween(c.Location, targetID, simMS); ok {
					locRec.Trip = &trip
					_ = e.store.SetAgentJSON(c.ID, "location", locRec)
					e.world.Broadcast("travel", []string{c.ID}, map[string]any{
						"from": c.Location,
						"to":   targetID,
					})
				}
			}
		}
	case perception.ActionTask:
		if dec.Task != nil {
			nt := taskman.NewTask(fmt.Sprintf("task_%d", simMS), taskman.TaskCategory(dec.Task.Type), dec.Task.Description, simMS, dec.Task.Minutes)
			_ = e.store.SetAgentJSON(c.ID, "task", nt)
			e.world.Broadcast("task", []string{c.ID}, map[string]any{
				"task": nt,
			})
		}
	}

	anchored := desires.AnchorAt(e.desiresCfg, desPtr, simMS)
	_ = e.store.SetAgentJSON(c.ID, "desires", anchored)
	return dec, nil
}

func (e *Engine) resolveProvider() (baseURL, apiKey, model string, ok bool) {
	prov := e.cfg.DefaultProv
	key, url, mod, found := e.store.GetProviderKey(prov)
	if !found && e.cfg.DefaultKey == "" {
		return "", "", "", false
	}
	if key == "" {
		key = e.cfg.DefaultKey
	}
	if spec, hasSpec := providers.BuiltinCatalog[prov]; hasSpec {
		if url == "" {
			url = spec.BaseURL
		}
		if mod == "" {
			mod = spec.DefaultModel
		}
	}
	if url == "" || mod == "" {
		return "", "", "", false
	}
	return url, key, mod, true
}
