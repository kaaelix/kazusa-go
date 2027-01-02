package httpapi

import (
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

// TaskmanSupervisorConfig mirrors `config.taskman.supervisor` in `taskman/supervisor.ts`.
type TaskmanSupervisorConfig struct {
	Enabled          bool `json:"enabled"`
	IntervalMS       int  `json:"intervalMs"`
	MaxAgentsPerTick int  `json:"maxAgentsPerTick"`
}

// TaskmanPluginConfig mirrors `config.taskman` in `taskman/register.ts`.
type TaskmanPluginConfig struct {
	Categories  []taskman.TaskCategory  `json:"categories"`
	MinDuration float64                 `json:"minDuration"`
	Supervisor  TaskmanSupervisorConfig `json:"supervisor"`
}

func (s *Server) pluginConfig() *config.PluginConfig {
	s.pluginCfgMu.Lock()
	defer s.pluginCfgMu.Unlock()
	if s.pluginCfg == nil {
		s.pluginCfg = config.LoadPluginConfig(s.worldRootDir(), s.cfg.DataDir)
	}
	return s.pluginCfg
}

func (s *Server) pluginClockConfig() (startAtMS *int64, defaultSpeed *float64) {
	var raw struct {
		StartAt string   `json:"startAt"`
		Speed   *float64 `json:"speed"`
	}
	if !s.pluginConfig().Decode("clock", &raw) {
		return nil, nil
	}
	if raw.StartAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, raw.StartAt); err == nil {
			ms := t.UTC().UnixMilli()
			startAtMS = &ms
		}
	}
	if raw.Speed != nil && *raw.Speed >= 0 {
		sp := *raw.Speed
		defaultSpeed = &sp
	}
	return startAtMS, defaultSpeed
}

func (s *Server) pluginLocationConfig() location.LocationConfig {
	cfg := location.DefaultLocationConfig(s.wikiDir)
	var ov struct {
		TravelCategories   []string           `json:"travelCategories"`
		ListLimit          *int               `json:"listLimit"`
		Likelihood         map[string]float64 `json:"likelihood"`
		FallbackLikelihood map[string]string  `json:"fallbackLikelihood"`
		PassWindowMinutes  *float64           `json:"passWindowMinutes"`
		JudgmentTimeoutMS  *int               `json:"judgmentTimeoutMs"`
	}
	if s.pluginConfig().Decode("location", &ov) {
		merged := cfg
		if len(ov.TravelCategories) > 0 {
			merged.TravelCategories = ov.TravelCategories
		}
		if ov.ListLimit != nil {
			merged.ListLimit = *ov.ListLimit
		}
		if len(ov.Likelihood) > 0 {
			merged.Likelihood = ov.Likelihood
		}
		if len(ov.FallbackLikelihood) > 0 {
			merged.FallbackLikelihood = ov.FallbackLikelihood
		}
		if ov.PassWindowMinutes != nil {
			merged.PassWindowMinutes = *ov.PassWindowMinutes
		}
		if ov.JudgmentTimeoutMS != nil && *ov.JudgmentTimeoutMS > 0 {
			merged.JudgmentTimeoutMS = *ov.JudgmentTimeoutMS
		}
		if merged.WikiDir == "" || merged.Validate() == nil {
			return merged
		}
	}
	return cfg
}

func (s *Server) pluginDesiresConfig() desires.Config {
	cfg := desires.DefaultConfig()
	cand := cfg
	if s.pluginConfig().Decode("desires", &cand) {
		if desires.ValidateConfig(cand) == nil {
			return cand
		}
	}
	return cfg
}

func (s *Server) pluginTaskmanConfig() TaskmanPluginConfig {
	cfg := TaskmanPluginConfig{
		Categories:  taskman.AllCategories,
		MinDuration: 10,
		Supervisor: TaskmanSupervisorConfig{
			Enabled:          true,
			IntervalMS:       60_000,
			MaxAgentsPerTick: 2,
		},
	}
	s.pluginConfig().Decode("taskman", &cfg)
	if len(cfg.Categories) == 0 {
		cfg.Categories = taskman.AllCategories
	}
	if cfg.MinDuration < 1 {
		cfg.MinDuration = 10
	}
	if cfg.Supervisor.IntervalMS < 5_000 {
		cfg.Supervisor.IntervalMS = 60_000
	}
	if cfg.Supervisor.MaxAgentsPerTick < 1 {
		cfg.Supervisor.MaxAgentsPerTick = 2
	}
	return cfg
}

func (s *Server) pluginModelsConfig() models.ModelsConfig {
	cfg := models.DefaultModelsConfig()
	s.pluginConfig().Decode("models", &cfg)
	return cfg
}

func (s *Server) pluginMemoryConfig() memory.MemoryConfig {
	cfg := memory.DefaultMemoryConfig()
	cand := cfg
	if s.pluginConfig().Decode("memory", &cand) {
		if cand.Validate() == nil {
			return cand
		}
	}
	return cfg
}

func (s *Server) pluginSceneTimes() []scene.SceneTimeBand {
	var raw struct {
		Times []scene.SceneTimeBand `json:"times"`
	}
	if s.pluginConfig().Decode("scene", &raw) && len(raw.Times) > 0 {
		if valid, err := scene.ValidateSceneTimes(raw.Times); err == nil {
			return valid
		}
	}
	def, _ := scene.ValidateSceneTimes(nil)
	return def
}

func (s *Server) pluginContextConfig() contextengine.Config {
	cfg := contextengine.DefaultConfig()
	s.pluginConfig().Decode("contextEngine", &cfg)
	return cfg
}

func (s *Server) pluginPerceptionConfig() perception.Config {
	cfg := perception.DefaultConfig()
	s.pluginConfig().Decode("perception", &cfg)
	return cfg
}

func (s *Server) pluginStageConfig() (stage.StageConfig, bool) {
	cfg := stage.DefaultStageConfig()
	if !s.pluginConfig().Decode("stage", &cfg) {
		return cfg, false
	}
	return cfg, true
}

func (s *Server) contextBaseSettings() contextengine.ContextSettings {
	base := contextengine.DefaultContextSettings(s.cfg.MaxConcurrent)
	if ctxCfg := s.pluginContextConfig(); ctxCfg.MaxContextTokens != 0 {
		base.MaxContextTokens = ctxCfg.MaxContextTokens
	}
	memCfg := s.pluginMemoryConfig()
	if memCfg.MaxTokens > 0 {
		base.OnYourMindTokens = memCfg.MaxTokens
	}
	if memCfg.RosterLimit > 0 {
		base.PeopleLimit = memCfg.RosterLimit
	}
	if locCfg := s.pluginLocationConfig(); locCfg.ListLimit > 0 {
		base.PlacesLimit = locCfg.ListLimit
	}
	return base
}

func (s *Server) pluginSimulationConfig() perception.SimulationSettings {
	cfg := perception.DefaultSimulationSettings()
	tm := s.pluginTaskmanConfig()
	if tm.MinDuration >= 1 {
		cfg.MinActivityMinutes = tm.MinDuration
	}
	var ov perception.SimulationOverrides
	if s.pluginConfig().Decode("simulation", &ov) {
		if valid, err := perception.ValidateSimulationOverrides(ov); err == nil {
			if valid.SlowAfterHours != nil {
				cfg.SlowAfterHours = valid.SlowAfterHours
			}
			if valid.SlowTurnMinutes != nil {
				cfg.SlowTurnMinutes = *valid.SlowTurnMinutes
			}
			if valid.MinActivityMinutes != nil {
				cfg.MinActivityMinutes = *valid.MinActivityMinutes
			}
		}
	}
	return cfg
}
