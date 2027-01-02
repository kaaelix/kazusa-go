package messaging

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

type StoredMessage struct {
	Sequence   int64    `json:"sequence"`
	ID         string   `json:"id"`
	ChatID     string   `json:"chatId"`
	Sender     string   `json:"sender"`
	SenderName string   `json:"senderName,omitempty"`
	Text       string   `json:"text"`
	Type       string   `json:"type"` // "speech" | "action" | "sticker" | "picture" | "voice"
	Timestamp  int64    `json:"timestamp"`
	CreatedAt  int64    `json:"createdAt"`
	Audience   []string `json:"audience"`
	Place      string   `json:"place,omitempty"`
}

type HistoryPage struct {
	Messages []StoredMessage `json:"messages"`
	HasMore  bool            `json:"hasMore"`
}

type Chunk struct {
	N             int64    `json:"n"`
	ChatID        string   `json:"chatId"`
	FirstSequence int64    `json:"firstSequence"`
	LastSequence  int64    `json:"lastSequence"`
	FirstAt       int64    `json:"firstAt"`
	LastAt        int64    `json:"lastAt"`
	Lines         int      `json:"lines"`
	Medium        string   `json:"medium"`
	Place         string   `json:"place,omitempty"`
	Closed        string   `json:"closed,omitempty"` // "" | "silence" | "size"
	IDs           []string `json:"ids"`
	Audience      []string `json:"audience"`
	Text          string   `json:"text,omitempty"`
}

type ConversationStats struct {
	LastSpokeAt  *int64         `json:"lastSpokeAt"`
	Unanswered   int            `json:"unanswered"`
	WaitingSince *int64         `json:"waitingSince"`
	UnansweredBy map[string]int `json:"unansweredBy"`
}

type FoundChunk struct {
	Chunk Chunk   `json:"chunk"`
	Score float64 `json:"score"`
}

// MessageDB is a full pure-Go SQLite + FTS5 port of kazusa-ref `messaging/message-database.ts`.
type MessageDB struct {
	mu   sync.RWMutex
	path string
	db   *sql.DB
}

const messageDBSchema = `
CREATE TABLE IF NOT EXISTS messages (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL UNIQUE,
	chat_id TEXT NOT NULL,
	sender TEXT NOT NULL,
	sender_name TEXT NOT NULL DEFAULT '',
	text TEXT NOT NULL,
	msg_type TEXT NOT NULL DEFAULT 'speech',
	sim_time INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	audience TEXT NOT NULL DEFAULT '[]',
	place TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_msg_chat_seq ON messages(chat_id, seq DESC);
CREATE INDEX IF NOT EXISTS idx_msg_sim_time ON messages(sim_time DESC);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(text, content='messages', content_rowid='seq');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, text) VALUES (new.seq, new.text);
END;

CREATE TABLE IF NOT EXISTS chunks (
	n INTEGER PRIMARY KEY AUTOINCREMENT,
	chat_id TEXT NOT NULL,
	first_seq INTEGER NOT NULL,
	last_seq INTEGER NOT NULL,
	first_at INTEGER NOT NULL,
	last_at INTEGER NOT NULL,
	lines INTEGER NOT NULL,
	medium TEXT NOT NULL,
	place TEXT NOT NULL DEFAULT '',
	closed TEXT NOT NULL DEFAULT '',
	closed_seq INTEGER NOT NULL DEFAULT 0,
	ids TEXT NOT NULL DEFAULT '[]',
	audience TEXT NOT NULL DEFAULT '[]',
	text TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_chunks_chat_n ON chunks(chat_id, n DESC);
CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(text, content='chunks', content_rowid='n');
CREATE TRIGGER IF NOT EXISTS chunks_ai AFTER INSERT ON chunks BEGIN
	INSERT INTO chunks_fts(rowid, text) VALUES (new.n, new.text);
END;
CREATE TRIGGER IF NOT EXISTS chunks_au AFTER UPDATE OF text ON chunks BEGIN
	INSERT INTO chunks_fts(chunks_fts, rowid, text) VALUES('delete', old.n, old.text);
	INSERT INTO chunks_fts(rowid, text) VALUES (new.n, new.text);
END;
`

