package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

type sqliteSleepStore struct {
	st *store.Store
}

func (ss sqliteSleepStore) Lookup(agentID string) (memory.SleepStateRecord, bool) {
	var rec memory.SleepStateRecord
	if ss.st == nil || !ss.st.GetAgentJSON(agentID, "sleep_runs", &rec) {
		return memory.SleepStateRecord{}, false
	}
	return rec, true
}

func (ss sqliteSleepStore) Register(agentID string, state memory.SleepStateRecord) error {
	if ss.st == nil {
		return nil
	}
	return ss.st.SetAgentJSON(agentID, "sleep_runs", state)
}

func (s *Server) loadStatsCatalog() []stats.StatDef {
	statsPath := core.SharedDir(s.cfg.DataDir, "stats.json")
	if s.wikiDir != "" {
		statsPath = filepath.Join(filepath.Dir(s.wikiDir), "stats.json")
	}
	return stats.NewCatalogFile(statsPath, nil).Read()
}

// ensureSleepService lazily initializes Kazusa's full SleepService (`memory/sleep.ts`)
// with preimage capture, structured wiki/MEMORY.md reflection, and reviewed stats apply.
func (s *Server) ensureSleepService() *memory.SleepService {
	s.sleepMu.Lock()
	defer s.sleepMu.Unlock()
	if s.sleepSvc != nil {
		return s.sleepSvc
	}
	cfg := s.pluginMemoryConfig()
	s.sleepSvc = memory.NewSleepService(memory.SleepDeps{
		Enabled:      cfg.Sleep.Enabled,
		Categories:   cfg.Sleep.Categories,
		MinMinutes:   cfg.Sleep.MinMinutes,
		EveryMinutes: cfg.Sleep.EveryMinutes,
		NotesPerPage: cfg.Sleep.NotesPerPage,
		Now:          func() int64 { return s.currentSimMS() },
		Index:        s.ensureFullMemoryIndex(),
		WorkspaceOf:  func(agentID string) string { return s.safeWorkspaceDir(agentID) },
		Store:        sqliteSleepStore{st: s.store},
		WentOver: func(agentID string) bool {
			runs := 0
			if s.store != nil {
				var sr memory.SleepStateRecord
				if s.store.GetAgentJSON(agentID, "sleep_runs", &sr) {
					runs = len(sr.Runs)
				}
			}
			return world.WentOverADayWithSleepRuns(s.safeWorkspaceDir(agentID), runs)
		},
		Touched: func(agentID string, since int64) []string {
			seen := map[string]bool{}
			var out []string
			add := func(id string) {
				if id != "" && id != agentID && !seen[id] {
					seen[id] = true
					out = append(out, id)
				}
			}
			// Match memory/familiarity.ts `Since()` 1-hour lookback + company.
			lookback := since
			if lookback != clock.NEVER {
				lookback = since - 3_600_000
			}
			var famRec memory.FamiliarityRecord
			if s.store != nil && s.store.GetAgentJSON(agentID, "familiarity", &famRec) {
				for id, u := range famRec {
					if u.Since >= lookback {
						add(id)
						continue
					}
					for _, rt := range u.Recent {
						if rt >= lookback {
							add(id)
							break
						}
					}
				}
			}
			if s.msgSvc != nil {
				for _, c := range s.msgSvc.Company(agentID, since, s.currentSimMS()) {
					add(c.ID)
				}
			}
			return out
		},
		Similar: func(agentID, about string) string {
			q := strings.ToLower(strings.TrimSpace(about))
			if q == "" {
				return ""
			}
			var out []string
			seen := map[string]bool{}
			check := func(id, name string) {
				if len(out) >= 5 || seen[id] {
					return
				}
				if strings.Contains(strings.ToLower(id), q) || strings.Contains(strings.ToLower(name), q) || strings.Contains(q, strings.ToLower(name)) {
					seen[id] = true
					out = append(out, fmt.Sprintf("%s (`%s`)", name, id))
				}
			}
			if mi := s.ensureFullMemoryIndex(); mi != nil {
				for id, p := range mi.Personal(agentID) {
					check(id, p.Name)
				}
				for id, p := range mi.World().Pages {
					check(id, p.Name)
				}
			}
			return strings.Join(out, ", ")
		},
		Language: func() string {
			if wr := s.worldRootDir(); wr != "" {
				if l := world.SpokenByCharacters(wr); l != "" {
					return l
				}
			}
			var gs map[string]any
			if s.store != nil && s.store.GetWorldJSON("general_settings", &gs) {
				if l, ok := gs["language"].(string); ok && strings.TrimSpace(l) != "" {
					return voices.LanguageDisplayName(l)
				}
			}
			return ""
		},
		Subject: func(agentID, about string) memory.Subject {
			wm := s.buildWorldModelFromWiki()
			trimmed := strings.TrimSpace(about)
			id, _ := wm.Resolve(trimmed)
			if id == "" {
				id = sanitizeNoteSlug(trimmed)
			}
			if id == "" {
				id = strings.ToLower(trimmed)
			}
			kind := "concept"
			name := trimmed
			unknown := true
			if pg, ok := wm.Pages[id]; ok {
				kind = pg.Kind
				if pg.Name != "" {
					name = pg.Name
				}
				unknown = false
			}
			var personalPage *markdown.Page
			if ws := s.safeWorkspaceDir(agentID); ws != "" {
				for _, sub := range []string{filepath.Join("entities", "characters"), "people", filepath.Join("entities", "places"), "concepts", "days"} {
					p := filepath.Join(ws, "wiki", sub, id+".md")
					if raw, err := os.ReadFile(p); err == nil {
						pg := markdown.ParsePage(string(raw), filepath.ToSlash(filepath.Join(sub, id+".md")))
						pg.ID = id
						if sub == filepath.Join("entities", "characters") || sub == "people" {
							pg.Kind = "person"
							kind = "person"
						} else if sub == "days" {
							pg.Kind = "day"
							kind = "day"
						} else {
							pg.Kind = "concept"
						}
						if pg.Name != "" {
							name = pg.Name
						}
						personalPage = &pg
						unknown = false
						break
					}
				}
			}
			return memory.Subject{
				ID:      id,
				Kind:    kind,
				Name:    name,
				Page:    personalPage,
				Unknown: unknown,
			}
		},
		Text: func(ref string, values map[string]any, agentID string) string {
			if txt, ok, err := s.skillTextLoader(agentID).Maybe(ref, values); err == nil && ok && strings.TrimSpace(txt) != "" {
				return txt
			}
			// Clean fallbacks matching kazusa-results sections.
			switch ref {
			case "kazusa-results#reflect-awake":
				return "You only reflect while settling down to sleep or looking back on a day."
			case "kazusa-results#reflect-day":
				return "Day kept."
			case "kazusa-results#reflect-no-day":
				return "Include `view` with a brief account of your day."
			case "kazusa-results#reflect-self":
				return "Kept."
			case "kazusa-results#reflect-kept":
				return fmt.Sprintf("Kept your reflection on %v.", values["name"])
			case "kazusa-results#reflect-view-kept":
				return fmt.Sprintf("Kept (%v).", values["name"])
			case "kazusa-results#reflect-states":
				return fmt.Sprintf("Updated states: %v.", values["states"])
			case "kazusa-results#reflect-states-left":
				return fmt.Sprintf("Unchanged states: %v.", values["states"])
			case "kazusa-results#night-slept":
				return "Slept and settled the day's memories."
			case "kazusa-results#night-dreamt":
				return "Slept and kept the dream."
			case "kazusa-results#looked-back":
				return "Looked back on what happened."
			case "kazusa-results#page-unknown":
				sim := values["pages"]
				if sim == nil {
					sim = values["similar"]
				}
				return fmt.Sprintf("No page named %v yet. Similar: %v", values["name"], sim)
			case "kazusa-results#reflect-unread":
				return fmt.Sprintf("Recall %v before replacing its full text.", values["name"])
			case "kazusa-results#reflect-replace-missing":
				return fmt.Sprintf("Could not find that passage in %v.", values["name"])
			case "kazusa-results#reflect-replace-many":
				return fmt.Sprintf("That passage appears more than once in %v; quote more context.", values["name"])
			default:
				return ref
			}
		},
		StatesText: func(agentID string, people []string) string {
			cat := s.loadStatsCatalog()
			if len(cat) == 0 {
				return ""
			}
			var rec stats.FullRecord
			_ = s.store.GetAgentJSON(agentID, "stats", &rec)
			labelled := make([]stats.LabelledPerson, 0, len(people))
			for _, p := range people {
				labelled = append(labelled, stats.LabelledPerson{
					ID:    p,
					Label: fmt.Sprintf("%s (`%s`)", s.actorName(p), p),
				})
			}
			return stats.ReviewText(cat, &rec, labelled)
		},
		StatesApply: func(agentID string, people []string, answer any) ([]string, []string, error) {
			cat := s.loadStatsCatalog()
			if len(cat) == 0 {
				return nil, nil, nil
			}
			var rec stats.FullRecord
			_ = s.store.GetAgentJSON(agentID, "stats", &rec)
			ansMap, _ := answer.(map[string]any)
			ownVals, _ := ansMap["own"].(map[string]any)
			towardVals, _ := ansMap["toward"].(map[string]map[string]any)
			changes := stats.ReviewedChanges(cat, &rec, ownVals, towardVals, people)
			nowMS := s.currentSimMS()
			moved := make([]string, 0, len(changes))
			movedSet := map[string]bool{}
			for _, ch := range changes {
				rec = stats.WithEntry(&rec, stats.StatTarget{Name: ch.Stat.Name, Toward: ch.Toward}, &stats.StatEntry{
					Value: ch.Value, At: nowMS, By: "reviewed",
				})
				label := ch.Stat.Name
				if ch.Toward != "" {
					label = ch.Stat.Name + "→" + ch.Toward
				}
				moved = append(moved, label)
				movedSet[ch.Stat.Name+"\x00"+ch.Toward] = true
			}
			if len(changes) > 0 {
				if err := s.store.SetAgentJSON(agentID, "stats", rec); err != nil {
					return nil, nil, err
				}
				if s.world != nil {
					s.world.Broadcast("stats", []string{agentID}, map[string]any{"characterId": agentID, "record": rec})
				}
			}
			var left []string
			for k := range ownVals {
				if !movedSet[k+"\x00"] {
					left = append(left, k)
				}
			}
			for toward, m := range towardVals {
				for k := range m {
					if !movedSet[k+"\x00"+toward] {
						left = append(left, k+"→"+toward)
					}
				}
			}
			return moved, left, nil
		},
		Room: func(agentID string) {
			if s.limiter != nil {
				s.limiter.RoomForSleep(agentID)
			}
		},
		Record: func(agentID string, ev memory.SleepEvent, text string) error {
			pages := ev.Pages
			if pages == nil {
				pages = []string{}
			}
			newPages := ev.NewPages
			if newPages == nil {
				newPages = []string{}
			}
			payload := map[string]any{
				"runId":    ev.RunID,
				"from":     ev.From,
				"to":       ev.To,
				"pages":    pages,
				"newPages": newPages,
				"notes":    ev.Notes,
			}
			if ev.Dream != "" {
				payload["dream"] = ev.Dream
			}
			s.appendTaskLedger(agentID, text, ev.To, "memory.consolidated", payload)
			if s.world != nil {
				s.world.Broadcast("journal", []string{agentID}, map[string]any{
					"event": map[string]any{
						"simTime": ev.To,
						"kind":    "memory.consolidated",
						"actors":  []string{agentID},
						"payload": payload,
					},
				})
			}
			s.embedPendingMemoriesAsync()
			return nil
		},
	})
	return s.sleepSvc
}

