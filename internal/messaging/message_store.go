package messaging

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
	_ "modernc.org/sqlite"
)

const messageStoreSchemaVersion = 4

type ReceivedMessage struct {
	ID         string `json:"id"`
	Sender     string `json:"sender"`
	SenderName string `json:"senderName"`
	Timestamp  int64  `json:"timestamp"`
}

type ConversationState struct {
	LastSpokeAt  *int64           `json:"lastSpokeAt"`
	Unanswered   int              `json:"unanswered"`
	WaitingSince *int64           `json:"waitingSince"`
	UnansweredBy map[string]int   `json:"unansweredBy"`
	LastRead     *ReceivedMessage `json:"lastRead,omitempty"`
}

type TextExchange struct {
	Messages int  `json:"messages"`
	Minutes  int  `json:"minutes"`
	Answered bool `json:"answered"`
	Heard    bool `json:"heard"`
}

type StoredDelivery struct {
	Value     MessageDelivery `json:"value"`
	CreatedAt int64           `json:"createdAt"`
}

type DeliveryHistoryPage struct {
	Messages []StoredDelivery `json:"messages"`
	HasMore  bool             `json:"hasMore"`
}

type LogWindow struct {
	Before  *int64
	After   *int64
	Limit   int
	Actors  []string
	Without []string
	Said    string // "spoken" | "texted" | "" (#293)
}

type FoundMessage struct {
	Message MessageDelivery `json:"message"`
	Score   float64         `json:"score"`
}

type HiddenLines struct {
	IDs []string
}

type ChunkWithin struct {
	Limit         int
	Since         *int64
	Hidden        *HiddenLines
	WithoutVector string
}

type SearchWithin struct {
	Limit     int
	Senders   []string
	Since     *int64
	Hidden    *HiddenLines
	Unchunked bool
}

type Neighbours struct {
	Before []MessageDelivery `json:"before"`
	After  []MessageDelivery `json:"after"`
}

type PendingChunksResult struct {
	Texts   []PendingChunkItem `json:"texts"`
	Through int64              `json:"through"`
}

type FullChunkIndexState struct {
	Closed          int64  `json:"closed"`
	EmbeddedThrough int64  `json:"embeddedThrough"`
	OldestPendingAt *int64 `json:"oldestPendingAt,omitempty"`
}

type MessageStoreOptions struct {
	Path    string
	Now     func() int64
	Silence *struct {
		InPerson int64
		Text     int64
	}
}

type slimCopy struct {
	AgentID    string `json:"agentId"`
	Role       string `json:"role"`
	ReadAt     *int64 `json:"readAt,omitempty"`
	SessionKey string `json:"sessionKey,omitempty"`
}

type encodedBody struct {
	Audience []string          `json:"audience"`
	Params   SendMessageParams `json:"params"`
	Copies   json.RawMessage   `json:"copies"`
	ByPlayer bool              `json:"byPlayer,omitempty"`
}

// Cosine computes cosine similarity; returns 0 when lengths differ or either vector is zero.
func Cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, aa, bb float64
	for i := range a {
		ai, bi := float64(a[i]), float64(b[i])
		dot += ai * bi
		aa += ai * ai
		bb += bi * bi
	}
	if aa == 0 || bb == 0 {
		return 0
	}
	return dot / math.Sqrt(aa*bb)
}

func encodeDelivery(d MessageDelivery) (string, bool) {
	settled := IsDeliverySettled(d)
	var copiesJSON []byte
	if settled {
		slim := make([]slimCopy, len(d.Copies))
		for i, c := range d.Copies {
			derived, ok := CopyAddress(c.AgentID, d.ChatID, d.Audience)
			sc := slimCopy{
				AgentID: c.AgentID,
				Role:    c.Role,
				ReadAt:  c.ReadAt,
			}
			if !ok || c.SessionKey != derived {
				sc.SessionKey = c.SessionKey
			}
			slim[i] = sc
		}
		copiesJSON, _ = json.Marshal(slim)
	} else {
		copiesJSON, _ = json.Marshal(d.Copies)
	}
	b := encodedBody{
		Audience: d.Audience,
		Params:   d.Params,
		Copies:   copiesJSON,
		ByPlayer: d.ByPlayer,
	}
	raw, _ := json.Marshal(b)
	return string(raw), settled
}

func decodeDelivery(id string, seq int64, sender, senderName, chatID string, ts int64, settledInt int, bodyRaw string) MessageDelivery {
	var b encodedBody
	_ = json.Unmarshal([]byte(bodyRaw), &b)
	settled := settledInt == 1
	var copies []MessageCopy
	if settled {
		var slim []slimCopy
		_ = json.Unmarshal(b.Copies, &slim)
		copies = make([]MessageCopy, len(slim))
		for i, s := range slim {
			sk := s.SessionKey
			if sk == "" {
				if derived, ok := CopyAddress(s.AgentID, chatID, b.Audience); ok {
					sk = derived
				}
			}
			copies[i] = MessageCopy{
				AgentID:    s.AgentID,
				SessionKey: sk,
				Role:       s.Role,
				Published:  true,
				Notified:   s.Role == "user",
				ReadAt:     s.ReadAt,
			}
		}
	} else {
		_ = json.Unmarshal(b.Copies, &copies)
	}
	return MessageDelivery{
		ID:         id,
		Sequence:   seq,
		Sender:     sender,
		SenderName: senderName,
		ChatID:     chatID,
		Audience:   b.Audience,
		Params:     b.Params,
		Timestamp:  ts,
		Copies:     copies,
		ByPlayer:   b.ByPlayer,
		Settled:    settled,
	}
}

// MessageStore is the full pure-Go SQLite + FTS5 port of kazusa-ref `messaging/message-database.ts` (schema v4).
type MessageStore struct {
	mu              sync.Mutex
	path            string
	db              *sql.DB
	now             func() int64
	silenceInPerson int64
	silenceText     int64
	speller         *memory.Speller
}

func OpenMessageStore(opts MessageStoreOptions) (*MessageStore, error) {
	if opts.Path == "" {
		opts.Path = ":memory:"
	}
	if opts.Path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(opts.Path), 0o755); err != nil {
			return nil, err
		}
	}
	dsn := opts.Path
	if opts.Path != ":memory:" {
		dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=mmap_size(2147483648)&_txlock=immediate", opts.Path)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}
	silIP, silTxt := EpisodeSilenceInPersonMS, EpisodeSilenceTextMS
	if opts.Silence != nil {
		silIP = opts.Silence.InPerson
		silTxt = opts.Silence.Text
	}
	ms := &MessageStore{
		path:            opts.Path,
		db:              db,
		now:             nowFn,
		silenceInPerson: silIP,
		silenceText:     silTxt,
	}
	if err := ms.initSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return ms, nil
}

// ReplaceOnDisk atomically checkpoints & closes messaging_v4.sqlite under `s.mu`,
// runs `fn` to replace the file on disk (e.g. save load), and reopens it before releasing `s.mu`.
func (s *MessageStore) ReplaceOnDisk(fn func() error) error {
	if s == nil {
		if fn != nil {
			return fn()
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		_, _ = s.db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
		_ = s.db.Close()
	}
	var fnErr error
	if fn != nil {
		fnErr = fn()
	}
	if s.path != "" {
		dsn := s.path
		if s.path != ":memory:" {
			dsn = fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=mmap_size(2147483648)&_txlock=immediate", s.path)
		}
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			if fnErr != nil {
				return fnErr
			}
			return err
		}
		db.SetMaxOpenConns(1)
		s.db = db
		s.speller = nil
		if err := s.initSchema(); err != nil && fnErr == nil {
			return err
		}
	}
	return fnErr
}

