package memory

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	_ "modernc.org/sqlite"
)

type IndexedHit struct {
	ID      string  `json:"id"`
	Scope   string  `json:"scope"` // "world" or "agent:<id>"
	Name    string  `json:"name"`
	Summary string  `json:"summary"`
	Body    string  `json:"body"`
	Score   float64 `json:"score"`
}

// IndexDB is a pure-Go SQLite + FTS5 wiki index mirroring kazusa-ref `memory/index.ts`.
type IndexDB struct {
	db *sql.DB
}

func OpenIndexDB(dbPath string) (*IndexDB, error) {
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
	schema := `
CREATE TABLE IF NOT EXISTS pages (
	rowid INTEGER PRIMARY KEY AUTOINCREMENT,
	scope TEXT NOT NULL,
	page_id TEXT NOT NULL,
	name TEXT NOT NULL,
	summary TEXT NOT NULL,
	body TEXT NOT NULL,
	UNIQUE(scope, page_id)
);
CREATE VIRTUAL TABLE IF NOT EXISTS pages_fts USING fts5(name, summary, body, content='pages', content_rowid='rowid');
CREATE TRIGGER IF NOT EXISTS pages_ai AFTER INSERT ON pages BEGIN
	INSERT INTO pages_fts(rowid, name, summary, body) VALUES (new.rowid, new.name, new.summary, new.body);
END;
CREATE TRIGGER IF NOT EXISTS pages_ad AFTER DELETE ON pages BEGIN
	INSERT INTO pages_fts(pages_fts, rowid, name, summary, body) VALUES('delete', old.rowid, old.name, old.summary, old.body);
END;
`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &IndexDB{db: db}, nil
}

func (idx *IndexDB) Close() error {
	return idx.db.Close()
}

func (idx *IndexDB) UpsertPage(scope string, p markdown.Page) error {
	var body strings.Builder
	body.WriteString(p.Lead)
	for _, s := range p.Sections {
		body.WriteString("\n\n")
		body.WriteString(s.Title)
		body.WriteString("\n")
		body.WriteString(s.Text)
	}
	if len(p.Notes) > 0 {
		body.WriteString("\n\nNotes")
		for _, n := range p.Notes {
			body.WriteString("\n")
			body.WriteString(n.Text)
		}
	}
	if len(p.History) > 0 {
		body.WriteString("\n\nHistory")
		for _, h := range p.History {
			body.WriteString("\n")
			body.WriteString(h.Text)
		}
	}
	if len(p.OpenThreads) > 0 {
		body.WriteString("\n\nOpen threads")
		for _, t := range p.OpenThreads {
			body.WriteString("\n")
			body.WriteString(t)
		}
	}
	if p.TheyThinkOfMe != "" {
		body.WriteString("\n\nWhat they think of me\n")
		body.WriteString(p.TheyThinkOfMe)
	}
	_, _ = idx.db.Exec(`DELETE FROM pages WHERE scope = ? AND page_id = ?`, scope, p.ID)
	_, err := idx.db.Exec(
		`INSERT INTO pages (scope, page_id, name, summary, body) VALUES (?, ?, ?, ?, ?)`,
		scope, p.ID, p.Name, p.Summary, body.String(),
	)
	return err
}

func (idx *IndexDB) ReindexWikiDir(scope, wikiDir string) (int, error) {
	count := 0
	err := filepath.WalkDir(wikiDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".md") {
			return nil
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return nil
		}
		rel, _ := filepath.Rel(wikiDir, path)
		p := markdown.ParsePage(string(raw), rel)
		if err := idx.UpsertPage(scope, p); err == nil {
			count++
		}
		return nil
	})
	return count, err
}

func (idx *IndexDB) SearchFTS(scope, query string, limit int) ([]IndexedHit, error) {
	if limit <= 0 {
		limit = 8
	}
	clean := `"` + strings.ReplaceAll(strings.TrimSpace(query), `"`, `""`) + `"`
	rows, err := idx.db.Query(
		`SELECT p.page_id, p.scope, p.name, p.summary, p.body, -bm25(pages_fts) AS score
		 FROM pages_fts
		 JOIN pages p ON p.rowid = pages_fts.rowid
		 WHERE pages_fts MATCH ? AND (? = '' OR p.scope = ?)
		 ORDER BY bm25(pages_fts) ASC
		 LIMIT ?`,
		clean, scope, scope, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []IndexedHit
	for rows.Next() {
		var h IndexedHit
		if err := rows.Scan(&h.ID, &h.Scope, &h.Name, &h.Summary, &h.Body, &h.Score); err == nil {
			out = append(out, h)
		}
	}
	return out, rows.Err()
}
