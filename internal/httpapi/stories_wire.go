package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/decisions"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/stories"
	"github.com/f1yingbanana/kazusa-go/internal/wikilayout"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

type sqliteStoriesMarkStore struct {
	mu sync.Mutex
	st *store.Store
}

const storiesMarkWorldKey = "stories_looked_back"

func (ms *sqliteStoriesMarkStore) loadLocked() map[string]stories.Mark {
	m := make(map[string]stories.Mark)
	if ms.st != nil {
		_ = ms.st.GetWorldJSON(storiesMarkWorldKey, &m)
	}
	return m
}

func (ms *sqliteStoriesMarkStore) Lookup(key string) (stories.Mark, bool, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	m := ms.loadLocked()
	v, ok := m[key]
	return v, ok, nil
}

func (ms *sqliteStoriesMarkStore) Register(key string, value stories.Mark) error {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	if ms.st == nil {
		return nil
	}
	m := ms.loadLocked()
	m[key] = value
	return ms.st.SetWorldJSON(storiesMarkWorldKey, m)
}

func (ms *sqliteStoriesMarkStore) Entries() ([]stories.MarkEntry, error) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	m := ms.loadLocked()
	out := make([]stories.MarkEntry, 0, len(m))
	for k, v := range m {
		out = append(out, stories.MarkEntry{Key: k, Value: v})
	}
	return out, nil
}

func (s *Server) pluginStoriesConfig() stories.StoriesConfig {
	cfg := stories.DefaultStoriesConfig()
	if s.pluginConfig().Decode("stories", &cfg) {
		if cfg.LookAfterChars < 1000 {
			cfg.LookAfterChars = 1000
		}
		if cfg.LookAfterChars > 60000 {
			cfg.LookAfterChars = 60000
		}
		if cfg.RestHours < 0 {
			cfg.RestHours = 0
		}
		if cfg.LookAfterHours <= 0 || cfg.LookAfterHours > 48 {
			cfg.LookAfterHours = 24
		}
	}
	return cfg
}

// keepStart copies a character's initial memories to `.start/` before first story/note (`memory/register.ts`).
func (s *Server) keepStart(agentID string) {
	if agentID == "" {
		return
	}
	s.startKeptMu.Lock()
	defer s.startKeptMu.Unlock()
	if s.startKept == nil {
		s.startKept = make(map[string]bool)
	}
	if s.startKept[agentID] {
		return
	}
	ws := s.safeWorkspaceDir(agentID)
	if ws == "" {
		return
	}
	for _, folder := range []string{wikilayout.START, filepath.Join("wiki", "days"), filepath.Join("wiki", "stories")} {
		if _, err := os.Stat(filepath.Join(ws, folder)); err == nil {
			s.startKept[agentID] = true
			return
		}
	}
	runs := 0
	if s.store != nil {
		var sr struct {
			Runs []any `json:"runs"`
		}
		if s.store.GetAgentJSON(agentID, "sleep_runs", &sr) {
			runs = len(sr.Runs)
		}
	}
	if world.WentOverADayWithSleepRuns(ws, runs) {
		s.startKept[agentID] = true
		return
	}
	if err := world.WriteStart(ws, nil); err != nil {
		fmt.Fprintf(os.Stderr, "[stories] WriteStart failed for %s: %v\n", agentID, err)
		return
	}
	s.startKept[agentID] = true
}

func (s *Server) writeOwn(agentID, file string, op func(raw string, exists bool) string) error {
	s.keepStart(agentID)
	err := memory.ApplyOperation(file, op)
	if err == nil {
		s.invalidateAlwaysKnew()
	}
	return err
}

type lazyOwnLife struct {
	s *Server
}

func (l lazyOwnLife) Self(agentID string) memory.SelfProfile {
	return l.s.ownLife().Self(agentID)
}
func (l lazyOwnLife) Stories(agentID string, most int) []memory.ToldStory {
	return l.s.ownLife().Stories(agentID, most)
}
func (l lazyOwnLife) ToldThrough(agentID string) int64 {
	return l.s.ownLife().ToldThrough(agentID)
}
func (l lazyOwnLife) Wiki(agentID string, people []markdown.Speaker, words string) memory.WikiSnapshot {
	return l.s.ownLife().Wiki(agentID, people, words)
}
func (l lazyOwnLife) Find(agentID, name string) (memory.WikiEntry, bool) {
	return l.s.ownLife().Find(agentID, name)
}
func (l lazyOwnLife) Keep(agentID string, look memory.KeepLook) {
	l.s.ownLife().Keep(agentID, look)
}