func (s *MessageStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

// SaveChatMeta persists ChatConversation metadata (Title, PlaceID, Joinable, JoinedAt, Members) across restarts.
func (s *MessageStore) SaveChatMeta(chat ChatConversation) error {
	b, err := json.Marshal(chat)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = s.db.Exec(`INSERT INTO chat_meta (chat_id, body) VALUES (?, ?) ON CONFLICT(chat_id) DO UPDATE SET body = excluded.body`, chat.ID, string(b))
	return err
}

// LoadChatMetas returns all persisted ChatConversation metadata rows.
func (s *MessageStore) LoadChatMetas() []ChatConversation {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT body FROM chat_meta`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []ChatConversation
	for rows.Next() {
		var raw string
		if rows.Scan(&raw) == nil {
			var c ChatConversation
			if json.Unmarshal([]byte(raw), &c) == nil && c.ID != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

func (s *MessageStore) initSchema() error {
	schema := fmt.Sprintf(`
CREATE TABLE IF NOT EXISTS chats (
	n INTEGER PRIMARY KEY,
	chat_id TEXT NOT NULL UNIQUE
) STRICT;
CREATE TABLE IF NOT EXISTS chat_meta (
	chat_id TEXT PRIMARY KEY,
	body TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS messages (
	n INTEGER PRIMARY KEY,
	id TEXT NOT NULL UNIQUE,
	sequence INTEGER NOT NULL,
	chat INTEGER NOT NULL,
	sender TEXT NOT NULL,
	sender_name TEXT NOT NULL,
	timestamp INTEGER NOT NULL,
	created_at INTEGER NOT NULL,
	settled INTEGER NOT NULL,
	body TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS messages_by_sequence ON messages (sequence);
CREATE INDEX IF NOT EXISTS messages_by_chat ON messages (chat, sequence);
CREATE INDEX IF NOT EXISTS messages_by_time ON messages (timestamp);
CREATE INDEX IF NOT EXISTS messages_by_sender ON messages (sender, timestamp);
CREATE TABLE IF NOT EXISTS received (
	participant TEXT NOT NULL,
	chat INTEGER NOT NULL,
	sequence INTEGER NOT NULL,
	n INTEGER NOT NULL,
	own INTEGER NOT NULL,
	timestamp INTEGER NOT NULL,
	PRIMARY KEY (participant, chat, sequence, n)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS received_own ON received (participant, chat, sequence) WHERE own = 1;
CREATE INDEX IF NOT EXISTS received_by_chat ON received (chat, participant);
CREATE TABLE IF NOT EXISTS unread (
	agent_id TEXT NOT NULL,
	chat INTEGER NOT NULL,
	sequence INTEGER NOT NULL,
	n INTEGER NOT NULL,
	PRIMARY KEY (agent_id, chat, sequence, n)
) STRICT, WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS unread_by_message ON unread (n);
CREATE TABLE IF NOT EXISTS unsettled (
	n INTEGER PRIMARY KEY
) STRICT;

CREATE VIRTUAL TABLE IF NOT EXISTS message_text USING fts5(
	words, content = '', tokenize = '%s'
);
CREATE VIRTUAL TABLE IF NOT EXISTS message_spellings USING fts5(
	words, content = '', detail = none, tokenize = 'unicode61 remove_diacritics 2'
);

CREATE TABLE IF NOT EXISTS chunks (
	n INTEGER PRIMARY KEY,
	chat INTEGER NOT NULL,
	first_sequence INTEGER NOT NULL,
	last_sequence INTEGER NOT NULL,
	first_at INTEGER NOT NULL,
	last_at INTEGER NOT NULL,
	lines INTEGER NOT NULL,
	tokens INTEGER NOT NULL,
	medium TEXT NOT NULL,
	place TEXT,
	closed TEXT,
	closed_seq INTEGER,
	closed_at INTEGER,
	hash TEXT,
	ids TEXT NOT NULL,
	audience TEXT NOT NULL,
	words TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS chunks_by_chat ON chunks (chat, last_sequence) WHERE closed IS NOT NULL;
CREATE INDEX IF NOT EXISTS chunks_ended ON chunks (chat, first_sequence) WHERE closed IS NOT NULL AND closed <> 'size';
CREATE UNIQUE INDEX IF NOT EXISTS chunks_open ON chunks (chat) WHERE closed IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS chunks_by_close ON chunks (closed_seq) WHERE closed_seq IS NOT NULL;
CREATE TABLE IF NOT EXISTS chunk_audience (
	participant TEXT NOT NULL,
	chunk INTEGER NOT NULL,
	PRIMARY KEY (participant, chunk)
) STRICT, WITHOUT ROWID;
CREATE VIRTUAL TABLE IF NOT EXISTS chunk_text USING fts5(
	words, content = '', tokenize = '%s'
);
CREATE TABLE IF NOT EXISTS chunk_vectors (
	hash TEXT NOT NULL,
	model TEXT NOT NULL,
	vector BLOB NOT NULL,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (hash, model)
) STRICT;
CREATE TABLE IF NOT EXISTS chunk_progress (
	model TEXT PRIMARY KEY,
	through INTEGER NOT NULL
) STRICT;
CREATE VIRTUAL TABLE IF NOT EXISTS temp.message_terms USING fts5vocab(main, message_spellings, 'row');
`, memory.FTSTokenizer, memory.FTSTokenizer)
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}

	// Rebuild chunks once strictly when @built row is missing or chunks were lost.
	var built int
	builtErr := s.db.QueryRow(`SELECT 1 FROM chunk_progress WHERE model = '@built'`).Scan(&built)
	var hasChunk, hasMsg int
	_ = s.db.QueryRow(`SELECT 1 FROM chunks LIMIT 1`).Scan(&hasChunk)
	_ = s.db.QueryRow(`SELECT 1 FROM messages LIMIT 1`).Scan(&hasMsg)
	if builtErr != nil && builtErr != sql.ErrNoRows {
		return builtErr
	}
	if builtErr == sql.ErrNoRows || (hasChunk == 0 && hasMsg == 1) {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM chunks; DELETE FROM chunk_audience; DELETE FROM chunk_progress; INSERT INTO chunk_text (chunk_text) VALUES ('delete-all');`); err != nil {
			_ = tx.Rollback()
			return err
		}
		rows, err := tx.Query(`SELECT m.chat, m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body FROM messages m JOIN chats c ON c.n = m.chat ORDER BY m.chat, m.sequence, m.id`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		type item struct {
			chat int64
			del  MessageDelivery
		}
		var all []item
		for rows.Next() {
			var chat, seq, ts int64
			var id, sender, senderName, chatID, body string
			var settled int
			if err := rows.Scan(&chat, &id, &seq, &sender, &senderName, &chatID, &ts, &settled, &body); err != nil {
				_ = rows.Close()
				_ = tx.Rollback()
				return err
			}
			all = append(all, item{chat: chat, del: decodeDelivery(id, seq, sender, senderName, chatID, ts, settled, body)})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			_ = tx.Rollback()
			return err
		}
		_ = rows.Close()
		for _, it := range all {
			if err := s.chunkMessageTx(tx, it.chat, it.del, ""); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if _, err := tx.Exec(`INSERT INTO chunk_progress (model, through) VALUES ('@built', 1)`); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}

	_, _ = s.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, messageStoreSchemaVersion))

	s.speller = memory.NewSpeller(memory.SpellerSource{
		Count: func(query string, cap int) int {
			var n int
			_ = s.db.QueryRow(`SELECT count(*) FROM (SELECT 1 FROM message_text WHERE message_text MATCH ? LIMIT ?)`, query, cap).Scan(&n)
			return n
		},
		Words: func() []memory.VocabTerm {
			rows, err := s.db.Query(`SELECT term, doc FROM temp.message_terms WHERE length(term) >= 3`)
			if err != nil {
				return nil
			}
			defer rows.Close()
			var out []memory.VocabTerm
			for rows.Next() {
				var vt memory.VocabTerm
				if err := rows.Scan(&vt.Term, &vt.Texts); err == nil {
					out = append(out, vt)
				}
			}
			return out
		},
	}, time.Minute)
	return nil
}

func (s *MessageStore) chatNumber(q interface {
	QueryRow(string, ...any) *sql.Row
}, chatID string) (int64, bool) {
	var n int64
	if err := q.QueryRow(`SELECT n FROM chats WHERE chat_id = ?`, chatID).Scan(&n); err != nil {
		return 0, false
	}
	return n, true
}

func (s *MessageStore) closeChunkTx(tx *sql.Tx, chunkN int64, words, idsJSON, why string) error {
	sum := sha256.Sum256([]byte(words))
	hash := hex.EncodeToString(sum[:])
	if _, err := tx.Exec(
		`UPDATE chunks SET closed = ?, closed_at = ?, hash = ?,
		 closed_seq = (SELECT coalesce(max(closed_seq), 0) + 1 FROM chunks WHERE closed_seq IS NOT NULL)
		 WHERE n = ?`,
		why, s.now(), hash, chunkN,
	); err != nil {
		return err
	}
	var ids []string
	_ = json.Unmarshal([]byte(idsJSON), &ids)
	heard := make([]string, 0, len(ids))
	for _, id := range ids {
		var body string
		var seq, ts int64
		var sender, senderName, chatID string
		var settled int
		if err := tx.QueryRow(
			`SELECT m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
			 FROM messages m JOIN chats c ON c.n = m.chat WHERE m.id = ?`, id,
		).Scan(&seq, &sender, &senderName, &chatID, &ts, &settled, &body); err == nil {
			d := decodeDelivery(id, seq, sender, senderName, chatID, ts, settled, body)
			heard = append(heard, HeardAsParams(d.Params))
		}
	}
	_, err := tx.Exec(`INSERT INTO chunk_text (rowid, words) VALUES (?, ?)`, chunkN, strings.Join(heard, "\n"))
	return err
}

func (s *MessageStore) startChunkTx(tx *sql.Tx, chat int64, lines []MessageDelivery, place string) error {
	audSet := make(map[string]bool)
	ids := make([]string, len(lines))
	wordLines := make([]string, len(lines))
	tokens := 0
	for i, l := range lines {
		ids[i] = l.ID
		wordLines[i] = DeliveryChunkLine(l)
		tokens += DeliveryLineCost(l)
		for _, a := range l.Audience {
			audSet[a] = true
		}
	}
	aud := make([]string, 0, len(audSet))
	for a := range audSet {
		aud = append(aud, a)
	}
	sort.Strings(aud)
	idsJSON, _ := json.Marshal(ids)
	audJSON, _ := json.Marshal(aud)
	var placeVal any
	if place != "" {
		placeVal = place
	}
	var chunkN int64
	if err := tx.QueryRow(
		`INSERT INTO chunks (chat, first_sequence, last_sequence, first_at, last_at, lines, tokens, medium, place, ids, audience, words)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING n`,
		chat,
		lines[0].Sequence, lines[len(lines)-1].Sequence,
		lines[0].Timestamp, lines[len(lines)-1].Timestamp,
		len(lines), tokens, string(MediumOf(lines[0].ChatID)),
		placeVal, string(idsJSON), string(audJSON), strings.Join(wordLines, "\n"),
	).Scan(&chunkN); err != nil {
		return err
	}
	for _, p := range aud {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO chunk_audience (participant, chunk) VALUES (?, ?)`, p, chunkN); err != nil {
			return err
		}
	}
	return nil
}

func (s *MessageStore) chunkMessageTx(tx *sql.Tx, chat int64, delivery MessageDelivery, place string) error {
	var openN, openLastAt, openLines, openTokens int64
	var openMedium, openIDs, openAud, openWords string
	err := tx.QueryRow(
		`SELECT n, last_at, lines, tokens, medium, ids, audience, words
		 FROM chunks WHERE chat = ? AND closed IS NULL`, chat,
	).Scan(&openN, &openLastAt, &openLines, &openTokens, &openMedium, &openIDs, &openAud, &openWords)
	if err == sql.ErrNoRows {
		return s.startChunkTx(tx, chat, []MessageDelivery{delivery}, place)
	}
	if err != nil {
		return err
	}
	sil := s.silenceText
	if openMedium == string(ChatMediumInPerson) {
		sil = s.silenceInPerson
	}
	if delivery.Timestamp-openLastAt > sil {
		if err := s.closeChunkTx(tx, openN, openWords, openIDs, "silence"); err != nil {
			return err
		}
		return s.startChunkTx(tx, chat, []MessageDelivery{delivery}, place)
	}
	cost := int64(DeliveryLineCost(delivery))
	var ids []string
	_ = json.Unmarshal([]byte(openIDs), &ids)
	if openTokens+cost > EpisodeTokens {
		if err := s.closeChunkTx(tx, openN, openWords, openIDs, "size"); err != nil {
			return err
		}
		// Up to ChunkOverlap last lines, as many as fit under EpisodeTokens with this line.
		startIdx := len(ids) - ChunkOverlap
		if startIdx < 0 {
			startIdx = 0
		}
		tokens := cost
		var shared []MessageDelivery
		for i := len(ids) - 1; i >= startIdx; i-- {
			var body string
			var seq, ts int64
			var sender, senderName, chatID string
			var settled int
			if err := tx.QueryRow(
				`SELECT m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
				 FROM messages m JOIN chats c ON c.n = m.chat WHERE m.id = ?`, ids[i],
			).Scan(&seq, &sender, &senderName, &chatID, &ts, &settled, &body); err != nil {
				continue
			}
			line := decodeDelivery(ids[i], seq, sender, senderName, chatID, ts, settled, body)
			lc := int64(DeliveryLineCost(line))
			if tokens+lc > EpisodeTokens {
				break
			}
			tokens += lc
			shared = append([]MessageDelivery{line}, shared...)
		}
		return s.startChunkTx(tx, chat, append(shared, delivery), place)
	}

	var aud []string
	_ = json.Unmarshal([]byte(openAud), &aud)
	audSet := make(map[string]bool, len(aud))
	for _, a := range aud {
		audSet[a] = true
	}
	for _, p := range delivery.Audience {
		if !audSet[p] {
			audSet[p] = true
			if _, err := tx.Exec(`INSERT OR IGNORE INTO chunk_audience (participant, chunk) VALUES (?, ?)`, p, openN); err != nil {
				return err
			}
		}
	}
	nextAud := make([]string, 0, len(audSet))
	for a := range audSet {
		nextAud = append(nextAud, a)
	}
	sort.Strings(nextAud)
	ids = append(ids, delivery.ID)
	idsOut, _ := json.Marshal(ids)
	audOut, _ := json.Marshal(nextAud)
	var placeVal any
	if place != "" {
		placeVal = place
	}
	_, err = tx.Exec(
		`UPDATE chunks SET last_sequence = ?, last_at = ?, lines = ?, tokens = ?,
		 place = coalesce(place, ?), ids = ?, audience = ?, words = ? WHERE n = ?`,
		delivery.Sequence, delivery.Timestamp, openLines+1, openTokens+cost,
		placeVal, string(idsOut), string(audOut), openWords+"\n"+DeliveryChunkLine(delivery), openN,
	)
	return err
}

func (s *MessageStore) Lookup(id string) (*MessageDelivery, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var seq, ts int64
	var sender, senderName, chatID, body string
	var settled int
	err := s.db.QueryRow(
		`SELECT m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM messages m JOIN chats c ON c.n = m.chat WHERE m.id = ?`, id,
	).Scan(&seq, &sender, &senderName, &chatID, &ts, &settled, &body)
	if err != nil {
		return nil, false
	}
	d := decodeDelivery(id, seq, sender, senderName, chatID, ts, settled, body)
	return &d, true
}

func (s *MessageStore) Register(id string, delivery MessageDelivery, placeID string, assertCurrent func() error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if assertCurrent != nil {
		if err := assertCurrent(); err != nil {
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	body, settled := encodeDelivery(delivery)
	settledInt := 0
	if settled {
		settledInt = 1
	}
	var existingN, chat, msgSeq int64
	err = tx.QueryRow(`SELECT n, chat, sequence FROM messages WHERE id = ?`, id).Scan(&existingN, &chat, &msgSeq)
	if err == nil {
		if _, err := tx.Exec(`UPDATE messages SET settled = ?, body = ? WHERE n = ?`, settledInt, body, existingN); err != nil {
			return err
		}
	} else if err == sql.ErrNoRows {
		var ok bool
		chat, ok = s.chatNumber(tx, delivery.ChatID)
		if !ok {
			if err := tx.QueryRow(`INSERT INTO chats (chat_id) VALUES (?) RETURNING n`, delivery.ChatID).Scan(&chat); err != nil {
				return err
			}
		}
		msgSeq = delivery.Sequence
		if err := tx.QueryRow(
			`INSERT INTO messages (id, sequence, chat, sender, sender_name, timestamp, created_at, settled, body)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING n`,
			id, msgSeq, chat, delivery.Sender, delivery.SenderName,
			delivery.Timestamp, s.now(), settledInt, body,
		).Scan(&existingN); err != nil {
			return err
		}
		heard := HeardAsParams(delivery.Params)
		if _, err := tx.Exec(`INSERT INTO message_text (rowid, words) VALUES (?, ?)`, existingN, heard); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO message_spellings (rowid, words) VALUES (?, ?)`, existingN, heard); err != nil {
			return err
		}
		seen := make(map[string]bool)
		for _, p := range delivery.Audience {
			if seen[p] {
				continue
			}
			seen[p] = true
			own := 0
			if p == delivery.Sender {
				own = 1
			}
			if _, err := tx.Exec(
				`INSERT OR IGNORE INTO received (participant, chat, sequence, n, own, timestamp) VALUES (?, ?, ?, ?, ?, ?)`,
				p, chat, msgSeq, existingN, own, delivery.Timestamp,
			); err != nil {
				return err
			}
		}
		if err := s.chunkMessageTx(tx, chat, delivery, placeID); err != nil {
			return err
		}
	} else {
		return err
	}

	if _, err := tx.Exec(`DELETE FROM unread WHERE n = ?`, existingN); err != nil {
		return err
	}
	for _, agentID := range UnreadBy(delivery) {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO unread (agent_id, chat, sequence, n) VALUES (?, ?, ?, ?)`, agentID, chat, msgSeq, existingN); err != nil {
			return err
		}
	}
	if settled {
		if _, err := tx.Exec(`DELETE FROM unsettled WHERE n = ?`, existingN); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(`INSERT OR IGNORE INTO unsettled (n) VALUES (?)`, existingN); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *MessageStore) LastSequence() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	_ = s.db.QueryRow(`SELECT coalesce(max(sequence), 0) FROM messages`).Scan(&n)
	return n
}

// Since returns the next `limit` messages accepted after `sequence`, oldest first.
func (s *MessageStore) Since(sequence int64, limit int) []MessageDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit <= 0 {
		return nil
	}
	rows, err := s.db.Query(
		`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM messages m JOIN chats c ON c.n = m.chat
		 WHERE m.sequence > ? ORDER BY m.sequence, m.id LIMIT ?`,
		sequence, limit,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanDeliveries(rows)
}

func (s *MessageStore) Unsettled() []MessageDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM unsettled u JOIN messages m ON m.n = u.n JOIN chats c ON c.n = m.chat
		 ORDER BY m.sequence, m.id`,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanDeliveries(rows)
}

func scanDeliveries(rows *sql.Rows) []MessageDelivery {
	var out []MessageDelivery
	for rows.Next() {
		var id, sender, senderName, chatID, body string
		var seq, ts int64
		var settled int
		if err := rows.Scan(&id, &seq, &sender, &senderName, &chatID, &ts, &settled, &body); err == nil {
			out = append(out, decodeDelivery(id, seq, sender, senderName, chatID, ts, settled, body))
		}
	}
	return out
}

func scanStoredDeliveries(rows *sql.Rows) []StoredDelivery {
	var out []StoredDelivery
	for rows.Next() {
		var id, sender, senderName, chatID, body string
		var seq, ts, createdAt int64
		var settled int
		if err := rows.Scan(&id, &seq, &sender, &senderName, &chatID, &ts, &createdAt, &settled, &body); err == nil {
			out = append(out, StoredDelivery{
				Value:     decodeDelivery(id, seq, sender, senderName, chatID, ts, settled, body),
				CreatedAt: createdAt,
			})
		}
	}
	return out
}

func scanChunkRow(sc interface{ Scan(...any) error }) (Chunk, error) {
	var c Chunk
	var place, closed sql.NullString
	var idsRaw, audRaw string
	err := sc.Scan(&c.N, &c.ChatID, &c.FirstSequence, &c.LastSequence, &c.FirstAt, &c.LastAt, &c.Lines, &c.Medium, &place, &closed, &idsRaw, &audRaw)
	if err != nil {
		return Chunk{}, err
	}
	if place.Valid {
		c.Place = place.String
	}
	if closed.Valid {
		c.Closed = closed.String
	}
	_ = json.Unmarshal([]byte(idsRaw), &c.IDs)
	_ = json.Unmarshal([]byte(audRaw), &c.Audience)
	return c, nil
}

const chunkSelectCols = `k.n, c.chat_id, k.first_sequence, k.last_sequence, k.first_at, k.last_at, k.lines, k.medium, k.place, k.closed, k.ids, k.audience`

func (s *MessageStore) Conversation(participant, chatID string, from *int64) ConversationState {
	s.mu.Lock()
	defer s.mu.Unlock()
	state := ConversationState{UnansweredBy: make(map[string]int)}
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return state
	}
	var ownSeq, ownTS int64
	since := int64(math.MinInt64)
	if err := s.db.QueryRow(
		`SELECT sequence, timestamp FROM received WHERE participant = ? AND chat = ? AND own = 1 ORDER BY sequence DESC LIMIT 1`,
		participant, chat,
	).Scan(&ownSeq, &ownTS); err == nil {
		t := ownTS
		state.LastSpokeAt = &t
		since = ownSeq
	}
	var unanswered int
	var wait sql.NullInt64
	_ = s.db.QueryRow(
		`SELECT count(*), (SELECT timestamp FROM received WHERE participant = ?1 AND chat = ?2 AND sequence > ?3 ORDER BY sequence LIMIT 1)
		 FROM received WHERE participant = ?1 AND chat = ?2 AND sequence > ?3`,
		participant, chat, since,
	).Scan(&unanswered, &wait)
	state.Unanswered = unanswered
	if wait.Valid {
		t := wait.Int64
		state.WaitingSince = &t
	}
	rows, err := s.db.Query(
		`SELECT m.sender, count(*) FROM received r JOIN messages m ON m.n = r.n
		 WHERE r.participant = ? AND r.chat = ? AND r.sequence > ? GROUP BY m.sender`,
		participant, chat, since,
	)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var sender string
			var cnt int
			if err := rows.Scan(&sender, &cnt); err == nil {
				state.UnansweredBy[sender] = cnt
			}
		}
	}
	if from != nil {
		var rm ReceivedMessage
		if err := s.db.QueryRow(
			`SELECT m.id, m.sender, m.sender_name, r.timestamp FROM received r JOIN messages m ON m.n = r.n
			 WHERE r.participant = ? AND r.chat = ? AND r.sequence > ? AND r.timestamp >= ?
			 AND NOT EXISTS (SELECT 1 FROM unread u WHERE u.agent_id = r.participant AND u.chat = r.chat AND u.sequence = r.sequence AND u.n = r.n)
			 ORDER BY r.sequence DESC LIMIT 1`,
			participant, chat, since, *from,
		).Scan(&rm.ID, &rm.Sender, &rm.SenderName, &rm.Timestamp); err == nil {
			state.LastRead = &rm
		}
	}
	return state
}

