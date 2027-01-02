package desires

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"sync"
)

var nameRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// ValidateConfig validates a desires Config matching `DESIRES_CONFIG` superRefine rules in `desires/config.ts`.
func ValidateConfig(cfg Config) error {
	if len(cfg.States) < 2 {
		return fmt.Errorf("states must have at least 2 entries")
	}
	if len(cfg.Catalog) < 1 {
		return fmt.Errorf("catalog must have at least 1 entry")
	}
	if cfg.States[0].Min != 0 {
		return fmt.Errorf("the first state must start at 0")
	}
	seenStates := make(map[string]bool, len(cfg.States))
	for i, st := range cfg.States {
		if !nameRe.MatchString(st.Name) {
			return fmt.Errorf("invalid state name %q", st.Name)
		}
		if math.IsNaN(st.Min) || math.IsInf(st.Min, 0) || math.IsNaN(st.Level) || math.IsInf(st.Level, 0) ||
			st.Min < 0 || st.Min > 100 || st.Level < 0 || st.Level > 100 {
			return fmt.Errorf("state %q bounds must be within 0..100", st.Name)
		}
		if seenStates[st.Name] {
			return fmt.Errorf("names must be unique: duplicate state %q", st.Name)
		}
		seenStates[st.Name] = true
		if i+1 < len(cfg.States) {
			next := cfg.States[i+1]
			if next.Min <= st.Min {
				return fmt.Errorf("state minimums must be strictly ascending")
			}
			if st.Level < st.Min || st.Level >= next.Min {
				return fmt.Errorf("a state's level must fall inside that state")
			}
		} else if st.Level < st.Min {
			return fmt.Errorf("a state's level must fall inside that state")
		}
	}
	if !seenStates[cfg.Initial] {
		return fmt.Errorf("initial must name a configured state")
	}
	seenCat := make(map[string]bool, len(cfg.Catalog))
	for _, d := range cfg.Catalog {
		if !nameRe.MatchString(d.Name) {
			return fmt.Errorf("invalid desire name %q", d.Name)
		}
		if strings.TrimSpace(d.Description) == "" {
			return fmt.Errorf("desire %q requires a description", d.Name)
		}
		if math.IsNaN(d.Drain) || math.IsInf(d.Drain, 0) || d.Drain < 0 {
			return fmt.Errorf("desire %q drain must be non-negative", d.Name)
		}
		if seenCat[d.Name] {
			return fmt.Errorf("names must be unique: duplicate desire %q", d.Name)
		}
		seenCat[d.Name] = true
	}
	return nil
}

// Service manages desire records, change notifications, and the HTTP endpoint (`desires/http.ts`).
type Service struct {
	mu        sync.Mutex
	Config    Config
	Entries   func() map[string]DesireRecord
	Cast      func() []string
	listeners []func(agentID string, rec DesireRecord)
}

func (s *Service) OnChange(fn func(agentID string, rec DesireRecord)) {
	s.mu.Lock()
	s.listeners = append(s.listeners, fn)
	s.mu.Unlock()
}

func (s *Service) Notify(agentID string, rec DesireRecord) {
	s.mu.Lock()
	list := append(([]func(string, DesireRecord))(nil), s.listeners...)
	s.mu.Unlock()
	for _, fn := range list {
		func() {
			defer func() { _ = recover() }()
			fn(agentID, rec)
		}()
	}
}

type DesiresResponse struct {
	Config  Config                  `json:"config"`
	Records map[string]DesireRecord `json:"records"`
}

func (s *Service) RegisterHTTP(mux *http.ServeMux) {
	mux.HandleFunc("GET /kazusa/desires", func(w http.ResponseWriter, r *http.Request) {
		stored := make(map[string]DesireRecord)
		if s.Entries != nil {
			stored = s.Entries()
		}
		normalize := func(rec DesireRecord) DesireRecord {
			if rec.Levels == nil {
				rec.Levels = map[string]float64{}
			}
			if rec.Drain == nil {
				rec.Drain = map[string]float64{}
			}
			if rec.Effects != nil && rec.Effects.ByDesire == nil {
				rec.Effects.ByDesire = map[string]DesireEffect{}
			}
			return rec
		}
		records := make(map[string]DesireRecord)
		if s.Cast != nil {
			for _, id := range s.Cast() {
				if rec, ok := stored[id]; ok {
					records[id] = normalize(rec)
				}
			}
		} else {
			for id, rec := range stored {
				records[id] = normalize(rec)
			}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(DesiresResponse{
			Config:  s.Config,
			Records: records,
		})
	})
}
