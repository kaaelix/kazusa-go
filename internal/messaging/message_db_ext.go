package messaging

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"strings"
)

type PendingChunkItem struct {
	Hash string
	Text string
}

type ChunkVectorEntry struct {
	Hash   string
	Vector []float32
}

type ChunkIndexInfo struct {
	Closed          int
	EmbeddedThrough int64
}

func (m *MessageDB) ensureVectorTables() {
	_, _ = m.db.Exec(`
CREATE TABLE IF NOT EXISTS chunk_vectors (
	model TEXT NOT NULL,
	hash TEXT NOT NULL,
	vec BLOB NOT NULL,
	PRIMARY KEY(model, hash)
);
CREATE TABLE IF NOT EXISTS chunk_index_state (
	model TEXT PRIMARY KEY,
	through INTEGER NOT NULL DEFAULT 0
);
`)
}

func (m *MessageDB) ChunkBefore(chatID string, beforeN int64) (*Chunk, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return nil, sql.ErrConnDone
	}
	var c Chunk
	var idsRaw, audRaw string
	err := m.db.QueryRow(
		`SELECT n, chat_id, first_seq, last_seq, first_at, last_at, lines, medium, place, closed, ids, audience, text
		 FROM chunks WHERE chat_id = ? AND n < ? ORDER BY n DESC LIMIT 1`,
		chatID, beforeN,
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

func (m *MessageDB) ListChatsForUser(userID string) ([]string, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := m.db.Query(
		`SELECT DISTINCT chat_id FROM messages WHERE audience LIKE ? ORDER BY chat_id`,
		`%"`+userID+`"%`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			out = append(out, id)
		}
	}
	return out, rows.Err()
}

// CloseQuiet closes any open chunk whose silence threshold has elapsed by `nowSimMS`.
func (m *MessageDB) CloseQuiet(nowSimMS int64) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return sql.ErrConnDone
	}
	_, err := m.db.Exec(
		`UPDATE chunks SET closed = 'silence'
		 WHERE closed = '' AND (
		   (medium = 'in person' AND ? - last_at >= ?) OR
		   (medium = 'text' AND ? - last_at >= ?)
		 )`,
		nowSimMS, EpisodeSilenceInPersonMS, nowSimMS, EpisodeSilenceTextMS,
	)
	return err
}

func (m *MessageDB) ChunkIndexState(model string) (ChunkIndexInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return ChunkIndexInfo{}, sql.ErrConnDone
	}
	return m.chunkIndexStateLocked(model)
}

func (m *MessageDB) chunkIndexStateLocked(model string) (ChunkIndexInfo, error) {
	m.ensureVectorTables()
	var info ChunkIndexInfo
	_ = m.db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE closed != ''`).Scan(&info.Closed)
	_ = m.db.QueryRow(`SELECT through FROM chunk_index_state WHERE model = ?`, model).Scan(&info.EmbeddedThrough)
	return info, nil
}

func (m *MessageDB) PendingChunks(model string, limit int) ([]PendingChunkItem, int64, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return nil, 0, sql.ErrConnDone
	}
	m.ensureVectorTables()
	state, err := m.chunkIndexStateLocked(model)
	if err != nil {
		return nil, 0, err
	}
	rows, err := m.db.Query(
		`SELECT n, text FROM chunks WHERE closed != '' AND n > ? ORDER BY n ASC LIMIT ?`,
		state.EmbeddedThrough, limit,
	)
	if err != nil {
		return nil, state.EmbeddedThrough, err
	}
	type rawRow struct {
		n   int64
		txt string
	}
	var rawRows []rawRow
	for rows.Next() {
		var rr rawRow
		if err := rows.Scan(&rr.n, &rr.txt); err != nil {
			continue
		}
		rawRows = append(rawRows, rr)
	}
	rerr := rows.Err()
	rows.Close()
	if rerr != nil {
		return nil, state.EmbeddedThrough, rerr
	}
	through := state.EmbeddedThrough
	seen := make(map[string]bool)
	var items []PendingChunkItem
	for _, rr := range rawRows {
		if rr.n > through {
			through = rr.n
		}
		sum := sha256.Sum256([]byte(rr.txt))
		h := hex.EncodeToString(sum[:])
		if seen[h] {
			continue
		}
		var exists int
		if err := m.db.QueryRow(`SELECT 1 FROM chunk_vectors WHERE model = ? AND hash = ?`, model, h).Scan(&exists); err == nil {
			continue
		}
		seen[h] = true
		items = append(items, PendingChunkItem{Hash: h, Text: rr.txt})
	}
	return items, through, nil
}

func encodeVec(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
	}
	return b
}

func (m *MessageDB) AddChunkVectors(model string, entries []ChunkVectorEntry, through int64) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return sql.ErrConnDone
	}
	m.ensureVectorTables()
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, e := range entries {
		if _, err := tx.Exec(
			`INSERT OR REPLACE INTO chunk_vectors (model, hash, vec) VALUES (?, ?, ?)`,
			model, e.Hash, encodeVec(e.Vector),
		); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO chunk_index_state (model, through) VALUES (?, ?)
		 ON CONFLICT(model) DO UPDATE SET through = excluded.through`,
		model, through,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// SearchMessages executes an FTS5 BM25 search across individual stored messages.
func (m *MessageDB) SearchMessages(query string, limit int) ([]StoredMessage, error) {
	if limit <= 0 {
		limit = 20
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.db == nil {
		return nil, sql.ErrConnDone
	}
	clean := `"` + strings.ReplaceAll(strings.TrimSpace(query), `"`, `""`) + `"`
	rows, err := m.db.Query(
		`SELECT ms.seq, ms.id, ms.chat_id, ms.sender, ms.sender_name, ms.text, ms.msg_type, ms.sim_time, ms.created_at, ms.audience, ms.place
		 FROM messages_fts
		 JOIN messages ms ON ms.seq = messages_fts.rowid
		 WHERE messages_fts MATCH ?
		 ORDER BY bm25(messages_fts) ASC
		 LIMIT ?`,
		clean, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredMessage
	for rows.Next() {
		var sm StoredMessage
		var audRaw string
		if err := rows.Scan(&sm.Sequence, &sm.ID, &sm.ChatID, &sm.Sender, &sm.SenderName, &sm.Text, &sm.Type, &sm.Timestamp, &sm.CreatedAt, &audRaw, &sm.Place); err == nil {
			_ = json.Unmarshal([]byte(audRaw), &sm.Audience)
			out = append(out, sm)
		}
	}
	return out, rows.Err()
}
