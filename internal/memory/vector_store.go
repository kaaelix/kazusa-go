package memory

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"math"
	"net/url"
	"os"
	"sort"

	_ "modernc.org/sqlite"
)

// VectorStore provides read-only pure-Go access to Kazusa's precomputed
// `shared/memory-vectors.sqlite` (8,162+ float32 embeddings) without loading
// the whole file into RAM.
type VectorStore struct {
	db     *sql.DB
	models []VectorModelCount
	total  int
}

type VectorModelCount struct {
	Model string `json:"model"`
	Count int    `json:"count"`
}

func OpenVectorStore(dbPath string) (*VectorStore, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: dbPath, RawQuery: "mode=ro&_pragma=query_only(ON)&_pragma=cache_size(-1024)&_pragma=mmap_size(0)"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	vs := &VectorStore{db: db}
	if ms, err := vs.queryModels(); err == nil {
		vs.models = ms
		for _, m := range ms {
			vs.total += m.Count
		}
	}
	return vs, nil
}

func (vs *VectorStore) Close() error {
	if vs == nil || vs.db == nil {
		return nil
	}
	return vs.db.Close()
}

func (vs *VectorStore) queryModels() ([]VectorModelCount, error) {
	rows, err := vs.db.Query(`SELECT model, COUNT(*) FROM vectors GROUP BY model ORDER BY COUNT(*) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VectorModelCount
	for rows.Next() {
		var mc VectorModelCount
		if err := rows.Scan(&mc.Model, &mc.Count); err == nil {
			out = append(out, mc)
		}
	}
	return out, rows.Err()
}

func (vs *VectorStore) Models() ([]VectorModelCount, error) {
	if vs == nil {
		return nil, nil
	}
	if vs.models != nil {
		return vs.models, nil
	}
	return vs.queryModels()
}

func (vs *VectorStore) TotalCount() int {
	if vs == nil {
		return 0
	}
	return vs.total
}

func (vs *VectorStore) Get(hash, model string) ([]float32, bool, error) {
	var blob []byte
	err := vs.db.QueryRow(`SELECT vector FROM vectors WHERE hash = ? AND model = ?`, hash, model).Scan(&blob)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	vec, err := decodeFloat32LE(blob)
	if err != nil {
		return nil, false, err
	}
	return vec, true, nil
}

func decodeFloat32LE(blob []byte) ([]float32, error) {
	if len(blob)%4 != 0 {
		return nil, fmt.Errorf("invalid vector blob length: %d", len(blob))
	}
	n := len(blob) / 4
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4 : i*4+4]))
	}
	return out, nil
}

type VectorHit struct {
	Hash  string  `json:"hash"`
	Model string  `json:"model"`
	Score float64 `json:"score"`
}

// SearchTopK streams vectors for `model` and returns the top-K cosine similarity hits
// without loading the entire SQLite table into RAM.
func (vs *VectorStore) SearchTopK(query []float32, model string, limit int) ([]VectorHit, error) {
	if vs == nil || vs.db == nil || len(query) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 6
	}
	rows, err := vs.db.Query(`SELECT hash, vector FROM vectors WHERE model = ?`, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var hits []VectorHit
	for rows.Next() {
		var h string
		var blob []byte
		if err := rows.Scan(&h, &blob); err != nil {
			continue
		}
		vec, err := decodeFloat32LE(blob)
		if err != nil || len(vec) != len(query) {
			continue
		}
		sc := CosineSimilarityFloat32(query, vec)
		if math.IsNaN(sc) || math.IsInf(sc, 0) || sc <= 0 {
			continue
		}
		hits = append(hits, VectorHit{Hash: h, Model: model, Score: sc})
		if len(hits) > limit*4 {
			sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
			hits = hits[:limit]
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits, rows.Err()
}

func CosineSimilarityFloat32(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		av, bv := float64(a[i]), float64(b[i])
		dot += av * bv
		na += av * av
		nb += bv * bv
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}
