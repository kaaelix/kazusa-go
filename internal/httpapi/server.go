package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/bridges"
	"github.com/f1yingbanana/kazusa-go/internal/clock"
	"github.com/f1yingbanana/kazusa-go/internal/config"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/core"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/draw"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/machine"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/milestones"
	"github.com/f1yingbanana/kazusa-go/internal/models"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/recorder"
	krt "github.com/f1yingbanana/kazusa-go/internal/runtime"
	"github.com/f1yingbanana/kazusa-go/internal/sentpictures"
	"github.com/f1yingbanana/kazusa-go/internal/sim"
	"github.com/f1yingbanana/kazusa-go/internal/stage"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/stickers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/stories"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
	"github.com/f1yingbanana/kazusa-go/internal/world"
)

type Server struct {
	cfg           config.Config
	store         *store.Store
	world         *sim.World
	clk           *clock.Clock
	desiresSvc    *desires.Service
	worldMap      *location.WorldMap
	engine        *messaging.Engine
	floors        *messaging.Floors
	msgDB         *messaging.MessageDB
	msgStore      *messaging.MessageStore
	msgSvc        *messaging.Service
	friends       *messaging.FriendsManager
	memIndex      *memory.IndexDB
	fullMemIdx      *memory.MemoryIndex
	fullMemMu       sync.Mutex
	clearAlwaysKnew func()
	familiarityMu   sync.Mutex
	statsMu         sync.Mutex
	statsCatMu      sync.Mutex
	statsCat        *stats.CatalogFile
	statsCatPath    string
	taskWakeGenMu   sync.Mutex
	taskWakeGen     map[string]uint64
	embedRunMu    sync.Mutex
	embedRunning  bool
	embedAgain    bool
	embedSvc      *memory.EmbeddingModelsService
	picDescriber  *sentpictures.Describer
	vecStore      *memory.VectorStore
	storiesRunner *stories.Runner
	storiesMu     sync.Mutex
	startKeptMu   sync.Mutex
	startKept     map[string]bool
	askedMu       sync.Mutex
	askedUnknown  map[string]map[string]bool
	perception    *perception.PerceptionEngine
	decDB         *perception.DecisionDatabase
	rt            *krt.Runtime
	slots         *perception.BrainSlots
	limiter       *perception.RunLimiter
	cont          *perception.Continuations
	turns          *core.TurnTracker
	ledger         *core.LedgerStore
	userSettings   *core.UserSettingsStore
	userSettingsMu sync.Mutex
	bridgeLinkMu   sync.Mutex
	modelsReady    func() bool
	simSettings   *perception.SimulationSettingsStore
	simSettingsMu sync.Mutex
	taskWakes     *taskman.WakeSchedule
	arrivalWakes  *taskman.WakeSchedule
	fullMap       *location.FullWorldMap
	fullMapMu     sync.RWMutex
	turnQ         *turnScheduler
	stage         *stage.Manager
	absence       *stage.Absence
	traces        *perception.TraceRing
	llm           *providers.Client
	rec           *recorder.Recorder
	tts            *voices.Client
	clipCache      *voices.ClipCache
	clipCacheMu    sync.Mutex
	voiceFlightMu  sync.Mutex
	voiceFlight    map[string]*voiceFlightCall
	speechGivenMu  sync.Mutex
	speechGiven    map[string]string
	speechLoadMu   sync.Mutex
	tripArriveMu   sync.Mutex
	voiceMoments   *voices.MomentTracker
	voiceMomentsMu sync.Mutex
	recordsFromMu  sync.Mutex
	recordsFrom    map[string]int64
	silenceMu      sync.Mutex
	silenceTimers  map[string]*time.Timer
	ghWorldMu      sync.Mutex
	ghWorldAt      time.Time
	ghWorld        *bridges.WorldOnGitHub
	milestonesMu   sync.Mutex
	milestones     *milestones.Manager
	modelSelMu     sync.Mutex
	modelSel       *models.SelectionStore
	pluginCfgMu    sync.Mutex
	pluginCfg      *config.PluginConfig
	sharedWorldMu  sync.Mutex
	sharedWorld    *location.SharedWorld
	departuresMu   sync.Mutex
	departuresSeen map[string][]seenDeparture
	pauseTrackerMu sync.Mutex
	pauseTracker   *providers.PauseTracker
	closingsMu     sync.Mutex
	closings       *perception.BrainClosingsStore
	ctxSettingsMu  sync.Mutex
	ctxSettings    *contextengine.SettingsStore
	rubricCacheMu  sync.Mutex
	rubricCache    map[string]cachedRubric
	ownCatalog     *models.OwnCatalogTracker
	playMu         sync.Mutex
	machWatchMu    sync.Mutex
	machWatch      *machine.MachineWatch
	discord        *bridges.DiscordBridge
	nextURL       string
	wikiDir       string
	workspacesDir string
}

// selectionStore returns the single shared SelectionStore so all routes observe fresh writes.
func (s *Server) selectionStore() *models.SelectionStore {
	s.modelSelMu.Lock()
	defer s.modelSelMu.Unlock()
	if s.modelSel == nil {
		s.modelSel = models.NewSelectionStore(s.store)
	}
	return s.modelSel
}

func (s *Server) invalidateStartingModels() {
	if s.store == nil {
		return
	}
	_ = s.store.SetWorldJSON("model_starting", "")
	_ = s.store.SetWorldJSON("model_starting_console", "")
}

func (s *Server) providerPause() *providers.PauseTracker {
	s.pauseTrackerMu.Lock()
	defer s.pauseTrackerMu.Unlock()
	if s.pauseTracker == nil {
		s.pauseTracker = providers.NewPauseTracker()
	}
	return s.pauseTracker
}

type cachedRubric struct {
	path   string
	mtime  int64
	rubric *perception.PerceptionRubric
}

func (s *Server) contextSettingsStore() *contextengine.SettingsStore {
	s.ctxSettingsMu.Lock()
	defer s.ctxSettingsMu.Unlock()
	if s.ctxSettings == nil {
		s.ctxSettings = contextengine.NewSettingsStore(s.store)
	}
	return s.ctxSettings
}

