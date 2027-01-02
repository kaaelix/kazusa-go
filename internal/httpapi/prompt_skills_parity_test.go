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

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

func TestWave3ContextSettingsValidationAndHelpers(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ctx.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	ss := contextengine.NewSettingsStore(st)
	base := contextengine.DefaultContextSettings(contextengine.UnlimitedContextTokens)
	mux := http.NewServeMux()
	contextengine.RegisterSettingsHTTPWithModels(mux, ss, base, nil, nil, nil)

	// Invalid maxContextTokens must return 400 (not 500).
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/context/settings/save", strings.NewReader(`{"overrides":{"maxContextTokens":4000}}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for maxContextTokens=4000, got %d body=%s", rec.Code, rec.Body.String())
	}
	// Missing overrides must return 400.
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/kazusa/context/settings/save", strings.NewReader(`{"agentId":"alice"}`)))
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing overrides, got %d", rec2.Code)
	}
	// Empty agentId must return 400.
	rec3 := httptest.NewRecorder()
	mux.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/kazusa/context/settings/save", strings.NewReader(`{"agentId":"","overrides":{}}`)))
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty agentId, got %d", rec3.Code)
	}
	// placesLimit > 50 rejected; maxConcurrentBrains 200 accepted.
	rec4 := httptest.NewRecorder()
	mux.ServeHTTP(rec4, httptest.NewRequest(http.MethodPost, "/kazusa/context/settings/save", strings.NewReader(`{"overrides":{"placesLimit":51}}`)))
	if rec4.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for placesLimit=51, got %d", rec4.Code)
	}
	rec5 := httptest.NewRecorder()
	mux.ServeHTTP(rec5, httptest.NewRequest(http.MethodPost, "/kazusa/context/settings/save", strings.NewReader(`{"overrides":{"maxConcurrentBrains":200}}`)))
	if rec5.Code != http.StatusOK {
		t.Fatalf("expected 200 for maxConcurrentBrains=200, got %d body=%s", rec5.Code, rec5.Body.String())
	}
	// Unknown modelWindow must NOT emit modelContextTokens: -1.
	recGet := httptest.NewRecorder()
	mux.ServeHTTP(recGet, httptest.NewRequest(http.MethodGet, "/kazusa/context/settings?agentId=alice", nil))
	if strings.Contains(recGet.Body.String(), `"modelContextTokens"`) {
		t.Fatalf("expected modelContextTokens omitted when unknown, got %s", recGet.Body.String())
	}

	// NewestWithin stops at first oversized older record (strictly contiguous suffix).
	recs := []contextengine.RecordLine{
		{Text: "a", Timestamp: 1},
		{Text: strings.Repeat("x", 400), Timestamp: 2},
		{Text: "b", Timestamp: 3},
	}
	got := contextengine.NewestWithin(recs, 10, func(slice []contextengine.RecordLine) string {
		parts := make([]string, len(slice))
		for i, r := range slice {
			parts[i] = r.Text
		}
		return strings.Join(parts, "|")
	})
	if got != "b" {
		t.Fatalf("expected contiguous suffix 'b', got %q", got)
	}

	// PackLedgerRecords packs newest-first and groups by sessionKey.
	packed := contextengine.PackLedgerRecords([]contextengine.RecordLine{
		{SessionKey: "agent:a:chat:direct:b", Sender: "b", Text: "old", Timestamp: 1000},
		{SessionKey: "agent:a:chat:direct:b", Sender: "b", Text: "new", Timestamp: 2000},
	}, 3000, 0, 500)
	if len(packed["agent:a:chat:direct:b"]) != 2 || !strings.Contains(packed["agent:a:chat:direct:b"][0], "new") {
		t.Fatalf("expected newest-first packed records, got %+v", packed)
	}
}

