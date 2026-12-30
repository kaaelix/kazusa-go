package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestGitWorldSavesEndToEndPreservesMachineKeys(t *testing.T) {
	tmp := t.TempDir()
	worldDir := filepath.Join(tmp, "world")
	dataDir := filepath.Join(tmp, "data")
	wikiDir := filepath.Join(worldDir, "shared", "wiki")
	wsDir := filepath.Join(worldDir, "workspaces")
	if err := os.MkdirAll(filepath.Join(wikiDir, "people"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(wsDir, "kazusa"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pkg := `{"name":"test-world","version":"1.2.0","kazusa":{"displayName":"Test World"}}`
	if err := os.WriteFile(filepath.Join(worldDir, "package.json"), []byte(pkg), 0o644); err != nil {
		t.Fatal(err)
	}
	kazusaFile := filepath.Join(wikiDir, "people", "kazusa.md")
	if err := os.WriteFile(kazusaFile, []byte("---\nname: Kazusa\n---\nOriginal note.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(dataDir, "kazusa.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	_ = st.SaveProviderKey("sera", "secret-key-v1", "http://example.invalid/v1", "gemini")

	cfg := config.Config{DataDir: dataDir, OwnerToken: "tok"}
	srv := &Server{
		cfg:           cfg,
		store:         st,
		world:         sim.NewWorld(st),
		wikiDir:       wikiDir,
		workspacesDir: wsDir,
	}
	mux := http.NewServeMux()
	srv.registerWorldSavesRoutes(mux)

	doReq := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer tok")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}

	// 1. Save full world.
	resSave := doReq(http.MethodPost, "/kazusa/saves", map[string]any{"op": "save", "name": "Checkpoint A"})
	if resSave.Code != http.StatusOK {
		t.Fatalf("save failed: status=%d body=%s", resSave.Code, resSave.Body.String())
	}
	var saveResp struct {
		Request struct {
			Ref   string `json:"ref"`
			Phase string `json:"phase"`
		} `json:"request"`
	}
	_ = json.Unmarshal(resSave.Body.Bytes(), &saveResp)
	if saveResp.Request.Phase != "done" || !strings.HasPrefix(saveResp.Request.Ref, "refs/saves/") {
		t.Fatalf("unexpected save response: %s", resSave.Body.String())
	}

	// 2. List saves and check @kazusa/client wire shape.
	resList := doReq(http.MethodGet, "/kazusa/saves", nil)
	if resList.Code != http.StatusOK {
		t.Fatalf("list failed: status=%d body=%s", resList.Code, resList.Body.String())
	}
	var listResp struct {
		Saves      []map[string]any `json:"saves"`
		Supervised bool             `json:"supervised"`
	}
	_ = json.Unmarshal(resList.Body.Bytes(), &listResp)
	if len(listResp.Saves) != 1 || !listResp.Supervised {
		t.Fatalf("expected 1 save + supervised=true, got: %s", resList.Body.String())
	}

	// 3. Mutate wiki file AND rotate API key after save.
	if err := os.WriteFile(kazusaFile, []byte("---\nname: Kazusa\n---\nMutated after save.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = st.SaveProviderKey("sera", "secret-key-v2-kept", "http://example.invalid/v1", "gemini")

	// 4. Load save -> wiki must revert, while machine provider key v2 must be preserved!
	resLoad := doReq(http.MethodPost, "/kazusa/saves", map[string]any{"op": "load", "ref": saveResp.Request.Ref})
	if resLoad.Code != http.StatusOK {
		t.Fatalf("load failed: status=%d body=%s", resLoad.Code, resLoad.Body.String())
	}
	reverted, _ := os.ReadFile(kazusaFile)
	if !strings.Contains(string(reverted), "Original note.") {
		t.Fatalf("expected wiki reverted to Original note, got %q", string(reverted))
	}
	// Reopen DB to read persisted provider key after file replacement.
	st2, err := store.Open(filepath.Join(dataDir, "kazusa.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	gotKey, _, _, ok := st2.GetProviderKey("sera")
	if !ok || gotKey != "secret-key-v2-kept" {
		t.Fatalf("expected machine key preserved across load, got ok=%v key=%q", ok, gotKey)
	}

	// 5. Delete save -> list becomes empty.
	resDel := doReq(http.MethodPost, "/kazusa/saves", map[string]any{"op": "delete", "ref": saveResp.Request.Ref})
	if resDel.Code != http.StatusOK {
		t.Fatalf("delete failed: status=%d body=%s", resDel.Code, resDel.Body.String())
	}
	resList2 := doReq(http.MethodGet, "/kazusa/saves", nil)
	_ = json.Unmarshal(resList2.Body.Bytes(), &listResp)
	if len(listResp.Saves) != 0 {
		t.Fatalf("expected 0 saves after delete, got %d", len(listResp.Saves))
	}
}
