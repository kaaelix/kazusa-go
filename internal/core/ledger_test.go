package core

import (
	"encoding/json"
	"testing"
)

type memLedgerBackend struct {
	data map[string][]byte
}

func (m *memLedgerBackend) GetAgentJSON(agentID, ns string, dst any) bool {
	b, ok := m.data[agentID+":"+ns]
	if !ok {
		return false
	}
	return json.Unmarshal(b, dst) == nil
}

func (m *memLedgerBackend) SetAgentJSON(agentID, ns string, val any) error {
	b, err := json.Marshal(val)
	if err != nil {
		return err
	}
	m.data[agentID+":"+ns] = b
	return nil
}

func TestLedgerStoreAppendReadCacheJournalAndForget(t *testing.T) {
	be := &memLedgerBackend{data: map[string][]byte{}}
	ls := NewLedgerStore(be)

	if err := ls.Append("kazusa", "tasks", "Started studying (30m)", 1_000, "task.started", map[string]any{"taskId": "t1"}); err != nil {
		t.Fatal(err)
	}
	if err := ls.Append("kazusa", "tasks", "Started eating cake (20m)", 5_000, "task.started", map[string]any{"taskId": "t2"}); err != nil {
		t.Fatal(err)
	}
	rows := ls.ReadRows("kazusa", "tasks", 2_000, 10)
	if len(rows) != 1 || rows[0].Text != "Started eating cake (20m)" {
		t.Fatalf("unexpected cutoff rows: %+v", rows)
	}
	if st := ls.Stats(); st.Hits == 0 {
		t.Fatalf("expected cache hit after append, got %+v", st)
	}
	j := ls.Journal("kazusa")
	if len(j) != 2 || j[0].Kind != "task.started" {
		t.Fatalf("unexpected journal rows: %+v", j)
	}
	ls.ForgetAgent("kazusa")
	if got := ls.ReadRows("kazusa", "tasks", 0, 10); len(got) != 0 {
		t.Fatalf("expected empty rows after forget, got %+v", got)
	}
}

func TestLedgerStoreJournalCapped(t *testing.T) {
	ls := NewLedgerStore(nil)
	for i := 0; i < maxLedgerRowsPerAgent+50; i++ {
		if err := ls.Append("arona", "tasks", "tick", int64(i), "task.started", map[string]any{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	j := ls.Journal("arona")
	if len(j) != maxLedgerRowsPerAgent {
		t.Fatalf("expected journal capped at %d, got %d", maxLedgerRowsPerAgent, len(j))
	}
	if j[0].SimTime != 50 || j[len(j)-1].SimTime != int64(maxLedgerRowsPerAgent+49) {
		t.Fatalf("unexpected journal bounds: first=%d last=%d", j[0].SimTime, j[len(j)-1].SimTime)
	}
}