func (s *Server) closingsStore() *perception.BrainClosingsStore {
	s.closingsMu.Lock()
	defer s.closingsMu.Unlock()
	if s.closings == nil {
		s.closings = perception.NewBrainClosingsStore(s.store)
	}
	return s.closings
}

func (s *Server) ownCatalogTracker() *models.OwnCatalogTracker {
	s.modelSelMu.Lock()
	defer s.modelSelMu.Unlock()
	if s.ownCatalog == nil {
		s.ownCatalog = models.NewOwnCatalogTracker()
	}
	return s.ownCatalog
}

func (s *Server) machineWatch() *machine.MachineWatch {
	s.machWatchMu.Lock()
	defer s.machWatchMu.Unlock()
	if s.machWatch == nil {
		s.machWatch = machine.NewMachineWatch()
		s.machWatch.Add(time.Now().UnixMilli(), machine.ReadMachine(s.cfg.DataDir, ""))
	}
	return s.machWatch
}

// startSharedWorldWatcher starts `location.OpenSharedWorld` watching wikiDir & backdrops
// for external disk edits, auto-reloading `s.fullMap` and broadcasting `places` SSE (`location/world.ts`).
func (s *Server) startSharedWorldWatcher() {
	if s.wikiDir == "" {
		return
	}
	s.sharedWorldMu.Lock()
	if s.sharedWorld != nil {
		s.sharedWorldMu.Unlock()
		return
	}
	sw := location.OpenSharedWorld(s.wikiDir, location.WorldHandlers{
		Warn: func(msg string) {
			fmt.Fprintf(os.Stderr, "[location-watch] %s\n", msg)
		},
		OnChange: func(ch location.WorldChange) {
			if ch.After != nil && ch.After.Map != nil {
				s.fullMapMu.Lock()
				s.fullMap = ch.After.Map
				s.fullMapMu.Unlock()
			} else {
				s.invalidateFullMap()
			}
			// Relocate characters & update trips/huddles on map rename or removal (`location/register.ts:1138-1194`).
			if ch.Before != nil {
				s.relocateCharactersForWorldChange(ch)
			}
			s.invalidateFullMemoryIndex()
			if s.world != nil {
				s.world.Broadcast("places", nil, nil)
			}
		},
	}, 5*time.Second)
	s.sharedWorld = sw
	if cur := sw.Current(); cur != nil && cur.Map != nil {
		s.fullMapMu.Lock()
		s.fullMap = cur.Map
		s.fullMapMu.Unlock()
	}
	s.sharedWorldMu.Unlock()
}

func (s *Server) stopSharedWorldWatcher() {
	s.sharedWorldMu.Lock()
	sw := s.sharedWorld
	s.sharedWorld = nil
	s.sharedWorldMu.Unlock()
	if sw != nil {
		sw.Close()
	}
}

func (s *Server) AttachBrainSlots(slots *perception.BrainSlots) {
	s.slots = slots
}

func (s *Server) AttachRunLimiter(rl *perception.RunLimiter) {
	s.limiter = rl
}

func (s *Server) AttachRecorder(rec *recorder.Recorder) {
	s.rec = rec
	if rec == nil || !rec.Enabled() {
		return
	}
	var roots []recorder.MemoryRoot
	if s.workspacesDir != "" {
		roots = append(roots, recorder.MemoryRoot{
			Dir:   s.workspacesDir,
			Label: "workspaces",
			Keep:  recorder.CharacterMemory,
		})
	}
	if s.wikiDir != "" {
		roots = append(roots, recorder.MemoryRoot{
			Dir:   s.wikiDir,
			Label: "wiki",
			Keep:  recorder.Markdown,
		})
	}
	if len(roots) > 0 {
		rec.WatchMemoryWithClock(roots, s.currentSimMS)
	}
	recorder.SetCallSink(func(call recorder.OwnCall) {
		entry := map[string]any{
			"wallTime": time.Now().UnixMilli(),
			"simTime":  s.currentSimMS(),
			"kind":     call.Kind,
			"model":    call.Model,
		}
		if call.AgentID != "" {
			entry["agentId"] = call.AgentID
		}
		if call.Provider != "" {
			entry["provider"] = call.Provider
		}
		for k, v := range call.Extra {
			entry[k] = v
		}
		rec.RecordCall(entry)
	})
	recorder.SetWriteSink(func(file, text string) {
		rec.Written(file, text, s.currentSimMS())
	})
}

// SetModelsReady wires the optional startup model-readiness gate (`models/ready.ts`, #291).
func (s *Server) SetModelsReady(fn func() bool) {
	s.modelsReady = fn
	if fn != nil && !fn() {
		models.OnceModelsReady(func() {
			go s.drainAllDeferredStimuli()
		})
	}
}

func (s *Server) AttachVectorStore(vs *memory.VectorStore) {
	s.vecStore = vs
}

func (s *Server) milestonesMgr() *milestones.Manager {
	s.milestonesMu.Lock()
	defer s.milestonesMu.Unlock()
	if s.milestones == nil && s.store != nil {
		s.milestones = milestones.NewManager(s.store)
	}
	return s.milestones
}

