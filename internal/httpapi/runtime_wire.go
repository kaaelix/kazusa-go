package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/f1yingbanana/kazusa-go/internal/reposearch"
	"github.com/f1yingbanana/kazusa-go/internal/runtime"
	"github.com/f1yingbanana/kazusa-go/internal/schale"
	"github.com/f1yingbanana/kazusa-go/internal/skills"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

func (s *Server) AttachDecisionDB(db *perception.DecisionDatabase) {
	s.decDB = db
}

func (s *Server) AttachRuntime(rt *runtime.Runtime) {
	s.rt = rt
}

// initRuntime wires all 15 lifecycle hooks, 4 services, 7 RPC methods, and 21 Kazusa plugin tools.
func (s *Server) initRuntime(mux *http.ServeMux) {
	if s.rt == nil {
		s.rt = runtime.New()
	}
	rt := s.rt

	// --- Wire all 15 OpenClaw lifecycle hook subscribers (zero NO-OP hooks) ---
	ms := s.milestonesMgr()
	var recPurposeMu sync.Mutex
	recPurposes := make(map[string]string)
	purposeForRun := func(agentID, runID string) string {
		if runID != "" {
			recPurposeMu.Lock()
			p, ok := recPurposes[runID]
			recPurposeMu.Unlock()
			if ok {
				return p
			}
		}
		isNight := false
		if agentID != "" {
			if _, ok := s.ensureSleepService().Day(agentID); ok {
				isNight = true
			}
		}
		var sks []string
		if s.perception != nil && agentID != "" {
			_, sks = s.perception.RunInput(agentID)
		}
		p := recorder.PurposeOf(sks, isNight)
		if runID != "" {
			recPurposeMu.Lock()
			recPurposes[runID] = p
			recPurposeMu.Unlock()
		}
		return p
	}
	rt.Bus.On(runtime.HookBeforeAgentRun, func(_ context.Context, ev *runtime.HookEvent) error {
		if sk, ok := ev.Meta["sessionKey"].(string); ok && sk != "" && !strings.HasSuffix(sk, ":brain") {
			ev.Cancel = true
			ev.Reason = "Kazusa character turns require agent:<id>:brain"
			return nil
		}
		if s.perception != nil {
			s.perception.Started(ev.AgentID, ev.RunID)
		}
		if ev.AgentID != "" {
			s.ensureSleepService().RunStarted(ev.AgentID)
			s.world.Broadcast("status", []string{ev.AgentID}, map[string]any{"id": ev.AgentID})
		}
		return nil
	})
	rt.Bus.On(runtime.HookBeforePromptBuild, func(_ context.Context, _ *runtime.HookEvent) error {
		// Matches clock/register.ts: capture elapsed sim time before prompt build.
		if s.clk != nil {
			_ = s.clk.Persist()
		}
		return nil
	})
	rt.Bus.On(runtime.HookBeforeModelResolve, func(ctx context.Context, ev *runtime.HookEvent) error {
		// Matches models/register.ts:79-130 + own-catalog.ts + starting.ts:
		// resolve override -> fallback world/console/starting model + ensure in own catalog.
		if prov, mdl := s.resolveCharacterModel(ctx, ev.AgentID); prov != "" || mdl != "" {
			if prov != "" {
				ev.Provider = prov
			}
			if mdl != "" {
				ev.Model = mdl
			}
		}
		return nil
	})
	rt.Bus.On(runtime.HookModelCallStarted, func(_ context.Context, ev *runtime.HookEvent) error {
		if s.perception != nil && ev.AgentID != "" {
			s.perception.Thinking(ev.AgentID)
			s.world.Broadcast("status", []string{ev.AgentID}, map[string]any{"id": ev.AgentID})
		}
		if s.limiter != nil && ev.RunID != "" {
			callID := ev.RunID
			if v, ok := ev.Meta["callId"].(string); ok && v != "" {
				callID = v
			}
			s.limiter.BrainRunBegan(ev.RunID)
			s.limiter.OnModelStartWithModel(ev.RunID, callID, ev.Model)
		}
		return nil
	})
	rt.Bus.On(runtime.HookLLMInput, func(_ context.Context, ev *runtime.HookEvent) error {
		if s.rec != nil && s.rec.Enabled() {
			sessionKey := ""
			if sk, ok := ev.Meta["sessionKey"].(string); ok && sk != "" {
				sessionKey = sk
			} else if ev.AgentID != "" {
				sessionKey = "agent:" + ev.AgentID + ":brain"
			}
			var toolNames []string
			if tn, ok := ev.Meta["tools"].([]string); ok {
				toolNames = tn
			}
			s.rec.RecordPromptFull(recorder.PromptRecord{
				SimTime:      ev.SimTimeMS,
				AgentID:      ev.AgentID,
				RunID:        ev.RunID,
				SessionKey:   sessionKey,
				Purpose:      purposeForRun(ev.AgentID, ev.RunID),
				Provider:     ev.Provider,
				Model:        ev.Model,
				SystemPrompt: ev.System,
				Prompt:       ev.Prompt,
				Tools:        toolNames,
			})
		}
		return nil
	})
	rt.Bus.On(runtime.HookBeforeToolCall, func(_ context.Context, ev *runtime.HookEvent) error {
		// Matches repo-search/register.ts: enforce reposearch.Refusal across all 6 FILE_TOOLS plus wiki search tools.
		fileTools := map[string]bool{
			"read": true, "write": true, "edit": true, "ls": true, "view_image": true, "apply_patch": true,
			"grep": true, "grep_wiki": true, "read_wiki": true,
		}
		if fileTools[ev.ToolName] {
			var parsedArgs map[string]any
			_ = json.Unmarshal([]byte(ev.ToolArgs), &parsedArgs)
			root := s.worldRootDir()
			if root == "" {
				root = s.wikiDir
			}
			cwd := s.safeWorkspaceDir(ev.AgentID)
			if cwd == "" {
				cwd = root
			}
			if root != "" && len(parsedArgs) > 0 {
				if ref := reposearch.Refusal(ev.ToolName, parsedArgs, cwd, root); ref != nil {
					reason := ref.Result
					if txt, ok, err := s.skillTextLoader(ev.AgentID).Maybe("kazusa-results#"+ref.Result, nil); err == nil && ok && strings.TrimSpace(txt) != "" {
						reason = strings.TrimSpace(txt)
					}
					ev.Cancel = true
					ev.Reason = reason
					return nil
				}
			}
			if strings.Contains(ev.ToolArgs, "..") {
				ev.Cancel = true
				ev.Reason = "path outside wiki sandbox is not allowed"
				return nil
			}
		}
		callID := ""
		if v, ok := ev.Meta["toolCallId"].(string); ok {
			callID = v
		}
		// Matches perception/run-limits.ts + core/turn.ts: lookup-limit (MaxLookups=2) & one activity choice per turn,
		// resolving prose from `kazusa-results#<key>` instead of emitting raw keys.
		resolveResultProse := func(key string) string {
			if txt, ok, err := s.skillTextLoader(ev.AgentID).Maybe("kazusa-results#"+key, nil); err == nil && ok && strings.TrimSpace(txt) != "" {
				return strings.TrimSpace(txt)
			}
			return key
		}
		if s.turns != nil && ev.AgentID != "" {
			if core.LookupNames[ev.ToolName] {
				turn := s.turns.TurnOf(ev.AgentID)
				if turn.Lookups[ev.ToolName] >= core.MaxLookups {
					ev.Cancel = true
					ev.Reason = resolveResultProse("lookup-limit")
					return nil
				}
				turn.Lookups[ev.ToolName]++
			}
			if activityToolNames[ev.ToolName] && !s.turns.ChooseActivity(ev.AgentID, callID) {
				ev.Cancel = true
				ev.Reason = resolveResultProse("second-activity")
				return nil
			}
		}
		if s.limiter != nil && ev.RunID != "" {
			isLeave := ev.ToolName == "manage_chat" && strings.Contains(ev.ToolArgs, `"leave"`)
			if ok, why := s.limiter.CheckToolCall(ev.RunID, ev.ToolName, callID, isLeave); !ok {
				ev.Cancel = true
				ev.Reason = resolveResultProse(why)
			}
		}
		return nil
	})
	rt.Bus.On(runtime.HookAfterToolCall, func(_ context.Context, ev *runtime.HookEvent) error {
		// Matches perception/run-limits.ts:408: release activity slot if activity tool failed.
		if ev.Err != nil && s.turns != nil && activityToolNames[ev.ToolName] {
			callID := ""
			if v, ok := ev.Meta["toolCallId"].(string); ok {
				callID = v
			}
			s.turns.RejectActivityChoice(ev.AgentID, callID)
		}
		// Matches recorder/register.ts:248-284: only speech deliveries (`speak`/`send_message`) go to replies.jsonl.
		if s.rec != nil && s.rec.Enabled() && ev.Err == nil && (ev.ToolName == "speak" || ev.ToolName == "send_message") {
			replyEntry := map[string]any{
				"simTime":    ev.SimTimeMS,
				"agentId":    ev.AgentID,
				"runId":      ev.RunID,
				"sessionKey": ev.ChatID,
				"tool":       ev.ToolName,
			}
			if s.perception != nil && ev.AgentID != "" {
				keys, _ := s.perception.RunInput(ev.AgentID)
				replyEntry["replyTo"] = keys
			}
			s.rec.RecordReply(replyEntry)
		}
		if s.traces != nil {
			s.traces.Add(perception.BrainTrace{
				AgentID: ev.AgentID, SimTimeMS: ev.SimTimeMS, Choice: "TOOL:" + ev.ToolName,
				Reason: ev.ToolArgs + " -> " + ev.ToolOut,
			})
		}
		return nil
	})
	rt.Bus.On(runtime.HookLLMOutput, func(_ context.Context, ev *runtime.HookEvent) error {
		// Matches recorder/register.ts:220-245: llm_output records `kind: "run"` into calls.jsonl.
		if s.rec != nil && s.rec.Enabled() {
			purpose := purposeForRun(ev.AgentID, ev.RunID)
			if ev.RunID != "" {
				recPurposeMu.Lock()
				delete(recPurposes, ev.RunID)
				recPurposeMu.Unlock()
			}
			sessionKey := ""
			if sk, ok := ev.Meta["sessionKey"].(string); ok && sk != "" {
				sessionKey = sk
			} else if ev.AgentID != "" {
				sessionKey = "agent:" + ev.AgentID + ":brain"
			}
			s.rec.RecordCall(map[string]any{
				"kind":       "run",
				"simTime":    ev.SimTimeMS,
				"purpose":    purpose,
				"agentId":    ev.AgentID,
				"runId":      ev.RunID,
				"sessionKey": sessionKey,
				"provider":   ev.Provider,
				"model":      ev.Model,
				"usage": map[string]any{
					"input":  ev.PromptTok,
					"output": ev.CompTok,
				},
			})
		}
		if ev.PromptTok > 0 || ev.CompTok > 0 {
			_ = s.store.RecordUsage(ev.Provider, ev.Model, ev.PromptTok, ev.CompTok)
			cacheRead, _ := ev.Meta["cacheRead"].(int)
			cacheWrite, _ := ev.Meta["cacheWrite"].(int)
			costVal, _ := ev.Meta["cost"].(float64)
			hasCost, _ := ev.Meta["hasCost"].(bool)
			toolCalls, _ := ev.Meta["toolCalls"].(int)
			unpriced := 1
			if hasCost {
				unpriced = 0
			}
			_ = s.store.RecordUsageBucket(store.UsageBucket{
				Date:         time.Now().UTC().Format("2006-01-02"),
				AgentID:      ev.AgentID,
				Provider:     ev.Provider,
				Model:        ev.Model,
				Kind:         "chat",
				Calls:        1,
				InputTokens:  ev.PromptTok,
				OutputTokens: ev.CompTok,
				CacheRead:    cacheRead,
				CacheWrite:   cacheWrite,
				Cost:         costVal,
				Unpriced:     unpriced,
				ToolCalls:    toolCalls,
			})
		}
		return nil
	})
	rt.Bus.On(runtime.HookModelCallEnded, func(_ context.Context, ev *runtime.HookEvent) error {
		callID := ev.RunID
		if v, ok := ev.Meta["callId"].(string); ok && v != "" {
			callID = v
		}
		var durMS int64
		if v, ok := ev.Meta["durationMs"].(int64); ok {
			durMS = v
		}
		if s.rec != nil && s.rec.Enabled() {
			outcome := "ok"
			if ev.Err != nil {
				outcome = "error"
			}
			sessionKey := ""
			if sk, ok := ev.Meta["sessionKey"].(string); ok && sk != "" {
				sessionKey = sk
			} else if ev.AgentID != "" {
				sessionKey = "agent:" + ev.AgentID + ":brain"
			}
			s.rec.RecordCall(map[string]any{
				"kind":       "call",
				"simTime":    ev.SimTimeMS,
				"purpose":    purposeForRun(ev.AgentID, ev.RunID),
				"agentId":    ev.AgentID,
				"runId":      ev.RunID,
				"callId":     callID,
				"sessionKey": sessionKey,
				"provider":   ev.Provider,
				"model":      ev.Model,
				"outcome":    outcome,
				"durationMs": durMS,
			})
		}
		if s.limiter != nil && ev.RunID != "" {
			s.limiter.OnModelEnd(ev.RunID, callID, durMS)
		}
		if s.perception != nil {
			if ev.Err == nil && ev.AgentID != "" {
				s.perception.Thought(ev.AgentID)
			}
			errMsg := ""
			if ev.Err != nil {
				errMsg = ev.Err.Error()
			}
			s.perception.NoteRunOutcomeWithProfiles(ev.AgentID, ev.RunID, ev.Err == nil, errMsg, ev.Provider, s.providerPause().Snapshot(), time.Now().UnixMilli())
		}
		// Match providers/pause.ts + ClockHoldSchema (`packages/client/src/index.ts:534-540`):
		// auto-pause the world when credit is exhausted or key is rejected, respecting `provider_pause_on_problem`.
		if ev.Err != nil && s.clk != nil {
			pauseEnabled := true
			_ = s.store.GetWorldJSON("provider_pause_on_problem", &pauseEnabled)
			if pauseEnabled {
				if reason, msg, shouldPause := classifyProviderFailure(ev.Err.Error()); shouldPause {
					prov := ev.Provider
					if prov == "" {
						prov = s.cfg.DefaultProv
					}
					if prov == "" {
						prov = "custom"
					}
					nowWall := time.Now().UnixMilli()
					if prob := s.providerPause().RecordFailure(prov, reason, nowWall); prob != "" {
						if snap, err := s.clk.SetHold(clock.Hold{Provider: prov, Problem: prob, At: nowWall}); err == nil && snap != nil {
							s.world.SyncFromClock(false, 0, float64(snap.SimTime)/1000.0)
							s.world.Broadcast("clock.hold", nil, map[string]any{"provider": prov, "problem": prob, "at": nowWall, "message": msg})
						}
					}
				}
			}
		}
		return nil
	})
	rt.Bus.On(runtime.HookBeforeAgentReply, func(_ context.Context, ev *runtime.HookEvent) error {
		// Matches perception/register.ts:562: reset turn tracker & record attended thought.
		if s.turns != nil && ev.AgentID != "" {
			s.turns.BeginTurn(ev.AgentID)
		}
		if s.perception != nil && ev.AgentID != "" {
			s.perception.Attending(ev.AgentID, ev.Prompt)
		}
		return nil
	})
	rt.Bus.On(runtime.HookBeforeDispatch, func(_ context.Context, ev *runtime.HookEvent) error {
		// Matches perception/register.ts:271: reject empty self-loops on dispatch.
		if strings.TrimSpace(ev.Prompt) == "" {
			ev.Cancel = true
			ev.Reason = "empty dispatch input"
		}
		return nil
	})
	rt.Bus.On(runtime.HookAgentEnd, func(_ context.Context, ev *runtime.HookEvent) error {
		if s.perception != nil {
			// Match perception/register.ts: failed/errored turns must NOT mark stimuli as read.
			s.perception.Ended(ev.AgentID, ev.RunID, ev.Cancel || ev.Err != nil)
		}
		steps, _ := ev.Meta["brainSteps"].([]perception.BrainStep)
		thinking, _ := ev.Meta["thinking"].(string)
		if ev.AgentID != "" {
			s.ensureSleepService().RunEnded(ev.AgentID)
			// Persist or clear closing call with real toolResult rows so `acted` matches (`perception/closings.ts`).
			if ev.RunID != "" {
				if ev.Err == nil && (strings.TrimSpace(ev.Reply) != "" || len(steps) > 0) {
					nowWall := time.Now().UnixMilli()
					rows := make([]perception.TranscriptRow, 0, 2+len(steps)*2)
					rows = append(rows, perception.TranscriptRow{
						EntryID: ev.RunID + ":u", Role: "user", Content: ev.Prompt, TS: ev.SimTimeMS, RunID: ev.RunID,
					})
					if len(steps) > 0 {
						blocks := make([]map[string]any, 0, len(steps))
						for _, stp := range steps {
							blocks = append(blocks, map[string]any{"type": "toolCall", "id": stp.ID, "name": stp.Name, "arguments": stp.Input})
						}
						rows = append(rows, perception.TranscriptRow{
							EntryID: ev.RunID + ":a0", Role: "assistant", Content: blocks, TS: nowWall, RunID: ev.RunID, Prov: ev.Provider, Model: ev.Model,
						})
						for _, stp := range steps {
							rows = append(rows, perception.TranscriptRow{
								EntryID: ev.RunID + ":tr:" + stp.ID, Role: "toolResult", Content: stp.Result, IsError: stp.IsError, TS: nowWall, RunID: ev.RunID,
							})
						}
					}
					if strings.TrimSpace(ev.Reply) != "" {
						rows = append(rows, perception.TranscriptRow{
							EntryID: ev.RunID + ":a", Role: "assistant", Content: ev.Reply, TS: nowWall, RunID: ev.RunID, Prov: ev.Provider, Model: ev.Model,
						})
					}
					s.closingsStore().Record(ev.AgentID, ev.RunID, perception.ClosingCall(ev.RunID, rows))
				} else if ev.Err != nil {
					s.closingsStore().Record(ev.AgentID, ev.RunID, nil)
				}
			}
			s.world.Broadcast("status", []string{ev.AgentID}, map[string]any{"id": ev.AgentID})
		}
		if ev.Err == nil && strings.TrimSpace(ev.Reply) != "" {
			ms.Reach("firstTurn")
		}
		if s.traces != nil {
			choice := "RESPOND"
			reason := ev.Reply
			errMsg := ""
			if ev.Err != nil {
				choice = "ERROR"
				reason = ev.Err.Error()
				errMsg = ev.Err.Error()
			}
			if reason != "" || len(steps) > 0 || ev.PromptTok > 0 || ev.CompTok > 0 {
				s.traces.Add(perception.BrainTrace{
					AgentID:   ev.AgentID,
					RunID:     ev.RunID,
					SimTimeMS: ev.SimTimeMS,
					Choice:    choice,
					Reason:    reason,
					Prompt:    ev.Prompt,
					Thinking:  thinking,
					ToolCalls: steps,
					Provider:  ev.Provider,
					Model:     ev.Model,
					InputTok:  ev.PromptTok,
					OutputTok: ev.CompTok,
					ErrMsg:    errMsg,
				})
			}
		}
		// Match taskman/register.ts agent_end: persist closing line via taskman.KeepNote/DropNote.
		if ev.Err == nil && ev.AgentID != "" {
			if noteText, ok := taskman.NoteFromClosingText(ev.Reply); ok && !taskman.EndedOnUnsaidSpeech(ev.Reply) {
				var curTask taskman.ActiveTask
				if s.store.GetAgentJSON(ev.AgentID, "task", &curTask) && curTask.ID != "" && !curTask.IsFinished(ev.SimTimeMS) {
					_ = taskman.KeepNote(s.store, ev.AgentID, curTask.ID, taskman.TurnNote{
						RunID: ev.RunID,
						AtMS:  ev.SimTimeMS,
						Text:  noteText,
					})
				}
			} else if ev.RunID != "" {
				_ = taskman.DropNote(s.store, ev.AgentID, ev.RunID)
			}
		}
		// Match perception/register.ts continue_work execution after a clean agent_end.
		if s.cont != nil && ev.Err == nil {
			if note, ok := s.cont.Take(ev.AgentID); ok && strings.TrimSpace(note) != "" {
				bURL, key, mdl := s.loadLLMConfig("")
				if bURL != "" && mdl != "" {
					agentID := ev.AgentID
					chatID := ev.ChatID
					simMS := ev.SimTimeMS
					go func() {
						prompt := "Carry on with your work: " + note
						if s.perception != nil {
							s.perception.Receive(agentID, perception.PendingItem{
								ID:         fmt.Sprintf("continue:%s:%d", agentID, time.Now().UnixNano()),
								SessionKey: "agent:" + agentID + ":tasks",
								Sender:     "kazusa:taskman",
								Text:       prompt,
								Timestamp:  simMS,
								Idle:       true,
							})
						}
						s.runCharacterTurn(chatID, agentID, fmt.Sprintf("cont-%d", time.Now().UnixNano()), prompt, bURL, key, mdl, simMS, false, false)
					}()
				}
			}
		}
		return nil
	})
	rt.Bus.On(runtime.HookCronReconciled, func(_ context.Context, _ *runtime.HookEvent) error {
		// Matches taskman/register.ts:225-232: task wakes are synchronized on gateway_start
		// and on task/stage transitions, NEVER re-armed for already-expired leases every 15s.
		if s.engine != nil {
			s.engine.Wake()
		}
		return nil
	})
	rt.Bus.On(runtime.HookGatewayStart, func(ctx context.Context, _ *runtime.HookEvent) error {
		// Matches gateway_start listeners across perception, taskman, location, models, and context settings.
		s.startSharedWorldWatcher()
		s.ensureFullMap()
		s.syncAllTaskWakes()
		go s.ensureStartingModels(ctx)
		go func() {
			if wd := s.worldRootDir(); wd != "" {
				if git, ok := world.FindGit(""); ok {
					if _, err := os.Stat(filepath.Join(wd, ".git")); err == nil {
						_, _ = world.AutosaveStart(git, wd, "kazusa-go")
					}
				}
			}
		}()
		if s.slots != nil {
			baseCtx := s.contextBaseSettings()
			_, _, ov := s.contextSettingsStore().Resolve(baseCtx, "")
			s.slots.ChooseLimit(ov.MaxConcurrentBrains, baseCtx.MaxConcurrentBrains)
			s.slots.ChoosePlayersFirst(ov.AnswerPlayersFirst)
		}
		return nil
	})
	rt.Bus.On(runtime.HookGatewayStop, func(_ context.Context, _ *runtime.HookEvent) error {
		// Matches clock/register.ts + recorder/recorder.ts gateway_stop: flush clock anchor, recorder & wake schedule.
		if s.rec != nil {
			s.rec.Close()
		}
		if s.taskWakes != nil {
			s.taskWakes.Close()
		}
		if s.arrivalWakes != nil {
			s.arrivalWakes.Close()
		}
		s.stopSharedWorldWatcher()
		if s.clk != nil {
			_ = s.clk.Close()
		}
		s.machStopMu.Lock()
		if s.machStop != nil {
			close(s.machStop)
			s.machStop = nil
		}
		s.machStopMu.Unlock()
		return nil
	})

	// --- Wire all 5 background services ---
	rt.RegisterService("kazusa-first-play", func(ctx context.Context) error {
		if ms.Read()["firstPlay"] == "" && s.clk != nil && s.clk.HasRun() {
			ms.Reach("firstPlay")
		}
		<-ctx.Done()
		return nil
	})
	rt.RegisterService("kazusa-welcome", func(ctx context.Context) error {
		if ms.Read()["welcome"] == "" {
			ms.Reach("welcome")
		}
		<-ctx.Done()
		return nil
	})
	rt.RegisterService("kazusa-machine", func(ctx context.Context) error {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		// Match `taskman/supervisor.ts:125-130`: initial supervisor tick after 2s settle, then configured interval.
		initSup := time.NewTimer(2 * time.Second)
		defer initSup.Stop()
		supEvery := time.Duration(s.pluginTaskmanConfig().Supervisor.IntervalMS) * time.Millisecond
		supTicker := time.NewTicker(supEvery)
		defer supTicker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-initSup.C:
				s.runIdleSupervisorTick()
			case <-ticker.C:
				rt.Bus.Emit(ctx, runtime.HookCronReconciled, &runtime.HookEvent{SimTimeMS: s.currentSimMS()})
			case <-supTicker.C:
				s.runIdleSupervisorTick()
			}
		}
	})
	rt.RegisterService("kazusa-skills-watch", func(ctx context.Context) error {
		s.startSkillsWatcher()
		<-ctx.Done()
		skills.StopWatchingSkills()
		return nil
	})
	rt.RegisterService("kazusa-messaging", func(ctx context.Context) error {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		var backoff time.Duration
		var nextEmbedAt time.Time
		validChunkVec := func(v []float32, expectDim int) bool {
			if len(v) == 0 || (expectDim > 0 && len(v) != expectDim) {
				return false
			}
			for _, f := range v {
				if math.IsNaN(float64(f)) || math.IsInf(float64(f), 0) {
					return false
				}
			}
			return true
		}
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				nowMS := s.currentSimMS()
				if s.msgDB != nil {
					_ = s.msgDB.CloseQuiet(nowMS)
				}
				if s.msgStore != nil {
					s.msgStore.CloseQuiet(nowMS)
					// Drain closed conversation chunks into chunk_vectors with finite/dim check & backoff (`messaging/chunk-index.ts`).
					if emb := s.activeBatchEmbedder(); emb != nil && time.Now().After(nextEmbedAt) {
						for drained := 0; drained < 8; drained++ {
							if ctx.Err() != nil {
								break
							}
							pending := s.msgStore.PendingChunks(emb.Vectors, 32)
							if len(pending.Texts) == 0 {
								if pending.Through > 0 {
									_ = s.msgStore.AddChunkVectors(emb.Vectors, nil, pending.Through)
								}
								break
							}
							texts := make([]string, len(pending.Texts))
							for i, it := range pending.Texts {
								texts[i] = it.Text
							}
							vecs, err := emb.Embed(ctx, texts, 30*time.Second)
							if err != nil || len(vecs) != len(pending.Texts) {
								if backoff == 0 {
									backoff = 15 * time.Second
								} else if backoff < 10*time.Minute {
									backoff *= 2
									if backoff > 10*time.Minute {
										backoff = 10 * time.Minute
									}
								}
								nextEmbedAt = time.Now().Add(backoff)
								break
							}
							dim := 0
							entries := make([]messaging.ChunkVectorEntry, 0, len(pending.Texts))
							allValid := true
							for i, it := range pending.Texts {
								if dim == 0 {
									dim = len(vecs[i])
								}
								if !validChunkVec(vecs[i], dim) {
									allValid = false
									break
								}
								entries = append(entries, messaging.ChunkVectorEntry{Hash: it.Hash, Vector: vecs[i]})
							}
							if !allValid {
								break
							}
							backoff = 0
							_ = s.msgStore.AddChunkVectors(emb.Vectors, entries, pending.Through)
						}
					}
				}
			}
		}
	})
	rt.RegisterService("schale-duty", func(ctx context.Context) error {
		if s.wikiDir == "" {
			<-ctx.Done()
			return nil
		}
		worldDir := filepath.Dir(filepath.Dir(s.wikiDir))
		return schale.RunServiceLoop(ctx, schale.ServiceDeps{
			WorldDir: worldDir,
			SimNowMS: s.currentSimMS,
			Speed: func() float64 {
				if s.clk != nil {
					return s.clk.Now().Speed
				}
				running, sp, _ := s.world.State()
				if !running {
					return 0
				}
				return sp
			},
			Onstage: func() map[string]bool {
				if s.stage == nil {
					return nil
				}
				chars, _ := s.store.ListCharacters()
				out := make(map[string]bool, len(chars))
				for _, c := range chars {
					if s.stage.IsOnstage(c.ID) {
						out[c.ID] = true
					}
				}
				return out
			},
		})
	})

	// --- Wire all 7 gateway RPC methods ---
	rt.RegisterRPC("clock.now", func(_ context.Context, _ map[string]any) (any, error) {
		if s.clk != nil {
			return s.clk.Now(), nil
		}
		return map[string]any{"simTime": s.currentSimMS()}, nil
	})
	rt.RegisterRPC("clock.time", func(_ context.Context, _ map[string]any) (any, error) {
		return map[string]any{"time": s.currentSimMS()}, nil
	})
	rt.RegisterRPC("clock.setSpeed", func(_ context.Context, params map[string]any) (any, error) {
		sp, _ := params["speed"].(float64)
		if s.clk == nil {
			return nil, fmt.Errorf("clock not initialized")
		}
		return s.clk.SetSpeed(sp)
	})
	rt.RegisterRPC("clock.advance", func(ctx context.Context, params map[string]any) (any, error) {
		mins, _ := params["minutes"].(float64)
		if s.clk == nil {
			return nil, fmt.Errorf("clock not initialized")
		}
		snap, err := s.clk.Advance(mins)
		if err == nil {
			rt.Bus.Emit(ctx, runtime.HookCronReconciled, &runtime.HookEvent{SimTimeMS: snap.SimTime})
		}
		return snap, err
	})
	describeDesires := func(cfg desires.Config, id string, rec *desires.DesireRecord, at int64) map[string]any {
		lvls := desires.LevelsAt(cfg, rec, at)
		byName := make(map[string]any, len(lvls))
		for name, lvl := range lvls {
			byName[name] = map[string]any{
				"level": lvl,
				"state": desires.StateOf(cfg, lvl),
			}
		}
		out := map[string]any{
			"agentId": id,
			"at":      at,
			"desires": byName,
			"drain":   desires.DrainRates(cfg, rec),
		}
		if rec != nil && rec.Effects != nil {
			out["effects"] = rec.Effects
		}
		return out
	}
	isCastCharacter := func(id string) bool {
		if id == "" || id == "owner" || strings.HasPrefix(id, "user:") || strings.HasPrefix(id, "guest:") {
			return false
		}
		meta := s.loadWorldMeta()
		if id == meta.UserID || (meta.SystemAgent != "" && id == meta.SystemAgent) {
			return false
		}
		return s.allRosterMap()[id]
	}
	rt.RegisterRPC("desires.get", func(_ context.Context, params map[string]any) (any, error) {
		id, _ := params["agentId"].(string)
		id = strings.TrimSpace(id)
		if !isCastCharacter(id) {
			return nil, fmt.Errorf("agentId must name a configured character")
		}
		cfg := s.pluginDesiresConfig()
		if s.desiresSvc != nil {
			cfg = s.desiresSvc.Config
		}
		var rec desires.DesireRecord
		var ptr *desires.DesireRecord
		if s.store.GetAgentJSON(id, "desires", &rec) {
			ptr = &rec
		}
		return describeDesires(cfg, id, ptr, s.currentSimMS()), nil
	})
	rt.RegisterRPC("desires.configure", func(_ context.Context, params map[string]any) (any, error) {
		id, _ := params["agentId"].(string)
		id = strings.TrimSpace(id)
		if !isCastCharacter(id) {
			return nil, fmt.Errorf("agentId must name a configured character")
		}
		cfg := s.pluginDesiresConfig()
		if s.desiresSvc != nil {
			cfg = s.desiresSvc.Config
		}
		validDesire := make(map[string]bool, len(cfg.Catalog))
		for _, d := range cfg.Catalog {
			validDesire[d.Name] = true
		}
		nowMS := s.currentSimMS()
		var cur desires.DesireRecord
		var curPtr *desires.DesireRecord
		if s.store.GetAgentJSON(id, "desires", &cur) {
			curPtr = &cur
		}
		anchored := desires.AnchorAt(cfg, curPtr, nowMS)
		nextDrain := make(map[string]float64, len(anchored.Drain))
		for k, v := range anchored.Drain {
			nextDrain[k] = v
		}
		if rawDrainVal, hasDrain := params["drain"]; hasDrain && rawDrainVal != nil {
			rawDrain, ok := rawDrainVal.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("drain must be an object")
			}
			for name, rawVal := range rawDrain {
				if !validDesire[name] {
					return nil, fmt.Errorf("unknown desire %q", name)
				}
				if rawVal == nil {
					delete(nextDrain, name)
					continue
				}
				rate, ok := rawVal.(float64)
				if !ok || math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
					return nil, fmt.Errorf("invalid drain rate for %q", name)
				}
				nextDrain[name] = rate
			}
		}
		nextLevels := make(map[string]float64, len(anchored.Levels))
		for k, v := range anchored.Levels {
			nextLevels[k] = v
		}
		if rawLevelsVal, hasLevels := params["levels"]; hasLevels && rawLevelsVal != nil {
			rawLevels, ok := rawLevelsVal.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("levels must be an object")
			}
			for name, rawVal := range rawLevels {
				if !validDesire[name] {
					return nil, fmt.Errorf("unknown desire %q", name)
				}
				if rawVal == nil {
					return nil, fmt.Errorf("invalid level for %q: null is not allowed", name)
				}
				switch v := rawVal.(type) {
				case float64:
					if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
						return nil, fmt.Errorf("invalid level for %q: must be 0..100", name)
					}
					nextLevels[name] = v
				case string:
					lvl, ok := desires.LevelOf(cfg, v)
					if !ok {
						return nil, fmt.Errorf("invalid state %q for %q", v, name)
					}
					nextLevels[name] = lvl
				default:
					return nil, fmt.Errorf("invalid level type for %q", name)
				}
			}
		}
		rec := desires.DesireRecord{
			AnchorAt: anchored.AnchorAt,
			Levels:   nextLevels,
			Effects:  anchored.Effects,
			Drain:    nextDrain,
		}
		if err := s.store.SetAgentJSON(id, "desires", rec); err != nil {
			return nil, err
		}
		if s.world != nil {
			s.world.Broadcast("desires", []string{id}, map[string]any{"characterId": id, "record": rec})
		}
		return describeDesires(cfg, id, &rec, nowMS), nil
	})
	rt.RegisterRPC("location.place", func(_ context.Context, params map[string]any) (any, error) {
		actorID, _ := params["id"].(string)
		if actorID == "" {
			actorID, _ = params["actorId"].(string)
		}
		placeID, _ := params["placeId"].(string)
		if actorID == "" || placeID == "" {
			return nil, fmt.Errorf("id and placeId required")
		}
		if fm := s.ensureFullMap(); fm != nil {
			if _, ok := fm.Places[placeID]; !ok {
				return nil, fmt.Errorf("No place called %s.", placeID)
			}
		}
		nowMS := s.currentSimMS()
		var prev location.LocationRecord
		oldPlace := ""
		if s.store.GetAgentJSON(actorID, "location", &prev) {
			pos := location.PositionAt(prev, nowMS)
			if pos.Kind == "at" {
				oldPlace = pos.PlaceID
				if oldPlace == placeID && prev.Trip == nil {
					return map[string]any{"id": actorID, "at": nowMS, "record": prev, "position": pos}, nil
				}
			}
		}
		if err := s.store.MoveCharacter(actorID, placeID); err != nil {
			return nil, err
		}
		rec := location.LocationRecord{PlaceID: placeID, Since: nowMS}
		_ = s.store.SetAgentJSON(actorID, "location", rec)
		s.scheduleTripArrival(actorID, nil)
		s.onLocationMoved(actorID, rec, oldPlace, nowMS)
		s.world.Broadcast("move", []string{actorID}, map[string]any{"location": placeID})
		return map[string]any{"id": actorID, "at": nowMS, "record": rec, "position": location.PositionAt(rec, nowMS)}, nil
	})

	// --- Wire all 21 original Kazusa plugin tools ---
	runtime.RegisterAllPluginTools(rt.Tools(), runtime.ToolDeps{
		ChangeState: func(_ context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			// Match stats/register.ts:559-592: only allow character's own catalog states (e.g. outfits), never desires.
			name, _ := args["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				return "", fmt.Errorf("stat name is required")
			}
			cat := s.statsCatalogFor(tc.AgentID)
			own := stats.OwnChoices(cat)
			if len(own) == 0 {
				return "", fmt.Errorf("you have no changeable states right now (use start_task afterwards for desires)")
			}
			var targetDef *stats.StatDef
			allowedNames := make([]string, 0, len(own))
			for i := range own {
				allowedNames = append(allowedNames, own[i].Name)
				if own[i].Name == name {
					targetDef = &own[i]
				}
			}
			if targetDef == nil {
				return "", fmt.Errorf("unknown state %q (changeable states: %s)", name, strings.Join(allowedNames, ", "))
			}
			val := args["value"]
			var rec stats.FullRecord
			_ = s.store.GetAgentJSON(tc.AgentID, "stats", &rec)
			applied := stats.OwnChanges(cat, &rec, map[string]any{name: val})
			if len(applied) == 0 {
				return fmt.Sprintf("state %s unchanged", name), nil
			}
			for _, ch := range applied {
				rec = stats.WithEntry(&rec, stats.StatTarget{Name: ch.Stat.Name}, &stats.StatEntry{
					Value: ch.Value, At: tc.SimTimeMS, By: "character",
				})
			}
			if err := s.store.SetAgentJSON(tc.AgentID, "stats", rec); err != nil {
				return "", err
			}
			s.world.Broadcast("stats", []string{tc.AgentID}, map[string]any{"characterId": tc.AgentID, "record": rec})
			return fmt.Sprintf("state %s updated to %v", name, applied[0].Value), nil
		},
		CharacterVoice: func(ctx context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			// Match kazusa-ref `voices/register.ts:1205-1272` (`character_voice` tool: show/search/pick/describe/style/remove).
			action, _ := args["action"].(string)
			action = strings.ToLower(strings.TrimSpace(action))
			id, _ := args["character"].(string)
			if strings.TrimSpace(id) == "" {
				id, _ = args["id"].(string)
			}
			if strings.TrimSpace(id) == "" {
				id = tc.AgentID
			}
			ws := s.safeWorkspaceDir(id)
			if ws == "" {
				return "", fmt.Errorf("No character %s.", id)
			}
			sel := s.readModelSelection()
			provider := ""
			modelName := ""
			if p, m, ok := strings.Cut(sel.Voice, "/"); ok {
				provider, modelName = p, m
			}
			keptForModel := func() string {
				if provider == "" {
					return voices.ElevenLabsID
				}
				if provider == voices.OpenRPID {
					if maker, _, ok := strings.Cut(modelName, "/"); ok && maker != "" {
						return "openrp/" + maker
					}
				}
				return provider
			}
			switch action {
			case "", "show":
				// fall through to show profile
			case "search":
				key, _, _, ok := s.store.GetProviderKey(voices.ElevenLabsID)
				if !ok || strings.TrimSpace(key) == "" {
					key = strings.TrimSpace(os.Getenv("ELEVENLABS_API_KEY"))
				}
				if key == "" {
					return "", fmt.Errorf("ElevenLabs API key is not configured for voice library search.")
				}
				q, _ := args["query"].(string)
				var vs map[string]any
				_ = s.store.GetWorldJSON("voice_settings", &vs)
				lang, _ := vs["language"].(string)
				found, err := voices.SearchElevenLabs(ctx, key, q, lang, nil)
				if err != nil {
					return "", err
				}
				b, _ := json.Marshal(map[string]any{
					"voices": found,
					"note":   "The most used library voices that match. Give one to the character with `pick` and its `id`.",
				})
				return string(b), nil
			case "pick":
				pasted, _ := args["voice"].(string)
				pasted = strings.TrimSpace(pasted)
				if pasted == "" {
					return "", fmt.Errorf("`pick` needs a `voice` id.")
				}
				vid := pasted
				if extracted, ok := voices.VoiceIDIn(pasted); ok {
					vid = extracted
				}
				vname := ""
				kept := keptForModel()
				if provider == voices.ElevenLabsID {
					if key, _, _, ok := s.store.GetProviderKey(voices.ElevenLabsID); ok && key != "" {
						if lv, err := voices.ElevenLabsVoice(ctx, key, vid, nil); err == nil && lv != nil {
							vid = lv.ID
							vname = lv.Name
						}
					}
				} else if provider == voices.OpenRPID && modelName != "" {
					if rv, err := voices.FetchOpenRPVoice(ctx, modelName, vid, nil); err == nil && rv != nil {
						vid = rv.ID
						vname = rv.Name
					}
				}
				if err := voices.PickVoice(ws, kept, voices.CharacterVoice{ID: vid, Name: vname, Source: "preset"}); err != nil {
					return "", err
				}
			case "style":
				style, _ := args["style"].(string)
				if err := voices.SaveVoiceStyle(ws, style); err != nil {
					return "", err
				}
			case "describe":
				desc, _ := args["description"].(string)
				if strings.TrimSpace(desc) == "" {
					return "", fmt.Errorf("`describe` needs a `description`.")
				}
				if err := s.describeCharacterVoice(ctx, ws, desc, ""); err != nil {
					return "", err
				}
			case "remove":
				if err := voices.RemoveVoice(ws, keptForModel(), true); err != nil {
					return "", err
				}
			default:
				return "", fmt.Errorf("unknown character_voice action: %s", action)
			}
			// Return full VoiceResponse (`voices/register.ts:861-900,1263-1270`).
			vf, ver := voices.ReadVoiceProfile(ws)
			availVoices := []voices.VoiceOption{}
			var modelOpt *voices.VoiceModelOption
			cloneCapable := true
			if sel.Voice != "" && sel.Voice != "off" && provider != "" {
				switch provider {
				case "speechcpp", "speech-cpp":
					vBase, vKey := s.voiceProviderConfig("speechcpp")
					if vBase != "" {
						if cats, held, rerr := voices.ReadSpeechCpp(ctx, vBase, vKey, nil); rerr == nil {
							for _, m := range cats {
								if m.Name == modelName {
									cloneCapable = m.Clone
									presets := false
									describe := false
									if held != nil && held.Name == m.Name {
										cloneCapable = held.Clone
										presets = len(held.Voices) > 0
										for _, hv := range held.Voices {
											if !strings.HasPrefix(hv.ID, voices.ClonePrefix) {
												availVoices = append(availVoices, hv)
											}
										}
										for _, optName := range held.Options {
											if optName == "voice_caption" {
												describe = true
												break
											}
										}
									}
									modelOpt = &voices.VoiceModelOption{
										Ref: sel.Voice, Provider: "speechcpp", Name: m.Name,
										Available: true, Languages: m.Languages, Presets: presets,
										Clone: cloneCapable, Describe: describe,
									}
									break
								}
							}
						}
					}
				case voices.ElevenLabsID:
					cloneCapable = false
					modelOpt = &voices.VoiceModelOption{
						Ref: sel.Voice, Provider: voices.ElevenLabsID, Name: modelName,
						Available: true, Presets: true, Library: voices.ElevenLabsLibURL,
					}
					if _, vKey := s.voiceProviderConfig(voices.ElevenLabsID); vKey != "" {
						if pl, err := voices.FetchElevenLabsVoices(ctx, vKey, nil); err == nil {
							availVoices = pl
						}
					}
				case "openai":
					cloneCapable = false
					modelOpt = &voices.VoiceModelOption{Ref: sel.Voice, Provider: "openai", Name: modelName, Available: true, Presets: true}
					availVoices = voices.OpenAIVoices()
				case "google":
					cloneCapable = false
					modelOpt = &voices.VoiceModelOption{Ref: sel.Voice, Provider: "google", Name: modelName, Available: true, Presets: true}
					availVoices = voices.GeminiVoices()
				case voices.OpenRPID:
					modelOpt = &voices.VoiceModelOption{
						Ref: sel.Voice, Provider: voices.OpenRPID, Name: modelName,
						Available: true, Presets: true, Clone: true, Library: voices.LibraryOf(modelName), KeptAs: keptForModel(),
					}
				}
			}
			picks := make([]map[string]any, 0, len(vf.Voices))
			for kept, cv := range vf.Voices {
				picks = append(picks, map[string]any{"kept": kept, "voice": cv})
			}
			shownVoices := availVoices
			moreVoices := 0
			if len(shownVoices) > 80 {
				moreVoices = len(shownVoices) - 80
				shownVoices = shownVoices[:80]
			}
			out := map[string]any{
				"voices": shownVoices,
				"picks":  picks,
			}
			if moreVoices > 0 {
				out["moreVoices"] = moreVoices
			}
			if modelOpt != nil {
				out["model"] = modelOpt
			}
			if vf.Style != "" {
				out["style"] = vf.Style
			}
			if _, recMeta, recSec, recSaved, hasRec := voices.ReadRecordingInfo(ws); hasRec {
				recObj := map[string]any{
					"source":  recMeta.Source,
					"seconds": recSec,
					"saved":   recSaved,
				}
				if recMeta.Description != "" {
					recObj["description"] = recMeta.Description
				}
				if recMeta.File != "" {
					recObj["file"] = recMeta.File
				}
				out["recording"] = recObj
			}
			if cv, has := voices.VoiceFor(vf, ver, keptForModel(), cloneCapable, id); has {
				if cv.Name == "" {
					for _, av := range availVoices {
						if av.ID == cv.ID && av.Name != "" {
							cv.Name = av.Name
							break
						}
					}
				}
				out["voice"] = cv
			}
			b, _ := json.Marshal(out)
			return string(b), nil
		},
		ClockNow: func(_ context.Context, _ runtime.ToolContext, _ map[string]any) (string, error) {
			if s.clk == nil {
				return fmt.Sprintf(`{"simTime":%d}`, s.currentSimMS()), nil
			}
			b, _ := json.Marshal(s.clk.Now())
			return string(b), nil
		},
		ClockAdvance: func(ctx context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			mins, _ := args["minutes"].(float64)
			res, err := rt.CallRPC(ctx, "clock.advance", map[string]any{"minutes": mins})
			if err != nil {
				return "", err
			}
			b, _ := json.Marshal(res)
			return string(b), nil
		},
		ClockSetSpeed: func(ctx context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			sp, _ := args["speed"].(float64)
			res, err := rt.CallRPC(ctx, "clock.setSpeed", map[string]any{"speed": sp})
			if err != nil {
				return "", err
			}
			b, _ := json.Marshal(res)
			return string(b), nil
		},
		ContinueWork: func(_ context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			note, _ := args["note"].(string)
			if strings.TrimSpace(note) == "" {
				return "", fmt.Errorf("note is required")
			}
			if s.cont == nil {
				s.cont = perception.NewContinuations()
			}
			limit := s.pluginPerceptionConfig().SystemAgent.MaxContinuations
			accepted := s.cont.Request(tc.AgentID, note, limit)
			if accepted {
				return "A fresh run starts when this one ends. Finish your turn now.", nil
			}
			return "No more runs without the user. Tell them where things stand and that they can say continue.", nil
		},
		DelayTask: func(ctx context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			// Match taskman/register.ts: block while clock is paused until running or ctx cancelled.
			if s.clk != nil && s.clk.Now().Speed <= 0 {
				if err := clock.UntilRunning(ctx, s.clk, 0); err != nil {
					return "", err
				}
			}
			mins, hasEst := args["minutesLeft"].(float64)
			if !hasEst {
				mins, hasEst = args["minutes"].(float64)
			}
			reason, _ := args["reason"].(string)
			monologue, _ := args["monologue"].(string)
			res := taskman.ExecuteDelayTask(taskman.DelayTaskParams{
				MinutesLeft: mins,
				HasEstimate: hasEst,
				Reason:      reason,
				Monologue:   monologue,
				Extra:       args,
			}, s.taskExecContext(tc.AgentID, tc.SimTimeMS, func(tr taskman.TaskTransition) ([]taskman.PreparedTaskCommit, error) {
				dCfg := s.pluginDesiresConfig()
				if s.desiresSvc != nil {
					dCfg = s.desiresSvc.Config
				}
				desireTargets, err := desires.ParseAfterwards(dCfg, args["afterwards"])
				if err != nil {
					return nil, err
				}
				commits := []taskman.PreparedTaskCommit{
					{
						Commit: func(lease taskman.TaskLease) (*taskman.TaskCommitReport, error) {
							s.applyTaskDesireTargets(tc.AgentID, lease.ID, lease.EndAtMS(), tr.AtMS, desireTargets)
							return nil, nil
						},
					},
				}
				// Stretch active trip via location.PlanDelay (`location/register.ts:1009-1047`).
				var locRec location.LocationRecord
				if s.store.GetAgentJSON(tc.AgentID, "location", &locRec) && locRec.Trip != nil {
					if fm := s.ensureFullMap(); fm != nil {
						mv := location.PlanDelay(fm, &locRec, tr.AtMS, location.ActiveTaskInput{
							ID: tr.Task.ID, Type: string(tr.Task.Type), Description: tr.Task.Description, EndAtMS: tr.Task.EndAtMS(),
						})
						if mv.Record != nil {
							recCopy := *mv.Record
							commits = append(commits, taskman.PreparedTaskCommit{
								Commit: func(_ taskman.TaskLease) (*taskman.TaskCommitReport, error) {
									_ = s.store.SetAgentJSON(tc.AgentID, "location", recCopy)
									if recCopy.Trip != nil {
										arrAt := recCopy.Trip.ArriveAt
										s.scheduleTripArrival(tc.AgentID, &arrAt)
									} else {
										s.scheduleTripArrival(tc.AgentID, nil)
									}
									return nil, nil
								},
							})
						}
					}
				}
				return commits, nil
			}))
			if !res.Success {
				return "", fmt.Errorf("%s", res.Message)
			}
			s.initTaskWakes()
			endAt := res.Task.EndAtMS()
			s.taskWakes.Set(tc.AgentID, &endAt)
			var active taskman.ActiveTask
			_ = s.store.GetAgentJSON(tc.AgentID, "task", &active)
			payload := map[string]any{"id": tc.AgentID, "taskId": res.Task.ID, "task": active}
			for k, v := range res.Payload {
				payload[k] = v
			}
			payload["seq"] = journalSeq(res.SimTime, "task.delayed", []string{tc.AgentID}, payload)
			s.world.Broadcast("task.delayed", []string{tc.AgentID}, payload)
			s.world.Broadcast("status", []string{tc.AgentID}, map[string]any{"id": tc.AgentID, "task": active})
			return res.Message, nil
		},
		Grep: func(_ context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			pat, _ := args["pattern"].(string)
			root := s.worldRootDir()
			if root == "" {
				root = s.wikiDir
			}
			if root != "" {
				if rr := reposearch.FindRepoRoot(root); rr != "" {
					root = rr
				}
			}
			if root == "" || pat == "" {
				return `{"matches":[]}`, nil
			}
			opts := reposearch.GrepOptions{Pattern: pat, MaxResults: 100}
			if ic, ok := args["ignoreCase"].(bool); ok {
				opts.IgnoreCase = &ic
			}
			if p, ok := args["path"].(string); ok {
				opts.Path = strings.TrimSpace(p)
			}
			if g, ok := args["glob"].(string); ok {
				opts.Glob = strings.TrimSpace(g)
			}
			if mr, ok := args["maxResults"].(float64); ok && mr > 0 {
				opts.MaxResults = int(mr)
				if opts.MaxResults > 500 {
					opts.MaxResults = 500
				}
			}
			res, err := reposearch.GrepRepo(root, root, opts)
			if err != nil {
				return "", err
			}
			// Match repo-search/register.ts: compact `file:line: text` output with truncation summary.
			if len(res.Matches) == 0 {
				return "No matches.", nil
			}
			lines := make([]string, 0, len(res.Matches)+1)
			for _, m := range res.Matches {
				lines = append(lines, fmt.Sprintf("%s:%d: %s", m.File, m.Line, m.Text))
			}
			if res.Total > len(res.Matches) {
				lines = append(lines, fmt.Sprintf("…and %d more", res.Total-len(res.Matches)))
			}
			return strings.Join(lines, "\n"), nil
		},
		KnowledgeExplain: func(_ context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			pageID, _ := args["page"].(string)
			if pageID == "" {
				pageID, _ = args["id"].(string)
			}
			agent, _ := args["agent"].(string)
			mi := s.ensureFullMemoryIndex()
			if mi == nil {
				return "", fmt.Errorf("wiki index not available")
			}
			wm := mi.World()
			if agent != "" && pageID == "" {
				// Return full knowledge footprint for `agent` (`memory/register.ts:1320-1337`).
				personal := mi.Personal(agent)
				exp := make(map[string]bool, len(personal))
				for k := range personal {
					exp[k] = true
				}
				fp := wm.Footprint(agent, exp)
				counts := map[string]int{}
				for d, ids := range fp {
					counts[string(d)] = len(ids)
				}
				b, _ := json.Marshal(map[string]any{"agent": agent, "footprint": fp, "counts": counts})
				return string(b), nil
			}
			if _, ok := wm.Pages[pageID]; !ok {
				return "", fmt.Errorf("page not found: %s", pageID)
			}
			if agent != "" {
				_, hasOwn := mi.Personal(agent)[pageID]
				k := wm.Depth(agent, pageID, hasOwn)
				b, _ := json.Marshal(map[string]any{"id": pageID, "page": pageID, "agent": agent, "knowledge": k})
				return string(b), nil
			}
			chars, _ := s.store.ListCharacters()
			well, knows, heard := []string{}, []string{}, []string{}
			for _, c := range chars {
				if c.ID == pageID {
					continue
				}
				_, hasOwn := mi.Personal(c.ID)[pageID]
				switch wm.Depth(c.ID, pageID, hasOwn).Depth {
				case memory.DepthIntimate:
					well = append(well, c.ID)
				case memory.DepthFamiliar:
					knows = append(knows, c.ID)
				case memory.DepthHeardOf:
					heard = append(heard, c.ID)
				}
			}
			b, _ := json.Marshal(map[string]any{"id": pageID, "page": pageID, "well": well, "knows": knows, "heard": heard})
			return string(b), nil
		},
		MapRemovePlace: func(_ context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			id, _ := args["id"].(string)
			wf, _ := location.LoadWorld(s.wikiDir, nil)
			var beforeMap *location.FullWorldMap
			if wf != nil {
				beforeMap = wf.Map
			}
			out, err := location.ApplyPlaceEdit(s.wikiDir, beforeMap, location.PlaceEditSpec{Remove: []string{id}}, s.wikiDir)
			if err != nil {
				return "", err
			}
			wsDirs := s.allWorkspaceDirs()
			for _, remID := range out.Remove {
				if _, remChanged, rerr := location.RemovePlacePages(s.wikiDir, wsDirs, remID, "", s.wikiDir, nil); rerr == nil {
					out.Changed = append(out.Changed, remChanged...)
				}
			}
			s.invalidateFullMap()
			invalidatePlacesCache()
			s.invalidateFullMemoryIndex()
			// Relocate any characters & update trips off removed places (`location/register.ts:1132-1232`).
			afterMap := s.ensureFullMap()
			relocated := []map[string]any{}
			if beforeMap != nil && afterMap != nil && s.store != nil {
				simMS := s.currentSimMS()
				chars, _ := s.store.ListCharacters()
				for _, c := range chars {
					var locRec location.LocationRecord
					if !s.store.GetAgentJSON(c.ID, "location", &locRec) || (locRec.PlaceID == "" && locRec.Trip == nil) {
						continue
					}
					next := location.ComputeRelocation(locRec, simMS, beforeMap, afterMap, nil, "")
					if next == nil {
						continue
					}
					if next.Kind == "updated" && next.Record != nil {
						_ = s.store.SetAgentJSON(c.ID, "location", *next.Record)
					} else if next.Kind == "moved" && next.PlaceID != "" {
						from := locRec.PlaceID
						_ = s.store.MoveCharacter(c.ID, next.PlaceID)
						_ = s.store.SetAgentJSON(c.ID, "location", location.LocationRecord{PlaceID: next.PlaceID, Since: simMS})
						if s.msgSvc != nil && from != "" {
							s.msgSvc.LeavePlace(c.ID, from, "", simMS)
						}
						if s.world != nil {
							s.world.Broadcast("move", []string{c.ID}, map[string]any{"location": next.PlaceID})
						}
						relocated = append(relocated, map[string]any{"id": c.ID, "from": from, "to": next.PlaceID})
					}
				}
			}
			if s.world != nil {
				s.world.Broadcast("places", nil, nil)
			}
			b, _ := json.Marshal(map[string]any{"changed": out.Changed, "remove": out.Remove, "relocated": relocated})
			return string(b), nil
		},
		MapRenamePlace: func(_ context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			from, _ := args["from"].(string)
			to, _ := args["to"].(string)
			if strings.TrimSpace(from) == "" {
				from, _ = args["id"].(string)
			}
			if strings.TrimSpace(to) != "" {
				changed, err := location.RenamePlacePages(s.wikiDir, s.allWorkspaceDirs(), from, to, s.wikiDir)
				if err != nil {
					return "", err
				}
				// Update character locations and in-flight trips pointing at `from` -> `to`.
				if s.store != nil {
					chars, _ := s.store.ListCharacters()
					for _, c := range chars {
						var locRec location.LocationRecord
						if s.store.GetAgentJSON(c.ID, "location", &locRec) {
							dirty := false
							if locRec.PlaceID == from {
								locRec.PlaceID = to
								_ = s.store.MoveCharacter(c.ID, to)
								dirty = true
							}
							if locRec.Trip != nil {
								if locRec.Trip.To == from {
									locRec.Trip.To = to
									dirty = true
								}
								for i := range locRec.Trip.Legs {
									if locRec.Trip.Legs[i].PlaceID == from {
										locRec.Trip.Legs[i].PlaceID = to
										dirty = true
									}
								}
							}
							if dirty {
								_ = s.store.SetAgentJSON(c.ID, "location", locRec)
								if s.world != nil {
									s.world.Broadcast("move", []string{c.ID}, map[string]any{"location": locRec.PlaceID})
								}
							}
						}
					}
				}
				s.invalidateFullMap()
				invalidatePlacesCache()
				s.invalidateFullMemoryIndex()
				if s.world != nil {
					s.world.Broadcast("places", nil, nil)
				}
				b, _ := json.Marshal(map[string]any{"from": from, "to": to, "changed": changed})
				return string(b), nil
			}
			name, _ := args["name"].(string)
			wf, _ := location.LoadWorld(s.wikiDir, nil)
			var fm *location.FullWorldMap
			if wf != nil {
				fm = wf.Map
			}
			out, err := location.ApplyPlaceEdit(s.wikiDir, fm, location.PlaceEditSpec{
				Update: map[string]location.PlaceUpdateSpec{from: {Name: &name}},
			}, s.wikiDir)
			if err != nil {
				return "", err
			}
			for _, ren := range out.Renamed {
				out.Changed = append(out.Changed, location.RenameCards(s.allWorkspaceDirs(), ren.ID, ren.Name, s.wikiDir)...)
			}
			s.invalidateFullMap()
			invalidatePlacesCache()
			s.invalidateFullMemoryIndex()
			if s.world != nil {
				s.world.Broadcast("places", nil, nil)
			}
			b, _ := json.Marshal(out)
			return string(b), nil
		},
		MapRoute: func(_ context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			from, _ := args["from"].(string)
			to, _ := args["to"].(string)
			if fm := s.ensureFullMap(); fm != nil && from != "" && to != "" {
				route, rerr := fm.RouteBetweenFull(from, to)
				if rerr != nil {
					b, _ := json.Marshal(map[string]any{"from": from, "to": to, "reachable": false, "error": rerr.Error()})
					return string(b), nil
				}
				b, _ := json.Marshal(map[string]any{"from": from, "to": to, "reachable": true, "route": route, "summary": location.DescribeTravelRoute(route)})
				return string(b), nil
			}
			if s.worldMap == nil {
				return `{"routes":[]}`, nil
			}
			b, _ := json.Marshal(map[string]any{"from": from, "routes": s.worldMap.RoutesFrom(from)})
			return string(b), nil
		},
		MemoryConsolidate: func(ctx context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			id, _ := args["agent"].(string)
			if id == "" {
				id, _ = args["agentId"].(string)
			}
			if id == "" {
				id = tc.AgentID
			}
			sleepSvc := s.ensureSleepService()
			if night := sleepSvc.BeginManualNight(id, false); night != nil {
				bURL, key, mdl := s.loadLLMConfig("")
				if offer := sleepSvc.BuildOffer(id, night, ""); offer != "" && bURL != "" && mdl != "" && s.llm != nil {
					go s.runCharacterTurn("tasks:"+id, id, fmt.Sprintf("sleep-tool-%s-%d", id, time.Now().UnixNano()), offer, bURL, key, mdl, tc.SimTimeMS, false, false)
					b, _ := json.Marshal(map[string]any{"asked": id, "runId": night.ID})
					return string(b), nil
				}
			}
			run, err := s.runSleepConsolidation(ctx, id, tc.SimTimeMS)
			if err != nil {
				return "", err
			}
			b, _ := json.Marshal(run)
			return string(b), nil
		},
		MemoryPreview: func(_ context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			id, _ := args["agent"].(string)
			if id == "" {
				id, _ = args["agentId"].(string)
			}
			if id == "" {
				id = tc.AgentID
			}
			stimulus, _ := args["text"].(string)
			if stimulus == "" {
				stimulus, _ = args["stimulus"].(string)
			}
			if stimulus == "" {
				stimulus, _ = args["query"].(string)
			}
			var here, awaiting []string
			if rawHere, ok := args["here"].([]any); ok {
				for _, x := range rawHere {
					if sx, ok := x.(string); ok && sx != "" {
						here = append(here, sx)
					}
				}
			}
			if rawAw, ok := args["awaiting"].([]any); ok {
				for _, x := range rawAw {
					if sx, ok := x.(string); ok && sx != "" {
						awaiting = append(awaiting, sx)
					}
				}
			}
			maxTok := s.pluginMemoryConfig().MaxTokens
			if mt, ok := args["maxTokens"].(float64); ok && mt > 0 {
				maxTok = int(mt)
			}
			oym, ids := s.recollectOnYourMindWithIDs(id, stimulus, "", "", here, awaiting, tc.SimTimeMS, maxTok)
			if ids == nil {
				ids = []string{}
			}
			b, _ := json.Marshal(map[string]any{"onYourMind": oym, "ids": ids})
			return string(b), nil
		},
		MemoryRestore: func(_ context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			id, _ := args["agent"].(string)
			if id == "" {
				id, _ = args["agentId"].(string)
			}
			if id == "" {
				id = tc.AgentID
			}
			runID, _ := args["run"].(string)
			sleepSvc := s.ensureSleepService()
			if runs := sleepSvc.Runs(id); len(runs) > 0 {
				if runID == "" {
					runID = runs[0].ID
				}
				if ok, err := sleepSvc.Restore(id, runID); err == nil && ok {
					return fmt.Sprintf(`{"restoredSleepRun":%q,"run":%q}`, runID, runID), nil
				}
			}
			return `{"restored":0}`, nil
		},
		RefreshSkills: func(_ context.Context, _ runtime.ToolContext, _ map[string]any) (string, error) {
			core.ClearSkillCaches()
			var extra []string
			if s.wikiDir != "" {
				ws := filepath.Join(filepath.Dir(s.wikiDir), "skills")
				if fi, err := os.Stat(ws); err == nil && fi.IsDir() {
					extra = append(extra, ws)
				}
			}
			chars, _ := s.store.ListCharacters()
			agentIDs := make([]string, 0, len(chars))
			for _, c := range chars {
				agentIDs = append(agentIDs, c.ID)
			}
			found := skills.CharacterSkills(extra, agentIDs, skills.EngineSkills(), s.safeWorkspaceDir)
			sharedNames := []string{}
			ownNames := map[string][]string{}
			allNames := make([]string, 0, len(found))
			var prevRevs map[string]string
			_ = s.store.GetWorldJSON("skills_revisions", &prevRevs)
			if prevRevs == nil {
				prevRevs = map[string]string{}
			}
			nextRevs := make(map[string]string, len(found))
			changedNames := []string{}
			wr := s.worldRootDir()
			for name, copies := range found {
				allNames = append(allNames, name)
				for _, cp := range copies {
					if cp.Owner == "world" {
						sharedNames = append(sharedNames, name)
					} else {
						ownNames[cp.Owner] = append(ownNames[cp.Owner], name)
					}
				}
				rev := skills.SkillRevision(name, copies, wr)
				nextRevs[name] = rev
				if prevRevs[name] != rev {
					changedNames = append(changedNames, name)
				}
			}
			goneNames := []string{}
			for oldName := range prevRevs {
				if _, still := nextRevs[oldName]; !still {
					goneNames = append(goneNames, oldName)
				}
			}
			_ = s.store.SetWorldJSON("skills_revisions", nextRevs)
			sort.Strings(allNames)
			sort.Strings(sharedNames)
			sort.Strings(changedNames)
			sort.Strings(goneNames)
			b, _ := json.Marshal(map[string]any{
				"shared": sharedNames, "own": ownNames, "changed": changedNames, "gone": goneNames, "skills": allNames,
			})
			return string(b), nil
		},
		SetState: func(_ context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			name, _ := args["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				return "", fmt.Errorf("stat name is required")
			}
			targetID, _ := args["characterId"].(string)
			if strings.TrimSpace(targetID) == "" {
				targetID = tc.AgentID
			}
			toward, _ := args["toward"].(string)
			val := args["value"]
			var rec stats.FullRecord
			_ = s.store.GetAgentJSON(targetID, "stats", &rec)
			var ep *stats.StatEntry
			if val != nil {
				ep = &stats.StatEntry{Value: val, At: tc.SimTimeMS, By: "system"}
			}
			updated := stats.WithEntry(&rec, stats.StatTarget{Name: name, Toward: toward}, ep)
			if err := s.store.SetAgentJSON(targetID, "stats", updated); err != nil {
				return "", err
			}
			s.world.Broadcast("stats", []string{targetID}, map[string]any{"characterId": targetID, "record": updated})
			return fmt.Sprintf("stat %s set for %s", name, targetID), nil
		},
		StartTask: func(ctx context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			if s.clk != nil && s.clk.Now().Speed <= 0 {
				if err := clock.UntilRunning(ctx, s.clk, 0); err != nil {
					return "", err
				}
			}
			rawKind, _ := args["type"].(string)
			if strings.TrimSpace(rawKind) == "" {
				return "", fmt.Errorf("missing required parameter \"type\"")
			}
			cat := normalizeTaskCategory(rawKind)
			desc, _ := args["description"].(string)
			if strings.TrimSpace(desc) == "" {
				return "", fmt.Errorf("missing required parameter \"description\"")
			}
			mins := 20.0
			if mv, ok := args["duration"].(float64); ok && mv >= 1 {
				mins = mv
			} else if mv, ok := args["minutes"].(float64); ok && mv >= 1 {
				mins = mv
			}
			prevSum, _ := args["summary"].(string)
			prevMono, _ := args["monologue"].(string)

			res := taskman.ExecuteStartTask(taskman.StartTaskParams{
				Type:        cat,
				Description: desc,
				Duration:    mins,
				Summary:     prevSum,
				Monologue:   prevMono,
				Extra:       args,
			}, s.taskExecContext(tc.AgentID, tc.SimTimeMS, func(tr taskman.TaskTransition) ([]taskman.PreparedTaskCommit, error) {
				var commits []taskman.PreparedTaskCommit
				// Extension 1: Location (`location.PlanStart` + `LeavePlace` + `checkEncounters` + SSE broadcast).
				if where, _ := args["where"].(string); strings.TrimSpace(where) != "" {
					if fm := s.ensureFullMap(); fm != nil {
						var locRec location.LocationRecord
						var locPtr *location.LocationRecord
						oldPlace := ""
						if s.store.GetAgentJSON(tc.AgentID, "location", &locRec) && locRec.PlaceID != "" {
							locPtr = &locRec
							if pos := location.PositionAt(locRec, tr.AtMS); pos.Kind == "at" {
								oldPlace = pos.PlaceID
							}
						}
						mv, err := location.PlanStart(fm, locPtr, tr.AtMS, location.ActiveTaskInput{
							ID: tr.Task.ID, Type: string(tr.Task.Type), Description: tr.Task.Description, EndAtMS: tr.Task.EndAtMS(),
						}, where, cat == taskman.CatTraveling)
						if err != nil {
							return nil, err
						}
						rep := taskman.TaskCommitReport{Note: mv.Note}
						if mv.Record != nil && mv.Record.Trip != nil && cat == taskman.CatTraveling && mv.Record.Trip.ArriveAt > tr.AtMS {
							rep.EndAtMS = mv.Record.Trip.ArriveAt
						}
						commits = append(commits, taskman.PreparedTaskCommit{
							Report: rep,
							Commit: func(_ taskman.TaskLease) (*taskman.TaskCommitReport, error) {
								if mv.Record != nil {
									if mv.Record.Trip != nil {
										_ = s.store.SetAgentJSON(tc.AgentID, "location", *mv.Record)
										arrAt := mv.Record.Trip.ArriveAt
										s.scheduleTripArrival(tc.AgentID, &arrAt)
										s.onLocationMoved(tc.AgentID, *mv.Record, oldPlace, tr.AtMS)
										s.world.Broadcast("travel", []string{tc.AgentID}, map[string]any{
											"from": oldPlace, "to": mv.Record.Trip.To, "arriveAt": mv.Record.Trip.ArriveAt,
										})
									} else if mv.Record.PlaceID != "" {
										savedRec := *mv.Record
										// Match location/register.ts:1032-1036: preserve Noticed when staying at the same place.
										if oldPlace != "" && oldPlace == savedRec.PlaceID && len(locRec.Noticed) > 0 {
											savedRec.Noticed = append([]string(nil), locRec.Noticed...)
										}
										_ = s.store.SetAgentJSON(tc.AgentID, "location", savedRec)
										s.scheduleTripArrival(tc.AgentID, nil)
										_ = s.store.MoveCharacter(tc.AgentID, savedRec.PlaceID)
										if oldPlace != savedRec.PlaceID {
											s.onLocationMoved(tc.AgentID, savedRec, oldPlace, tr.AtMS)
											s.world.Broadcast("move", []string{tc.AgentID}, map[string]any{"location": savedRec.PlaceID})
										}
									}
								}
								return &rep, nil
							},
						})
					}
				}
				// Extension 2: Desires (`ParseAfterwards` validation in prepare + `AnchorAt`/`StartEffects` commit).
				desireTargets, err := desires.ParseAfterwards(s.pluginDesiresConfig(), args["afterwards"])
				if err != nil {
					return nil, err
				}
				commits = append(commits, taskman.PreparedTaskCommit{
					Commit: func(lease taskman.TaskLease) (*taskman.TaskCommitReport, error) {
						s.applyTaskDesireTargets(tc.AgentID, lease.ID, lease.EndAtMS(), tr.AtMS, desireTargets)
						return nil, nil
					},
				})
				// Extension 3: State/outfit `changes` filtered via `stats.OwnChanges` (`stats/register.ts:284-303`) + SSE broadcast.
				if chRaw, ok := args["changes"].(map[string]any); ok && len(chRaw) > 0 {
					commits = append(commits, taskman.PreparedTaskCommit{
						Commit: func(_ taskman.TaskLease) (*taskman.TaskCommitReport, error) {
							var stRec stats.FullRecord
							_ = s.store.GetAgentJSON(tc.AgentID, "stats", &stRec)
							applied := stats.OwnChanges(s.statsCatalogFor(tc.AgentID), &stRec, chRaw)
							if len(applied) == 0 {
								return nil, nil
							}
							for _, ch := range applied {
								stRec = stats.WithEntry(&stRec, stats.StatTarget{Name: ch.Stat.Name}, &stats.StatEntry{
									Value: ch.Value, At: tr.AtMS, By: "character",
								})
							}
							_ = s.store.SetAgentJSON(tc.AgentID, "stats", stRec)
							s.world.Broadcast("stats", []string{tc.AgentID}, map[string]any{"characterId": tc.AgentID, "record": stRec})
							return nil, nil
						},
					})
				}
				// Extension 4: Bedtime sleep consolidation (`memory/sleep.ts` taskExtension)
				// opens a Night & returns touched pages + reviewed states in Aside.
				if sleepAside, sleepCommit := s.ensureSleepService().PrepareSleepTask(tc.AgentID, tr.AtMS, tr.Task.EndAtMS(), string(tr.Task.Type), tr.Task.Duration); sleepCommit != nil {
					commits = append(commits, taskman.PreparedTaskCommit{
						Report: taskman.TaskCommitReport{Aside: sleepAside},
						Commit: func(_ taskman.TaskLease) (*taskman.TaskCommitReport, error) {
							sleepCommit()
							return nil, nil
						},
					})
				}
				return commits, nil
			}))
			if !res.Success {
				return "", fmt.Errorf("%s", res.Message)
			}
			// Extension 4: Sleep room (`limiter.RoomForSleep`) when starting a sleeping task.
			if cat == taskman.CatSleeping && s.limiter != nil {
				s.limiter.RoomForSleep(tc.AgentID)
			}
			s.initTaskWakes()
			endAt := res.Task.EndAtMS()
			s.taskWakes.Set(tc.AgentID, &endAt)
			var active taskman.ActiveTask
			_ = s.store.GetAgentJSON(tc.AgentID, "task", &active)
			payload := map[string]any{"id": tc.AgentID, "taskId": res.Task.ID, "task": active}
			for k, v := range res.Payload {
				payload[k] = v
			}
			payload["seq"] = journalSeq(res.SimTime, "task.started", []string{tc.AgentID}, payload)
			s.world.Broadcast("task.started", []string{tc.AgentID}, payload)
			s.world.Broadcast("status", []string{tc.AgentID}, map[string]any{"id": tc.AgentID, "task": active})
			if res.Aside != "" {
				return res.Message + "\n\n" + res.Aside, nil
			}
			return res.Message, nil
		},
		WikiLint: func(_ context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			agent, _ := args["agent"].(string)
			findings := s.lintWiki(strings.TrimSpace(agent))
			b, _ := json.Marshal(map[string]any{"count": len(findings), "findings": findings})
			return string(b), nil
		},
		WorldAudit: func(_ context.Context, _ runtime.ToolContext, _ map[string]any) (string, error) {
			chars, _ := s.store.ListCharacters()
			agentIDs := make([]string, 0, len(chars))
			for _, c := range chars {
				agentIDs = append(agentIDs, c.ID)
			}
			mi := s.ensureFullMemoryIndex()
			var wm *memory.WorldModel
			personalFn := func(string) map[string]markdown.Page { return nil }
			if mi != nil {
				wm = mi.World()
				personalFn = mi.Personal
			} else {
				wm = s.buildWorldModelFromWiki()
			}
			meta := s.loadWorldMeta()
			audit := memory.AuditWorld(wm, agentIDs, personalFn, meta.SystemAgent)
			b, _ := json.Marshal(audit)
			return string(b), nil
		},
		WorldUpdate: func(ctx context.Context, _ runtime.ToolContext, args map[string]any) (string, error) {
			return s.handleWorldUpdateTool(ctx, args)
		},
	})

	// Unify autonomous RunLoop turns with perception gating + 15-hook / 21-tool runtime pipeline.
	if s.engine != nil {
		s.engine.SetTurnRunner(func(ctx context.Context, c store.Character, nearby []store.Character, simMS int64) {
			bURL, key, mdl := s.loadLLMConfig("")
			if bURL == "" || mdl == "" {
				return
			}
			cid := "huddle:" + c.Location
			if c.Location == "" {
				cid = "direct:" + c.ID
			}
			prompt := "Look around your current scene and take a natural action or speak briefly if appropriate."
			grp := len(nearby) > 1
			if s.perception != nil {
				sk := s.canonicalSendSessionKey(c.ID, cid)
				item := perception.PendingItem{
					ID:         fmt.Sprintf("auto:%s:%d", c.ID, simMS),
					SessionKey: sk,
					Sender:     "clock",
					Text:       prompt,
					Timestamp:  simMS,
					Idle:       true,
				}
				s.perception.Receive(c.ID, item)
				if hold, _ := s.perception.HoldBack(c.ID, sk); hold {
					s.perception.RecordIgnored(c.ID, "deferred", []perception.PendingItem{item}, cid)
					return
				}
				verdict := s.decideIncoming(ctx, c.ID, cid, "clock", "clock", prompt, simMS, grp, false)
				if verdict.Choice == "IGNORE" || verdict.Choice == "DEFER" {
					out := "ignored"
					if verdict.Choice == "DEFER" {
						out = "deferred"
						s.perception.Deadline(c.ID, "auto-defer", time.UnixMilli(simMS+int64(verdict.DeferMinutes)*60_000).UTC().Format(time.RFC3339), prompt)
					}
					s.perception.RecordIgnored(c.ID, out, []perception.PendingItem{item}, cid)
					return
				}
				s.perception.ConsumePending(c.ID)
			}
			reqID := fmt.Sprintf("auto-%s-%d", c.ID, time.Now().UnixNano())
			s.runCharacterTurn(cid, c.ID, reqID, prompt, bURL, key, mdl, simMS, grp, false)
		})
	}

	// Owner-authenticated diagnostics route showing live hooks, services, RPC, and 21 plugin tools.
	mux.HandleFunc("GET /api/runtime", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, rt.Snapshot())
	})
	// Pure-Go port of Kivotos shared/schale/duty.mjs.
	mux.HandleFunc("GET /api/schale/duty", func(w http.ResponseWriter, _ *http.Request) {
		if s.wikiDir == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "world wiki not configured"})
			return
		}
		worldDir := filepath.Dir(filepath.Dir(s.wikiDir))
		speed := 0.0
		if s.clk != nil {
			speed = s.clk.Now().Speed
		} else {
			running, sp, _ := s.world.State()
			if running {
				speed = sp
			}
		}
		st, ok := schale.CurrentStatus(worldDir, s.currentSimMS(), speed)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "schale roster not found"})
			return
		}
		writeJSON(w, http.StatusOK, st)
	})
	mux.HandleFunc("GET /api/schale/schedule", func(w http.ResponseWriter, _ *http.Request) {
		if s.wikiDir == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "world wiki not configured"})
			return
		}
		worldDir := filepath.Dir(filepath.Dir(s.wikiDir))
		speed := 0.0
		if s.clk != nil {
			speed = s.clk.Now().Speed
		}
		txt, ok := schale.FormatCommandOutput(worldDir, s.currentSimMS(), speed)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "schale roster not found"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"text": txt})
	})
	mux.HandleFunc("POST /api/schale/announce", func(w http.ResponseWriter, r *http.Request) {
		if s.wikiDir == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "world wiki not configured"})
			return
		}
		var body struct {
			Today  string `json:"today"`
			DryRun bool   `json:"dryRun"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Today == "" {
			body.Today = time.UnixMilli(s.currentSimMS()).UTC().Format("2006-01-02")
		}
		worldDir := filepath.Dir(filepath.Dir(s.wikiDir))
		res, err := schale.Announce(schale.AnnounceOptions{
			WorldDir: worldDir,
			Today:    body.Today,
			DryRun:   body.DryRun,
		})
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
	// Precomputed read-only vector store stats (`shared/memory-vectors.sqlite`).
	mux.HandleFunc("GET /api/vectors/stats", func(w http.ResponseWriter, _ *http.Request) {
		if s.vecStore == nil {
			writeJSON(w, http.StatusOK, map[string]any{"total": 0, "models": []any{}})
			return
		}
		models, _ := s.vecStore.Models()
		writeJSON(w, http.StatusOK, map[string]any{"total": s.vecStore.TotalCount(), "models": models})
	})
}

func (s *Server) currentSimMS() int64 {
	if s.clk != nil {
		return s.clk.Time()
	}
	_, _, simSec := s.world.State()
	return int64(simSec * 1000)
}

func normalizeTaskCategory(raw string) taskman.TaskCategory {
	k := strings.ToLower(strings.TrimSpace(raw))
	k = strings.ReplaceAll(k, "_", " ")
	k = strings.ReplaceAll(k, "-", " ")
	switch k {
	case "sleeping", "sleep", "rest", "resting", "nap", "napping", "bed", "bedtime":
		return taskman.CatSleeping
	case "traveling", "travelling", "travel", "walk", "walking", "commute", "commuting", "heading", "moving", "transit":
		return taskman.CatTraveling
	case "eating", "eat", "meal", "snack", "snacking", "dining", "lunch", "dinner", "breakfast", "drinking", "tea", "coffee":
		return taskman.CatEating
	case "studying", "study", "reading", "read", "homework", "class", "lecture", "research", "reviewing":
		return taskman.CatStudying
	case "working", "work", "tending", "duty", "patrol", "shift", "cleaning", "clean", "chores", "errand", "paperwork", "training", "practice":
		return taskman.CatWorking
	case "socializing", "socialising", "social", "chat", "chatting", "talking", "talk", "hanging out", "visiting", "meeting", "conversing":
		return taskman.CatSocializing
	case "having fun", "fun", "relax", "relaxing", "chill", "chilling", "baking", "bake", "cooking", "playing", "play", "gaming", "game", "hobby", "leisure", "drawing", "shopping":
		return taskman.CatHavingFun
	case "miscellaneous", "misc", "other":
		return taskman.CatMisc
	default:
		return taskman.CatMisc
	}
}

func (s *Server) applyTaskDesireEffects(agentID, taskID string, endAtMS, simMS int64, raw any) {
	cfg := s.pluginDesiresConfig()
	targets, err := desires.ParseAfterwards(cfg, raw)
	if err != nil {
		targets = map[string]string{}
	}
	s.applyTaskDesireTargets(agentID, taskID, endAtMS, simMS, targets)
}

func (s *Server) applyTaskDesireTargets(agentID, taskID string, endAtMS, simMS int64, targets map[string]string) {
	if s.store == nil || agentID == "" {
		return
	}
	cfg := s.pluginDesiresConfig()
	var existing desires.DesireRecord
	var ptr *desires.DesireRecord
	if s.store.GetAgentJSON(agentID, "desires", &existing) && existing.AnchorAt > 0 {
		ptr = &existing
	}
	anchored := desires.AnchorAt(cfg, ptr, simMS)
	updated := desires.StartEffects(cfg, anchored, desires.TaskRef{
		ID: taskID, Until: endAtMS,
	}, targets)
	_ = s.store.SetAgentJSON(agentID, "desires", updated)
	if s.world != nil {
		s.world.Broadcast("desires", []string{agentID}, map[string]any{
			"characterId": agentID,
			"record":      updated,
		})
	}
}

func (s *Server) taskExecContext(agentID string, simMS int64, prepare func(taskman.TaskTransition) ([]taskman.PreparedTaskCommit, error)) taskman.ToolExecContext {
	return taskman.ToolExecContext{
		AgentID: agentID,
		Lookup: func(id string) *taskman.TaskLease {
			var t taskman.ActiveTask
			if !s.store.GetAgentJSON(id, "task", &t) || t.ID == "" {
				return nil
			}
			return &taskman.TaskLease{
				ID:          t.ID,
				Type:        t.Type,
				Description: t.Description,
				StartedAt:   time.UnixMilli(t.StartedAtMS).UTC().Format(time.RFC3339Nano),
				EndAt:       time.UnixMilli(t.EndAtMS).UTC().Format(time.RFC3339Nano),
				Duration:    float64(t.DurationMin),
			}
		},
		Save: func(id string, lease taskman.TaskLease) error {
			dur := int(lease.Duration + 0.5)
			if dur < 1 {
				dur = 1
			}
			return s.store.SetAgentJSON(id, "task", taskman.ActiveTask{
				ID:          lease.ID,
				Type:        lease.Type,
				Description: lease.Description,
				StartedAtMS: lease.StartedAtMS(),
				EndAtMS:     lease.EndAtMS(),
				DurationMin: dur,
			})
		},
		SimTime: func() int64 {
			if simMS > 0 {
				return simMS
			}
			return s.currentSimMS()
		},
		MinDuration: s.simulationSettings().Effective().MinActivityMinutes,
		Prepare:     prepare,
		Company: func(fromMS, toMS int64) string {
			if s.msgSvc == nil {
				return ""
			}
			return messaging.FormatCompany(s.msgSvc.Company(agentID, fromMS, toMS))
		},
		Notes: func(taskID string) []taskman.TurnNote {
			return taskman.NotesOf(s.store, agentID, taskID)
		},
		AppendEntry: func(message string, timestampMS int64, kind string, payload map[string]any) error {
			s.appendTaskLedger(agentID, message, timestampMS, kind, payload)
			return nil
		},
	}
}

// runSleepConsolidation synthesizes real reflections & a diary entry using the configured LLM.
func (s *Server) runSleepConsolidation(ctx context.Context, agentID string, simMS int64) (memory.SleepRun, error) {
	mems, _ := s.store.SearchMemories(agentID, "", 20)
	// Backup before consolidating so memory_restore can undo.
	if len(mems) > 0 {
		_ = s.store.SetAgentJSON(agentID, "memory_backup", mems)
	}
	var sb strings.Builder
	for _, m := range mems {
		fmt.Fprintf(&sb, "- [memory:%s] %s\n", m.Topic, m.Content)
	}
	if s.ledger != nil {
		if entries := s.ledger.ReadRows(agentID, "tasks", 0, 6); len(entries) > 0 {
			for _, e := range entries {
				if txt := strings.TrimSpace(e.Text); txt != "" {
					fmt.Fprintf(&sb, "- [activity] %s\n", txt)
				}
			}
		}
	}
	if s.msgSvc != nil {
		chats := s.msgSvc.ListChats(agentID, "")
		if len(chats) > 3 {
			chats = chats[:3]
		}
		for _, ch := range chats {
			chatID := strings.TrimPrefix(ch.SessionKey, "chat:")
			if _, after, ok := strings.Cut(ch.SessionKey, ":chat:"); ok && after != "" {
				chatID = after
			}
			hist := s.msgSvc.ObserveChatHistory(chatID, nil, 5)
			for _, lm := range hist.Messages {
				if txt := strings.TrimSpace(lm.Text); txt != "" {
					fmt.Fprintf(&sb, "- [chat:%s] %s: %s\n", chatID, s.actorName(lm.SenderID), txt)
				}
			}
		}
	}
	var refs []memory.Reflection
	diary := ""
	baseURL, apiKey, model := s.loadLLMConfig("")
	if s.llm != nil && baseURL != "" && model != "" && sb.Len() > 0 {
		prompt := "Summarize today's activities, memories, and recent chats for " + s.actorName(agentID) +
			" into compact JSON: {\"diary\":\"1-2 sentence diary entry\",\"reflections\":[{\"about\":\"person or topic\",\"summary\":\"brief takeaway\",\"add\":\"concrete fact to remember\",\"dream\":\"optional dream\"}]}\n\n" + sb.String()
		if raw, err := s.llm.ChatCompletion(ctx, baseURL, apiKey, model, []providers.ChatMessage{
			{Role: "system", Content: "Return ONLY valid JSON matching the requested schema."},
			{Role: "user", Content: prompt},
		}, 400); err == nil {
			cleaned := strings.TrimSpace(raw)
			cleaned = strings.TrimPrefix(cleaned, "```json")
			cleaned = strings.TrimPrefix(cleaned, "```")
			cleaned = strings.TrimSuffix(cleaned, "```")
			var parsed struct {
				Diary       string `json:"diary"`
				Reflections []struct {
					About   string `json:"about"`
					Topic   string `json:"topic"`
					Summary string `json:"summary"`
					Add     string `json:"add"`
					Content string `json:"content"`
					Dream   string `json:"dream"`
				} `json:"reflections"`
			}
			if json.Unmarshal([]byte(strings.TrimSpace(cleaned)), &parsed) == nil {
				diary = strings.TrimSpace(parsed.Diary)
				for _, r := range parsed.Reflections {
					about := strings.TrimSpace(r.About)
					if about == "" {
						about = strings.TrimSpace(r.Topic)
					}
					add := strings.TrimSpace(r.Add)
					if add == "" {
						add = strings.TrimSpace(r.Content)
					}
					summary := strings.TrimSpace(r.Summary)
					dream := strings.TrimSpace(r.Dream)
					if about == "" && summary == "" && add == "" && dream == "" {
						continue
					}
					refs = append(refs, memory.Reflection{
						About:   about,
						Summary: summary,
						Add:     add,
						Dream:   dream,
					})
				}
			}
		}
	}
	run, err := memory.ConsolidateSleep(s.store, agentID, simMS, refs, diary)
	if err != nil {
		return run, err
	}
	// Persist diary to personal MEMORY.md and reindex the FULL MEMORY.md file in FTS5
	// (never overwrite full memory index with 1 diary sentence, and never leak diary into DM chat).
	if diary != "" {
		if ws := s.safeWorkspaceDir(agentID); ws != "" {
			p := filepath.Join(ws, "MEMORY.md")
			entry := fmt.Sprintf("\n- [%s] %s\n", contextengine.FormatSimTime(simMS), diary)
			fullText := entry
			if existing, err := os.ReadFile(p); err == nil {
				full := append(existing, []byte(entry)...)
				_ = os.WriteFile(p, full, 0o644)
				fullText = string(full)
				recorder.NoteWrite(p, fullText)
			} else if os.IsNotExist(err) {
				_ = os.MkdirAll(filepath.Dir(p), 0o755)
				_ = os.WriteFile(p, []byte(entry), 0o644)
				fullText = entry
				recorder.NoteWrite(p, fullText)
			}
			if s.memIndex != nil {
				pg := markdown.ParsePage(fullText, "MEMORY.md")
				pg.ID = "memory"
				pg.Name = s.actorName(agentID) + " Memory"
				_ = s.memIndex.UpsertPage("agent:"+agentID, pg)
			}
		}
	}
	return run, nil
}
