package perception

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	_ "modernc.org/sqlite"
)

type RecordedDecision struct {
	AgentID string         `json:"agentId"`
	Record  DecisionRecord `json:"record"`
}

type DecisionWindow struct {
	Before  *int64
	After   *int64
	Limit   int
	Actors  []string
	Without []string
}

type DecisionEvent struct {
	SimTime int64          `json:"simTime"`
	Actors  []string       `json:"actors"`
	ChatID  string         `json:"chatId,omitempty"`
	Kind    string         `json:"kind"`
	Payload map[string]any `json:"payload"`
}

// BuildDecisionEvent mirrors `decisionEvent` in kazusa-ref `perception/decision-database.ts`.
func BuildDecisionEvent(agentID string, rec DecisionRecord) DecisionEvent {
	chatID := rec.TunedOut
	if len(rec.Lines) > 0 && rec.Lines[0].ChatID != "" {
		chatID = rec.Lines[0].ChatID
	}
	lines := rec.Lines
	if lines == nil {
		lines = []PassedLine{}
	} else {
		lines = append([]PassedLine(nil), rec.Lines...)
	}
	payload := map[string]any{
		"lines": lines,
	}
	if rec.Outcome != "" {
		payload["outcome"] = rec.Outcome
	}
	if rec.TunedOut != "" {
		payload["tunedOut"] = rec.TunedOut
	}
	if rec.Activity != nil {
		payload["activity"] = rec.Activity
	}
	return DecisionEvent{
		SimTime: rec.SimTime,
		Actors:  []string{agentID},
		ChatID:  chatID,
		Kind:    "attention.decided",
		Payload: payload,
	}
}

// VoiceMomentRecord mirrors `VoiceRecord` in kazusa-ref `voices/moment.ts:209-226`.
// Fields are serialized flat at the top level (no nested "data" wrapper).
type VoiceMomentRecord struct {
	SimTime       int64     `json:"simTime"`
	WallTime      int64     `json:"wallTime"`
	People        []string  `json:"people"`
	Moving        bool      `json:"moving"`
	Spacing       float64   `json:"spacing"`
	Passed        []string  `json:"passed"`
	MS            int64     `json:"ms"`
	Answers       any       `json:"answers,omitempty"`
	Scores        []float64 `json:"scores,omitempty"`
	RubricVersion string    `json:"rubricVersion,omitempty"`
	Note          string    `json:"note,omitempty"`
}

// DecisionDatabase is a full 1:1 Go port of `openDecisionDatabase` in kazusa-ref `perception/decision-database.ts`.
type DecisionDatabase struct {
	mu     sync.RWMutex
	path   string
	absKey string
	db     *sql.DB
}

var (
	decisionDBMu    sync.Mutex
	decisionDBCache = make(map[string]*DecisionDatabase)
)

const decisionDatabaseSchema = `
CREATE TABLE IF NOT EXISTS decisions (
	n INTEGER PRIMARY KEY,
	agent_id TEXT NOT NULL,
	sim_time INTEGER NOT NULL,
	wall_time INTEGER NOT NULL,
	record TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS decisions_by_time ON decisions (sim_time);
CREATE INDEX IF NOT EXISTS decisions_by_agent ON decisions (agent_id, sim_time);
CREATE TABLE IF NOT EXISTS voice_moments (
	n INTEGER PRIMARY KEY,
	agent_id TEXT NOT NULL,
	sim_time INTEGER NOT NULL,
	wall_time INTEGER NOT NULL,
	record TEXT NOT NULL
) STRICT;
PRAGMA user_version = 1;
`

func OpenDecisionDatabase(dbPath string) (*DecisionDatabase, error) {
	absKey := ""
	if dbPath != ":memory:" {
		abs, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, err
		}
		absKey = filepath.Clean(abs)
		decisionDBMu.Lock()
		if existing, ok := decisionDBCache[absKey]; ok {
			decisionDBMu.Unlock()
			return existing, nil
		}
		decisionDBMu.Unlock()
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, err
		}
	}
	dsn := dbPath
	if dbPath != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", dbPath)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if dbPath == ":memory:" {
		db.SetConnMaxIdleTime(0)
	}
	if _, err := db.Exec(decisionDatabaseSchema); err != nil {
		_ = db.Close()
		return nil, err
	}
	out := &DecisionDatabase{path: dbPath, absKey: absKey, db: db}
	if absKey != "" {
		decisionDBMu.Lock()
		if existing, ok := decisionDBCache[absKey]; ok {
			decisionDBMu.Unlock()
			_ = db.Close()
			return existing, nil
		}
		decisionDBCache[absKey] = out
		decisionDBMu.Unlock()
	}
	return out, nil
}

