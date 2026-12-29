package memory

import (
	"fmt"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type Reflection struct {
	About   string `json:"about"`
	Summary string `json:"summary,omitempty"`
	Add     string `json:"add,omitempty"`
	Dream   string `json:"dream,omitempty"`
}

type SleepRun struct {
	ID          string       `json:"id"`
	AtMS        int64        `json:"atMs"`
	Reflections []Reflection `json:"reflections"`
	DiaryEntry  string       `json:"diaryEntry"`
}

type SleepState struct {
	Runs []SleepRun `json:"runs"`
}

const maxSleepRunsKept = 10

// ConsolidateSleep performs bedtime consolidation: writes diary & reflections to SQLite and keeps bounded run history.
func ConsolidateSleep(st *store.Store, agentID string, simTimeMS int64, reflections []Reflection, diary string) (SleepRun, error) {
	for _, r := range reflections {
		topic := r.About
		if topic == "" {
			topic = "reflection"
		}
		text := r.Add
		if text == "" {
			text = r.Summary
		}
		if text != "" {
			_ = st.AppendMemory(agentID, topic, text, simTimeMS)
		}
		if r.Dream != "" {
			_ = st.AppendMemory(agentID, "dream", r.Dream, simTimeMS)
		}
	}
	if diary != "" {
		day := time.UnixMilli(simTimeMS).UTC().Format("2006-01-02")
		_ = st.AppendMemory(agentID, "diary:"+day, diary, simTimeMS)
	}

	var state SleepState
	_ = st.GetAgentJSON(agentID, "sleep", &state)
	run := SleepRun{
		ID:          fmt.Sprintf("sleep_%d", simTimeMS),
		AtMS:        simTimeMS,
		Reflections: reflections,
		DiaryEntry:  diary,
	}
	state.Runs = append([]SleepRun{run}, state.Runs...)
	if len(state.Runs) > maxSleepRunsKept {
		state.Runs = state.Runs[:maxSleepRunsKept]
	}
	return run, st.SetAgentJSON(agentID, "sleep", state)
}
