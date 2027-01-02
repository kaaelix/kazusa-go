package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

func sqliteDSN(dbPath string) string {
	u := url.URL{
		Scheme:   "file",
		Path:     dbPath,
		RawQuery: "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)",
	}
	return u.String()
}

type Character struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Location string `json:"location"`
	Activity string `json:"activity"`
	Mood     string `json:"mood"`
	Prompt   string `json:"prompt,omitempty"`
	VoiceID  string `json:"voiceId,omitempty"`
}

type Place struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

type Message struct {
	ID        int64   `json:"id"`
	SimTime   float64 `json:"simTime"`
	Location  string  `json:"location"`
	ActorID   string  `json:"actorId"`
	Content   string  `json:"content"`
	CreatedAt int64   `json:"createdAt"`
}

type Store struct {
	mu   sync.RWMutex
	path string
	db   *sql.DB
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return nil, fmt.Errorf("mkdir data dir: %w", err)
	}
	// WAL mode + busy_timeout keeps concurrent reads/writes fast without holding data in RAM.
	db, err := sql.Open("sqlite", sqliteDSN(dbPath))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	s := &Store{path: dbPath, db: db}
	if err := s.migrateLocked(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// ReplaceOnDisk atomically checkpoints & closes SQLite under an exclusive write lock,
// invokes `fn` to swap the on-disk database file (e.g. during save restore), and reopens it
// before releasing the lock so concurrent readers/writers never observe a closed handle or data race.
func (s *Store) ReplaceOnDisk(fn func() error) error {
	if s == nil {
		if fn != nil {
			return fn()
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		if _, err := s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			fmt.Fprintf(os.Stderr, "[store] wal_checkpoint before ReplaceOnDisk failed: %v\n", err)
		}
		if err := s.db.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "[store] close before ReplaceOnDisk failed: %v\n", err)
		}
		s.db = nil
	}
	var fnErr error
	if fn != nil {
		fnErr = fn()
	}
	if s.path != "" {
		db, err := sql.Open("sqlite", sqliteDSN(s.path))
		if err != nil {
			if fnErr != nil {
				return fnErr
			}
			return err
		}
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		s.db = db
		if err := s.migrateLocked(); err != nil {
			_ = db.Close()
			s.db = nil
			if fnErr == nil {
				return err
			}
			return fnErr
		}
		if err := s.migrateSimTablesLocked(); err != nil {
			_ = db.Close()
			s.db = nil
			if fnErr == nil {
				return err
			}
			return fnErr
		}
	}
	return fnErr
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	db := s.db
	s.db = nil
	return db.Close()
}

func (s *Store) migrateLocked() error {
	schema := `
CREATE TABLE IF NOT EXISTS world_state (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS places (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	description TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS characters (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	location TEXT NOT NULL,
	activity TEXT NOT NULL,
	mood TEXT NOT NULL,
	prompt TEXT NOT NULL DEFAULT '',
	voice_id TEXT NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	sim_time REAL NOT NULL,
	location TEXT NOT NULL,
	actor_id TEXT NOT NULL,
	content TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_loc_id ON messages(location, id DESC);
CREATE TABLE IF NOT EXISTS provider_keys (
	provider TEXT PRIMARY KEY,
	api_key TEXT NOT NULL,
	base_url TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT ''
);
`
	_, err := s.db.Exec(schema)
	return err
}

func (s *Store) SaveProviderKey(provider, apiKey, baseURL, model string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(
		`INSERT INTO provider_keys(provider, api_key, base_url, model) VALUES(?,?,?,?)
		 ON CONFLICT(provider) DO UPDATE SET api_key=excluded.api_key, base_url=excluded.base_url, model=excluded.model`,
		provider, apiKey, baseURL, model,
	)
	return err
}

func (s *Store) GetProviderKey(provider string) (apiKey, baseURL, model string, ok bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return "", "", "", false
	}
	err := s.db.QueryRow(
		`SELECT api_key, base_url, model FROM provider_keys WHERE provider = ?`, provider,
	).Scan(&apiKey, &baseURL, &model)
	return apiKey, baseURL, model, err == nil
}

func (s *Store) DeleteProviderKey(provider string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(`DELETE FROM provider_keys WHERE provider = ?`, provider)
	return err
}