// recordFamiliarityUse persists ACT-R familiarity uses (`memory/familiarity.ts:WithUse`)
// when a character exchanges messages, writes a `remember` note, or visits a place.
func (s *Server) recordFamiliarityUse(agentID string, targetIDs []string, simMS int64) {
	if s.store == nil || agentID == "" || len(targetIDs) == 0 {
		return
	}
	cfg := memory.DefaultFamiliarityConfig()
	var rec memory.FamiliarityRecord
	_ = s.store.GetAgentJSON(agentID, "familiarity", &rec)
	if rec == nil {
		rec = memory.FamiliarityRecord{}
	}
	changed := false
	for _, tid := range targetIDs {
		pid := memory.PageIDOf(tid)
		if pid == "" || pid == agentID {
			continue
		}
		rec = memory.WithUse(rec, pid, simMS, cfg)
		changed = true
	}
	if changed {
		_ = s.store.SetAgentJSON(agentID, "familiarity", rec)
	}
}

// recordMessageFamiliarity records familiarity uses for everyone in a chat message audience (`memory/familiarity.ts:UsesOfMessage`).
func (s *Server) recordMessageFamiliarity(senderID string, audience []string, simMS int64) {
	if s.store == nil || len(audience) == 0 {
		return
	}
	for _, u := range memory.UsesOfMessage(senderID, audience) {
		s.recordFamiliarityUse(u.AgentID, u.IDs, simMS)
	}
}

