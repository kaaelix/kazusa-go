package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

func (s *Server) authoredNameOf() func(id string) (string, bool) {
	var wm *memory.WorldModel
	if mi := s.ensureFullMemoryIndex(); mi != nil {
		wm = mi.World()
	}
	fm := s.ensureFullMap()
	return func(id string) (string, bool) {
		if id == "" {
			return "", false
		}
		if wm != nil {
			if pg, ok := wm.Pages[id]; ok && strings.TrimSpace(pg.Name) != "" {
				return strings.TrimSpace(pg.Name), true
			}
		}
		if fm != nil {
			if pl, ok := fm.Places[id]; ok && strings.TrimSpace(pl.Name) != "" {
				return strings.TrimSpace(pl.Name), true
			}
		}
		if s.store != nil {
			if c, ok := s.store.GetCharacter(id); ok && strings.TrimSpace(c.Name) != "" {
				return strings.TrimSpace(c.Name), true
			}
		}
		return "", false
	}
}

func (s *Server) deliveryTemplate(st core.SkillText, section string, values map[string]any, fallback string) string {
	if txt, ok, err := st.Maybe("kazusa-deliveries#"+section, values); err == nil && ok && txt != "" {
		return txt
	}
	if fallback == "" {
		return ""
	}
	out := fallback
	for k, v := range values {
		out = strings.ReplaceAll(out, "{"+k+"}", fmt.Sprintf("%v", v))
	}
	return strings.TrimSpace(out)
}

func (s *Server) ledgerFormatMap(st core.SkillText) map[string]string {
	keys := []string{
		"records-day",
		"records-chat",
		"record",
		"record-same-minute",
		"record-seen",
		"record-you",
		"record-unknown",
	}
	out := make(map[string]string, len(keys))
	for _, k := range keys {
		if txt, ok, err := st.Maybe("kazusa-deliveries#"+k, nil); err == nil && ok && txt != "" {
			out[k] = txt
		}
	}
	return out
}

