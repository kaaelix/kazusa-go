package httpapi

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/runtime"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

func TestCoalesceAndMidTurnGatherBatching(t *testing.T) {
	var mu sync.Mutex
	var flushes [][]queuedStimulus
	ts := newTurnScheduler(func(batch []queuedStimulus) {
		mu.Lock()
		flushes = append(flushes, batch)
		mu.Unlock()
	})
	ts.coalesceDelay = 30 * time.Millisecond
	ts.midTurnDelay = 30 * time.Millisecond

	for i, txt := range []string{"hey", "are you free?", "let's grab cake"} {
		ts.enqueue(queuedStimulus{
			charID: "kazusa-kyouyama", chatID: "group:club", planID: "p",
			senderID: "natsu-yutori", senderName: "Natsu", text: txt,
			isGroup: true, floorIdx: i,
		}, 30*time.Millisecond)
	}
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	if len(flushes) != 1 || len(flushes[0]) != 3 {
		t.Fatalf("expected 1 coalesced batch of 3, got %d flushes: %+v", len(flushes), flushes)
	}
	merged := mergeStimuli(flushes[0])
	mu.Unlock()
	if !strings.Contains(merged.text, "[Natsu]: hey") || !strings.Contains(merged.text, "let's grab cake") {
		t.Fatalf("unexpected merged text: %q", merged.text)
	}

	// Verify mid-turn gathering buffers until markEnd.
	ts.markStart("kazusa-kyouyama")
	ts.enqueue(queuedStimulus{charID: "kazusa-kyouyama", chatID: "group:club", senderName: "Airi", text: "mid 1", isGroup: true}, 20*time.Millisecond)
	ts.enqueue(queuedStimulus{charID: "kazusa-kyouyama", chatID: "group:club", senderName: "Airi", text: "mid 2", isGroup: true}, 20*time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	if len(flushes) != 1 {
		t.Fatalf("expected mid-turn stimuli to wait until markEnd, got %d flushes", len(flushes))
	}
	mu.Unlock()

	ts.markEnd("kazusa-kyouyama")
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if len(flushes) != 2 || len(flushes[1]) != 2 {
		t.Fatalf("expected 2nd flush with 2 mid-turn items, got %d flushes: %+v", len(flushes), flushes)
	}
}

func TestClassifyProviderFailure(t *testing.T) {
	if r, _, ok := classifyProviderFailure("HTTP 402 Payment Required: credit balance too low"); !ok || r != "credit" {
		t.Fatalf("expected credit pause, got ok=%v reason=%s", ok, r)
	}
	if r, _, ok := classifyProviderFailure("401 Unauthorized: invalid_api_key"); !ok || r != "key" {
		t.Fatalf("expected key pause, got ok=%v reason=%s", ok, r)
	}
	if _, _, ok := classifyProviderFailure("HTTP 429 too many requests (retry in 2s)"); ok {
		t.Fatal("transient 429 rate-limit must not pause world")
	}
	if _, _, ok := classifyProviderFailure("context deadline exceeded"); ok {
		t.Fatal("timeout must not pause world")
	}
}

func TestDialogueContextAndRouteValidation(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	msgDB, err := messaging.OpenMessageDB(filepath.Join(dir, "msgs.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer msgDB.Close()

	wm := location.NewWorldMap()
	wm.AddPlace(location.PlaceNode{ID: "trinity_gate", Name: "Trinity Gate", Connections: []markdown.Connection{{To: "cafe", Ways: []markdown.Way{{By: "walk", Minutes: 10}}}}})
	wm.AddPlace(location.PlaceNode{ID: "cafe", Name: "Cafe", Connections: []markdown.Connection{{To: "trinity_gate", Ways: []markdown.Way{{By: "walk", Minutes: 10}}}}})
	wm.AddPlace(location.PlaceNode{ID: "island", Name: "Isolated Island"})

	s := &Server{
		store:    st,
		world:    sim.NewWorld(st),
		worldMap: wm,
		msgDB:    msgDB,
	}
	nowMS := int64(1_766_912_400_000)
	_, _ = st.AppendMessage(float64(nowMS-30*60_000)/1000.0, "direct:kazusa", "owner", "Want sweets?")
	_, _ = st.AppendMessage(float64(nowMS-1*60_000)/1000.0, "direct:kazusa", "kazusa", "Sure, after club.")
	_, _ = msgDB.Append(messaging.StoredMessage{
		ID: "e1", ChatID: "direct:kazusa", Sender: "kazusa", Text: "strawberry cake festival plan", Timestamp: nowMS - 2*3_600_000, Audience: []string{"kazusa"},
	})
	_ = msgDB.CloseQuiet(nowMS)

	_, tailBlock, _, epBlock, lines := s.buildDialogueContext("kazusa", "direct:kazusa", "strawberry cake", nowMS)
	if len(lines) < 2 || tailBlock == "" {
		t.Fatalf("expected non-empty dialogue tail, got lines=%d tail=%q", len(lines), tailBlock)
	}
	if epBlock == "" || !strings.Contains(epBlock, "strawberry cake") {
		t.Fatalf("expected episode recall chunk, got %q", epBlock)
	}

	if _, ok := wm.RouteBetween("trinity_gate", "island", nowMS); ok {
		t.Fatal("expected unreachable island to fail route validation")
	}
	trip, ok := wm.RouteBetween("trinity_gate", "cafe", nowMS)
	if !ok || trip.ArriveAt <= nowMS {
		t.Fatalf("expected valid trip with future ArriveAt, got ok=%v trip=%+v", ok, trip)
	}
}

func TestTurnTrackerLookupAndActivityLimits(t *testing.T) {
	tr := core.NewTurnTracker()
	tr.BeginTurn("kazusa-kyouyama")
	turn := tr.TurnOf("kazusa-kyouyama")
	for i := 0; i < core.MaxLookups; i++ {
		turn.Lookups["recall"]++
	}
	if turn.Lookups["recall"] < core.MaxLookups {
		t.Fatal("expected lookup count to reach core.MaxLookups")
	}
	if !tr.ChooseActivity("kazusa-kyouyama", "call-1") {
		t.Fatal("expected first activity choice to succeed")
	}
	if tr.ChooseActivity("kazusa-kyouyama", "call-2") {
		t.Fatal("expected second activity choice in same turn to be rejected")
	}
	tr.RejectActivityChoice("kazusa-kyouyama", "call-1")
	if !tr.ChooseActivity("kazusa-kyouyama", "call-2") {
		t.Fatal("expected activity choice to succeed after rejection")
	}
	tr.ReopenActivityChoice("kazusa-kyouyama")
	if !tr.ChooseActivity("kazusa-kyouyama", "call-3") {
		t.Fatal("expected activity choice after ReopenActivityChoice to succeed")
	}
	if tr.MeansToLeave("kazusa-kyouyama", "group:club") {
		t.Fatal("expected 1st MeansToLeave call to ask for confirmation")
	}
	if !tr.MeansToLeave("kazusa-kyouyama", "group:club") {
		t.Fatal("expected 2nd MeansToLeave call to confirm")
	}
}

func TestPersistentUserSettingsDescribeToolAndFeasibility(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "u.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	us1 := core.NewPersistentUserSettingsStore(st)
	us1.Set("owner", core.UserSettings{Discord: &core.LinkedAccount{ID: "999", Name: "Sensei", LinkedAt: 1234}})
	// Reload from SQLite to confirm persistence across restarts.
	us2 := core.NewPersistentUserSettingsStore(st)
	got := us2.Get("owner")
	if got.Discord == nil || got.Discord.ID != "999" {
		t.Fatalf("expected persisted discord account, got %+v", got)
	}

	// DescribeTool from SKILL.md + validation-only stripping.
	skillDir := filepath.Join(dir, "skills", "kazusa-tools")
	_ = os.MkdirAll(skillDir, 0o755)
	_ = os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(
		"---\nname: kazusa-tools\n---\n\n## start_task\nBegin an activity ({minDuration}m min).\n\n## start_task.where\nWhere to go ({data}).\n",
	), 0o644)
	sk := core.SkillText{CandidateRoots: func() []string { return []string{filepath.Join(dir, "skills")} }}
	desc, params := sk.DescribeTool("start_task", "fallback", map[string]any{
		"$schema": "http://json-schema.org/draft-07/schema#",
		"type":    "object",
		"properties": map[string]any{
			"where": map[string]any{"type": "string", "description": "cafe", "minLength": 1},
		},
	}, map[string]any{"minDuration": 10})
	if desc != "Begin an activity (10m min)." {
		t.Fatalf("unexpected DescribeTool desc: %q", desc)
	}
	if _, hasSchema := params["$schema"]; hasSchema {
		t.Fatal("expected $schema validation keyword stripped")
	}
	whereDesc := params["properties"].(map[string]any)["where"].(map[string]any)["description"]
	if whereDesc != "Where to go (cafe)." {
		t.Fatalf("unexpected field desc: %v", whereDesc)
	}

	// LatencyMS + deterministic location.DecideJudgment.
	if ms := perception.LatencyMS(2, jevLatencyAnchors, func() float64 { return 0.5 }); ms <= 0 {
		t.Fatalf("expected positive latency ms, got %d", ms)
	}
	j1 := location.DecideJudgment(location.LikelihoodCertain, location.DefaultLikelihoodProbabilities, []any{"a", "b"}, "model", "certain")
	j2 := location.DecideJudgment(location.LikelihoodCertain, location.DefaultLikelihoodProbabilities, []any{"a", "b"}, "model", "certain")
	if j1.Roll != j2.Roll || j1.Happens != j2.Happens {
		t.Fatalf("expected deterministic seeded roll, got %+v vs %+v", j1, j2)
	}
}

func TestSSEStreamTranslationAndObserveHistory(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	msgStore, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "m.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer msgStore.Close()
	msgSvc := messaging.NewService(messaging.MessagingDeps{
		Store: msgStore,
		PlaceOf: func(id string) (messaging.PlaceRef, bool) {
			return messaging.PlaceRef{PlaceID: "sweets_club_room", Title: "After-School Sweets Club"}, true
		},
		NameOf: func(id string) string { return id },
	})
	srv := &Server{store: st, msgSvc: msgSvc, world: sim.NewWorld(st)}
	roster := map[string]bool{"kazusa-kyouyama": true, "airi-kurimura": true, "user:sensei": true}
	res, err := msgSvc.Send("kazusa-kyouyama", "Kazusa", messaging.SendRequest{
		RequestID:  "r1",
		SessionKey: "agent:kazusa-kyouyama:chat:direct:airi-kurimura",
		Text:       "Want parfaits later?",
	}, roster, false)
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	// ObserveChatHistory must return NPC-to-NPC messages even when user:sensei is not a member.
	obs := msgSvc.ObserveChatHistory(res.ChatID, nil, 10)
	if len(obs.Messages) != 1 || obs.Messages[0].Text != "Want parfaits later?" {
		t.Fatalf("expected observed DM message, got %+v", obs.Messages)
	}
	// canonicalSendSessionKey on canonical direct:<hash> must route airi back to kazusa, NOT user:sensei!
	if sk := srv.canonicalSendSessionKey("airi-kurimura", res.ChatID); sk != "agent:airi-kurimura:chat:direct:kazusa-kyouyama" {
		t.Fatalf("expected canonical reply sessionKey to kazusa, got %q", sk)
	}
	// translateSimEvent for NPC DM emits observed message frame and NOT player-own frame.
	frames := srv.translateSimEvent(sim.StreamEvent{
		Kind:   "message.sent",
		Actors: []string{"kazusa-kyouyama", "airi-kurimura"},
		Payload: map[string]any{
			"chatId": res.ChatID,
			"message": map[string]any{
				"id": res.Message.ID, "requestId": res.Message.RequestID, "sequence": res.Message.Sequence,
				"senderId": "kazusa-kyouyama", "senderName": "Kazusa", "text": "Want parfaits later?", "timestamp": int64(1000),
			},
		},
	})
	if len(frames) != 1 || frames[0]["type"] != "observed" {
		t.Fatalf("expected single observed SSE frame for NPC DM, got %+v", frames)
	}
	// translateSimEvent for status emits numeric startedAt/endAt matching TaskSummarySchema.
	_ = st.SetAgentJSON("kazusa-kyouyama", "task", taskman.ActiveTask{
		ID: "t1", Type: taskman.CatSocializing, Description: "Sitting in the clubroom",
		StartedAtMS: 1000, EndAtMS: 9999999999999,
	})
	stFrames := srv.translateSimEvent(sim.StreamEvent{Kind: "status", Actors: []string{"kazusa-kyouyama"}})
	if len(stFrames) != 1 || stFrames[0]["type"] != "status" {
		t.Fatalf("expected status frame, got %+v", stFrames)
	}
	taskMap := stFrames[0]["status"].(map[string]any)["task"].(map[string]any)
	if _, ok := taskMap["startedAt"].(int64); !ok {
		t.Fatalf("expected numeric startedAt (int64), got %T", taskMap["startedAt"])
	}
}

func TestSkillBodiesAndNoReplySuppression(t *testing.T) {
	dir := t.TempDir()
	worldSkills := filepath.Join(dir, "world", "shared", "skills")
	engineSkills := filepath.Join(dir, "shared", "skills")
	_ = os.MkdirAll(filepath.Join(worldSkills, "roleplay-conventions"), 0o755)
	_ = os.MkdirAll(filepath.Join(engineSkills, "roleplay-conventions"), 0o755)
	_ = os.MkdirAll(filepath.Join(engineSkills, "perception"), 0o755)
	_ = os.WriteFile(filepath.Join(engineSkills, "roleplay-conventions", "SKILL.md"), []byte("---\nname: roleplay-conventions\n---\nEngine default rules."), 0o644)
	_ = os.WriteFile(filepath.Join(worldSkills, "roleplay-conventions", "SKILL.md"), []byte("---\nname: roleplay-conventions\n---\nKivotos world override rules."), 0o644)
	_ = os.WriteFile(filepath.Join(engineSkills, "perception", "SKILL.md"), []byte("---\nname: perception\nrubric:\n  instructions: |\n    Judge from identity and activity.\n    Let goodbyes rest.\n  reply:\n    questions: {}\n---\nBody"), 0o644)

	sk := core.SkillText{CandidateRoots: func() []string { return []string{worldSkills, engineSkills} }}
	body, ok := sk.LoadBody("roleplay-conventions")
	if !ok || body != "Kivotos world override rules." {
		t.Fatalf("expected world override body, got ok=%v body=%q", ok, body)
	}
	rubric := sk.RubricInstructions("perception")
	if !strings.Contains(rubric, "Judge from identity and activity.") || !strings.Contains(rubric, "Let goodbyes rest.") {
		t.Fatalf("expected extracted perception rubric instructions, got %q", rubric)
	}
	for _, s := range []string{"NO_REPLY", "  no_reply\n", "`NO_REPLY`"} {
		if !isNoReplyText(s) {
			t.Fatalf("expected %q to be treated as NO_REPLY", s)
		}
	}
	if isNoReplyText("Hello there!") {
		t.Fatal("normal text should not be treated as NO_REPLY")
	}
}

func TestLeaveChatManageAndNoticeSSE(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	msgStore, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "m.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer msgStore.Close()
	msgSvc := messaging.NewService(messaging.MessagingDeps{
		Store:  msgStore,
		NameOf: func(id string) string { return id },
	})
	w := sim.NewWorld(st)
	srv := &Server{store: st, world: w}
	srv.AttachMessagingService(msgStore, msgSvc)

	ch, unsub := w.Subscribe()
	defer unsub()

	roster := map[string]bool{"kazusa-kyouyama": true, "airi-kurimura": true, "natsu-yutori": true}
	grp, err := msgSvc.CreateGroup("kazusa-kyouyama", []string{"airi-kurimura", "natsu-yutori"}, "Sweets Club", roster)
	if err != nil {
		t.Fatalf("CreateGroup failed: %v", err)
	}
	leftSum, err := msgSvc.ManageChat("natsu-yutori", messaging.ManageChatParams{
		Action:     "leave",
		SessionKey: "agent:natsu-yutori:chat:" + strings.TrimPrefix(grp.SessionKey, "agent:kazusa-kyouyama:chat:"),
	}, roster)
	if err != nil {
		t.Fatalf("ManageChat leave failed: %v", err)
	}
	if len(leftSum.Members) != 2 {
		t.Fatalf("expected 2 remaining members after leave, got %v", leftSum.Members)
	}
	// Verify OnEvent forwarded the "leaves the chat" action notice to sim.World -> SSE!
	gotNotice := false
	deadline := time.After(500 * time.Millisecond)
	for !gotNotice {
		select {
		case ev := <-ch:
			if ev.Kind == "message.sent" {
				if msg, ok := ev.Payload["message"].(map[string]any); ok && msg["text"] == "leaves the chat" && msg["type"] == "action" {
					gotNotice = true
				}
			}
		case <-deadline:
			t.Fatal("expected live SSE 'leaves the chat' action notice from msgSvc.OnEvent")
		}
	}
}

func TestParseCharacterBubblesStripsNoReplySpeakAndFaceTags(t *testing.T) {
	wsRoot := t.TempDir()
	pdir := filepath.Join(wsRoot, "yoshimi-ibaragi", "portraits")
	_ = os.MkdirAll(pdir, 0o755)
	_ = os.WriteFile(filepath.Join(pdir, "grinning.webp"), []byte("RIFF"), 0o644)

	srv := &Server{workspacesDir: wsRoot}
	raw := "*speak*\n\n[face=grinning]\n\n\"Alright, stir clockwise only.\"\n\n*She pauses and winks.*\n\nNO_REPLY\n"
	bubbles := srv.parseCharacterBubbles("yoshimi-ibaragi", raw, true)
	if len(bubbles) != 2 {
		t.Fatalf("expected 2 clean bubbles, got %d: %+v", len(bubbles), bubbles)
	}
	if bubbles[0].Face == nil || bubbles[0].Face.Name != "grinning" {
		t.Fatalf("expected parsed face=grinning on first bubble, got %+v", bubbles[0].Face)
	}
	if strings.Contains(bubbles[0].Text, "[face=") || strings.Contains(bubbles[0].Text, "NO_REPLY") || strings.Contains(bubbles[0].Text, "*speak*") {
		t.Fatalf("leaked control tokens in bubble 0: %q", bubbles[0].Text)
	}
	if bubbles[1].Type != "action" {
		t.Fatalf("expected second bubble to be action, got %+v", bubbles[1])
	}
}

func TestNormalizeTaskCategoryAndToolSchema(t *testing.T) {
	cases := map[string]taskman.TaskCategory{
		"sleeping":  taskman.CatSleeping,
		"rest":      taskman.CatSleeping,
		"relax":     taskman.CatHavingFun,
		"baking":    taskman.CatHavingFun,
		"tending":   taskman.CatWorking,
		"traveling": taskman.CatTraveling,
		"eating":    taskman.CatEating,
		"studying":  taskman.CatStudying,
		"social":    taskman.CatSocializing,
		"unknown":   taskman.CatMisc,
	}
	for in, want := range cases {
		if got := normalizeTaskCategory(in); got != want {
			t.Fatalf("normalizeTaskCategory(%q) = %q, want %q", in, got, want)
		}
	}

	// Verify start_task & delay_task schemas expose the 8-value enum and full extension params.
	tr := runtime.NewToolRegistry()
	runtime.RegisterAllPluginTools(tr, runtime.ToolDeps{})
	var startProps, delayProps map[string]any
	for _, d := range tr.Defs(false) {
		if d.Name == "start_task" {
			startProps = d.Parameters["properties"].(map[string]any)
		}
		if d.Name == "delay_task" {
			delayProps = d.Parameters["properties"].(map[string]any)
		}
	}
	if startProps == nil || delayProps == nil {
		t.Fatal("missing start_task or delay_task tool definitions")
	}
	enumVals, _ := startProps["type"].(map[string]any)["enum"].([]string)
	if len(enumVals) != 8 {
		t.Fatalf("expected 8-value start_task.type enum, got %v", enumVals)
	}
	for _, k := range []string{"where", "duration", "afterwards", "changes", "summary", "monologue"} {
		if _, ok := startProps[k]; !ok {
			t.Fatalf("start_task missing expected parameter %q", k)
		}
	}
	for _, k := range []string{"minutesLeft", "reason", "monologue", "afterwards"} {
		if _, ok := delayProps[k]; !ok {
			t.Fatalf("delay_task missing expected parameter %q", k)
		}
	}

	// Verify applyTaskDesireEffects anchors fresh records and parses current→target transitions.
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "d.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	srv := &Server{store: st}
	now := int64(1_700_000_000_000)
	srv.applyTaskDesireEffects("kazusa-kyouyama", "t1", now+30*60_000, now, map[string]any{
		"satiety": "fine→full",
		"energy":  "fine->fine",
	})
	var drec desires.DesireRecord
	if !st.GetAgentJSON("kazusa-kyouyama", "desires", &drec) {
		t.Fatal("expected desires record saved")
	}
	if drec.AnchorAt != now || drec.Effects == nil {
		t.Fatalf("expected anchored desires with active effects, got %+v", drec)
	}
	if _, ok := drec.Effects.ByDesire["satiety"]; !ok {
		t.Fatalf("expected satiety effect, got %+v", drec.Effects.ByDesire)
	}
	if _, ok := drec.Effects.ByDesire["energy"]; ok {
		t.Fatalf("expected unchanged energy transition skipped, got %+v", drec.Effects.ByDesire)
	}
}

func TestTaskWakePreservesLeaseForDelayAndStartTask(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	w := sim.NewWorld(st)
	now := int64(1_700_000_000_000)
	w.SyncFromClock(true, 1, float64(now)/1000.0)
	srv := &Server{store: st, world: w}

	// Start an initial task via taskExecContext + ExecuteStartTask.
	startRes := taskman.ExecuteStartTask(taskman.StartTaskParams{
		Type:        taskman.CatWorking,
		Description: "Baking tart trays",
		Duration:    30,
	}, srv.taskExecContext("yoshimi-ibaragi", now, nil))
	if !startRes.Success || startRes.Task == nil {
		t.Fatalf("initial ExecuteStartTask failed: %+v", startRes)
	}
	// Advance clock past EndAt and fire onTaskWakeFired.
	afterEnd := startRes.Task.EndAtMS() + 5_000
	w.SyncFromClock(true, 1, float64(afterEnd)/1000.0)
	srv.onTaskWakeFired("yoshimi-ibaragi")

	// 1. Task lease MUST still exist after wake so delay_task can extend it!
	var persisted taskman.ActiveTask
	if !st.GetAgentJSON("yoshimi-ibaragi", "task", &persisted) || persisted.ID != startRes.Task.ID {
		t.Fatalf("expected task lease preserved after wake, got %+v", persisted)
	}

	// 2. DelayTask extends from afterEnd + 15m and never shortens on smaller minutesLeft.
	delayRes := taskman.ExecuteDelayTask(taskman.DelayTaskParams{
		MinutesLeft: 15,
		HasEstimate: true,
		Reason:      "Need to glaze the top",
	}, srv.taskExecContext("yoshimi-ibaragi", afterEnd, nil))
	if !delayRes.Success || delayRes.Task == nil {
		t.Fatalf("expected delay_task to succeed after wake, got %+v", delayRes)
	}
	extendedEnd := delayRes.Task.EndAtMS()
	if extendedEnd < afterEnd+15*60_000 {
		t.Fatalf("expected extended end >= afterEnd+15m, got %d vs %d", extendedEnd, afterEnd+15*60_000)
	}
	shorterRes := taskman.ExecuteDelayTask(taskman.DelayTaskParams{
		MinutesLeft: 5,
		HasEstimate: true,
	}, srv.taskExecContext("yoshimi-ibaragi", afterEnd+60_000, nil))
	if !shorterRes.Success || shorterRes.Task.EndAtMS() < extendedEnd {
		t.Fatalf("delay_task must not shorten an existing endAt: got %d < %d", shorterRes.Task.EndAtMS(), extendedEnd)
	}

	// 3. Starting next task reads priorTask and formats Finished + Started.
	nextRes := taskman.ExecuteStartTask(taskman.StartTaskParams{
		Type:        taskman.CatEating,
		Description: "Taste-testing tarts",
		Duration:    20,
		Summary:     "Trays came out golden",
	}, srv.taskExecContext("yoshimi-ibaragi", extendedEnd, nil))
	if !nextRes.Success || !strings.Contains(nextRes.Message, "Finished working") || nextRes.Payload["replacedTaskId"] != startRes.Task.ID {
		t.Fatalf("expected priorTask handoff on start_task, got msg=%q payload=%+v", nextRes.Message, nextRes.Payload)
	}

	// 4. Player takeover cuts active task short at atMS.
	takeoverAt := extendedEnd + 5*60_000
	srv.settlePlayerTakeover("yoshimi-ibaragi", takeoverAt)
	var cut taskman.ActiveTask
	if !st.GetAgentJSON("yoshimi-ibaragi", "task", &cut) || cut.EndAtMS != takeoverAt {
		t.Fatalf("expected settlePlayerTakeover to cut EndAtMS to %d, got %+v", takeoverAt, cut)
	}
}

func TestToolRegistrySchemaValidationRejectsEmptyOrInvalidStartTask(t *testing.T) {
	tr := runtime.NewToolRegistry()
	called := false
	runtime.RegisterAllPluginTools(tr, runtime.ToolDeps{
		StartTask: func(_ context.Context, _ runtime.ToolContext, _ map[string]any) (string, error) {
			called = true
			return "ok", nil
		},
	})
	tc := runtime.ToolContext{AgentID: "yoshimi-ibaragi"}
	// Empty args rejected before handler.
	if _, err := tr.Execute(context.Background(), nil, tc, "start_task", `{}`); err == nil || called {
		t.Fatalf("expected empty start_task rejected before handler; err=%v called=%v", err, called)
	}
	// Empty description rejected.
	if _, err := tr.Execute(context.Background(), nil, tc, "start_task", `{"type":"working","description":"   ","duration":20,"where":"sweets_club_room"}`); err == nil || called {
		t.Fatalf("expected blank description rejected; err=%v called=%v", err, called)
	}
	// Invalid enum rejected.
	if _, err := tr.Execute(context.Background(), nil, tc, "start_task", `{"type":"baking","description":"Bake tarts","duration":20,"where":"sweets_club_room"}`); err == nil || called {
		t.Fatalf("expected non-enum type rejected; err=%v called=%v", err, called)
	}
	// Missing afterwards rejected (required 1:1 with kazusa-ref desires/register.ts:104).
	if _, err := tr.Execute(context.Background(), nil, tc, "start_task", `{"type":"having fun","description":"Bake tarts","duration":20,"where":"sweets_club_room"}`); err == nil || called {
		t.Fatalf("expected missing afterwards rejected; err=%v called=%v", err, called)
	}
	// Valid args pass through to handler.
	if out, err := tr.Execute(context.Background(), nil, tc, "start_task", `{"type":"having fun","description":"Bake tarts","duration":20,"where":"sweets_club_room","afterwards":{"stimulation":"low→full"}}`); err != nil || !called || out != "ok" {
		t.Fatalf("expected valid start_task to succeed; out=%q err=%v called=%v", out, err, called)
	}
}

func TestSleepReflectStatsSpeechReplyAndContextBudgetParity(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	wsDir := filepath.Join(dir, "workspaces")
	_ = os.MkdirAll(filepath.Join(wsDir, "kazusa-kyouyama", "wiki", "people"), 0o755)
	_ = os.WriteFile(filepath.Join(wsDir, "kazusa-kyouyama", "MEMORY.md"), []byte("# Memory\n"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "shared"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "shared", "stats.json"), []byte(`[
		{"name":"trust","description":"How much you trust them","on":"pair","kind":"number","changedBy":"reviewed","shown":"self","min":0,"max":10,"initial":5,"bands":[{"name":"low","min":0},{"name":"warm","min":5},{"name":"high","min":8}]},
		{"name":"mood","description":"Inner poise","on":"character","kind":"choice","changedBy":"reviewed","shown":"self","initial":"calm","values":[{"name":"calm"},{"name":"guarded"}]}
	]`), 0o644)

	w := sim.NewWorld(st)
	now := int64(1_798_488_000_000)
	w.SyncFromClock(true, 1, float64(now)/1000.0)
	srv := &Server{
		cfg:           config.Config{DataDir: dir},
		store:         st,
		world:         w,
		workspacesDir: wsDir,
	}

	// 1. Bedtime SleepService opens a Night, surfaces reviewed states in Aside, reflects to wiki/MEMORY.md + stats, and supports Restore.
	sleepSvc := srv.ensureSleepService()
	aside, commit := sleepSvc.PrepareSleepTask("kazusa-kyouyama", now, now+480*60_000, "sleeping", 480)
	if commit == nil || !strings.Contains(aside, "States you can review tonight") {
		t.Fatalf("expected bedtime offer with reviewed states, got aside=%q commit=%v", aside, commit != nil)
	}
	commit()
	resMe, err := sleepSvc.Reflect("kazusa-kyouyama", memory.SleepReflection{
		About:  "me",
		View:   "Quiet night after baking.",
		Goals:  []string{"Keep the strawberry cake safe from Yoshimi"},
		States: map[string]any{"mood": "guarded"},
	})
	if err != nil || !strings.Contains(resMe, "mood") {
		t.Fatalf("expected self reflect + reviewed stat update, got res=%q err=%v", resMe, err)
	}
	resDay, err := sleepSvc.Reflect("kazusa-kyouyama", memory.SleepReflection{
		About:   "today",
		View:    "Ate cake in peace.",
		Summary: "Good evening.",
	})
	if err != nil || resDay == "" {
		t.Fatalf("expected day reflection to succeed, got res=%q err=%v", resDay, err)
	}
	sleepSvc.RunEnded("kazusa-kyouyama")

	memRaw, _ := os.ReadFile(filepath.Join(wsDir, "kazusa-kyouyama", "MEMORY.md"))
	if !strings.Contains(string(memRaw), "Quiet night after baking.") || !strings.Contains(string(memRaw), "Keep the strawberry cake safe") {
		t.Fatalf("expected MEMORY.md updated by reflect, got %q", string(memRaw))
	}
	var stRec stats.FullRecord
	if !st.GetAgentJSON("kazusa-kyouyama", "stats", &stRec) || stRec.Own["mood"].Value != "guarded" {
		t.Fatalf("expected reviewed stat mood=guarded persisted, got %+v", stRec)
	}
	runs := sleepSvc.Runs("kazusa-kyouyama")
	if len(runs) != 1 {
		t.Fatalf("expected 1 saved sleep run for undo, got %d", len(runs))
	}
	if ok, err := sleepSvc.Restore("kazusa-kyouyama", runs[0].ID); err != nil || !ok {
		t.Fatalf("expected Restore to succeed, ok=%v err=%v", ok, err)
	}
	restoredMem, _ := os.ReadFile(filepath.Join(wsDir, "kazusa-kyouyama", "MEMORY.md"))
	if strings.Contains(string(restoredMem), "Quiet night after baking.") {
		t.Fatalf("expected MEMORY.md reverted after Restore, got %q", string(restoredMem))
	}

	// 2. formatSpeechReply reproduces speechReply + meanwhile + unheard identically to messaging/register.ts.
	interrupted := formatSpeechReply(messaging.SpeechResult{
		Status:    "interrupted",
		Said:      []string{"Hold on", "Wait—"},
		Unsaid:    []string{"Wait, don't open that box!"},
		Heard:     "Wait—",
		Meanwhile: "Yoshimi: Too late!",
		Unheard:   "Natsu wasn't in this conversation.",
	})
	if !strings.Contains(interrupted, `"status":"interrupted"`) || !strings.Contains(interrupted, `"said":1`) || !strings.Contains(interrupted, `"of":2`) || !strings.Contains(interrupted, "Yoshimi: Too late!") || !strings.Contains(interrupted, "Natsu wasn't") {
		t.Fatalf("unexpected formatSpeechReply output: %q", interrupted)
	}

	// 3. assembleBudgetedSystemPrompt enforces per-agent MaxContextTokens by trimming optional sections first.
	capTok := 4500
	_, _ = contextengine.NewSettingsStore(st).Save(contextengine.ContextOverrides{MaxContextTokens: &capTok}, "kazusa-kyouyama")
	hugeOptional := strings.Repeat("old dialogue history line with lots of extra words ", 2500)
	assembled := srv.assembleBudgetedSystemPrompt("kazusa-kyouyama", []promptSection{
		{text: "CORE IDENTITY: Kazusa", optional: false},
		{text: hugeOptional, optional: true},
	})
	if !strings.Contains(assembled, "CORE IDENTITY: Kazusa") {
		t.Fatalf("expected core identity preserved")
	}
	if contextengine.EstimateTokens(assembled) > capTok {
		t.Fatalf("expected assembled prompt <= %d tokens, got %d", capTok, contextengine.EstimateTokens(assembled))
	}
}

func TestTypingAndSpeakingAnimationSSE(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "tp.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		t.Fatal(err)
	}
	msgStore, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{Path: filepath.Join(dir, "m.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer msgStore.Close()
	msgSvc := messaging.NewService(messaging.MessagingDeps{
		Store:  msgStore,
		NameOf: func(id string) string { return id },
	})
	w := sim.NewWorld(st)
	srv := &Server{store: st, world: w}
	srv.AttachMessagingService(msgStore, msgSvc)

	roster := map[string]bool{"kazusa-kyouyama": true, "user:sensei": true}
	res, err := msgSvc.Send("user:sensei", "Sensei", messaging.SendRequest{
		RequestID:  "req-tp",
		SessionKey: "agent:user:sensei:chat:direct:kazusa-kyouyama",
		Text:       "Hey Kazusa",
	}, roster, true)
	if err != nil {
		t.Fatalf("Send failed: %v", err)
	}
	sk := "agent:kazusa-kyouyama:chat:direct:user:sensei"
	if err := msgSvc.SetTypingFull("kazusa-kyouyama", "Kazusa", sk, true, "speaking", &messaging.TypingSpeech{
		Text:  "Hold on a second...",
		Face:  &messaging.FaceView{Name: "neutral"},
		From:  1000,
		Until: 2500,
	}, false, false); err != nil {
		t.Fatalf("SetTypingFull failed: %v", err)
	}
	// 1. GetComposingChats & buildWireStatus populate composingIn live; character typing has no ExpiresAt.
	ws := srv.buildWireStatus("kazusa-kyouyama")
	comp, _ := ws["composingIn"].([]string)
	if len(comp) != 1 || comp[0] != res.ChatID {
		t.Fatalf("expected composingIn=[%s], got %v", res.ChatID, comp)
	}
	active := msgSvc.GetTyping("")
	if len(active) != 1 || active[0].ExpiresAt != 0 || active[0].Speech == nil || active[0].Speech.Text != "Hold on a second..." {
		t.Fatalf("expected active character typing without ExpiresAt and with Speech payload, got %+v", active)
	}
	// 2. translateSimEvent emits ONLY top-level `typing` for player chat, and ONLY `observed` for NPC chat (`messaging/http.ts:725-728`).
	playerFrames := srv.translateSimEvent(sim.StreamEvent{
		Kind:    "typing",
		Actors:  []string{"kazusa-kyouyama", "user:sensei"},
		Payload: map[string]any{"typing": active[0]},
	})
	if len(playerFrames) != 1 || playerFrames[0]["type"] != "typing" {
		t.Fatalf("expected single top-level typing frame for player chat, got %+v", playerFrames)
	}
	if _, hasSK := playerFrames[0]["sessionKey"]; hasSK {
		t.Fatalf("TypingStreamEventSchema must not include sessionKey: %+v", playerFrames[0])
	}
	npcFrames := srv.translateSimEvent(sim.StreamEvent{
		Kind:    "typing",
		Actors:  []string{"kazusa-kyouyama", "airi-kurimura"},
		Payload: map[string]any{"typing": active[0]},
	})
	if len(npcFrames) != 1 || npcFrames[0]["type"] != "observed" {
		t.Fatalf("expected single observed frame for NPC chat, got %+v", npcFrames)
	}
}

func TestRubricV30AsleepSteerCoalesceAndDeferTimerParity(t *testing.T) {
	now := int64(1_798_490_000_000)
	sleepTask := &taskman.ActiveTask{
		ID: "sleep-1", Type: taskman.CatSleeping, Description: "Asleep in dorm",
		StartedAtMS: now - 60*60_000, EndAtMS: now + 300*60_000, DurationMin: 360,
	}

	// 1. Asleep + routine TALK -> DEFER (wait for morning / task end) or IGNORE (REST), never wake immediately.
	vRoutine := weighRubricScores(
		map[string]string{"need": "TALK", "pull": "FRIEND", "free": "NO", "spark": "NO", "duty": "NO"},
		perception.ReplyCounts{Asleep: true, Texts: 1},
		sleepTask, now, false, false,
	)
	if vRoutine.Choice != "DEFER" || vRoutine.DeferMinutes < 299 {
		t.Fatalf("expected asleep routine text to DEFER until wake (~300m), got %+v", vRoutine)
	}

	// 2. Asleep + STUCK emergency -> still DEFER ("break", wait for morning) per `reply-score.ts:192-198`
	// ("Asleep, nothing wakes them; it is there in the morning.").
	vUrgent := weighRubricScores(
		map[string]string{"need": "STUCK", "pull": "FRIEND", "free": "NO", "spark": "STRONG", "duty": "NO"},
		perception.ReplyCounts{Asleep: true},
		sleepTask, now, false, false,
	)
	if vUrgent.Choice != "DEFER" || vUrgent.DeferMinutes < 299 || !vUrgent.Owed {
		t.Fatalf("expected asleep STUCK to DEFER until wake (morning), got %+v", vUrgent)
	}

	// 3. NOTHING (closing/goodbye) -> IGNORE + REST + LetGo cooldown.
	vRest := weighRubricScores(
		map[string]string{"need": "NOTHING", "pull": "FRIEND", "free": "YES", "spark": "NO", "duty": "NO"},
		perception.ReplyCounts{},
		nil, now, false, false,
	)
	if vRest.Choice != "IGNORE" || !vRest.Rests || vRest.ClosesMS <= 0 {
		t.Fatalf("expected NOTHING to REST with LetGo cooldown, got %+v", vRest)
	}

	// 4. Coalesce window for huddle uses <=250ms (`perception.ts:725`).
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "c.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_ = st.MigrateSimTables()
	w := sim.NewWorld(st)
	w.SyncFromClock(true, 1000, float64(now)/1000.0)
	srv := &Server{
		cfg:   config.Config{DefaultProv: "test", DefaultBaseURL: "http://127.0.0.1:0", DefaultModel: "test-model"},
		store: st,
		world: w,
	}
	if d := srv.coalesceDelayFor("kazusa-kyouyama", perception.PendingItem{
		SessionKey: "agent:kazusa-kyouyama:chat:huddle:abc",
	}); d > 250*time.Millisecond {
		t.Fatalf("expected huddle coalesce window <= 250ms, got %v", d)
	}

	// 5. Deferred wake timer actually drains & re-enqueues the persisted deferred stimulus once due.
	fired := make(chan queuedStimulus, 1)
	srv.turnQ = newTurnScheduler(func(batch []queuedStimulus) {
		if len(batch) > 0 {
			fired <- batch[0]
		}
	})
	srv.turnQ.coalesceDelay = 10 * time.Millisecond
	srv.saveDeferredStimulus("kazusa-kyouyama", persistedDeferredStimulus{
		ChatID:   "direct:airi",
		SenderID: "airi",
		Text:     "Later?",
		SimMS:    now,
		DueSimMS: now + 60_000,
	})
	// Advance sim clock past DueSimMS (sim.World only updates via SyncFromClock)
	w.SyncFromClock(true, 1000, float64(now+61_000)/1000.0)
	srv.scheduleDeferredWake(queuedStimulus{charID: "kazusa-kyouyama", chatID: "direct:airi", planID: "p1", text: "Later?"}, 60_000)
	select {
	case got := <-fired:
		if got.charID != "kazusa-kyouyama" || !strings.HasPrefix(got.planID, "defer-kazusa-kyouyama-") {
			t.Fatalf("unexpected deferred wake item: %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected scheduleDeferredWake to re-enqueue deferred stimulus")
	}
}
