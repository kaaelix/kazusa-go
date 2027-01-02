package memory

import (
	"fmt"
	"net/http"

	"github.com/f1yingbanana/kazusa-go/internal/httphelper"
	"github.com/f1yingbanana/kazusa-go/internal/models"
)

const (
	openAISmallModel  = "openai/text-embedding-3-small"
	openAILargeModel  = "openai/text-embedding-3-large"
	embeddingModelOff = "off"
)

// EmbeddingChoice mirrors `EmbeddingChoice` in kazusa-ref `memory/embedding-models.ts`.
type EmbeddingChoice struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Name     string `json:"name"`
	BaseURL  string `json:"baseUrl"`
	Vectors  string `json:"vectors"`
}

// Ref returns `<provider>/<model>`.
func (c EmbeddingChoice) Ref() string {
	return c.Provider + "/" + c.Model
}

// EmbeddingModelsCatalog mirrors `EMBEDDING_MODELS` (alphabetical by provider).
var EmbeddingModelsCatalog = []EmbeddingChoice{
	{
		Provider: "google",
		Model:    "gemini-embedding-001",
		Name:     "Gemini Embedding",
		BaseURL:  "https://generativelanguage.googleapis.com/v1beta/openai",
		Vectors:  "google/gemini-embedding-001",
	},
	{
		Provider: "mistral",
		Model:    "mistral-embed",
		Name:     "Mistral Embed",
		BaseURL:  "https://api.mistral.ai/v1",
		Vectors:  "mistral/mistral-embed",
	},
	{
		Provider: "openai",
		Model:    "text-embedding-3-small",
		Name:     "text-embedding-3-small",
		BaseURL:  "https://api.openai.com/v1",
		Vectors:  openAISmallModel,
	},
	{
		Provider: "openai",
		Model:    "text-embedding-3-large",
		Name:     "text-embedding-3-large",
		BaseURL:  "https://api.openai.com/v1",
		Vectors:  openAILargeModel,
	},
	{
		Provider: "openrp",
		Model:    openAISmallModel,
		Name:     "text-embedding-3-small",
		BaseURL:  "https://openrp.ai/api/v1",
		Vectors:  openAISmallModel,
	},
	{
		Provider: "openrp",
		Model:    openAILargeModel,
		Name:     "text-embedding-3-large",
		BaseURL:  "https://openrp.ai/api/v1",
		Vectors:  openAILargeModel,
	},
	{
		Provider: "openrouter",
		Model:    openAISmallModel,
		Name:     "text-embedding-3-small",
		BaseURL:  "https://openrouter.ai/api/v1",
		Vectors:  openAISmallModel,
	},
	{
		Provider: "openrouter",
		Model:    openAILargeModel,
		Name:     "text-embedding-3-large",
		BaseURL:  "https://openrouter.ai/api/v1",
		Vectors:  openAILargeModel,
	},
}

// ConfiguredChoice mirrors `configuredChoice` in kazusa-ref `memory/embedding-models.ts`.
func ConfiguredChoice(cfg EmbeddingConfig) EmbeddingChoice {
	for _, c := range EmbeddingModelsCatalog {
		if c.Provider == cfg.Provider && c.Model == cfg.Model {
			return c
		}
	}
	return EmbeddingChoice{
		Provider: cfg.Provider,
		Model:    cfg.Model,
		Name:     cfg.Model,
		BaseURL:  cfg.BaseURL,
		Vectors:  cfg.Model,
	}
}

// CustomEmbeddingModel describes a user-supplied OpenAI-compatible embedding model.
type CustomEmbeddingModel struct {
	Provider string
	ID       string
	Name     string
	Address  string
}

// EmbeddingModelOption mirrors `EmbeddingModelOption` on the wire.
type EmbeddingModelOption struct {
	Ref               string `json:"ref"`
	Provider          string `json:"provider"`
	Name              string `json:"name"`
	Vectors           string `json:"vectors"`
	Available         bool   `json:"available"`
	UnavailableReason string `json:"unavailableReason,omitempty"`
}

