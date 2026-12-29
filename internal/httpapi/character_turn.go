package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/runtime"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/schale"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
)

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func cloneToolDef(def providers.ToolDef) providers.ToolDef {
	out := def
	if def.Parameters != nil {
		p := make(map[string]any, len(def.Parameters))
		for k, v := range def.Parameters {
			if k == "properties" {
				if pm, ok := v.(map[string]any); ok {
					cp := make(map[string]any, len(pm))
					for pk, pv := range pm {
						cp[pk] = pv
					}
					p[k] = cp
					continue
				}
			}
			if k == "required" {
				if rs, ok := v.([]string); ok {
					p[k] = append([]string(nil), rs...)
					continue
				}
			}
			p[k] = v
		}
		out.Parameters = p
	}
	return out
}

func (s *Server) safeWorkspaceDir(charID string) string {
	if s.workspacesDir == "" || charID == "" || strings.Contains(charID, "..") || strings.ContainsAny(charID, "/\\") {
		return ""
	}
	return filepath.Join(s.workspacesDir, charID)
}

func sanitizeNoteSlug(topic string) string {
	topic = strings.ToLower(strings.TrimSpace(topic))
	var sb strings.Builder
	for _, r := range topic {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			sb.WriteRune(r)
		} else if r == ' ' {
			sb.WriteByte('-')
		}
	}
	res := strings.Trim(sb.String(), "-_")
	if res == "" {
		return "notes"
	}
	return res
}

