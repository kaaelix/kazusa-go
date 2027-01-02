package memory

import (
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	_ "modernc.org/sqlite"
)

const (
	WorldScope    = "world"
	MemoLimit     = 600
	defaultRefMS  = 1_000
)

// PersonalScope returns `agent:<agentId>`.
func PersonalScope(agentID string) string {
	return "agent:" + agentID
}

// ChunkLayer mirrors `ChunkLayer` ("L0" | "L1" | "L2" | "H").
type ChunkLayer string

const (
	LayerL0 ChunkLayer = "L0"
	LayerL1 ChunkLayer = "L1"
	LayerL2 ChunkLayer = "L2"
	LayerH  ChunkLayer = "H"
)

// PageChunk mirrors one chunk produced by `chunksOf`.
type PageChunk struct {
	Layer ChunkLayer
	Text  string
	Date  string
	News  bool
}

// SearchHit mirrors `SearchHit` in kazusa-ref `memory/index.ts`.
type SearchHit struct {
	Scope  string
	PageID string
	Layer  ChunkLayer
	Text   string
	Score  float64
	Date   string
	News   bool
	Vector []float32
}

var (
	reIndexFile = regexp.MustCompile(`^(?:[A-Z_]+_)?INDEX\.md$`)
)

func splitSectionChunks(text string) []string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []string
	var cur []string
	flush := func() {
		if len(cur) == 0 {
			return
		}
		if t := strings.TrimSpace(strings.Join(cur, "\n")); t != "" {
			out = append(out, t)
		}
		cur = nil
	}
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if (strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "* ")) && len(cur) > 0 {
			flush()
		}
		cur = append(cur, line)
	}
	flush()
	return out
}

func isWikiPageFile(name string) bool {
	return strings.HasSuffix(name, ".md") && !reIndexFile.MatchString(name)
}

func textHashHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// SearchQuery mirrors `searchQuery` in kazusa-ref `memory/index.ts`.
func SearchQuery(text string) string {
	words := SearchWords(text)
	if len(words) == 0 {
		return ""
	}
	parts := make([]string, len(words))
	for i, w := range words {
		parts[i] = `"` + w + `"`
	}
	return strings.Join(parts, " OR ")
}

// ChunksOf mirrors `chunksOf` in kazusa-ref `memory/index.ts`.
func ChunksOf(p markdown.Page) []PageChunk {
	var out []PageChunk
	l0Parts := make([]string, 0, 2+len(p.Aliases))
	l0Parts = append(l0Parts, p.Name)
	l0Parts = append(l0Parts, p.Aliases...)
	l0Parts = append(l0Parts, p.Summary)
	out = append(out, PageChunk{Layer: LayerL0, Text: strings.Join(l0Parts, " · ")})
	if p.Kind == "story" {
		for _, para := range markdown.ParagraphsOf(p.Lead) {
			out = append(out, PageChunk{Layer: LayerL1, Text: para})
		}
	} else if p.Lead != "" {
		out = append(out, PageChunk{Layer: LayerL1, Text: p.Lead})
	}
	for _, sec := range p.Sections {
		if len(sec.KnownBy) > 0 {
			continue
		}
		for _, part := range splitSectionChunks(sec.Text) {
			out = append(out, PageChunk{Layer: LayerL2, Text: sec.Title + ": " + part})
		}
	}
	for _, th := range p.OpenThreads {
		out = append(out, PageChunk{Layer: LayerL2, Text: th})
	}
	if p.TheyThinkOfMe != "" {
		out = append(out, PageChunk{Layer: LayerL1, Text: p.TheyThinkOfMe})
	}
	for _, n := range p.Notes {
		out = append(out, PageChunk{Layer: LayerL2, Text: n.Text})
	}
	for _, h := range p.History {
		out = append(out, PageChunk{Layer: LayerH, Text: h.Text, Date: h.Date, News: h.News})
	}
	return out
}

func isFiniteVec(v []float32) bool {
	if len(v) == 0 {
		return false
	}
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return false
		}
	}
	return true
}