// ensureFullMemoryIndex lazily initializes the full kazusa-ref `memory/index.ts` port
// (FTS5 + precomputed shared vectors + personal workspace wiki scanning).
func (s *Server) ensureFullMemoryIndex() *memory.MemoryIndex {
	if s.wikiDir == "" {
		return nil
	}
	s.fullMemMu.Lock()
	defer s.fullMemMu.Unlock()
	if s.fullMemIdx != nil {
		return s.fullMemIdx
	}
	sharedVec := filepath.Join(filepath.Dir(s.wikiDir), "memory-vectors.sqlite")
	if _, err := os.Stat(sharedVec); err != nil {
		// Legacy fallback name if present.
		alt := filepath.Join(filepath.Dir(s.wikiDir), "vectors.sqlite")
		if _, aerr := os.Stat(alt); aerr == nil {
			sharedVec = alt
		} else {
			sharedVec = ""
		}
	}
	localVec := ""
	ftsPath := ""
	if s.cfg.DataDir != "" {
		localVec = filepath.Join(s.cfg.DataDir, "memory-vectors.sqlite")
		ftsPath = filepath.Join(s.cfg.DataDir, "memory_fts.sqlite")
	}
	vecModel := ""
	if s.embedSvc != nil {
		if cur := s.embedSvc.Current(); cur != nil {
			vecModel = cur.Vectors
		}
	}
	mi, err := memory.NewMemoryIndex(memory.MemoryIndexOptions{
		WorldDir:          s.wikiDir,
		FTSPath:           ftsPath,
		VectorsPath:       localVec,
		SharedVectorsPath: sharedVec,
		Model:             vecModel,
		WorkspaceDir:      s.safeWorkspaceDir,
		Now:               func() int64 { return time.Now().UnixMilli() },
	})
	if err != nil {
		return nil
	}
	s.fullMemIdx = mi
	go s.embedPendingMemoriesAsync()
	return mi
}