func (s *Server) ownLife() memory.OwnLife {
	return memory.NewOwnLife(memory.OwnLifeDeps{
		Index:       s.ensureFullMemoryIndex(),
		WorkspaceOf: func(agentID string) string { return s.safeWorkspaceDir(agentID) },
		Write:       s.writeOwn,
		Slug:        sanitizeNoteSlug,
		Embed:       func(_ string) { go s.embedPendingMemoriesAsync() },
		Now:         func() int64 { return s.currentSimMS() },
		Warn:        func(msg string) { fmt.Fprintf(os.Stderr, "[stories] %s\n", msg) },
	})
}

func (s *Server) storiesOf(agentID string, nowMS int64) memory.StoriesInMind {
	mi := s.ensureFullMemoryIndex()
	if mi == nil {
		return memory.StoriesInMind{Ease: map[string]float64{}, Whole: map[string]bool{}}
	}
	personal := mi.Personal(agentID)
	var storyPages []markdown.Page
	for _, p := range personal {
		if p.Kind == "story" {
			storyPages = append(storyPages, p)
		}
	}
	if len(storyPages) == 0 {
		return memory.StoriesInMind{Ease: map[string]float64{}, Whole: map[string]bool{}}
	}
	var rec memory.FamiliarityRecord
	if s.store != nil {
		_ = s.store.GetAgentJSON(agentID, "familiarity", &rec)
	}
	if rec == nil {
		rec = make(memory.FamiliarityRecord)
	}
	decay := s.pluginMemoryConfig().Familiarity.Decay
	ease := make(map[string]float64, len(storyPages))
	for _, p := range storyPages {
		var u *memory.Uses
		if ru, ok := rec[p.ID]; ok {
			cp := ru
			u = &cp
		}
		ease[p.ID] = memory.StoryActivation(p, u, nowMS, decay)
	}
	return memory.StoriesInMind{
		Ease:  ease,
		Whole: memory.WholeStories(storyPages, rec, ease),
	}
}

// cameToMind records familiarity uses for story pages surfaced during a turn or recall (`memory/register.ts`).
func (s *Server) cameToMind(agentID string, ids []string, nowMS int64) {
	mi := s.ensureFullMemoryIndex()
	if mi == nil || len(ids) == 0 {
		return
	}
	personal := mi.Personal(agentID)
	var storyIDs []string
	for _, id := range ids {
		if p, ok := personal[id]; ok && p.Kind == "story" {
			storyIDs = append(storyIDs, id)
		}
	}
	if len(storyIDs) > 0 {
		s.recordFamiliarityUse(agentID, storyIDs, nowMS)
	}
}

type memorySubject struct {
	ID       string
	Kind     memory.WikiKind
	Name     string
	Page     *markdown.Page
	PersonID string
	Unknown  bool
}

func (s *Server) subjectOf(agentID, about string) memorySubject {
	mi := s.ensureFullMemoryIndex()
	var worldModel *memory.WorldModel
	var personal map[string]markdown.Page
	if mi != nil {
		worldModel = mi.World()
		personal = mi.Personal(agentID)
	} else {
		worldModel = s.buildWorldModelFromWiki()
		personal = map[string]markdown.Page{}
	}
	trimmed := strings.TrimSpace(about)
	wanted := strings.ToLower(trimmed)
	var exact *markdown.Page
	for _, p := range personal {
		cp := p
		matched := strings.ToLower(p.Name) == wanted || strings.ToLower(p.ID) == wanted
		if !matched {
			for _, a := range p.Aliases {
				if strings.ToLower(a) == wanted {
					matched = true
					break
				}
			}
		}
		if matched {
			exact = &cp
			break
		}
	}
	_, resolvedWorld := worldModel.Resolve(about)
	open := !resolvedWorld
	if exact != nil {
		open = exact.Frontmatter.PersonID != "" && exact.ID != trimmed
	}
	var visitor *memory.Speaker
	if open && s.msgSvc != nil {
		if sp, ok := s.msgSvc.VisitorNamed(agentID, strings.TrimSpace(strings.ReplaceAll(about, "`", ""))); ok {
			visitor = &sp
		}
	}
	var id string
	if visitor != nil {
		id = memory.PageIDOf(visitor.ID)
	} else if exact != nil {
		id = exact.ID
	} else {
		pList := make([]markdown.Page, 0, len(personal))
		for _, p := range personal {
			pList = append(pList, p)
		}
		if m := memory.MentionsIn(about, pList, "write"); len(m) > 0 {
			id = m[0]
		} else if wID, ok := worldModel.Resolve(about); ok && wID != "" {
			id = wID
		} else {
			wList := make([]markdown.Page, 0, len(worldModel.Pages))
			for _, p := range worldModel.Pages {
				wList = append(wList, p)
			}
			if wm := memory.MentionsIn(about, wList, "write"); len(wm) > 0 {
				id = wm[0]
			} else {
				id = sanitizeNoteSlug(about)
			}
		}
	}
	if id == "" {
		id = strings.ToLower(trimmed)
	}
	var pagePtr *markdown.Page
	if p, ok := personal[id]; ok {
		cp := p
		pagePtr = &cp
	}
	wp, inWorld := worldModel.Pages[id]
	kind := memory.WikiKindConcept
	if pagePtr != nil {
		kind = memory.WikiKind(pagePtr.Kind)
	} else if inWorld {
		kind = memory.WikiKind(wp.Kind)
	} else if visitor != nil {
		kind = memory.WikiKindPerson
	}
	name := about
	if inWorld && wp.Name != "" {
		name = wp.Name
	} else if pagePtr != nil && pagePtr.Name != "" {
		name = pagePtr.Name
	} else if visitor != nil && visitor.Name != "" {
		name = visitor.Name
	}
	personID := ""
	if visitor != nil {
		personID = visitor.ID
	}
	return memorySubject{
		ID:       id,
		Kind:     kind,
		Name:     name,
		Page:     pagePtr,
		PersonID: personID,
		Unknown:  pagePtr == nil && !inWorld && visitor == nil,
	}
}

