package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/bridges"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/httpapi"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/migrations"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/f1yingbanana/kazusa-go/internal/runtime"
	"github.com/f1yingbanana/kazusa-go/internal/scene"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "pack-portraits" {
		if len(os.Args) < 3 || os.Args[2] == "-h" || os.Args[2] == "--help" {
			fmt.Fprintln(os.Stderr, "Usage: kazusa pack-portraits <workspaceDir>")
			if len(os.Args) >= 3 {
				os.Exit(0)
			}
			os.Exit(2)
		}
		res, err := scene.PackPortraits(os.Args[2])
		if err != nil {
			log.Fatalf("pack-portraits: %v", err)
		}
		out, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(out))
		return
	}

	// Respect GOMEMLIMIT if configured by the operator (do not force a 48 MiB ceiling that thrashes GC on large casts).
	cfg := config.Load()

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		log.Fatalf("open sqlite: %v", err)
	}
	defer st.Close()
	if err := st.MigrateSimTables(); err != nil {
		log.Fatalf("migrate sim tables: %v", err)
	}

	if cfg.DefaultKey != "" {
		_ = st.SaveProviderKey(cfg.DefaultProv, cfg.DefaultKey, cfg.DefaultBaseURL, cfg.DefaultModel)
	}

	wikiDir := os.Getenv("KAZUSA_WIKI_DIR")
	workspacesDir := os.Getenv("KAZUSA_WORKSPACES_DIR")
	worldDir := ""
	if wikiDir != "" {
		worldDir = filepath.Dir(filepath.Dir(wikiDir))
	}
	pluginCfg := config.LoadPluginConfig(worldDir, cfg.DataDir)
	userID, userName := "owner", "Sensei"
	if worldDir != "" {
		if raw, err := os.ReadFile(filepath.Join(worldDir, "package.json")); err == nil {
			var pkg struct {
				Kazusa struct {
					Config struct {
						User struct {
							ID   string `json:"id"`
							Name string `json:"name"`
						} `json:"user"`
					} `json:"config"`
				} `json:"kazusa"`
			}
			if json.Unmarshal(raw, &pkg) == nil {
				if pkg.Kazusa.Config.User.ID != "" {
					userID = pkg.Kazusa.Config.User.ID
				}
				if pkg.Kazusa.Config.User.Name != "" {
					userName = pkg.Kazusa.Config.User.Name
				}
			}
		}
	}
	var userPluginCfg struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if pluginCfg.Decode("user", &userPluginCfg) {
		if userPluginCfg.ID != "" {
			userID = userPluginCfg.ID
		}
		if userPluginCfg.Name != "" {
			userName = userPluginCfg.Name
		}
	}
	if worldDir != "" {
		type legacySleepRuns struct {
			Runs []struct {
				Preimages  map[string]*string `json:"preimages"`
				Postimages map[string]string  `json:"postimages"`
			} `json:"runs"`
		}
		world.ClearStaleLocks(worldDir)
		world.RecoverStarts(worldDir,
			func(id string) []world.KeptNight {
				var sr legacySleepRuns
				if !st.GetAgentJSON(id, "sleep_runs", &sr) || len(sr.Runs) == 0 {
					return nil
				}
				nights := make([]world.KeptNight, 0, len(sr.Runs))
				for _, run := range sr.Runs {
					post := make(map[string]*string, len(run.Postimages))
					for k, v := range run.Postimages {
						cp := v
						post[k] = &cp
					}
					nights = append(nights, world.KeptNight{Preimages: run.Preimages, Postimages: post})
				}
				return nights
			},
			func(id string) int {
				var sr legacySleepRuns
				if !st.GetAgentJSON(id, "sleep_runs", &sr) {
					return 0
				}
				return len(sr.Runs)
			},
		)
	}
	migStage := stage.NewManager(st)
	migSel := models.NewSelectionStore(st)
	migStats := map[string]migrations.StatToward{}
	for _, aid := range st.ListAgentIDs("stats") {
		var rec stats.FullRecord
		if st.GetAgentJSON(aid, "stats", &rec) && len(rec.Toward) > 0 {
			tw := migrations.StatToward{}
			for target, m := range rec.Toward {
				inner := make(map[string]any, len(m))
				for k, v := range m {
					inner[k] = v
				}
				tw[target] = inner
			}
			migStats[aid] = tw
		}
	}
	migLocs := map[string]migrations.LocPos{}
	for _, aid := range st.ListAgentIDs("location") {
		var lr location.LocationRecord
		if st.GetAgentJSON(aid, "location", &lr) && lr.PlaceID != "" {
			migLocs[aid] = migrations.LocPos{PlaceID: lr.PlaceID, Since: lr.Since}
		}
	}
	migFam := map[string]memory.FamiliarityRecord{}
	for _, aid := range st.ListAgentIDs("familiarity") {
		var fr memory.FamiliarityRecord
		if st.GetAgentJSON(aid, "familiarity", &fr) && len(fr) > 0 {
			migFam[aid] = fr
		}
	}
	if err := migrations.Run(st, []migrations.Migration{
		migrations.PlayAsMigration(migrations.PlayAsDeps{
			OperatorID: userID,
			WorldWiki:  wikiDir,
			OwnWikis: func() []string {
				if workspacesDir == "" {
					return nil
				}
				entries, err := os.ReadDir(workspacesDir)
				if err != nil {
					return nil
				}
				var out []string
				for _, e := range entries {
					if e.IsDir() {
						out = append(out, filepath.Join(workspacesDir, e.Name(), "wiki"))
					}
				}
				return out
			},
			IsAgent: func(id string) bool {
				if id == "" {
					return false
				}
				if _, ok := st.GetCharacter(id); ok {
					return true
				}
				if workspacesDir != "" {
					if fi, err := os.Stat(filepath.Join(workspacesDir, id)); err == nil && fi.IsDir() {
						return true
					}
				}
				return false
			},
			Stats:       migStats,
			Locations:   migLocs,
			Familiarity: migFam,
			SaveStats: func(agentID string, toward migrations.StatToward) error {
				var rec stats.FullRecord
				_ = st.GetAgentJSON(agentID, "stats", &rec)
				nextToward := make(map[string]map[string]stats.StatEntry, len(toward))
				for target, m := range toward {
					inner := make(map[string]stats.StatEntry, len(m))
					for k, v := range m {
						if ve, ok := v.(stats.StatEntry); ok {
							inner[k] = ve
						}
					}
					nextToward[target] = inner
				}
				rec.Toward = nextToward
				return st.SetAgentJSON(agentID, "stats", rec)
			},
			SaveLocation: func(agentID string, pos migrations.LocPos) error {
				return st.SetAgentJSON(agentID, "location", location.LocationRecord{PlaceID: pos.PlaceID, Since: pos.Since})
			},
			SaveFamiliarity: func(agentID string, rec memory.FamiliarityRecord) error {
				return st.SetAgentJSON(agentID, "familiarity", rec)
			},
			OldChats: func() int {
				var chats []map[string]any
				_ = st.GetWorldJSON("chats", &chats)
				n := 0
				for _, ch := range chats {
					if cid, _ := ch["id"].(string); strings.Contains(cid, userID) {
						n++
					}
				}
				return n
			},
			Playing: func() string {
				if id, ok := migStage.Playing(userID); ok {
					return id
				}
				return ""
			},
			Play: func(id string) error {
				return migStage.PlayAsPlayer(id, userID, userName, time.Now().UnixMilli(), false)
			},
		}),
		migrations.AronaInWorldMigration(migrations.AronaInWorldDeps{
			Face: func() string {
				if wikiDir != "" {
					if f := core.ReadFace(filepath.Dir(filepath.Dir(wikiDir))); f != "" {
						return f
					}
				}
				return "arona"
			},
			HasPage: func(id string) bool {
				if id == "" || wikiDir == "" {
					return false
				}
				_, err := os.Stat(filepath.Join(wikiDir, "characters", id+".md"))
				return err == nil
			},
			WorkspaceOf: func(id string) string { return filepath.Join(workspacesDir, id) },
			KeepModel: func(id string) (bool, error) {
				ov := migSel.Overrides(id)
				if ov.Model == "" && ov.Thinking == "" {
					return false, nil
				}
				consoleScope := "console"
				if cur := migSel.Overrides(consoleScope); cur.Model != "" || cur.Thinking != "" {
					return false, nil
				}
				if _, err := migSel.Update(consoleScope, models.ModelSelection{Model: ov.Model, Thinking: ov.Thinking}); err != nil {
					return false, err
				}
				return true, nil
			},
		}),
	}); err != nil {
		log.Printf("[migrations] warning: %v", err)
	}
	wm := location.NewWorldMap()
	world.SeedDefaultIfEmpty(wikiDir, st, wm)

	simWorld := sim.NewWorld(st)
	llm := providers.NewClient(cfg.MaxConcurrent)
	tts := voices.NewClient(cfg.TTSBaseURL, cfg.TTSAPIKey)
	discord := bridges.NewDiscordBridge(st, simWorld)
	stg := stage.NewManager(st)
	traces := perception.NewTraceRing()
	engine := messaging.NewEngine(cfg, st, simWorld, llm, wm, stg, traces, wikiDir)

	msgDB, err := messaging.OpenMessageDB(filepath.Join(cfg.DataDir, "messages.sqlite"))
	if err != nil {
		log.Fatalf("open messages fts db: %v", err)
	}
	defer msgDB.Close()
	percStores := perception.OpenPerceptionStoresAt(st, filepath.Join(cfg.DataDir, "decisions.sqlite"))
	defer percStores.Close()
	decDB, err := percStores.DB()
	if err != nil {
		log.Printf("[perception] warning: open decisions db: %v", err)
	}
	memIdx, err := memory.OpenIndexDB(filepath.Join(cfg.DataDir, "memory_index.sqlite"))
	if err != nil {
		log.Fatalf("open memory fts db: %v", err)
	}
	defer memIdx.Close()
	if wikiDir != "" {
		if n, err := memIdx.ReindexWikiDir("world", wikiDir); err == nil {
			log.Printf("[memory] indexed %d wiki pages into FTS5", n)
		}
	}
	pCfg := perception.DefaultConfig()
	pluginCfg.Decode("perception", &pCfg)
	brainSlots := perception.NewBrainSlots(nil)
	sysAgentID := "arona"
	if wikiDir != "" {
		if raw, err := os.ReadFile(filepath.Join(filepath.Dir(filepath.Dir(wikiDir)), "package.json")); err == nil {
			var pkg struct {
				Kazusa struct {
					SystemAgent string `json:"systemAgent"`
				} `json:"kazusa"`
			}
			if json.Unmarshal(raw, &pkg) == nil && pkg.Kazusa.SystemAgent != "" {
				sysAgentID = pkg.Kazusa.SystemAgent
			}
		}
	}
	// Match perception/run-limits.ts:81-91 & stage/stage.ts:178:
	// - isSystemAgent grants system-agent limits (7200s / 50 calls).
	// - isPlayed checks ONLY whether a human player took them over (PlayedBy != ""), NEVER offstage!
	limiter := perception.NewRunLimiter(
		pCfg,
		func(id string) bool { return sysAgentID != "" && id == sysAgentID },
		func(id string) bool { return stg.Get(id).PlayedBy != "" },
	)
	percEngine := perception.NewPerceptionEngine(pCfg, st, decDB, brainSlots, limiter, func() int64 {
		_, _, s := simWorld.State()
		return int64(s * 1000)
	})
	startAre, startSet, clearAlwaysKnew := memory.NewStartingFriends(workspacesDir)
	friends := messaging.NewFriendsManager(st, startAre)
	friends.SetStarter(startSet)
	msgStore, err := messaging.OpenMessageStore(messaging.MessageStoreOptions{
		Path: filepath.Join(cfg.DataDir, "messaging_v4.sqlite"),
		Now:  func() int64 { _, _, s := simWorld.State(); return int64(s * 1000) },
	})
	if err != nil {
		log.Fatalf("open messaging v4 store: %v", err)
	}
	defer msgStore.Close()
	msgSvc := messaging.NewService(messaging.MessagingDeps{
		Store:   msgStore,
		Friends: friends,
		NowSimMS: func() int64 {
			_, _, s := simWorld.State()
			return int64(s * 1000)
		},
		PlaceOf: func(agentID string) (messaging.PlaceRef, bool) {
			if !stg.IsOnstage(agentID) {
				return messaging.PlaceRef{}, false
			}
			var rec location.LocationRecord
			placeID := ""
			if st.GetAgentJSON(agentID, "location", &rec) && (rec.PlaceID != "" || rec.Trip != nil) {
				if rec.Trip != nil {
					_, _, sec := simWorld.State()
					pos := location.PositionAt(rec, int64(sec*1000))
					if pos.Kind == "traveling" {
						return messaging.PlaceRef{}, false
					}
					placeID = pos.PlaceID
				} else {
					placeID = rec.PlaceID
				}
			}
			if placeID == "" {
				if c, ok := st.GetCharacter(agentID); ok && c.Location != "" {
					placeID = c.Location
				}
			}
			if placeID == "" {
				return messaging.PlaceRef{}, false
			}
			return messaging.PlaceRef{PlaceID: placeID, Title: wm.PlaceLabel(placeID)}, true
		},
		WayOf: func(agentID string) (messaging.PlaceRef, bool) {
			if !stg.IsOnstage(agentID) {
				return messaging.PlaceRef{}, false
			}
			var rec location.LocationRecord
			if !st.GetAgentJSON(agentID, "location", &rec) || rec.Trip == nil {
				return messaging.PlaceRef{}, false
			}
			_, _, sec := simWorld.State()
			pos := location.PositionAt(rec, int64(sec*1000))
			if pos.Kind != "traveling" || pos.Trip == nil {
				return messaging.PlaceRef{}, false
			}
			return messaging.PlaceRef{
				PlaceID: "way:" + pos.Trip.TaskID,
				Title:   "On the way to " + wm.PlaceLabel(pos.Trip.To),
			}, true
		},
		NameOf: func(id string) string {
			if id == "" || id == "owner" || id == "user:sensei" || id == userID {
				return userName
			}
			if name, ok := st.GetCharacterName(id); ok {
				return name
			}
			return id
		},
		ConsoleMember: func() string {
			if wikiDir != "" {
				worldDir := filepath.Dir(filepath.Dir(wikiDir))
				if face := core.ReadFace(worldDir); face != "" {
					return face
				}
			}
			return sysAgentID
		},
	})
	statsPath := core.SharedDir(cfg.DataDir, "stats.json")
	if wikiDir != "" {
		statsPath = filepath.Join(filepath.Dir(wikiDir), "stats.json")
	}
	engine.AttachRuntime(memIdx, percEngine, stats.NewCatalogFile(statsPath, nil), workspacesDir)

	discordToken := cfg.DiscordToken
	if discordToken == "" {
		_ = st.GetWorldJSON("discord_bot_token", &discordToken)
	}
	if discordToken != "" {
		if err := discord.Start(discordToken); err != nil {
			log.Printf("[discord] startup warning: %v", err)
		}
	}
	defer discord.Stop()

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	lifetime := core.NewLifetime()
	lifetime.Follow(sigCtx)
	ctx := lifetime.Context()

	go simWorld.Run(ctx)
	// Unified simulation now runs exclusively through taskman + perception + runCharacterTurn
	// (avoids legacy engine.RunLoop duplicate LLM turns & non-v4 writes).

	// Match #291 (`models/ready.ts`): gate automated model calls until startup catalog read finishes.
	modelsDone := models.ModelsLoading()
	percEngine.SetModelsReady(models.ModelsReady)
	messaging.SetChunkIndexModelsReady(models.ModelsReady)
	rt := runtime.New()
	api := httpapi.NewServer(cfg, st, simWorld, wm, engine, stg, traces, llm, tts, discord, wikiDir, workspacesDir)
	api.SetModelsReady(models.ModelsReady)
	api.AttachPhase1Engines(msgDB, friends, memIdx, percEngine)
	api.AttachAlwaysKnewClearer(clearAlwaysKnew)
	api.AttachMessagingService(msgStore, msgSvc)
	api.AttachDecisionDB(decDB)
	go func() {
		defer modelsDone()
		// Match #291 (`models/register.ts`): START_RETRY_MS = [0,1,2,4,8]s bounded by START_LIMIT_MS = 60s.
		warmCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		type provTarget struct {
			baseURL string
			apiKey  string
		}
		targets := make([]provTarget, 0, 4)
		seen := map[string]bool{}
		addTarget := func(baseURL, apiKey string) {
			u := strings.TrimSpace(baseURL)
			if u == "" || seen[u] {
				return
			}
			seen[u] = true
			targets = append(targets, provTarget{baseURL: u, apiKey: apiKey})
		}
		if cfg.DefaultBaseURL != "" {
			addTarget(cfg.DefaultBaseURL, cfg.DefaultKey)
		}
		if configured, err := st.ListConfiguredProviders(); err == nil {
			for _, pid := range configured {
				if key, baseURL, _, ok := st.GetProviderKey(pid); ok && baseURL != "" {
					addTarget(baseURL, key)
				}
			}
		}
		sel := models.NewSelectionStore(st).Read("")
		for _, ref := range []string{sel.Model, sel.Decision, sel.Embedding, sel.Picture} {
			if pid, _, ok := strings.Cut(strings.TrimSpace(ref), "/"); ok && pid != "" {
				if key, baseURL, _, ok := st.GetProviderKey(pid); ok && baseURL != "" {
					addTarget(baseURL, key)
				}
			}
		}
		if len(targets) == 0 {
			return
		}
		retryDelays := []time.Duration{0, 1 * time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}
		for _, d := range retryDelays {
			if d > 0 {
				t := time.NewTimer(d)
				select {
				case <-warmCtx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
			allOK := true
			for _, tgt := range targets {
				if warmCtx.Err() != nil {
					return
				}
				res := providers.LookUp(warmCtx, tgt.baseURL, tgt.apiKey, nil)
				if res.Problem != "" || len(res.Models) == 0 {
					allOK = false
				}
			}
			if allOK {
				return
			}
		}
	}()
	models.OnceModelsReady(func() {
		go percEngine.Resume()
	})
	if wikiDir != "" {
		vecPath := filepath.Join(filepath.Dir(wikiDir), "memory-vectors.sqlite")
		if vs, err := memory.OpenVectorStore(vecPath); err == nil {
			defer vs.Close()
			api.AttachVectorStore(vs)
			log.Printf("[vectors] opened read-only vector store (%d embeddings)", vs.TotalCount())
		}
	}
	debug.FreeOSMemory()
	api.AttachBrainSlots(brainSlots)
	api.AttachRunLimiter(limiter)
	recEnv := strings.ToLower(strings.TrimSpace(os.Getenv("KAZUSA_RECORD")))
	recEnabled := recEnv == "1" || recEnv == "true" || recEnv == "yes" || recEnv == "on"
	recDir := strings.TrimSpace(os.Getenv("KAZUSA_RECORD_DIR"))
	if recDir == "" {
		recDir = filepath.Join(cfg.DataDir, "recordings")
	}
	api.AttachRecorder(recorder.New(recDir, recEnabled))
	api.AttachRuntime(rt)
	defer api.StopStoriesRunner()
	// Match index.ts:703-715: auto-play `defaultUserCharacter` on an untouched world when nobody is playing yet.
	if wikiDir != "" {
		worldDir := filepath.Dir(filepath.Dir(wikiDir))
		if wp, ok := world.ReadWorldPackage(worldDir); ok && wp.Kazusa.DefaultUserCharacter != "" {
			anyPlayed := false
			if chars, cerr := st.ListCharacters(); cerr == nil {
				for _, c := range chars {
					if stg.Get(c.ID).PlayedBy != "" {
						anyPlayed = true
						break
					}
				}
			}
			if !anyPlayed {
				_, _, simSec := simWorld.State()
				_ = stg.PlayAsPlayer(wp.Kazusa.DefaultUserCharacter, userID, userName, int64(simSec*1000), false)
			}
		}
	}
	handler := api.Handler()
	percEngine.Recover()
	rt.Start(ctx)
	defer rt.Stop()
	if pprofAddr := strings.TrimSpace(os.Getenv("KAZUSA_PPROF_ADDR")); pprofAddr != "" {
		pmux := http.NewServeMux()
		pmux.HandleFunc("/debug/pprof/", pprof.Index)
		pmux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
		pmux.HandleFunc("/debug/pprof/profile", pprof.Profile)
		pmux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
		pmux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		go func() {
			log.Printf("[pprof] listening on %s", pprofAddr)
			if err := http.ListenAndServe(pprofAddr, pmux); err != nil {
				log.Printf("[pprof] server error: %v", err)
			}
		}()
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("kazusa-go listening on :%s (db=%s, maxLLM=%d)", cfg.Port, cfg.DBPath(), cfg.MaxConcurrent)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server: %v", err)
		}
	}()

	<-ctx.Done()
	lifetime.NoteShutdown("signal")
	log.Println("shutting down kazusa-go...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}
