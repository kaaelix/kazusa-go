package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/runtime"
)

func TestAssembleOpenClawMessagesCacheSplitAndOrder(t *testing.T) {
	srv := &Server{}
	staticSys := "You are Kazusa Kyouyama.\n\n## Character Identity\nAfter-School Sweets Club."
	blocks := []promptSection{
		{text: "Your lasting memories and plans\n\nMet Airi at the bakery.", optional: true, maxTok: 1200},
		{text: "[Mon 2026-12-28 00:00] Recent Activities\n\nPatrolled Trinity.", optional: true, maxTok: 1600},
		{text: "## Other Chats\n- Sweets Club (2 unread)", optional: true, maxTok: 800},
		{text: "## Conversation Context\n[Airi] Mint choco?", optional: true, maxTok: 1200},
		{text: "## Situation\nSim Time: Tue 2026-12-29 10:00\nWhere you are: Sweets Club Room", optional: false, maxTok: 2000},
		{text: "## On Your Mind\nCath Palug rumors", optional: true, maxTok: 1500},
		{text: "Voice anchor: dry, affectionate", optional: true, maxTok: 400},
	}
	sys, msgs, maxCtx := srv.assembleOpenClawMessages("kazusa-kyouyama", staticSys, blocks, "[Airi] Want parfait?")
	if maxCtx < 6_000 {
		t.Fatalf("expected maxCtx >= 6000, got %d", maxCtx)
	}
	if strings.Contains(sys, "Sim Time:") {
		t.Fatalf("system prompt must stay static without Sim Time for prompt cache parity, got: %q", sys)
	}
	if len(msgs) != 9 {
		t.Fatalf("expected 1 system + 7 context blocks + 1 active turn = 9 messages, got %d", len(msgs))
	}
	if msgs[0].Role != "system" || msgs[0].Content != staticSys {
		t.Fatalf("msgs[0] should be invariant static system prompt, got role=%s", msgs[0].Role)
	}
	// Verify exact slower-to-faster OpenClaw/Kazusa order: memory -> activities -> inbox -> tail -> situation -> mind -> voice-anchor -> turn.
	wants := []string{
		"Your lasting memories",
		"Recent Activities",
		"Other Chats",
		"Conversation Context",
		"Sim Time:",
		"On Your Mind",
		"Voice anchor:",
		"Want parfait?",
	}
	for i, w := range wants {
		if msgs[i+1].Role != "user" || !strings.Contains(msgs[i+1].Content, w) {
			t.Fatalf("msgs[%d] expected user message containing %q, got role=%s content=%q", i+1, w, msgs[i+1].Role, msgs[i+1].Content)
		}
	}
}

func TestOpenClawCompactionHooksRegistered(t *testing.T) {
	hasBefore, hasAfter := false, false
	for _, h := range runtime.AllHooks {
		if h == runtime.HookBeforeCompaction {
			hasBefore = true
		}
		if h == runtime.HookAfterCompaction {
			hasAfter = true
		}
	}
	if !hasBefore || !hasAfter {
		t.Fatalf("expected before_compaction and after_compaction in runtime.AllHooks, got before=%v after=%v", hasBefore, hasAfter)
	}
}

func TestCallJevSystemOneEndpoint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/systemone" {
			t.Errorf("expected /v1/systemone, got %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("missing auth header")
		}
		var body struct {
			Model     string         `json:"model"`
			State     string         `json:"state"`
			Questions map[string]any `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode systemone body: %v", err)
		}
		if body.Model != "jev-1.14.0" || body.State == "" || len(body.Questions) != 3 {
			t.Errorf("invalid systemone payload: %+v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "jev-1.14.0",
			"answers": map[string]any{
				"need":     map[string]any{"type": "choice", "choice": "ASK"},
				"pull":     map[string]any{"type": "choice", "choice": "FRIEND"},
				"tune_out": map[string]any{"type": "noul", "noul": 0.1},
			},
			"usage": map[string]any{"input_tokens": 420, "output_tokens": 95, "cost": 0.0012},
		})
	}))
	defer srv.Close()

	ans, ju, err := callJevEvaluate(context.Background(), srv.URL+"/v1/systemone", "test-key", "jev-1.14.0", `{"msg":"coffee?"}`, map[string]any{
		"need":     map[string]any{"type": "choice", "instructions": "Need?", "criteria": map[string]string{"NOTHING": "none", "ASK": "question"}},
		"pull":     map[string]any{"type": "choice", "instructions": "Pull?", "criteria": map[string]string{"NONE": "none", "FRIEND": "friend"}},
		"tune_out": map[string]any{"type": "noul", "instructions": "Tune out?"},
	})
	if err != nil {
		t.Fatalf("callJevEvaluate failed: %v", err)
	}
	if jevAnswerChoice(ans, "need") != "ASK" || jevAnswerChoice(ans, "pull") != "FRIEND" || jevAnswerBool(ans, "tune_out") {
		t.Fatalf("unexpected parsed SystemOne answers: %+v", ans)
	}
	if ju.InputTokens != 420 || ju.OutputTokens != 95 || !ju.HasCost || ju.Cost < 0.001 {
		t.Fatalf("unexpected parsed SystemOne usage: %+v", ju)
	}
}
