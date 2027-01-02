package models

import (
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type ModelSelection struct {
	Model         string            `json:"model,omitempty"`
	Thinking      string            `json:"thinking,omitempty"`
	Decision      string            `json:"decision,omitempty"`
	Embedding     string            `json:"embedding,omitempty"`
	Picture       string            `json:"picture,omitempty"`
	Voice         string            `json:"voice,omitempty"`
	Translation   string            `json:"translation,omitempty"`
	VoiceWhen     string            `json:"voiceWhen,omitempty"`
	VoiceLanguage string            `json:"voiceLanguage,omitempty"`
	Addresses     map[string]string `json:"addresses,omitempty"`
}

func SplitModelRef(ref string) (provider, model string, ok bool) {
	p, m, found := strings.Cut(ref, "/")
	if !found || p == "" || m == "" {
		return "", "", false
	}
	return p, m, true
}

func mergeSelections(base, override ModelSelection) ModelSelection {
	out := base
	if override.Model != "" {
		out.Model = override.Model
	}
	if override.Thinking != "" {
		out.Thinking = override.Thinking
	}
	if override.Decision != "" {
		out.Decision = override.Decision
	}
	if override.Embedding != "" {
		out.Embedding = override.Embedding
	}
	if override.Picture != "" {
		out.Picture = override.Picture
	}
	if override.Voice != "" {
		out.Voice = override.Voice
	}
	if override.Translation != "" {
		out.Translation = override.Translation
	}
	if override.VoiceWhen != "" {
		out.VoiceWhen = override.VoiceWhen
	}
	if override.VoiceLanguage != "" {
		out.VoiceLanguage = override.VoiceLanguage
	}
	if len(override.Addresses) > 0 {
		// Shallow-replace addresses matching `models/selection.ts:81-86`.
		out.Addresses = make(map[string]string, len(override.Addresses))
		for k, v := range override.Addresses {
			out.Addresses[k] = v
		}
	} else if len(base.Addresses) > 0 {
		out.Addresses = make(map[string]string, len(base.Addresses))
		for k, v := range base.Addresses {
			out.Addresses[k] = v
		}
	}
	return out
}

// SelectionStore mirrors `createModelSelection` in kazusa-ref `models/selection.ts`.
type SelectionStore struct {
	mu    sync.RWMutex
	store *store.Store
	all   map[string]ModelSelection
}

func NewSelectionStore(st *store.Store) *SelectionStore {
	s := &SelectionStore{
		store: st,
		all:   make(map[string]ModelSelection),
	}
	_ = st.GetWorldJSON("models", &s.all)
	return s
}

func scopeKey(agentID string) string {
	if agentID == "" {
		return "world"
	}
	return "agent:" + agentID
}

func (s *SelectionStore) Overrides(agentID string) ModelSelection {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.all[scopeKey(agentID)]
}

func (s *SelectionStore) Read(agentID string) ModelSelection {
	s.mu.RLock()
	defer s.mu.RUnlock()
	world := s.all["world"]
	if agentID == "" {
		return world
	}
	return mergeSelections(world, s.all[scopeKey(agentID)])
}

// ClearFields names optional selection fields to clear during UpdateWithClearFields.
type ClearFields struct {
	Model         bool
	Thinking      bool
	Decision      bool
	Embedding     bool
	Picture       bool
	Voice         bool
	Translation   bool
	VoiceWhen     bool
	VoiceLanguage bool
	Addresses     bool
}

func (s *SelectionStore) UpdateWithClearFields(agentID string, patch ModelSelection, clears ClearFields) (ModelSelection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := scopeKey(agentID)
	next := mergeSelections(s.all[key], patch)
	if clears.Model {
		next.Model = ""
	}
	if clears.Thinking {
		next.Thinking = ""
	}
	if clears.Decision {
		next.Decision = ""
	}
	if clears.Embedding {
		next.Embedding = ""
	}
	if clears.Picture {
		next.Picture = ""
	}
	if clears.Voice {
		next.Voice = ""
	}
	if clears.Translation {
		next.Translation = ""
	}
	if clears.VoiceWhen {
		next.VoiceWhen = ""
	}
	if clears.VoiceLanguage {
		next.VoiceLanguage = ""
	}
	if clears.Addresses {
		next.Addresses = nil
	}
	prev, hadPrev := s.all[key]
	isEmpty := next.Model == "" && next.Thinking == "" && next.Decision == "" &&
		next.Embedding == "" && next.Picture == "" && next.Voice == "" &&
		next.Translation == "" && next.VoiceWhen == "" && next.VoiceLanguage == "" &&
		len(next.Addresses) == 0
	if isEmpty {
		delete(s.all, key)
	} else {
		s.all[key] = next
	}
	if err := s.store.SetWorldJSON("models", s.all); err != nil {
		if hadPrev {
			s.all[key] = prev
		} else {
			delete(s.all, key)
		}
		return ModelSelection{}, err
	}
	return next, nil
}

func (s *SelectionStore) UpdateWithClears(agentID string, patch ModelSelection, clearModel, clearThinking bool) (ModelSelection, error) {
	return s.UpdateWithClearFields(agentID, patch, ClearFields{Model: clearModel, Thinking: clearThinking})
}

func (s *SelectionStore) Update(agentID string, patch ModelSelection) (ModelSelection, error) {
	return s.UpdateWithClears(agentID, patch, false, false)
}

// DeleteScope removes a character's model override scope (`state.ts` forget).
func (s *SelectionStore) DeleteScope(agentID string) error {
	if agentID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := scopeKey(agentID)
	if _, ok := s.all[key]; !ok {
		return nil
	}
	prev := s.all[key]
	delete(s.all, key)
	if err := s.store.SetWorldJSON("models", s.all); err != nil {
		s.all[key] = prev
		return err
	}
	return nil
}

func (s *SelectionStore) PickedProviders() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := make(map[string]bool)
	for _, sel := range s.all {
		for _, ref := range []string{sel.Model, sel.Decision, sel.Embedding, sel.Picture, sel.Translation} {
			if p, _, ok := SplitModelRef(ref); ok {
				seen[p] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	return out
}