func (s *Server) AttachMessagingService(ms *messaging.MessageStore, svc *messaging.Service) {
	s.msgStore = ms
	s.msgSvc = svc
	if ms != nil {
		s.ensureStoriesRunner()
	}
	if svc != nil {
		svc.SetJustLeft(s.justLeftFor)
		s.initSpeechHooks()
		go svc.FlushOutbox(context.Background(), s.castRosterMap())
		svc.OnEvent(func(ev messaging.MessagingEvent) {
			if s.world == nil {
				return
			}
			switch ev.Type {
			case "chats":
				if ev.ChatID != "" {
					s.world.Broadcast("chat.created", ev.Members, map[string]any{"chatId": ev.ChatID})
				}
			case "message":
				// Forward system/action notices (leaves the chat, has left, joins, adds, renames, steps back)
				// directly to SSE so UI shows them live without duplicating regular speech broadcasts.
				if ev.Delivery != nil && ev.Delivery.Params.Type == "action" {
					cm := messaging.ClientMessage(*ev.Delivery, nil)
					msgMap := map[string]any{
						"id":         cm.ID,
						"requestId":  cm.RequestID,
						"sequence":   cm.Sequence,
						"senderId":   cm.SenderID,
						"senderName": cm.SenderName,
						"text":       cm.Text,
						"type":       "action",
						"timestamp":  cm.Timestamp,
					}
					if cm.Face != nil && cm.Face.Name != "" {
						msgMap["face"] = map[string]string{"name": cm.Face.Name}
					}
					s.world.Broadcast("message.sent", ev.Delivery.Audience, map[string]any{
						"chatId":  ev.Delivery.ChatID,
						"message": msgMap,
					})
				}
				// Forward outbound messages to linked Discord channels (`bridges/bridge.ts:242-279`).
				// Guests stay as their original Discord message (`core.IsGuest(d.Sender)` skipped);
				// linked players' Discord messages are deleted by `Incoming` and reposted here as their character.
				if ev.Delivery != nil && s.discord != nil && s.discord.Core() != nil {
					d := *ev.Delivery
					if !core.IsGuest(d.Sender) && (!strings.HasPrefix(d.ChatID, "direct:") || len(d.Audience) >= 2) {
						txt := strings.TrimSpace(d.Params.Text)
						var outFile *bridges.OutgoingFile
						switch d.Params.Type {
						case "voice":
							if txt != "" {
								txt = "🎤 " + txt
							}
						case "action":
							if txt != "" {
								txt = "*" + txt + "*"
							}
						case "sticker":
							if d.Params.Sticker != nil && d.Params.Sticker.Name != "" {
								if ws := s.safeWorkspaceDir(d.Sender); ws != "" {
									sset := stickers.ReadStickers(ws)
									if st, ok := sset.Stickers[d.Params.Sticker.Name]; ok {
										if data, ok := draw.PictureBytes(draw.PictureSource{File: st.File, Patch: st.Patch, Cut: st.Cut}); ok && len(data) > 0 {
											ext := ".webp"
											if !draw.IsDrawn(draw.PictureSource{File: st.File, Patch: st.Patch, Cut: st.Cut}) && filepath.Ext(st.File) != "" {
												ext = filepath.Ext(st.File)
											}
											outFile = &bridges.OutgoingFile{Name: st.Name + ext, Data: data}
											txt = ""
										} else {
											fmt.Fprintf(os.Stderr, "[discord] bridge: sticker %q for %s could not be drawn\n", st.Name, d.Sender)
										}
									}
								}
							}
						case "picture":
							if d.Params.Picture != "" {
								if ref, ok := sentpictures.ParseSentPictureName(d.Params.Picture); ok {
									pdir := filepath.Join(s.cfg.DataDir, ".state", "kazusa", "sent-pictures")
									if data, err := os.ReadFile(sentpictures.SentPictureFile(ref, pdir)); err == nil && len(data) > 0 {
										outFile = &bridges.OutgoingFile{Name: d.Params.Picture, Data: data}
									}
								}
							}
						}
						if txt != "" || outFile != nil {
							s.discord.Core().Outgoing(d.ChatID, d.ID, bridges.OutgoingLine{
								Name:      d.SenderName,
								AvatarURL: s.avatarURLForDiscord(d.Sender),
								Text:      txt,
								File:      outFile,
							})
						}
					}
				}
			case "typing":
				if ev.Typing != nil {
					s.world.Broadcast("typing", ev.Audience, map[string]any{"typing": ev.Typing})
					if ev.Typing.SenderID != "" {
						s.world.Broadcast("status", []string{ev.Typing.SenderID}, map[string]any{"id": ev.Typing.SenderID})
					}
					if s.discord != nil && s.discord.Core() != nil && ev.Typing.ChatID != "" {
						if ev.Typing.IsTyping {
							s.discord.Core().Typing(ev.Typing.ChatID, ev.Typing.SenderID, bridges.DefaultTypingTTL)
						} else {
							s.discord.Core().StopTyping(ev.Typing.ChatID, ev.Typing.SenderID)
						}
					}
				}
			case "read":
				if ev.Read != nil {
					s.world.Broadcast("read", ev.Audience, map[string]any{"read": ev.Read})
				}
			case "friends":
				if len(ev.Members) > 0 {
					s.world.Broadcast("friends", ev.Members, map[string]any{"pair": ev.Members})
				}
			}
		})
		s.initPerceptionWiring()
		s.initDiscordBridge()
	}
}

func (s *Server) sharedClipCache() *voices.ClipCache {
	s.clipCacheMu.Lock()
	defer s.clipCacheMu.Unlock()
	if s.clipCache == nil {
		s.clipCache = voices.NewClipCache(s.cfg.DataDir)
	}
	return s.clipCache
}

func (s *Server) voiceProviderConfig(provider string) (baseURL, apiKey string) {
	prov := strings.ToLower(strings.TrimSpace(provider))
	if s.store != nil && prov != "" {
		if k, addr, _, ok := s.store.GetProviderKey(prov); ok {
			apiKey = k
			baseURL = addr
		}
		if baseURL == "" {
			var addrs map[string]string
			if s.store.GetWorldJSON("provider_addresses", &addrs) {
				if a := strings.TrimSpace(addrs[prov]); a != "" {
					baseURL = a
				} else if prov == "speechcpp" && strings.TrimSpace(addrs["speech-cpp"]) != "" {
					baseURL = strings.TrimSpace(addrs["speech-cpp"])
				}
			}
		}
		var cps []providers.CustomProvider
		if s.store.GetWorldJSON("custom_providers", &cps) {
			for _, cp := range cps {
				if strings.EqualFold(cp.ID, prov) {
					if baseURL == "" {
						baseURL = cp.Address
					}
					break
				}
			}
		}
	}
	if apiKey == "" && prov != "" {
		apiKey = os.Getenv(strings.ToUpper(strings.ReplaceAll(prov, "-", "_")) + "_API_KEY")
	}
	if baseURL == "" {
		switch prov {
		case "openrp":
			baseURL = "https://openrp.ai/api/v1"
		case "openai":
			baseURL = "https://api.openai.com/v1"
		case "google", "gemini":
			baseURL = "https://generativelanguage.googleapis.com/v1beta"
		case "speechcpp", "speech-cpp", "irodori":
			baseURL = s.cfg.TTSBaseURL
		}
	}
	return baseURL, apiKey
}

