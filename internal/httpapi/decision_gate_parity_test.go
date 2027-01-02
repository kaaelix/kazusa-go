package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

func TestWave2RubricZeroOverrideAndDeepMerge(t *testing.T) {
	shipped := `---
name: perception
metadata:
  rubricVersion: "30"
rubric:
  instructions: Shipped instructions.
  reply:
    habit: ORDINARY
    weights:
      talk: 1.5
      closed: 90
      holds: 1
    again:
      minutes: [3, 6]
      ask: 10
      talk: 60
    questions:
      need:
        description: Shipped need
        criteria:
          NOTHING: none
          TALK: talk
          ASK: ask
          STUCK: stuck
---
`
	override := `---
name: perception
metadata:
  rubricVersion: "30"
rubric:
  instructions: Override instructions.
  reply:
    weights:
      talk: 0
      closed: 0
      holds: 0
---
`
	pr, err := perception.ParsePerceptionRubricWithShipped(override, shipped, "", nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if pr.Weights.Talk != 0 || pr.Weights.Closed != 0 || pr.Weights.Holds != 0 {
		t.Fatalf("expected explicit 0 overrides to persist, got talk=%v closed=%v holds=%v", pr.Weights.Talk, pr.Weights.Closed, pr.Weights.Holds)
	}
	if pr.ReplyQuestions["need"].Description != "Shipped need" {
		t.Fatalf("expected deep-merged shipped need question, got %+v", pr.ReplyQuestions["need"])
	}

	// Explicit talk: 0 must pass WeighReply membership check (not fail as unknown).
	v, ok := perception.WeighReply(map[string]string{"need": "TALK", "pull": "FRIEND", "free": "YES", "spark": "NO"}, perception.HabitOrdinary, perception.ReplyCounts{Texts: 1}, pr.Weights)
	if !ok {
		t.Fatalf("expected TALK with weight 0 to be valid, got ok=%v v=%+v", ok, v)
	}
	// Missing duty on group chat must fail validation.
	if _, ok := perception.WeighReply(map[string]string{"need": "TALK", "pull": "FRIEND", "free": "YES", "spark": "NO"}, perception.HabitOrdinary, perception.ReplyCounts{Group: &perception.GroupCounts{}}, pr.Weights); ok {
		t.Fatal("expected missing duty on group chat to fail WeighReply")
	}
}

func TestWave2DecisionDatabaseSchemaFlatVoiceAndWindow(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "dec.sqlite")
	db1, err := perception.OpenDecisionDatabase(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	db2, err := perception.OpenDecisionDatabase(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if db1 != db2 {
		t.Fatal("expected OpenDecisionDatabase to reuse cached connection per path")
	}
	defer db1.Close()

	ev := perception.BuildDecisionEvent("alice", perception.DecisionRecord{SimTime: 10, WallTime: 20})
	b, _ := json.Marshal(ev.Payload)
	if !strings.Contains(string(b), `"lines":[]`) {
		t.Fatalf("expected empty lines array, got %s", string(b))
	}

	if err := db1.RecordVoice("alice", perception.VoiceMomentRecord{
		SimTime: 100, WallTime: 200, People: []string{"bob"}, Moving: true, Spacing: 1.5, Passed: []string{"bob"}, MS: 42,
	}); err != nil {
		t.Fatal(err)
	}
	// Empty non-nil Actors slice must match 0 rows (not all rows).
	_ = db1.Record("alice", perception.DecisionRecord{SimTime: 100, WallTime: 200, Outcome: "ignored"})
	rows, err := db1.Window(perception.DecisionWindow{Limit: 10, Actors: []string{}})
	if err != nil || len(rows) != 0 {
		t.Fatalf("expected 0 rows for non-nil empty Actors filter, got %d err=%v", len(rows), err)
	}
}

func TestWave2DecisionsPickRouteSSRFAndRetryAfterZero(t *testing.T) {
	// PickRoute must populate ID and Name so wanted=["Jev"] ranks preferred provider.
	r := decisions.PickRoute("", func(p string) bool { return p == "openrouter" || p == "openrp" }, []string{"Jev"}, []string{"openrp", "openrouter"}, decisions.JevRoutes)
	if r.Provider != "openrp" {
		t.Fatalf("expected preferred provider openrp, got %s", r.Provider)
	}

	// IsElsewhere normalizes host case & default ports.
	if decisions.IsElsewhere("openai", "https://API.OPENAI.COM:443/v1") {
		t.Fatal("expected normalized host/port to match openai")
	}

	// SSRF guard rejects lookalike loopback hostnames when Own == "".
	out := decisions.Call(context.Background(), nil, decisions.JevRoute{
		Provider: "openrouter", Model: "jev-latest", URL: "http://localhost.evil.com/v1/systemone",
	}, "sk-test", decisions.Batch{}, &decisions.CircuitBreaker{})
	if out.OK || out.Reason != "unsupported-input" {
		t.Fatalf("expected non-https SSRF rejection for lookalike host, got %+v", out)
	}

	// Retry-After: 0 must trip circuit breaker immediately on failure #1 AND invalid JSON preserves usage.
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		if hits == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`rate limited`))
			return
		}
		_, _ = w.Write([]byte(`{"model":"jev-latest","answers":"bad","usage":{"input_tokens":12,"output_tokens":3,"cost":0.01}}`))
	}))
	defer srv.Close()

	cb := &decisions.CircuitBreaker{}
	batch := decisions.Batch{State: "hi", Questions: map[string]decisions.Question{"q": {Type: "boolean"}}}
	o1 := decisions.Call(context.Background(), srv.Client(), decisions.JevRoute{Provider: "openrouter", Model: "jev-latest", URL: srv.URL}, "sk-test", batch, cb)
	if !o1.HasRetryAfter || o1.RetryAfterMS != 0 {
		t.Fatalf("expected HasRetryAfter=true, RetryAfterMS=0, got %+v", o1)
	}
	o2 := decisions.Call(context.Background(), srv.Client(), decisions.JevRoute{Provider: "openrouter", Model: "jev-latest", URL: srv.URL}, "sk-test", batch, cb)
	if o2.Reason != "circuit-open" {
		t.Fatalf("expected circuit-open after Retry-After: 0, got %+v", o2)
	}
	cb.Reset()
	o3 := decisions.Call(context.Background(), srv.Client(), decisions.JevRoute{Provider: "openrouter", Model: "jev-latest", URL: srv.URL}, "sk-test", batch, cb)
	if o3.OK || o3.Usage == nil || o3.Usage.InputTokens != 12 {
		t.Fatalf("expected usage preserved on invalid-response, got %+v", o3)
	}

	// Optional:true must NOT trip breaker on repeated failures, and DNS/IP SSRF guard blocks metadata IP.
	optCB := &decisions.CircuitBreaker{}
	for i := 0; i < 4; i++ {
		_ = decisions.CallWithOptions(context.Background(), srv.Client(), decisions.JevRoute{Provider: "openrouter", Model: "jev-latest", URL: srv.URL}, "sk-test", batch, optCB, decisions.CallOptions{Optional: true})
	}
	oOpt := decisions.Call(context.Background(), srv.Client(), decisions.JevRoute{Provider: "openrouter", Model: "jev-latest", URL: srv.URL}, "sk-test", batch, optCB)
	if oOpt.Reason == "circuit-open" {
		t.Fatalf("expected optional calls NOT to open breaker, got %+v", oOpt)
	}
	ssrfMeta := decisions.Call(context.Background(), nil, decisions.JevRoute{Provider: "openrouter", Model: "jev-latest", URL: "https://169.254.169.254/latest/meta-data/"}, "sk-test", batch, optCB)
	if ssrfMeta.OK || ssrfMeta.Why != "private_network" {
		t.Fatalf("expected metadata IP blocked as private_network, got %+v", ssrfMeta)
	}

	// FailureTracker.OnChange returns working unsubscribe function.
	ft := decisions.NewFailureTracker()
	calls := 0
	unsub := ft.OnChange(func(string) { calls++ })
	ft.Note("alice", &decisions.RunFailure{Error: "boom", Reason: "transport"})
	unsub()
	ft.Note("alice", nil)
	if calls != 1 {
		t.Fatalf("expected 1 listener notification before unsub, got %d", calls)
	}

	// SystemOne Question.Extra fields are spread onto wire body.
	wb := decisions.RequestBody(decisions.FormatSystemOne, "jev-latest", decisions.Batch{
		State: "hi",
		Questions: map[string]decisions.Question{
			"q": {Type: "choice", Criteria: map[string]string{"A": "a"}, Extra: map[string]any{"customFlag": true}},
		},
	}, false)
	qMap := wb["questions"].(map[string]any)["q"].(map[string]any)
	if qMap["customFlag"] != true {
		t.Fatalf("expected Extra field customFlag spread onto SystemOne question, got %+v", qMap)
	}

	// SelectableRoutes isolates POST /select from GET fallback pick.
	mux := http.NewServeMux()
	decisions.RegisterHTTP(mux, decisions.HTTPDeps{
		Routes:           func() []decisions.JevRoute { return []decisions.JevRoute{{Provider: "openrouter", Model: "fallback/unlisted", Name: "Fallback"}} },
		SelectableRoutes: func() []decisions.JevRoute { return []decisions.JevRoute{{Provider: "openrouter", Model: "jev-latest", Name: "Jev"}} },
		KeyConfigured:    func(string) bool { return true },
	})
	recSel := httptest.NewRecorder()
	mux.ServeHTTP(recSel, httptest.NewRequest(http.MethodPost, "/kazusa/models/decision/select", strings.NewReader(`{"ref":"openrouter/fallback/unlisted"}`)))
	if recSel.Code != http.StatusNotFound {
		t.Fatalf("expected 404 selecting fallback-only route, got %d", recSel.Code)
	}
}

