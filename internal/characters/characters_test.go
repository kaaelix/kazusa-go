package characters_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
)

func TestRenderAuthoredPage(t *testing.T) {
	names := map[string]string{"rio": "Tsukatsuki Rio", "library": "Central Library"}
	lookup := func(id string) (string, bool) {
		n, ok := names[id]
		return n, ok
	}
	in := "Met [[rio|her]] at [[library#top]] and saw [[unknown|a stranger]] and [[bare-id]]."
	got := characters.RenderAuthoredPage(in, lookup)
	want := "Met Tsukatsuki Rio at Central Library (top) and saw a stranger and bare-id."
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestCardVoiceAndAvatar(t *testing.T) {
	tmp := t.TempDir()
	wiki := filepath.Join(tmp, "wiki")
	charDir := filepath.Join(wiki, "characters")
	if err := os.MkdirAll(charDir, 0o755); err != nil {
		t.Fatal(err)
	}
	card := `---
name: Kazusa
shortName: Kazusa
summary: Guitarist
aliases: [Cat]
in:
  - ASS
---
Quiet lead paragraph.

## Private Self
Known by: kazusa

I still remember middle school.

## Public
Known by: kazusa, yoshimi

Everyone knows I love sweets.
`
	if err := os.WriteFile(filepath.Join(charDir, "kazusa.md"), []byte(card), 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, ok := characters.ReadCharacterCard(wiki, "kazusa")
	if !ok {
		t.Fatal("expected card to load")
	}
	voice, ok := characters.Voice(loaded.Page)
	if !ok || !strings.Contains(voice.Who, "Private Self") || strings.Contains(voice.Who, "Public") {
		t.Fatalf("unexpected voice: %+v ok=%v", voice, ok)
	}

	ws := filepath.Join(tmp, "ws", "kazusa")
	_ = os.MkdirAll(ws, 0o755)
	_ = os.WriteFile(filepath.Join(ws, "avatar.png"), []byte("pngdata"), 0o644)
	url, ok := characters.LocalAvatarURL("kazusa", ws)
	if !ok || !strings.HasPrefix(url, "/kazusa/avatar?id=kazusa&v=") {
		t.Fatalf("unexpected avatar url: %q ok=%v", url, ok)
	}
}

func TestCharactersHTTP(t *testing.T) {
	tmp := t.TempDir()
	wiki := filepath.Join(tmp, "wiki")
	wsRoot := filepath.Join(tmp, "ws")
	_ = os.MkdirAll(filepath.Join(wiki, "characters"), 0o755)
	_ = os.WriteFile(filepath.Join(wiki, "characters", "kazusa.md"), []byte("---\nname: Kazusa\n---\n\nLead.\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(wsRoot, "kazusa"), 0o755)
	_ = os.WriteFile(filepath.Join(wsRoot, "kazusa", "avatar.webp"), []byte("webp!"), 0o644)

	cast := []string{"kazusa"}
	stage := map[string]characters.StageRecord{"kazusa": {Onstage: true}}
	mux := http.NewServeMux()
	characters.RegisterCharactersHTTP(mux, characters.CharactersHTTPDeps{
		WikiDir:      func() string { return wiki },
		CastIDs:      func() []string { return append([]string(nil), cast...) },
		WorkspaceDir: func(id string) string { return filepath.Join(wsRoot, id) },
		ConsoleFace:  func() string { return "arona" },
		LookupStage:  func(id string) (characters.StageRecord, bool) { r, ok := stage[id]; return r, ok },
		SetOnstage: func(id string, onstage bool, _ []string) error {
			stage[id] = characters.StageRecord{Onstage: onstage, Since: 100}
			return nil
		},
		CreateCastEntry: func(id, _ string) error { cast = append(cast, id); return nil },
		DeleteCastEntry: func(id string) error {
			next := []string{}
			for _, c := range cast {
				if c != id {
					next = append(next, c)
				}
			}
			cast = next
			return nil
		},
		RemovePage: func(id string) ([]string, error) { return []string{id}, nil },
		EverMet:    func(id string) []string { return []string{"yoshimi"} },
		LastName:   func(id string) (string, bool) { return "Kyouyama Kazusa", true },
	})

	// Avatar 200 & headers
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/avatar?id=kazusa", nil))
	if rec.Code != 200 || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("avatar failed: %d %v", rec.Code, rec.Header())
	}

	// Avatar blocks non-roster id
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/avatar?id=../secret", nil))
	if rec.Code != 404 {
		t.Fatalf("expected 404 for unknown avatar id, got %d", rec.Code)
	}

	// GET /kazusa/characters
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/characters", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"Kazusa"`) {
		t.Fatalf("characters list failed: %d %s", rec.Code, rec.Body.String())
	}

	// POST /kazusa/character/create
	body, _ := json.Marshal(map[string]string{"id": "airi", "name": "Kurimura Airi"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/character/create", bytes.NewReader(body)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"airi"`) {
		t.Fatalf("create failed: %d %s", rec.Code, rec.Body.String())
	}

	// Duplicate create -> 409
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/character/create", bytes.NewReader(body)))
	if rec.Code != 409 {
		t.Fatalf("expected 409 on duplicate create, got %d", rec.Code)
	}

	// POST /kazusa/character/delete
	delBody, _ := json.Marshal(map[string]string{"id": "airi"})
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/character/delete", bytes.NewReader(delBody)))
	if rec.Code != 200 {
		t.Fatalf("delete failed: %d %s", rec.Code, rec.Body.String())
	}

	// GET /kazusa/character/past
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/character/past?id=kazusa", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"Kyouyama Kazusa"`) {
		t.Fatalf("past failed: %d %s", rec.Code, rec.Body.String())
	}
}