// EmbeddingProgress mirrors `{ embedded, total }`.
type EmbeddingProgress struct {
	Embedded int `json:"embedded"`
	Total    int `json:"total"`
}

// EmbeddingModelsResponse mirrors `EmbeddingModelsResponse` on the wire.
type EmbeddingModelsResponse struct {
	Current    string                 `json:"current,omitempty"`
	Configured string                 `json:"configured"`
	Options    []EmbeddingModelOption `json:"options"`
	Progress   EmbeddingProgress      `json:"progress"`
}

// EmbeddingModelsDeps configures `EmbeddingModelsService`.
type EmbeddingModelsDeps struct {
	ReadSelection   func() string // "" or "off" or "<provider>/<model>"
	UpdateSelection func(ref string) error
	Configured      EmbeddingChoice
	PreferredModels []string
	PreferredProvs  []string
	UseVectors      func(vectors string)
	Progress        func() EmbeddingProgress
	FillIn          func()
	KeyConfigured   func(provider string) bool
	Custom           func() []CustomEmbeddingModel
	CustomProviders  map[string]bool
	IsCustomProvider func(provider string) bool
}

// EmbeddingModelsService mirrors `registerEmbeddingModels` in `memory/embedding-models.ts`.
type EmbeddingModelsService struct {
	deps EmbeddingModelsDeps
}

func NewEmbeddingModelsService(deps EmbeddingModelsDeps) *EmbeddingModelsService {
	return &EmbeddingModelsService{deps: deps}
}

func (s *EmbeddingModelsService) choices() []EmbeddingChoice {
	out := append([]EmbeddingChoice(nil), EmbeddingModelsCatalog...)
	cfgRef := s.deps.Configured.Ref()
	found := false
	for _, c := range out {
		if c.Ref() == cfgRef {
			found = true
			break
		}
	}
	if !found && s.deps.Configured.Model != "" {
		out = append(out, s.deps.Configured)
	}
	if s.deps.Custom != nil {
		for _, cm := range s.deps.Custom() {
			out = append(out, EmbeddingChoice{
				Provider: cm.Provider,
				Model:    cm.ID,
				Name:     cm.Name,
				BaseURL:  cm.Address,
				Vectors:  cm.ID + "@" + cm.Address,
			})
		}
	}
	return out
}

// Usable reports whether the choice's provider has a configured API key.
func (s *EmbeddingModelsService) Usable(c EmbeddingChoice) bool {
	return s.deps.KeyConfigured != nil && s.deps.KeyConfigured(c.Provider)
}

func (s *EmbeddingModelsService) unpicked() EmbeddingChoice {
	cfg := s.deps.Configured
	byHand := true
	for _, c := range EmbeddingModelsCatalog {
		if c.Ref() == cfg.Ref() {
			byHand = false
			break
		}
	}
	if byHand && s.Usable(cfg) {
		return cfg
	}
	var ready []EmbeddingChoice
	for _, c := range s.choices() {
		if s.Usable(c) {
			ready = append(ready, c)
		}
	}
	if len(ready) > 0 && (len(s.deps.PreferredModels) > 0 || len(s.deps.PreferredProvs) > 0) {
		cands := make([]models.Candidate, len(ready))
		for i, c := range ready {
			cands[i] = models.Candidate{Provider: c.Provider, ID: c.Model, Name: c.Name, Ref: c.Ref(), Available: true}
		}
		if pick, ok := models.Preferred(cands, s.deps.PreferredModels, s.deps.PreferredProvs); ok {
			for _, c := range ready {
				if c.Ref() == pick.Ref {
					return c
				}
			}
		}
	}
	for _, c := range ready {
		if s.deps.CustomProviders[c.Provider] || (s.deps.IsCustomProvider != nil && s.deps.IsCustomProvider(c.Provider)) {
			return c
		}
	}
	return cfg
}

