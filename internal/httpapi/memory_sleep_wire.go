package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
)

func (s *Server) loadStatsCatalog() []stats.StatDef {
	statsPath := core.SharedDir(s.cfg.DataDir, "stats.json")
	if s.wikiDir != "" {
		statsPath = filepath.Join(filepath.Dir(s.wikiDir), "stats.json")
	}
	return stats.NewCatalogFile(statsPath, nil).Read()
}

// recordFamiliarityUse persists ACT-R familiarity uses (`memory/familiarity.ts:WithUse`)
// when a character exchanges messages, writes a `remember` note, or visits a place.
func (s *Server) recordFamiliarityUse(agentID string, targetIDs []string, simMS int64) {
	if s.store == nil || agentID == "" || len(targetIDs) == 0 {
		return
	}
	cfg := s.pluginMemoryConfig().Familiarity
	s.familiarityMu.Lock()
	defer s.familiarityMu.Unlock()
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
	s.fullMemMu.Lock()
	embSvc := s.embedSvc
	s.fullMemMu.Unlock()
	if embSvc == nil {
		return nil
	}
	choice := embSvc.Current()
	if choice == nil || !embSvc.Usable(*choice) {
		return nil
	}
	return memory.NewOpenAIBatchEmbedder(choice.BaseURL, choice.Model, choice.Vectors, func() string {
		if s.store != nil {
			if k, _, _, ok := s.store.GetProviderKey(choice.Provider); ok && k != "" {
				return k
			}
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
	// Match #291 (`memory/register.ts:615-626`): never call embeddings before models are ready.
	if s.modelsReady != nil && !s.modelsReady() {
		s.embedRunMu.Lock()
		s.embedAgain = true
		s.embedRunMu.Unlock()
		models.OnceModelsReady(func() {
			s.embedRunMu.Lock()
			need := s.embedAgain && !s.embedRunning
			s.embedRunMu.Unlock()
			if need {
				go s.embedPendingMemoriesAsync()
			}
		})
		return
	}
	// Single-flight coalescing matching memory/register.ts:612-640 (`embedInBackground`).
	s.embedRunMu.Lock()
	if s.embedRunning {
		s.embedAgain = true
		s.embedRunMu.Unlock()
		return
	}
	s.embedRunning = true
	s.embedRunMu.Unlock()
	defer func() {
		s.embedRunMu.Lock()
		again := s.embedAgain
		s.embedAgain = false
		s.embedRunning = false
		s.embedRunMu.Unlock()
		if again {
			go s.embedPendingMemoriesAsync()
		}
	}()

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

func (s *Server) AttachAlwaysKnewClearer(fn func()) {
	s.fullMemMu.Lock()
	s.clearAlwaysKnew = fn
	s.fullMemMu.Unlock()
}

func (s *Server) invalidateAlwaysKnew() {
	s.fullMemMu.Lock()
	fn := s.clearAlwaysKnew
	s.fullMemMu.Unlock()
	if fn != nil {
		fn()
	}
}

func (s *Server) invalidateFullMemoryIndex() {
	s.fullMemMu.Lock()
	mi := s.fullMemIdx
	clearFn := s.clearAlwaysKnew
	s.fullMemMu.Unlock()
	if mi != nil {
		mi.InvalidateWorld()
	}
	if clearFn != nil {
		clearFn()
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

// recollectForDecision mirrors `memory/register.ts:1082-1086` (`recollections`) used by
// `decision-sources.ts:219-239`: wiki-only retrieval filtered to non-salience hits,
// without 2-pass conversation episode scans, query embeddings, or familiarity writes.
func (s *Server) recollectForDecision(charID, stimulus string, seeds []string, curSimMS int64, limit int) []string {
	mi := s.ensureFullMemoryIndex()
	if mi == nil || limit <= 0 {
		return nil
	}
	req := memory.FullRetrievalRequest{
		AgentID:  charID,
		Stimulus: strings.TrimSpace(stimulus),
		Seeds:    seeds,
		Now:      curSimMS,
	}
	entities := memory.RetrieveFull(mi, req)
	out := make([]string, 0, min(len(entities), limit))
	for _, e := range entities {
		nonSalience := false
		for _, sig := range e.Signals {
			if sig != memory.SigSalience {
				nonSalience = true
				break
			}
		}
		if !nonSalience {
			continue
		}
		if rendered := strings.TrimSpace(memory.RenderEntity(e, s.pageName, nil)); rendered != "" {
			out = append(out, rendered)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

// recollectOnYourMind mirrors `memory/recollect.ts` + `memory/retrieve.ts` + `memory/render.ts`
// (`RenderOnYourMind`) used by `context-engine/context-engine.ts` for each character turn.
func (s *Server) recollectOnYourMind(charID, stimulus, taskDesc, charLoc string, hereIDs []string, curSimMS int64, maxTokens int) string {
	text, _ := s.recollectOnYourMindWithIDs(charID, stimulus, taskDesc, charLoc, hereIDs, nil, curSimMS, maxTokens, true)
	return text
}

func (s *Server) recollectOnYourMindForChat(charID, excludeChatID, stimulus, taskDesc, charLoc string, hereIDs, awaitingIDs []string, curSimMS int64, maxTokens int) (string, []string) {
	return s.recollectOnYourMindWithExclude(charID, excludeChatID, stimulus, taskDesc, charLoc, hereIDs, awaitingIDs, curSimMS, maxTokens, true)
}

func (s *Server) recollectOnYourMindWithIDs(charID, stimulus, taskDesc, charLoc string, hereIDs, awaitingIDs []string, curSimMS int64, maxTokens int, isTurn ...bool) (string, []string) {
	return s.recollectOnYourMindWithExclude(charID, "", stimulus, taskDesc, charLoc, hereIDs, awaitingIDs, curSimMS, maxTokens, isTurn...)
}

func (s *Server) recollectOnYourMindWithExclude(charID, excludeChatID, stimulus, taskDesc, charLoc string, hereIDs, awaitingIDs []string, curSimMS int64, maxTokens int, isTurn ...bool) (string, []string) {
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
	storiesInMind := s.storiesOf(charID, curSimMS)
	req.Familiarity = famMap
	req.Stories = storiesInMind.Ease
	// Batch-embed all distinct SearchConcerns via `memory.EmbedQueries` (`memory/embeddings.ts` + `memory/register.ts`).
	emb := s.activeBatchEmbedder()
	if emb != nil {
		concerns := memory.SearchConcerns(req)
		texts := make([]string, len(concerns))
		for i, c := range concerns {
			texts[i] = c.Text
		}
		if len(texts) > 0 {
			if qvs := memory.EmbedQueries(context.Background(), emb, texts, nil); len(qvs) > 0 {
				req.QueryVectors = qvs
				for _, qv := range qvs {
					if len(qv) > 0 {
						req.QueryVector = qv
						break
					}
				}
			}
		}
	}
	if maxTokens <= 0 {
		maxTokens = s.pluginMemoryConfig().MaxTokens
		if maxTokens <= 0 {
			maxTokens = 1500
		}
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
		if len(req.QueryVector) > 0 && emb != nil {
			epQ.Vectors = &messaging.EpisodeVectors{Model: emb.Vectors, ByText: [][]float32{req.QueryVector}}
		}
		eps := s.msgSvc.Episodes(charID, epQ, epBudget)
		for _, ep := range eps {
			if excludeChatID != "" && ep.ChatID == excludeChatID {
				continue
			}
			var lines []string
			for _, m := range ep.Lines {
				who := m.SenderName
				if who == "" {
					who = s.pageName(m.Sender)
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
			NameOf:    s.pageName,
			Focus:     &memory.Focus{Now: curSimMS},
			Whole:     storiesInMind.Whole,
		})
		renderedIDs = ids
		if len(isTurn) > 0 && isTurn[0] {
			s.cameToMind(charID, ids, curSimMS)
		}
		if t := strings.TrimSpace(rendered); t != "" {
			sections = append(sections, t)
		}
	}
	// Match memory/recollect.ts:278-317 & context-engine.ts:420-437: on turns, episodes are rendered once
	// under `mind-chats` by context_engine_wire.go; Pass 1 only feeds `SigEpisode` wiki recall.
	if len(epLines) > 0 && !(len(isTurn) > 0 && isTurn[0]) {
		sections = append(sections, "From earlier conversations:\n"+strings.Join(epLines, "\n---\n"))
	}
	return strings.TrimSpace(strings.Join(sections, "\n\n")), renderedIDs
}

// activeRecallText mirrors `recall` tool execution in kazusa-ref `memory/register.ts`.
func (s *Server) activeRecallText(charID, query string, simMS int64, excludeChatID ...string) string {
	skipChat := ""
	if len(excludeChatID) > 0 {
		skipChat = excludeChatID[0]
	}
	var parts []string
	var episodes []memory.RecollectedEpisode
	qv := s.embedQueryVector(query)
	storiesInMind := s.storiesOf(charID, simMS)
	mi := s.ensureFullMemoryIndex()

	// Collect story source stretches for `storySources: true` (`memory/recollect.ts`).
	var storyLinks []messaging.PageLink
	if mi != nil {
		firstReq := memory.FullRetrievalRequest{
			AgentID:  charID,
			Stimulus: query,
			Stories:  storiesInMind.Ease,
			Now:      simMS,
		}
		if len(qv) > 0 {
			firstReq.QueryVector = qv
		}
		for _, ent := range memory.RetrieveFull(mi, firstReq) {
			if ent.Personal != nil && ent.Personal.Kind == "story" && len(ent.Personal.Said) > 0 {
				storyLinks = append(storyLinks, messaging.PageLink{
					ID:   ent.ID,
					Said: ent.Personal.Said,
				})
			}
		}
	}
	if s.msgSvc != nil {
		maxEp := memory.ActiveRecall.Episodes.Count
		budget := memory.ActiveRecall.Episodes.Tokens
		wText := memory.ActiveRecall.Episodes.Weights["text"]
		epQ := messaging.EpisodeSearchQuery{
			Texts: []string{query},
			Pages: storyLinks,
			Limits: &messaging.EpisodeLimits{
				MaxEpisodes:    &maxEp,
				Diversity:      memory.ActiveRecall.Episodes.Diversity,
				PartialWeights: &messaging.PartialRecallWeights{Text: &wText},
			},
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
			if skipChat != "" && ep.ChatID == skipChat {
				continue
			}
			lines := make([]string, 0, len(ep.Lines))
			for _, m := range ep.Lines {
				who := m.SenderName
				if who == "" {
					who = s.pageName(m.Sender)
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
	st := s.skillTextLoader(charID)
	said := func(ref, fallback string) string {
		if txt, ok, _ := st.Maybe("kazusa-results#"+ref, nil); ok && strings.TrimSpace(txt) != "" {
			return strings.TrimSpace(txt)
		}
		return fallback
	}
	moreFor := func(name string) func(int) string {
		return func(words int) string {
			if txt, ok, _ := st.Maybe("kazusa-deliveries#mind-entry-more", map[string]any{
				"words": strconv.Itoa(words),
				"name":  name,
			}); ok && txt != "" {
				return txt
			}
			return fmt.Sprintf("(+%d more words)", words)
		}
	}
	if len(episodes) > 0 {
		parts = append(parts, said("recall-chats", "What was said, from your chats:"))
		for _, ep := range episodes {
			parts = append(parts, strings.Join(ep.Lines, "\n"))
		}
	}

	if mi != nil {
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
			Stories:  storiesInMind.Ease,
			Now:      simMS,
		}
		if len(qv) > 0 {
			req.QueryVector = qv
		}
		ranked := memory.RetrieveFull(mi, req)
		allowed := map[memory.RetrievalSignal]bool{
			memory.SigMention:  true,
			memory.SigEpisode:  true,
			memory.SigKeyword:  true,
			memory.SigSemantic: true,
			memory.SigStory:    true,
		}
		var eligible []memory.RenderEntityInput
		for _, ent := range ranked {
			matchedSig := false
			for _, sig := range ent.Signals {
				if allowed[sig] {
					matchedSig = true
					break
				}
			}
			if matchedSig {
				eligible = append(eligible, ent)
			}
		}
		kept := eligible
		if len(kept) > memory.ActiveRecall.MaxEntities {
			kept = kept[:memory.ActiveRecall.MaxEntities]
		}
		// Match #292 (`memory/recollect.ts:236-241` & `register.ts:1210`): ensure the nearest sought story gets a slot.
		found := memory.WithNearestStory(eligible, kept)
		foundIDs := make([]string, 0, len(found))
		for _, ent := range found {
			foundIDs = append(foundIDs, ent.ID)
		}
		soughtID := ""
		if stEnt, ok := memory.NearestStory(found); ok {
			soughtID = stEnt.ID
		}
		s.cameToMind(charID, foundIDs, simMS)
		for _, ent := range found {
			entName := ent.ID
			if ent.Personal != nil && ent.Personal.Name != "" {
				entName = ent.Personal.Name
			} else if ent.World != nil && ent.World.Name != "" {
				entName = ent.World.Name
			}
			entry := memory.RecallEntry(ent, s.pageName, query, moreFor(entName), ent.ID == soughtID)
			if strings.TrimSpace(entry) != "" {
				prefix := said("recall-everyone", "Everyone knows:")
				if ent.Personal != nil {
					prefix = said("recall-yours", "You remember:")
				}
				parts = append(parts, prefix+" "+entry)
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
			entName := ent.ID
			if p.Name != "" {
				entName = p.Name
			}
			entry := memory.RecallEntry(memory.RenderEntityInput{
				ID:      ent.ID,
				World:   &p,
				Signals: ent.Signals,
			}, s.pageName, query, moreFor(entName))
			if strings.TrimSpace(entry) != "" {
				parts = append(parts, said("recall-everyone", "Everyone knows:")+" "+entry)
			}
		}
	}
	if len(parts) == 0 {
		return said("recall-nothing", "Nothing comes to mind.")
	}
	return strings.Join(parts, "\n")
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