// Unit normalizes `v` to unit length (`unit` in `memory/index.ts`).
func Unit(v []float32, copyVec bool) []float32 {
	var sumSq float64
	for _, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return v
		}
		sumSq += float64(x) * float64(x)
	}
	if sumSq == 0 || math.Abs(sumSq-1) < 1e-6 {
		return v
	}
	out := v
	if copyVec {
		out = append([]float32(nil), v...)
	}
	scale := float32(1.0 / math.Sqrt(sumSq))
	for i := range out {
		out[i] *= scale
	}
	return out
}

// Dot computes the dot product of two equal-length vectors.
func Dot(a, b []float32) float64 {
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

// Cosine computes cosine similarity between two equal-length vectors.
func Cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var d, l, r float64
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		d += fa * fb
		l += fa * fa
		r += fb * fb
	}
	if l == 0 || r == 0 {
		return 0
	}
	return d / math.Sqrt(l*r)
}

func encodeFloat32s(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
	}
	return b
}

func decodeFloat32s(b []byte) ([]float32, bool) {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil, false
	}
	out := make([]float32, len(b)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return out, true
}

// MemoryIndexOptions mirrors `MemoryIndexOptions` in `memory/index.ts`.
type MemoryIndexOptions struct {
	WorldDir          string
	FTSPath           string // optional on-disk SQLite path for FTS5 chunks (reduces RAM vs :memory:)
	VectorsPath       string
	SharedVectorsPath string
	Model             string
	WorkspaceDir      func(agentID string) string
	WorldRefreshMS    int64
	Now               func() int64
}

type knownFile struct {
	mtimeMS int64
	size    int64
	hash    string
	page    markdown.Page
}

type embeddedChunk struct {
	story  bool
	pageID string
	layer  ChunkLayer
	text   string
	date   string
	news   bool
	vector []float32
}

// MemoryIndex is a full Go port of `MemoryIndex` in kazusa-ref `memory/index.ts`.
type MemoryIndex struct {
	mu             sync.Mutex
	db             *sql.DB
	vectorsDB      *sql.DB
	opts           MemoryIndexOptions
	files          map[string]map[string]knownFile
	spelled        map[string]int
	speller        *Speller
	worldModel     *WorldModel
	worldCheckedAt int64
	generation     int
	scopeGen       map[string]int
	vectorGen      int
	model          string
	shippedStamp   string
	vectorByHash   map[string][]float32
	embeddedCache  map[string]struct {
		key    string
		chunks []embeddedChunk
	}
	memo map[string]any
}

func NewMemoryIndex(opts MemoryIndexOptions) (*MemoryIndex, error) {
	ftsDSN := ":memory:"
	if opts.FTSPath != "" {
		if err := os.MkdirAll(filepath.Dir(opts.FTSPath), 0o755); err != nil {
			return nil, err
		}
		ftsDSN = fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-2000)&_pragma=temp_store(FILE)", opts.FTSPath)
	}
	db, err := sql.Open("sqlite", ftsDSN)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(0)
	if opts.FTSPath != "" {
		_, _ = db.Exec(`DROP TABLE IF EXISTS chunks`)
	}
	if _, err := db.Exec(fmt.Sprintf(
		`CREATE VIRTUAL TABLE chunks USING fts5(scope UNINDEXED, page UNINDEXED, layer UNINDEXED, date UNINDEXED, news UNINDEXED, story UNINDEXED, text, tokenize = '%s')`,
		FTSTokenizer,
	)); err != nil {
		_ = db.Close()
		return nil, err
	}
	vecDSN := ":memory:"
	if opts.VectorsPath != "" {
		if err := os.MkdirAll(filepath.Dir(opts.VectorsPath), 0o755); err != nil {
			_ = db.Close()
			return nil, err
		}
		vecDSN = fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", opts.VectorsPath)
	}
	vdb, err := sql.Open("sqlite", vecDSN)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	vdb.SetMaxOpenConns(1)
	vdb.SetMaxIdleConns(1)
	vdb.SetConnMaxIdleTime(0)
	if _, err := vdb.Exec(`CREATE TABLE IF NOT EXISTS vectors (hash TEXT, model TEXT, vector BLOB, PRIMARY KEY (hash, model))`); err != nil {
		_ = db.Close()
		_ = vdb.Close()
		return nil, err
	}
	mi := &MemoryIndex{
		db:           db,
		vectorsDB:    vdb,
		opts:         opts,
		files:        map[string]map[string]knownFile{},
		spelled:      map[string]int{},
		scopeGen:     map[string]int{},
		vectorByHash: map[string][]float32{},
		embeddedCache: map[string]struct {
			key    string
			chunks []embeddedChunk
		}{},
		memo: map[string]any{},
	}
	mi.speller = NewSpeller(SpellerSource{
		Count: func(query string, capN int) int {
			var n int
			_ = mi.db.QueryRow(`SELECT count(*) FROM (SELECT 1 FROM chunks WHERE chunks MATCH ? LIMIT ?)`, query, capN).Scan(&n)
			return n
		},
		Words: func() []VocabTerm {
			out := make([]VocabTerm, 0, len(mi.spelled))
			for t, n := range mi.spelled {
				out = append(out, VocabTerm{Term: t, Texts: n})
			}
			return out
		},
	}, 10*time.Minute)
	mi.UseVectors(opts.Model)
	return mi, nil
}

