package httpapi

import (
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

// OpeningLines matches OPENING_LINES in kazusa-ref `messaging/messaging.ts` (#280):
// the first 10 lines of a huddle reach a slowed character immediately.
const openingHuddleLines = 10

func (s *Server) simulationSettings() *perception.SimulationSettingsStore {
	s.simSettingsMu.Lock()
	defer s.simSettingsMu.Unlock()
	if s.simSettings == nil {
		s.simSettings = perception.NewSimulationSettingsStoreWithBase(s.store, s.pluginSimulationConfig())
	}
	return s.simSettings
}

var paceMu sync.Mutex

func (s *Server) notePlayerContact(agentID string, simMS int64) {
	if s.store == nil || agentID == "" || simMS == clock.NEVER {
		return
	}
	paceMu.Lock()
	defer paceMu.Unlock()
	var pace perception.PaceRecord
	has := s.store.GetAgentJSON(agentID, "pace", &pace)
	if !has || pace.PlayerAt == clock.NEVER || simMS > pace.PlayerAt {
		pace.PlayerAt = simMS
		_ = s.store.SetAgentJSON(agentID, "pace", pace)
	}
}

func (s *Server) noteTurnStarted(agentID string, simMS int64) {
	if s.store == nil || agentID == "" || simMS == clock.NEVER {
		return
	}
	paceMu.Lock()
	defer paceMu.Unlock()
	var pace perception.PaceRecord
	has := s.store.GetAgentJSON(agentID, "pace", &pace)
	if !has || pace.PlayerAt == clock.NEVER {
		pace.PlayerAt = simMS
	}
	pace.TurnAt = simMS
	_ = s.store.SetAgentJSON(agentID, "pace", pace)
}

func (s *Server) clearTurnAt(agentID string) {
	if s.store == nil || agentID == "" {
		return
	}
	paceMu.Lock()
	defer paceMu.Unlock()
	var pace perception.PaceRecord
	if !s.store.GetAgentJSON(agentID, "pace", &pace) || pace.TurnAt == clock.NEVER {
		return
	}
	pace.TurnAt = clock.NEVER
	_ = s.store.SetAgentJSON(agentID, "pace", pace)
}

// slowedUntil returns (notBeforeMS, true) when agentID is slowed per #280 (`perception/pace.ts`),
// or (0, false) when running at full pace.
func (s *Server) slowedUntil(agentID string, nowMS int64) (int64, bool) {
	if s.store == nil || agentID == "" || nowMS == clock.NEVER {
		return 0, false
	}
	meta := s.loadWorldMeta()
	if meta.SystemAgent != "" && agentID == meta.SystemAgent {
		return 0, false
	}
	if strings.HasPrefix(agentID, "user:") || strings.HasPrefix(agentID, "guest:") || agentID == "owner" {
		return 0, false
	}
	paceMu.Lock()
	var pace perception.PaceRecord
	has := s.store.GetAgentJSON(agentID, "pace", &pace)
	if !has || pace.PlayerAt == clock.NEVER {
		// Fresh character starts at full pace (`perception/perception.ts:1974`).
		pace.PlayerAt = nowMS
		pace.TurnAt = clock.NEVER
		_ = s.store.SetAgentJSON(agentID, "pace", pace)
		paceMu.Unlock()
		return 0, false
	}
	paceMu.Unlock()
	var t taskman.ActiveTask
	sleeping := false
	var endAt int64
	if s.store.GetAgentJSON(agentID, "task", &t) && t.ID != "" {
		sleeping = t.Type == taskman.CatSleeping
		endAt = t.EndAtMS
	}
	return perception.SlowedUntil(pace, s.simulationSettings().Effective(), sleeping, endAt, nowMS)
}

func (s *Server) isHuddleOpening(chatID string) bool {
	if s.msgStore == nil || !strings.HasPrefix(chatID, "huddle:") {
		return false
	}
	return s.msgStore.LinesUpTo(chatID, 1<<62) <= openingHuddleLines
}
