package models

import (
	"context"
	"sync"
	"time"
)

// AskAgainMS is how long a model still missing after a refresh is not re-queried
// (`ASK_AGAIN_MS` in kazusa-ref `models/own-catalog.ts:11`).
const AskAgainMS = 60_000

// CatalogEntry is a minimal provider/id pair for own-catalog membership checks.
type CatalogEntry struct {
	Provider string
	ID       string
}

// OwnCatalogLoader abstracts reading or refreshing an agent's prepared model catalog.
type OwnCatalogLoader func(ctx context.Context, agentID string, refresh bool, providers []string) ([]CatalogEntry, error)

// OwnCatalogTracker mirrors `ensureInOwnCatalog` in kazusa-ref `models/own-catalog.ts`.
type OwnCatalogTracker struct {
	mu    sync.Mutex
	asked map[string]int64
	nowMS func() int64
}

func NewOwnCatalogTracker() *OwnCatalogTracker {
	return &OwnCatalogTracker{
		asked: make(map[string]int64),
		nowMS: func() int64 { return time.Now().UnixMilli() },
	}
}

func catalogHasModel(entries []CatalogEntry, provider, model string) bool {
	for _, e := range entries {
		if e.Provider == provider && e.ID == model {
			return true
		}
	}
	return false
}

// EnsureInOwnCatalog verifies `agentID`'s catalog includes `modelRef`, triggering a
// provider-scoped refresh at most once per AskAgainMS when missing.
func (t *OwnCatalogTracker) EnsureInOwnCatalog(ctx context.Context, agentID, modelRef string, load OwnCatalogLoader) error {
	if load == nil || agentID == "" {
		return nil
	}
	prov, mdl, ok := SplitModelRef(modelRef)
	if !ok {
		return nil
	}
	cur, err := load(ctx, agentID, false, nil)
	if err != nil {
		return err
	}
	if catalogHasModel(cur, prov, mdl) {
		return nil
	}
	key := agentID + " " + modelRef
	now := t.nowMS()
	t.mu.Lock()
	if last, seen := t.asked[key]; seen && now-last < AskAgainMS {
		t.mu.Unlock()
		return nil
	}
	t.asked[key] = now
	t.mu.Unlock()
	_, err = load(ctx, agentID, true, []string{prov})
	return err
}