func (s *Server) runCharacterTurn(cid, charID, reqID, userText, bURL, key, mdl string, curSimMS int64, isGroup bool, isPlayer bool) {
	meta := s.loadWorldMeta()
	cIDs := s.consoleIDs()
	isOp := charID == cIDs.Agent || core.SpeaksAs(cIDs, charID) != charID
	selfID := core.SpeaksAs(cIDs, charID)
	_ = selfID

	// Read exact limits from perception.DefaultConfig() (matching kazusa-ref perception/types.ts).
	pCfg := perception.DefaultConfig()
	maxModelCalls := pCfg.MaxModelCalls
	thinkTimeout := time.Duration(pCfg.MaxThinkingSeconds) * time.Second
	if isOp {
		maxModelCalls = pCfg.SystemAgent.MaxModelCalls
		thinkTimeout = time.Duration(pCfg.SystemAgent.MaxThinkingSeconds) * time.Second
	}

	// Real perception.BrainSlots concurrency queue (maxConcurrentBrains=16, answerPlayersFirst=true).
	// Match perception.ts:1696: systemAgent (console operator) bypasses brain slots.
	// Acquire slot BEFORE starting thinkTimeout / RunLimiter (matching perception.ts:2388-2417)
	// so waiting in line does not burn thinking timeout or leak superseded goroutines.
	if !isOp && s.slots != nil {
		limit := s.slots.Limit(pCfg.MaxConcurrentBrains)
		if limit < 1 {
			limit = 16
		}
		headStart := 0.0
		if isPlayer && s.slots.PlayersFirst(pCfg.AnswerPlayersFirst) {
			headStart = perception.HeadStartOneToOneMS
			if isGroup {
				headStart = perception.HeadStartGroupMS
			}
		}
		granted := make(chan struct{}, 1)
		canceled := make(chan struct{}, 1)
		if !s.slots.AcquireCancelable(charID, limit, func() {
			select {
			case granted <- struct{}{}:
			default:
			}
		}, func() {
			select {
			case canceled <- struct{}{}:
			default:
			}
		}, headStart) {
			select {
			case <-granted:
			case <-canceled:
				return
			}
		}
		// Match perception.ts:2397-2399: if sent offstage or played while waiting in line, release slot immediately.
		if !isOp && s.stage != nil && !s.stage.IsAIControlled(charID) {
			s.slots.Release(charID, limit)
			return
		}
		s.slots.Dispatch(charID)
		defer s.slots.Release(charID, limit)
	}

	// Outer deadline allows tool waits (composing/speaking/floor) without burning thinking budget;
	// RunLimiter enforces exact thinking-only time via per-call HookModelCallStarted/Ended.
	outerTimeout := thinkTimeout * 3
	if outerTimeout < 10*time.Minute {
		outerTimeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), outerTimeout)
	defer cancel()
	if s.limiter != nil {
		var endLimit func()
		ctx, endLimit = s.limiter.Begin(ctx, charID, reqID)
		defer endLimit()
	}

	if s.turnQ != nil {
		s.turnQ.markStart(charID)
		defer s.turnQ.markEnd(charID)
	}
	if s.rt != nil {
		dispEv := &runtime.HookEvent{
			AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS, Prompt: userText,
			Meta: map[string]any{"sessionKey": "agent:" + charID + ":brain"},
		}
		s.rt.Bus.Emit(ctx, runtime.HookBeforeDispatch, dispEv)
		if dispEv.Cancel {
			return
		}
		runEv := &runtime.HookEvent{
			AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS, Prompt: userText,
			Meta: map[string]any{"sessionKey": "agent:" + charID + ":brain"},
		}
		s.rt.Bus.Emit(ctx, runtime.HookBeforeAgentRun, runEv)
		if runEv.Cancel {
			return
		}
	}

	st := s.skillTextLoader(charID)
	var sys strings.Builder
	// Match kazusa-ref context-engine.ts:207-223: load full `roleplay-conventions/SKILL.md`
	// (picking world override like Kivotos's 87-line rules) + optional language header.
	if !isOp {
		if rp, ok := st.LoadBody("roleplay-conventions"); ok && rp != "" {
			sys.WriteString(rp)
			sys.WriteString("\n\n")
		}
		var gs map[string]any
		if s.store.GetWorldJSON("general_settings", &gs) {
			if lang, ok := gs["language"].(string); ok && strings.TrimSpace(lang) != "" {
				if lh, ok, err := st.Maybe("kazusa-deliveries#language-header", map[string]any{"language": strings.TrimSpace(lang)}); err == nil && ok && lh != "" {
					sys.WriteString(lh)
					sys.WriteString("\n\n")
				}
			}
		}
	}
	fmt.Fprintf(&sys, "You are %s.", s.actorName(charID))
	if isGroup {
		sys.WriteString(" Other speakers in this conversation are prefixed with [Name]. Respond naturally without repeating your own name prefix.")
	}

	charLoc := ""
	if c, ok := s.store.GetCharacter(charID); ok {
		charLoc = c.Location
		if c.Prompt != "" {
			sys.WriteString("\n\n## Persona\n")
			sys.WriteString(c.Prompt)
		}
	}
	// Use `selfID` (`core.SpeaksAs`) for wiki card & workspace when console wears a character's face (`context-engine/register.ts:306`).
	cardID := selfID
	if cardID == "" {
		cardID = charID
	}
	outsideWorld := isOp && selfID == charID
	var innerVoiceWho string
	if s.wikiDir != "" {
		if card, ok := characters.ReadCharacterCard(s.wikiDir, cardID); ok {
			files := contextengine.ReadCharacterFiles(s.safeWorkspaceDir(cardID), card.Text)
			if files.Identity != "" {
				sys.WriteString("\n\n## Character Identity\n")
				sys.WriteString(files.Identity)
			}
			if files.Soul != "" {
				sys.WriteString("\n\n## Character Details\n")
				sys.WriteString(files.Soul)
			}
			if voice, ok := characters.Voice(card.Page); ok {
				innerVoiceWho = voice.Who
				sys.WriteString("\n\n## Inner Voice\n")
				sys.WriteString(voice.Who)
			}
		}
	}

	// Match OpenClaw ContextEngine.assemble() + kazusa-ref `context-engine.ts:207-223, 597-607`:
	// 1. `staticSystem` contains ONLY invariant identity/roleplay/guidance (NEVER Sim Time/task/desires)
	//    so provider prompt prefix caches hold across turns.
	// 2. Dynamic context blocks are emitted as separate `user` messages in slower-to-faster order:
	//    memory -> activities (day-stamped) -> inbox -> tail -> situation -> mind -> voice-anchor -> turn.
	var staticRules strings.Builder
	if isOp {
		if selfID != charID {
			if wornGuide, ok, err := st.Maybe("kazusa-deliveries#console-wearing", map[string]any{"operator": meta.UserName, "name": s.actorName(selfID)}); err == nil && ok && wornGuide != "" {
				staticRules.WriteString("\n\n" + wornGuide)
			}
		} else {
			if nobGuide, ok, err := st.Maybe("kazusa-deliveries#console-nobody", map[string]any{"operator": meta.UserName}); err == nil && ok && nobGuide != "" {
				staticRules.WriteString("\n\n" + nobGuide)
			}
		}
		if guide, ok, err := st.Maybe("kazusa-deliveries#console", map[string]any{"operator": meta.UserName}); err == nil && ok && guide != "" {
			staticRules.WriteString("\n\n" + guide)
		}
	} else if charID == cIDs.Member && cIDs.Member != cIDs.Agent {
		if faceTxt, ok, err := st.Maybe("kazusa-deliveries#console-face", map[string]any{"operator": meta.UserName}); err == nil && ok && faceTxt != "" {
			staticRules.WriteString("\n\n" + faceTxt)
		}
	}
	if !isOp {
		var gs map[string]any
		if s.store.GetWorldJSON("general_settings", &gs) {
			if lang, ok := gs["language"].(string); ok && strings.TrimSpace(lang) != "" {
				if lf, ok, err := st.Maybe("kazusa-deliveries#language-footer", map[string]any{"language": strings.TrimSpace(lang)}); err == nil && ok && lf != "" {
					staticRules.WriteString("\n\n" + lf)
				}
			}
		}
	}
	if staticRules.Len() > 0 {
		sys.WriteString(staticRules.String())
	}
	staticSysPrompt := strings.TrimSpace(sys.String())

	// Build dynamic context blocks in exact `context-engine.ts:597-607` slower-to-faster order.
	var contextBlocks []promptSection

	// 1. memory (`MEMORY.md` + Recent Memories)
	var memParts []string
	if ws := s.safeWorkspaceDir(selfID); ws != "" {
		if rawMem, err := os.ReadFile(filepath.Join(ws, "MEMORY.md")); err == nil && strings.TrimSpace(string(rawMem)) != "" {
			memParts = append(memParts, "Your lasting memories and plans\n\n"+strings.TrimSpace(string(rawMem)))
		}
	}
	if mems, err := s.store.SearchMemories(selfID, "", 6); err == nil && len(mems) > 0 {
		var memSB strings.Builder
		memSB.WriteString("## Recent Memories")
		for _, m := range mems {
			fmt.Fprintf(&memSB, "\n- [%s] %s", m.Topic, m.Content)
		}
		memParts = append(memParts, memSB.String())
	}
	if len(memParts) > 0 {
		contextBlocks = append(contextBlocks, promptSection{text: strings.Join(memParts, "\n\n"), optional: true, maxTok: 2000})
	}

	activityBlock, tailBlock, inboxBlock, episodeBlock, _ := s.buildDialogueContext(selfID, cid, userText, curSimMS)

	// 2. activities (day-floored stamp matches `context-engine.ts:570-582` so prefix stays cached all day)
	if !outsideWorld && activityBlock != "" {
		const dayMS int64 = 24 * 60 * 60 * 1000
		dayStamp := (curSimMS / dayMS) * dayMS
		actHdr := "Recent Activities (16h)"
		if h, ok, err := st.Maybe("kazusa-deliveries#activities", nil); err == nil && ok && h != "" {
			actHdr = h
		}
		contextBlocks = append(contextBlocks, promptSection{
			text:     fmt.Sprintf("[%s] %s\n\n%s", contextengine.FormatSimTime(dayStamp), actHdr, activityBlock),
			optional: true,
			maxTok:   1600,
		})
	}

	// 3. inbox (`Other Chats`)
	if !outsideWorld && inboxBlock != "" {
		inboxHdr := "## Other Chats"
		if h, ok, err := st.Maybe("kazusa-deliveries#inbox", nil); err == nil && ok && h != "" {
			inboxHdr = h
		}
		contextBlocks = append(contextBlocks, promptSection{
			text:     inboxHdr + "\n\n" + inboxBlock,
			optional: true,
			maxTok:   800,
		})
	}

	// 4. tail (`Conversation Context` + `Earlier Episodes`)
	if tailBlock != "" {
		tailHdr := "## Conversation Context"
		if h, ok, err := st.Maybe("kazusa-deliveries#chat-tail", nil); err == nil && ok && h != "" {
			tailHdr = h
		}
		contextBlocks = append(contextBlocks, promptSection{
			text:     tailHdr + "\n\n" + tailBlock,
			optional: true,
			maxTok:   contextengine.Dialogue.TailTokens,
		})
	}
	if !outsideWorld && episodeBlock != "" {
		contextBlocks = append(contextBlocks, promptSection{
			text:     "## Earlier Episodes\n" + episodeBlock,
			optional: true,
			maxTok:   contextengine.Dialogue.EpisodeTokens,
		})
	}

	// 5. situation (`Sim Time`, SCHALE duty, whereabouts, task, desires, states, people, operator status)
	var sitSB strings.Builder
	fmt.Fprintf(&sitSB, "## Situation\nSim Time: %s", contextengine.FormatSimTime(curSimMS))
	var curTask taskman.ActiveTask
	hereIDs := make([]string, 0, 8)
	hereSet := map[string]bool{}
	if !outsideWorld {
		if s.wikiDir != "" {
			_, spd, _ := s.world.State()
			if ds, ok := schale.CurrentStatus(filepath.Dir(filepath.Dir(s.wikiDir)), curSimMS, spd); ok {
				fmt.Fprintf(&sitSB, "\nSCHALE Office Duty: %s (%s)", ds.Name, ds.Shift)
			}
		}
		if wb := s.whereaboutsFor(charID, charLoc, curSimMS); wb != "" {
			fmt.Fprintf(&sitSB, "\nWhere you are: %s", wb)
		}
		if s.store.GetAgentJSON(charID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(curSimMS) {
			fmt.Fprintf(&sitSB, "\nCurrent Task: %s", taskman.SummaryLine(curTask))
			if saved := taskman.NotesOf(s.store, charID, curTask.ID); len(saved) > 0 {
				for i := len(saved) - 1; i >= 0 && i >= len(saved)-3; i-- {
					fmt.Fprintf(&sitSB, "\n- Task note: %s", saved[i].Text)
				}
			}
		}
		var desRec desires.DesireRecord
		var desPtr *desires.DesireRecord
		if s.store.GetAgentJSON(charID, "desires", &desRec) {
			desPtr = &desRec
		}
		dCfg := desires.DefaultConfig()
		dLevels := desires.LevelsAt(dCfg, desPtr, curSimMS)
		if fl := desires.FeelingsLine(dCfg, dLevels); fl != "" {
			sitSB.WriteString("\nHow you feel: " + fl)
		}
		if charLoc != "" {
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
			if stText := s.statsSituationFor(selfID, hereIDs); stText != "" {
				sitSB.WriteString("\n\n## Current States\n" + stText)
			}
			if rosterStr := s.knownPeopleRoster(selfID, curSimMS, hereSet); rosterStr != "" {
				sitSB.WriteString("\n\n## People You Know\n" + rosterStr)
			}
		}
		if skSum := strings.TrimSpace(s.characterSkillSummary(selfID)); skSum != "" {
			sitSB.WriteString("\n\n" + skSum)
		}
	} else if isOp {
		if playing := s.playingActorFor(meta.UserID); playing != nil {
			if opTxt, ok, err := st.Maybe("kazusa-deliveries#operator-playing", map[string]any{
				"operator":  meta.UserName,
				"character": core.PersonLabel(playing.Name, playing.ID),
			}); err == nil && ok && opTxt != "" {
				sitSB.WriteString("\n\n" + opTxt)
			}
		} else if opTxt, ok, err := st.Maybe("kazusa-deliveries#operator-watching", map[string]any{"operator": meta.UserName}); err == nil && ok && opTxt != "" {
			sitSB.WriteString("\n\n" + opTxt)
		}
	}
	contextBlocks = append(contextBlocks, promptSection{text: sitSB.String(), optional: false, maxTok: 2600})

	// 6. mind (`On Your Mind` associative recall)
	onYourMindMaxTok := 1500
	if s.store != nil {
		ss := contextengine.NewSettingsStore(s.store)
		_, eff, _ := ss.Resolve(contextengine.ContextSettings{OnYourMindTokens: 1500}, selfID)
		if eff.OnYourMindTokens > 0 {
			onYourMindMaxTok = eff.OnYourMindTokens
		}
	}
	if oym := s.recollectOnYourMind(selfID, userText, curTask.Description, charLoc, hereIDs, curSimMS, onYourMindMaxTok); oym != "" {
		contextBlocks = append(contextBlocks, promptSection{text: "## On Your Mind\n" + oym, optional: true, maxTok: onYourMindMaxTok})
	}

	// 7. voice-anchor + auto VoiceMoments offer (matching `context-engine.ts:456-470, 529-534, 605`)
	if !isOp {
		s.prepareVoiceMoment(ctx, selfID, cid, userText, curSimMS)
		defer s.ensureVoiceMoments().Over(selfID)
		var voiceParts []string
		if innerVoiceWho != "" {
			if va, ok, err := st.Maybe("kazusa-deliveries#voice-anchor", map[string]any{
				"name": s.actorName(selfID),
				"who":  innerVoiceWho,
			}); err == nil && ok && va != "" {
				voiceParts = append(voiceParts, va)
			}
		}
		if offer := s.ensureVoiceMoments().Offered(selfID); offer != nil && offer.To != "" {
			if vm, ok, err := st.Maybe("kazusa-deliveries#voice-message", map[string]any{"who": offer.To}); err == nil && ok && vm != "" {
				voiceParts = append(voiceParts, vm)
			} else {
				voiceParts = append(voiceParts, fmt.Sprintf("You may optionally send one voice message this turn to %s by prefixing one line with `[voice] <spoken words>`.", offer.To))
			}
		}
		if len(voiceParts) > 0 {
			contextBlocks = append(contextBlocks, promptSection{text: strings.Join(voiceParts, "\n\n"), optional: true, maxTok: 1400})
		}
	}

	sysPrompt, msgs, maxContextToks := s.assembleOpenClawMessages(charID, staticSysPrompt, contextBlocks, userText)
	if s.rt != nil {
		ev := &runtime.HookEvent{
			AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS, System: sysPrompt, Prompt: userText, Model: mdl, Provider: s.cfg.DefaultProv,
			Meta: map[string]any{"callId": reqID + ":0"},
		}
		s.rt.Bus.Emit(ctx, runtime.HookBeforeAgentReply, ev)
		if ev.Cancel {
			s.rt.Bus.Emit(ctx, runtime.HookAgentEnd, ev)
			return
		}
		s.rt.Bus.Emit(ctx, runtime.HookBeforePromptBuild, ev)
		if ev.System != sysPrompt {
			sysPrompt = ev.System
			if len(msgs) > 0 && msgs[0].Role == "system" {
				msgs[0].Content = sysPrompt
			}
		}
		s.rt.Bus.Emit(ctx, runtime.HookBeforeModelResolve, ev)
		if ev.Provider != "" && ev.Provider != s.cfg.DefaultProv {
			if pbURL, pKey, pMdl := s.loadLLMConfig(ev.Provider); pbURL != "" {
				bURL, key = pbURL, pKey
				if ev.Model == "" && pMdl != "" {
					mdl = pMdl
				}
			}
		}
		if ev.Model != "" {
			mdl = ev.Model
		}
		s.rt.Bus.Emit(ctx, runtime.HookLLMInput, ev)
	}
	if s.rt == nil && s.rec != nil {
		s.rec.RecordPrompt(curSimMS, charID, reqID, "chat", sysPrompt, userText)
	}

	// Official Kazusa messaging + memory character tools matching kazusa-ref 1:1
	// (no invented legacy tools like move_to_place / finish_task / send_dm / send_sticker).
	tools := []providers.ToolDef{
		{
			Name:        "send_message",
			Description: "Send a text message to a direct or group chat.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"sessionKey": map[string]any{"type": "string", "description": "Chat address e.g. chat:direct:airi-kurimura or chat:group:..."},
					"text":       map[string]any{"type": "string", "description": "Lines to text, one bubble per line (use [sticker=name] for stickers)"},
				},
				"required": []string{"sessionKey", "text"},
			},
		},
		{
			Name:        "speak",
			Description: "Speak aloud or act in your current location.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"text": map[string]any{"type": "string", "description": "Lines said aloud or *actions* (optionally prefixed with [face=name])"},
					"to":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional character IDs here to turn to"},
				},
				"required": []string{"text"},
			},
		},
		{
			Name:        "create_group",
			Description: "Create a new group chat with one or more characters.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"members": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1, "description": "Character IDs to invite"},
					"title":   map[string]any{"type": "string", "description": "Optional group chat title"},
				},
				"required": []string{"members"},
			},
		},
		{
			Name:        "list_chats",
			Description: "List your chats (optionally filtered by query), or open a chat by sessionKey to read what is new.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":      map[string]any{"type": "string", "description": "Optional search query across titles and members"},
					"sessionKey": map[string]any{"type": "string", "description": "Optional chat address to open and read"},
				},
			},
		},
		{
			Name:        "manage_chat",
			Description: "Manage or leave a chat/conversation.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":     map[string]any{"type": "string", "enum": []string{"rename", "add_members", "remove_members", "leave", "join"}},
					"sessionKey": map[string]any{"type": "string"},
					"members":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "minItems": 1},
					"title":      map[string]any{"type": "string", "minLength": 1},
				},
				"required": []string{"action", "sessionKey"},
			},
		},
		{
			Name:        "manage_friend",
			Description: "Add someone as a friend (accepting a request or sending one), or delete them.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"action":  map[string]any{"type": "string", "enum": []string{"add", "delete"}},
					"who":     map[string]any{"type": "string", "description": "Character ID"},
					"message": map[string]any{"type": "string", "description": "Optional note with a friend request"},
				},
				"required": []string{"action", "who"},
			},
		},
		{
			Name:        "recall",
			Description: "Search past conversations and memories on a topic.",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]any{"type": "string"}},
				"required":   []string{"query"},
			},
		},
		{
			Name:        "memory_search",
			Description: "Semantically/lexically search your personal MEMORY.md, personal wiki notes, and world wiki pages.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"query":      map[string]any{"type": "string", "description": "Search query"},
					"maxResults": map[string]any{"type": "number", "description": "Maximum results (default 6, max 20)"},
					"minScore":   map[string]any{"type": "number", "description": "Optional minimum score threshold"},
				},
				"required": []string{"query"},
			},
		},
		{
			Name:        "memory_get",
			Description: "Read a safe snippet of lines from your MEMORY.md, memory/*.md, personal wiki/*.md, or shared/wiki/*.md.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"path":  map[string]any{"type": "string", "description": "Relative path (e.g. MEMORY.md, wiki/people/airi.md, shared/wiki/characters/airi.md)"},
					"from":  map[string]any{"type": "number", "description": "1-based starting line number (default 1)"},
					"lines": map[string]any{"type": "number", "description": "Number of lines to return (default 80, max 200)"},
				},
				"required": []string{"path"},
			},
		},
		{
			Name:        "remember",
			Description: "Save a durable personal note about someone, a place, a thing, or your own plans (`me`).",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"about":     map[string]any{"type": "string", "description": "Subject ID/name, or `me` for your own plans"},
					"note":      map[string]any{"type": "string", "description": "What you want to remember"},
					"source":    map[string]any{"type": "string", "description": "seen it | told by <id> | overheard <id> | read it | my guess"},
					"certainty": map[string]any{"type": "string", "enum": []string{"sure", "think so", "suspect", "doubt it"}},
					"on":        map[string]any{"type": "string", "description": "Optional YYYY-MM-DD date"},
					"new":       map[string]any{"type": "boolean"},
				},
				"required": []string{"about", "note"},
			},
		},
		{
			Name:        "reflect",
			Description: "Update your personal view, feelings, or reflection about someone or yourself.",
			Parameters: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"about":         map[string]any{"type": "string"},
					"view":          map[string]any{"type": "string"},
					"add":           map[string]any{"type": "string"},
					"replace":       map[string]any{"type": "string"},
					"with":          map[string]any{"type": "string"},
					"summary":       map[string]any{"type": "string"},
					"relation":      map[string]any{"type": "string"},
					"openThreads":   map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"theyThinkOfMe": map[string]any{"type": "string"},
					"goals":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"dream":         map[string]any{"type": "string"},
					"states":        map[string]any{"type": "object"},
					"new":           map[string]any{"type": "boolean"},
				},
				"required": []string{"about"},
			},
		},
		{
			Name:        "skills_read",
			Description: "Read a skill guide by its exact name (e.g. fight-play, world-building, world-update).",
			Parameters: map[string]any{
				"type":       "object",
				"properties": map[string]any{"name": map[string]any{"type": "string", "description": "Exact skill name"}},
				"required":   []string{"name"},
			},
		},
	}

	// Match apps/kazusa/base.json:2-28 & 408-422:
	// Console operator (ARONA) does NOT get in-world character tools (`speak`, `create_group`, `manage_chat`,
	// `manage_friend`, `start_task`, `delay_task`, `change_state`), and gets console workspace tools (`ls`, `read`).
	if isOp {
		denyConsole := map[string]bool{
			"speak": true, "create_group": true, "manage_chat": true, "manage_friend": true,
			"start_task": true, "delay_task": true, "change_state": true,
		}
		filtered := make([]providers.ToolDef, 0, len(tools))
		for _, t := range tools {
			if !denyConsole[t.Name] {
				filtered = append(filtered, t)
			}
		}
		filtered = append(filtered,
			providers.ToolDef{
				Name:        "ls",
				Description: "List files in a directory inside the world folder.",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{"path": map[string]any{"type": "string", "description": "Relative path inside the world folder (default '.')"}},
				},
			},
			providers.ToolDef{
				Name:        "read",
				Description: "Read a text file inside the world folder.",
				Parameters: map[string]any{
					"type":       "object",
					"properties": map[string]any{"path": map[string]any{"type": "string", "description": "Relative path inside the world folder"}},
					"required":   []string{"path"},
				},
			},
			providers.ToolDef{
				Name:        "write",
				Description: "Create or overwrite a UTF-8 text file inside the world folder (e.g. wiki pages, skills, character cards).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":    map[string]any{"type": "string", "description": "Relative path inside the world folder"},
						"content": map[string]any{"type": "string", "description": "Full UTF-8 file content to write"},
					},
					"required": []string{"path", "content"},
				},
			},
			providers.ToolDef{
				Name:        "edit",
				Description: "Replace an exact substring in an existing text file inside the world folder.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path":    map[string]any{"type": "string", "description": "Relative path inside the world folder"},
						"oldText": map[string]any{"type": "string", "description": "Exact existing text to replace"},
						"newText": map[string]any{"type": "string", "description": "Replacement text"},
					},
					"required": []string{"path", "oldText", "newText"},
				},
			},
		)
		tools = filtered
	}

	// Merge runtime plugin tools without duplicating local tool names or leaking denied tools to console.
	localNames := make(map[string]bool, len(tools))
	localSchemas := make(map[string]map[string]any, len(tools))
	for _, t := range tools {
		localNames[t.Name] = true
		localSchemas[t.Name] = t.Parameters
	}
	if s.rt != nil {
		denyConsoleRT := map[string]bool{"start_task": true, "delay_task": true, "change_state": true}
		charStatCat := s.statsCatalogFor(charID)
		ownStats := stats.OwnChoices(charStatCat)
		changesSchema := stats.ChangesParameter(charStatCat)
		ownStatNames := make([]string, 0, len(ownStats))
		for _, osd := range ownStats {
			ownStatNames = append(ownStatNames, osd.Name)
		}
		for _, def := range s.rt.Tools().Defs(isOp) {
			if isOp && denyConsoleRT[def.Name] {
				continue
			}
			// Match `stats/register.ts:559-578`: omit `change_state` when character has no own changeable states/outfits.
			if def.Name == "change_state" {
				if len(ownStatNames) == 0 {
					continue
				}
				def = cloneToolDef(def)
				if props, ok := def.Parameters["properties"].(map[string]any); ok {
					props["name"] = map[string]any{"type": "string", "enum": ownStatNames}
					props["value"] = map[string]any{"type": []string{"string", "number"}}
				}
			}
			// Match `stats/register.ts:274-280`: include `changes` (with catalog `{data}` & required) ONLY when character has own changeable states/outfits.
			if def.Name == "start_task" {
				def = cloneToolDef(def)
				if props, ok := def.Parameters["properties"].(map[string]any); ok {
					if changesSchema != nil {
						props["changes"] = changesSchema
						if req, ok := def.Parameters["required"].([]string); ok {
							hasChanges := false
							for _, r := range req {
								if r == "changes" {
									hasChanges = true
									break
								}
							}
							if !hasChanges {
								def.Parameters["required"] = append(append([]string(nil), req...), "changes")
							}
						}
					} else {
						delete(props, "changes")
					}
				}
			}
			if !localNames[def.Name] {
				tools = append(tools, def)
			}
		}
	}
	// Enrich tool wording from `kazusa-tools/SKILL.md` (`skill-text.ts` describeTool)
	// including real character `{faces}` and `{stickers}` lists.
	charMoods, charStickers := s.characterExpressionLists(charID)
	facesStr := "none"
	if len(charMoods) > 0 {
		facesStr = strings.Join(charMoods, ", ")
	}
	stickersStr := "none"
	if len(charStickers) > 0 {
		stickersStr = strings.Join(charStickers, ", ")
	}
	toolVals := map[string]any{
		"minDuration": 10,
		"faces":       facesStr,
		"stickers":    stickersStr,
	}
	for i := range tools {
		tools[i].Description, tools[i].Parameters = st.DescribeTool(tools[i].Name, tools[i].Description, tools[i].Parameters, toolVals)
	}

	spokeOrMessaged := false
	execTool := func(tctx context.Context, name, argsJSON string) (string, error) {
		_, _, ts := s.world.State()
		tsMS := int64(ts * 1000)
		// Dispatch plugin tools through runtime.ToolRegistry (fires before_tool_call / after_tool_call).
		if !localNames[name] && s.rt != nil {
			return s.rt.Tools().Execute(tctx, s.rt.Bus, runtime.ToolContext{
				AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: tsMS,
			}, name, argsJSON)
		}
		var args map[string]any
		if argsJSON != "" {
			if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
				return "", fmt.Errorf("invalid JSON arguments for %s: %v", name, err)
			}
		}
		if args == nil {
			args = map[string]any{}
		}
		if sch, ok := localSchemas[name]; ok {
			if err := runtime.ValidateToolArgs(sch, args); err != nil {
				return "", err
			}
		}
		var outStr string
		var toolErr error
		ev := &runtime.HookEvent{
			AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: tsMS, ToolName: name, ToolArgs: argsJSON,
		}
		if s.rt != nil {
			s.rt.Bus.Emit(tctx, runtime.HookBeforeToolCall, ev)
			if ev.Cancel {
				return "", fmt.Errorf("%s", ev.Reason)
			}
		}

		stripShown := func(v string) string {
			return strings.Trim(strings.TrimSpace(v), "`\"'")
		}

		switch name {
		case "send_message":
			skArg := stripShown(fmt.Sprint(args["sessionKey"]))
			if _, ok := args["sessionKey"].(string); !ok {
				skArg = ""
			}
			targetID := skArg
			if _, after, ok := strings.Cut(targetID, ":chat:"); ok {
				targetID = after
			} else {
				targetID = strings.TrimPrefix(targetID, "chat:")
			}
			text, _ := args["text"].(string)
			roster := s.allRosterMap()
			bubbles := s.parseCharacterBubbles(charID, text, false)
			if targetID == "" || len(bubbles) == 0 {
				toolErr = fmt.Errorf("sessionKey and text required")
			} else if strings.HasPrefix(targetID, "huddle:") {
				toolErr = fmt.Errorf("That's a conversation in person, so this did not run. Say it with `speak`.")
			} else if isOp && !strings.Contains(targetID, "user:") && targetID != meta.UserID {
				toolErr = fmt.Errorf("Console can only send messages in operator chats, not in-world chats.")
			} else if !isOp && (strings.HasPrefix(targetID, "direct:user:") || strings.HasPrefix(targetID, "user:")) {
				toolErr = fmt.Errorf("You cannot message a user outside the world directly.")
			} else if !strings.Contains(targetID, ":") && !roster[targetID] {
				toolErr = fmt.Errorf("%q is not a valid chat address; use chat:direct:<id> or chat:group:<id>", skArg)
			} else {
				destChat := targetID
				if !strings.Contains(destChat, ":") {
					destChat = "direct:" + targetID
				}
				senderActor := selfID
				if senderActor == "" {
					senderActor = charID
				}
				sendSK := skArg
				if !strings.HasPrefix(sendSK, "agent:") {
					sendSK = s.canonicalSendSessionKey(senderActor, destChat)
				}
				if !isOp && s.perception != nil {
					var lastSpokeAt *int64
					lookupChat := destChat
					if canonID, cerr := messaging.CanonicalConversationID(senderActor, sendSK); cerr == nil && canonID != "" {
						lookupChat = canonID
					}
					if s.msgSvc != nil && s.msgSvc.HasChat(lookupChat) {
						hist := s.msgSvc.ObserveChatHistory(lookupChat, nil, 10)
						for i := len(hist.Messages) - 1; i >= 0; i-- {
							if hist.Messages[i].SenderID == senderActor {
								t := hist.Messages[i].Timestamp
								lastSpokeAt = &t
								break
							}
						}
					}
					if s.perception.HoldBackAt(charID, sendSK, lastSpokeAt) {
						toolErr = fmt.Errorf("You already stepped back from that chat; wait for something new before texting again.")
						break
					}
				}
				// Gate `[voice]` bubbles AFTER HoldBackAt (`messaging/register.ts:730-770`):
				// if not offered this turn (or already used / wrong chat), downgrade cleanly to plain speech.
				for bi := range bubbles {
					if bubbles[bi].Type == "voice" {
						if isOp || !s.ensureVoiceMoments().Use(senderActor, sendSK) {
							bubbles[bi].Type = "speech"
							bubbles[bi].Voice = nil
						}
					}
				}
				var lastChat string
				var lastSeq int64
				var lastText string
				var speechRes messaging.SpeechResult
				usedSpeak := false
				if s.msgSvc != nil {
					if s.perception != nil {
						s.perception.Speaking(charID)
					}
					reqKey := fmt.Sprintf("sm-%d", time.Now().UnixNano())
					// Match messaging/register.ts:782: unpaced = isOp so console replies immediately.
					sres, serr := s.msgSvc.Speak(tctx, senderActor, s.actorName(senderActor), messaging.SpeechParams{
						RequestID:  reqKey,
						SessionKey: sendSK,
						Aloud:      false,
						Messages:   bubbles,
					}, roster, isOp)
					if serr != nil {
						toolErr = serr
					} else {
						usedSpeak = true
						speechRes = sres
						bChat := sres.ChatID
						if bChat == "" {
							bChat = destChat
							if _, after, ok := strings.Cut(sres.SessionKey, ":chat:"); ok && after != "" {
								bChat = after
							}
						}
						lastChat = bChat
						saidText := strings.Join(sres.Said, "\n")
						if saidText != "" {
							if sseq, aerr := s.store.AppendMessage(ts, bChat, senderActor, saidText); aerr == nil {
								lastSeq = sseq
							}
						}
						lastText = saidText
						aud := []string{senderActor}
						if s.msgSvc.HasChat(bChat) {
							aud = s.msgSvc.MembersOf(bChat)
						} else if targetID != "" {
							aud = append(aud, targetID)
						}
						s.world.Broadcast("chat.created", aud, map[string]any{"chatId": bChat})
						deliveredIDs := make(map[string]bool, len(sres.MessageIDs))
						for _, mid := range sres.MessageIDs {
							deliveredIDs[mid] = true
						}
						fetchN := len(sres.MessageIDs) + 12
						if fetchN < 16 {
							fetchN = 16
						}
						hist := s.msgSvc.ObserveChatHistory(bChat, nil, fetchN)
						for _, lm := range hist.Messages {
							if (len(deliveredIDs) > 0 && !deliveredIDs[lm.ID]) || (len(deliveredIDs) == 0 && lm.SenderID != senderActor) {
								continue
							}
							s.world.Broadcast("message.sent", aud, map[string]any{
								"chatId":  bChat,
								"message": clientMessageMap(lm),
							})
							if lm.Type == "voice" && lm.Text != "" && s.tts != nil && s.store != nil {
								var vs map[string]any
								when := "players"
								if s.store.GetWorldJSON("voice_settings", &vs) {
									if wv, ok := vs["when"].(string); ok && wv != "" {
										when = wv
									}
								}
								sel := s.readModelSelection()
								if when != "asked" && sel.Voice != "" && sel.Voice != "off" {
									if prov, model, ok := strings.Cut(sel.Voice, "/"); ok {
										if ws := s.safeWorkspaceDir(senderActor); ws != "" {
											vf, ver := voices.ReadVoiceProfile(ws)
											if vp, ok := voices.VoiceFor(vf, ver, prov, true, senderActor); ok && vp.ID != "" {
												vBase, vKey := s.voiceProviderConfig(prov)
												s.sharedClipCache().PreSynthesizeWithCredsAsync(s.tts, prov, model, vp.ID, lm.Text, vBase, vKey)
											}
										}
									}
								}
							}
						}
						if s.msgDB != nil {
							for bi, line := range sres.Said {
								mid := fmt.Sprintf("%s-%d", reqKey, bi)
								if bi < len(sres.MessageIDs) {
									mid = sres.MessageIDs[bi]
								}
								_, _ = s.msgDB.Append(messaging.StoredMessage{
									ID: mid, ChatID: bChat, Sender: senderActor, Text: line, Type: "speech", Timestamp: tsMS,
								})
							}
						}
					}
				} else {
					for bi, bub := range bubbles {
						dseq, err := s.store.AppendMessage(ts, destChat, charID, bub.Text)
						if err != nil {
							toolErr = err
							break
						}
						lastSeq = dseq
						lastText = bub.Text
						lastChat = destChat
						bMsg := map[string]any{
							"id": fmt.Sprintf("msg-%d", dseq), "requestId": fmt.Sprintf("sm-%d-%d", dseq, bi), "sequence": dseq,
							"senderId": charID, "senderName": s.actorName(charID), "text": bub.Text, "timestamp": tsMS,
						}
						if bub.Type != "" && bub.Type != "speech" {
							bMsg["type"] = bub.Type
						}
						s.world.Broadcast("message.sent", []string{charID, targetID}, map[string]any{
							"chatId":  destChat,
							"message": bMsg,
						})
					}
				}
				if toolErr == nil && lastChat != "" {
					if usedSpeak && len(speechRes.Said) == 0 {
						outStr = formatSpeechReply(speechRes)
						break
					}
					spokeOrMessaged = true
					if s.perception != nil {
						go s.perception.Speaking(charID)
					}
					if usedSpeak {
						outStr = formatSpeechReply(speechRes)
					} else {
						outStr = `{"status":"delivered"}`
					}
					// Wake recipient(s) using canonical chat members & recipient-perspective sessionKey
					// (1:1 with kazusa-ref `messaging/messaging.ts:3475-3490` notifyCopy).
					var wakePeers []string
					isGrpMsg := strings.HasPrefix(destChat, "group:") || strings.HasPrefix(lastChat, "group:")
					if s.msgSvc != nil && s.msgSvc.HasChat(lastChat) {
						if k, ok := s.msgSvc.KindOf(lastChat); ok {
							isGrpMsg = k != "direct"
						}
						for _, m := range s.msgSvc.MembersOf(lastChat) {
							if m != charID && m != senderActor && m != meta.UserID && !strings.HasPrefix(m, "user:") && !strings.HasPrefix(m, "guest:") {
								wakePeers = append(wakePeers, m)
							}
						}
					} else if len(speechRes.Recipients) > 0 {
						for _, m := range speechRes.Recipients {
							if m != charID && m != senderActor && m != meta.UserID && !strings.HasPrefix(m, "user:") && !strings.HasPrefix(m, "guest:") {
								wakePeers = append(wakePeers, m)
							}
						}
					} else {
						tgt := strings.TrimPrefix(destChat, "direct:")
						if !strings.Contains(tgt, ":") && tgt != charID && tgt != senderActor && tgt != meta.UserID && !strings.HasPrefix(tgt, "user:") && roster[tgt] {
							wakePeers = append(wakePeers, tgt)
						}
					}
					for idx, peer := range wakePeers {
						if s.stage == nil || s.stage.IsAIControlled(peer) {
							if s.turnQ != nil {
								peerSK := s.canonicalSendSessionKey(peer, lastChat)
								wait := s.coalesceDelayFor(peer, perception.PendingItem{
									SessionKey: peerSK, Sender: charID, OneToOne: !isGrpMsg,
								})
								s.turnQ.enqueue(queuedStimulus{
									chatID: lastChat, sessionKey: peerSK, deliveryIDs: speechRes.MessageIDs,
									charID: peer, planID: fmt.Sprintf("%s-sm-%d-%d", reqID, lastSeq, idx),
									senderID: charID, senderName: s.actorName(charID), text: lastText,
									simMS: tsMS, isGroup: isGrpMsg, byPlayer: false,
									baseURL: bURL, apiKey: key, model: mdl, floorIdx: idx,
								}, wait)
							}
						}
					}
				}
			}
		case "speak":
			text, _ := args["text"].(string)
			bubbles := s.parseCharacterBubbles(charID, text, true)
			if len(bubbles) == 0 {
				toolErr = fmt.Errorf("text required")
			} else {
				huddleChat := cid
				if charLoc != "" && (strings.HasPrefix(cid, "tasks:") || strings.HasPrefix(cid, "direct:")) {
					huddleChat = "huddle:" + charLoc
				}
				// Match messaging/register.ts:837-854: omitting `to` passes Members: nil
				// (continue current huddle or speak aloud to self; never hijack every person in the room).
				var targets []string
				if rawTo, ok := args["to"].([]any); ok && len(rawTo) > 0 {
					for _, x := range rawTo {
						if sx, ok := x.(string); ok && strings.TrimSpace(sx) != "" && sx != charID {
							targets = append(targets, strings.TrimSpace(sx))
						}
					}
				}
				roster := s.allRosterMap()
				bChat := huddleChat
				delivered := false
				var speakRes messaging.SpeechResult
				var sseq int64
				reqKey := fmt.Sprintf("spk-%d", time.Now().UnixNano())
				if s.msgSvc != nil && charLoc != "" {
					sres, serr := s.msgSvc.Speak(tctx, charID, s.actorName(charID), messaging.SpeechParams{
						RequestID: reqKey,
						Members:   targets,
						Aloud:     true,
						Messages:  bubbles,
					}, roster, false)
					if serr != nil {
						toolErr = serr
					} else {
						speakRes = sres
						if sres.ChatID != "" {
							bChat = sres.ChatID
							delivered = true
						} else if _, after, ok := strings.Cut(sres.SessionKey, ":chat:"); ok && after != "" {
							bChat = after
							delivered = true
						}
						if delivered {
							if saidText := strings.Join(sres.Said, "\n"); saidText != "" {
								sseq, _ = s.store.AppendMessage(ts, bChat, charID, saidText)
							}
							aud := s.msgSvc.MembersOf(bChat)
							if len(aud) == 0 {
								aud = append([]string{charID}, targets...)
							}
							s.world.Broadcast("chat.created", aud, map[string]any{"chatId": bChat})
							deliveredIDs := make(map[string]bool, len(sres.MessageIDs))
							for _, mid := range sres.MessageIDs {
								deliveredIDs[mid] = true
							}
							fetchN := len(sres.MessageIDs) + 12
							if fetchN < 16 {
								fetchN = 16
							}
							hist := s.msgSvc.ObserveChatHistory(bChat, nil, fetchN)
							for _, lm := range hist.Messages {
								if (len(deliveredIDs) > 0 && !deliveredIDs[lm.ID]) || (len(deliveredIDs) == 0 && (lm.SenderID != charID || lm.Type == "action")) {
									continue
								}
								s.world.Broadcast("message.sent", aud, map[string]any{
									"chatId":  bChat,
									"message": clientMessageMap(lm),
								})
							}
						}
					}
				}
				if toolErr == nil && !delivered {
					sseq, toolErr = s.store.AppendMessage(ts, bChat, charID, bubbles[len(bubbles)-1].Text)
					if toolErr == nil {
						for bi, bub := range bubbles {
							bMsg := map[string]any{
								"id": fmt.Sprintf("msg-%d-%d", sseq, bi), "requestId": fmt.Sprintf("spk-%d-%d", sseq, bi), "sequence": sseq,
								"senderId": charID, "senderName": s.actorName(charID), "text": bub.Text, "timestamp": tsMS,
							}
							if bub.Type != "" && bub.Type != "speech" {
								bMsg["type"] = bub.Type
							}
							if bub.Face != nil && bub.Face.Name != "" {
								bMsg["face"] = map[string]string{"name": bub.Face.Name}
							}
							s.world.Broadcast("message.sent", append([]string{charID}, targets...), map[string]any{
								"chatId":  bChat,
								"message": bMsg,
							})
						}
					}
				}
				if toolErr == nil && s.msgDB != nil {
					if delivered {
						for bi, line := range speakRes.Said {
							mid := fmt.Sprintf("%s-%d", reqKey, bi)
							if bi < len(speakRes.MessageIDs) {
								mid = speakRes.MessageIDs[bi]
							}
							_, _ = s.msgDB.Append(messaging.StoredMessage{
								ID: mid, ChatID: bChat, Sender: charID, Text: line, Type: "speech", Timestamp: tsMS,
							})
						}
					} else {
						for bi, bub := range bubbles {
							_, _ = s.msgDB.Append(messaging.StoredMessage{
								ID: fmt.Sprintf("msg-%d-%d", sseq, bi), ChatID: bChat, Sender: charID, Text: bub.Text, Type: bub.Type, Timestamp: tsMS,
							})
						}
					}
				}
				if toolErr == nil {
					spokeOrMessaged = true
					if delivered {
						outStr = formatSpeechReply(speakRes)
					} else {
						outStr = `{"status":"delivered"}`
					}
					// Wake actual huddle members with ONLY actually spoken lines (never unsaid interrupted bubbles).
					wakeAudience := targets
					if delivered && s.msgSvc != nil && s.msgSvc.HasChat(bChat) {
						wakeAudience = s.msgSvc.MembersOf(bChat)
					}
					s.recordMessageFamiliarity(charID, append([]string{charID}, wakeAudience...), tsMS)
					allSpkText := ""
					if delivered {
						allSpkText = strings.Join(speakRes.Said, "\n")
					} else {
						spkLines := make([]string, 0, len(bubbles))
						for _, b := range bubbles {
							if b.Text != "" {
								spkLines = append(spkLines, b.Text)
							}
						}
						allSpkText = strings.Join(spkLines, "\n")
					}
					if allSpkText == "" {
						wakeAudience = nil
					}
					for idx, peer := range wakeAudience {
							if peer == charID || peer == meta.UserID || peer == "owner" || strings.HasPrefix(peer, "user:") {
								continue
							}
							if s.stage != nil && !s.stage.IsAIControlled(peer) {
								continue
							}
							if s.turnQ != nil {
								peerSK := s.canonicalSendSessionKey(peer, bChat)
								wait := s.coalesceDelayFor(peer, perception.PendingItem{
									SessionKey: peerSK, Sender: charID, OneToOne: false,
								})
								s.turnQ.enqueue(queuedStimulus{
									chatID: bChat, sessionKey: peerSK, deliveryIDs: speakRes.MessageIDs,
									charID: peer, planID: fmt.Sprintf("%s-spk-%d-%d", reqID, sseq, idx),
									senderID: charID, senderName: s.actorName(charID), text: allSpkText,
									simMS: tsMS, isGroup: true, byPlayer: false,
									baseURL: bURL, apiKey: key, model: mdl, floorIdx: idx,
								}, wait)
							}
						}
					}
				}
		case "create_group":
			title, _ := args["title"].(string)
			title = strings.TrimSpace(title)
			var invited []string
			if rawM, ok := args["members"].([]any); ok {
				for _, x := range rawM {
					if sx, ok := x.(string); ok {
						id := stripShown(sx)
						if id != "" && id != charID {
							invited = append(invited, id)
						}
					}
				}
			}
			if len(invited) == 0 {
				toolErr = fmt.Errorf("at least one member character ID is required")
			} else {
				gid := fmt.Sprintf("group:%d", time.Now().UnixNano())
				members := append([]string{charID}, invited...)
				if s.msgSvc != nil {
					roster := s.allRosterMap()
					sum, err := s.msgSvc.CreateGroup(charID, invited, title, roster)
					if err != nil {
						toolErr = err
						break
					}
					if sum.SessionKey != "" {
						if _, after, ok := strings.Cut(sum.SessionKey, ":chat:"); ok && after != "" {
							gid = after
						} else {
							gid = strings.TrimPrefix(sum.SessionKey, "chat:")
						}
						members = sum.Members
					}
				}
				if strings.HasPrefix(gid, "group:") {
					chatsMu.Lock()
					allChats := s.loadChats()
					allChats = append(allChats, persistedChat{
						ID:         gid,
						SessionKey: "agent:" + charID + ":chat:" + gid,
						Type:       "group",
						Name:       title,
						Members:    members,
					})
					_ = s.saveChats(allChats)
					chatsMu.Unlock()
					s.world.Broadcast("chat.created", members, map[string]any{"chatId": gid, "name": title, "members": members})
				}
				outStr = fmt.Sprintf(`{"sessionKey":"chat:%s","members":%s}`, gid, mustJSON(members))
			}
		case "list_chats":
			skArg, _ := args["sessionKey"].(string)
			skArg = stripShown(skArg)
			qArg, _ := args["query"].(string)
			qArg = strings.TrimSpace(qArg)
			listActor := selfID
			if listActor == "" {
				listActor = charID
			}
			if s.msgSvc == nil {
				outStr = "[]"
			} else if skArg != "" {
				if isOp && !strings.Contains(skArg, "user:") && !strings.Contains(skArg, meta.UserID) {
					toolErr = fmt.Errorf("Console can only read operator chats.")
				} else if !isOp && strings.Contains(skArg, "user:") {
					toolErr = fmt.Errorf("No chat found for %s.", skArg)
				} else if opened, ok := s.msgSvc.ReadChat(listActor, skArg); ok && opened != nil {
					if s.perception != nil && len(opened.Keys) > 0 {
						s.perception.ReadElsewhere(charID, opened.Keys)
					}
					var lines []string
					for _, ln := range opened.Lines {
						lines = append(lines, fmt.Sprintf("[%s] %s: %s", contextengine.FormatSimTime(ln.Timestamp), ln.SenderName, ln.Text))
					}
					if len(lines) == 0 {
						outStr = "No messages in " + skArg
					} else {
						outStr = strings.Join(lines, "\n")
					}
				} else {
					outStr = "No messages in " + skArg
				}
			} else {
				chats := s.msgSvc.ListChats(listActor, qArg)
				filtered := make([]messaging.ChatSummary, 0, len(chats))
				for _, c := range chats {
					if isOp && !audienceHasUser(c.Members) {
						continue
					}
					if !isOp && audienceHasUser(c.Members) {
						continue
					}
					filtered = append(filtered, c)
				}
				if len(filtered) == 0 {
					outStr = "No chats yet. Use send_message with chat:direct:<id> or create_group to start one."
				} else {
					b, _ := json.Marshal(filtered)
					outStr = string(b)
				}
			}
		case "manage_friend":
			act, _ := args["action"].(string)
			who := stripShown(fmt.Sprint(args["who"]))
			noteMsg, _ := args["message"].(string)
			noteMsg = strings.TrimSpace(noteMsg)
			if who == "" || who == charID {
				toolErr = fmt.Errorf("valid character ID required for who")
			} else if !s.allRosterMap()[who] {
				toolErr = fmt.Errorf("%q is not a valid character ID", who)
			} else if s.friends == nil {
				outStr = "ok"
			} else {
				var ch messaging.FriendChange
				var ferr error
				if act == "delete" {
					ch, ferr = s.friends.Remove(charID, who)
				} else {
					ch, ferr = s.friends.Add(charID, who)
				}
				if ferr != nil {
					toolErr = ferr
				} else {
					s.world.Broadcast("friends", []string{charID, who}, map[string]any{"pair": []string{charID, who}})
					// Deliver friend-request / accept / delete notice to the direct chat and wake AI recipient (`messaging/messaging.ts:994-1060`).
					noticeText := ""
					switch ch {
					case messaging.FriendAskedChange:
						noticeText = fmt.Sprintf("%s sends a friend request.", s.actorName(charID))
						if noteMsg != "" {
							noticeText += " " + noteMsg
						}
					case messaging.FriendAccepted:
						noticeText = fmt.Sprintf("%s accepts the friend request.", s.actorName(charID))
					case messaging.FriendDeleted:
						noticeText = fmt.Sprintf("%s removes %s from friends.", s.actorName(charID), s.actorName(who))
					}
					if noticeText != "" {
						pair := []string{charID, who}
						if pair[0] > pair[1] {
							pair[0], pair[1] = pair[1], pair[0]
						}
						dmChat := "direct:" + messaging.MessagingID(pair)
						_, _ = s.store.AppendMessage(ts, dmChat, charID, noticeText)
						s.world.Broadcast("message.sent", []string{charID, who}, map[string]any{
							"chatId": dmChat,
							"message": map[string]any{
								"id":         fmt.Sprintf("fr-%d", time.Now().UnixNano()),
								"senderId":   charID,
								"senderName": s.actorName(charID),
								"text":       noticeText,
								"type":       "action",
								"timestamp":  tsMS,
							},
						})
						if who != meta.UserID && !strings.HasPrefix(who, "user:") && (s.stage == nil || s.stage.IsAIControlled(who)) {
							peerSK := "agent:" + who + ":chat:direct:" + charID
							item := perception.PendingItem{
								ID: fmt.Sprintf("fr-%d", time.Now().UnixNano()), SessionKey: peerSK,
								Sender: charID, SenderName: s.actorName(charID), Text: noticeText,
								Timestamp: tsMS, OneToOne: true,
							}
							if s.perception != nil {
								s.perception.Receive(who, item)
							}
							if s.turnQ != nil {
								s.turnQ.enqueue(queuedStimulus{
									chatID: dmChat, sessionKey: peerSK, charID: who,
									planID: fmt.Sprintf("fr-%s-%d", charID, time.Now().UnixNano()),
									senderID: charID, senderName: s.actorName(charID), text: noticeText,
									simMS: tsMS, isGroup: false, byPlayer: false,
									baseURL: bURL, apiKey: key, model: mdl,
								}, s.coalesceDelayFor(who, item))
							}
						}
					}
					outStr = fmt.Sprintf("%s (%s)", ch, s.actorName(who))
				}
			}
		case "manage_chat":
			act, _ := args["action"].(string)
			act = strings.TrimSpace(act)
			if act == "add" {
				act = "add_members"
			} else if act == "remove" {
				act = "remove_members"
			}
			sk := stripShown(fmt.Sprint(args["sessionKey"]))
			if _, ok := args["sessionKey"].(string); !ok {
				sk = ""
			}
			targetChat := ""
			if sk != "" {
				if _, after, ok := strings.Cut(sk, ":chat:"); ok && after != "" {
					targetChat = after
				} else {
					targetChat = strings.TrimPrefix(sk, "chat:")
				}
			}
			if targetChat == "" {
				targetChat, _ = args["chatId"].(string)
			}
			if targetChat == "" {
				targetChat = cid
			}
			if strings.TrimSpace(sk) == "" {
				sk = s.canonicalSendSessionKey(charID, targetChat)
			}
			title, _ := args["title"].(string)
			var mlist []string
			if rawM, ok := args["members"].([]any); ok {
				for _, x := range rawM {
					if sx, ok := x.(string); ok && strings.TrimSpace(sx) != "" {
						mlist = append(mlist, strings.TrimSpace(sx))
					}
				}
			}
			if act == "leave" {
				// Matches messaging/register.ts:997-1015: 2-step confirmation applies to group chats only (huddles leave on 1st call).
				isHuddleLeave := strings.HasPrefix(targetChat, "huddle:")
				if !isHuddleLeave && s.msgSvc != nil && s.msgSvc.HasChat(targetChat) {
					if k, ok := s.msgSvc.KindOf(targetChat); ok && k == "huddle" {
						isHuddleLeave = true
					}
				}
				if !isHuddleLeave && s.turns != nil && !s.turns.MeansToLeave(charID, targetChat) {
					outStr = "Are you sure you want to leave " + targetChat + "? Call manage_chat(action=\"leave\") once more if you truly mean to leave."
					break
				}
			}
			if s.msgSvc != nil {
				sum, merr := s.msgSvc.ManageChat(charID, messaging.ManageChatParams{
					Action:     act,
					SessionKey: sk,
					Title:      strings.TrimSpace(title),
					Members:    mlist,
				}, s.allRosterMap())
				if merr != nil {
					toolErr = merr
				} else {
					outStr = fmt.Sprintf("manage_chat %s ok (%s, members=%d)", act, sum.SessionKey, len(sum.Members))
				}
			} else {
				outStr = "manage_chat " + act + " applied"
			}
		case "recall":
			q, _ := args["query"].(string)
			outStr = s.activeRecallText(charID, q, tsMS)
		case "memory_search":
			q, _ := args["query"].(string)
			q = strings.TrimSpace(q)
			if q == "" {
				toolErr = fmt.Errorf("query is required")
				break
			}
			maxRes := 6
			if mr, ok := args["maxResults"].(float64); ok && mr >= 1 {
				maxRes = int(mr)
				if maxRes > 20 {
					maxRes = 20
				}
			}
			minScore := 0.0
			if ms, ok := args["minScore"].(float64); ok && ms > 0 {
				minScore = ms
			}
			type memSearchHit struct {
				Path      string  `json:"path"`
				Scope     string  `json:"scope"`
				PageID    string  `json:"pageId,omitempty"`
				Layer     string  `json:"layer,omitempty"`
				StartLine int     `json:"startLine,omitempty"`
				EndLine   int     `json:"endLine,omitempty"`
				Score     float64 `json:"score"`
				Snippet   string  `json:"snippet"`
			}
			clipRunes := func(s string, maxR int) string {
				rs := []rune(s)
				if len(rs) <= maxR {
					return s
				}
				return string(rs[:maxR]) + "…"
			}
			results := make([]memSearchHit, 0)
			if ws := s.safeWorkspaceDir(charID); ws != "" {
				// Scan MEMORY.md and memory/*.md for direct line matches.
				var files []string
				if _, err := os.Stat(filepath.Join(ws, "MEMORY.md")); err == nil {
					files = append(files, "MEMORY.md")
				}
				if entries, err := os.ReadDir(filepath.Join(ws, "memory")); err == nil {
					for _, e := range entries {
						if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
							files = append(files, "memory/"+e.Name())
						}
					}
				}
				qTerms := strings.Fields(strings.ToLower(q))
				for _, rel := range files {
					if len(results) >= maxRes*2 {
						break
					}
					raw, err := os.ReadFile(filepath.Join(ws, filepath.FromSlash(rel)))
					if err != nil {
						continue
					}
					fileLines := strings.Split(string(raw), "\n")
					for idx, ln := range fileLines {
						low := strings.ToLower(ln)
						matched := 0
						for _, term := range qTerms {
							if len(term) >= 2 && strings.Contains(low, term) {
								matched++
							}
						}
						if matched == 0 {
							continue
						}
						sc := float64(matched) / float64(max(1, len(qTerms)))
						if sc < minScore {
							continue
						}
						end := idx + 3
						if end > len(fileLines) {
							end = len(fileLines)
						}
						snip := clipRunes(strings.TrimSpace(strings.Join(fileLines[idx:end], "\n")), 400)
						results = append(results, memSearchHit{
							Path: rel, Scope: memory.PersonalScope(charID),
							StartLine: idx + 1, EndLine: end, Score: sc, Snippet: snip,
						})
						if len(results) >= maxRes*2 {
							break
						}
					}
				}
			}
			if mi := s.ensureFullMemoryIndex(); mi != nil {
				_ = mi.World()
				_ = mi.Personal(charID)
				hits := mi.Search(charID, q, maxRes)
				for _, h := range hits {
					if h.Score < minScore {
						continue
					}
					relPath := "shared/wiki/" + h.PageID + ".md"
					if h.Scope == memory.PersonalScope(charID) {
						relPath = "wiki/" + h.PageID + ".md"
					}
					snip := clipRunes(strings.TrimSpace(h.Text), 450)
					results = append(results, memSearchHit{
						Path: relPath, Scope: h.Scope, PageID: h.PageID,
						Layer: string(h.Layer), Score: h.Score, Snippet: snip,
					})
				}
			}
			sort.SliceStable(results, func(i, j int) bool { return results[i].Score > results[j].Score })
			if len(results) > maxRes {
				results = results[:maxRes]
			}
			outStr = mustJSON(map[string]any{"results": results, "provider": "kazusa-memory-index"})
		case "memory_get":
			rel, _ := args["path"].(string)
			rel = strings.TrimSpace(rel)
			clean := filepath.Clean(filepath.FromSlash(rel))
			if rel == "" || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(rel, "..") ||
				strings.HasSuffix(strings.ToLower(clean), ".sqlite") || strings.HasSuffix(strings.ToLower(clean), ".db") {
				toolErr = fmt.Errorf("invalid memory path")
				break
			}
			slash := filepath.ToSlash(clean)
			var fullPath string
			if strings.HasPrefix(slash, "shared/wiki/") {
				if wr := s.worldRootDir(); wr != "" {
					fullPath = filepath.Join(wr, clean)
					if _, err := os.Stat(fullPath); os.IsNotExist(err) && strings.Count(slash, "/") == 2 {
						base := strings.TrimPrefix(slash, "shared/wiki/")
						for _, sub := range []string{"characters", "concepts", "places", "groups", "entities/characters", "entities/places", "entities/concepts"} {
							cand := filepath.Join(wr, "shared", "wiki", filepath.FromSlash(sub), base)
							if _, serr := os.Stat(cand); serr == nil {
								fullPath = cand
								break
							}
						}
					}
				}
			} else if slash == "MEMORY.md" || strings.HasPrefix(slash, "memory/") || strings.HasPrefix(slash, "wiki/") {
				if ws := s.safeWorkspaceDir(charID); ws != "" {
					fullPath = filepath.Join(ws, clean)
					if _, err := os.Stat(fullPath); os.IsNotExist(err) && strings.HasPrefix(slash, "wiki/") && strings.Count(slash, "/") == 1 {
						// Resolve flat wiki/<id>.md to personal wiki subfolders.
						base := strings.TrimPrefix(slash, "wiki/")
						for _, sub := range []string{"people", "characters", "concepts", "places", "days", "groups"} {
							cand := filepath.Join(ws, "wiki", sub, base)
							if _, serr := os.Stat(cand); serr == nil {
								fullPath = cand
								break
							}
						}
					}
				}
			} else {
				toolErr = fmt.Errorf("path must be MEMORY.md, memory/*, wiki/*, or shared/wiki/*")
				break
			}
			if fullPath == "" {
				toolErr = fmt.Errorf("workspace not configured")
				break
			}
			raw, rerr := os.ReadFile(fullPath)
			if rerr != nil {
				if os.IsNotExist(rerr) {
					outStr = mustJSON(map[string]any{"path": slash, "text": ""})
				} else {
					toolErr = rerr
				}
				break
			}
			fromLine := 1
			if fl, ok := args["from"].(float64); ok && fl >= 1 {
				fromLine = int(fl)
			}
			maxLines := 80
			if ml, ok := args["lines"].(float64); ok && ml >= 1 {
				maxLines = int(ml)
				if maxLines > 200 {
					maxLines = 200
				}
			}
			allLines := strings.Split(string(raw), "\n")
			startIdx := fromLine - 1
			if startIdx > len(allLines) {
				startIdx = len(allLines)
			}
			endIdx := startIdx + maxLines
			if endIdx > len(allLines) {
				endIdx = len(allLines)
			}
			outStr = mustJSON(map[string]any{
				"path":  slash,
				"from":  fromLine,
				"lines": endIdx - startIdx,
				"text":  strings.Join(allLines[startIdx:endIdx], "\n"),
			})
		case "remember":
			about, _ := args["about"].(string)
			about = strings.TrimSpace(about)
			note, _ := args["note"].(string)
			note = strings.TrimSpace(note)
			source, _ := args["source"].(string)
			if strings.TrimSpace(source) == "" {
				source = "seen it"
			}
			certainty, _ := args["certainty"].(string)
			if strings.TrimSpace(certainty) == "" {
				certainty = "sure"
			}
			if about == "" || note == "" {
				toolErr = fmt.Errorf("about and note are required")
			} else {
				_ = s.store.AppendMemory(charID, about, note, tsMS)
				sleepSvc := s.ensureSleepService()
				dayStr := time.UnixMilli(tsMS).UTC().Format("2006-01-02")
				if nd, ok := sleepSvc.Day(charID); ok && nd != "" {
					dayStr = nd
				}
				if ws := s.safeWorkspaceDir(charID); ws != "" {
					if strings.EqualFold(about, "me") || strings.EqualFold(about, "myself") {
						onDate, _ := args["on"].(string)
						if strings.TrimSpace(onDate) == "" {
							onDate = dayStr
						}
						_ = sleepSvc.Write(charID, filepath.Join(ws, "MEMORY.md"), func(cur string, _ bool) string {
							return memory.WithPlan(cur, onDate, note)
						}, "", false)
						outStr = "Noted in your plans."
					} else {
						wm := s.buildWorldModelFromWiki()
						slug, _ := wm.Resolve(about)
						subDir := "concepts"
						displayName := about
						if slug != "" {
							if pg, ok := wm.Pages[slug]; ok {
								if pg.Kind == "person" {
									subDir = "people"
								}
								if pg.Name != "" {
									displayName = pg.Name
								}
							}
						} else {
							slug = sanitizeNoteSlug(about)
						}
						p := filepath.Join(ws, "wiki", subDir, slug+".md")
						var finalRaw string
						if err := sleepSvc.Write(charID, p, func(cur string, exists bool) string {
							base := cur
							if !exists || strings.TrimSpace(base) == "" {
								base = memory.NewPage(displayName, source)
							}
							finalRaw = memory.WithNote(base, memory.NewNote{
								Date: dayStr, Source: source, Certainty: certainty, Text: note,
							})
							return finalRaw
						}, slug, true); err == nil && s.memIndex != nil && finalRaw != "" {
							pg := markdown.ParsePage(finalRaw, slug+".md")
							if pg.ID == "" {
								pg.ID = slug
							}
							_ = s.memIndex.UpsertPage("agent:"+charID, pg)
						}
						s.recordFamiliarityUse(charID, []string{slug}, tsMS)
						outStr = "Noted, about " + displayName + "."
					}
				} else {
					outStr = "Noted, about " + about + "."
				}
			}
		case "reflect":
			var ref memory.SleepReflection
			if b, err := json.Marshal(args); err == nil {
				_ = json.Unmarshal(b, &ref)
			}
			if _, hasWith := args["with"]; hasWith {
				ref.HasWith = true
			}
			sleepSvc := s.ensureSleepService()
			resText, rerr := sleepSvc.Reflect(charID, ref)
			if rerr != nil {
				toolErr = rerr
			} else {
				outStr = resText
			}
		case "skills_read":
			skName, _ := args["name"].(string)
			skName = strings.TrimSpace(skName)
			if skName == "" {
				toolErr = fmt.Errorf("skill name is required")
			} else if body, ok := s.skillTextLoader(charID).LoadBody(skName); ok && body != "" {
				outStr = body
			} else {
				toolErr = fmt.Errorf("skill not found: %s", skName)
			}
		case "ls":
			if !isOp {
				toolErr = fmt.Errorf("tool not allowed")
			} else {
				wr := s.worldRootDir()
				rel, _ := args["path"].(string)
				rel = strings.TrimSpace(rel)
				if strings.Contains(rel, "..") {
					toolErr = fmt.Errorf("path outside world folder is not allowed")
				} else if wr == "" {
					toolErr = fmt.Errorf("world directory not configured")
				} else {
					entries, err := os.ReadDir(filepath.Join(wr, filepath.FromSlash(rel)))
					if err != nil {
						toolErr = err
					} else {
						names := make([]string, 0, len(entries))
						for _, e := range entries {
							n := e.Name()
							if e.IsDir() {
								n += "/"
							}
							names = append(names, n)
						}
						outStr = strings.Join(names, "\n")
					}
				}
			}
		case "read":
			if !isOp {
				toolErr = fmt.Errorf("tool not allowed")
			} else {
				wr := s.worldRootDir()
				rel, _ := args["path"].(string)
				rel = strings.TrimSpace(rel)
				if rel == "" || strings.Contains(rel, "..") || strings.HasSuffix(rel, ".sqlite") {
					toolErr = fmt.Errorf("invalid or disallowed path")
				} else if wr == "" {
					toolErr = fmt.Errorf("world directory not configured")
				} else if raw, err := os.ReadFile(filepath.Join(wr, filepath.FromSlash(rel))); err != nil {
					toolErr = err
				} else {
					if len(raw) > 32_000 {
						raw = raw[:32_000]
					}
					outStr = string(raw)
				}
			}
		case "write":
			if !isOp {
				toolErr = fmt.Errorf("tool not allowed")
			} else {
				wr := s.worldRootDir()
				rel, _ := args["path"].(string)
				content, _ := args["content"].(string)
				rel = strings.TrimSpace(rel)
				clean := filepath.Clean(filepath.FromSlash(rel))
				if rel == "" || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(rel, "..") || strings.HasSuffix(strings.ToLower(rel), ".sqlite") || strings.HasSuffix(strings.ToLower(rel), ".db") {
					toolErr = fmt.Errorf("invalid or disallowed path")
				} else if wr == "" {
					toolErr = fmt.Errorf("world directory not configured")
				} else {
					dst := filepath.Join(wr, clean)
					if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
						toolErr = err
					} else if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
						toolErr = err
					} else {
						s.invalidateFullMap()
						invalidatePlacesCache()
						s.invalidateFullMemoryIndex()
						outStr = fmt.Sprintf("wrote %d bytes to %s", len(content), filepath.ToSlash(clean))
					}
				}
			}
		case "edit":
			if !isOp {
				toolErr = fmt.Errorf("tool not allowed")
			} else {
				wr := s.worldRootDir()
				rel, _ := args["path"].(string)
				oldText, _ := args["oldText"].(string)
				newText, _ := args["newText"].(string)
				rel = strings.TrimSpace(rel)
				clean := filepath.Clean(filepath.FromSlash(rel))
				if rel == "" || oldText == "" || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(rel, "..") || strings.HasSuffix(strings.ToLower(rel), ".sqlite") || strings.HasSuffix(strings.ToLower(rel), ".db") {
					toolErr = fmt.Errorf("invalid path or empty oldText")
				} else if wr == "" {
					toolErr = fmt.Errorf("world directory not configured")
				} else {
					dst := filepath.Join(wr, clean)
					raw, err := os.ReadFile(dst)
					if err != nil {
						toolErr = err
					} else if !strings.Contains(string(raw), oldText) {
						toolErr = fmt.Errorf("oldText not found in %s", filepath.ToSlash(clean))
					} else {
						updated := strings.Replace(string(raw), oldText, newText, 1)
						if err := os.WriteFile(dst, []byte(updated), 0o644); err != nil {
							toolErr = err
						} else {
							s.invalidateFullMap()
							invalidatePlacesCache()
							s.invalidateFullMemoryIndex()
							outStr = fmt.Sprintf("edited %s (%d bytes)", filepath.ToSlash(clean), len(updated))
						}
					}
				}
			}
		default:
			toolErr = fmt.Errorf("unknown tool: %s", name)
		}

		if s.rt != nil {
			ev.ToolOut = outStr
			ev.Err = toolErr
			s.rt.Bus.Emit(tctx, runtime.HookAfterToolCall, ev)
		} else if s.rec != nil {
			s.rec.RecordCall(map[string]any{
				"simTime": tsMS, "agentId": charID, "runId": reqID,
				"tool": name, "args": argsJSON, "result": outStr, "error": fmt.Sprint(toolErr),
			})
		}
		return outStr, toolErr
	}

	if s.perception != nil {
		s.perception.Thinking(charID)
	}
	// Resolve per-character / world model + thinking overrides (`models/selection.ts`).
	thinkingLevel := ""
	if s.store != nil {
		eff := models.NewSelectionStore(s.store).Read(charID)
		thinkingLevel = strings.TrimSpace(eff.Thinking)
		if m := strings.TrimSpace(eff.Model); m != "" {
			if prov, after, ok := strings.Cut(m, "/"); ok && prov != "" && after != "" {
				if pbURL, pKey, _ := s.loadLLMConfig(prov); pbURL != "" {
					bURL, key, mdl = pbURL, pKey, after
				} else {
					mdl = after
				}
			} else {
				mdl = m
			}
		}
	}
	llmStart := time.Now()
	compactCfg := providers.CompactionConfig{
		ContextWindowTokens: maxContextToks,
		ReserveTokens:       2048,
		OnBeforeCompact: func(tokensBefore int) {
			if s.rt != nil {
				s.rt.Bus.Emit(ctx, runtime.HookBeforeCompaction, &runtime.HookEvent{
					AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS, Model: mdl, Provider: s.cfg.DefaultProv,
					Meta: map[string]any{"tokensBefore": tokensBefore},
				})
			}
		},
		OnAfterCompact: func(tokensBefore, tokensAfter int, summary string) {
			if s.rt != nil {
				s.rt.Bus.Emit(ctx, runtime.HookAfterCompaction, &runtime.HookEvent{
					AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS, Model: mdl, Provider: s.cfg.DefaultProv, Reply: summary,
					Meta: map[string]any{"tokensBefore": tokensBefore, "tokensAfter": tokensAfter},
				})
			}
		},
		OnModelCallStart: func(turn int) {
			if s.rt != nil {
				s.rt.Bus.Emit(ctx, runtime.HookModelCallStarted, &runtime.HookEvent{
					AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS, Model: mdl, Provider: s.cfg.DefaultProv,
					Meta: map[string]any{"callId": fmt.Sprintf("%s:%d", reqID, turn)},
				})
			}
		},
		OnModelCallEnd: func(turn int, promptToks, compToks int, durMS int64, callErr error) {
			if s.limiter != nil && promptToks > 0 && maxContextToks > 0 {
				s.limiter.NoteContextUse(reqID, promptToks, maxContextToks)
			}
			if s.rt != nil {
				s.rt.Bus.Emit(ctx, runtime.HookModelCallEnded, &runtime.HookEvent{
					AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS, Model: mdl, Provider: s.cfg.DefaultProv,
					PromptTok: promptToks, CompTok: compToks, Err: callErr,
					Meta: map[string]any{"callId": fmt.Sprintf("%s:%d", reqID, turn), "durationMs": durMS},
				})
			}
		},
	}
	tres, err := s.llm.ChatWithToolsCompacting(ctx, bURL, key, mdl, msgs, tools, execTool, 512, maxModelCalls, thinkingLevel, compactCfg)
	llmDurMS := time.Since(llmStart).Milliseconds()
	if s.perception != nil {
		s.perception.Thought(charID)
	}
	if err != nil {
		if s.store != nil {
			_ = s.store.RecordUsageBucket(store.UsageBucket{
				Date:     time.Now().UTC().Format("2006-01-02"),
				AgentID:  charID,
				Provider: s.cfg.DefaultProv,
				Model:    mdl,
				Kind:     "chat",
				Calls:    1,
				Unpriced: 1,
				Errors:   1,
			})
		}
		if s.rt != nil {
			ev := &runtime.HookEvent{
				AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS, Model: mdl, Provider: s.cfg.DefaultProv, Prompt: userText, Err: err,
				Meta: map[string]any{"durationMs": llmDurMS},
			}
			s.rt.Bus.Emit(ctx, runtime.HookAgentEnd, ev)
		}
		s.scheduleHandoffSettle(perception.Delivery{
			ID:      reqID,
			AgentID: charID,
			Mode:    "prompt",
			Message: userText,
		})
		return
	}
	reply := strings.TrimSpace(tres.Reply)
	pt, ct := tres.PromptToks, tres.CompToks
	if pt == 0 {
		for _, m := range msgs {
			pt += (len(m.Content) + 3) / 4
		}
	}
	if ct == 0 {
		ct = (len(reply) + 3) / 4
		for _, tc := range tres.ToolCalls {
			ct += (len(tc.Name) + len(tc.Args) + 3) / 4
		}
	}
	if s.rt != nil {
		ev := &runtime.HookEvent{
			AgentID: charID, ChatID: cid, RunID: reqID, SimTimeMS: curSimMS,
			Model: mdl, Provider: s.cfg.DefaultProv, Prompt: userText, Reply: reply, PromptTok: pt, CompTok: ct,
			Meta: map[string]any{
				"callId":     reqID + ":0",
				"durationMs": llmDurMS,
				"cacheRead":  tres.CacheRead,
				"cacheWrite": tres.CacheWrite,
				"cost":       tres.Cost,
				"hasCost":    tres.HasCost,
				"toolCalls":  len(tres.ToolCalls),
			},
		}
		s.rt.Bus.Emit(ctx, runtime.HookLLMOutput, ev)
		reply = ev.Reply
		s.rt.Bus.Emit(ctx, runtime.HookAgentEnd, ev)
	}
	// Match kazusa-ref `roleplay-conventions/SKILL.md:81-83` & `kazusa-deliveries/SKILL.md:211-213`:
	// "Others only hear or read what you send with `speak` or `send_message`; text outside a tool
	// call is private and reaches nobody." Never auto-deliver plain assistant text into DM/huddle chats
	// (prevents private thoughts & roleplay `*actions*` from leaking into phone DMs).
	_ = spokeOrMessaged
	_ = reply
}

