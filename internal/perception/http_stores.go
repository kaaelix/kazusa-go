package perception

import (
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

const (
	DefaultTraceTurns = 20
	MaxTraceTurns     = 100
)

// PerceptionStores mirrors `openPerceptionStores` in kazusa-ref `perception/stores.ts`.
// Decisions database is opened lazily on first use so a failure there never blocks inbox routing.
type PerceptionStores struct {
	mu          sync.Mutex
	inboxStore  *store.Store
	decisionsDB *DecisionDatabase
	decisionsP  string
}

// OpenPerceptionStores constructs Perception's two stores with lazy SQLite decisions opening.
func OpenPerceptionStores(st *store.Store, stateDir string) *PerceptionStores {
	return OpenPerceptionStoresAt(st, filepath.Join(stateDir, "kazusa", "decisions.sqlite"))
}

// OpenPerceptionStoresAt constructs PerceptionStores pointing at an explicit decisions SQLite path.
func OpenPerceptionStoresAt(st *store.Store, decisionsPath string) *PerceptionStores {
	return &PerceptionStores{
		inboxStore: st,
		decisionsP: decisionsPath,
	}
}

// DB lazily opens and returns the underlying DecisionDatabase.
func (ps *PerceptionStores) DB() (*DecisionDatabase, error) {
	return ps.database()
}

func (ps *PerceptionStores) database() (*DecisionDatabase, error) {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.decisionsDB != nil {
		return ps.decisionsDB, nil
	}
	db, err := OpenDecisionDatabase(ps.decisionsP)
	if err != nil {
		return nil, err
	}
	ps.decisionsDB = db
	return db, nil
}

// LoadInbox reads a copy of a character's durable perception state.
func (ps *PerceptionStores) LoadInbox(agentID string) PerceptionState {
	return LoadPerceptionState(ps.inboxStore, agentID)
}

// SaveInbox writes a character's durable perception state.
func (ps *PerceptionStores) SaveInbox(agentID string, state PerceptionState) error {
	return SavePerceptionState(ps.inboxStore, agentID, state)
}

// RecordDecision records a decision, lazily opening `decisions.sqlite`.
func (ps *PerceptionStores) RecordDecision(agentID string, rec DecisionRecord) error {
	db, err := ps.database()
	if err != nil {
		return err
	}
	return db.Record(agentID, rec)
}

// DecisionWindow queries recorded decisions, lazily opening `decisions.sqlite`.
func (ps *PerceptionStores) DecisionWindow(w DecisionWindow) ([]RecordedDecision, error) {
	db, err := ps.database()
	if err != nil {
		return nil, err
	}
	return db.Window(w)
}

// Close closes the lazy decisions database if it was opened.
func (ps *PerceptionStores) Close() error {
	ps.mu.Lock()
	defer ps.mu.Unlock()
	if ps.decisionsDB == nil {
		return nil
	}
	err := ps.decisionsDB.Close()
	ps.decisionsDB = nil
	return err
}

// AbortResult mirrors the result of aborting an active brain run.
type AbortResult struct {
	Aborted bool `json:"aborted"`
	Drained bool `json:"drained"`
}

// BrainHTTPDeps configures `/kazusa/brain/abort`.
type BrainHTTPDeps struct {
	AgentIDs      func() []string
	Continuations *Continuations
	AbortRun      func(agentID, sessionKey string, settleMS int, reason string) AbortResult
}

// RegisterBrainHTTP mounts `POST /kazusa/brain/abort` matching `perception/http.ts`.
func RegisterBrainHTTP(mux *http.ServeMux, deps BrainHTTPDeps) {
	mux.HandleFunc("POST /kazusa/brain/abort", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			AgentID string `json:"agentId"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 0); err != nil || body.AgentID == "" {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": "Missing agentId."})
			return
		}
		if !containsID(deps.AgentIDs(), body.AgentID) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("Unknown character: %s.", body.AgentID),
			})
			return
		}
		// Stopping a run stops a long job too.
		if deps.Continuations != nil {
			deps.Continuations.Take(body.AgentID)
		}
		res := AbortResult{Aborted: false, Drained: true}
		if deps.AbortRun != nil {
			res = deps.AbortRun(body.AgentID, fmt.Sprintf("agent:%s:brain", body.AgentID), 2000, "operator")
		}
		httphelper.SendJSON(w, http.StatusOK, res)
	})
}

// BrainTraceHTTPDeps configures `/kazusa/brain/trace`.
type BrainTraceHTTPDeps struct {
	AgentIDs           func() []string
	IsSystemAgent      func(agentID string) bool
	IsViewerOwner      func(r *http.Request) bool
	ReadTranscriptRows func(agentID, sessionKey string) []TranscriptRow
	ClosingsOf         func(agentID string) []Closing
	RunNowOf           func(agentID string) (*BrainRunView, string)
	FailureOf          func(agentID string) *RunFailure
}

// RegisterBrainTraceHTTP mounts `GET /kazusa/brain/trace` matching `perception/http.ts`.
func RegisterBrainTraceHTTP(mux *http.ServeMux, deps BrainTraceHTTPDeps) {
	mux.HandleFunc("GET /kazusa/brain/trace", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		agentID := q.Get("id")
		if !containsID(deps.AgentIDs(), agentID) {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("Unknown character: %s.", agentID),
			})
			return
		}
		if deps.IsSystemAgent != nil && deps.IsSystemAgent(agentID) {
			owner := deps.IsViewerOwner != nil && deps.IsViewerOwner(r)
			if !owner {
				httphelper.SendJSON(w, http.StatusForbidden, map[string]string{
					"error": "Only the owner can read the system agent's thoughts and memory.",
				})
				return
			}
		}
		limit := DefaultTraceTurns
		if raw := q.Get("limit"); raw != "" {
			if n, err := strconv.Atoi(raw); err == nil && n != 0 {
				limit = n
			}
		}
		if limit < 1 {
			limit = 1
		}
		if limit > MaxTraceTurns {
			limit = MaxTraceTurns
		}
		sessionKey := fmt.Sprintf("agent:%s:brain", agentID)
		var rows []TranscriptRow
		if deps.ReadTranscriptRows != nil {
			rows = deps.ReadTranscriptRows(agentID, sessionKey)
		}
		var closings []Closing
		if deps.ClosingsOf != nil {
			closings = deps.ClosingsOf(agentID)
		}
		var runView *BrainRunView
		var runID string
		if deps.RunNowOf != nil {
			runView, runID = deps.RunNowOf(agentID)
		}
		var failure *RunFailure
		if deps.FailureOf != nil {
			failure = deps.FailureOf(agentID)
		}
		turns := WithFailure(WithRun(WithClosings(BrainTurns(rows), closings), runView, runID), failure)
		total := len(turns)
		start := total - limit
		if start < 0 {
			start = 0
		}
		tail := make([]BrainTurn, 0, total-start)
		for i := total - 1; i >= start; i-- {
			tail = append(tail, turns[i])
		}
		httphelper.SendJSON(w, http.StatusOK, map[string]any{
			"turns": tail,
			"total": total,
		})
	})
}

func containsID(slice []string, target string) bool {
	for _, s := range slice {
		if s == target {
			return true
		}
	}
	return false
}