// avatarURLForDiscord resolves a character's public raw GitHub avatar URL, cached 60s
// matching kazusa-ref `bridges/pictures.ts:44-70`.
func (s *Server) avatarURLForDiscord(agentID string) string {
	ws := s.safeWorkspaceDir(agentID)
	if ws == "" || s.wikiDir == "" {
		return ""
	}
	worldDir := filepath.Dir(filepath.Dir(s.wikiDir))
	s.ghWorldMu.Lock()
	if s.ghWorldAt.IsZero() || time.Since(s.ghWorldAt) > time.Minute {
		if w, ok := bridges.LookupWorldOnGitHub(worldDir); ok {
			cp := w
			s.ghWorld = &cp
		} else {
			s.ghWorld = nil
		}
		s.ghWorldAt = time.Now()
	}
	gh := s.ghWorld
	s.ghWorldMu.Unlock()
	if gh == nil {
		return ""
	}
	for _, ext := range []string{"webp", "png", "jpg", "jpeg", "gif", "avif"} {
		cand := filepath.Join(ws, "avatar."+ext)
		if _, err := os.Stat(cand); err == nil {
			return bridges.RawGitHubURL(*gh, cand)
		}
	}
	return ""
}

// fetchAndDescribeDiscordPicture fetches an attached image from Discord CDN, saves it into
// `.state/kazusa/sent-pictures`, and describes it via `s.picDescriber` (`bridges/register.ts:103-130,223-233`).
func (s *Server) fetchAndDescribeDiscordPicture(ctx context.Context, pic *bridges.IncomingPicture, caption string) (string, string, error) {
	if pic == nil || strings.TrimSpace(pic.URL) == "" {
		return "", "", nil
	}
	if s.picDescriber == nil {
		return "", "", fmt.Errorf("picture description is not configured")
	}
	u, err := url.Parse(strings.TrimSpace(pic.URL))
	if err != nil || u.Scheme != "https" || (u.Hostname() != "cdn.discordapp.com" && u.Hostname() != "media.discordapp.net") {
		return "", "", fmt.Errorf("not a Discord attachment host")
	}
	client := &http.Client{
		Timeout: 30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("Discord answered %d", resp.StatusCode)
	}
	const maxBytes = 10 << 20
	if resp.ContentLength > maxBytes {
		return "", "", fmt.Errorf("the picture is too big")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return "", "", err
	}
	if len(data) > maxBytes {
		return "", "", fmt.Errorf("the picture is too big")
	}
	pdir := filepath.Join(s.cfg.DataDir, ".state", "kazusa", "sent-pictures")
	ref, ok, err := sentpictures.KeepSentPicture(data, "", pdir)
	if err != nil || !ok {
		return "", "", fmt.Errorf("that isn't a picture Kazusa takes")
	}
	desc, err := s.picDescriber.Describe(ctx, ref, caption)
	if err != nil {
		return "", "", err
	}
	return sentpictures.SentPictureName(ref), desc, nil
}