func (s *Server) activeBatchEmbedder() *memory.BatchEmbedder {
	if s.embedSvc == nil {
		return nil
	}
	choice := s.embedSvc.Current()
	if choice == nil || !s.embedSvc.Usable(*choice) {
		return nil
	}
	return memory.NewOpenAIBatchEmbedder(choice.BaseURL, choice.Model, choice.Vectors, func() string {
		if k, _, _, ok := s.store.GetProviderKey(choice.Provider); ok && k != "" {
			return k
		}
		if choice.Provider == s.cfg.DefaultProv && s.cfg.DefaultKey != "" {
			return s.cfg.DefaultKey
		}
		return os.Getenv(strings.ToUpper(choice.Provider) + "_API_KEY")
	}, func(outcome string, texts, chars, inputTokens int) {
		recorder.NoteCall(recorder.OwnCall{
			Kind:     "embed",
			Provider: choice.Provider,
			Model:    choice.Model,
			Extra: map[string]any{
				"outcome":     outcome,
				"texts":       texts,
				"chars":       chars,
				"inputTokens": inputTokens,
			},
		})
	})
}

func (s *Server) embedPendingMemoriesAsync() {
	mi := s.ensureFullMemoryIndex()
	emb := s.activeBatchEmbedder()
	if mi == nil || emb == nil || s.store == nil {
		return
	}
	chars, err := s.store.ListCharacters()
	if err != nil {
		return
	}
	ids := make([]string, 0, len(chars))
	for _, c := range chars {
		ids = append(ids, c.ID)
	}
	// Populate lazy index scans so Unembedded() finds world and personal chunks.
	_ = mi.World()
	for _, id := range ids {
		_ = mi.Personal(id)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	_, _ = memory.EmbedPending(ctx, mi, emb, ids)
}

func (s *Server) invalidateFullMemoryIndex() {
	s.fullMemMu.Lock()
	mi := s.fullMemIdx
	s.fullMemMu.Unlock()
	if mi != nil {
		mi.InvalidateWorld()
	}
}

// embedQueryVector embeds a single query text using the active EmbeddingModelsService
// (returns nil silently when no embedding provider/key is configured).
func (s *Server) embedQueryVector(query string) []float32 {
	if strings.TrimSpace(query) == "" {
		return nil
	}
	emb := s.activeBatchEmbedder()
	if emb == nil {
		return nil
	}
	vecs, err := emb.Embed(context.Background(), []string{query}, time.Duration(memory.EmbedQueryMS)*time.Millisecond)
	if err != nil || len(vecs) == 0 {
		return nil
	}
	return vecs[0]
}

// recollectOnYourMind mirrors `memory/recollect.ts` + `memory/retrieve.ts` + `memory/render.ts`
// (`RenderOnYourMind`) used by `context-engine/context-engine.ts` for each character turn.
func (s *Server) recollectOnYourMind(charID, stimulus, taskDesc, charLoc string, hereIDs []string, curSimMS int64, maxTokens int) string {
	text, _ := s.recollectOnYourMindWithIDs(charID, stimulus, taskDesc, charLoc, hereIDs, nil, curSimMS, maxTokens)
	return text
}

func (s *Server) recollectOnYourMindWithIDs(charID, stimulus, taskDesc, charLoc string, hereIDs, awaitingIDs []string, curSimMS int64, maxTokens int) (string, []string) {
	mi := s.ensureFullMemoryIndex()
	if mi == nil {
		return "", nil
	}
	here := make([]string, 0, len(hereIDs)+1)
	if charLoc != "" {
		here = append(here, charLoc)
	}
	here = append(here, hereIDs...)

	famMap := make(map[string]float64)
	decay := s.pluginMemoryConfig().Familiarity.Decay
	if s.store != nil {
		var famRec map[string]memory.Uses
		if s.store.GetAgentJSON(charID, "familiarity", &famRec) && len(famRec) > 0 {
			for id, uses := range famRec {
				famMap[id] = memory.Activation(uses, curSimMS, decay)
			}
		}
	}
	// Merge personal page `seen` / newest-note timestamps (`fromPage` in `memory/familiarity.ts`).
	for id, pg := range mi.Personal(charID) {
		if _, exists := famMap[id]; exists {
			continue
		}
		latest := pg.Frontmatter.Seen
		for _, n := range pg.Notes {
			if n.Date > latest {
				latest = n.Date
			}
		}
		if latest != "" {
			if t, err := time.Parse("2006-01-02", latest); err == nil {
				u := memory.Uses{Recent: []int64{t.UTC().UnixMilli()}}
				famMap[id] = memory.Activation(u, curSimMS, decay)
			}
		}
	}

	var plans []string
	if ws := s.safeWorkspaceDir(charID); ws != "" && curSimMS != clock.NEVER {
		if rawMem, err := os.ReadFile(filepath.Join(ws, "MEMORY.md")); err == nil {
			dayStr := time.UnixMilli(curSimMS).UTC().Format("2006-01-02")
			plans = memory.PlansOn(string(rawMem), dayStr)
		}
	}
	req := memory.BrainRequest(charID, stimulus, taskDesc, here, awaitingIDs, curSimMS)
	req.Plans = plans
	if strings.TrimSpace(req.Stimulus) == "" && strings.TrimSpace(stimulus) != "" {
		// Support plain non-envelope stimulus strings (e.g. task wakes, direct prompts) alongside bullet envelopes.
		req.Stimulus = strings.TrimSpace(stimulus)
	}
	req.Familiarity = famMap
	// Batch-embed all distinct SearchConcerns via `memory.EmbedQueries` (`memory/embeddings.ts` + `memory/register.ts`).
	if emb := s.activeBatchEmbedder(); emb != nil {
		concerns := memory.SearchConcerns(req)
		texts := make([]string, 0, len(concerns))
		for _, c := range concerns {
			if strings.TrimSpace(c.Text) != "" {
				texts = append(texts, c.Text)
			}
		}
		if len(texts) > 0 {
			if qvs := memory.EmbedQueries(context.Background(), emb, texts, nil); len(qvs) > 0 {
				req.QueryVectors = qvs
				req.QueryVector = qvs[0]
			}
		}
	}
	if maxTokens <= 0 {
		maxTokens = 1500
	}
	// Pass 1 (`memory/recollect.ts` 2-pass episodes -> wiki): fetch up to 2 relevant recent
	// conversation episodes with `memory.LinkedPages` wiki cues, and feed their lines into
	// `req.Recalled` BEFORE `memory.RetrieveFull` so `SigEpisode` surfaces entities mentioned there.
	var epLines []string
	if s.msgSvc != nil && strings.TrimSpace(req.Stimulus) != "" && maxTokens >= 600 {
		maxEp := 2
		epBudget := maxTokens / 4
		if epBudget > 400 {
			epBudget = 400
		}
		linked := memory.LinkedPages(mi, req, req.Stimulus+"\n"+req.Background, nil)
		pageLinks := make([]messaging.PageLink, 0, len(linked))
		for _, lp := range linked {
			pageLinks = append(pageLinks, messaging.PageLink{
				ID:      lp.ID,
				Names:   lp.Names,
				Words:   lp.Words,
				Vectors: lp.Vectors,
			})
		}
		epQ := messaging.EpisodeSearchQuery{
			Texts:   []string{req.Stimulus},
			Pages:   pageLinks,
			Recency: &messaging.EpisodeRecency{Now: curSimMS},
			Limits:  &messaging.EpisodeLimits{MaxEpisodes: &maxEp},
		}
		if len(req.QueryVector) > 0 {
			vecModel := ""
			if emb := s.activeBatchEmbedder(); emb != nil {
				vecModel = emb.Vectors
			}
			epQ.Vectors = &messaging.EpisodeVectors{Model: vecModel, ByText: [][]float32{req.QueryVector}}
		}
		eps := s.msgSvc.Episodes(charID, epQ, epBudget)
		for _, ep := range eps {
			var lines []string
			for _, m := range ep.Lines {
				who := m.SenderName
				if who == "" {
					who = s.actorName(m.Sender)
				}
				lines = append(lines, fmt.Sprintf("[%s] %s: %s", contextengine.FormatSimTime(m.Timestamp), who, m.Text))
			}
			if len(lines) > 0 {
				block := strings.Join(lines, "\n")
				epLines = append(epLines, block)
				req.Recalled = append(req.Recalled, block)
			}
		}
	}
	// Pass 2: retrieve wiki pages enriched with `SigEpisode` from Pass 1.
	entities := memory.RetrieveFull(mi, req)
	var sections []string
	var renderedIDs []string
	if len(entities) > 0 {
		rendered, ids := memory.RenderOnYourMind(entities, memory.RenderOptions{
			MaxTokens: maxTokens,
			NameOf:    s.actorName,
			Focus:     &memory.Focus{Now: curSimMS},
		})
		renderedIDs = ids
		if t := strings.TrimSpace(rendered); t != "" {
			sections = append(sections, t)
		}
	}
	if len(epLines) > 0 {
		sections = append(sections, "From earlier conversations:\n"+strings.Join(epLines, "\n---\n"))
	}
	return strings.TrimSpace(strings.Join(sections, "\n\n")), renderedIDs
}

// activeRecallText mirrors `recall` tool execution in kazusa-ref `memory/register.ts:1091-1138`.
func (s *Server) activeRecallText(charID, query string, simMS int64) string {
	var parts []string
	var episodes []memory.RecollectedEpisode
	qv := s.embedQueryVector(query)
	if s.msgSvc != nil {
		maxEp := memory.ActiveRecall.Episodes.Count
		budget := memory.ActiveRecall.Episodes.Tokens
		epQ := messaging.EpisodeSearchQuery{
			Texts:  []string{query},
			Limits: &messaging.EpisodeLimits{MaxEpisodes: &maxEp},
		}
		if len(qv) > 0 {
			vecModel := ""
			if emb := s.activeBatchEmbedder(); emb != nil {
				vecModel = emb.Vectors
			}
			epQ.Vectors = &messaging.EpisodeVectors{Model: vecModel, ByText: [][]float32{qv}}
		}
		eps := s.msgSvc.Episodes(charID, epQ, budget)
		for i, ep := range eps {
			lines := make([]string, 0, len(ep.Lines))
			for _, m := range ep.Lines {
				who := m.SenderName
				if who == "" {
					who = s.actorName(m.Sender)
				}
				lines = append(lines, fmt.Sprintf("[%s] %s: %s", contextengine.FormatSimTime(m.Timestamp), who, m.Text))
			}
			if len(lines) > 0 {
				episodes = append(episodes, memory.RecollectedEpisode{
					ID:    fmt.Sprintf("%s#%d", ep.ChatID, i),
					Lines: lines,
				})
			}
		}
	}
	if len(episodes) > 0 {
		parts = append(parts, "From your chats:")
		for _, ep := range episodes {
			parts = append(parts, strings.Join(ep.Lines, "\n"))
		}
	}

	if mi := s.ensureFullMemoryIndex(); mi != nil {
		recalledTexts := make([]string, 0, len(episodes))
		for i, ep := range episodes {
			if i >= memory.EpisodePages {
				break
			}
			recalledTexts = append(recalledTexts, strings.Join(ep.Lines, "\n"))
		}
		req := memory.FullRetrievalRequest{
			AgentID:  charID,
			Stimulus: query,
			Recalled: recalledTexts,
			Now:      simMS,
		}
		if len(qv) > 0 {
			req.QueryVector = qv
		}
		ranked := memory.RetrieveFull(mi, req)
		allowed := map[memory.RetrievalSignal]bool{
			memory.SigMention:  true,
			memory.SigKeyword:  true,
			memory.SigSemantic: true,
		}
		kept := 0
		for _, ent := range ranked {
			if kept >= memory.ActiveRecall.MaxEntities {
				break
			}
			matchedSig := false
			for _, sig := range ent.Signals {
				if allowed[sig] {
					matchedSig = true
					break
				}
			}
			if !matchedSig {
				continue
			}
			entry := memory.RecallEntry(ent, s.actorName, query, func(words int) string {
				return fmt.Sprintf("(+%d more words)", words)
			})
			if strings.TrimSpace(entry) != "" {
				parts = append(parts, "What you know: "+entry)
				kept++
			}
		}
	} else {
		wm := s.buildWorldModelFromWiki()
		rec := memory.Recollect(wm, s.memIndex, nil, memory.RetrieveRequest{
			AgentID:  charID,
			Stimulus: query,
		}, simMS, memory.ActiveRecall)
		for _, ent := range rec.Entities {
			p := ent.Page
			entry := memory.RecallEntry(memory.RenderEntityInput{
				ID:      ent.ID,
				World:   &p,
				Signals: ent.Signals,
			}, s.actorName, query, func(words int) string {
				return fmt.Sprintf("(+%d more words)", words)
			})
			if strings.TrimSpace(entry) != "" {
				parts = append(parts, "What you know: "+entry)
			}
		}
	}
	// Also include personal SQLite memories matching query.
	if mems, err := s.store.SearchMemories(charID, query, 5); err == nil && len(mems) > 0 {
		for _, m := range mems {
			parts = append(parts, fmt.Sprintf("Your note [%s]: %s", m.Topic, m.Content))
		}
	}
	if len(parts) == 0 {
		return "Nothing specific comes to mind."
	}
	return strings.Join(parts, "\n\n")
}

// formatSpeechReply mirrors `speechReply` + `replied` in kazusa-ref `messaging/register.ts:162-171,662-678`.
func formatSpeechReply(res messaging.SpeechResult) string {
	reply := map[string]any{"status": res.Status}
	if res.Status == "interrupted" {
		said := len(res.Said)
		if res.Heard != "" && said > 0 {
			said--
		}
		reply["said"] = said
		reply["of"] = said + len(res.Unsaid)
		if res.Heard != "" {
			reply["heard"] = res.Heard
		}
	}
	b, _ := json.Marshal(reply)
	parts := []string{string(b)}
	if strings.TrimSpace(res.Meanwhile) != "" {
		parts = append(parts, strings.TrimSpace(res.Meanwhile))
	}
	if strings.TrimSpace(res.Unheard) != "" {
		parts = append(parts, strings.TrimSpace(res.Unheard))
	}
	if strings.TrimSpace(res.Ended) != "" {
		parts = append(parts, strings.TrimSpace(res.Ended))
	}
	return strings.Join(parts, "\n\n")
}

// initSpeechHooks wires clock-scaled composing pacing and floor-yield / interruption detection
// into `s.msgSvc` matching kazusa-ref `messaging/register.ts`.
func (s *Server) initSpeechHooks() {
	if s.msgSvc == nil {
		return
	}
	var outbox messaging.OutboxStore
	if s.msgStore != nil {
		if ob, err := messaging.NewSQLiteOutbox(s.msgStore); err == nil {
			outbox = ob
		}
	}
	s.msgSvc.SetSkillText(func(section, agentID string, vars map[string]any) string {
		txt, ok, _ := s.skillTextLoader(agentID).Maybe(section, vars)
		if ok {
			return txt
		}
		return ""
	})
	s.msgSvc.SetSpeechHooks(messaging.SpeechHooks{
		Outbox: outbox,
		Rates:  messaging.DefaultComposingRates(),
		SleepSim: func(ctx context.Context, simMS int64, hurry <-chan struct{}) bool {
			if simMS <= 0 {
				return true
			}
			spd := 1.0
			if s.clk != nil {
				if sp := s.clk.Now().Speed; sp > 0 {
					spd = sp
				}
			} else if _, sp, _ := s.world.State(); sp > 0 {
				spd = sp
			}
			realMS := int64(float64(simMS) / spd)
			if realMS < 5 {
				return true
			}
			// Match sleepSim pacing across from..until so speaking typewriter reveal matches real time,
			// while still aborting immediately on context cancel or hurry signal.
			if realMS > 15000 {
				realMS = 15000
			}
			t := time.NewTimer(time.Duration(realMS) * time.Millisecond)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-hurry:
				return false
			case <-t.C:
				return true
			}
		},
		JudgeSpeech: func(agentID string, facts *messaging.FloorFacts) messaging.FloorChoice {
			if facts == nil || (len(facts.Speaking) == 0 && facts.Turn == "" && facts.Waiting == 0) {
				return messaging.FloorNext
			}
			// Match perception/perception.ts:2286-2356 (`judgeSpeech`) + shared/skills/perception/SKILL.md:232-243.
			var curUnsaid string
			var curSaid []string
			var curSK string
			if s.msgSvc != nil {
				if sp, ok := s.msgSvc.CurrentSpeech(agentID); ok && sp != nil {
					curSaid = sp.Said
					curSK = sp.SessionKey
					if len(sp.Unsaid) > 0 {
						curUnsaid = strings.Join(sp.Unsaid, " / ")
					}
				}
			}
			speakingNames := make([]string, 0, len(facts.Speaking))
			for _, sid := range facts.Speaking {
				speakingNames = append(speakingNames, s.actorName(sid))
			}
			if len(speakingNames) == 0 && facts.Turn != "" {
				speakingNames = append(speakingNames, s.actorName(facts.Turn))
			}
			timeout := time.Duration(s.pluginPerceptionConfig().DecisionTimeoutMS) * time.Millisecond
			if timeout <= 0 || timeout > 8*time.Second {
				timeout = 5 * time.Second
			}
			jctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			stateObj := map[string]any{
				"character":   map[string]any{"id": agentID, "name": s.actorName(agentID)},
				"brainStatus": "busy_thinking",
				"currentSpeech": map[string]any{
					"sessionKey": curSK,
					"medium":     "speaking",
					"said":       curSaid,
					"unsaid":     curUnsaid,
				},
				"speech": map[string]any{
					"sessionKey": curSK,
					"medium":     "speaking",
					"floor": map[string]any{
						"speaking": speakingNames,
						"turn":     facts.Turn,
						"waiting":  facts.Waiting,
					},
				},
			}
			stateBytes, _ := json.Marshal(stateObj)
			questions := map[string]any{
				"floor": map[string]any{
					"type":         "choice",
					"instructions": "The character is about to say currentSpeech.unsaid in a face-to-face conversation, and someone else has the floor. How badly do they want in?",
					"criteria": map[string]string{
						"CUT_IN": "Rare: speak right now over the current speaker out of anger, alarm, urgent correction, or a habit of interrupting.",
						"NEXT":   "Ordinary lively conversation: jump in at the next pause.",
						"WAIT":   "Let the current speaker finish completely and let more eager people speak first out of deference, shyness, laziness, or low urgency.",
					},
				},
			}
			if ans, usage, handled, err := s.callDecisionQuestions(jctx, agentID, string(stateBytes), questions); handled {
				_, _, mdl := s.loadDecisionLLMConfig()
				s.recordDecisionUsage(agentID, s.decisionProviderName(), mdl, usage, err != nil)
				if err == nil {
					switch jevAnswerChoice(ans, "floor") {
					case "CUT_IN":
						return messaging.FloorCutIn
					case "WAIT":
						return messaging.FloorWait
					case "NEXT":
						return messaging.FloorNext
					}
				}
				return messaging.FloorNext
			}
			if bURL, key, mdl := s.loadDecisionLLMConfig(); s.perception != nil && s.llm != nil && bURL != "" && mdl != "" {
				switch s.perception.JudgeSpeech(jctx, s.llm, bURL, key, mdl, s.actorName(agentID), strings.Join(speakingNames, ", "), curUnsaid) {
				case perception.FloorCutIn:
					return messaging.FloorCutIn
				case perception.FloorWait:
					return messaging.FloorWait
				default:
					return messaging.FloorNext
				}
			}
			return messaging.FloorNext
		},
	})
}