func TestWave3SkillsFrontmatterVoiceAndCacheSync(t *testing.T) {
	// Frontmatter ending at EOF with no trailing newline + line with --- inside block scalar.
	doc := contextengine.ParseSkillMarkdown("\uFEFF---  \r\nname: test\r\ndescription: |\r\n  line1\r\n  ---still yaml\r\n...  ")
	if doc.Frontmatter == nil || doc.Frontmatter.Name != "test" {
		t.Fatalf("expected parsed frontmatter without trailing newline, got %+v", doc)
	}

	// SkillLoader cache invalidates via core.ClearSkillCaches() and rejects traversal.
	dir := t.TempDir()
	skillDir := filepath.Join(dir, "demo")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\n---\nfirst body\n"), 0o644)
	loader := contextengine.NewSkillLoader(dir, "", nil)
	if _, err := loader.Load("../secret", ""); err == nil {
		t.Fatal("expected traversal skill name rejected")
	}
	d1, err := loader.Load("demo", "")
	if err != nil || d1.Body != "first body" {
		t.Fatalf("unexpected first load: %+v err=%v", d1, err)
	}
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: demo\n---\nsecond body\n"), 0o644)
	core.ClearSkillCaches()
	d2, err := loader.Load("demo", "")
	if err != nil || d2.Body != "second body" {
		t.Fatalf("expected updated body after ClearSkillCaches, got %+v err=%v", d2, err)
	}

	// VoiceJudgmentRubric rejects invalid weights.limit <= 0 or missing level keys.
	badVoice := "---\nrubric:\n  instructions: hi\n  questions:\n    them:\n      description: d\n      criteria:\n        CLOSE: c\nweights:\n  limit: 0\n---\n"
	if _, err := voices.ParseVoiceJudgmentRubric(badVoice); err == nil {
		t.Fatal("expected invalid voice-judgment weights.limit=0 rejected")
	}

	// DescribeToolWithAfter strips unworded descriptions and supports `items` recursion.
	stDir := filepath.Join(dir, "kazusa-tools")
	_ = os.MkdirAll(stDir, 0o755)
	_ = os.WriteFile(filepath.Join(stDir, "SKILL.md"), []byte("## mytool\nTool wording\n\n## mytool.arr\nArr wording\n"), 0o644)
	sk := core.SkillText{CandidateRoots: func() []string { return []string{dir} }}
	desc, params := sk.DescribeToolWithAfter("mytool", "fallback", map[string]any{
		"type": "object",
		"properties": map[string]any{
			"arr": map[string]any{
				"type":  "array",
				"items": map[string]any{"type": "string", "pattern": "^a$"},
			},
			"unworded": map[string]any{"type": "string", "description": "drop me"},
		},
	}, nil, map[string]string{"arr": " (extra)"})
	if desc != "Tool wording" {
		t.Fatalf("unexpected desc: %q", desc)
	}
	props := params["properties"].(map[string]any)
	arrProp := props["arr"].(map[string]any)
	if arrProp["description"] != "Arr wording (extra)" {
		t.Fatalf("expected after suffix on arr, got %+v", arrProp)
	}
	if _, hasPat := arrProp["items"].(map[string]any)["pattern"]; hasPat {
		t.Fatal("expected pattern stripped inside array items")
	}
	if _, hasDesc := props["unworded"].(map[string]any)["description"]; hasDesc {
		t.Fatal("expected unworded field description stripped")
	}

	// LedgerStore.ForgetAgent clears non-tasks streams too.
	ls := core.NewLedgerStore(nil)
	_ = ls.Append("alice", "custom", "hello", 100, "", nil)
	ls.ForgetAgent("alice")
	if rows := ls.ReadRows("alice", "custom", 0, 10); len(rows) != 0 {
		t.Fatalf("expected custom stream cleared by ForgetAgent, got %+v", rows)
	}
}