func (s *Server) initDiscordBridge() {
	if s.discord == nil || s.msgSvc == nil {
		return
	}
	// Migrate legacy `discord_bridge_links` (chatID->channelID) into unified `discord_links` (channelID->chatID).
	if s.store != nil {
		var legacy map[string]string
		if s.store.GetWorldJSON("discord_bridge_links", &legacy) && len(legacy) > 0 {
			for chatID, chID := range legacy {
				if chID != "" && chatID != "" {
					_ = s.discord.LinkChannel(chID, chatID)
				}
			}
			_ = s.store.SetWorldJSON("discord_bridge_links", map[string]string{})
		}
	}
	deliverInbound := func(chatID, senderID, senderName, text, reqID, msgType, picture string, byPlayer bool) (string, error) {
		simMS := s.currentSimMS()
		sk := s.canonicalSendSessionKey(senderID, chatID)
		res, err := s.msgSvc.Send(senderID, senderName, messaging.SendRequest{
			RequestID:  reqID,
			SessionKey: sk,
			Text:       text,
			Type:       msgType,
			Picture:    picture,
		}, s.allRosterMap(), byPlayer)
		if err != nil {
			return "", err
		}
		bChat := res.ChatID
		if bChat == "" {
			bChat = chatID
		}
		_, _ = s.store.AppendMessage(float64(simMS)/1000.0, bChat, senderID, text)
		aud := s.msgSvc.MembersOf(bChat)
		msgPayload := map[string]any{
			"id": res.Message.ID, "requestId": reqID, "sequence": res.Message.Sequence,
			"senderId": senderID, "senderName": senderName, "text": text, "timestamp": simMS,
		}
		if msgType != "" {
			msgPayload["type"] = msgType
		}
		if picture != "" {
			msgPayload["picture"] = picture
		}
		s.world.Broadcast("message.sent", aud, map[string]any{
			"chatId":  bChat,
			"message": msgPayload,
		})
		bURL, key, mdl := s.loadLLMConfig("")
		isGrp := !strings.HasPrefix(bChat, "direct:")
		stimText := text
		if msgType == "picture" && text != "" {
			stimText = "[picture: " + text + "]"
		}
		aiFloorIdx := 0
		for idx, member := range aud {
			if member == senderID || strings.HasPrefix(member, "user:") || strings.HasPrefix(member, "guest:") || member == "owner" {
				continue
			}
			peerSK := s.canonicalSendSessionKey(member, bChat)
			item := perception.PendingItem{
				ID: res.Message.ID, SessionKey: peerSK, Sender: senderID, SenderName: senderName,
				Text: stimText, Timestamp: simMS, ByPlayer: byPlayer, OneToOne: !isGrp,
			}
			if s.perception != nil {
				s.perception.Receive(member, item)
			}
			if s.stage != nil && !s.stage.IsAIControlled(member) {
				continue
			}
			if s.turnQ != nil && bURL != "" && mdl != "" && s.llm != nil {
				curFloorIdx := aiFloorIdx
				aiFloorIdx++
				s.turnQ.enqueue(queuedStimulus{
					chatID: bChat, sessionKey: peerSK, deliveryIDs: []string{res.Message.ID},
					charID: member, planID: fmt.Sprintf("%s-%d", reqID, idx), senderID: senderID, senderName: senderName, text: stimText,
					simMS: simMS, isGroup: isGrp, byPlayer: byPlayer,
					baseURL: bURL, apiKey: key, model: mdl, floorIdx: curFloorIdx,
				}, s.coalesceDelayFor(member, item))
			}
		}
		return res.Message.ID, nil
	}
	s.discord.SetCore(bridges.NewCoreBridge(bridges.BridgeDeps{
		ChatExists: func(chatID string) bool {
			return s.msgSvc.HasChat(chatID)
		},
		PersonOf: func(accountID string) *bridges.LinkedPerson {
			if s.userSettings == nil {
				return nil
			}
			personID, ok := s.userSettings.ByDiscord(accountID)
			if !ok || personID == "" {
				return nil
			}
			// Match bridges/register.ts:212-215: check collaborator still has world play access (`core.MayPlay`).
			meta := s.loadWorldMeta()
			if personID != "owner" && personID != meta.UserID {
				if wr := s.worldRootDir(); wr != "" && !core.MayPlay(wr, personID) {
					return nil
				}
			}
			lp := &bridges.LinkedPerson{Person: personID}
			if played := s.playingActorFor(personID); played != nil && played.ID != "" {
				lp.ActorID = played.ID
				lp.ActorName = played.Name
			}
			return lp
		},
		LinkAccount: func(person string, acc bridges.PlatformAccount) bool {
			if s.userSettings == nil || person == "" {
				return false
			}
			meta := s.loadWorldMeta()
			if person != "owner" && person != meta.UserID {
				if wr := s.worldRootDir(); wr != "" && !core.MayPlay(wr, person) {
					return false
				}
			}
			s.userSettingsMu.Lock()
			defer s.userSettingsMu.Unlock()
			// Match bridges/register.ts:296-305: one Discord account belongs to one person; unlink previous owner first.
			if prev, ok := s.userSettings.ByDiscord(acc.ID); ok && prev != "" && prev != person {
				prevSet := s.userSettings.Get(prev)
				prevSet.Discord = nil
				s.userSettings.Set(prev, prevSet)
			}
			cur := s.userSettings.Get(person)
			cur.Discord = &core.LinkedAccount{
				ID:       acc.ID,
				Name:     acc.Name,
				LinkedAt: time.Now().UnixMilli(),
			}
			s.userSettings.Set(person, cur)
			return true
		},
		PostAsCharacter: func(chatID string, linked bridges.LinkedPerson, text, requestID string, pic *bridges.IncomingPicture) (string, error) {
			// Match bridges/register.ts:244-282: assertPlaying before & after async picture fetch,
			// collaborator activity mark, console chat refusal, membership & auto-join.
			meta := s.loadWorldMeta()
			assertPlaying := func() error {
				if linked.Person != "owner" && linked.Person != meta.UserID {
					if wr := s.worldRootDir(); wr != "" && !core.MayPlay(wr, linked.Person) {
						return fmt.Errorf("%s", bridges.WatchingMsg)
					}
				}
				if cur := s.playingActorFor(linked.Person); cur == nil || cur.ID != linked.ActorID {
					return fmt.Errorf("%s", bridges.WatchingMsg)
				}
				return nil
			}
			if err := assertPlaying(); err != nil {
				return "", err
			}
			members := s.msgSvc.MembersOf(chatID)
			if linked.Person != "owner" && linked.Person != meta.UserID {
				if s.absence != nil {
					done := s.absence.Here(linked.Person)
					defer done()
				}
				cMem := s.consoleIDs().Member
				hasOp, hasCon := false, false
				for _, m := range members {
					if m == meta.UserID || m == "owner" {
						hasOp = true
					}
					if m == cMem || m == meta.SystemAgent {
						hasCon = true
					}
				}
				if hasOp && hasCon && len(members) == 2 {
					return "", fmt.Errorf("Only the world's owner can write in the chat this channel is linked to, so nobody heard that.")
				}
			}
			isMember := false
			for _, m := range members {
				if m == linked.ActorID {
					isMember = true
					break
				}
			}
			if !isMember {
				if strings.HasPrefix(chatID, "group:") {
					if _, jerr := s.msgSvc.ManageChat(linked.ActorID, messaging.ManageChatParams{
						Action:     "join",
						SessionKey: "chat:" + chatID,
					}, s.allRosterMap()); jerr != nil {
						return "", fmt.Errorf("%s, whom you play in Kazusa, isn't in the chat this channel is linked to, and it isn't open to join", linked.ActorName)
					}
				} else {
					return "", fmt.Errorf("%s, whom you play in Kazusa, isn't in the chat this channel is linked to", linked.ActorName)
				}
			}
			if pic != nil && strings.TrimSpace(pic.URL) != "" {
				pctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				picName, desc, perr := s.fetchAndDescribeDiscordPicture(pctx, pic, text)
				cancel()
				if perr != nil {
					return "", perr
				}
				if err := assertPlaying(); err != nil {
					return "", err
				}
				return deliverInbound(chatID, linked.ActorID, linked.ActorName, desc, requestID, "picture", picName, true)
			}
			return deliverInbound(chatID, linked.ActorID, linked.ActorName, text, requestID, "", "", true)
		},
		PostAsGuest: func(chatID, guestID, guestName, text, requestID string, pic *bridges.IncomingPicture) error {
			picName := ""
			msgType := ""
			sendText := text
			if pic != nil && strings.TrimSpace(pic.URL) != "" {
				pctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				pn, desc, perr := s.fetchAndDescribeDiscordPicture(pctx, pic, text)
				cancel()
				if perr != nil {
					return perr
				}
				picName = pn
				msgType = "picture"
				sendText = desc
			}
			msgID, err := s.msgSvc.PostAsGuest(chatID, guestID, guestName, sendText, requestID, picName)
			if err != nil {
				return err
			}
			simMS := s.currentSimMS()
			_, _ = s.store.AppendMessage(float64(simMS)/1000.0, chatID, guestID, sendText)
			aud := s.msgSvc.MembersOf(chatID)
			msgPayload := map[string]any{
				"id": msgID, "requestId": requestID, "senderId": guestID, "senderName": guestName,
				"text": sendText, "timestamp": simMS,
			}
			if msgType != "" {
				msgPayload["type"] = msgType
			}
			if picName != "" {
				msgPayload["picture"] = picName
			}
			s.world.Broadcast("message.sent", aud, map[string]any{
				"chatId":  chatID,
				"message": msgPayload,
			})
			stimText := sendText
			if msgType == "picture" && sendText != "" {
				stimText = "[picture: " + sendText + "]"
			}
			bURL, key, mdl := s.loadLLMConfig("")
			aiFloorIdx := 0
			for idx, member := range aud {
				if member == guestID || strings.HasPrefix(member, "user:") || strings.HasPrefix(member, "guest:") || member == "owner" {
					continue
				}
				peerSK := s.canonicalSendSessionKey(member, chatID)
				item := perception.PendingItem{
					ID: msgID, SessionKey: peerSK, Sender: guestID, SenderName: guestName,
					Text: stimText, Timestamp: simMS, ByPlayer: false, OneToOne: false,
				}
				if s.perception != nil {
					s.perception.Receive(member, item)
				}
				if s.stage != nil && !s.stage.IsAIControlled(member) {
					continue
				}
				if s.turnQ != nil && bURL != "" && mdl != "" && s.llm != nil {
					curFloorIdx := aiFloorIdx
					aiFloorIdx++
					s.turnQ.enqueue(queuedStimulus{
						chatID: chatID, sessionKey: peerSK, deliveryIDs: []string{msgID},
						charID: member, planID: fmt.Sprintf("%s-%d", requestID, idx), senderID: guestID, senderName: guestName, text: stimText,
						simMS: simMS, isGroup: true, byPlayer: false,
						baseURL: bURL, apiKey: key, model: mdl, floorIdx: curFloorIdx,
					}, s.coalesceDelayFor(member, item))
				}
			}
			return nil
		},
	}))
}