func (s *MessageStore) Exchange(participant, chatID string, gapMS int64) *TextExchange {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return nil
	}
	rows, err := s.db.Query(`SELECT own, timestamp FROM received WHERE participant = ? AND chat = ? ORDER BY sequence DESC`, participant, chat)
	if err != nil {
		return nil
	}
	defer rows.Close()
	hasLatest := false
	var latest, first int64
	var messages int
	var answered, heard bool
	for rows.Next() {
		var own int
		var ts int64
		if err := rows.Scan(&own, &ts); err != nil {
			continue
		}
		if !hasLatest {
			latest = ts
			hasLatest = true
		} else if first-ts > gapMS {
			break
		}
		first = ts
		messages++
		if own == 1 {
			answered = true
		} else {
			heard = true
		}
	}
	if !hasLatest {
		return nil
	}
	return &TextExchange{
		Messages: messages,
		Minutes:  int(math.Round(float64(latest-first) / 60_000.0)),
		Answered: answered,
		Heard:    heard,
	}
}

func (s *MessageStore) UnansweredBursts(participant, chatID string, gapMS int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return 0
	}
	rows, err := s.db.Query(`SELECT own, timestamp FROM received WHERE participant = ? AND chat = ? ORDER BY sequence DESC`, participant, chat)
	if err != nil {
		return 0
	}
	defer rows.Close()
	bursts := 0
	hasLater := false
	var later int64
	for rows.Next() {
		var own int
		var ts int64
		if err := rows.Scan(&own, &ts); err != nil {
			continue
		}
		if own != 1 {
			break
		}
		if !hasLater || later-ts > gapMS {
			bursts++
		}
		later = ts
		hasLater = true
	}
	return bursts
}