func (s *Server) similarPages(agentID, about string) string {
	mi := s.ensureFullMemoryIndex()
	if mi == nil {
		return ""
	}
	q := strings.TrimSpace(about)
	if q == "" {
		return ""
	}
	req := memory.FullRetrievalRequest{
		AgentID:  agentID,
		Stimulus: q,
		Now:      s.currentSimMS(),
	}
	if qv := s.embedQueryVector(q); len(qv) > 0 {
		req.QueryVector = qv
	}
	ranked := memory.RetrieveFull(mi, req)
	var out []string
	for _, ent := range ranked {
		if len(out) >= 3 {
			break
		}
		pg := ent.Personal
		if pg == nil {
			pg = ent.World
		}
		if pg == nil || pg.Kind == "day" {
			continue
		}
		okSig := false
		for _, sig := range ent.Signals {
			if sig == memory.SigMention || sig == memory.SigKeyword || sig == memory.SigSemantic {
				okSig = true
				break
			}
		}
		if !okSig {
			continue
		}
		name := pg.Name
		if name == "" {
			name = ent.ID
		}
		summary := strings.TrimSpace(markdown.PlainLinks(pg.Summary, s.pageName))
		if summary != "" {
			out = append(out, fmt.Sprintf("- %s (`%s`): %s", name, ent.ID, summary))
		} else {
			out = append(out, fmt.Sprintf("- %s (`%s`)", name, ent.ID))
		}
	}
	return strings.Join(out, "\n")
}

func (s *Server) knownOrNew(agentID string, sub memorySubject, about string, isNew bool) (string, bool) {
	if !sub.Unknown {
		return "", false
	}
	s.askedMu.Lock()
	if s.askedUnknown == nil {
		s.askedUnknown = make(map[string]map[string]bool)
	}
	seen := s.askedUnknown[agentID]
	if seen == nil {
		seen = make(map[string]bool)
		s.askedUnknown[agentID] = seen
	}
	alreadySeen := seen[sub.ID]
	s.askedMu.Unlock()
	if isNew && alreadySeen {
		return "", false
	}
	pages := s.similarPages(agentID, about)
	if pages == "" {
		return "", false
	}
	s.askedMu.Lock()
	s.askedUnknown[agentID][sub.ID] = true
	s.askedMu.Unlock()
	if txt, ok, err := s.skillTextLoader(agentID).Maybe("kazusa-results#page-unknown", map[string]any{
		"name":  about,
		"pages": pages,
	}); err == nil && ok && strings.TrimSpace(txt) != "" {
		return txt, true
	}
	return fmt.Sprintf("Nothing kept under %s yet. Closest matches:\n\n%s\n\nUse one of those names, or call again with `new: true` to start a page.", about, pages), true
}

type serverStatesReview struct {
	s *Server
}