func (s *Server) AttachPhase1Engines(
	msgDB *messaging.MessageDB,
	friends *messaging.FriendsManager,
	memIndex *memory.IndexDB,
	perc *perception.PerceptionEngine,
) {
	s.msgDB = msgDB
	s.friends = friends
	s.memIndex = memIndex
	s.perception = perc
	s.initPerceptionWiring()
}

func NewServer(
	cfg config.Config,
	st *store.Store,
	w *sim.World,
	wm *location.WorldMap,
	eng *messaging.Engine,
	stg *stage.Manager,
	tr *perception.TraceRing,
	llm *providers.Client,
	tts *voices.Client,
	d *bridges.DiscordBridge,
	wikiDir string,
	workspacesDir string,
) *Server {
	srv := &Server{
		cfg:           cfg,
		store:         st,
		world:         w,
		worldMap:      wm,
		engine:        eng,
		floors:        messaging.NewFloors(),
		cont:          perception.NewContinuations(),
		turns:         core.NewTurnTracker(),
		ledger:        core.NewLedgerStore(st),
		userSettings:  core.NewPersistentUserSettingsStore(st),
		stage:         stg,
		traces:        tr,
		llm:           llm,
		tts:           tts,
		discord:       d,
		nextURL:       os.Getenv("KAZUSA_NEXT_URL"),
		wikiDir:       wikiDir,
		workspacesDir: workspacesDir,
	}
	srv.turnQ = newTurnScheduler(srv.processCoalescedBatch)
	srv.turnQ.midTurnDelay = time.Duration(srv.pluginPerceptionConfig().MidTurnGatherMS) * time.Millisecond
	srv.turnQ.steerCheckFn = srv.evaluateMidSpeechSteer
	return srv
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/world", s.handleWorldGet)
	mux.HandleFunc("POST /api/world/import", s.handleWorldImport)
	mux.HandleFunc("POST /api/clock", s.handleClockPost)
	mux.HandleFunc("GET /api/events", s.handleEventsSSE)
	mux.HandleFunc("GET /kazusa/events", s.handleKazusaEventsSSE)

	mux.HandleFunc("GET /api/characters", s.handleCharactersGet)
	mux.HandleFunc("POST /api/characters", s.handleCharactersPost)
	mux.HandleFunc("GET /api/characters/{id}", s.handleCharacterDetail)
	mux.HandleFunc("POST /api/characters/{id}/turn", s.handleCharacterTurn)
	mux.HandleFunc("GET /api/desires/{id}", s.handleDesiresGet)

	mux.HandleFunc("GET /api/places", s.handlePlacesGet)
	mux.HandleFunc("POST /api/places", s.handlePlacesPost)
	mux.HandleFunc("POST /api/move", s.handleMove)

	mux.HandleFunc("GET /api/messages", s.handleMessagesGet)
	mux.HandleFunc("POST /api/messages", s.handleMessagesPost)

	mux.HandleFunc("GET /api/providers", s.handleProvidersGet)
	mux.HandleFunc("POST /api/providers/key", s.handleProvidersKey)
	mux.HandleFunc("POST /api/chat", s.handleChat)
	mux.HandleFunc("GET /api/usage", s.handleUsageGet)

	mux.HandleFunc("GET /api/bridges", s.handleBridgesGet)
	mux.HandleFunc("POST /api/bridges/token", s.handleBridgesToken)
	mux.HandleFunc("POST /api/bridges/link", s.handleBridgesLink)

	mux.HandleFunc("POST /api/voices/speak", s.handleVoicesSpeak)

	s.registerExtendedRoutes(mux)
	s.registerPhase1Routes(mux)
	s.registerFullRoutes(mux)
	s.registerObserveRoutes(mux)
	s.registerParityRoutes(mux)
	s.registerRealRoutes(mux)
	s.registerWiredRoutes(mux)
	s.initRuntime(mux)
	s.syncWorldDefaults()
	s.syncLegacyChatsToV4()

	mux.Handle("/", s.handleFrontend())
	return s.withSecurityHeaders(s.withKazusaAccess(mux))
}