var (
	reInlineFaceTag    = regexp.MustCompile(`\[face=[^\]]+\]\s*`)
	reInlineStickerTag = regexp.MustCompile(`\[sticker=[^\]]+\]\s*`)
	reTrailingNoReply  = regexp.MustCompile(`(?i)\s*\bNO_REPLY\b[.!?\s]*$`)
	rePseudoToolLine   = regexp.MustCompile(`(?i)^[\*` + "`" + `\s]*(?:speak|send_message|send_dm|create_group|manage_chat)[\*` + "`" + `\s:]*$`)
)

func isNoReplyText(s string) bool {
	cleaned := strings.TrimSpace(s)
	cleaned = strings.Trim(cleaned, "`\"'*. ")
	return strings.EqualFold(cleaned, "NO_REPLY")
}

func (s *Server) characterExpressionLists(charID string) (moods []string, stickerNames []string) {
	ws := s.safeWorkspaceDir(charID)
	if ws == "" {
		return nil, nil
	}
	pset := scene.ReadPortraits(ws)
	seen := make(map[string]bool)
	for _, p := range pset.Portraits {
		if p.Mood != "" && !seen[p.Mood] {
			seen[p.Mood] = true
			moods = append(moods, p.Mood)
		}
	}
	sset := stickers.ReadStickers(ws)
	stickerNames = append(stickerNames, sset.Order...)
	return moods, stickerNames
}