func (r serverStatesReview) Text(agentID string, people []string) (string, error) {
	cat := r.s.statsCatalogFor(agentID)
	if len(cat) == 0 || r.s.store == nil {
		return "", nil
	}
	filtered := r.s.towardThem(agentID, people)
	var rec stats.FullRecord
	_ = r.s.store.GetAgentJSON(agentID, "stats", &rec)
	labelled := make([]stats.LabelledPerson, 0, len(filtered))
	for _, p := range filtered {
		labelled = append(labelled, stats.LabelledPerson{
			ID:    p,
			Label: core.PersonLabel(r.s.actorName(p), p),
		})
	}
	return stats.ReviewText(cat, &rec, labelled), nil
}

func (r serverStatesReview) Apply(agentID string, people []string, answer any) error {
	cat := r.s.statsCatalogFor(agentID)
	if len(cat) == 0 || r.s.store == nil {
		return nil
	}
	filtered := r.s.towardThem(agentID, people)
	ansMap, _ := answer.(map[string]any)
	ownVals, _ := ansMap["own"].(map[string]any)
	towardVals := make(map[string]map[string]any)
	if rawToward, ok := ansMap["toward"].(map[string]any); ok {
		for k, v := range rawToward {
			if vm, ok := v.(map[string]any); ok {
				towardVals[k] = vm
			}
		}
	}
	r.s.statsMu.Lock()
	var rec stats.FullRecord
	_ = r.s.store.GetAgentJSON(agentID, "stats", &rec)
	changes := stats.ReviewedChanges(cat, &rec, ownVals, towardVals, filtered)
	if len(changes) == 0 {
		r.s.statsMu.Unlock()
		return nil
	}
	nowMS := r.s.currentSimMS()
	for _, ch := range changes {
		rec = stats.WithEntry(&rec, stats.StatTarget{Name: ch.Stat.Name, Toward: ch.Toward}, &stats.StatEntry{
			Value: ch.Value, At: nowMS, By: "reviewed",
		})
	}
	err := r.s.store.SetAgentJSON(agentID, "stats", rec)
	r.s.statsMu.Unlock()
	if err != nil {
		return err
	}
	if r.s.world != nil {
		r.s.world.Broadcast("stats", []string{agentID}, map[string]any{"characterId": agentID, "record": rec})
	}
	return nil
}

func (s *Server) evaluateStoriesDecision(ctx context.Context, agentID string, batch decisions.Batch, _ string) decisions.Outcome {
	route, apiKey, useDecisionsCall, isJev := s.resolveDecisionRoute()
	if !useDecisionsCall && !isJev {
		return decisions.Outcome{Reason: "not-configured"}
	}
	if apiKey == "" && route.Own == "" {
		return decisions.Outcome{Reason: "credentials-unavailable"}
	}
	callBatch := batch
	if route.Own != "" {
		if b, err := json.Marshal(batch.State); err == nil {
			callBatch.State = string(b)
		}
	}
	callKey := apiKey
	if callKey == "" && route.Own != "" {
		callKey = providers.LocalKey
	}
	out := decisions.Call(ctx, jevHTTPClient, route, callKey, callBatch, decisionCB)
	var ju jevUsageMeta
	if out.Usage != nil {
		ju.InputTokens = out.Usage.InputTokens
		ju.OutputTokens = out.Usage.OutputTokens
		if out.Usage.UpstreamCost != nil {
			ju.Cost = *out.Usage.UpstreamCost
			if out.Usage.Cost != nil {
				ju.Cost += *out.Usage.Cost
			}
			ju.HasCost = true
		} else if out.Usage.Cost != nil {
			ju.Cost = *out.Usage.Cost
			ju.HasCost = true
		}
	}
	_, _, mdl := s.loadDecisionLLMConfig()
	prov := route.Provider
	if prov == "" {
		prov = s.decisionProviderName()
	}
	if route.Model != "" {
		mdl = route.Model
	}
	s.recordDecisionUsage(agentID, prov, mdl, ju, !out.OK)
	return out
}