func (s *Server) withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		if strings.HasPrefix(r.URL.Path, "/api/") && s.cfg.OwnerToken != "" &&
			!(r.Method == http.MethodPost && (r.URL.Path == "/api/owner" || r.URL.Path == "/api/sign-in")) {
			if !checkBearerToken(r, s.cfg.OwnerToken) {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"allocMB":    float64(ms.Alloc) / (1024 * 1024),
		"sysMB":      float64(ms.Sys) / (1024 * 1024),
		"goroutines": runtime.NumGoroutine(),
	})
}

func (s *Server) handleWorldGet(w http.ResponseWriter, _ *http.Request) {
	running, speed, simTime := s.world.State()
	chars, _ := s.store.ListCharacters()
	places, _ := s.store.ListPlaces()
	writeJSON(w, http.StatusOK, map[string]any{
		"running":        running,
		"speed":          speed,
		"simTime":        simTime,
		"characterCount": len(chars),
		"placeCount":     len(places),
	})
}

func (s *Server) handleWorldImport(w http.ResponseWriter, r *http.Request) {
	var body struct {
		WikiDir string `json:"wikiDir"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.WikiDir == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "wikiDir is required"})
		return
	}
	pl, ch, err := world.LoadWikiDir(body.WikiDir, s.store, s.worldMap)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"places": pl, "characters": ch})
}

func (s *Server) handleClockPost(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Running *bool    `json:"running"`
		Speed   *float64 `json:"speed"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	s.world.SetClock(body.Running, body.Speed)
	running, speed, simTime := s.world.State()
	writeJSON(w, http.StatusOK, map[string]any{"running": running, "speed": speed, "simTime": simTime})
}

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := s.world.Subscribe()
	defer unsub()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
	}
}

func (s *Server) handleCharactersGet(w http.ResponseWriter, _ *http.Request) {
	chars, err := s.store.ListCharacters()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"characters": chars})
}

func (s *Server) handleCharactersPost(w http.ResponseWriter, r *http.Request) {
	var c store.Character
	if err := json.NewDecoder(r.Body).Decode(&c); err != nil || c.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid character payload"})
		return
	}
	if err := s.store.UpsertCharacter(c); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if s.workspacesDir != "" && !strings.Contains(c.ID, "..") && !strings.ContainsAny(c.ID, "/\\") {
		_ = os.MkdirAll(filepath.Join(s.workspacesDir, c.ID), 0o755)
	}
	writeJSON(w, http.StatusOK, c)
}

func (s *Server) handleCharacterDetail(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	chars, err := s.store.ListCharacters()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	var found *store.Character
	for i := range chars {
		if chars[i].ID == id {
			found = &chars[i]
			break
		}
	}
	if found == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "character not found"})
		return
	}
	_, _, simSec := s.world.State()
	simMS := int64(simSec * 1000)

	var desRec desires.DesireRecord
	var desPtr *desires.DesireRecord
	if s.store.GetAgentJSON(id, "desires", &desRec) {
		desPtr = &desRec
	}
	levels := desires.LevelsAt(s.pluginDesiresConfig(), desPtr, simMS)

	var t taskman.ActiveTask
	hasTask := s.store.GetAgentJSON(id, "task", &t)
	mems, _ := s.store.SearchMemories(id, "", 10)

	resp := map[string]any{
		"character": found,
		"desires":   levels,
		"memories":  mems,
	}
	if hasTask {
		resp["task"] = t
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleCharacterTurn(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	dec, err := s.engine.TriggerTurn(r.Context(), id)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, dec)
}

func (s *Server) handleDesiresGet(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	_, _, simSec := s.world.State()
	var desRec desires.DesireRecord
	var desPtr *desires.DesireRecord
	if s.store.GetAgentJSON(id, "desires", &desRec) {
		desPtr = &desRec
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"agentId": id,
		"levels":  desires.LevelsAt(s.pluginDesiresConfig(), desPtr, int64(simSec*1000)),
	})
}

func (s *Server) handlePlacesGet(w http.ResponseWriter, _ *http.Request) {
	places, err := s.store.ListPlaces()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"places": places})
}

func (s *Server) handlePlacesPost(w http.ResponseWriter, r *http.Request) {
	var p store.Place
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid place payload"})
		return
	}
	s.worldMap.AddPlace(location.PlaceNode{ID: p.ID, Name: p.Name, Summary: p.Description, EntryMinutes: 1})
	if err := s.store.UpsertPlace(p); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) handleMove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CharacterID string `json:"characterId"`
		Location    string `json:"location"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.CharacterID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid move payload"})
		return
	}
	if err := s.store.MoveCharacter(body.CharacterID, body.Location); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	_, _, simSec := s.world.State()
	_ = s.store.SetAgentJSON(body.CharacterID, "location", location.LocationRecord{
		PlaceID: body.Location,
		Since:   int64(simSec * 1000),
	})
	s.world.Broadcast("move", []string{body.CharacterID}, map[string]any{"location": body.Location})
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMessagesGet(w http.ResponseWriter, r *http.Request) {
	loc := r.URL.Query().Get("location")
	if loc == "" {
		loc = "console_room"
	}
	limit := 30
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	msgs, err := s.store.RecentMessages(loc, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"location": loc, "messages": msgs})
}

func (s *Server) handleMessagesPost(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Location string `json:"location"`
		ActorID  string `json:"actorId"`
		Content  string `json:"content"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Content == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "content is required"})
		return
	}
	if body.Location == "" {
		body.Location = "console_room"
	}
	if body.ActorID == "" {
		body.ActorID = "player"
	}
	_, _, simSec := s.world.State()
	id, err := s.store.AppendMessage(simSec*1000, body.Location, body.ActorID, body.Content)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if s.msgDB != nil {
		_, _ = s.msgDB.Append(messaging.StoredMessage{
			ID:        fmt.Sprintf("msg_%d", id),
			ChatID:    "huddle:" + body.Location,
			Sender:    body.ActorID,
			Text:      body.Content,
			Type:      "speech",
			Timestamp: int64(simSec * 1000),
			Place:     body.Location,
		})
	}
	s.world.Broadcast("message", []string{body.ActorID}, map[string]any{
		"id":       id,
		"location": body.Location,
		"content":  body.Content,
	})
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "ok": true})
}

