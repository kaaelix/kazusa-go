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
		out.Addresses = make(map[string]string, len(base.Addresses)+len(override.Addresses))
		for k, v := range base.Addresses {
			out.Addresses[k] = v
		}
		for k, v := range override.Addresses {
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

func (s *SelectionStore) UpdateWithClears(agentID string, patch ModelSelection, clearModel, clearThinking bool) (ModelSelection, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := scopeKey(agentID)
	next := mergeSelections(s.all[key], patch)
	if clearModel {
		next.Model = ""
	}
	if clearThinking {
		next.Thinking = ""
	}
	s.all[key] = next
	return next, s.store.SetWorldJSON("models", s.all)
}

func (s *SelectionStore) Update(agentID string, patch ModelSelection) (ModelSelection, error) {
	return s.UpdateWithClears(agentID, patch, false, false)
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