func TestWave3CharactersValidationAndMarkdownPage(t *testing.T) {
	mux := http.NewServeMux()
	characters.RegisterCharactersHTTP(mux, characters.CharactersHTTPDeps{
		CastIDs:     func() []string { return []string{"alice"} },
		AllAgentIDs: func() []string { return []string{"alice"} },
		ViewerOf: func(*http.Request) characters.ViewerInfo {
			return characters.ViewerInfo{ID: "owner", Role: "owner"}
		},
	})

	// Stage requires ids (1..500) and explicit onstage boolean.
	for _, body := range []string{`{}`, `{"ids":[]}`, `{"ids":["alice"]}`} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/character/stage", bytes.NewBufferString(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for stage body %s, got %d", body, rec.Code)
		}
	}
	// Player requires characterId key and rejects empty string with 400.
	for _, body := range []string{`{}`, `{"characterId":""}`} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/player", bytes.NewBufferString(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for player body %s, got %d", body, rec.Code)
		}
	}
	// Player activity requires activity key and activity.type when non-null.
	for _, body := range []string{`{}`, `{"activity":{}}`} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/player/activity", bytes.NewBufferString(body)))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for activity body %s, got %d", body, rec.Code)
		}
	}
	// Slug validation rejects leading underscore and allows /past & /delete validation -> 400.
	recPast := httptest.NewRecorder()
	mux.ServeHTTP(recPast, httptest.NewRequest(http.MethodGet, "/kazusa/character/past?id=_bad", nil))
	if recPast.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid slug on /past, got %d", recPast.Code)
	}
	recDel := httptest.NewRecorder()
	mux.ServeHTTP(recDel, httptest.NewRequest(http.MethodPost, "/kazusa/character/delete", strings.NewReader(`{"id":"_bad"}`)))
	if recDel.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid slug on /delete, got %d", recDel.Code)
	}
	// Name > 120 chars rejected on /create.
	longName, _ := json.Marshal(strings.Repeat("a", 121))
	recCreate := httptest.NewRecorder()
	mux.ServeHTTP(recCreate, httptest.NewRequest(http.MethodPost, "/kazusa/character/create", strings.NewReader(`{"id":"valid_id","name":`+string(longName)+`}`)))
	if recCreate.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for name > 120 chars, got %d", recCreate.Code)
	}

	// markdown.FirstSentence requires >= 1 char before punctuation.
	if got := markdown.FirstSentence("! Hello there."); got != "! Hello there." {
		t.Fatalf("expected '! Hello there.', got %q", got)
	}

	// markdown.ParsePage preserves explicit empty name/summary and ignores standalone top-level everyone.
	pg := markdown.ParsePage("---\nname: \"\"\nsummary: \"\"\neveryone: close\n---\n\n# Fallback Title\n\nLead sentence.\n", "demo")
	if pg.Name != "" || pg.Summary != "" {
		t.Fatalf("expected explicit empty name/summary kept, got name=%q summary=%q", pg.Name, pg.Summary)
	}
	if pg.Frontmatter.Everyone != "" {
		t.Fatalf("expected standalone top-level everyone ignored, got %q", pg.Frontmatter.Everyone)
	}

	// CharacterStatus/CharacterTaskInfo serialize explicit 0 timestamps via *int64.
	zero := int64(0)
	sb, _ := json.Marshal(characters.CharacterStatus{
		Task:          &characters.CharacterTaskInfo{ID: "t1", Type: "idle", StartedAt: 0, EndAt: &zero},
		Brain:         "idle",
		ComposingIn:   []string{},
		OffstageSince: &zero,
	})
	if !strings.Contains(string(sb), `"endAt":0`) || !strings.Contains(string(sb), `"offstageSince":0`) {
		t.Fatalf("expected explicit 0 timestamps serialized, got %s", string(sb))
	}

	// ConvertPage keeps long summary lines unwrapped (lineWidth: 0).
	longSum := strings.Repeat("word ", 24) + "end"
	folded := characters.ConvertPage("---\nsummary: "+longSum+"\n---\n\n# Demo\n", characters.FoldKindPerson, "demo", characters.Card{})
	if !strings.Contains(folded, "summary: "+strings.TrimSpace(longSum)) {
		t.Fatalf("expected unwrapped summary line in ConvertPage output, got:\n%s", folded)
	}
}