// parseCharacterBubbles cleans leaked tool headers/NO_REPLY lines and parses
// `[face=...]`, `[sticker=...]`, and `*action*` lines into structured SpeechBubbles
// matching kazusa-ref `messaging/conversations.ts`.
func (s *Server) parseCharacterBubbles(charID, rawText string, aloud bool) []messaging.SpeechBubble {
	rawLines := messaging.Lines(rawText)
	cleaned := make([]string, 0, len(rawLines))
	for _, line := range rawLines {
		t := strings.TrimSpace(line)
		if t == "" || isNoReplyText(t) || rePseudoToolLine.MatchString(t) {
			continue
		}
		t = strings.TrimSpace(reTrailingNoReply.ReplaceAllString(t, ""))
		if t == "" || isNoReplyText(t) || rePseudoToolLine.MatchString(t) {
			continue
		}
		cleaned = append(cleaned, t)
	}
	if len(cleaned) == 0 {
		return nil
	}
	tidied := messaging.TidyBubbles(cleaned, aloud)
	moods, _ := s.characterExpressionLists(charID)
	var sset stickers.StickerSet
	if ws := s.safeWorkspaceDir(charID); ws != "" {
		sset = stickers.ReadStickers(ws)
	}
	out := make([]messaging.SpeechBubble, 0, len(tidied))
	for _, line := range tidied {
		wb := messaging.Written(line, moods, aloud)
		txt := strings.TrimSpace(reInlineFaceTag.ReplaceAllString(wb.Text, ""))
		if wb.Type == "sticker" {
			if st, ok := sset.Stickers[wb.Sticker]; ok {
				out = append(out, messaging.SpeechBubble{
					Type:    "sticker",
					Text:    stickers.StickerText(s.actorName(charID), st),
					Sticker: &messaging.MessageSticker{Name: st.Name},
				})
			}
			continue
		}
		txt = strings.TrimSpace(reInlineStickerTag.ReplaceAllString(txt, ""))
		if txt == "" || isNoReplyText(txt) {
			continue
		}
		if wb.Type == "voice" {
			spoken := messaging.SpokenWords(txt)
			if spoken == "" {
				continue
			}
			out = append(out, messaging.SpeechBubble{
				Type:  "voice",
				Text:  spoken,
				Voice: &messaging.MessageVoice{Sound: wb.Sound},
			})
			if len(out) >= messaging.MaxBubbles {
				break
			}
			continue
		}
		bub := messaging.SpeechBubble{
			Type: wb.Type,
			Text: txt,
		}
		if bub.Type == "" {
			bub.Type = "speech"
		}
		if aloud && wb.Face != "" {
			bub.Face = &messaging.MessageFace{Name: wb.Face}
		}
		out = append(out, bub)
		if len(out) >= messaging.MaxBubbles {
			break
		}
	}
	return out
}

func clientMessageMap(lm messaging.ClientMessageView) map[string]any {
	m := map[string]any{
		"id":         lm.ID,
		"requestId":  lm.RequestID,
		"sequence":   lm.Sequence,
		"senderId":   lm.SenderID,
		"senderName": lm.SenderName,
		"text":       lm.Text,
		"timestamp":  lm.Timestamp,
	}
	if lm.Type != "" && lm.Type != "speech" {
		m["type"] = lm.Type
	}
	if lm.Face != nil && lm.Face.Name != "" {
		m["face"] = map[string]string{"name": lm.Face.Name}
	}
	if lm.Sticker != nil {
		m["sticker"] = map[string]string{"name": lm.Sticker.Name, "url": lm.Sticker.URL}
	}
	if lm.Picture != nil {
		m["picture"] = map[string]string{"url": lm.Picture.URL}
	}
	if lm.Voice != nil {
		m["voice"] = map[string]string{"sound": lm.Voice.Sound}
	}
	return m
}