func (s *Server) ensureStoriesRunner() *stories.Runner {
	s.storiesMu.Lock()
	defer s.storiesMu.Unlock()
	if s.storiesRunner != nil {
		return s.storiesRunner
	}
	if s.msgStore == nil || s.store == nil {
		return nil
	}
	cfg := s.pluginStoriesConfig()
	if !cfg.Characters.Active() {
		return nil
	}
	defaultsSkillsDir := ""
	for _, cand := range func() []string {
		var list []string
		if cwd, err := os.Getwd(); err == nil {
			list = append(list, filepath.Join(cwd, "shared", "skills"))
		}
		if exe, err := os.Executable(); err == nil {
			exeDir := filepath.Dir(exe)
			list = append(list, filepath.Join(exeDir, "shared", "skills"), filepath.Join(filepath.Dir(exeDir), "shared", "skills"))
		}
		if s.cfg.DataDir != "" {
			list = append(list, filepath.Join(filepath.Dir(s.cfg.DataDir), "shared", "skills"))
		}
		return list
	}() {
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			defaultsSkillsDir = cand
			break
		}
	}
	worldSkillsDir := ""
	if s.wikiDir != "" {
		worldSkillsDir = filepath.Join(filepath.Dir(s.wikiDir), "skills")
	}
	skillLoader := contextengine.NewSkillLoader(
		worldSkillsDir,
		defaultsSkillsDir,
		s.safeWorkspaceDir,
	)
	runner := stories.NewRunner(stories.LookDeps{
		ListenDeps: stories.ListenDeps{
			Heard:    stories.NothingHeard(),
			Marks:    &sqliteStoriesMarkStore{st: s.store},
			Messages: s.msgStore,
			Characters: func() map[string]bool {
				out := make(map[string]bool)
				chars, err := s.store.ListCharacters()
				if err != nil {
					return out
				}
				allow := make(map[string]bool, len(cfg.Characters.IDs))
				for _, id := range cfg.Characters.IDs {
					allow[id] = true
				}
				meta := s.loadWorldMeta()
				for _, c := range chars {
					if core.IsGuest(c.ID) || strings.HasPrefix(c.ID, "user:") || (meta.SystemAgent != "" && c.ID == meta.SystemAgent) {
						continue
					}
					if cfg.Characters.Everyone || allow[c.ID] {
						out[c.ID] = true
					}
				}
				return out
			},
			NameOf: s.pageName,
			NamesOf: func(id string) []string {
				if mi := s.ensureFullMemoryIndex(); mi != nil {
					if p, ok := mi.World().Pages[id]; ok {
						cp := p
						return memory.CallNamesOf(id, &cp)
					}
				}
				return memory.CallNamesOf(id, nil)
			},
			PlaceName: s.pageName,
			Now:       func() int64 { return s.currentSimMS() },
		},
		Config:      cfg,
		ModelsReady: s.modelsReady,
		Text: func(ref string, values map[string]string, agentID string) string {
			anyVals := make(map[string]any, len(values))
			for k, v := range values {
				anyVals[k] = v
			}
			txt, ok, err := s.skillTextLoader(agentID).Maybe(ref, anyVals)
			if err != nil || !ok {
				fmt.Fprintf(os.Stderr, "[stories] missing skill section %s: %v\n", ref, err)
				return ref
			}
			return txt
		},
		Ask: func(ctx context.Context, prompt string, maxTokens int) (string, error) {
			if s.llm == nil {
				return "", fmt.Errorf("LLM client not configured")
			}
			baseURL, apiKey, model := s.loadLLMConfig("")
			if wm := s.selectionStore().Read("").Model; wm != "" {
				if prov, mdl, ok := strings.Cut(wm, "/"); ok && prov != "" && mdl != "" {
					if b2, k2, _ := s.loadLLMConfig(prov); b2 != "" {
						baseURL, apiKey, model = b2, k2, mdl
					}
				}
			}
			if cfg.Model != "" {
				if prov, mdl, ok := strings.Cut(cfg.Model, "/"); ok && prov != "" && mdl != "" {
					b2, k2, _ := s.loadLLMConfig(prov)
					if b2 == "" {
						return "", fmt.Errorf("stories model provider %q not configured", prov)
					}
					baseURL, apiKey, model = b2, k2, mdl
				} else {
					model = cfg.Model
				}
			}
			if baseURL == "" || model == "" {
				return "", fmt.Errorf("chat model not configured")
			}
			cctx, cancel := context.WithTimeout(ctx, stories.CallTimeout)
			defer cancel()
			return s.llm.ChatCompletionNoReasoning(cctx, baseURL, apiKey, model, []providers.ChatMessage{
				{Role: "user", Content: prompt},
			}, maxTokens)
		},
		Decide: stories.AskDecision(s.evaluateStoriesDecision),
		Rubric: func(agentID string) (contextengine.SkillDocument, error) {
			return skillLoader.Load("story-judgment", agentID)
		},
		Life:   lazyOwnLife{s: s},
		States: serverStatesReview{s: s},
		Looks:  stories.NoLooks(),
	}, func(msg string) {
		fmt.Fprintf(os.Stderr, "[stories] %s\n", msg)
	})
	runner.Start()
	s.storiesRunner = runner
	return runner
}
