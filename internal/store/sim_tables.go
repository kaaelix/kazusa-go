package store

import (
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

type MemoryNote struct {
	ID        int64   `json:"id"`
	AgentID   string  `json:"agentId"`
	Topic     string  `json:"topic"`
	Content   string  `json:"content"`
	SimTimeMS int64   `json:"simTimeMs"`
	Score     float64 `json:"score"`
}

type UsageRecord struct {
	Provider         string `json:"provider"`
	Model            string `json:"model"`
	PromptTokens     int    `json:"promptTokens"`
	CompletionTokens int    `json:"completionTokens"`
	Calls            int    `json:"calls"`
}

// UsageBucket stores persistent wall-clock UTC usage per (date, agent, provider, model, kind),
// unifying chat sessions and decision (/v1/systemone) calls matching `usage/http.ts` + `decisions/usage.ts`.
type UsageBucket struct {
	Date         string  `json:"date"` // UTC YYYY-MM-DD
	AgentID      string  `json:"agentId"`
	Provider     string  `json:"provider"`
	Model        string  `json:"model"`
	Kind         string  `json:"kind"` // "chat" | "decision"
	Calls        int     `json:"calls"`
	InputTokens  int     `json:"inputTokens"`
	OutputTokens int     `json:"outputTokens"`
	CacheRead    int     `json:"cacheRead"`
	CacheWrite   int     `json:"cacheWrite"`
	Cost         float64 `json:"cost"`
	Unpriced     int     `json:"unpriced"`
	ToolCalls    int     `json:"toolCalls"`
	Errors       int     `json:"errors"`
}

func (s *Store) MigrateSimTables() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.migrateSimTablesLocked()
}

func (s *Store) migrateSimTablesLocked() error {
	schema := `
CREATE TABLE IF NOT EXISTS agent_state (
	agent_id TEXT NOT NULL,
	kind TEXT NOT NULL,
	value TEXT NOT NULL,
	PRIMARY KEY(agent_id, kind)
);
CREATE TABLE IF NOT EXISTS memories (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	agent_id TEXT NOT NULL,
	topic TEXT NOT NULL,
	content TEXT NOT NULL,
	sim_time_ms INTEGER NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_memories_agent ON memories(agent_id, id DESC);
CREATE TABLE IF NOT EXISTS usage_stats (
	provider TEXT NOT NULL,
	model TEXT NOT NULL,
	prompt_tokens INTEGER NOT NULL DEFAULT 0,
	completion_tokens INTEGER NOT NULL DEFAULT 0,
	calls INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(provider, model)
);
CREATE TABLE IF NOT EXISTS usage_buckets (
	date TEXT NOT NULL,
	agent_id TEXT NOT NULL,
	provider TEXT NOT NULL,
	model TEXT NOT NULL,
	kind TEXT NOT NULL,
	calls INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0,
	output_tokens INTEGER NOT NULL DEFAULT 0,
	cache_read INTEGER NOT NULL DEFAULT 0,
	cache_write INTEGER NOT NULL DEFAULT 0,
	cost REAL NOT NULL DEFAULT 0,
	unpriced INTEGER NOT NULL DEFAULT 0,
	tool_calls INTEGER NOT NULL DEFAULT 0,
	errors INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY(date, agent_id, provider, model, kind)
);
CREATE INDEX IF NOT EXISTS idx_usage_buckets_date ON usage_buckets(date);
`
	_, err := s.db.Exec(schema)
	return err
}

func (s *Store) SetAgentJSON(agentID, kind string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err = s.db.Exec(
		`INSERT INTO agent_state(agent_id, kind, value) VALUES(?,?,?)
		 ON CONFLICT(agent_id, kind) DO UPDATE SET value=excluded.value`,
		agentID, kind, string(b),
	)
	return err
}

func (s *Store) GetAgentJSON(agentID, kind string, dst any) bool {
	s.mu.RLock()
	if s.db == nil {
		s.mu.RUnlock()
		return false
	}
	var raw string
	err := s.db.QueryRow(
		`SELECT value FROM agent_state WHERE agent_id = ? AND kind = ?`,
		agentID, kind,
	).Scan(&raw)
	s.mu.RUnlock()
	if err != nil {
		return false
	}
	return json.Unmarshal([]byte(raw), dst) == nil
}

// DeleteAgentState deletes one persisted agent_state row (`state.ts` forget).
func (s *Store) DeleteAgentState(agentID, kind string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(`DELETE FROM agent_state WHERE agent_id = ? AND kind = ?`, agentID, kind)
	return err
}

// DeleteAllAgentState deletes all persisted agent_state rows for an agent.
func (s *Store) DeleteAllAgentState(agentID string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(`DELETE FROM agent_state WHERE agent_id = ?`, agentID)
	return err
}