func (s *MessageStore) Page(chatID, participant string, before *int64, limit int) DeliveryHistoryPage {
	if limit <= 0 {
		return DeliveryHistoryPage{Messages: []StoredDelivery{}, HasMore: false}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return DeliveryHistoryPage{Messages: []StoredDelivery{}, HasMore: false}
	}
	below := int64(math.MaxInt64)
	if before != nil {
		below = *before
	}
	var rows *sql.Rows
	var err error
	if participant == "" {
		rows, err = s.db.Query(
			`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.created_at, m.settled, m.body
			 FROM messages m JOIN chats c ON c.n = m.chat
			 WHERE m.chat = ? AND m.sequence < ? ORDER BY m.sequence DESC, m.id DESC LIMIT ?`,
			chat, below, limit+1,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.created_at, m.settled, m.body
			 FROM received r JOIN messages m ON m.n = r.n JOIN chats c ON c.n = m.chat
			 WHERE r.participant = ? AND r.chat = ? AND r.sequence < ? ORDER BY r.sequence DESC, m.id DESC LIMIT ?`,
			participant, chat, below, limit+1,
		)
	}
	if err != nil {
		return DeliveryHistoryPage{}
	}
	defer rows.Close()
	all := scanStoredDeliveries(rows)
	hasMore := len(all) > limit
	if hasMore {
		all = all[:limit]
	}
	for i, j := 0, len(all)-1; i < j; i, j = i+1, j-1 {
		all[i], all[j] = all[j], all[i]
	}
	return DeliveryHistoryPage{Messages: all, HasMore: hasMore}
}

func (s *MessageStore) Latest(chatID, participant string) (*StoredDelivery, bool) {
	p := s.Page(chatID, participant, nil, 1)
	if len(p.Messages) == 0 {
		return nil, false
	}
	return &p.Messages[0], true
}

// ListChatIDs returns all persisted chat IDs in schema v4 `chats`.
func (s *MessageStore) ListChatIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT chat_id FROM chats ORDER BY n`)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var chatID string
		if err := rows.Scan(&chatID); err == nil && chatID != "" {
			out = append(out, chatID)
		}
	}
	return out
}