// Current returns the active embedding choice, or nil when disabled (`off`).
func (s *EmbeddingModelsService) Current() *EmbeddingChoice {
	sel := ""
	if s.deps.ReadSelection != nil {
		sel = s.deps.ReadSelection()
	}
	if sel == embeddingModelOff {
		return nil
	}
	var picked *EmbeddingChoice
	for _, c := range s.choices() {
		if c.Ref() == sel {
			cp := c
			picked = &cp
			break
		}
	}
	if picked != nil && s.Usable(*picked) {
		return picked
	}
	fb := s.unpicked()
	if s.Usable(fb) {
		return &fb
	}
	if picked != nil {
		return picked
	}
	return &fb
}

func (s *EmbeddingModelsService) state() EmbeddingModelsResponse {
	choice := s.Current()
	if choice != nil && s.deps.UseVectors != nil {
		s.deps.UseVectors(choice.Vectors)
	}
	all := s.choices()
	opts := make([]EmbeddingModelOption, len(all))
	for i, c := range all {
		avail := s.Usable(c)
		reason := ""
		if !avail {
			reason = "missing-auth"
		}
		opts[i] = EmbeddingModelOption{
			Ref:               c.Ref(),
			Provider:          c.Provider,
			Name:              c.Name,
			Vectors:           c.Vectors,
			Available:         avail,
			UnavailableReason: reason,
		}
	}
	prog := EmbeddingProgress{}
	if s.deps.Progress != nil {
		prog = s.deps.Progress()
	}
	resp := EmbeddingModelsResponse{
		Configured: s.unpicked().Ref(),
		Options:    opts,
		Progress:   prog,
	}
	if choice != nil {
		resp.Current = choice.Ref()
	}
	return resp
}

// RegisterHTTP mounts `GET /kazusa/models/embedding` and `POST /kazusa/models/embedding/select`.
func (s *EmbeddingModelsService) RegisterHTTP(mux *http.ServeMux) {
	mux.HandleFunc("GET /kazusa/models/embedding", func(w http.ResponseWriter, _ *http.Request) {
		httphelper.SendJSON(w, http.StatusOK, s.state())
	})
	mux.HandleFunc("POST /kazusa/models/embedding/select", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Ref string `json:"ref"`
		}
		if err := httphelper.ReadJSONBody(r, &body, 0); err != nil {
			httphelper.SendJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if body.Ref == embeddingModelOff {
			if s.deps.UpdateSelection != nil {
				if err := s.deps.UpdateSelection(embeddingModelOff); err != nil {
					httphelper.SendJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
					return
				}
			}
			if s.deps.UseVectors != nil {
				s.deps.UseVectors("")
			}
			httphelper.SendJSON(w, http.StatusOK, s.state())
			return
		}
		var choice *EmbeddingChoice
		if body.Ref == "" {
			u := s.unpicked()
			choice = &u
		} else {
			for _, c := range s.choices() {
				if c.Ref() == body.Ref {
					cp := c
					choice = &cp
					break
				}
			}
		}
		if choice == nil {
			httphelper.SendJSON(w, http.StatusNotFound, map[string]string{
				"error": fmt.Sprintf("%s isn't a memory search model.", body.Ref),
			})
			return
		}
		if !s.Usable(*choice) {
			httphelper.SendJSON(w, http.StatusConflict, map[string]string{
				"error": fmt.Sprintf("%s needs a %s key first.", choice.Name, choice.Provider),
			})
			return
		}
		if s.deps.UpdateSelection != nil {
			sel := ""
			if body.Ref != "" {
				sel = choice.Ref()
			}
			if err := s.deps.UpdateSelection(sel); err != nil {
				httphelper.SendJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
				return
			}
		}
		if s.deps.UseVectors != nil {
			s.deps.UseVectors(choice.Vectors)
		}
		if s.deps.FillIn != nil {
			s.deps.FillIn()
		}
		httphelper.SendJSON(w, http.StatusOK, s.state())
	})
}
