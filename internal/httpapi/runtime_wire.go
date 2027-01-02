package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/machine"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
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
		var sks []string
		if s.perception != nil && agentID != "" {
			_, sks = s.perception.RunInput(agentID)
		}
		p := recorder.PurposeOf(sks)
		if runID != "" {
			recPurposeMu.Lock()
			recPurposes[runID] = p
			recPurposeMu.Unlock()
		}
		return p
	}
	rt.Bus.On(runtime.HookBeforeAgentRun, func(_ context.Context, ev *runtime.HookEvent) error {
		// Match perception/register.ts:336-349: exempt cron jobs; enforce exact agent:<id>:brain matching ev.AgentID.
		if trig, _ := ev.Meta["trigger"].(string); trig == "cron" {
			return nil
		}
		if jid, _ := ev.Meta["jobId"].(string); jid != "" {
			return nil
		}
		sk, _ := ev.Meta["sessionKey"].(string)
		parts := strings.SplitN(sk, ":", 3)
		if len(parts) != 3 || parts[0] != "agent" || parts[2] != "brain" || (ev.AgentID != "" && parts[1] != ev.AgentID) {
			ev.Cancel = true
			ev.Reason = "Kazusa character turns require agent:<id>:brain"
			return nil
		}
		if s.perception != nil {
			s.perception.Started(ev.AgentID, ev.RunID)
		}
		if ev.AgentID != "" {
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
		if sk, _ := ev.Meta["sessionKey"].(string); sk != "" {
			parts := strings.SplitN(sk, ":", 3)
			if len(parts) != 3 || parts[0] != "agent" || parts[2] != "brain" {
				return nil
			}
		}
		prov, mdl, err := s.resolveCharacterModel(ctx, ev.AgentID)
		if err != nil {
			ev.Cancel = true
			ev.Reason = err.Error()
			return err
		}
		if prov != "" {
			ev.Provider = prov
		}
		if mdl != "" {
			ev.Model = mdl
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
		var parsedArgs map[string]any
		if ev.ToolArgs != "" {
			_ = json.Unmarshal([]byte(ev.ToolArgs), &parsedArgs)
		}
		if parsedArgs == nil {
			parsedArgs = map[string]any{}
		}
		if fileTools[ev.ToolName] {
			root := s.worldRootDir()
			if root == "" {
				root = s.wikiDir
			}
			cwd := s.safeWorkspaceDir(ev.AgentID)
			if cwd == "" {
				cwd = root
			}
			if ref := reposearch.Refusal(ev.ToolName, parsedArgs, cwd, root); ref != nil {
				reason := ref.Result
				if txt, ok, err := s.skillTextLoader(ev.AgentID).Maybe("kazusa-results#"+ref.Result, map[string]any{"path": ref.Path}); err == nil && ok && strings.TrimSpace(txt) != "" {
					reason = strings.TrimSpace(txt)
				}
				ev.Cancel = true
				ev.Reason = reason
				return nil
			}
		}
		callID := ""
		if v, ok := ev.Meta["toolCallId"].(string); ok {
			callID = v
		}
		// Matches perception/run-limits.ts + core/turn.ts: check context-full FIRST before consuming
		// lookup or activity budgets, then lookup-limit (MaxLookups=2) & one activity choice per turn.
		resolveResultProse := func(key string, vars map[string]any) string {
			if txt, ok, err := s.skillTextLoader(ev.AgentID).Maybe("kazusa-results#"+key, vars); err == nil && ok && strings.TrimSpace(txt) != "" {
				return strings.TrimSpace(txt)
			}
			return key
		}
		if s.limiter != nil && ev.RunID != "" && s.limiter.CheckContextFull(ev.RunID, ev.ToolName) {
			ev.Cancel = true
			ev.Reason = resolveResultProse("context-full", nil)
			return nil
		}
		sk, _ := ev.Meta["sessionKey"].(string)
		isBrainSession := sk == "" || sk == "agent:"+ev.AgentID+":brain"
		if s.turns != nil && ev.AgentID != "" {
			if core.LookupNames[ev.ToolName] {
				turn := s.turns.TurnOf(ev.AgentID)
				if turn.Lookups[ev.ToolName] >= core.MaxLookups {
					ev.Cancel = true
					ev.Reason = resolveResultProse("lookup-limit", nil)
					return nil
				}
				turn.Lookups[ev.ToolName]++
			}
			if isBrainSession && activityToolNames[ev.ToolName] && !s.turns.ChooseActivity(ev.AgentID, callID) {
				ev.Cancel = true
				ev.Reason = resolveResultProse("second-activity", map[string]any{
					"now": contextengine.FormatClock(ev.SimTimeMS, ev.SimTimeMS),
				})
				return nil
			}
		}
		if s.limiter != nil && ev.RunID != "" {
			actStr, _ := parsedArgs["action"].(string)
			isLeave := ev.ToolName == "manage_chat" && actStr == "leave"
			if ok, why := s.limiter.CheckToolCall(ev.RunID, ev.ToolName, callID, isLeave); !ok {
				ev.Cancel = true
				ev.Reason = resolveResultProse(why, nil)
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
		// Matches recorder/register.ts:240-280 & messaging.ts:3020-3050:
		// only speech deliveries with messageIds go to replies.jsonl, with replyTo=heard & optional lastRead.
		if s.rec != nil && s.rec.Enabled() && ev.Err == nil && (ev.ToolName == "speak" || ev.ToolName == "send_message") {
			replySK, _ := ev.Meta["replySessionKey"].(string)
			msgIDs, _ := ev.Meta["messageIds"].([]string)
			if len(msgIDs) > 0 && replySK != "" {
				var keys []string
				seenKey := map[string]bool{}
				addKey := func(k string) {
					if k != "" && !seenKey[k] {
						seenKey[k] = true
						keys = append(keys, k)
					}
				}
				if s.perception != nil && ev.AgentID != "" {
					runKeys, _ := s.perception.RunInput(ev.AgentID)
					for _, k := range runKeys {
						addKey(k)
					}
				}
				if extraKeys, ok := ev.Meta["turnKeys"].([]string); ok {
					for _, k := range extraKeys {
						addKey(k)
					}
				}
				heard := []string{}
				lastRead := ""
				if s.msgSvc != nil && ev.AgentID != "" {
					if h, lr := s.msgSvc.Answering(ev.AgentID, replySK, keys); len(h) > 0 || lr != "" {
						if h != nil {
							heard = h
						}
						lastRead = lr
					}
				}
				replyEntry := map[string]any{
					"simTime":    ev.SimTimeMS,
					"agentId":    ev.AgentID,
					"runId":      ev.RunID,
					"sessionKey": replySK,
					"messageIds": msgIDs,
					"replyTo":    heard,
				}
				if lastRead != "" {
					replyEntry["lastRead"] = lastRead
				}
				s.rec.RecordReply(replyEntry)
			}
		}
		if s.traces != nil {
			callID := ""
			if v, ok := ev.Meta["toolCallId"].(string); ok && v != "" {
				callID = v
			} else {
				callID = fmt.Sprintf("tool-%s-%d", ev.ToolName, ev.SimTimeMS)
			}
			resText := ev.ToolOut
			if ev.Err != nil {
				resText = ev.Err.Error()
			}
			prov, _ := ev.Meta["provider"].(string)
			mdl, _ := ev.Meta["model"].(string)
			s.traces.Add(perception.BrainTrace{
				AgentID:   ev.AgentID,
				RunID:     ev.RunID,
				SimTimeMS: ev.SimTimeMS,
				Choice:    "TOOL:" + ev.ToolName,
				Provider:  prov,
				Model:     mdl,
				ToolCalls: []perception.BrainStep{{
					Type:    "tool",
					ID:      callID,
					Name:    ev.ToolName,
					Input:   ev.ToolArgs,
					Result:  resText,
					IsError: ev.Err != nil,
				}},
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
		if s.perception != nil && ev.Err == nil && ev.AgentID != "" {
			s.perception.Thought(ev.AgentID)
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
		// Match perception/register.ts:552-563: claim cron runs silently; enforce exact agent:<id>:brain.
		if trig, _ := ev.Meta["trigger"].(string); trig == "cron" {
			ev.Cancel = true
			return nil
		}
		if jid, _ := ev.Meta["jobId"].(string); jid != "" {
			ev.Cancel = true
			return nil
		}
		sk, _ := ev.Meta["sessionKey"].(string)
		parts := strings.SplitN(sk, ":", 3)
		if len(parts) != 3 || parts[0] != "agent" || parts[2] != "brain" || (ev.AgentID != "" && parts[1] != ev.AgentID) {
			ev.Cancel = true
			return nil
		}
		if s.turns != nil && ev.AgentID != "" {
			s.turns.BeginTurn(ev.AgentID)
		}
		if s.perception != nil && ev.AgentID != "" {
			s.perception.Attending(ev.AgentID, ev.Prompt)
		}
		return nil
	})
	rt.Bus.On(runtime.HookBeforeDispatch, func(_ context.Context, ev *runtime.HookEvent) error {
		// Match perception/register.ts:270-322: reject empty self-loops on chat: sessions only, and route into perception.Receive.
		sk, _ := ev.Meta["sessionKey"].(string)
		if strings.TrimSpace(ev.Prompt) == "" {
			if sk == "" || strings.Contains(sk, ":chat:") {
				ev.Cancel = true
				ev.Reason = "empty dispatch input"
			}
			return nil
		}
		if sk != "" && s.perception != nil {
			parts := strings.SplitN(sk, ":", 3)
			if len(parts) == 3 && parts[0] == "agent" && strings.HasPrefix(parts[2], "chat:") {
				agentID := parts[1]
				sender, _ := ev.Meta["senderId"].(string)
				if sender == "" || sender == "unknown" || sender == "user" {
					if strings.HasPrefix(parts[2], "chat:direct:") {
						if peer := strings.TrimPrefix(parts[2], "chat:direct:"); peer != "" {
							sender = peer
						}
					} else if meta := s.loadWorldMeta(); meta.UserID != "" {
						sender = meta.UserID
					}
				}
				if sender == "" {
					sender = "unknown"
				}
				if sender == agentID {
					ev.Cancel = true
					return nil
				}
				srcID, _ := ev.Meta["messageId"].(string)
				if srcID == "" {
					srcID = ev.RunID
				}
				s.perception.Receive(agentID, perception.PendingItem{
					ID:         srcID,
					SessionKey: sk,
					Sender:     sender,
					Text:       ev.Prompt,
					Timestamp:  ev.SimTimeMS,
				})
				ev.Cancel = true
			}
		}
		return nil
	})
	rt.Bus.On(runtime.HookAgentEnd, func(_ context.Context, ev *runtime.HookEvent) error {
		if ev.RunID != "" {
			recPurposeMu.Lock()
			delete(recPurposes, ev.RunID)
			recPurposeMu.Unlock()
		}
		stoppedOnPurpose := ev.Cancel
		failed := ev.Err != nil && !stoppedOnPurpose
		sk, _ := ev.Meta["sessionKey"].(string)
		isBrainSession := sk == "" || sk == "agent:"+ev.AgentID+":brain"
		if s.perception != nil {
			// Match perception/register.ts:472-516: end run & record outcome ONCE per run (never per model call).
			s.perception.Ended(ev.AgentID, ev.RunID, ev.Cancel || ev.Err != nil)
			errMsg := ""
			if failed {
				errMsg = ev.Err.Error()
			}
			s.perception.NoteRunOutcomeWithProfiles(ev.AgentID, ev.RunID, !failed, errMsg, ev.Provider, s.providerPause().Snapshot(), time.Now().UnixMilli())
		}
		steps, _ := ev.Meta["brainSteps"].([]perception.BrainStep)
		thinking, _ := ev.Meta["thinking"].(string)
		if ev.AgentID != "" {
			// Persist or clear closing call with real toolResult rows so `acted` matches (`perception/closings.ts`).
			if ev.RunID != "" {
				if !ev.Cancel && ev.Err == nil && (strings.TrimSpace(ev.Reply) != "" || len(steps) > 0) {
					nowWall := time.Now().UnixMilli()
					rows := make([]perception.TranscriptRow, 0, 2+len(steps)*2)
					rows = append(rows, perception.TranscriptRow{
						EntryID: ev.RunID + ":u", Role: "user", Content: ev.Prompt, TS: ev.SimTimeMS, RunID: ev.RunID,
					})
					if len(steps) > 0 {
						blocks := make([]map[string]any, 0, len(steps)+1)
						if strings.TrimSpace(thinking) != "" {
							blocks = append(blocks, map[string]any{"type": "thinking", "thinking": thinking})
						}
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
						var content any = ev.Reply
						if len(steps) == 0 && strings.TrimSpace(thinking) != "" {
							content = []map[string]any{
								{"type": "thinking", "thinking": thinking},
								{"type": "text", "text": ev.Reply},
							}
						}
						rows = append(rows, perception.TranscriptRow{
							EntryID: ev.RunID + ":a", Role: "assistant", Content: content, TS: nowWall, RunID: ev.RunID, Prov: ev.Provider, Model: ev.Model,
						})
					}
					s.closingsStore().Record(ev.AgentID, ev.RunID, perception.ClosingCall(ev.RunID, rows))
				} else {
					s.closingsStore().Record(ev.AgentID, ev.RunID, nil)
				}
			}
			s.world.Broadcast("status", []string{ev.AgentID}, map[string]any{"id": ev.AgentID})
		}
		if isBrainSession && ev.Err == nil && !stoppedOnPurpose {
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
		skEnd, _ := ev.Meta["sessionKey"].(string)
		if ev.Err == nil && ev.AgentID != "" && (skEnd == "" || strings.HasSuffix(skEnd, ":brain")) {
			if noteText, ok := taskman.NoteFromClosingText(ev.Reply); ok && !taskman.EndedOnUnsaidSpeech(ev.Reply) {
				var curTask taskman.ActiveTask
				if s.store.GetAgentJSON(ev.AgentID, "task", &curTask) && curTask.ID != "" {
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
		// Match perception/register.ts:487,518-532: ALWAYS consume continue_work on agent_end,
		// and only re-queue when the run finished cleanly (never leave stale continuation armed).
		if s.cont != nil {
			note, ok := s.cont.Take(ev.AgentID)
			if ok && !failed && !stoppedOnPurpose && strings.TrimSpace(note) != "" {
				agentID := ev.AgentID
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
							Resume:     true,
						})
						_ = s.perception.Drain(agentID)
					}
				}()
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
		return nil
	})

	// --- Wire all 6 background services ---
	rt.RegisterService("kazusa-first-play", func(ctx context.Context) error {
		if ms.Read()["firstPlay"] == "" && s.clk != nil && s.clk.HasRun() {
			ms.Reach("firstPlay")
		}
		<-ctx.Done()
		return nil
	})
	rt.RegisterService("kazusa-welcome", func(ctx context.Context) error {
		// Match messaging/welcome.ts:20-72: send welcome messages once only when the operator
		// has no chats yet, and reach the "welcome" milestone ONLY if actually delivered.
		if ms.Read()["welcome"] == "" && s.store != nil && s.msgSvc != nil {
			meta := s.loadWorldMeta()
			var nonEmpty []string
			for _, line := range meta.Welcome {
				if t := strings.TrimSpace(line); t != "" {
					nonEmpty = append(nonEmpty, t)
				}
			}
			var welcomed bool
			if len(nonEmpty) > 0 && (!s.store.GetWorldJSON("welcome_sent", &welcomed) || !welcomed) {
				sysID := meta.SystemAgent
				if sysID == "" {
					sysID = s.consoleIDs().Member
				}
				userID := meta.UserID
				if userID == "" {
					userID = "user:sensei"
				}
				if sysID != "" && len(s.msgSvc.ListChats(userID, "")) == 0 {
					bubbles := make([]messaging.SpeechBubble, len(nonEmpty))
					for i, line := range nonEmpty {
						bubbles[i] = messaging.SpeechBubble{Text: line}
					}
					sk := fmt.Sprintf("agent:%s:chat:direct:%s", sysID, userID)
					roster := s.castRosterMap()
					// Match messaging/welcome.ts:65: roster includes the console/system agent.
					roster[sysID] = true
					if _, err := s.msgSvc.Speak(ctx, sysID, s.actorName(sysID), messaging.SpeechParams{
						RequestID:  "welcome",
						SessionKey: sk,
						Aloud:      false,
						Messages:   bubbles,
					}, roster, true); err == nil {
						_ = s.store.SetWorldJSON("welcome_sent", true)
						ms.Reach("welcome")
					} else {
						log.Printf("[kazusa-welcome] welcome message failed: %v", err)
					}
				}
			}
		}
		<-ctx.Done()
		return nil
	})
	rt.RegisterService("kazusa-machine", func(ctx context.Context) error {
		// Match machine/register.ts:24-38: sample container CPU/memory/storage every 30s.
		mw := s.machineWatch()
		mw.Add(time.Now().UnixMilli(), machine.ReadMachine(s.cfg.DataDir, ""))
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				mw.Add(time.Now().UnixMilli(), machine.ReadMachine(s.cfg.DataDir, ""))
			}
		}
	})
	rt.RegisterService("kazusa-supervisor", func(ctx context.Context) error {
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
		sp, ok := params["speed"].(float64)
		if !ok || math.IsNaN(sp) || math.IsInf(sp, 0) || sp < 0 {
			return nil, fmt.Errorf("INVALID_ARGUMENT: speed must be a non-negative finite number")
		}
		if s.clk == nil {
			return nil, fmt.Errorf("clock not initialized")
		}
		return s.clk.SetSpeed(sp)
	})
	rt.RegisterRPC("clock.advance", func(_ context.Context, params map[string]any) (any, error) {
		mins, ok := params["minutes"].(float64)
		if !ok || math.IsNaN(mins) || math.IsInf(mins, 0) || mins <= 0 {
			return nil, fmt.Errorf("INVALID_ARGUMENT: minutes must be a positive finite number")
		}
		if s.clk == nil {
			return nil, fmt.Errorf("clock not initialized")
		}
		return s.clk.Advance(mins)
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
			return nil, fmt.Errorf("INVALID_ARGUMENT: agentId must name a configured character")
		}
		cfg := s.activeDesiresConfig()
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
			return nil, fmt.Errorf("INVALID_ARGUMENT: agentId must name a configured character")
		}
		cfg := s.activeDesiresConfig()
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
		if rawDrainVal, hasDrain := params["drain"]; hasDrain {
			rawDrain, ok := rawDrainVal.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("INVALID_ARGUMENT: drain must be an object")
			}
			for name, rawVal := range rawDrain {
				if !validDesire[name] {
					return nil, fmt.Errorf("INVALID_ARGUMENT: unknown desire %q", name)
				}
				if rawVal == nil {
					delete(nextDrain, name)
					continue
				}
				rate, ok := rawVal.(float64)
				if !ok || math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
					return nil, fmt.Errorf("INVALID_ARGUMENT: invalid drain rate for %q", name)
				}
				nextDrain[name] = rate
			}
		}
		nextLevels := make(map[string]float64, len(anchored.Levels))
		for k, v := range anchored.Levels {
			nextLevels[k] = v
		}
		if rawLevelsVal, hasLevels := params["levels"]; hasLevels {
			rawLevels, ok := rawLevelsVal.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("INVALID_ARGUMENT: levels must be an object")
			}
			for name, rawVal := range rawLevels {
				if !validDesire[name] {
					return nil, fmt.Errorf("INVALID_ARGUMENT: unknown desire %q", name)
				}
				if rawVal == nil {
					return nil, fmt.Errorf("INVALID_ARGUMENT: invalid level for %q: null is not allowed", name)
				}
				switch v := rawVal.(type) {
				case float64:
					if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 100 {
						return nil, fmt.Errorf("INVALID_ARGUMENT: invalid level for %q: must be 0..100", name)
					}
					nextLevels[name] = v
				case string:
					lvl, ok := desires.LevelOf(cfg, v)
					if !ok {
						return nil, fmt.Errorf("INVALID_ARGUMENT: invalid state %q for %q", v, name)
					}
					nextLevels[name] = lvl
				default:
					return nil, fmt.Errorf("INVALID_ARGUMENT: invalid level type for %q", name)
				}
			}
		}
		rec := desires.DesireRecord{
			AnchorAt: anchored.AnchorAt,
			Levels:   nextLevels,
			Effects:  anchored.Effects,
			Drain:    nextDrain,
		}
		if err := s.writeDesireRecord(id, rec); err != nil {
			return nil, err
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
	activeDesCfg := s.activeDesiresConfig()
	runtime.RegisterAllPluginTools(rt.Tools(), runtime.ToolDeps{
		DesiresConfig: &activeDesCfg,
		ChangeState:   func(_ context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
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
			s.statsMu.Lock()
			var rec stats.FullRecord
			_ = s.store.GetAgentJSON(tc.AgentID, "stats", &rec)
			var ep *stats.StatEntry
			if e, found := stats.EntryOf(&rec, stats.StatTarget{Name: name}); found {
				ep = &e
			}
			cur := stats.StatValue(*targetDef, ep)
			if _, ok := stats.StatMoved(*targetDef, cur, val); !ok {
				s.statsMu.Unlock()
				if targetDef.Kind == "number" && len(targetDef.Bands) > 0 {
					return "", fmt.Errorf(`%s moves a step at a time: give "up" or "down".`, name)
				}
				return "", fmt.Errorf("invalid value %v for %s", val, name)
			}
			applied := stats.OwnChanges(cat, &rec, map[string]any{name: val})
			if len(applied) == 0 {
				s.statsMu.Unlock()
				return fmt.Sprintf("state %s unchanged", name), nil
			}
			for _, ch := range applied {
				rec = stats.WithEntry(&rec, stats.StatTarget{Name: ch.Stat.Name}, &stats.StatEntry{
					Value: ch.Value, At: tc.SimTimeMS, By: "character",
				})
			}
			err := s.store.SetAgentJSON(tc.AgentID, "stats", rec)
			s.statsMu.Unlock()
			if err != nil {
				return "", err
			}
			s.world.Broadcast("stats", []string{tc.AgentID}, map[string]any{"characterId": tc.AgentID, "record": rec})
			return fmt.Sprintf("state %s updated to %s", name, stats.StatStanding(*targetDef, applied[0].Value)), nil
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
				if provider != voices.ElevenLabsID {
					return "", fmt.Errorf("Voice library search requires ElevenLabs as the active voice model.")
				}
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
				cloneCap := false
				switch provider {
				case "speechcpp", "speech-cpp":
					cloneCap = true
					vBase, vKey := s.voiceProviderConfig("speechcpp")
					if vBase != "" {
						if cats, held, rerr := voices.ReadSpeechCpp(ctx, vBase, vKey, nil); rerr == nil {
							for _, m := range cats {
								if m.Name == modelName {
									cloneCap = m.Clone
									if held != nil && held.Name == m.Name {
										cloneCap = held.Clone
									}
									break
								}
							}
						}
					}
				case voices.OpenRPID:
					cloneCap = true
				case voices.ElevenLabsID, "openai", "google":
					cloneCap = false
				}
				if err := voices.RemoveVoice(ws, keptForModel(), cloneCap); err != nil {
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
			// Match taskman/register.ts: block while clock is paused until running (exempt system agent).
			if s.clk != nil && s.clk.Now().Speed <= 0 && !s.isConsoleAgentID(tc.AgentID) {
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
							rep := taskman.TaskCommitReport{Note: mv.Note, Payload: mv.Payload}
							commits = append(commits, taskman.PreparedTaskCommit{
								Report: rep,
								Commit: func(_ taskman.TaskLease) (*taskman.TaskCommitReport, error) {
									_ = s.store.SetAgentJSON(tc.AgentID, "location", recCopy)
									if recCopy.Trip != nil {
										arrAt := recCopy.Trip.ArriveAt
										s.scheduleTripArrival(tc.AgentID, &arrAt)
									} else {
										s.scheduleTripArrival(tc.AgentID, nil)
									}
									return &rep, nil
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
			s.world.Broadcast("journal", []string{tc.AgentID}, map[string]any{
				"event": map[string]any{
					"id":      core.JournalKey(core.JournalIdentity{SimTime: float64(res.SimTime), Kind: "task.delayed", Actors: []string{tc.AgentID}, Payload: payload}),
					"seq":     payload["seq"],
					"simTime": res.SimTime,
					"kind":    "task.delayed",
					"actors":  []string{tc.AgentID},
					"payload": payload,
				},
			})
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
			// Match repo-search/register.ts:89-99: header count + compact `file:line: text` + truncation hint.
			if len(res.Matches) == 0 {
				return fmt.Sprintf("0 matching lines in %d files searched.", res.Files), nil
			}
			lines := make([]string, 0, len(res.Matches)+2)
			lines = append(lines, fmt.Sprintf("%d matching lines in %d files searched.", res.Total, res.Files))
			for _, m := range res.Matches {
				lines = append(lines, fmt.Sprintf("%s:%d: %s", m.File, m.Line, m.Text))
			}
			if res.Total > len(res.Matches) {
				lines = append(lines, fmt.Sprintf("…and %d more; narrow with path or glob.", res.Total-len(res.Matches)))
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
				if _, remChanged, rerr := location.RemovePlacePages(s.wikiDir, wsDirs, remID, "", s.wikiDir, nil); rerr != nil {
					fmt.Fprintf(os.Stderr, "[location] MapRemovePlace RemovePlacePages failed for %s: %v\n", remID, rerr)
					out.Skipped = append(out.Skipped, remID)
				} else {
					out.Changed = append(out.Changed, remChanged...)
				}
			}
			if out.Changed == nil {
				out.Changed = []string{}
			}
			s.invalidateFullMap()
			invalidatePlacesCache()
			s.invalidateFullMemoryIndex()
			// Relocate any characters & update trips off removed places (`location/register.ts:1132-1232`).
			afterWorld, _ := location.LoadWorld(s.wikiDir, nil)
			relocated := []map[string]any{}
			if wf != nil && afterWorld != nil {
				relocated = s.relocateCharactersForWorldChange(location.WorldChange{
					Before: wf,
					After:  afterWorld,
				})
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
				var cancelRename func()
				if s.sharedWorld != nil {
					cancelRename = s.sharedWorld.ExpectRename(from, to)
				}
				changed, err := location.RenamePlacePages(s.wikiDir, s.allWorkspaceDirs(), from, to, s.wikiDir)
				if err != nil {
					if cancelRename != nil {
						cancelRename()
					}
					return "", err
				}
				if s.msgSvc != nil {
					s.msgSvc.RenamePlace(from, to)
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
				fromID := from
				if res, ok := fm.ResolvePlaceFull(from); ok {
					fromID = res.ID
				}
				toID := to
				if res, ok := fm.ResolvePlaceFull(to); ok {
					toID = res.ID
				}
				route, rerr := fm.RouteBetweenFull(fromID, toID)
				if rerr != nil {
					b, _ := json.Marshal(map[string]any{"from": fromID, "to": toID, "reachable": false, "error": rerr.Error()})
					return string(b), nil
				}
				b, _ := json.Marshal(map[string]any{"from": fromID, "to": toID, "reachable": true, "route": route, "summary": location.DescribeTravelRoute(route)})
				return string(b), nil
			}
			if s.worldMap == nil {
				return `{"routes":[]}`, nil
			}
			b, _ := json.Marshal(map[string]any{"from": from, "routes": s.worldMap.RoutesFrom(from)})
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
		RefreshSkills: func(_ context.Context, _ runtime.ToolContext, _ map[string]any) (string, error) {
			b, _ := json.Marshal(s.syncCharacterSkills())
			return string(b), nil
		},
		SetState: func(_ context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			name, _ := args["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				return "", fmt.Errorf("stat name is required")
			}
			targetID, _ := args["characterId"].(string)
			targetID = strings.TrimSpace(targetID)
			toward, _ := args["toward"].(string)
			toward = strings.TrimSpace(toward)
			if targetID == "" && toward == "" {
				targetID = stats.WorldKey
			} else if targetID == "" {
				return "", fmt.Errorf("%s needs who it is on.", name)
			}
			rec, err := s.setStatValueRec(targetID, name, toward, args["value"], "system")
			if err != nil {
				return "", err
			}
			b, _ := json.Marshal(rec)
			return string(b), nil
		},
		StartTask: func(ctx context.Context, tc runtime.ToolContext, args map[string]any) (string, error) {
			if s.clk != nil && s.clk.Now().Speed <= 0 && !s.isConsoleAgentID(tc.AgentID) {
				if err := clock.UntilRunning(ctx, s.clk, 0); err != nil {
					return "", err
				}
			}
			rawKind, _ := args["type"].(string)
			rawKindTrim := strings.TrimSpace(rawKind)
			if rawKindTrim == "" {
				return "", fmt.Errorf("missing required parameter \"type\"")
			}
			allowedCats := s.worldActivityCategories()
			validCat := false
			for _, ac := range allowedCats {
				if ac == rawKindTrim {
					validCat = true
					break
				}
			}
			if !validCat {
				return "", fmt.Errorf("invalid task type %q (expected one of: %s)", rawKindTrim, strings.Join(allowedCats, ", "))
			}
			cat := taskman.TaskCategory(rawKindTrim)
			desc, _ := args["description"].(string)
			if strings.TrimSpace(desc) == "" {
				return "", fmt.Errorf("missing required parameter \"description\"")
			}
			var mins float64
			if mv, ok := args["duration"].(float64); ok {
				mins = mv
			} else if mv, ok := args["minutes"].(float64); ok {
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
				// Extension 1: Location (`location.placeMeant` + `location.PlanStart` + `rememberVisitedPlace` + `recordFamiliarityUse`).
				if fm := s.ensureFullMap(); fm != nil && len(fm.Places) > 0 {
					where, _ := args["where"].(string)
					if strings.TrimSpace(where) == "" {
						return nil, fmt.Errorf("`where` names where this activity happens.")
					}
					var locRec location.LocationRecord
					var locPtr *location.LocationRecord
					oldPlace := ""
					locCfg := s.pluginLocationConfig()
					isTravel := false
					for _, tcName := range locCfg.TravelCategories {
						if tcName == string(cat) {
							isTravel = true
							break
						}
					}
					resolvedWhere, err := s.placeMeant(fm, tc.AgentID, where, tr.AtMS, isTravel)
					if err != nil {
						return nil, err
					}
					if s.store.GetAgentJSON(tc.AgentID, "location", &locRec) && (locRec.PlaceID != "" || locRec.Trip != nil) {
						locPtr = &locRec
						if pos := location.PositionAt(locRec, tr.AtMS); pos.Kind == "at" {
							oldPlace = pos.PlaceID
						}
					} else if c, ok := s.store.GetCharacter(tc.AgentID); ok && c.Location != "" {
						locRec = location.LocationRecord{PlaceID: c.Location, Since: tr.AtMS}
						locPtr = &locRec
						oldPlace = c.Location
					}
					mv, err := location.PlanStart(fm, locPtr, tr.AtMS, location.ActiveTaskInput{
						ID: tr.Task.ID, Type: string(tr.Task.Type), Description: tr.Task.Description, EndAtMS: tr.Task.EndAtMS(),
					}, resolvedWhere, isTravel)
					if err != nil {
						return nil, err
					}
					rep := taskman.TaskCommitReport{Note: mv.Note, Payload: mv.Payload}
					if mv.Record != nil && mv.Record.Trip != nil && isTravel && mv.Record.Trip.ArriveAt > tr.AtMS {
						rep.EndAtMS = mv.Record.Trip.ArriveAt
					}
					commits = append(commits, taskman.PreparedTaskCommit{
						Report: rep,
						Commit: func(_ taskman.TaskLease) (*taskman.TaskCommitReport, error) {
							if mv.Record != nil {
								if mv.Record.Trip != nil {
									_ = s.store.SetAgentJSON(tc.AgentID, "location", *mv.Record)
									if mv.Record.Trip.Purpose != nil {
										arrAt := mv.Record.Trip.ArriveAt
										s.scheduleTripArrival(tc.AgentID, &arrAt)
									}
									if oldPlace != "" {
										s.rememberVisitedPlace(tc.AgentID, oldPlace, tr.AtMS)
									}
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
									if oldPlace != "" {
										s.rememberVisitedPlace(tc.AgentID, oldPlace, tr.AtMS)
									}
									if oldPlace != savedRec.PlaceID {
										s.onLocationMoved(tc.AgentID, savedRec, oldPlace, tr.AtMS)
										s.world.Broadcast("move", []string{tc.AgentID}, map[string]any{"location": savedRec.PlaceID})
									}
								}
								if target, ok := mv.Payload["where"].(string); ok && target != "" && mv.Payload["unknown"] == nil {
									s.recordFamiliarityUse(tc.AgentID, []string{target}, tr.AtMS)
								}
							}
							return &rep, nil
						},
					})
				}
				// Extension 2: Desires (`ParseAfterwards` validation in prepare + `AnchorAt`/`StartEffects` commit).
				dCfg := s.pluginDesiresConfig()
				if s.desiresSvc != nil {
					dCfg = s.desiresSvc.Config
				}
				desireTargets, err := desires.ParseAfterwards(dCfg, args["afterwards"])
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
							s.statsMu.Lock()
							var stRec stats.FullRecord
							_ = s.store.GetAgentJSON(tc.AgentID, "stats", &stRec)
							applied := stats.OwnChanges(s.statsCatalogFor(tc.AgentID), &stRec, chRaw)
							if len(applied) == 0 {
								s.statsMu.Unlock()
								return nil, nil
							}
							for _, ch := range applied {
								stRec = stats.WithEntry(&stRec, stats.StatTarget{Name: ch.Stat.Name}, &stats.StatEntry{
									Value: ch.Value, At: tr.AtMS, By: "character",
								})
							}
							err := s.store.SetAgentJSON(tc.AgentID, "stats", stRec)
							s.statsMu.Unlock()
							if err != nil {
								return nil, err
							}
							s.world.Broadcast("stats", []string{tc.AgentID}, map[string]any{"characterId": tc.AgentID, "record": stRec})
							notes := make([]string, 0, len(applied))
							statesMap := make(map[string]any, len(applied))
							for _, ch := range applied {
								stWord := stats.StatStanding(ch.Stat, ch.Value)
								notes = append(notes, fmt.Sprintf("%s: %s", ch.Stat.Name, stWord))
								statesMap[ch.Stat.Name] = stWord
							}
							return &taskman.TaskCommitReport{
								Note:    strings.Join(notes, ", ") + ".",
								Payload: map[string]any{"states": statesMap},
							}, nil
						},
					})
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
			payload["seq"] = journalSeq(res.SimTime, "task.started", []string{tc.AgentID}, payload)
			s.world.Broadcast("task.started", []string{tc.AgentID}, payload)
			s.world.Broadcast("journal", []string{tc.AgentID}, map[string]any{
				"event": map[string]any{
					"id":      core.JournalKey(core.JournalIdentity{SimTime: float64(res.SimTime), Kind: "task.started", Actors: []string{tc.AgentID}, Payload: payload}),
					"seq":     payload["seq"],
					"simTime": res.SimTime,
					"kind":    "task.started",
					"actors":  []string{tc.AgentID},
					"payload": payload,
				},
			})
			s.world.Broadcast("status", []string{tc.AgentID}, map[string]any{"id": tc.AgentID, "task": active})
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
	cfg := s.activeDesiresConfig()
	var existing desires.DesireRecord
	var ptr *desires.DesireRecord
	if s.store.GetAgentJSON(agentID, "desires", &existing) {
		ptr = &existing
	}
	anchored := desires.AnchorAt(cfg, ptr, simMS)
	updated := desires.StartEffects(cfg, anchored, desires.TaskRef{
		ID: taskID, Until: endAtMS,
	}, targets)
	_ = s.writeDesireRecord(agentID, updated)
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
