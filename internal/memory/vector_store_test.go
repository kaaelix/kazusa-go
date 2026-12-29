package memory

import (
	"database/sql"
	"encoding/binary"
	"math"
	"path/filepath"
	"testing"
)

func TestVectorStoreReadOnly(t *testing.T) {
	p := filepath.Join(t.TempDir(), "memory-vectors.sqlite")
	db, err := sql.Open("sqlite", p)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE vectors (hash TEXT, model TEXT, vector BLOB, PRIMARY KEY (hash, model)) WITHOUT ROWID`)
	if err != nil {
		t.Fatal(err)
	}
	blob := make([]byte, 12)
	binary.LittleEndian.PutUint32(blob[0:4], math.Float32bits(1))
	binary.LittleEndian.PutUint32(blob[4:8], math.Float32bits(0))
	binary.LittleEndian.PutUint32(blob[8:12], math.Float32bits(0))
	if _, err := db.Exec(`INSERT INTO vectors VALUES ('abc', 'openai/text-embedding-3-small', ?)`, blob); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	vs, err := OpenVectorStore(p)
	if err != nil {
		t.Fatal(err)
	}
	defer vs.Close()

	if vs.TotalCount() != 1 {
		t.Fatalf("expected 1 vector, got %d", vs.TotalCount())
	}
	vec, ok, err := vs.Get("abc", "openai/text-embedding-3-small")
	if err != nil || !ok || len(vec) != 3 || vec[0] != 1 {
		t.Fatalf("unexpected get result: %v %v %v", vec, ok, err)
	}
	if sim := CosineSimilarityFloat32(vec, []float32{1, 0, 0}); math.Abs(sim-1) > 1e-6 {
		t.Fatalf("expected cosine 1, got %f", sim)
	}
}