// ReplaceOnDisk atomically checkpoints & closes decisions.sqlite under an exclusive write lock,
// runs `fn` to swap the file on disk (e.g. save load), and reopens it before releasing the lock.
func (d *DecisionDatabase) ReplaceOnDisk(fn func() error) error {
	if d == nil {
		if fn != nil {
			return fn()
		}
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.db != nil {
		_, _ = d.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		_ = d.db.Close()
	}
	var fnErr error
	if fn != nil {
		fnErr = fn()
	}
	if d.path != "" {
		dsn := d.path
		if d.path != ":memory:" {
			dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", d.path)
		}
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			if fnErr != nil {
				return fnErr
			}
			return err
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		if d.path == ":memory:" {
			db.SetConnMaxIdleTime(0)
		}
		d.db = db
		if _, err := d.db.Exec(decisionDatabaseSchema); err != nil && fnErr == nil {
			return err
		}
	}
	return fnErr
}

func (d *DecisionDatabase) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.absKey != "" {
		decisionDBMu.Lock()
		if decisionDBCache[d.absKey] == d {
			delete(decisionDBCache, d.absKey)
		}
		decisionDBMu.Unlock()
	}
	if d.db == nil {
		return nil
	}
	err := d.db.Close()
	d.db = nil
	return err
}

func (d *DecisionDatabase) Record(agentID string, rec DecisionRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.db == nil {
		return sql.ErrConnDone
	}
	_, err = d.db.Exec(
		`INSERT INTO decisions (agent_id, sim_time, wall_time, record) VALUES (?, ?, ?, ?)`,
		agentID, rec.SimTime, rec.WallTime, string(b),
	)
	return err
}

func (d *DecisionDatabase) RecordVoice(agentID string, m VoiceMomentRecord) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.db == nil {
		return sql.ErrConnDone
	}
	_, err = d.db.Exec(
		`INSERT INTO voice_moments (agent_id, sim_time, wall_time, record) VALUES (?, ?, ?, ?)`,
		agentID, m.SimTime, m.WallTime, string(b),
	)
	return err
}

// Window returns newest-first decisions keeping all ties at the limit edge.
func (d *DecisionDatabase) Window(w DecisionWindow) ([]RecordedDecision, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.db == nil {
		return nil, sql.ErrConnDone
	}
	where := "WHERE 1=1"
	var args []any
	if w.Before != nil {
		where += " AND sim_time < ?"
		args = append(args, *w.Before)
	}
	if w.After != nil {
		where += " AND sim_time > ?"
		args = append(args, *w.After)
	}
	if w.Actors != nil {
		ab, err := json.Marshal(w.Actors)
		if err != nil {
			return nil, err
		}
		where += " AND agent_id IN (SELECT value FROM json_each(?))"
		args = append(args, string(ab))
	}
	if len(w.Without) > 0 {
		wb, err := json.Marshal(w.Without)
		if err != nil {
			return nil, err
		}
		where += ` AND NOT EXISTS (
			SELECT 1 FROM json_each(record, '$.lines') AS line
			WHERE json_extract(line.value, '$.sender') IN (SELECT value FROM json_each(?))
		)`
		args = append(args, string(wb))
	}

	skip := w.Limit - 1
	if skip < 0 {
		skip = 0
	}
	var edgeTime sql.NullInt64
	edgeArgs := append(append([]any(nil), args...), skip)
	if err := d.db.QueryRow(
		fmt.Sprintf(`SELECT sim_time FROM decisions %s ORDER BY sim_time DESC LIMIT 1 OFFSET ?`, where),
		edgeArgs...,
	).Scan(&edgeTime); err != nil && err != sql.ErrNoRows {
		return nil, err
	}

	floorSQL := ""
	queryArgs := append([]any(nil), args...)
	if edgeTime.Valid {
		floorSQL = " AND sim_time >= ?"
		queryArgs = append(queryArgs, edgeTime.Int64)
	}

	rows, err := d.db.Query(
		fmt.Sprintf(`SELECT agent_id, record FROM decisions %s%s ORDER BY sim_time DESC, n DESC`, where, floorSQL),
		queryArgs...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RecordedDecision
	for rows.Next() {
		var agentID, raw string
		if err := rows.Scan(&agentID, &raw); err != nil {
			return nil, err
		}
		var rec DecisionRecord
		if err := json.Unmarshal([]byte(raw), &rec); err != nil {
			return nil, fmt.Errorf("decode decision record for %s: %w", agentID, err)
		}
		out = append(out, RecordedDecision{AgentID: agentID, Record: rec})
	}
	return out, rows.Err()
}