func (mi *MemoryIndex) Close() error {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	e1 := mi.db.Close()
	e2 := mi.vectorsDB.Close()
	if e1 != nil {
		return e1
	}
	return e2
}

func (mi *MemoryIndex) nowMS() int64 {
	if mi.opts.Now != nil {
		return mi.opts.Now()
	}
	return time.Now().UnixMilli()
}

func (mi *MemoryIndex) changedLocked(scope string) {
	mi.generation++
	mi.scopeGen[scope]++
	if len(mi.memo) >= MemoLimit {
		mi.memo = map[string]any{}
	}
}

func (mi *MemoryIndex) countWordsLocked(p markdown.Page, delta int) {
	for _, ch := range ChunksOf(p) {
		seen := map[string]bool{}
		for _, w := range wordTokenRe.FindAllString(strings.ToLower(ch.Text), -1) {
			if len([]rune(w)) < 3 || seen[w] {
				continue
			}
			seen[w] = true
			n := mi.spelled[w] + delta
			if n > 0 {
				mi.spelled[w] = n
			} else {
				delete(mi.spelled, w)
			}
		}
	}
}

func (mi *MemoryIndex) removeLocked(scope, pageID string) {
	mi.changedLocked(scope)
	_, _ = mi.db.Exec(`DELETE FROM chunks WHERE scope = ? AND page = ?`, scope, pageID)
}