func (s *Server) handleProvidersGet(w http.ResponseWriter, _ *http.Request) {
	configured, _ := s.store.ListConfiguredProviders()
	writeJSON(w, http.StatusOK, map[string]any{
		"catalog":    providers.BuiltinCatalog,
		"configured": configured,
	})
}

func (s *Server) handleProvidersKey(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string `json:"provider"`
		APIKey   string `json:"apiKey"`
		BaseURL  string `json:"baseUrl"`
		Model    string `json:"model"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Provider == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid provider key payload"})
		return
	}
	if err := s.store.SaveProviderKey(body.Provider, body.APIKey, body.BaseURL, body.Model); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Provider string                  `json:"provider"`
		Model    string                  `json:"model"`
		Messages []providers.ChatMessage `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if body.Provider == "" {
		body.Provider = s.cfg.DefaultProv
	}
	spec, hasSpec := providers.BuiltinCatalog[body.Provider]
	apiKey, baseURL, savedModel, ok := s.store.GetProviderKey(body.Provider)
	if !ok {
		apiKey = s.cfg.DefaultKey
	}
	if baseURL == "" {
		if body.Provider == s.cfg.DefaultProv && s.cfg.DefaultBaseURL != "" {
			baseURL = s.cfg.DefaultBaseURL
		} else if hasSpec {
			baseURL = spec.BaseURL
		}
	}
	if body.Model == "" {
		if savedModel != "" {
			body.Model = savedModel
		} else if body.Provider == s.cfg.DefaultProv && s.cfg.DefaultModel != "" {
			body.Model = s.cfg.DefaultModel
		} else if hasSpec {
			body.Model = spec.DefaultModel
		}
	}
	if baseURL == "" || body.Model == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unknown provider or missing baseUrl/model"})
		return
	}
	reply, err := s.llm.ChatCompletion(r.Context(), baseURL, apiKey, body.Model, body.Messages, 1024)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	outTok := len(reply) / 4
	_ = s.store.RecordUsage(body.Provider, body.Model, 0, outTok)
	_ = s.store.RecordUsageBucket(store.UsageBucket{
		Provider:     body.Provider,
		Model:        body.Model,
		Kind:         "chat",
		Calls:        1,
		OutputTokens: outTok,
		Unpriced:     1,
	})
	writeJSON(w, http.StatusOK, map[string]string{"reply": reply})
}

func (s *Server) handleUsageGet(w http.ResponseWriter, _ *http.Request) {
	rows, err := s.store.ListUsage()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"usage": rows})
}

func (s *Server) handleBridgesGet(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"discord": s.discord.Status()})
}

func (s *Server) handleBridgesToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	if err := s.discord.Start(body.Token); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleBridgesLink(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ChannelID  string `json:"channelId"`
		LocationID string `json:"locationId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ChannelID == "" || body.LocationID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "channelId and locationId required"})
		return
	}
	s.bridgeLinkMu.Lock()
	defer s.bridgeLinkMu.Unlock()
	if err := s.discord.LinkChannel(body.ChannelID, body.LocationID); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleVoicesSpeak(w http.ResponseWriter, r *http.Request) {
	var req voices.SpeakRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Text == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "text is required"})
		return
	}
	if req.Provider == "" {
		if sel := s.readModelSelection(); sel.Voice != "" && sel.Voice != "off" {
			if p, m, ok := strings.Cut(sel.Voice, "/"); ok {
				req.Provider = p
				if req.Model == "" {
					req.Model = m
				}
			}
		}
	}
	if req.BaseURL == "" || req.APIKey == "" {
		vBase, vKey := s.voiceProviderConfig(req.Provider)
		if req.BaseURL == "" {
			req.BaseURL = vBase
		}
		if req.APIKey == "" {
			req.APIKey = vKey
		}
	}
	audio, ct, err := s.tts.Speak(r.Context(), req)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	w.Header().Set("Content-Type", ct)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(audio)
}

func (s *Server) handleFrontend() http.Handler {
	var proxy http.Handler
	if s.nextURL != "" {
		if target, err := url.Parse(s.nextURL); err == nil {
			proxy = httputil.NewSingleHostReverseProxy(target)
		}
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Never proxy backend API paths back to Next.js (prevents infinite proxy loops).
		if strings.HasPrefix(r.URL.Path, "/kazusa/") || strings.HasPrefix(r.URL.Path, "/api/") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found: " + r.URL.Path})
			return
		}
		if proxy != nil {
			proxy.ServeHTTP(w, r)
			return
		}
		info, err := os.Stat(s.cfg.WebDir)
		if err == nil && info.IsDir() {
			target := filepath.Join(s.cfg.WebDir, filepath.Clean(r.URL.Path))
			if st, err := os.Stat(target); err == nil && !st.IsDir() {
				http.ServeFile(w, r, target)
				return
			}
			http.ServeFile(w, r, filepath.Join(s.cfg.WebDir, "index.html"))
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(fallbackDashboardHTML))
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