func (s *MessageStore) AudienceOf(chatID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return nil
	}
	rows, err := s.db.Query(`SELECT DISTINCT participant FROM received WHERE chat = ? ORDER BY participant`, chat)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func (s *MessageStore) Log(w LogWindow) []MessageDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	var conds, rConds []string
	var args []any
	if w.Before != nil {
		conds = append(conds, "m.timestamp < ?")
		args = append(args, *w.Before)
	}
	if w.After != nil {
		conds = append(conds, "m.timestamp > ?")
		args = append(args, *w.After)
	}
	appendRecWindow := func() {
		rConds = nil
		if w.Before != nil {
			rConds = append(rConds, "r.timestamp < ?")
			args = append(args, *w.Before)
		}
		if w.After != nil {
			rConds = append(rConds, "r.timestamp > ?")
			args = append(args, *w.After)
		}
	}
	if w.Actors != nil {
		aj, _ := json.Marshal(w.Actors)
		args = append(args, string(aj), string(aj))
		recExtra := ""
		appendRecWindow()
		if len(rConds) > 0 {
			recExtra = " AND " + strings.Join(rConds, " AND ")
		}
		conds = append(conds, fmt.Sprintf(
			`(m.sender IN (SELECT value FROM json_each(?)) OR m.n IN (SELECT r.n FROM received r WHERE r.participant IN (SELECT value FROM json_each(?))%s))`,
			recExtra,
		))
	}
	if len(w.Without) > 0 {
		wj, _ := json.Marshal(w.Without)
		args = append(args, string(wj), string(wj))
		recExtra := ""
		appendRecWindow()
		if len(rConds) > 0 {
			recExtra = " AND " + strings.Join(rConds, " AND ")
		}
		conds = append(conds, fmt.Sprintf(
			`m.sender NOT IN (SELECT value FROM json_each(?)) AND m.n NOT IN (SELECT r.n FROM received r WHERE r.participant IN (SELECT value FROM json_each(?))%s)`,
			recExtra,
		))
	}
	if w.Said == "spoken" || w.Said == "texted" {
		// `+` preserves the timestamp index (matching kazusa-ref `message-database.ts:1522-1526`, #293).
		op := "IN"
		if w.Said == "texted" {
			op = "NOT IN"
		}
		conds = append(conds, fmt.Sprintf(`+m.chat %s (SELECT n FROM chats WHERE chat_id GLOB 'huddle:*')`, op))
	}
	where := "1=1"
	if len(conds) > 0 {
		where = strings.Join(conds, " AND ")
	}
	skip := w.Limit - 1
	if skip < 0 {
		skip = 0
	}
	var floor sql.NullInt64
	_ = s.db.QueryRow(
		fmt.Sprintf(`SELECT m.timestamp FROM messages m WHERE %s ORDER BY m.timestamp DESC LIMIT 1 OFFSET ?`, where),
		append(append([]any(nil), args...), skip)...,
	).Scan(&floor)
	finalWhere := where
	if floor.Valid {
		finalWhere += fmt.Sprintf(" AND m.timestamp >= %d", floor.Int64)
	}
	rows, err := s.db.Query(
		fmt.Sprintf(`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM messages m JOIN chats c ON c.n = m.chat WHERE %s ORDER BY m.timestamp DESC, m.sequence DESC`, finalWhere),
		args...,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanDeliveries(rows)
}

func (s *MessageStore) VoicedAt(sender string, since int64) []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(`SELECT timestamp FROM messages WHERE sender = ? AND timestamp >= ? AND json_extract(body, '$.params.type') = 'voice'`, sender, since)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var ts int64
		if err := rows.Scan(&ts); err == nil {
			out = append(out, ts)
		}
	}
	return out
}

func (s *MessageStore) SentSince(sender, chatID string, since int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return 0
	}
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM messages WHERE sender = ? AND timestamp >= ? AND +chat = ?`, sender, since, chat).Scan(&n)
	return n
}

// LinesUpTo counts messages in chatID up to and including sequence (`message-database.ts:144`, #280).
func (s *MessageStore) LinesUpTo(chatID string, sequence int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return 0
	}
	var n int
	_ = s.db.QueryRow(`SELECT count(*) FROM messages WHERE chat = ? AND sequence <= ?`, chat, sequence).Scan(&n)
	return n
}

func (s *MessageStore) SharedSince(participant string, since int64, prefix string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT c.chat_id FROM (SELECT chat, max(sequence) AS last FROM received WHERE participant = ?1 AND timestamp >= ?2 GROUP BY chat) r
		 JOIN chats c ON c.n = r.chat
		 WHERE substr(c.chat_id, 1, length(?3)) = ?3
		 AND EXISTS (SELECT 1 FROM received o WHERE o.chat = r.chat AND o.timestamp >= ?2 AND (o.participant < ?1 OR o.participant > ?1))
		 ORDER BY r.last DESC`,
		participant, since, prefix,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			out = append(out, id)
		}
	}
	return out
}

