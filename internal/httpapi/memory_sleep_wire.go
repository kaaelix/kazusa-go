package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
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
	statsPath := filepath.Join(s.cfg.DataDir, "shared", "stats.json")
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
	cfg := memory.DefaultMemoryConfig()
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
			ws := s.safeWorkspaceDir(agentID)
			if ws == "" {
				return false
			}
			_, err := os.Stat(filepath.Join(ws, "wiki", "days"))
			return err == nil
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
			if s.msgSvc != nil {
				for _, c := range s.msgSvc.Company(agentID, since, s.currentSimMS()) {
					add(c.ID)
				}
			}
			if ws := s.safeWorkspaceDir(agentID); ws != "" {
				for _, sub := range []string{"people", "concepts"} {
					dir := filepath.Join(ws, "wiki", sub)
					entries, err := os.ReadDir(dir)
					if err != nil {
						continue
					}
					for _, e := range entries {
						if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
							add(strings.TrimSuffix(e.Name(), ".md"))
						}
					}
				}
			}
			return out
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
				for _, sub := range []string{"people", "concepts", "days"} {
					p := filepath.Join(ws, "wiki", sub, id+".md")
					if raw, err := os.ReadFile(p); err == nil {
						pg := markdown.ParsePage(string(raw), id+".md")
						pg.ID = id
						if sub == "people" {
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
			case "kazusa-results#looked-back":
				return "Looked back on what happened."
			default:
				return ref
			}
		},
		StatesText: func(agentID string, people []string) string {
			cat := stats.Reviewed(s.loadStatsCatalog())
			if len(cat) == 0 {
				return ""
			}
			var rec stats.FullRecord
			_ = s.store.GetAgentJSON(agentID, "stats", &rec)
			var lines []string
			for _, d := range cat {
				if d.On == "character" {
					var ep *stats.StatEntry
					if e, ok := stats.EntryOf(&rec, stats.StatTarget{Name: d.Name}); ok {
						ep = &e
					}
					val := stats.StatValue(d, ep)
					word, _ := stats.StatWordAndMeaning(d, val)
					lines = append(lines, fmt.Sprintf("- Self (`about: \"me\"`) %s = %s — %s", d.Name, word, stats.DescribeStat(d)))
				}
			}
			for _, p := range people {
				for _, d := range cat {
					if d.On == "pair" {
						var ep *stats.StatEntry
						if e, ok := stats.EntryOf(&rec, stats.StatTarget{Name: d.Name, Toward: p}); ok {
							ep = &e
						}
						val := stats.StatValue(d, ep)
						word, _ := stats.StatWordAndMeaning(d, val)
						lines = append(lines, fmt.Sprintf("- Toward %s (`%s`) %s = %s — %s", s.actorName(p), p, d.Name, word, stats.DescribeStat(d)))
					}
				}
			}
			return strings.Join(lines, "\n")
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
			s.appendTaskLedger(agentID, text, ev.To, "memory.sleep", map[string]any{
				"runId": ev.RunID, "pages": ev.Pages, "newPages": ev.NewPages, "notes": ev.Notes, "dream": ev.Dream,
			})
			if s.world != nil {
				s.world.Broadcast("memory.sleep", []string{agentID}, map[string]any{"id": agentID, "runId": ev.RunID, "pages": ev.Pages})
			}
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
	if s.cfg.DataDir != "" {
		localVec = filepath.Join(s.cfg.DataDir, "memory-vectors.sqlite")
	}
	vecModel := ""
	if s.embedSvc != nil {
		if cur := s.embedSvc.Current(); cur != nil {
			vecModel = cur.Vectors
		}
	}
	mi, err := memory.NewMemoryIndex(memory.MemoryIndexOptions{
		WorldDir:          s.wikiDir,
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
	}, nil)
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
	mi := s.ensureFullMemoryIndex()
	if mi == nil {
		return ""
	}
	here := make([]string, 0, len(hereIDs)+1)
	if charLoc != "" {
		here = append(here, charLoc)
	}
	here = append(here, hereIDs...)

	var famMap map[string]float64
	if s.store != nil {
		var famRec map[string]memory.Uses
		if s.store.GetAgentJSON(charID, "familiarity", &famRec) && len(famRec) > 0 {
			famMap = make(map[string]float64, len(famRec))
			decay := memory.DefaultFamiliarityConfig().Decay
			for id, uses := range famRec {
				famMap[id] = memory.Activation(uses, curSimMS, decay)
			}
		}
	}

	req := memory.BrainRequest(charID, stimulus, taskDesc, here, nil, curSimMS)
	if strings.TrimSpace(req.Stimulus) == "" && strings.TrimSpace(stimulus) != "" {
		// Support plain non-envelope stimulus strings (e.g. task wakes, direct prompts) alongside bullet envelopes.
		req.Stimulus = strings.TrimSpace(stimulus)
	}
	req.Familiarity = famMap
	if qv := s.embedQueryVector(req.Stimulus); len(qv) > 0 {
		req.QueryVector = qv
	}
	entities := memory.RetrieveFull(mi, req)
	if len(entities) == 0 {
		return ""
	}
	if maxTokens <= 0 {
		maxTokens = 1500
	}
	rendered, _ := memory.RenderOnYourMind(entities, memory.RenderOptions{
		MaxTokens: maxTokens,
		NameOf:    s.actorName,
		Focus:     &memory.Focus{Now: curSimMS},
	})
	return strings.TrimSpace(rendered)
}

// activeRecallText mirrors `recall` tool execution in kazusa-ref `memory/register.ts:1091-1138`.
func (s *Server) activeRecallText(charID, query string, simMS int64) string {
	var parts []string
	var episodes []memory.RecollectedEpisode
	if s.msgSvc != nil {
		maxEp := memory.ActiveRecall.Episodes.Count
		budget := memory.ActiveRecall.Episodes.Tokens
		eps := s.msgSvc.Episodes(charID, messaging.EpisodeSearchQuery{
			Texts:   []string{query},
			Recency: &messaging.EpisodeRecency{Now: simMS},
			Limits:  &messaging.EpisodeLimits{MaxEpisodes: &maxEp},
		}, budget)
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
		if qv := s.embedQueryVector(query); len(qv) > 0 {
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
	return strings.Join(parts, "\n\n")
}

// initSpeechHooks wires clock-scaled composing pacing and floor-yield / interruption detection
// into `s.msgSvc` matching kazusa-ref `messaging/register.ts`.
func (s *Server) initSpeechHooks() {
	if s.msgSvc == nil {
		return
	}
	s.msgSvc.SetSpeechHooks(messaging.SpeechHooks{
		Rates: messaging.DefaultComposingRates(),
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
			timeout := time.Duration(perception.DefaultConfig().DecisionTimeoutMS) * time.Millisecond
			if timeout <= 0 || timeout > 8*time.Second {
				timeout = 5 * time.Second
			}
			jctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			if endpointURL, apiKey, model, isJev := s.resolveJevDecisionEndpoint(); isJev && endpointURL != "" && model != "" && decisionCB.Allow(time.Now()) {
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
				ans, usage, err := callJevEvaluate(jctx, endpointURL, apiKey, model, string(stateBytes), questions)
				s.recordDecisionUsage(agentID, "jev", model, usage, err != nil)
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

type promptSection struct {
	text     string
	optional bool
	maxTok   int
}

// assembleBudgetedSystemPrompt enforces effective `MaxContextTokens` and per-section caps
// from `contextengine.SettingsStore` (`context-engine/context-engine.ts`).
func (s *Server) assembleBudgetedSystemPrompt(charID string, sections []promptSection) string {
	baseCfg := contextengine.DefaultConfig()
	base := contextengine.ContextSettings{
		MaxContextTokens:    baseCfg.MaxContextTokens,
		OnYourMindTokens:    2_000,
		PeopleLimit:         12,
		PlacesLimit:         12,
		MaxConcurrentBrains: 4,
	}
	eff := base
	if s.store != nil {
		_, eff, _ = contextengine.NewSettingsStore(s.store).Resolve(base, charID)
	}
	budget := eff.MaxContextTokens - 1_536
	if budget < 4_000 {
		budget = 4_000
	}
	rendered := make([]string, len(sections))
	for i, sec := range sections {
		if strings.TrimSpace(sec.text) == "" {
			continue
		}
		if sec.maxTok > 0 {
			rendered[i] = contextengine.TruncateText(sec.text, sec.maxTok)
		} else {
			rendered[i] = sec.text
		}
	}
	joinAll := func() string {
		var out []string
		for _, r := range rendered {
			if strings.TrimSpace(r) != "" {
				out = append(out, r)
			}
		}
		return strings.Join(out, "\n\n")
	}
	full := joinAll()
	if contextengine.EstimateTokens(full) <= budget {
		return full
	}
	// First halve optional sections from lowest priority (end) to highest.
	for i := len(sections) - 1; i >= 0 && contextengine.EstimateTokens(full) > budget; i-- {
		if !sections[i].optional || rendered[i] == "" {
			continue
		}
		curTok := contextengine.EstimateTokens(rendered[i])
		if curTok > 250 {
			rendered[i] = contextengine.TruncateText(rendered[i], curTok/2)
		} else {
			rendered[i] = ""
		}
		full = joinAll()
	}
	// Drop remaining optional sections if still over budget.
	for i := len(sections) - 1; i >= 0 && contextengine.EstimateTokens(full) > budget; i-- {
		if sections[i].optional && rendered[i] != "" {
			rendered[i] = ""
			full = joinAll()
		}
	}
	if contextengine.EstimateTokens(full) > budget {
		return contextengine.TruncateText(full, budget)
	}
	return full
}

// assembleOpenClawMessages mirrors OpenClaw `ContextEngine.assemble()` +
// `kazusa-ref/src/context-engine/context-engine.ts:505-628`:
// keeps `staticSystem` strictly invariant for provider prompt caching and emits
// ordered slower-to-faster `user` context blocks (`memory`, `activities`, `inbox`,
// `tail`, `situation`, `mind`, `voice-anchor`) before the active `userText` turn.
func (s *Server) assembleOpenClawMessages(charID, staticSystem string, blocks []promptSection, userText string) (string, []providers.ChatMessage, int) {
	baseCfg := contextengine.DefaultConfig()
	base := contextengine.ContextSettings{
		MaxContextTokens:    baseCfg.MaxContextTokens,
		OnYourMindTokens:    2_000,
		PeopleLimit:         12,
		PlacesLimit:         12,
		MaxConcurrentBrains: 4,
	}
	eff := base
	if s.store != nil {
		_, eff, _ = contextengine.NewSettingsStore(s.store).Resolve(base, charID)
	}
	maxCtx := eff.MaxContextTokens
	if maxCtx < 6_000 {
		maxCtx = 6_000
	}
	budget := maxCtx - 1_536
	if budget < 4_000 {
		budget = 4_000
	}

	rendered := make([]string, len(blocks))
	for i, blk := range blocks {
		t := strings.TrimSpace(blk.text)
		if t == "" {
			continue
		}
		if blk.maxTok > 0 {
			rendered[i] = contextengine.TruncateText(t, blk.maxTok)
		} else {
			rendered[i] = t
		}
	}
	totalTokens := func() int {
		tot := contextengine.EstimateTokens(staticSystem) + contextengine.EstimateTokens(userText)
		for _, r := range rendered {
			if r != "" {
				tot += contextengine.EstimateTokens(r)
			}
		}
		return tot
	}
	// First halve optional blocks from lowest priority (end) to highest.
	for i := len(blocks) - 1; i >= 0 && totalTokens() > budget; i-- {
		if !blocks[i].optional || rendered[i] == "" {
			continue
		}
		curTok := contextengine.EstimateTokens(rendered[i])
		if curTok > 250 {
			rendered[i] = contextengine.TruncateText(rendered[i], curTok/2)
		} else {
			rendered[i] = ""
		}
	}
	// Drop remaining optional blocks if still over budget.
	for i := len(blocks) - 1; i >= 0 && totalTokens() > budget; i-- {
		if !blocks[i].optional || rendered[i] == "" {
			continue
		}
		rendered[i] = ""
	}

	msgs := make([]providers.ChatMessage, 0, len(rendered)+2)
	if strings.TrimSpace(staticSystem) != "" {
		msgs = append(msgs, providers.ChatMessage{Role: "system", Content: staticSystem})
	}
	for _, r := range rendered {
		if strings.TrimSpace(r) != "" {
			msgs = append(msgs, providers.ChatMessage{Role: "user", Content: r})
		}
	}
	msgs = append(msgs, providers.ChatMessage{Role: "user", Content: userText})
	return staticSystem, msgs, maxCtx
}