// ListAgentIDs returns every agent_id that has persisted state of the given kind.
func (s *Store) ListAgentIDs(kind string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil
	}
	rows, err := s.db.Query(
		`SELECT agent_id FROM agent_state WHERE kind = ? ORDER BY agent_id`,
		kind,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

func (s *Store) AppendMemory(agentID, topic, content string, simTimeMS int64) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(
		`INSERT INTO memories(agent_id, topic, content, sim_time_ms, created_at) VALUES(?,?,?,?,?)`,
		agentID, topic, content, simTimeMS, time.Now().Unix(),
	)
	return err
}

func escapeLike(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `%`, `\%`)
	s = strings.ReplaceAll(s, `_`, `\_`)
	return s
}

func (s *Store) SearchMemories(agentID, query string, limit int) ([]MemoryNote, error) {
	if limit <= 0 {
		limit = 8
	}
	pattern := "%" + escapeLike(query) + "%"
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := s.db.Query(
		`SELECT id, agent_id, topic, content, sim_time_ms
		 FROM memories
		 WHERE agent_id = ? AND (? = '%%' OR topic LIKE ? ESCAPE '\' OR content LIKE ? ESCAPE '\')
		 ORDER BY id DESC LIMIT ?`,
		agentID, pattern, pattern, pattern, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]MemoryNote, 0)
	for rows.Next() {
		var m MemoryNote
		if err := rows.Scan(&m.ID, &m.AgentID, &m.Topic, &m.Content, &m.SimTimeMS); err == nil {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

func (s *Store) RecordUsage(provider, model string, promptTokens, completionTokens int) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(
		`INSERT INTO usage_stats(provider, model, prompt_tokens, completion_tokens, calls)
		 VALUES(?,?,?,?,1)
		 ON CONFLICT(provider, model) DO UPDATE SET
		   prompt_tokens = prompt_tokens + excluded.prompt_tokens,
		   completion_tokens = completion_tokens + excluded.completion_tokens,
		   calls = calls + 1`,
		provider, model, promptTokens, completionTokens,
	)
	return err
}

func (s *Store) ListUsage() ([]UsageRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := s.db.Query(`SELECT provider, model, prompt_tokens, completion_tokens, calls FROM usage_stats ORDER BY calls DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageRecord
	for rows.Next() {
		var u UsageRecord
		if err := rows.Scan(&u.Provider, &u.Model, &u.PromptTokens, &u.CompletionTokens, &u.Calls); err == nil {
			out = append(out, u)
		}
	}
	return out, rows.Err()
}

func (s *Store) RecordUsageBucket(b UsageBucket) error {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil
	}
	if b.Date == "" {
		b.Date = time.Now().UTC().Format("2006-01-02")
	}
	if b.Kind == "" {
		b.Kind = "chat"
	}
	_, err := s.db.Exec(
		`INSERT INTO usage_buckets(date, agent_id, provider, model, kind, calls, input_tokens, output_tokens, cache_read, cache_write, cost, unpriced, tool_calls, errors)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		 ON CONFLICT(date, agent_id, provider, model, kind) DO UPDATE SET
		   calls = calls + excluded.calls,
		   input_tokens = input_tokens + excluded.input_tokens,
		   output_tokens = output_tokens + excluded.output_tokens,
		   cache_read = cache_read + excluded.cache_read,
		   cache_write = cache_write + excluded.cache_write,
		   cost = cost + excluded.cost,
		   unpriced = unpriced + excluded.unpriced,
		   tool_calls = tool_calls + excluded.tool_calls,
		   errors = errors + excluded.errors`,
		b.Date, b.AgentID, b.Provider, b.Model, b.Kind,
		b.Calls, b.InputTokens, b.OutputTokens, b.CacheRead, b.CacheWrite,
		b.Cost, b.Unpriced, b.ToolCalls, b.Errors,
	)
	return err
}

func (s *Store) ListUsageBuckets(startDate, endDate string) ([]UsageBucket, error) {
	if s == nil {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, nil
	}
	rows, err := s.db.Query(
		`SELECT date, agent_id, provider, model, kind, calls, input_tokens, output_tokens, cache_read, cache_write, cost, unpriced, tool_calls, errors
		 FROM usage_buckets
		 WHERE (? = '' OR date >= ?) AND (? = '' OR date <= ?)
		 ORDER BY date ASC`,
		startDate, startDate, endDate, endDate,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UsageBucket
	for rows.Next() {
		var b UsageBucket
		if err := rows.Scan(
			&b.Date, &b.AgentID, &b.Provider, &b.Model, &b.Kind,
			&b.Calls, &b.InputTokens, &b.OutputTokens, &b.CacheRead, &b.CacheWrite,
			&b.Cost, &b.Unpriced, &b.ToolCalls, &b.Errors,
		); err == nil {
			out = append(out, b)
		}
	}
	return out, rows.Err()
}