func (s *MessageStore) CompanyOf(participant string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT DISTINCT o.value FROM chunk_audience a JOIN chunks k ON k.n = a.chunk, json_each(k.audience) o
		 WHERE a.participant = ?1 AND o.value <> ?1`,
		participant,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			out = append(out, id)
		}
	}
	return out
}

func (s *MessageStore) LastName(sender string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var name string
	if err := s.db.QueryRow(`SELECT sender_name FROM messages WHERE sender = ? ORDER BY timestamp DESC LIMIT 1`, sender).Scan(&name); err != nil {
		return "", false
	}
	return name, true
}

// VisitorNamed returns the visitor (`guest:<id>`) who wrote to `participant` under `name` last,
// or whose id matches `name`, with the name they last used.
func (s *MessageStore) VisitorNamed(participant, name string) (memory.Speaker, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`WITH RECURSIVE visitor(id) AS (
			SELECT min(sender) FROM messages
				WHERE sender >= 'guest:' AND sender < 'guest;'
			UNION ALL
			SELECT (SELECT min(sender) FROM messages
				WHERE sender > visitor.id AND sender < 'guest;')
			FROM visitor WHERE visitor.id IS NOT NULL)
		 SELECT m.sender AS id, m.sender_name AS name
		 FROM visitor JOIN messages m ON m.n = (
			SELECT n FROM messages WHERE sender = visitor.id
			ORDER BY timestamp DESC LIMIT 1)
		 WHERE m.sender = ?1
			OR (m.sender_name = ?1 COLLATE NOCASE AND ?1 NOT LIKE 'guest:%')`,
		name,
	)
	if err != nil {
		return memory.Speaker{}, false
	}
	var candidates []memory.Speaker
	for rows.Next() {
		var sp memory.Speaker
		if err := rows.Scan(&sp.ID, &sp.Name); err == nil {
			candidates = append(candidates, sp)
		}
	}
	rows.Close()

	var best memory.Speaker
	bestN := int64(-1)
	for _, v := range candidates {
		var n int64
		err := s.db.QueryRow(
			`SELECT m.n FROM messages m CROSS JOIN received r
			 WHERE m.sender = ?1 AND r.participant = ?2 AND r.chat = m.chat
				AND r.sequence = m.sequence AND r.n = m.n
			 ORDER BY m.timestamp DESC LIMIT 1`,
			v.ID, participant,
		).Scan(&n)
		if err == nil && n > bestN {
			bestN = n
			best = v
		}
	}
	if bestN < 0 {
		return memory.Speaker{}, false
	}
	return best, true
}

func (s *MessageStore) Together(one, other, chatID string, since int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return false
	}
	var hit int
	err := s.db.QueryRow(
		`SELECT 1 FROM received r JOIN received o ON o.participant = ? AND o.chat = r.chat AND o.sequence = r.sequence AND o.n = r.n
		 WHERE r.participant = ? AND r.chat = ? AND r.timestamp >= ? LIMIT 1`,
		other, one, chat, since,
	).Scan(&hit)
	return err == nil
}

func (s *MessageStore) UnreadFrom(agentID, chatID string) []MessageDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return nil
	}
	var minSeq sql.NullInt64
	_ = s.db.QueryRow(`SELECT min(sequence) FROM unread WHERE agent_id = ? AND chat = ?`, agentID, chat).Scan(&minSeq)
	if !minSeq.Valid {
		return nil
	}
	rows, err := s.db.Query(
		`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM received r JOIN messages m ON m.n = r.n JOIN chats c ON c.n = m.chat
		 WHERE r.participant = ? AND r.chat = ? AND r.sequence >= ? ORDER BY r.sequence, m.id`,
		agentID, chat, minSeq.Int64,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanDeliveries(rows)
}

func (s *MessageStore) Spell(text string) memory.SpelledQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.speller.Spell(text, memory.SearchWords(text))
}

func hideIDsJSON(h *HiddenLines) string {
	if h == nil || len(h.IDs) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(h.IDs)
	return string(b)
}

type scoredMessageRow struct {
	n    int64
	msg  MessageDelivery
	rank float64
}

func (s *MessageStore) Find(participant string, match string, spelled *memory.SpelledQuery, within SearchWithin) []FoundMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	var tiers []memory.Tier
	if spelled != nil {
		tiers = spelled.Tiers
	} else if match != "" {
		tiers = []memory.Tier{{Match: match, Weight: 1}}
	}
	if len(tiers) == 0 {
		return nil
	}
	since := int64(math.MinInt64)
	if within.Since != nil {
		since = *within.Since
	}
	var sendersJSON any
	if len(within.Senders) > 0 {
		b, _ := json.Marshal(within.Senders)
		sendersJSON = string(b)
	}
	unchunked := 0
	if within.Unchunked {
		unchunked = 1
	}
	hideJSON := hideIDsJSON(within.Hidden)
	weighted := make([]memory.WeightedRows[scoredMessageRow], 0, len(tiers))
	for _, t := range tiers {
		rows, err := s.db.Query(
			`SELECT m.n, m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body, bm25(message_text) AS rank
			 FROM message_text JOIN messages m ON m.n = message_text.rowid JOIN chats c ON c.n = m.chat
			 JOIN received r ON r.participant = ?1 AND r.chat = m.chat AND r.sequence = m.sequence AND r.n = m.n
			 WHERE NOT EXISTS (SELECT 1 FROM unread u WHERE u.agent_id = ?1 AND u.chat = m.chat AND u.sequence = m.sequence AND u.n = m.n)
			   AND message_text MATCH ?2
			   AND (?3 IS NULL OR m.sender IN (SELECT value FROM json_each(?3)))
			   AND m.id NOT IN (SELECT value FROM json_each(?4))
			   AND m.timestamp >= ?5
			   AND (?6 = 0 OR NOT EXISTS (SELECT 1 FROM chunks k WHERE k.chat = m.chat AND k.closed IS NOT NULL AND k.last_sequence >= m.sequence AND k.first_sequence <= m.sequence))
			 ORDER BY rank LIMIT ?7`,
			participant, t.Match, sendersJSON, hideJSON, since, unchunked, within.Limit,
		)
		if err != nil {
			continue
		}
		var list []scoredMessageRow
		for rows.Next() {
			var n, seq, ts int64
			var id, sender, senderName, chatID, body string
			var settled int
			var rank float64
			if err := rows.Scan(&n, &id, &seq, &sender, &senderName, &chatID, &ts, &settled, &body, &rank); err == nil {
				list = append(list, scoredMessageRow{
					n:    n,
					msg:  decodeDelivery(id, seq, sender, senderName, chatID, ts, settled, body),
					rank: rank,
				})
			}
		}
		_ = rows.Close()
		weighted = append(weighted, memory.WeightedRows[scoredMessageRow]{Weight: t.Weight, Rows: list})
	}
	merged := memory.MergeTiers(weighted, func(r scoredMessageRow) int64 { return r.n }, func(r scoredMessageRow) float64 { return -r.rank })
	if within.Limit < 0 {
		within.Limit = 0
	}
	if len(merged) > within.Limit {
		merged = merged[:within.Limit]
	}
	out := make([]FoundMessage, len(merged))
	for i, m := range merged {
		out[i] = FoundMessage{Message: m.Row.msg, Score: m.Score}
	}
	return out
}

func (s *MessageStore) SentBy(participant string, senders []string, within SearchWithin) []MessageDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(senders) == 0 {
		return nil
	}
	since := int64(math.MinInt64)
	if within.Since != nil {
		since = *within.Since
	}
	sj, _ := json.Marshal(senders)
	rows, err := s.db.Query(
		`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM messages m JOIN chats c ON c.n = m.chat
		 JOIN received r ON r.participant = ?1 AND r.chat = m.chat AND r.sequence = m.sequence AND r.n = m.n
		 WHERE NOT EXISTS (SELECT 1 FROM unread u WHERE u.agent_id = ?1 AND u.chat = m.chat AND u.sequence = m.sequence AND u.n = m.n)
		   AND m.sender IN (SELECT value FROM json_each(?2))
		   AND m.id NOT IN (SELECT value FROM json_each(?3))
		   AND m.timestamp >= ?4
		 ORDER BY m.timestamp DESC, m.sequence DESC LIMIT ?5`,
		participant, string(sj), hideIDsJSON(within.Hidden), since, within.Limit,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanDeliveries(rows)
}

func (s *MessageStore) Around(participant, id, chatID string, sequence int64, limit int) Neighbours {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return Neighbours{}
	}
	beforeRows, err1 := s.db.Query(
		`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM messages m JOIN chats c ON c.n = m.chat
		 JOIN received r ON r.participant = ?1 AND r.chat = m.chat AND r.sequence = m.sequence AND r.n = m.n
		 WHERE NOT EXISTS (SELECT 1 FROM unread u WHERE u.agent_id = ?1 AND u.chat = m.chat AND u.sequence = m.sequence AND u.n = m.n)
		   AND m.chat = ?2 AND (m.sequence < ?3 OR (m.sequence = ?3 AND m.id < ?4))
		 ORDER BY m.sequence DESC, m.id DESC LIMIT ?5`,
		participant, chat, sequence, id, limit,
	)
	var before, after []MessageDelivery
	if err1 == nil {
		before = scanDeliveries(beforeRows)
		_ = beforeRows.Close()
	}
	afterRows, err2 := s.db.Query(
		`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM messages m JOIN chats c ON c.n = m.chat
		 JOIN received r ON r.participant = ?1 AND r.chat = m.chat AND r.sequence = m.sequence AND r.n = m.n
		 WHERE NOT EXISTS (SELECT 1 FROM unread u WHERE u.agent_id = ?1 AND u.chat = m.chat AND u.sequence = m.sequence AND u.n = m.n)
		   AND m.chat = ?2 AND (m.sequence > ?3 OR (m.sequence = ?3 AND m.id > ?4))
		 ORDER BY m.sequence, m.id LIMIT ?5`,
		participant, chat, sequence, id, limit,
	)
	if err2 == nil {
		after = scanDeliveries(afterRows)
		_ = afterRows.Close()
	}
	return Neighbours{Before: before, After: after}
}

func (s *MessageStore) CloseQuiet(at int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.db.Query(
		`SELECT n, words, ids FROM chunks WHERE closed IS NULL AND last_at < ?1 - (CASE medium WHEN 'in person' THEN ?2 ELSE ?3 END)`,
		at, s.silenceInPerson, s.silenceText,
	)
	if err != nil {
		return 0
	}
	type quietItem struct {
		n     int64
		words string
		ids   string
	}
	var quiet []quietItem
	for rows.Next() {
		var q quietItem
		if err := rows.Scan(&q.n, &q.words, &q.ids); err == nil {
			quiet = append(quiet, q)
		}
	}
	_ = rows.Close()
	if len(quiet) == 0 {
		return 0
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0
	}
	for _, q := range quiet {
		if err := s.closeChunkTx(tx, q.n, q.words, q.ids, "silence"); err != nil {
			_ = tx.Rollback()
			return 0
		}
	}
	if err := tx.Commit(); err != nil {
		return 0
	}
	return len(quiet)
}

func (s *MessageStore) LastClosed(chatID string) (*Chunk, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return nil, false
	}
	c, err := scanChunkRow(s.db.QueryRow(
		`SELECT `+chunkSelectCols+` FROM chunks k JOIN chats c ON c.n = k.chat WHERE k.chat = ? AND k.closed IS NOT NULL ORDER BY k.last_sequence DESC LIMIT 1`,
		chat,
	))
	if err != nil {
		return nil, false
	}
	return &c, true
}

func (s *MessageStore) ChunkBefore(chatID string, firstSequence int64) (*Chunk, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return nil, false
	}
	c, err := scanChunkRow(s.db.QueryRow(
		`SELECT `+chunkSelectCols+` FROM chunks k JOIN chats c ON c.n = k.chat WHERE k.chat = ? AND k.closed IS NOT NULL AND k.first_sequence < ? ORDER BY k.first_sequence DESC LIMIT 1`,
		chat, firstSequence,
	))
	if err != nil {
		return nil, false
	}
	return &c, true
}

func (s *MessageStore) ConversationOf(chatID string, firstSequence int64) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return -1
	}
	var seq int64
	if err := s.db.QueryRow(
		`SELECT first_sequence FROM chunks WHERE chat = ? AND closed IS NOT NULL AND closed <> 'size' AND first_sequence < ? ORDER BY first_sequence DESC LIMIT 1`,
		chat, firstSequence,
	).Scan(&seq); err != nil {
		return -1
	}
	return seq
}

func (s *MessageStore) ChunkAfter(chatID string, firstSequence int64) (*Chunk, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return nil, false
	}
	c, err := scanChunkRow(s.db.QueryRow(
		`SELECT `+chunkSelectCols+` FROM chunks k JOIN chats c ON c.n = k.chat WHERE k.chat = ? AND k.closed IS NOT NULL AND k.first_sequence > ? ORDER BY k.first_sequence LIMIT 1`,
		chat, firstSequence,
	))
	if err != nil {
		return nil, false
	}
	return &c, true
}

func (s *MessageStore) ChunkHolding(chatID string, sequence int64, includeOpen bool) (*Chunk, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return nil, false
	}
	if includeOpen {
		c, err := scanChunkRow(s.db.QueryRow(
			`SELECT `+chunkSelectCols+` FROM chunks k JOIN chats c ON c.n = k.chat
			 WHERE k.chat = ?1 AND k.closed IS NULL AND k.last_sequence >= ?2 AND k.first_sequence <= ?2
			 ORDER BY k.last_sequence DESC LIMIT 1`,
			chat, sequence,
		))
		if err == nil {
			return &c, true
		}
	}
	c, err := scanChunkRow(s.db.QueryRow(
		`SELECT `+chunkSelectCols+` FROM chunks k JOIN chats c ON c.n = k.chat
		 WHERE k.chat = ?1 AND k.closed IS NOT NULL AND k.last_sequence >= ?2 AND k.first_sequence <= ?2
		 ORDER BY k.last_sequence DESC LIMIT 1`,
		chat, sequence,
	))
	if err != nil {
		return nil, false
	}
	return &c, true
}

// ChunksOver returns every chunk covering any part of [from, to] in chatID, including the open chunk.
func (s *MessageStore) ChunksOver(chatID string, from, to int64) []Chunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chatID)
	if !ok {
		return nil
	}
	var out []Chunk
	closedRows, err := s.db.Query(
		`SELECT `+chunkSelectCols+` FROM chunks k JOIN chats c ON c.n = k.chat
		 WHERE k.chat = ?1 AND k.closed IS NOT NULL
			AND k.last_sequence BETWEEN ?2 AND ifnull(
				(SELECT max(last_sequence) FROM (
					SELECT last_sequence FROM chunks
					WHERE chat = ?1 AND closed IS NOT NULL AND last_sequence >= ?3
					ORDER BY last_sequence LIMIT ?4)),
				?3)
			AND k.first_sequence <= ?3
		 ORDER BY k.last_sequence`,
		chat, from, to, ChunkOverlap+1,
	)
	if err == nil {
		for closedRows.Next() {
			if c, err := scanChunkRow(closedRows); err == nil {
				out = append(out, c)
			}
		}
		closedRows.Close()
	}
	openRows, err := s.db.Query(
		`SELECT `+chunkSelectCols+` FROM chunks k JOIN chats c ON c.n = k.chat
		 WHERE k.chat = ?1 AND k.closed IS NULL
			AND k.last_sequence >= ?2 AND k.first_sequence <= ?3`,
		chat, from, to,
	)
	if err == nil {
		for openRows.Next() {
			if c, err := scanChunkRow(openRows); err == nil {
				out = append(out, c)
			}
		}
		openRows.Close()
	}
	return out
}

const halfHeardSQL = `2 * (SELECT count(*) FROM received r
	WHERE r.participant = ?1 AND r.chat = k.chat AND r.sequence BETWEEN k.first_sequence AND k.last_sequence
	AND NOT EXISTS (SELECT 1 FROM unread u WHERE u.agent_id = ?1 AND u.chat = r.chat AND u.sequence = r.sequence AND u.n = r.n)) >= k.lines`

type scoredChunkRow struct {
	chunk Chunk
	rank  float64
}

func (s *MessageStore) FindChunks(participant string, match string, spelled *memory.SpelledQuery, within ChunkWithin) []FoundChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	var tiers []memory.Tier
	if spelled != nil {
		tiers = spelled.Tiers
	} else if match != "" {
		tiers = []memory.Tier{{Match: match, Weight: 1}}
	}
	if len(tiers) == 0 {
		return nil
	}
	since := int64(math.MinInt64)
	if within.Since != nil {
		since = *within.Since
	}
	var noVec any
	if within.WithoutVector != "" {
		noVec = within.WithoutVector
	}
	hideJSON := hideIDsJSON(within.Hidden)
	weighted := make([]memory.WeightedRows[scoredChunkRow], 0, len(tiers))
	for _, t := range tiers {
		rows, err := s.db.Query(
			`SELECT `+chunkSelectCols+`, bm25(chunk_text) AS rank
			 FROM chunk_text JOIN chunks k ON k.n = chunk_text.rowid
			 JOIN chats c ON c.n = k.chat
			 JOIN chunk_audience a ON a.participant = ?1 AND a.chunk = k.n
			 WHERE chunk_text MATCH ?2 AND k.last_at >= ?3 AND `+halfHeardSQL+`
			   AND EXISTS (
			     SELECT 1 FROM received r JOIN messages m ON m.n = r.n
			     WHERE r.participant = ?1 AND r.chat = k.chat AND r.sequence BETWEEN k.first_sequence AND k.last_sequence
			       AND m.id NOT IN (SELECT value FROM json_each(?4))
			       AND NOT EXISTS (SELECT 1 FROM unread u WHERE u.agent_id = ?1 AND u.chat = r.chat AND u.sequence = r.sequence AND u.n = r.n))
			   AND (?5 IS NULL OR NOT EXISTS (SELECT 1 FROM chunk_vectors v WHERE v.hash = k.hash AND v.model = ?5))
			 ORDER BY rank LIMIT ?6`,
			participant, t.Match, since, hideJSON, noVec, within.Limit,
		)
		if err != nil {
			continue
		}
		var list []scoredChunkRow
		for rows.Next() {
			var c Chunk
			var place, closed sql.NullString
			var idsRaw, audRaw string
			var rank float64
			if err := rows.Scan(&c.N, &c.ChatID, &c.FirstSequence, &c.LastSequence, &c.FirstAt, &c.LastAt, &c.Lines, &c.Medium, &place, &closed, &idsRaw, &audRaw, &rank); err == nil {
				if place.Valid {
					c.Place = place.String
				}
				if closed.Valid {
					c.Closed = closed.String
				}
				_ = json.Unmarshal([]byte(idsRaw), &c.IDs)
				_ = json.Unmarshal([]byte(audRaw), &c.Audience)
				list = append(list, scoredChunkRow{chunk: c, rank: rank})
			}
		}
		_ = rows.Close()
		weighted = append(weighted, memory.WeightedRows[scoredChunkRow]{Weight: t.Weight, Rows: list})
	}
	merged := memory.MergeTiers(weighted, func(r scoredChunkRow) int64 { return r.chunk.N }, func(r scoredChunkRow) float64 { return -r.rank })
	if within.Limit < 0 {
		within.Limit = 0
	}
	if len(merged) > within.Limit {
		merged = merged[:within.Limit]
	}
	out := make([]FoundChunk, len(merged))
	for i, m := range merged {
		out[i] = FoundChunk{Chunk: m.Row.chunk, Score: m.Score}
	}
	return out
}

func decodeVecBytes(b []byte) []float32 {
	if len(b)%4 != 0 {
		return nil
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out
}

func (s *MessageStore) NearestChunks(participant, model string, vectors [][]float32, within ChunkWithin) [][]FoundChunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(vectors) == 0 {
		return nil
	}
	since := int64(math.MinInt64)
	if within.Since != nil {
		since = *within.Since
	}
	rows, err := s.db.Query(
		`SELECT `+chunkSelectCols+`, v.vector
		 FROM chunk_audience a JOIN chunks k ON k.n = a.chunk JOIN chats c ON c.n = k.chat
		 JOIN chunk_vectors v ON v.hash = k.hash AND v.model = ?2
		 WHERE a.participant = ?1 AND k.last_at >= ?3 AND `+halfHeardSQL,
		participant, model, since,
	)
	if err != nil {
		return make([][]FoundChunk, len(vectors))
	}
	defer rows.Close()
	type item struct {
		chunk Chunk
		vec   []float32
	}
	var heard []item
	for rows.Next() {
		var c Chunk
		var place, closed sql.NullString
		var idsRaw, audRaw string
		var vecBytes []byte
		if err := rows.Scan(&c.N, &c.ChatID, &c.FirstSequence, &c.LastSequence, &c.FirstAt, &c.LastAt, &c.Lines, &c.Medium, &place, &closed, &idsRaw, &audRaw, &vecBytes); err == nil {
			if place.Valid {
				c.Place = place.String
			}
			if closed.Valid {
				c.Closed = closed.String
			}
			_ = json.Unmarshal([]byte(idsRaw), &c.IDs)
			_ = json.Unmarshal([]byte(audRaw), &c.Audience)
			heard = append(heard, item{chunk: c, vec: decodeVecBytes(vecBytes)})
		}
	}
	out := make([][]FoundChunk, len(vectors))
	for vi, qv := range vectors {
		hits := make([]FoundChunk, len(heard))
		for i, h := range heard {
			hits[i] = FoundChunk{Chunk: h.chunk, Score: Cosine(qv, h.vec)}
		}
		sort.Slice(hits, func(i, j int) bool {
			if hits[i].Score != hits[j].Score {
				return hits[i].Score > hits[j].Score
			}
			return hits[i].Chunk.N < hits[j].Chunk.N
		})
		lim := within.Limit
		if lim < 0 {
			lim = 0
		}
		if len(hits) > lim {
			hits = hits[:lim]
		}
		out[vi] = hits
	}
	return out
}

func (s *MessageStore) ChunksHeard(participant string, since *int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	sv := int64(math.MinInt64)
	if since != nil {
		sv = *since
	}
	var n int
	_ = s.db.QueryRow(
		`SELECT count(*) FROM chunk_audience a JOIN chunks k ON k.n = a.chunk
		 WHERE a.participant = ?1 AND k.closed IS NOT NULL AND k.last_at >= ?2 AND `+halfHeardSQL,
		participant, sv,
	).Scan(&n)
	return n
}

func (s *MessageStore) OpenChunks(participant string, since *int64) []Chunk {
	s.mu.Lock()
	defer s.mu.Unlock()
	sv := int64(math.MinInt64)
	if since != nil {
		sv = *since
	}
	rows, err := s.db.Query(
		`SELECT `+chunkSelectCols+` FROM chunks k JOIN chats c ON c.n = k.chat
		 WHERE k.closed IS NULL AND k.last_at >= ?2 AND `+halfHeardSQL+` ORDER BY k.last_at DESC`,
		participant, sv,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []Chunk
	for rows.Next() {
		if c, err := scanChunkRow(rows); err == nil {
			out = append(out, c)
		}
	}
	return out
}

func (s *MessageStore) ChunkLines(participant string, chunk Chunk) []MessageDelivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	chat, ok := s.chatNumber(s.db, chunk.ChatID)
	if !ok {
		return nil
	}
	rows, err := s.db.Query(
		`SELECT m.id, m.sequence, m.sender, m.sender_name, c.chat_id, m.timestamp, m.settled, m.body
		 FROM messages m JOIN chats c ON c.n = m.chat
		 JOIN received r ON r.participant = ?1 AND r.chat = m.chat AND r.sequence = m.sequence AND r.n = m.n
		 WHERE NOT EXISTS (SELECT 1 FROM unread u WHERE u.agent_id = ?1 AND u.chat = m.chat AND u.sequence = m.sequence AND u.n = m.n)
		   AND m.chat = ?2 AND m.sequence BETWEEN ?3 AND ?4
		 ORDER BY m.sequence, m.id`,
		participant, chat, chunk.FirstSequence, chunk.LastSequence,
	)
	if err != nil {
		return nil
	}
	defer rows.Close()
	return scanDeliveries(rows)
}

func (s *MessageStore) PendingChunks(model string, limit int) PendingChunksResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	var from int64
	_ = s.db.QueryRow(`SELECT through FROM chunk_progress WHERE model = ?`, model).Scan(&from)
	rows, err := s.db.Query(
		`SELECT k.closed_seq, k.hash, k.words, v.hash
		 FROM chunks k LEFT JOIN chunk_vectors v ON v.hash = k.hash AND v.model = ?1
		 WHERE k.closed_seq > ?2 ORDER BY k.closed_seq LIMIT ?3`,
		model, from, limit,
	)
	if err != nil {
		return PendingChunksResult{Through: from}
	}
	defer rows.Close()
	through := from
	seen := make(map[string]bool)
	var texts []PendingChunkItem
	for rows.Next() {
		var cseq int64
		var hash, words string
		var done sql.NullString
		if err := rows.Scan(&cseq, &hash, &words, &done); err == nil {
			through = cseq
			if !done.Valid && !seen[hash] {
				seen[hash] = true
				texts = append(texts, PendingChunkItem{Hash: hash, Text: words})
			}
		}
	}
	return PendingChunksResult{Texts: texts, Through: through}
}

func (s *MessageStore) AddChunkVectors(model string, vectors []ChunkVectorEntry, through int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	at := s.now()
	for _, v := range vectors {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO chunk_vectors (hash, model, vector, created_at) VALUES (?, ?, ?, ?)`,
			v.Hash, model, encodeVec(v.Vector), at,
		); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(
		`INSERT INTO chunk_progress (model, through) VALUES (?, ?) ON CONFLICT (model) DO UPDATE SET through = excluded.through`,
		model, through,
	); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *MessageStore) ChunkIndexState(model string) FullChunkIndexState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var st FullChunkIndexState
	_ = s.db.QueryRow(`SELECT through FROM chunk_progress WHERE model = ?`, model).Scan(&st.EmbeddedThrough)
	_ = s.db.QueryRow(`SELECT coalesce(max(closed_seq), 0) FROM chunks WHERE closed_seq IS NOT NULL`).Scan(&st.Closed)
	var oldest int64
	if err := s.db.QueryRow(`SELECT closed_at FROM chunks WHERE closed_seq > ? ORDER BY closed_seq LIMIT 1`, st.EmbeddedThrough).Scan(&oldest); err == nil {
		st.OldestPendingAt = &oldest
	}
	return st
}