// assembleKazusaContext is a 1:1 Go port of `prepareContext` in
// `kazusa-ref/apps/kazusa/plugins/kazusa/src/context-engine/context-engine.ts:195-630`.
func (s *Server) assembleKazusaContext(
	ctx context.Context,
	charID, selfID, cardID, cid, userText string,
	curSimMS int64,
	isOp, outsideWorld bool,
	meta worldPackageMeta,
	cIDs core.ConsoleIDs,
) (sysPrompt string, msgs []providers.ChatMessage, maxContextToks int, curTask taskman.ActiveTask, charLoc string) {
	st := s.skillTextLoader(charID)
	nameOf := s.authoredNameOf()
	ledgerFmt := s.ledgerFormatMap(st)
	d := contextengine.Dialogue

	var worldLang string
	if wr := s.worldRootDir(); wr != "" {
		worldLang = world.SpokenByCharacters(wr)
	}
	if worldLang == "" && s.store != nil {
		var gs map[string]any
		if s.store.GetWorldJSON("general_settings", &gs) {
			if lang, ok := gs["language"].(string); ok && strings.TrimSpace(lang) != "" {
				worldLang = voices.LanguageDisplayName(lang)
			}
		}
	}

	worn := isOp && selfID != "" && selfID != charID
	var charFallbackPrompt string
	if s.store != nil {
		if c, ok := s.store.GetCharacter(cardID); ok {
			charLoc = c.Location
			charFallbackPrompt = c.Prompt
		} else if c, ok := s.store.GetCharacter(charID); ok {
			charLoc = c.Location
			charFallbackPrompt = c.Prompt
		}
	}
	var innerVoiceWho string
	var innerVoiceName string
	var cardText string
	var cardPageName string
	var legacyParts []string
	hasLegacyCard := false
	if !outsideWorld {
		// Match `characters/card.ts:119-129`: on unmigrated worlds, workspace IDENTITY.md/SOUL.md take precedence over wiki card.
		if ws := s.safeWorkspaceDir(cardID); ws != "" {
			for _, fn := range []string{"IDENTITY.md", "SOUL.md"} {
				if raw, err := os.ReadFile(filepath.Join(ws, fn)); err == nil && strings.TrimSpace(string(raw)) != "" {
					legacyParts = append(legacyParts, strings.TrimSpace(string(raw)))
				}
			}
		}
		hasLegacyCard = len(legacyParts) > 0
	}
	hasCard := false
	if !hasLegacyCard && (!outsideWorld || worn) && s.wikiDir != "" {
		if card, ok := characters.ReadCharacterCard(s.wikiDir, cardID); ok && strings.TrimSpace(card.Text) != "" {
			hasCard = true
			cardText = strings.TrimSpace(card.Text)
			cardPageName = card.Page.Name
			if voice, ok := characters.Voice(card.Page); ok {
				innerVoiceWho = voice.Who
				innerVoiceName = voice.Name
			}
		}
	}
	// Match context-engine/register.ts:497-553: on worn console turns without a card file,
	// fall back to console-nobody with roleplay=false (omit conventions/language/MEMORY/mind).
	hasCharacter := !outsideWorld || (worn && hasCard)

	// 1. Static systemPrompt (`context-engine.ts:207-223`):
	//    [roleplay-conventions, language-header, renderAuthoredPage(card), renderAuthoredPage(authoredGuidance)].
	var sysParts []string
	if hasCharacter {
		if rp, ok := st.LoadBody("roleplay-conventions"); ok && rp != "" {
			sysParts = append(sysParts, rp)
		}
		if worldLang != "" {
			if lh, ok, err := st.Maybe("kazusa-deliveries#language-header", map[string]any{"language": worldLang}); err == nil && ok && lh != "" {
				sysParts = append(sysParts, lh)
			}
		}
	}
	if hasLegacyCard {
		sysParts = append(sysParts, characters.RenderAuthoredPage(strings.Join(legacyParts, "\n\n"), nameOf))
	} else if hasCard {
		sysParts = append(sysParts, characters.RenderAuthoredPage(cardText, nameOf))
	} else if !outsideWorld {
		cardFallback := "# " + s.actorName(cardID)
		if strings.TrimSpace(charFallbackPrompt) != "" {
			cardFallback += "\n\n" + strings.TrimSpace(charFallbackPrompt)
		}
		sysParts = append(sysParts, characters.RenderAuthoredPage(cardFallback, nameOf))
	}
	if innerVoiceName == "" {
		innerVoiceName = s.actorName(selfID)
	}
	var guidanceParts []string
	if isOp {
		if worn && hasCard {
			wearName := cardPageName
			if wearName == "" {
				wearName = s.actorName(selfID)
			}
			if wornGuide, ok, err := st.Maybe("kazusa-deliveries#console-wearing", map[string]any{"operator": meta.UserName, "name": wearName}); err == nil && ok && wornGuide != "" {
				guidanceParts = append(guidanceParts, wornGuide)
			}
		} else {
			if nobGuide, ok, err := st.Maybe("kazusa-deliveries#console-nobody", map[string]any{"operator": meta.UserName}); err == nil && ok && nobGuide != "" {
				sysParts = append(sysParts, characters.RenderAuthoredPage(nobGuide, nameOf))
			}
		}
		if guide, ok, err := st.Maybe("kazusa-deliveries#console", map[string]any{"operator": meta.UserName}); err == nil && ok && guide != "" {
			guidanceParts = append(guidanceParts, guide)
		}
	} else if charID == cIDs.Member && cIDs.Member != cIDs.Agent {
		if faceTxt, ok, err := st.Maybe("kazusa-deliveries#console-face", map[string]any{"operator": meta.UserName}); err == nil && ok && faceTxt != "" {
			guidanceParts = append(guidanceParts, faceTxt)
		}
	}
	if len(guidanceParts) > 0 {
		sysParts = append(sysParts, characters.RenderAuthoredPage(strings.Join(guidanceParts, "\n\n"), nameOf))
	}
	staticSystem := strings.TrimSpace(strings.Join(sysParts, "\n\n"))

	// 2. Memory block (`context-engine.ts:267-287`):
	//    `MEMORY.md` with `withPlanHeadings` (plans-day relative headings) + `renderAuthoredPage`.
	var memoryMsg string
	if hasCharacter {
		if ws := s.safeWorkspaceDir(selfID); ws != "" {
			if rawMem, err := os.ReadFile(filepath.Join(ws, "MEMORY.md")); err == nil && strings.TrimSpace(string(rawMem)) != "" {
				withPlans := memory.WithPlanHeadings(strings.TrimSpace(string(rawMem)), func(date string) string {
					when := contextengine.FormatDayFrom(date, curSimMS)
					dateLabel := date
					if parsed, perr := time.Parse("2006-01-02", date); perr == nil {
						simStr := contextengine.FormatSimTime(parsed.UTC().UnixMilli())
						if len(simStr) >= 14 {
							dateLabel = simStr[:14]
						}
					}
					return s.deliveryTemplate(st, "plans-day", map[string]any{
						"when": when,
						"date": dateLabel,
					}, "Plans for {when}, {date}")
				})
				memoryMsg = "Your lasting memories and plans\n\n" + characters.RenderAuthoredPage(withPlans, nameOf)
			}
		}
	}

	// 3. Collect activity records, tail records, recalled episodes, and inbox rows (`context-engine.ts:305-356, 419-437`).
	actCutoff := contextengine.LedgerCutoff(curSimMS, d.ActivityHours, d.ActivityGridHours)
	wordsFrom := contextengine.LedgerCutoff(curSimMS, d.ActivityWordsHours, d.ActivityGridHours)
	var actRecs []contextengine.RecordLine
	if !outsideWorld && s.ledger != nil {
		for _, lr := range s.ledger.ReadRows(selfID, "tasks", actCutoff, 0) {
			actRecs = append(actRecs, contextengine.RecordLine{
				SessionKey: lr.SessionKey,
				Timestamp:  lr.Timestamp,
				Text:       lr.Text,
			})
		}
	}

	// Tail lines + tailChats / latelyChats tracking (`context-engine.ts:311-331`).
	tailChats := make(map[string]bool)
	latelyChats := make(map[string]bool)
	var tailLines []contextengine.RecordLine
	shownIDs := make(map[string]bool)
	if s.msgSvc != nil {
		sk := s.canonicalSendSessionKey(selfID, cid)
		tailKeys := []string{sk}
		tailChats[sk] = true
		seenKey := map[string]bool{sk: true}
		for _, hk := range s.msgSvc.Huddles(selfID, true) {
			if !seenKey[hk] {
				seenKey[hk] = true
				tailKeys = append(tailKeys, hk)
				tailChats[hk] = true
			}
		}
		for _, tk := range s.msgSvc.TalkedInPerson(selfID, curSimMS-int64(d.TailOtherChatsMinutes)*60_000) {
			if !seenKey[tk] {
				seenKey[tk] = true
				tailKeys = append(tailKeys, tk)
				latelyChats[tk] = true
			}
		}
		// Match context-engine/register.ts:368-370: only filter `:chat:direct:user:` from recent tail.
		if !outsideWorld {
			latelyCutoff := curSimMS - int64(d.TailOtherChatsMinutes)*60_000
			for _, row := range s.msgSvc.Inbox(selfID, latelyCutoff, latelyCutoff) {
				if strings.Contains(row.SessionKey, ":chat:direct:user:") {
					continue
				}
				if row.Last.Timestamp >= latelyCutoff && !seenKey[row.SessionKey] {
					seenKey[row.SessionKey] = true
					tailKeys = append(tailKeys, row.SessionKey)
					latelyChats[row.SessionKey] = true
				}
			}
		}
		lines := s.msgSvc.RecentLines(selfID, tailKeys, curSimMS, nil, messaging.TailShape{
			ClosedChunks: d.TailClosedChunks,
			Minutes:      int64(d.TailMinutes),
			MaxTokens:    d.TailChatTokens,
		})
		for _, cl := range lines {
			if cl.ID != "" {
				shownIDs[cl.ID] = true
			}
			tailLines = append(tailLines, contextengine.RecordLine{
				SessionKey: cl.SessionKey,
				Timestamp:  cl.Timestamp,
				Sender:     cl.Sender,
				SenderName: cl.SenderName,
				Text:       cl.Text,
			})
		}
	}
	// Recalled episodes sorted chronologically (`context-engine.ts:419-437`, `register.ts:436-461`) + recalledIds for inbox dedup.
	recalledIDs := make(map[string]bool)
	var renderedEpisodes []string
	if hasCharacter && s.msgSvc != nil && strings.TrimSpace(userText) != "" {
		maxEp := d.EpisodeCount
		// Build full EpisodeSearchQuery (`messaging/episodes.ts`: Context, Speakers, ChatID, Vectors, Diversity).
		tailCtx := make([]string, 0, d.EpisodeContextLines)
		spkSet := make(map[string]bool)
		var speakers []string
		startTail := len(tailLines) - d.EpisodeContextLines
		if startTail < 0 {
			startTail = 0
		}
		for _, tl := range tailLines[startTail:] {
			if strings.TrimSpace(tl.Text) != "" {
				tailCtx = append(tailCtx, tl.Text)
			}
			if tl.Sender != "" && tl.Sender != selfID && !spkSet[tl.Sender] {
				spkSet[tl.Sender] = true
				speakers = append(speakers, tl.Sender)
			}
		}
		var cidPtr *string
		if cid != "" {
			cp := cid
			cidPtr = &cp
		}
		var hidden *messaging.HiddenLines
		if len(shownIDs) > 0 {
			hIDs := make([]string, 0, len(shownIDs))
			for id := range shownIDs {
				hIDs = append(hIDs, id)
			}
			sort.Strings(hIDs)
			hidden = &messaging.HiddenLines{IDs: hIDs}
		}
		epQ := messaging.EpisodeSearchQuery{
			Texts:    []string{userText},
			Context:  strings.Join(tailCtx, "\n"),
			Speakers: speakers,
			ChatID:   cidPtr,
			Hidden:   hidden,
			Recency:  &messaging.EpisodeRecency{Now: curSimMS, Since: curSimMS - int64(d.EpisodeHours)*3_600_000},
			Limits:   &messaging.EpisodeLimits{MaxEpisodes: &maxEp},
		}
		if qv := s.embedQueryVector(userText); len(qv) > 0 {
			vecModel := ""
			if emb := s.activeBatchEmbedder(); emb != nil {
				vecModel = emb.Vectors
			}
			epQ.Vectors = &messaging.EpisodeVectors{Model: vecModel, ByText: [][]float32{qv}}
		}
		eps := s.msgSvc.Episodes(selfID, epQ, d.EpisodeTokens)
		// Sort oldest episode first (`context-engine.ts:428-433`).
		sort.SliceStable(eps, func(i, j int) bool {
			var ti, tj int64
			if len(eps[i].Lines) > 0 {
				ti = eps[i].Lines[0].Timestamp
			}
			if len(eps[j].Lines) > 0 {
				tj = eps[j].Lines[0].Timestamp
			}
			return ti < tj
		})
		for _, ep := range eps {
			// Match context-engine/register.ts `turnChats`: exclude active turn chat from recalled episodes.
			if cid != "" && ep.ChatID == cid {
				continue
			}
			var recs []contextengine.RecordLine
			for _, ln := range ep.Lines {
				if ln.ID != "" {
					if shownIDs[ln.ID] {
						continue
					}
					recalledIDs[ln.ID] = true
				}
				if t := strings.TrimSpace(ln.Text); t != "" {
					recs = append(recs, contextengine.RecordLine{
						SessionKey: ln.SessionKey,
						Timestamp:  ln.Timestamp,
						Sender:     ln.Sender,
						SenderName: ln.SenderName,
						Text:       t,
					})
				}
			}
			if len(recs) > 0 {
				renderedEpisodes = append(renderedEpisodes, contextengine.RenderLedgerLines(recs, 0, ledgerFmt))
			}
		}
	}

	// Inbox formatted with exact `kazusa-deliveries#inbox*` templates & deduped against tail/lately/recalled (`context-engine.ts:305-356`).
	var inboxMsg string
	var awaitingIDs []string
	awaitingSet := map[string]bool{}
	if !outsideWorld {
		recordYou := s.deliveryTemplate(st, "record-you", nil, "you")
		whoLabel := func(id, name string) string {
			if id == selfID {
				return recordYou
			}
			if core.IsGuest(id) {
				return core.PersonLabel(name, id)
			}
			return id
		}
		inboxCutoff := curSimMS - int64(d.InboxHours)*3_600_000
		ownCutoff := curSimMS - int64(d.InboxOwnHours)*3_600_000
		var inboxRows []string
		if s.msgSvc != nil {
			for _, row := range s.msgSvc.Inbox(selfID, inboxCutoff, ownCutoff) {
				if row.Awaiting != nil && row.Awaiting.Sender != "" && !awaitingSet[row.Awaiting.Sender] {
					awaitingSet[row.Awaiting.Sender] = true
					awaitingIDs = append(awaitingIDs, row.Awaiting.Sender)
				}
				// Filter console `:chat:direct:user:` out of in-world inbox (`context-engine/register.ts:212,353-360`).
				if strings.Contains(row.SessionKey, ":chat:direct:user:") {
					continue
				}
				if tailChats[row.SessionKey] {
					continue
				}
				if latelyChats[row.SessionKey] && row.Unread == 0 && row.Awaiting == nil {
					continue
				}
				if row.Awaiting == nil && row.Unread == 0 && row.Last.ID != "" && recalledIDs[row.Last.ID] {
					continue
				}
				memberNames := make([]string, 0, len(row.Others))
				for _, oid := range row.Others {
					memberNames = append(memberNames, whoLabel(oid, ""))
				}
				title := ""
				if strings.TrimSpace(row.Title) != "" {
					title = fmt.Sprintf(` "%s"`, strings.TrimSpace(row.Title))
				}
				vals := map[string]any{
					"chat":    contextengine.FormatSessionHeader(row.SessionKey),
					"title":   title,
					"members": strings.Join(memberNames, ", "),
					"who":     whoLabel(row.Last.Sender, row.Last.SenderName),
					"time":    contextengine.FormatSimTime(row.Last.Timestamp),
					"when":    contextengine.FormatAgo(row.Last.Timestamp, curSimMS),
					"count":   fmt.Sprintf("%d", row.Unread),
					"text":    contextengine.ClipLine(row.Last.Text, d.InboxLineTokens),
				}
				var shown string
				if row.Unread > 0 {
					shown = s.deliveryTemplate(st, "inbox-unread", vals, "- {chat}{title} ({members}): {who}, {when}: {text} ({count} unread)")
				} else {
					shown = s.deliveryTemplate(st, "inbox-row", vals, "- {chat}{title} ({members}): {who}, {when}: {text}")
				}
				if row.Awaiting != nil {
					aw := s.deliveryTemplate(st, "inbox-awaiting", nil, "(unreplied)")
					if aw != "" {
						shown += " " + aw
					}
				}
				inboxRows = append(inboxRows, shown)
				if len(inboxRows) >= d.InboxRows {
					break
				}
			}
		}
		if len(inboxRows) > 0 {
			inboxHdr := s.deliveryTemplate(st, "inbox", nil, "Your other chats")
			inboxMsg = inboxHdr + "\n\n" + strings.Join(inboxRows, "\n")
		}
	}

	// Resolve ContextSettings via shared SettingsStore keyed by brainAgentId (`charID`) (`context-engine/register.ts:311`).
	base := s.contextBaseSettings()
	eff := base
	if s.store != nil {
		_, eff, _ = s.contextSettingsStore().Resolve(base, charID)
	}
	unlimitedBudget := isOp || eff.MaxContextTokens == contextengine.UnlimitedContextTokens
	maxContextToks = eff.MaxContextTokens
	if unlimitedBudget {
		maxContextToks = 128_000
		if s.store != nil {
			sel := s.selectionStore().Read(charID)
			if p, m, ok := models.SplitModelRef(sel.Model); ok {
				var customProvs []providers.CustomProvider
				if s.store.GetWorldJSON("custom_providers", &customProvs) {
					for _, cp := range customProvs {
						if cp.ID != p {
							continue
						}
						for _, cm := range cp.Models {
							if cm.ID == m && cm.ContextWindow >= 16_000 {
								maxContextToks = cm.ContextWindow
								break
							}
						}
					}
				}
			}
		}
	} else if maxContextToks < 6_000 {
		maxContextToks = 6_000
	}
	budget := maxContextToks - 1_536
	if budget < 4_000 {
		budget = 4_000
	}
	onYourMindMaxTok := eff.OnYourMindTokens
	if onYourMindMaxTok <= 0 {
		onYourMindMaxTok = 8_000
	}

	// Precompute `hereIDs` and run `On your mind` recall BEFORE `whereabouts` so `Places you know`
	// excludes recalled entities (`context-engine/register.ts:357,431-469`).
	hereIDs := make([]string, 0, 8)
	hereSet := map[string]bool{}
	if !outsideWorld && s.store != nil && charLoc != "" {
		for _, cidHere := range s.store.ListCharacterIDsAt(charLoc) {
			if cidHere != selfID && (s.stage == nil || s.stage.IsOnstage(cidHere)) {
				var locOther location.LocationRecord
				if s.store.GetAgentJSON(cidHere, "location", &locOther) && locOther.Trip != nil {
					continue
				}
				hereIDs = append(hereIDs, cidHere)
				hereSet[cidHere] = true
			}
		}
	}
	recallLoc := charLoc
	if outsideWorld {
		recallLoc = ""
	}
	var oymText string
	var oymExcludeIDs []string
	if hasCharacter {
		oymText, oymExcludeIDs = s.recollectOnYourMindForChat(selfID, cid, userText, curTask.Description, recallLoc, hereIDs, awaitingIDs, curSimMS, onYourMindMaxTok)
	}

	// 4. Situation block (`context-engine.ts:358-417`): exact headings, Status/Activity/Description/Since, with-you, noted, whereabouts, feelings, states.
	var sitLines []string
	sitLines = append(sitLines, fmt.Sprintf("[%s] Current simulation time", contextengine.FormatSimTime(curSimMS)))
	if !outsideWorld {
		hasTask := s.store != nil && s.store.GetAgentJSON(charID, "task", &curTask) && curTask.ID != ""
		sitLines = append(sitLines, "", "### Current activity")
		if hasTask {
			needsActivity := curTask.EndAtMS <= curSimMS
			statusStr := "under way"
			if needsActivity {
				statusStr = "time to decide what's next"
			}
			typeJSON, _ := json.Marshal(string(curTask.Type))
			descJSON, _ := json.Marshal(curTask.Description)
			actLines := []string{
				"Status: " + statusStr,
				"Activity: " + string(typeJSON),
				"Description: " + string(descJSON),
				fmt.Sprintf("Since %s, until about %s",
					contextengine.FormatClock(curTask.StartedAtMS, curSimMS),
					contextengine.FormatClock(curTask.EndAtMS, curSimMS)),
			}
			if s.msgSvc != nil {
				if comp := s.msgSvc.Company(selfID, curTask.StartedAtMS, curSimMS); len(comp) > 0 {
					cNames := make([]string, 0, len(comp))
					for _, cp := range comp {
						cNames = append(cNames, core.PersonLabel(s.actorName(cp.ID), cp.ID))
					}
					if wy := s.deliveryTemplate(st, "with-you", map[string]any{"people": strings.Join(cNames, ", ")}, ""); wy != "" {
						actLines = append(actLines, wy)
					}
				}
			}
			if s.store != nil {
				saved := taskman.NotesOf(s.store, charID, curTask.ID)
				shownNotes := taskman.NotesWithin(saved, d.NotesTokens, func(n taskman.TurnNote) int {
					return contextengine.EstimateTokens(n.Text) + 2
				})
				if len(shownNotes) > 0 {
					lastTimed := int64(math.MinInt64 / 2)
					noteRows := make([]string, 0, len(shownNotes))
					for _, n := range shownNotes {
						if n.AtMS-lastTimed >= int64(d.RecordGapMinutes)*60_000 {
							lastTimed = n.AtMS
							noteRows = append(noteRows, s.deliveryTemplate(st, "noted-row", map[string]any{
								"time": contextengine.FormatClock(n.AtMS, curSimMS),
								"text": n.Text,
							}, "- {time} {text}"))
						} else {
							noteRows = append(noteRows, s.deliveryTemplate(st, "noted-row-same", map[string]any{
								"text": n.Text,
							}, "- {text}"))
						}
					}
					notedHdr := s.deliveryTemplate(st, "noted", nil, "What you noted:")
					actLines = append(actLines, notedHdr+"\n\n"+strings.Join(noteRows, "\n"))
				}
			}
			sitLines = append(sitLines, strings.Join(actLines, "\n"))
		} else {
			sitLines = append(sitLines, "No activity has been chosen yet.")
		}
		var oymExclSet map[string]bool
		if len(oymExcludeIDs) > 0 {
			oymExclSet = make(map[string]bool, len(oymExcludeIDs))
			for _, id := range oymExcludeIDs {
				oymExclSet[id] = true
			}
		}
		if wb := s.whereaboutsForWithLimit(charID, charLoc, curSimMS, eff.PlacesLimit, userText, oymExclSet); wb != "" {
			sitLines = append(sitLines, "", "### Where you are", wb)
		}
		if s.store != nil {
			var desRec desires.DesireRecord
			var desPtr *desires.DesireRecord
			if s.store.GetAgentJSON(charID, "desires", &desRec) {
				desPtr = &desRec
			}
			dCfg := s.pluginDesiresConfig()
			dLevels := desires.LevelsAt(dCfg, desPtr, curSimMS)
			if fl := desires.FeelingsLine(dCfg, dLevels); fl != "" {
				sitLines = append(sitLines, "", "### How you feel", fl)
			}
			if stText := s.statsSituationFor(selfID, hereIDs, userText); stText != "" {
				sitLines = append(sitLines, "", "### Your state", stText)
			}
		}
	} else if isOp {
		if worn && hasCard && s.store != nil {
			var desRec desires.DesireRecord
			var desPtr *desires.DesireRecord
			if s.store.GetAgentJSON(selfID, "desires", &desRec) {
				desPtr = &desRec
			}
			dCfg := s.pluginDesiresConfig()
			dLevels := desires.LevelsAt(dCfg, desPtr, curSimMS)
			if fl := desires.FeelingsLine(dCfg, dLevels); fl != "" {
				sitLines = append(sitLines, "", "### How you feel", fl)
			}
			if stText := s.statsSituationFor(selfID, hereIDs, userText); stText != "" {
				sitLines = append(sitLines, "", "### Your state", stText)
			}
		}
		if playing := s.playingActorFor(meta.UserID); playing != nil {
			if opTxt, ok, err := st.Maybe("kazusa-deliveries#operator-playing", map[string]any{
				"operator":  meta.UserName,
				"character": core.PersonLabel(playing.Name, playing.ID),
			}); err == nil && ok && opTxt != "" {
				sitLines = append(sitLines, "", opTxt)
			}
		} else if opTxt, ok, err := st.Maybe("kazusa-deliveries#operator-watching", map[string]any{"operator": meta.UserName}); err == nil && ok && opTxt != "" {
			sitLines = append(sitLines, "", opTxt)
		}
	}
	situationMsg := strings.Join(sitLines, "\n")

	// 5. Mind block (`context-engine.ts:419-452`):
	//    `### On your mind` (associative recall + `mind-chats` episodes + `mind-more`) + `### People you know` (roster).
	var mindMsg string
	if hasCharacter {
		var recalledParts []string
		if oymText != "" {
			recalledParts = append(recalledParts, oymText)
		}
		if len(renderedEpisodes) > 0 {
			mcHdr := s.deliveryTemplate(st, "mind-chats", nil, "What you remembered from your chats:")
			recalledParts = append(recalledParts, mcHdr+"\n\n"+strings.Join(renderedEpisodes, "\n\n"))
		}
		var mindSections []string
		if len(recalledParts) > 0 {
			sec := append([]string{"### On your mind"}, recalledParts...)
			if more := s.deliveryTemplate(st, "mind-more", nil, ""); more != "" {
				sec = append(sec, more)
			}
			mindSections = append(mindSections, strings.Join(sec, "\n\n"))
		}
		if rosterStr := s.knownPeopleRosterWithLimit(selfID, curSimMS, hereSet, eff.PeopleLimit); rosterStr != "" {
			mindSections = append(mindSections, "### People you know\n\n"+rosterStr)
		}
		if len(mindSections) > 0 {
			mindMsg = strings.Join(mindSections, "\n\n")
		}
	}

	// 6. Voice-anchor block (`context-engine.ts:456-473`):
	//    Emit `voice-anchor`, `voice-message` (in-world only), and `language-footer` only when `innerVoiceWho != ""`.
	var anchorMsg string
	if innerVoiceWho != "" {
		if !isOp {
			var sks []string
			if cid != "" {
				sks = []string{"agent:" + selfID + ":chat:" + cid}
			}
			s.prepareVoiceMoment(ctx, selfID, cid, userText, curSimMS, sks, nil)
		}
		var voiceParts []string
		if va, ok, err := st.Maybe("kazusa-deliveries#voice-anchor", map[string]any{
			"name": innerVoiceName,
			"who":  characters.RenderAuthoredPage(innerVoiceWho, nameOf),
		}); err == nil && ok && va != "" {
			voiceParts = append(voiceParts, va)
		}
		// Match #295 (`context-engine.ts:464-468`): repeat tool-only reminder right after voice-anchor,
		// kept as its own section so worlds overriding voice-anchor still receive it. Never for console.
		if !isOp {
			if vt, ok, err := st.Maybe("kazusa-deliveries#voice-tools", nil); err == nil && ok && vt != "" {
				voiceParts = append(voiceParts, vt)
			} else {
				voiceParts = append(voiceParts, "You speak, text and act only through tool calls. Anything else you write is private: nobody hears or sees it.")
			}
		}
		if !isOp {
			if offer := s.ensureVoiceMoments().Offered(selfID); offer != nil && offer.To != "" {
				if vm, ok, err := st.Maybe("kazusa-deliveries#voice-message", map[string]any{"who": offer.To}); err == nil && ok && vm != "" {
					voiceParts = append(voiceParts, vm)
				} else {
					voiceParts = append(voiceParts, fmt.Sprintf("You may optionally send one voice message this turn to %s by prefixing one line with `[voice] <spoken words>`.", offer.To))
				}
			}
		}
		if worldLang != "" {
			if lf, ok, err := st.Maybe("kazusa-deliveries#language-footer", map[string]any{"language": worldLang}); err == nil && ok && lf != "" {
				voiceParts = append(voiceParts, lf)
			}
		}
		if len(voiceParts) > 0 {
			anchorMsg = strings.Join(voiceParts, "\n\n")
		}
	}

	// 7. Exact token budget allocation (`context-engine.ts:475-607`):
	//    Fixed: system + memory + situation + mind + turn.
	//    Remaining priority: 1) voice-anchor -> 2) inbox -> 3) tail (newest whole lines within min(tailRoom, remaining)) -> 4) activities (whole records within remaining, day-stamped by records.from).
	sysTok := contextengine.EstimateTokens(staticSystem)
	memTok := contextengine.EstimateTokens(memoryMsg)
	sitTok := contextengine.EstimateTokens(situationMsg)
	mindTok := contextengine.EstimateTokens(mindMsg)
	turnTok := contextengine.EstimateTokens(userText)
	remaining := budget - sysTok - memTok - sitTok - mindTok - turnTok
	if remaining < 0 {
		remaining = 0
	}

	shownAnchor := ""
	if anchorMsg != "" {
		if aTok := contextengine.EstimateTokens(anchorMsg); aTok <= remaining {
			shownAnchor = anchorMsg
			remaining -= aTok
		}
	}
	shownInbox := ""
	if inboxMsg != "" {
		if iTok := contextengine.EstimateTokens(inboxMsg); iTok <= remaining {
			shownInbox = inboxMsg
			remaining -= iTok
		}
	}
	shownTail := ""
	if len(tailLines) > 0 && remaining > 0 {
		tailRoom := d.TailTokens - turnTok
		if tailRoom < 0 {
			tailRoom = 0
		}
		if tailRoom > remaining {
			tailRoom = remaining
		}
		if tailRoom > 0 {
			tailHdr := s.deliveryTemplate(st, "chat-tail", nil, "The conversation so far")
			hdrTok := contextengine.EstimateTokens(tailHdr) + 2
			if tailRoom > hdrTok {
				if tailBody := contextengine.NewestWithin(tailLines, tailRoom-hdrTok, func(slice []contextengine.RecordLine) string {
					return contextengine.RenderLedgerLines(slice, 0, ledgerFmt)
				}); tailBody != "" {
					shownTail = tailHdr + "\n\n" + tailBody
					remaining -= contextengine.EstimateTokens(shownTail)
					if remaining < 0 {
						remaining = 0
					}
				}
			}
		}
	}
	shownActivities := ""
	if !outsideWorld && len(actRecs) > 0 && remaining > 0 {
		actHdr := s.deliveryTemplate(st, "activities", nil, "What you did lately")
		hdrTok := contextengine.EstimateTokens(actHdr) + 8
		if remaining > hdrTok {
			var keepFromPtr *int64
			s.recordsFromMu.Lock()
			if s.recordsFrom != nil {
				if v, ok := s.recordsFrom[charID]; ok && v > 0 {
					cp := v
					keepFromPtr = &cp
				}
			}
			s.recordsFromMu.Unlock()
			if keepFromPtr == nil && s.store != nil {
				var persisted int64
				if s.store.GetAgentJSON(charID, "records_from", &persisted) && persisted > 0 {
					cp := persisted
					keepFromPtr = &cp
					s.recordsFromMu.Lock()
					if s.recordsFrom == nil {
						s.recordsFrom = make(map[string]int64)
					}
					s.recordsFrom[charID] = persisted
					s.recordsFromMu.Unlock()
				}
			}
			if actBody, actFrom := contextengine.RenderLedgerRecords(actRecs, curSimMS, actCutoff, remaining-hdrTok, d.ActivityTrimTo, keepFromPtr, wordsFrom, ledgerFmt); actBody != "" {
				if actFrom != nil {
					s.recordsFromMu.Lock()
					if s.recordsFrom == nil {
						s.recordsFrom = make(map[string]int64)
					}
					changed := s.recordsFrom[charID] != *actFrom
					s.recordsFrom[charID] = *actFrom
					s.recordsFromMu.Unlock()
					if changed && s.store != nil {
						_ = s.store.SetAgentJSON(charID, "records_from", *actFrom)
					}
				}
				const dayMS int64 = 24 * 60 * 60 * 1000
				floorDay := func(v int64) int64 {
					q := v / dayMS
					if v%dayMS != 0 && v < 0 {
						q--
					}
					return q * dayMS
				}
				stamp := floorDay(curSimMS)
				if actFrom != nil {
					stamp = floorDay(*actFrom)
				}
				shownActivities = fmt.Sprintf("[%s] %s\n\n%s", contextengine.FormatSimTime(stamp), actHdr, actBody)
			}
		}
	}

	// Emit messages in exact `context-engine.ts:597-607` slower-to-faster order:
	// system -> memory -> activities -> inbox -> tail -> situation -> mind -> anchor -> turn.
	msgs = make([]providers.ChatMessage, 0, 9)
	if staticSystem != "" {
		msgs = append(msgs, providers.ChatMessage{Role: "system", Content: staticSystem})
	}
	for _, block := range []string{memoryMsg, shownActivities, shownInbox, shownTail, situationMsg, mindMsg, shownAnchor} {
		if strings.TrimSpace(block) != "" {
			msgs = append(msgs, providers.ChatMessage{Role: "user", Content: block})
		}
	}
	if strings.TrimSpace(userText) != "" {
		msgs = append(msgs, providers.ChatMessage{Role: "user", Content: userText})
	}
	return staticSystem, msgs, maxContextToks, curTask, charLoc
}
