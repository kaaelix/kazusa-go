package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/f1yingbanana/kazusa-go/internal/reposearch"
	"github.com/f1yingbanana/kazusa-go/internal/runtime"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

func TestWave4Parity(t *testing.T) {
	// 1. reposearch.Refusal fails closed on empty root and broken escaping symlink.
	tmp := t.TempDir()
	root := filepath.Join(tmp, "repo")
	outside := filepath.Join(tmp, "outside-missing.txt")
	_ = os.MkdirAll(root, 0o755)
	linkPath := filepath.Join(root, "escape.txt")
	_ = os.Symlink(outside, linkPath)
	if ref := reposearch.Refusal("read", map[string]any{"path": "escape.txt"}, root, root); ref == nil || ref.Result != "outside-repository" {
		t.Fatalf("expected broken escaping symlink refused, got %+v", ref)
	}
	if ref := reposearch.Refusal("ls", map[string]any{}, root, ""); ref == nil || ref.Result != "outside-repository" {
		t.Fatalf("expected empty root refused for ls, got %+v", ref)
	}

	// 2. Runtime.Start releases lock before HookGatewayStart & recovers service panics.
	rt := runtime.New()
	rt.Bus.On(runtime.HookGatewayStart, func(_ context.Context, _ *runtime.HookEvent) error {
		_ = rt.Snapshot() // would deadlock if Start held r.mu
		return nil
	})
	rt.RegisterService("boom", func(_ context.Context) error {
		panic("kaboom")
	})
	ctx, cancel := context.WithCancel(context.Background())
	rt.Start(ctx)
	time.Sleep(40 * time.Millisecond)
	snap := rt.Snapshot()
	cancel()
	rt.Stop()
	svcs := snap["services"].([]runtime.ServiceStatus)
	if len(svcs) != 1 || !strings.Contains(svcs[0].LastErr, "kaboom") {
		t.Fatalf("expected panic recovered into LastErr, got %+v", svcs)
	}

	// 3. Bus.Emit does NOT short-circuit HookAgentEnd when ev.Cancel == true.
	bus := runtime.NewBus()
	agentEndCalls := 0
	bus.On(runtime.HookAgentEnd, func(_ context.Context, ev *runtime.HookEvent) error {
		agentEndCalls++
		return nil
	})
	bus.On(runtime.HookAgentEnd, func(_ context.Context, ev *runtime.HookEvent) error {
		agentEndCalls++
		return nil
	})
	bus.Emit(context.Background(), runtime.HookAgentEnd, &runtime.HookEvent{Cancel: true})
	if agentEndCalls != 2 {
		t.Fatalf("expected both HookAgentEnd handlers to run, got %d", agentEndCalls)
	}

	// 4. Providers: 8 custom slots, "memory" use enum, OpenRouter cooldown bypass, structured pause failure match.
	if len(providers.CustomProviderIDs) != 8 {
		t.Fatalf("expected 8 CustomProviderIDs, got %d", len(providers.CustomProviderIDs))
	}
	listed, ok := providers.ListedModels(map[string]any{
		"data": []any{
			map[string]any{"id": "my-org/qwen3-32b"},
			map[string]any{"id": "text-embedding-3-small"},
			map[string]any{"id": "objective-model"},
		},
	})
	if !ok || len(listed) != 3 {
		t.Fatalf("unexpected listed models: %+v", listed)
	}
	byID := map[string]providers.CustomModel{}
	for _, m := range listed {
		byID[m.ID] = m
	}
	if byID["my-org/qwen3-32b"].Name != "qwen3-32b" || byID["text-embedding-3-small"].Use != "memory" || byID["objective-model"].Use != "chat" {
		t.Fatalf("unexpected customModel inference: %+v", byID)
	}
	pt := providers.NewPauseTracker()
	if prob := pt.RecordFailure("openrouter", "credit", 1000); prob != "" {
		t.Fatalf("expected openrouter cooldown bypassed, got %q", prob)
	}
	if _, _, bad := classifyProviderFailure("request id 402991 timed out"); bad {
		t.Fatal("expected bare digits 402 inside request id not to trigger billing pause")
	}
	if r, _, good := classifyProviderFailure("provider HTTP 402: payment required"); !good || r != "credit" {
		t.Fatalf("expected HTTP 402 to classify as credit, got %q %v", r, good)
	}

	// 5. Models: adaptive/max thinking levels, non-nil empty slices.
	opts := models.CatalogModels(models.ModelsListPayload{}, nil)
	if opts == nil {
		t.Fatal("expected non-nil empty CatalogModels slice")
	}
	opts = models.CatalogModels(models.ModelsListPayload{
		Models: []models.RawModel{{
			Provider: "anthropic", ID: "claude-opus-4", Name: "Claude Opus",
			ThinkingLevels:  []models.ThinkingOption{{ID: "adaptive", Label: "Adaptive"}, {ID: "max", Label: "Max"}},
			ThinkingDefault: "adaptive",
		}},
	}, nil)
	if len(opts) != 1 || len(opts[0].ThinkingLevels) != 2 || opts[0].ThinkingDefault != "adaptive" {
		t.Fatalf("expected adaptive/max preserved, got %+v", opts)
	}

	// 6. Server-level checks: unified PickedProviders, resolveCharacterModel fail-fast, context-full ordering, clock RPC validation, raw ".." allowed in grep.
	st, err := store.Open(filepath.Join(tmp, "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice"})
	cfg := config.Config{DataDir: tmp, DefaultProv: "custom", DefaultModel: "m1"}
	srv := NewServer(cfg, st, sim.NewWorld(st), location.NewWorldMap(), nil, stage.NewManager(st), perception.NewTraceRing(), providers.NewClient(1), voices.NewClient("", ""), nil, "", "")
	srv.limiter = perception.NewRunLimiter(perception.DefaultConfig(), func(string) bool { return false }, func(string) bool { return false })
	srv.turns = core.NewTurnTracker()
	_ = srv.Handler()

	// Unified writeModelSelection populates PickedProviders().
	if err := srv.writeModelSelection(modelSelection{Decision: "typesafe/jev-1.14.0", Picture: "openai/gpt-4o"}); err != nil {
		t.Fatal(err)
	}
	picked := srv.selectionStore().PickedProviders()
	if !slices.Contains(picked, "typesafe") || !slices.Contains(picked, "openai") {
		t.Fatalf("expected PickedProviders to include typesafe and openai, got %+v", picked)
	}

	// resolveCharacterModel fails fast when unconfigured override & unreachable world model.
	_, _ = srv.selectionStore().Update("alice", models.ModelSelection{Model: "noauth/missing-model"})
	if _, _, rerr := srv.resolveCharacterModel(context.Background(), "alice"); rerr == nil {
		t.Fatal("expected resolveCharacterModel error on unconfigured provider")
	}

	// HookBeforeToolCall allows ".." inside grep pattern while still confining path.
	grepEv := &runtime.HookEvent{
		AgentID: "alice", RunID: "r1", ToolName: "grep",
		ToolArgs: `{"pattern":"foo...bar","path":"."}`,
		Meta:     map[string]any{"sessionKey": "agent:alice:brain"},
	}
	srv.wikiDir = root
	srv.rt.Bus.Emit(context.Background(), runtime.HookBeforeToolCall, grepEv)
	if grepEv.Cancel {
		t.Fatalf("expected grep with ellipsis pattern not to be blocked, got reason=%q", grepEv.Reason)
	}

	// HookBeforeToolCall checks context-full BEFORE consuming lookup or activity slots.
	_, endRun := srv.limiter.BeginWithMode(context.Background(), "alice", "r-full", false)
	defer endRun()
	srv.limiter.NoteContextUse("r-full", 1000, 1000)
	srv.turns.BeginTurn("alice")
	fullEv := &runtime.HookEvent{
		AgentID: "alice", RunID: "r-full", ToolName: "recall",
		ToolArgs: `{"query":"tea"}`,
		Meta:     map[string]any{"sessionKey": "agent:alice:brain", "toolCallId": "tc1"},
	}
	srv.rt.Bus.Emit(context.Background(), runtime.HookBeforeToolCall, fullEv)
	if !fullEv.Cancel {
		t.Fatal("expected context-full to block recall")
	}
	if srv.turns.TurnOf("alice").Lookups["recall"] != 0 {
		t.Fatalf("expected refused recall NOT to consume lookup slot, got %d", srv.turns.TurnOf("alice").Lookups["recall"])
	}

	// clock.setSpeed RPC rejects missing/invalid speed instead of coercing to 0.
	if _, err := srv.rt.CallRPC(context.Background(), "clock.setSpeed", map[string]any{}); err == nil {
		t.Fatal("expected clock.setSpeed with missing speed to fail")
	}

	// ValidateToolArgs enforces integer, minimum/maximum, and additionalProperties: false.
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"count": map[string]any{"type": "integer", "minimum": float64(1), "maximum": float64(10)},
		},
	}
	if err := runtime.ValidateToolArgs(schema, map[string]any{"count": float64(1.5)}); err == nil {
		t.Fatal("expected non-integer rejected")
	}
	if err := runtime.ValidateToolArgs(schema, map[string]any{"extra": true}); err == nil {
		t.Fatal("expected unknown extra parameter rejected")
	}

	// LedgerStore.Append does NOT cache uncommitted rows when persistence fails.
	lstore := core.NewLedgerStore(failingLedgerBackend{})
	if err := lstore.Append("alice", "tasks", "should not cache", 100, "", nil); err == nil {
		t.Fatal("expected append error from failing backend")
	}
	if rows := lstore.ReadRows("alice", "tasks", 0, 10); len(rows) != 0 {
		t.Fatalf("expected no uncommitted rows cached, got %+v", rows)
	}

	// POST /kazusa/providers/pause requires explicit boolean enabled.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/kazusa/providers/pause", strings.NewReader(`{}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when enabled omitted, got %d %s", rec.Code, rec.Body.String())
	}

	// Custom provider JSON models validation rejects "embedding" (must be "memory").
	rec2 := httptest.NewRecorder()
	badCustom := `{"label":"Bad","address":"http://127.0.0.1:1234","models":[{"id":"m","name":"M","use":"embedding"}]}`
	srv.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/kazusa/providers/custom", strings.NewReader(badCustom)))
	if rec2.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid use=embedding, got %d %s", rec2.Code, rec2.Body.String())
	}
}

