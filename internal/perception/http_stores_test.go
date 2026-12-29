package perception_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/store"
)

func TestPerceptionStoresLazyDecisions(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "state.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}

	ps := perception.OpenPerceptionStores(st, tmp)
	defer ps.Close()

	// Decisions DB should not exist before first decision call.
	decPath := filepath.Join(tmp, "kazusa", "decisions.sqlite")
	if _, err := os.Stat(decPath); err == nil {
		t.Fatal("expected decisions.sqlite to open lazily")
	}

	inbox := ps.LoadInbox("kazusa")
	inbox.Pending = append(inbox.Pending, perception.PendingItem{ID: "m1", SessionKey: "agent:kazusa:chat:direct:u", Text: "hi"})
	if err := ps.SaveInbox("kazusa", inbox); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(decPath); err == nil {
		t.Fatal("inbox save should not open decisions.sqlite")
	}

	if err := ps.RecordDecision("kazusa", perception.DecisionRecord{SimTime: 1000, WallTime: 2000, Outcome: "reply"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(decPath); err != nil {
		t.Fatalf("expected decisions.sqlite created on first record: %v", err)
	}
	rows, err := ps.DecisionWindow(perception.DecisionWindow{Limit: 10})
	if err != nil || len(rows) != 1 || rows[0].AgentID != "kazusa" {
		t.Fatalf("unexpected window: %+v err=%v", rows, err)
	}
}

func TestBrainHTTPAndTrace(t *testing.T) {
	cont := perception.NewContinuations()
	cont.Request("kazusa", "keep going", 3)
	aborted := ""
	mux := http.NewServeMux()
	perception.RegisterBrainHTTP(mux, perception.BrainHTTPDeps{
		AgentIDs:      func() []string { return []string{"kazusa", "arona"} },
		Continuations: cont,
		AbortRun: func(agentID, sessionKey string, settleMS int, reason string) perception.AbortResult {
			aborted = agentID + ":" + sessionKey + ":" + reason
			return perception.AbortResult{Aborted: true, Drained: true}
		},
	})
	perception.RegisterBrainTraceHTTP(mux, perception.BrainTraceHTTPDeps{
		AgentIDs:      func() []string { return []string{"kazusa", "arona"} },
		IsSystemAgent: func(id string) bool { return id == "arona" },
		IsViewerOwner: func(r *http.Request) bool { return r.Header.Get("X-Owner") == "1" },
		ReadTranscriptRows: func(_, _ string) []perception.TranscriptRow {
			return []perception.TranscriptRow{
				{EntryID: "1", Role: "user", Content: "hi", TS: 10},
				{EntryID: "2", Role: "assistant", Content: "hello", TS: 11, RunID: "r1"},
			}
		},
	})

	body, _ := json.Marshal(map[string]string{"agentId": "kazusa"})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/kazusa/brain/abort", bytes.NewReader(body)))
	if rec.Code != 200 || aborted != "kazusa:agent:kazusa:brain:operator" {
		t.Fatalf("abort failed: %d %s aborted=%q", rec.Code, rec.Body.String(), aborted)
	}
	if _, ok := cont.Take("kazusa"); ok {
		t.Fatal("expected abort to clear continuation")
	}

	// Non-owner blocked from system agent trace
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/brain/trace?id=arona", nil))
	if rec.Code != 403 {
		t.Fatalf("expected 403 for system agent trace, got %d", rec.Code)
	}

	// Valid trace returns newest-first
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/kazusa/brain/trace?id=kazusa&limit=5", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"total":1`) {
		t.Fatalf("trace failed: %d %s", rec.Code, rec.Body.String())
	}
}