func (s *Store) ListConfiguredProviders() ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := s.db.Query(`SELECT provider FROM provider_keys ORDER BY provider`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err == nil {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

func (s *Store) UpsertPlace(p Place) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(
		`INSERT INTO places(id, name, description) VALUES(?,?,?)
		 ON CONFLICT(id) DO UPDATE SET name=excluded.name, description=excluded.description`,
		p.ID, p.Name, p.Description,
	)
	return err
}

func (s *Store) ListPlaces() ([]Place, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := s.db.Query(`SELECT id, name, description FROM places ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Place
	for rows.Next() {
		var p Place
		if err := rows.Scan(&p.ID, &p.Name, &p.Description); err == nil {
			out = append(out, p)
		}
	}
	return out, rows.Err()
}

func (s *Store) UpsertCharacter(c Character) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(
		`INSERT INTO characters(id, name, location, activity, mood, prompt, voice_id) VALUES(?,?,?,?,?,?,?)
		 ON CONFLICT(id) DO UPDATE SET name=excluded.name, location=excluded.location, activity=excluded.activity, mood=excluded.mood, prompt=excluded.prompt, voice_id=excluded.voice_id`,
		c.ID, c.Name, c.Location, c.Activity, c.Mood, c.Prompt, c.VoiceID,
	)
	return err
}

func (s *Store) ListCharacters() ([]Character, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := s.db.Query(`SELECT id, name, location, activity, mood, prompt, voice_id FROM characters ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Character
	for rows.Next() {
		var c Character
		if err := rows.Scan(&c.ID, &c.Name, &c.Location, &c.Activity, &c.Mood, &c.Prompt, &c.VoiceID); err == nil {
			out = append(out, c)
		}
	}
	return out, rows.Err()
}

func (s *Store) GetCharacter(id string) (Character, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return Character{}, false
	}
	var c Character
	err := s.db.QueryRow(
		`SELECT id, name, location, activity, mood, prompt, voice_id FROM characters WHERE id = ?`,
		id,
	).Scan(&c.ID, &c.Name, &c.Location, &c.Activity, &c.Mood, &c.Prompt, &c.VoiceID)
	return c, err == nil
}

func (s *Store) GetCharacterName(id string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return "", false
	}
	var name string
	err := s.db.QueryRow(`SELECT name FROM characters WHERE id = ?`, id).Scan(&name)
	return name, err == nil && name != ""
}

func (s *Store) ListCharacterIDsAt(location string) []string {
	if location == "" {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil
	}
	rows, err := s.db.Query(`SELECT id FROM characters WHERE location = ? ORDER BY id`, location)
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

func (s *Store) MoveCharacter(id, location string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(`UPDATE characters SET location = ? WHERE id = ?`, location, id)
	return err
}

func (s *Store) UpdateCharacterMood(id, mood string) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	_, err := s.db.Exec(`UPDATE characters SET mood = ? WHERE id = ?`, mood, id)
	return err
}

func (s *Store) DeleteCharacter(id string) (bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return false, sql.ErrConnDone
	}
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	res, err := tx.Exec(`DELETE FROM characters WHERE id = ?`, id)
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM agent_state WHERE agent_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if _, err := tx.Exec(`DELETE FROM memories WHERE agent_id = ?`, id); err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return false, err
	}
	return n > 0, nil
}

func (s *Store) AppendMessage(simTime float64, location, actorID, content string) (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return 0, sql.ErrConnDone
	}
	res, err := s.db.Exec(
		`INSERT INTO messages(sim_time, location, actor_id, content, created_at) VALUES(?,?,?,?,?)`,
		simTime, location, actorID, content, time.Now().Unix(),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) RecentMessages(location string, limit int) ([]Message, error) {
	if limit <= 0 {
		limit = 50
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return nil, sql.ErrConnDone
	}
	rows, err := s.db.Query(
		`SELECT id, sim_time, location, actor_id, content, created_at
		 FROM messages WHERE location = ? ORDER BY id DESC LIMIT ?`,
		location, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]Message, 0)
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.ID, &m.SimTime, &m.Location, &m.ActorID, &m.Content, &m.CreatedAt); err == nil {
			out = append(out, m)
		}
	}
	return out, rows.Err()
}

func (s *Store) SetWorldJSON(key string, v any) error {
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
		`INSERT INTO world_state(key, value) VALUES(?,?)
		 ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		key, string(b),
	)
	return err
}

func (s *Store) GetWorldJSON(key string, dst any) bool {
	s.mu.RLock()
	if s.db == nil {
		s.mu.RUnlock()
		return false
	}
	var raw string
	err := s.db.QueryRow(`SELECT value FROM world_state WHERE key = ?`, key).Scan(&raw)
	s.mu.RUnlock()
	if err != nil {
		return false
	}
	return json.Unmarshal([]byte(raw), dst) == nil
}

// BackupTo writes a consistent, WAL-safe snapshot of the SQLite database using VACUUM INTO.
func (s *Store) BackupTo(dstPath string) error {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
		return err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.db == nil {
		return sql.ErrConnDone
	}
	tmpPath := dstPath + fmt.Sprintf(".%d.tmp", time.Now().UnixNano())
	if _, err := s.db.Exec(`VACUUM INTO ?`, tmpPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}