func TestWave2DecisionContextCompactionAndSafeFallbacks(t *testing.T) {
	// Compaction must drop currentSpeech before failing budget.
	_, err := contextengine.AssembleDecisionContext(contextengine.DecisionContextRequest{
		AgentID:       "alice",
		BrainStatus:   "busy_thinking",
		CurrentSpeech: map[string]any{"said": []string{strings.Repeat("x", 1500)}},
		Config:        contextengine.DecisionBudgetConfig{DecisionMaxTokens: 900},
	})
	if err != nil {
		t.Fatalf("expected currentSpeech dropped to fit budget, got err: %v", err)
	}

	// weighRubricScoresWith: outsider && group.named && when != rest => owed=true.
	v := weighRubricScoresWith(
		map[string]string{"need": "TALK", "pull": "FRIEND", "free": "YES", "spark": "NO", "duty": "NO"},
		perception.ReplyCounts{Outsider: true, Group: &perception.GroupCounts{Named: true}},
		nil, 1000, true, false, perception.HabitOrdinary, perception.DefaultReplyWeights(),
	)
	if !v.Owed {
		t.Fatalf("expected outsider named group reply to be owed, got %+v", v)
	}
	// Invalid scores return DEFER for group, QUEUE_NEXT for DM (never RESPOND).
	fbGroup := weighRubricScoresWith(map[string]string{"need": "BOGUS"}, perception.ReplyCounts{Group: &perception.GroupCounts{}}, nil, 1000, true, false, perception.HabitOrdinary, perception.DefaultReplyWeights())
	if fbGroup.Choice != "DEFER" {
		t.Fatalf("expected DEFER fallback for group, got %+v", fbGroup)
	}
	fbDM := weighRubricScoresWith(map[string]string{"need": "BOGUS"}, perception.ReplyCounts{}, nil, 1000, false, false, perception.HabitOrdinary, perception.DefaultReplyWeights())
	if fbDM.Choice != "QUEUE_NEXT" {
		t.Fatalf("expected QUEUE_NEXT fallback for DM, got %+v", fbDM)
	}

	// decideIncoming unavailable returns QUEUE_NEXT for DM and DEFER for group (never RESPOND).
	st, err := store.Open(filepath.Join(t.TempDir(), "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Server{store: st, llm: nil}
	_ = st.SetWorldJSON("model_selection", map[string]any{"decision": "off"})
	decisionCB.Reset()
	dmV := s.decideIncoming(context.Background(), "alice", "direct:bob", "bob", "Bob", "hey", 1000, false, true)
	if dmV.Choice != "QUEUE_NEXT" {
		t.Fatalf("expected QUEUE_NEXT when decision off on DM, got %+v", dmV)
	}
	grpV := s.decideIncoming(context.Background(), "alice", "group:club", "bob", "Bob", "hey", 1000, true, false)
	if grpV.Choice != "DEFER" {
		t.Fatalf("expected DEFER when decision off on group, got %+v", grpV)
	}
	steerV := s.decideAttentionAllocation(context.Background(), "alice", "direct:sensei", "user:sensei", "Sensei", "stop", 1000, nil, false, true)
	if steerV.Choice != "QUEUE_NEXT" {
		t.Fatalf("expected QUEUE_NEXT when attention_allocation unavailable, got %+v", steerV)
	}

	// Verify phone DM chat-LLM fallback succeeds WITHOUT requiring `duty` and trips CB on bad JSON.
	badHits := 0
	mockLLM := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if !strings.Contains(string(body), `duty:`) {
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"need\":\"ASK\",\"pull\":\"FRIEND\",\"free\":\"YES\",\"spark\":\"NO\"}"}}]}`))
			return
		}
		badHits++
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"not-json"}}]}`))
	}))
	defer mockLLM.Close()

	_ = st.SetWorldJSON("model_selection", map[string]any{"decision": ""})
	_ = st.SaveProviderKey("custom", "test-key", mockLLM.URL, "mock-model")
	s.llm = providers.NewClient(30)
	s.cfg.DefaultProv = "custom"
	_ = st.SetAgentJSON("alice", "task", taskman.ActiveTask{ID: "t1", Type: taskman.CatMisc, StartedAtMS: 0, EndAtMS: 600_000})
	decisionCB.Reset()
	decisionFailures.Clear()
	dmRes := s.decideIncoming(context.Background(), "alice", "direct:bob", "bob", "Bob", "coffee?", 1000, false, false)
	if dmRes.Choice != "RESPOND" {
		t.Fatalf("expected DM chat-LLM fallback without duty to succeed with RESPOND, got %+v", dmRes)
	}
	// Group chat bad JSON must return DEFER and record bad_answer failure.
	grpBad := s.decideIncoming(context.Background(), "alice", "group:club", "bob", "Bob", "ping?", 1000, true, false)
	if grpBad.Choice != "DEFER" {
		t.Fatalf("expected DEFER on bad group JSON, got %+v", grpBad)
	}
	if f, ok := decisionFailures.Of("alice"); !ok || f.Reason != "bad_answer" {
		t.Fatalf("expected bad_answer failure recorded, got %+v ok=%v", f, ok)
	}
	if badHits == 0 {
		t.Fatal("expected group fallback prompt to include duty:")
	}
}
