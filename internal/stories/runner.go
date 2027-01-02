package stories

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/decisions"
)

const (
	PassInterval      = 5 * time.Second
	MaxLooking        = 4
	CallTimeout       = 180 * time.Second
	DecisionTimeout   = 30 * time.Second
	RetryBackoff      = 60 * time.Second
	MaxRetryBackoff   = 6 * time.Hour
)

// NoAnswerReasons are decision failure reasons where retrying won't help (`NO_ANSWER`).
var NoAnswerReasons = map[string]bool{
	"credentials-unavailable": true,
	"disabled":                true,
	"not-configured":          true,
	"unsupported-input":       true,
	"invalid-response":        true,
}

// AskDecision wraps a decision evaluator with timeout and `NO_ANSWER` handling (`askDecision`).
func AskDecision(
	eval func(ctx context.Context, agentID string, batch decisions.Batch, rubricVersion string) decisions.Outcome,
) func(ctx context.Context, agentID string, batch decisions.Batch, rubricVersion string) (map[string]decisions.Answer, error) {
	return func(ctx context.Context, agentID string, batch decisions.Batch, rubricVersion string) (map[string]decisions.Answer, error) {
		if eval == nil {
			return nil, nil
		}
		tctx, cancel := context.WithTimeout(ctx, DecisionTimeout)
		defer cancel()
		outcome := eval(tctx, agentID, batch, rubricVersion)
		if outcome.OK {
			return outcome.Answers, nil
		}
		if NoAnswerReasons[outcome.Reason] {
			return nil, nil
		}
		return nil, fmt.Errorf("The decision model gave no answer: %s", outcome.Reason)
	}
}

type failState struct {
	times int
	until time.Time
}

// Runner drives periodic `Listen` + `LookBack` passes (`createPasses` + `registerStories`).
type Runner struct {
	deps   LookDeps
	warn   func(string)
	ctx    context.Context
	cancel context.CancelFunc

	mu     sync.Mutex
	failed map[string]failState
	wg     sync.WaitGroup
}

// NewRunner constructs a background stories runner (inactive if `!deps.Config.Characters.Active()`).
func NewRunner(deps LookDeps, warn func(string)) *Runner {
	ctx, cancel := context.WithCancel(context.Background())
	if deps.Heard == nil {
		deps.Heard = NothingHeard()
	}
	if deps.Looks == nil {
		deps.Looks = NoLooks()
	}
	return &Runner{
		deps:   deps,
		warn:   warn,
		ctx:    ctx,
		cancel: cancel,
		failed: make(map[string]failState),
	}
}

// RunPass runs one Listen pass and launches due LookBack goroutines up to MaxLooking (`createPasses`).
func (r *Runner) RunPass() error {
	if r.ctx.Err() != nil {
		return nil
	}
	if err := Listen(r.deps.ListenDeps); err != nil {
		return err
	}
	if r.deps.ModelsReady != nil && !r.deps.ModelsReady() {
		return nil
	}
	r.deps.Looks.mu.Lock()
	runningCount := len(r.deps.Looks.Running)
	r.deps.Looks.mu.Unlock()
	if runningCount >= MaxLooking {
		return nil
	}
	nowReal := time.Now()
	for _, agentID := range Due(r.deps) {
		r.deps.Looks.mu.Lock()
		if len(r.deps.Looks.Running) >= MaxLooking {
			r.deps.Looks.mu.Unlock()
			return nil
		}
		if r.deps.Looks.Running[agentID] {
			r.deps.Looks.mu.Unlock()
			continue
		}
		r.mu.Lock()
		fs := r.failed[agentID]
		r.mu.Unlock()
		if nowReal.Before(fs.until) {
			r.deps.Looks.mu.Unlock()
			continue
		}
		r.deps.Looks.Running[agentID] = true
		r.deps.Looks.mu.Unlock()

		r.wg.Add(1)
		go r.begin(agentID)
	}
	return nil
}

func (r *Runner) begin(agentID string) {
	defer r.wg.Done()
	defer func() {
		r.deps.Looks.mu.Lock()
		delete(r.deps.Looks.Running, agentID)
		r.deps.Looks.mu.Unlock()
	}()
	err := LookBack(r.ctx, r.deps, agentID)
	if err == nil {
		r.mu.Lock()
		delete(r.failed, agentID)
		r.mu.Unlock()
		return
	}
	if r.ctx.Err() != nil {
		return
	}
	r.mu.Lock()
	times := r.failed[agentID].times + 1
	wait := MaxRetryBackoff
	if times-1 < 20 {
		if w := time.Duration(float64(RetryBackoff) * math.Pow(2, float64(times-1))); w > 0 && w < MaxRetryBackoff {
			wait = w
		}
	}
	r.failed[agentID] = failState{times: times, until: time.Now().Add(wait)}
	r.mu.Unlock()
	if r.warn != nil {
		r.warn(fmt.Sprintf("Stories: %s's look back failed, trying again in %d min: %v", agentID, int(math.Round(wait.Minutes())), err))
	}
}

// Start begins the 5-second background ticker if stories are enabled for any character.
func (r *Runner) Start() {
	if !r.deps.Config.Characters.Active() {
		return
	}
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		ticker := time.NewTicker(PassInterval)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				if err := r.RunPass(); err != nil && r.warn != nil {
					r.warn(fmt.Sprintf("Stories: a pass failed: %v", err))
				}
			}
		}
	}()
}

// Stop cancels background work and waits for active passes to exit.
func (r *Runner) Stop() {
	r.cancel()
	r.wg.Wait()
}
