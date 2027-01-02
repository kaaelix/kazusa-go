package core

import (
	"strings"
	"sync"
)

// LedgerRow mirrors one persisted per-character narrative ledger entry (`ledger.ts` + `ledger-reads.ts`).
type LedgerRow struct {
	SessionKey string         `json:"sessionKey"`
	Stream     string         `json:"stream"`
	Text       string         `json:"text"`
	Timestamp  int64          `json:"timestamp"`
	Kind       string         `json:"kind,omitempty"`
	Payload    map[string]any `json:"payload,omitempty"`
}

// LedgerJournalRow mirrors `LedgerJournalRow` in `realtime.ts`.
type LedgerJournalRow struct {
	SimTime int64          `json:"simTime"`
	Kind    string         `json:"kind"`
	Payload map[string]any `json:"payload"`
}

// LedgerBackend abstracts persistence (implemented by store.Store).
type LedgerBackend interface {
	GetAgentJSON(agentID, namespace string, dst any) bool
	SetAgentJSON(agentID, namespace string, val any) error
}

// LedgerReadStats mirrors `ledgerReadStats` in `ledger-reads.ts`.
type LedgerReadStats struct {
	Ledgers int   `json:"ledgers"`
	Hits    int64 `json:"hits"`
	Misses  int64 `json:"misses"`
}

type cachedLedger struct {
	version int64
	rows    []LedgerRow
}

const maxLedgerRowsPerAgent = 200

// LedgerStore is a pure-Go port of `ledger.ts`, `ledger-reads.ts`, and `realtime.ts` ledgerJournal.
type LedgerStore struct {
	mu       sync.Mutex
	backend  LedgerBackend
	versions map[string]int64
	cache    map[string]cachedLedger
	journal  map[string][]LedgerJournalRow
	hits     int64
	misses   int64
}

func NewLedgerStore(backend LedgerBackend) *LedgerStore {
	return &LedgerStore{
		backend:  backend,
		versions: make(map[string]int64),
		cache:    make(map[string]cachedLedger),
		journal:  make(map[string][]LedgerJournalRow),
	}
}

func ledgerCacheKey(agentID, stream string) string {
	return agentID + "\x00" + stream
}

func ledgerNamespace(stream string) string {
	if stream == "" {
		stream = "tasks"
	}
	return "ledger_" + stream
}

func (l *LedgerStore) loadLocked(agentID, stream string) []LedgerRow {
	k := ledgerCacheKey(agentID, stream)
	ver := l.versions[k]
	if entry, ok := l.cache[k]; ok && entry.version == ver {
		l.hits++
		return entry.rows
	}
	l.misses++
	var rows []LedgerRow
	if l.backend != nil {
		_ = l.backend.GetAgentJSON(agentID, ledgerNamespace(stream), &rows)
	}
	l.cache[k] = cachedLedger{version: ver, rows: rows}
	return rows
}

// Append writes a narrative row to `agent:<agentID>:<stream>`, invalidates read cache,
// and records structured journal metadata when `kind` is set (`ledger.ts`).
func (l *LedgerStore) Append(agentID, stream, text string, timestampMS int64, kind string, payload map[string]any) error {
	if stream == "" {
		stream = "tasks"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	rows := append([]LedgerRow(nil), l.loadLocked(agentID, stream)...)
	row := LedgerRow{
		SessionKey: "agent:" + agentID + ":" + stream,
		Stream:     stream,
		Text:       text,
		Timestamp:  timestampMS,
		Kind:       kind,
		Payload:    payload,
	}
	rows = append(rows, row)
	if len(rows) > maxLedgerRowsPerAgent {
		rows = rows[len(rows)-maxLedgerRowsPerAgent:]
	}
	var err error
	if l.backend != nil {
		err = l.backend.SetAgentJSON(agentID, ledgerNamespace(stream), rows)
	}
	k := ledgerCacheKey(agentID, stream)
	l.versions[k]++
	if err == nil {
		l.cache[k] = cachedLedger{version: l.versions[k], rows: rows}
	} else {
		// Never cache uncommitted rows when persistence fails (`ledger-reads.ts`).
		delete(l.cache, k)
	}
	if err == nil && kind != "" && payload != nil {
		j := append(l.journal[agentID], LedgerJournalRow{
			SimTime: timestampMS,
			Kind:    kind,
			Payload: payload,
		})
		if len(j) > maxLedgerRowsPerAgent {
			j = append([]LedgerJournalRow(nil), j[len(j)-maxLedgerRowsPerAgent:]...)
		}
		l.journal[agentID] = j
	}
	return err
}

// ReadRows returns chronological rows at or after `cutoffMS`, capped at `maxRows` newest rows (`ledger-reads.ts`).
func (l *LedgerStore) ReadRows(agentID, stream string, cutoffMS int64, maxRows int) []LedgerRow {
	if stream == "" {
		stream = "tasks"
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	all := l.loadLocked(agentID, stream)
	var out []LedgerRow
	for _, r := range all {
		if r.Timestamp >= cutoffMS {
			out = append(out, r)
		}
	}
	if maxRows > 0 && len(out) > maxRows {
		out = out[len(out)-maxRows:]
	}
	return out
}

// Journal returns structured journal rows recorded for `agentID` (`realtime.ts` ledgerJournal).
func (l *LedgerStore) Journal(agentID string) []LedgerJournalRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rows, ok := l.journal[agentID]; ok && len(rows) > 0 {
		return append([]LedgerJournalRow(nil), rows...)
	}
	all := l.loadLocked(agentID, "tasks")
	var out []LedgerJournalRow
	for _, r := range all {
		if r.Kind != "" && r.Payload != nil {
			out = append(out, LedgerJournalRow{SimTime: r.Timestamp, Kind: r.Kind, Payload: r.Payload})
		}
	}
	l.journal[agentID] = out
	return append([]LedgerJournalRow(nil), out...)
}

// ForgetAgent clears persisted & cached ledger rows for all streams of a deleted character (`ledger.ts` forgetSessions).
func (l *LedgerStore) ForgetAgent(agentID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	prefix := agentID + "\x00"
	streams := map[string]bool{"tasks": true}
	for k := range l.cache {
		if strings.HasPrefix(k, prefix) {
			streams[strings.TrimPrefix(k, prefix)] = true
			l.versions[k]++
			delete(l.cache, k)
		}
	}
	for k := range l.versions {
		if strings.HasPrefix(k, prefix) {
			streams[strings.TrimPrefix(k, prefix)] = true
			delete(l.versions, k)
		}
	}
	delete(l.journal, agentID)
	if l.backend != nil {
		for s := range streams {
			_ = l.backend.SetAgentJSON(agentID, ledgerNamespace(s), []LedgerRow{})
		}
	}
}

// Reset clears cached ledger reads (`resetLedgerReads` in `ledger-reads.ts`).
func (l *LedgerStore) Reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cache = make(map[string]cachedLedger)
	l.journal = make(map[string][]LedgerJournalRow)
}

func (l *LedgerStore) Stats() LedgerReadStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	return LedgerReadStats{Ledgers: len(l.cache), Hits: l.hits, Misses: l.misses}
}