func OpenMessageDB(dbPath string) (*MessageDB, error) {
	if dbPath != ":memory:" {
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
	if _, err := db.Exec(messageDBSchema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &MessageDB{path: dbPath, db: db}, nil
}

// ReplaceOnDisk atomically checkpoints & closes messages.sqlite under an exclusive write lock,
// runs `fn` to swap the file on disk (e.g. save load), and reopens it before releasing the lock.
func (m *MessageDB) ReplaceOnDisk(fn func() error) error {
	if m == nil {
		if fn != nil {
			return fn()
		}
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db != nil {
		_, _ = m.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		_ = m.db.Close()
	}
	var fnErr error
	if fn != nil {
		fnErr = fn()
	}
	if m.path != "" {
		dsn := m.path
		if m.path != ":memory:" {
			dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)", m.path)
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
		if m.path == ":memory:" {
			db.SetConnMaxIdleTime(0)
		}
		m.db = db
		if _, err := m.db.Exec(messageDBSchema); err != nil && fnErr == nil {
			return err
		}
	}
	return fnErr
}

func (m *MessageDB) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return nil
	}
	return m.db.Close()
}

func mergeStrings(a, b []string) []string {
	seen := make(map[string]bool, len(a)+len(b))
	out := make([]string, 0, len(a)+len(b))
	for _, s := range a {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, s := range b {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// Append saves a message and maintains open/closed episode chunks (silence & token size overlap).
func (m *MessageDB) Append(msg StoredMessage) (int64, error) {
	if msg.Type == "" {
		msg.Type = "speech"
	}
	if msg.CreatedAt == 0 {
		msg.CreatedAt = time.Now().UnixMilli()
	}
	if msg.SenderName == "" {
		msg.SenderName = msg.Sender
	}
	audJSON, _ := json.Marshal(msg.Audience)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.db == nil {
		return 0, sql.ErrConnDone
	}
	tx, err := m.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec(
		`INSERT INTO messages (id, chat_id, sender, sender_name, text, msg_type, sim_time, created_at, audience, place)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		msg.ID, msg.ChatID, msg.Sender, msg.SenderName, msg.Text, msg.Type, msg.Timestamp, msg.CreatedAt, string(audJSON), msg.Place,
	)
	if err != nil {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	msg.Sequence = seq
	if err := m.updateChunkTx(tx, msg); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return seq, nil
}

func (m *MessageDB) updateChunkTx(tx *sql.Tx, msg StoredMessage) error {
	med := MediumOf(msg.ChatID)
	silence := SilenceOf(med)
	lineText := msg.SenderName + ": " + msg.Text

	var open Chunk
	var idsRaw, audRaw string
	err := tx.QueryRow(
		`SELECT n, chat_id, first_seq, last_seq, first_at, last_at, lines, medium, place, closed, ids, audience, text
		 FROM chunks WHERE chat_id = ? AND closed = '' ORDER BY n DESC LIMIT 1`,
		msg.ChatID,
	).Scan(&open.N, &open.ChatID, &open.FirstSequence, &open.LastSequence, &open.FirstAt, &open.LastAt, &open.Lines, &open.Medium, &open.Place, &open.Closed, &idsRaw, &audRaw, &open.Text)

	if err == sql.ErrNoRows {
		return m.insertChunkTx(tx, msg.ChatID, msg.Sequence, msg.Sequence, msg.Timestamp, msg.Timestamp, 1, string(med), msg.Place, []string{msg.ID}, msg.Audience, lineText)
	}
	if err != nil {
		return err
	}
	_ = json.Unmarshal([]byte(idsRaw), &open.IDs)
	_ = json.Unmarshal([]byte(audRaw), &open.Audience)

	// Close on silence strictly (`message-database.ts:1346-1357`) -> new chunk shares NO overlap lines.
	if msg.Timestamp-open.LastAt > silence {
		if _, err := tx.Exec(`UPDATE chunks SET closed = 'silence', closed_seq = (SELECT COALESCE(MAX(closed_seq), 0) + 1 FROM chunks) WHERE n = ?`, open.N); err != nil {
			return err
		}
		return m.insertChunkTx(tx, msg.ChatID, msg.Sequence, msg.Sequence, msg.Timestamp, msg.Timestamp, 1, string(med), msg.Place, []string{msg.ID}, msg.Audience, lineText)
	}

	nextText := open.Text + "\n" + lineText
	nextIDs := append(open.IDs, msg.ID)
	nextAud := mergeStrings(open.Audience, msg.Audience)
	estTokens := LineCost("", nextText)

	// Close on size cap -> next chunk carries up to ChunkOverlap lines from the end.
	if estTokens > EpisodeTokens && open.Lines >= ChunkOverlap {
		if _, err := tx.Exec(`UPDATE chunks SET closed = 'size', closed_seq = (SELECT COALESCE(MAX(closed_seq), 0) + 1 FROM chunks) WHERE n = ?`, open.N); err != nil {
			return err
		}
		lines := strings.Split(open.Text, "\n")
		keepFrom := len(lines) - (ChunkOverlap - 1)
		if keepFrom < 0 {
			keepFrom = 0
		}
		overlapText := strings.Join(append(lines[keepFrom:], lineText), "\n")
		idFrom := len(open.IDs) - (ChunkOverlap - 1)
		if idFrom < 0 {
			idFrom = 0
		}
		overlapIDs := append(append([]string(nil), open.IDs[idFrom:]...), msg.ID)
		return m.insertChunkTx(tx, msg.ChatID, open.LastSequence, msg.Sequence, open.LastAt, msg.Timestamp, len(overlapIDs), string(med), msg.Place, overlapIDs, nextAud, overlapText)
	}

	idsOut, _ := json.Marshal(nextIDs)
	audOut, _ := json.Marshal(nextAud)
	_, err = tx.Exec(
		`UPDATE chunks SET last_seq = ?, last_at = ?, lines = ?, place = CASE WHEN place = '' THEN ? ELSE place END, ids = ?, audience = ?, text = ? WHERE n = ?`,
		msg.Sequence, msg.Timestamp, open.Lines+1, msg.Place, string(idsOut), string(audOut), nextText, open.N,
	)
	return err
}

func (m *MessageDB) insertChunkTx(tx *sql.Tx, chatID string, firstSeq, lastSeq, firstAt, lastAt int64, lines int, medium, place string, ids, audience []string, text string) error {
	idsJSON, _ := json.Marshal(ids)
	audJSON, _ := json.Marshal(audience)
	_, err := tx.Exec(
		`INSERT INTO chunks (chat_id, first_seq, last_seq, first_at, last_at, lines, medium, place, closed, closed_seq, ids, audience, text)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?, ?)`,
		chatID, firstSeq, lastSeq, firstAt, lastAt, lines, medium, place, string(idsJSON), string(audJSON), text,
	)
	return err
}

func (m *MessageDB) LastClosed(chatID string) (*Chunk, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return nil, sql.ErrConnDone
	}
	var c Chunk
	var idsRaw, audRaw string
	err := m.db.QueryRow(
		`SELECT n, chat_id, first_seq, last_seq, first_at, last_at, lines, medium, place, closed, ids, audience, text
		 FROM chunks WHERE chat_id = ? AND closed != '' ORDER BY last_seq DESC, n DESC LIMIT 1`,
		chatID,
	).Scan(&c.N, &c.ChatID, &c.FirstSequence, &c.LastSequence, &c.FirstAt, &c.LastAt, &c.Lines, &c.Medium, &c.Place, &c.Closed, &idsRaw, &audRaw, &c.Text)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(idsRaw), &c.IDs)
	_ = json.Unmarshal([]byte(audRaw), &c.Audience)
	return &c, nil
}

func (m *MessageDB) History(chatID string, beforeSeq int64, limit int) (HistoryPage, error) {
	if limit <= 0 {
		limit = 30
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return HistoryPage{}, sql.ErrConnDone
	}
	var rows *sql.Rows
	var err error
	if beforeSeq > 0 {
		rows, err = m.db.Query(
			`SELECT seq, id, chat_id, sender, sender_name, text, msg_type, sim_time, created_at, audience, place
			 FROM messages WHERE chat_id = ? AND seq < ? ORDER BY seq DESC LIMIT ?`,
			chatID, beforeSeq, limit+1,
		)
	} else {
		rows, err = m.db.Query(
			`SELECT seq, id, chat_id, sender, sender_name, text, msg_type, sim_time, created_at, audience, place
			 FROM messages WHERE chat_id = ? ORDER BY seq DESC LIMIT ?`,
			chatID, limit+1,
		)
	}
	if err != nil {
		return HistoryPage{}, err
	}
	defer rows.Close()
	var msgs []StoredMessage
	for rows.Next() {
		var sm StoredMessage
		var audRaw string
		if err := rows.Scan(&sm.Sequence, &sm.ID, &sm.ChatID, &sm.Sender, &sm.SenderName, &sm.Text, &sm.Type, &sm.Timestamp, &sm.CreatedAt, &audRaw, &sm.Place); err == nil {
			_ = json.Unmarshal([]byte(audRaw), &sm.Audience)
			msgs = append(msgs, sm)
		}
	}
	hasMore := len(msgs) > limit
	if hasMore {
		msgs = msgs[:limit]
	}
	for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
		msgs[i], msgs[j] = msgs[j], msgs[i]
	}
	return HistoryPage{Messages: msgs, HasMore: hasMore}, rows.Err()
}

// SearchChunks executes an FTS5 BM25 search over saved episode chunks visible to `readerID`.
func (m *MessageDB) SearchChunks(query, readerID string, limit int) ([]FoundChunk, error) {
	if limit <= 0 {
		limit = 10
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return nil, sql.ErrConnDone
	}
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return []FoundChunk{}, nil
	}
	cleanQ := `"` + strings.ReplaceAll(trimmed, `"`, `""`) + `"`
	rows, err := m.db.Query(
		`SELECT c.n, c.chat_id, c.first_seq, c.last_seq, c.first_at, c.last_at, c.lines, c.medium, c.place, c.closed, c.ids, c.audience, c.text, -bm25(chunks_fts) AS score
		 FROM chunks_fts
		 JOIN chunks c ON c.n = chunks_fts.rowid
		 WHERE chunks_fts MATCH ?
		 ORDER BY bm25(chunks_fts) ASC
		 LIMIT ?`,
		cleanQ, limit*3,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FoundChunk
	for rows.Next() {
		var c Chunk
		var idsRaw, audRaw string
		var score float64
		if err := rows.Scan(&c.N, &c.ChatID, &c.FirstSequence, &c.LastSequence, &c.FirstAt, &c.LastAt, &c.Lines, &c.Medium, &c.Place, &c.Closed, &idsRaw, &audRaw, &c.Text, &score); err != nil {
			continue
		}
		_ = json.Unmarshal([]byte(idsRaw), &c.IDs)
		_ = json.Unmarshal([]byte(audRaw), &c.Audience)
		if readerID != "" && len(c.Audience) > 0 {
			allowed := false
			for _, a := range c.Audience {
				if a == readerID {
					allowed = true
					break
				}
			}
			if !allowed {
				continue
			}
		}
		out = append(out, FoundChunk{Chunk: c, Score: score})
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// ConversationStatsFor computes unanswered counts & waitingSince for `agentID` in `chatID`.
func (m *MessageDB) ConversationStatsFor(chatID, agentID string) (ConversationStats, error) {
	stats := ConversationStats{UnansweredBy: make(map[string]int)}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return stats, sql.ErrConnDone
	}
	rows, err := m.db.Query(
		`SELECT sender, sim_time FROM messages WHERE chat_id = ? ORDER BY seq ASC`, chatID,
	)
	if err != nil {
		return stats, err
	}
	defer rows.Close()
	for rows.Next() {
		var sender string
		var ts int64
		if err := rows.Scan(&sender, &ts); err != nil {
			continue
		}
		if sender == agentID {
			t := ts
			stats.LastSpokeAt = &t
			stats.Unanswered = 0
			stats.WaitingSince = nil
			stats.UnansweredBy = make(map[string]int)
		} else {
			if stats.WaitingSince == nil {
				t := ts
				stats.WaitingSince = &t
			}
			stats.Unanswered++
			stats.UnansweredBy[sender]++
		}
	}
	return stats, rows.Err()
}
