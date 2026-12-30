package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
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
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	"github.com/f1yingbanana/kazusa-go/internal/runtime"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

func main() {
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
	if err := migrations.Run(st, []migrations.Migration{
		migrations.PlayAsMigration(migrations.PlayAsDeps{
			OperatorID: "owner",
			WorldWiki:  wikiDir,
		}),
		migrations.AronaInWorldMigration(migrations.AronaInWorldDeps{
			Face: func() string { return "arona" },
			HasPage: func(id string) bool {
				return os.Getenv("KAZUSA_CLEAN_LEGACY_FILES") == "1" && workspacesDir != "" && id != ""
			},
			WorkspaceOf: func(id string) string { return filepath.Join(workspacesDir, id) },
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
	decDB, err := perception.OpenDecisionDatabase(filepath.Join(cfg.DataDir, "decisions.sqlite"))
	if err != nil {
		log.Fatalf("open decisions db: %v", err)
	}
	defer decDB.Close()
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
	friends := messaging.NewFriendsManager(st, memory.NewAlwaysKnew(workspacesDir))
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
			var rec location.LocationRecord
			placeID := ""
			if st.GetAgentJSON(agentID, "location", &rec) && rec.PlaceID != "" {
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
				if chars, err := st.ListCharacters(); err == nil {
					for _, c := range chars {
						if c.ID == agentID && c.Location != "" {
							placeID = c.Location
							break
						}
					}
				}
			}
			if placeID == "" {
				return messaging.PlaceRef{}, false
			}
			return messaging.PlaceRef{PlaceID: placeID, Title: wm.PlaceLabel(placeID)}, true
		},
		NameOf: func(id string) string {
			if id == "" || id == "owner" || id == "user:sensei" {
				return "Sensei"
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
	statsPath := filepath.Join(cfg.DataDir, "shared", "stats.json")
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

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go simWorld.Run(ctx)
	// Unified simulation now runs exclusively through taskman + perception + runCharacterTurn
	// (avoids legacy engine.RunLoop duplicate LLM turns & non-v4 writes).

	rt := runtime.New()
	api := httpapi.NewServer(cfg, st, simWorld, wm, engine, stg, traces, llm, tts, discord, wikiDir, workspacesDir)
	api.AttachPhase1Engines(msgDB, friends, memIdx, percEngine)
	api.AttachMessagingService(msgStore, msgSvc)
	api.AttachDecisionDB(decDB)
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
				_ = stg.PlayAsPlayer(wp.Kazusa.DefaultUserCharacter, "owner", "Sensei", int64(simSec*1000), false)
			}
		}
	}
	handler := api.Handler()
	percEngine.Recover()
	rt.Start(ctx)
	defer rt.Stop()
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
	log.Println("shutting down kazusa-go...")
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutCtx)
}