func TestWave4FollowUpParityFixes(t *testing.T) {
	tmp := t.TempDir()
	wikiDir := filepath.Join(tmp, "world", "shared", "wiki")
	_ = os.MkdirAll(wikiDir, 0o755)
	pkgJSON := `{
		"name": "test-world",
		"kazusa": {
			"systemAgent": "arona",
			"config": {
				"user": {"id": "user:sensei", "name": "Sensei"},
				"welcome": ["Welcome to Kivotos!", "Check your chats."]
			}
		}
	}`
	_ = os.WriteFile(filepath.Join(tmp, "world", "package.json"), []byte(pkgJSON), 0o644)

	st, err := store.Open(filepath.Join(tmp, "s.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	_ = st.UpsertCharacter(store.Character{ID: "alice", Name: "Alice"})
	_ = st.UpsertCharacter(store.Character{ID: "arona", Name: "Arona"})

	ms, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(tmp, "msg.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	msgSvc := messaging.NewService(messaging.MessagingDeps{
		Store:    ms,
		NowSimMS: func() int64 { return 5000 },
		NameOf:   func(id string) string { return id },
	})

	// Mock OpenAI /models server advertising one model WITH thinkingLevels and one WITHOUT.
	modelsHits := 0
	mockModels := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			modelsHits++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []any{
					map[string]any{"id": "o3-plain"},
					map[string]any{"id": "r1-meta", "thinkingLevels": []any{"off", "low", "high"}, "thinkingDefault": "low"},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer mockModels.Close()
	_ = st.SaveProviderKey("openai", "sk-test", mockModels.URL+"/v1", "gpt-4o-mini")

	cfg := config.Config{DataDir: tmp, DefaultProv: "custom", DefaultModel: "m1"}
	srv := NewServer(cfg, st, sim.NewWorld(st), location.NewWorldMap(), nil, stage.NewManager(st), perception.NewTraceRing(), providers.NewClient(1), voices.NewClient("", ""), nil, wikiDir, "")
	srv.AttachMessagingService(ms, msgSvc)
	recDir := filepath.Join(tmp, "rec")
	srv.rec = recorder.New(recDir, true)
	srv.perception = perception.NewPerceptionEngine(perception.DefaultConfig(), st, nil, nil, nil, func() int64 { return 5000 })
	h := srv.Handler()

	// 1. Cold discovery runs on GET /kazusa/models WITHOUT ?refresh=1, and thinkingLevels is never guessed.
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, httptest.NewRequest(http.MethodGet, "/kazusa/models", nil))
	if getRec.Code != http.StatusOK {
		t.Fatalf("GET /kazusa/models failed: %d %s", getRec.Code, getRec.Body.String())
	}
	if modelsHits == 0 {
		t.Fatal("expected cold discovery to hit /models without ?refresh=1")
	}
	var mResp struct {
		Models []models.ModelOption `json:"models"`
	}
	if err := json.Unmarshal(getRec.Body.Bytes(), &mResp); err != nil {
		t.Fatal(err)
	}
	var plain, meta *models.ModelOption
	for i := range mResp.Models {
		if mResp.Models[i].Ref == "openai/o3-plain" {
			plain = &mResp.Models[i]
		}
		if mResp.Models[i].Ref == "openai/r1-meta" {
			meta = &mResp.Models[i]
		}
	}
	if plain == nil || len(plain.ThinkingLevels) != 0 {
		t.Fatalf("expected openai/o3-plain with NO heuristic thinkingLevels, got %+v", plain)
	}
	if meta == nil || len(meta.ThinkingLevels) != 3 || meta.ThinkingDefault != "low" {
		t.Fatalf("expected openai/r1-meta to preserve provider-reported thinkingLevels, got %+v", meta)
	}

	// 2. Strict POST /kazusa/model & /kazusa/thinking reject legacy aliases, unknown keys, agentId:"", and invalid level->400.
	badCases := []struct {
		path string
		body string
		want int
	}{
		{"/kazusa/model", `{"model":"openai/r1-meta"}`, http.StatusBadRequest},
		{"/kazusa/model", `{"ref":"openai/r1-meta","extra":true}`, http.StatusBadRequest},
		{"/kazusa/model", `{"ref":"openai/r1-meta","agentId":""}`, http.StatusBadRequest},
		{"/kazusa/model", `{"ref":"no-slash"}`, http.StatusBadRequest},
		{"/kazusa/thinking", `{"thinking":"low"}`, http.StatusBadRequest},
		{"/kazusa/thinking", `{"level":"low","extra":1}`, http.StatusBadRequest},
		{"/kazusa/thinking", `{"level":"low","agentId":""}`, http.StatusBadRequest},
		{"/kazusa/thinking", `{"level":"bogus"}`, http.StatusBadRequest},
	}
	for _, tc := range badCases {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))
		if w.Code != tc.want {
			t.Fatalf("%s %s: expected %d, got %d %s", tc.path, tc.body, tc.want, w.Code, w.Body.String())
		}
	}

	// 3. HookBeforeAgentRun & HookBeforeAgentReply reject empty sessionKey.
	runEv := &runtime.HookEvent{AgentID: "alice", RunID: "r1", Meta: map[string]any{}}
	srv.rt.Bus.Emit(context.Background(), runtime.HookBeforeAgentRun, runEv)
	if !runEv.Cancel {
		t.Fatal("expected HookBeforeAgentRun to cancel empty sessionKey")
	}
	repEv := &runtime.HookEvent{AgentID: "alice", RunID: "r2", Meta: map[string]any{"sessionKey": ""}}
	srv.rt.Bus.Emit(context.Background(), runtime.HookBeforeAgentReply, repEv)
	if !repEv.Cancel {
		t.Fatal("expected HookBeforeAgentReply to cancel empty sessionKey")
	}

	// 4. Separate kazusa-machine and kazusa-supervisor services + kazusa-welcome delivers once.
	ctx, cancel := context.WithCancel(context.Background())
	srv.rt.Start(ctx)
	time.Sleep(150 * time.Millisecond)
	snap := srv.rt.Snapshot()
	cancel()
	srv.rt.Stop()

	svcNames := map[string]bool{}
	for _, sv := range snap["services"].([]runtime.ServiceStatus) {
		svcNames[sv.ID] = true
	}
	if !svcNames["kazusa-machine"] || !svcNames["kazusa-supervisor"] || !svcNames["kazusa-welcome"] {
		t.Fatalf("expected separate kazusa-machine, kazusa-supervisor, and kazusa-welcome services, got %+v", svcNames)
	}
	chats := msgSvc.ListChats("user:sensei", "")
	if len(chats) != 1 {
		t.Fatalf("expected kazusa-welcome to create 1 welcome chat, got %d", len(chats))
	}
	if srv.milestonesMgr().Read()["welcome"] == "" {
		t.Fatal("expected welcome milestone reached after delivery")
	}
	// Starting again must NOT send a duplicate welcome.
	ctx2, cancel2 := context.WithCancel(context.Background())
	srv.rt.Start(ctx2)
	time.Sleep(100 * time.Millisecond)
	cancel2()
	srv.rt.Stop()
	wCID, err := messaging.CanonicalConversationID("user:sensei", chats[0].SessionKey)
	if err != nil {
		t.Fatal(err)
	}
	if got := ms.Page(wCID, "user:sensei", nil, 10).Messages; len(got) != 2 {
		t.Fatalf("expected exactly 2 welcome messages (no duplicate), got %d", len(got))
	}

	// 5. HookAfterToolCall RecordReply emits sessionKey, messageIds, replyTo (heard), and lastRead; skips empty messageIds.
	dmSk := "agent:alice:chat:direct:user:sensei"
	inMsg, err := msgSvc.Send("user:sensei", "Sensei", messaging.SendRequest{
		SessionKey: "chat:direct:alice",
		RequestID:  "in-1",
		Text:       "Hello Alice!",
	}, map[string]bool{"alice": true}, true)
	if err != nil {
		t.Fatal(err)
	}
	inKey := perception.StimulusKeySHA256(dmSk, inMsg.MessageID)
	msgSvc.MarkRead("alice", []string{inKey}, []string{dmSk})
	srv.rt.Bus.Emit(context.Background(), runtime.HookAfterToolCall, &runtime.HookEvent{
		AgentID: "alice", RunID: "r-skip", ToolName: "speak", SimTimeMS: 6100,
		Meta: map[string]any{"replySessionKey": dmSk, "messageIds": []string{}},
	})
	srv.rt.Bus.Emit(context.Background(), runtime.HookAfterToolCall, &runtime.HookEvent{
		AgentID: "alice", RunID: "r-ok", ToolName: "speak", SimTimeMS: 6200,
		Meta: map[string]any{"replySessionKey": dmSk, "messageIds": []string{"out-1"}, "turnKeys": []string{inKey}},
	})
	rawLines, err := os.ReadFile(filepath.Join(recDir, "replies.jsonl"))
	if err != nil {
		t.Fatalf("expected replies.jsonl written: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLines)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 recorded reply (empty messageIds skipped), got %d: %s", len(lines), string(rawLines))
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &entry); err != nil {
		t.Fatal(err)
	}
	if entry["sessionKey"] != dmSk || entry["lastRead"] != inMsg.MessageID {
		t.Fatalf("unexpected reply entry metadata: %+v", entry)
	}
	replyTo, _ := entry["replyTo"].([]any)
	if len(replyTo) != 1 || replyTo[0] != inMsg.MessageID {
		t.Fatalf("expected replyTo=[%q], got %+v", inMsg.MessageID, entry["replyTo"])
	}
}

type failingLedgerBackend struct{}

func (failingLedgerBackend) GetAgentJSON(_, _ string, _ any) bool { return false }
func (failingLedgerBackend) SetAgentJSON(_, _ string, _ any) error {
	return errors.New("disk full")
}