func (mi *MemoryIndex) insertLocked(scope string, p markdown.Page) {
	mi.changedLocked(scope)
	storyFlag := 0
	if p.Kind == "story" {
		storyFlag = 1
	}
	for _, ch := range ChunksOf(p) {
		news := 0
		if ch.News {
			news = 1
		}
		_, _ = mi.db.Exec(
			`INSERT INTO chunks (scope, page, layer, date, news, story, text) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			scope, p.ID, string(ch.Layer), ch.Date, news, storyFlag, ch.Text,
		)
	}
}

func (mi *MemoryIndex) syncLocked(scope, root string) bool {
	known := mi.files[scope]
	if known == nil {
		known = map[string]knownFile{}
		mi.files[scope] = known
	}
	present := map[string]bool{}
	changed := false
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if p != root && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !isWikiPageFile(d.Name()) {
			return nil
		}
		rel, rErr := filepath.Rel(root, p)
		if rErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		present[rel] = true
		info, sErr := d.Info()
		if sErr != nil {
			return nil
		}
		before, had := known[rel]
		if had && before.mtimeMS == info.ModTime().UnixMilli() && before.size == info.Size() {
			return nil
		}
		raw, rdErr := os.ReadFile(p)
		if rdErr != nil {
			return nil
		}
		h := textHashHex(string(raw))
		pg := before.page
		if !had || before.hash != h {
			pg = markdown.ParsePage(string(raw), rel)
		}
		known[rel] = knownFile{mtimeMS: info.ModTime().UnixMilli(), size: info.Size(), hash: h, page: pg}
		if had && before.hash == h {
			return nil
		}
		changed = true
		mi.speller.Forget()
		if had {
			mi.removeLocked(scope, before.page.ID)
			mi.countWordsLocked(before.page, -1)
		}
		mi.insertLocked(scope, pg)
		mi.countWordsLocked(pg, 1)
		return nil
	})
	for rel, gone := range known {
		if present[rel] {
			continue
		}
		delete(known, rel)
		mi.removeLocked(scope, gone.page.ID)
		mi.countWordsLocked(gone.page, -1)
		changed = true
		mi.speller.Forget()
	}
	return changed
}

// World returns the parsed WorldModel, refreshing at most every WorldRefreshMS.
func (mi *MemoryIndex) World() *WorldModel {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	now := mi.nowMS()
	refresh := mi.opts.WorldRefreshMS
	if refresh == 0 {
		refresh = defaultRefMS
	}
	if mi.worldModel == nil || now-mi.worldCheckedAt >= refresh {
		mi.worldCheckedAt = now
		if mi.syncLocked(WorldScope, mi.opts.WorldDir) || mi.worldModel == nil {
			pages := make([]markdown.Page, 0, len(mi.files[WorldScope]))
			for _, kf := range mi.files[WorldScope] {
				pages = append(pages, kf.page)
			}
			mi.worldModel = NewWorldModel(pages)
		}
	}
	return mi.worldModel
}

// InvalidateWorld forces the next World() call to rescan disk.
func (mi *MemoryIndex) InvalidateWorld() {
	mi.mu.Lock()
	mi.worldCheckedAt = 0
	mi.mu.Unlock()
}

// Personal returns a character's personal wiki pages keyed by page ID.
func (mi *MemoryIndex) Personal(agentID string) map[string]markdown.Page {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	scope := PersonalScope(agentID)
	if mi.opts.WorkspaceDir != nil {
		if ws := mi.opts.WorkspaceDir(agentID); ws != "" {
			mi.syncLocked(scope, filepath.Join(ws, "wiki"))
		}
	}
	out := make(map[string]markdown.Page, len(mi.files[scope]))
	for _, kf := range mi.files[scope] {
		out[kf.page.ID] = kf.page
	}
	return out
}

// Spell spells `text`'s search words against the wiki vocabulary.
func (mi *MemoryIndex) Spell(text string) SpelledQuery {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	return mi.speller.Spell(text, SearchWords(text))
}

// Search executes typo-tolerant weighted BM25 search over world + personal non-story pages.
func (mi *MemoryIndex) Search(agentID, text string, limit int) []SearchHit {
	return mi.SearchStories(agentID, text, limit, false)
}

// SearchStories executes typo-tolerant weighted BM25 search; when stories is true, searches only this character's stories.
func (mi *MemoryIndex) SearchStories(agentID, text string, limit int, stories bool) []SearchHit {
	if limit <= 0 {
		limit = 200
	}
	mi.mu.Lock()
	defer mi.mu.Unlock()
	pScope := PersonalScope(agentID)
	// Match index.ts:235-239: key memo by global generation because BM25 stats/vocab span all scopes.
	memoKey := fmt.Sprintf("S\x00%d\x00%s\x00%d\x00%t\x00%s", mi.generation, agentID, limit, stories, text)
	if hit, ok := mi.memo[memoKey].([]SearchHit); ok {
		return append([]SearchHit(nil), hit...)
	}
	sq := mi.speller.Spell(text, SearchWords(text))
	if len(sq.Tiers) == 0 {
		return nil
	}
	type ftsRow struct {
		id    int64
		scope string
		page  string
		layer string
		date  string
		news  int
		text  string
		rank  float64
	}
	scope1 := WorldScope
	storyFlag := 0
	if stories {
		scope1 = pScope
		storyFlag = 1
	}
	var weighted []WeightedRows[ftsRow]
	for _, tier := range sq.Tiers {
		rows, err := mi.db.Query(
			`SELECT rowid, scope, page, layer, date, news, text, bm25(chunks) FROM chunks WHERE chunks MATCH ? AND scope IN (?, ?) AND story = ? ORDER BY bm25(chunks) LIMIT ?`,
			tier.Match, scope1, pScope, storyFlag, limit,
		)
		if err != nil {
			continue
		}
		var list []ftsRow
		for rows.Next() {
			var r ftsRow
			if err := rows.Scan(&r.id, &r.scope, &r.page, &r.layer, &r.date, &r.news, &r.text, &r.rank); err == nil {
				list = append(list, r)
			}
		}
		_ = rows.Close()
		weighted = append(weighted, WeightedRows[ftsRow]{Weight: tier.Weight, Rows: list})
	}
	merged := MergeTiers(weighted, func(r ftsRow) int64 { return r.id }, func(r ftsRow) float64 { return -r.rank })
	if len(merged) > limit {
		merged = merged[:limit]
	}
	out := make([]SearchHit, len(merged))
	for i, m := range merged {
		out[i] = SearchHit{
			Scope:  m.Row.scope,
			PageID: m.Row.page,
			Layer:  ChunkLayer(m.Row.layer),
			Text:   m.Row.text,
			Score:  m.Score,
			Date:   m.Row.date,
			News:   m.Row.news == 1,
		}
	}
	if len(mi.memo) >= MemoLimit {
		mi.memo = map[string]any{}
	}
	mi.memo[memoKey] = append([]SearchHit(nil), out...)
	return out
}

// WordsMatched counts how many distinct searched words match each candidate page.
func (mi *MemoryIndex) WordsMatched(agentID, text string, pageIDs []string) map[string]int {
	counts := make(map[string]int, len(pageIDs))
	for _, id := range pageIDs {
		counts[id] = 0
	}
	if len(pageIDs) == 0 {
		return counts
	}
	mi.mu.Lock()
	defer mi.mu.Unlock()
	sortedIDs := append([]string(nil), pageIDs...)
	sort.Strings(sortedIDs)
	memoKey := fmt.Sprintf("W\x00%d\x00%s\x00%s\x00%s", mi.generation, agentID, text, strings.Join(sortedIDs, "\x01"))
	if cached, ok := mi.memo[memoKey].(map[string]int); ok {
		for k, v := range cached {
			counts[k] = v
		}
		return counts
	}
	sq := mi.speller.Spell(text, SearchWords(text))
	ph := make([]string, len(pageIDs))
	baseArgs := make([]any, 0, 3+len(pageIDs))
	baseArgs = append(baseArgs, "", WorldScope, PersonalScope(agentID))
	for i, id := range pageIDs {
		ph[i] = "?"
		baseArgs = append(baseArgs, id)
	}
	query := fmt.Sprintf(`SELECT DISTINCT page FROM chunks WHERE chunks MATCH ? AND scope IN (?, ?) AND page IN (%s)`, strings.Join(ph, ","))
	for _, w := range sq.Words {
		parts := append([]string{`"` + w.Word + `"`}, func() []string {
			p := make([]string, len(w.Alternatives))
			for i, a := range w.Alternatives {
				p[i] = a.Match
			}
			return p
		}()...)
		baseArgs[0] = orOf(parts)
		rows, err := mi.db.Query(query, baseArgs...)
		if err != nil {
			continue
		}
		for rows.Next() {
			var pg string
			if err := rows.Scan(&pg); err == nil {
				counts[pg]++
			}
		}
		_ = rows.Close()
	}
	if len(mi.memo) >= MemoLimit {
		mi.memo = map[string]any{}
	}
	cp := make(map[string]int, len(counts))
	for k, v := range counts {
		cp[k] = v
	}
	mi.memo[memoKey] = cp
	return counts
}

func (mi *MemoryIndex) computeShippedStamp() string {
	if mi.opts.SharedVectorsPath == "" {
		return ""
	}
	info, err := os.Stat(mi.opts.SharedVectorsPath)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", info.ModTime().UnixMilli(), info.Size())
}

// UseVectors switches the active vector model, loading shared & local vectors.
func (mi *MemoryIndex) UseVectors(model string) {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	stamp := mi.computeShippedStamp()
	if model == mi.model && len(mi.vectorByHash) > 0 && stamp == mi.shippedStamp {
		return
	}
	mi.model = model
	mi.shippedStamp = stamp
	mi.vectorGen++
	mi.vectorByHash = map[string][]float32{}
	if model == "" {
		return
	}
	load := func(db *sql.DB, strictUniform bool) {
		rows, err := db.Query(`SELECT hash, vector FROM vectors WHERE model = ?`, model)
		if err != nil {
			return
		}
		defer rows.Close()
		tmp := make(map[string][]float32)
		dim := 0
		for rows.Next() {
			var h string
			var blob []byte
			if err := rows.Scan(&h, &blob); err != nil {
				if strictUniform {
					return
				}
				continue
			}
			v, ok := decodeFloat32s(blob)
			if !ok || !isFiniteVec(v) {
				if strictUniform {
					return
				}
				continue
			}
			if dim == 0 {
				dim = len(v)
			} else if strictUniform && len(v) != dim {
				// Uniform-dimension all-or-none validation for shared shipped vector DBs (`memory/index.ts`).
				return
			}
			tmp[h] = Unit(v, false)
		}
		if err := rows.Err(); err != nil && strictUniform {
			return
		}
		for h, v := range tmp {
			mi.vectorByHash[h] = v
		}
	}
	if mi.opts.SharedVectorsPath != "" {
		u := url.URL{Scheme: "file", Path: mi.opts.SharedVectorsPath, RawQuery: "mode=ro"}
		if sdb, err := sql.Open("sqlite", u.String()); err == nil {
			load(sdb, true)
			_ = sdb.Close()
		}
	}
	load(mi.vectorsDB, false)
}

func (mi *MemoryIndex) VectorsModel() string {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	return mi.model
}

func (mi *MemoryIndex) ChunkGeneration() int {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	return mi.generation
}

func (mi *MemoryIndex) VectorOf(text string) []float32 {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	return mi.vectorByHash[textHashHex(text)]
}

// EmbeddingProgress returns `{ embedded, total }` across all loaded scopes.
func (mi *MemoryIndex) EmbeddingProgress() EmbeddingProgress {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	hashes := map[string]bool{}
	for _, scopeFiles := range mi.files {
		for _, kf := range scopeFiles {
			for _, ch := range ChunksOf(kf.page) {
				hashes[textHashHex(ch.Text)] = true
			}
		}
	}
	embedded := 0
	for h := range hashes {
		if _, ok := mi.vectorByHash[h]; ok {
			embedded++
		}
	}
	return EmbeddingProgress{Embedded: embedded, Total: len(hashes)}
}

// Unembedded returns chunk texts in `scopes` lacking vectors for the active model.
func (mi *MemoryIndex) Unembedded(scopes []string) []string {
	return mi.UnembeddedLimit(scopes, 0)
}

// UnembeddedLimit returns up to `limit` (<=0 means all) chunk texts lacking vectors.
func (mi *MemoryIndex) UnembeddedLimit(scopes []string, limit int) []string {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	seen := map[string]bool{}
	var out []string
	for _, scope := range scopes {
		for _, kf := range mi.files[scope] {
			for _, ch := range ChunksOf(kf.page) {
				if _, ok := mi.vectorByHash[textHashHex(ch.Text)]; !ok && !seen[ch.Text] {
					seen[ch.Text] = true
					out = append(out, ch.Text)
					if limit > 0 && len(out) >= limit {
						return out
					}
				}
			}
		}
	}
	return out
}

// AddVectors persists a batch of `(text, []float32)` pairs under `model` in one transaction.
func (mi *MemoryIndex) AddVectors(pairs [][2]any, model string) error {
	if len(pairs) == 0 {
		return nil
	}
	mi.mu.Lock()
	defer mi.mu.Unlock()
	tx, err := mi.vectorsDB.Begin()
	if err != nil {
		return err
	}
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO vectors (hash, model, vector) VALUES (?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()
	type entry struct {
		h string
		v []float32
	}
	var added []entry
	for _, p := range pairs {
		txt, ok1 := p[0].(string)
		vec, ok2 := p[1].([]float32)
		if !ok1 || !ok2 || !isFiniteVec(vec) {
			_ = tx.Rollback()
			return fmt.Errorf("invalid or non-finite vector entry for model %q", model)
		}
		h := textHashHex(txt)
		if _, err := stmt.Exec(h, model, encodeFloat32s(vec)); err != nil {
			_ = tx.Rollback()
			return err
		}
		added = append(added, entry{h: h, v: vec})
	}
	if err := tx.Commit(); err != nil {
		_ = tx.Rollback()
		return err
	}
	if model == mi.model {
		mi.vectorGen++
		for _, e := range added {
			mi.vectorByHash[e.h] = Unit(e.v, true)
		}
	}
	return nil
}

// Passages returns all passages for a single page across world and personal scope.
func (mi *MemoryIndex) Passages(agentID, pageID string) []SearchHit {
	mi.mu.Lock()
	defer mi.mu.Unlock()
	var out []SearchHit
	for _, scope := range []string{WorldScope, PersonalScope(agentID)} {
		for _, kf := range mi.files[scope] {
			if kf.page.ID != pageID {
				continue
			}
			for _, ch := range ChunksOf(kf.page) {
				out = append(out, SearchHit{
					Scope:  scope,
					PageID: pageID,
					Layer:  ch.Layer,
					Text:   ch.Text,
					Score:  1,
					Date:   ch.Date,
					News:   ch.News,
					Vector: mi.vectorByHash[textHashHex(ch.Text)],
				})
			}
			break
		}
	}
	return out
}

const maxEmbeddedCacheScopes = 32

func (mi *MemoryIndex) embeddedChunksLocked(scope string) []embeddedChunk {
	key := fmt.Sprintf("%d:%d", mi.scopeGen[scope], mi.vectorGen)
	if c, ok := mi.embeddedCache[scope]; ok && c.key == key {
		return c.chunks
	}
	var out []embeddedChunk
	for _, kf := range mi.files[scope] {
		for _, ch := range ChunksOf(kf.page) {
			if v, ok := mi.vectorByHash[textHashHex(ch.Text)]; ok {
				out = append(out, embeddedChunk{
					story:  kf.page.Kind == "story",
					pageID: kf.page.ID,
					layer:  ch.Layer,
					text:   ch.Text,
					date:   ch.Date,
					news:   ch.News,
					vector: v,
				})
			}
		}
	}
	if len(mi.embeddedCache) >= maxEmbeddedCacheScopes {
		for k := range mi.embeddedCache {
			if k != WorldScope && k != scope {
				delete(mi.embeddedCache, k)
				break
			}
		}
	}
	mi.embeddedCache[scope] = struct {
		key    string
		chunks []embeddedChunk
	}{key: key, chunks: out}
	return out
}

// Nearest returns top `limit` non-story passages by cosine similarity across world + personal scopes.
func (mi *MemoryIndex) Nearest(agentID string, query []float32, limit int) []SearchHit {
	return mi.NearestStories(agentID, query, limit, false)
}

// NearestStories returns top `limit` passages by cosine similarity; when stories is true, searches only this character's story pages.
func (mi *MemoryIndex) NearestStories(agentID string, query []float32, limit int, stories bool) []SearchHit {
	if limit <= 0 {
		limit = 200
	}
	toward := Unit(query, true)
	mi.mu.Lock()
	defer mi.mu.Unlock()
	_ = sha1.New()
	scoreScope := func(scope string, wantStory bool) []SearchHit {
		chunks := mi.embeddedChunksLocked(scope)
		hits := make([]SearchHit, 0, len(chunks))
		for _, ch := range chunks {
			if ch.story != wantStory || len(ch.vector) != len(toward) {
				continue
			}
			hits = append(hits, SearchHit{
				Scope:  scope,
				PageID: ch.pageID,
				Layer:  ch.layer,
				Text:   ch.text,
				Score:  Dot(toward, ch.vector),
				Date:   ch.date,
				News:   ch.news,
			})
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
		return hits
	}
	if stories {
		own := scoreScope(PersonalScope(agentID), true)
		if len(own) > limit {
			own = own[:limit]
		}
		return own
	}
	world := scoreScope(WorldScope, false)
	own := scoreScope(PersonalScope(agentID), false)
	var out []SearchHit
	w, o := 0, 0
	for len(out) < limit && (w < len(world) || o < len(own)) {
		if o >= len(own) || (w < len(world) && world[w].Score >= own[o].Score) {
			out = append(out, world[w])
			w++
		} else {
			out = append(out, own[o])
			o++
		}
	}
	return out
}
