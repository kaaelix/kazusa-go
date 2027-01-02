package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
)

func (s *Server) registerPhase1Routes(mux *http.ServeMux) {
	// Perception & decisions
	mux.HandleFunc("GET /kazusa/decisions", s.handleDecisionsWindow)
	mux.HandleFunc("POST /kazusa/brain/abort", s.handleBrainAbort)
	mux.HandleFunc("POST /api/perception/receive", s.handlePerceptionReceive)
	mux.HandleFunc("POST /api/perception/drain/{id}", s.handlePerceptionDrain)

	// Messaging FTS5 episode chunks & friends
	mux.HandleFunc("GET /api/chunks/search", s.handleChunksSearch)
	mux.HandleFunc("GET /api/friends/{id}", s.handleFriendsList)
	mux.HandleFunc("POST /api/friends/add", s.handleFriendsAdd)
	mux.HandleFunc("POST /api/friends/remove", s.handleFriendsRemove)

	// Memory FTS5 wiki index
	mux.HandleFunc("GET /api/memory/search", s.handleMemoryFTSSearch)

	// Location routes & visibility
	mux.HandleFunc("GET /api/places/{id}/routes", s.handlePlaceRoutes)
}

func (s *Server) handleDecisionsWindow(w http.ResponseWriter, r *http.Request) {
	if s.perception == nil {
		writeJSON(w, http.StatusOK, map[string]any{"decisions": []any{}})
		return
	}
	limit := 20
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	rows, err := s.perception.Decisions(perception.DecisionWindow{Limit: limit})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"decisions": rows})
}

func (s *Server) handleBrainAbort(w http.ResponseWriter, r *http.Request) {
	// Match perception/http.ts:28-50: validate character exists (404), cancel limiter & continuations & perception.
	var body struct {
		AgentID string `json:"agentId"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.AgentID) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Missing agentId."})
		return
	}
	if _, ok := s.store.GetCharacter(body.AgentID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "Unknown character: " + body.AgentID + "."})
		return
	}
	aborted := false
	if s.turnQ != nil && s.turnQ.isTurnActive(body.AgentID) {
		aborted = true
	}
	if s.limiter != nil {
		s.limiter.StopAgent(body.AgentID, "operator")
	}
	if s.cont != nil {
		_, _ = s.cont.Take(body.AgentID)
	}
	if s.msgSvc != nil {
		_ = s.msgSvc.Interrupt(body.AgentID, nil)
	}
	if s.slots != nil {
		s.slots.CancelWait(body.AgentID)
	}
	// Settle up to 2000ms for any active turn to drain (`perception/http.ts:45-50`).
	drained := true
	if aborted && s.turnQ != nil {
		deadline := time.Now().Add(2 * time.Second)
		for s.turnQ.isTurnActive(body.AgentID) {
			if time.Now().After(deadline) {
				drained = false
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	// Do NOT call s.perception.TakeOver here (that wipes the pending queue; abort stops only the active run, matching perception/http.ts:35-50).
	writeJSON(w, http.StatusOK, map[string]any{"aborted": aborted, "drained": drained})
}

func (s *Server) handlePerceptionReceive(w http.ResponseWriter, r *http.Request) {
	var body struct {
		AgentID string                 `json:"agentId"`
		Item    perception.PendingItem `json:"item"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.AgentID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "agentId and item required"})
		return
	}
	if s.perception == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "perception not wired"})
		return
	}
	accepted := s.perception.Receive(body.AgentID, body.Item)
	writeJSON(w, http.StatusOK, map[string]bool{"accepted": accepted})
}

func (s *Server) handlePerceptionDrain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.perception == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "perception not wired"})
		return
	}
	drained := s.perception.Drain(id)
	writeJSON(w, http.StatusOK, map[string]bool{"drained": drained})
}

func (s *Server) handleChunksSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	reader := r.URL.Query().Get("reader")
	_, _, simSec := s.world.State()
	nowMS := int64(simSec * 1000)
	if s.msgStore != nil {
		if q == "" {
			writeJSON(w, http.StatusOK, map[string]any{"episodes": []messaging.Episode{}})
			return
		}
		eps := messaging.FindEpisodes(s.msgStore, reader, messaging.EpisodeSearchQuery{
			Texts:   []string{q},
			Recency: &messaging.EpisodeRecency{Now: nowMS},
			Limits:  &messaging.EpisodeLimits{Diversity: 0.4},
		}, messaging.EpisodesTokens)
		writeJSON(w, http.StatusOK, map[string]any{"episodes": eps})
		return
	}
	if s.msgDB == nil {
		writeJSON(w, http.StatusOK, map[string]any{"episodes": []any{}})
		return
	}
	eps, err := messaging.RankEpisodes(s.msgDB, messaging.EpisodeQuery{
		Query:     q,
		ReaderID:  reader,
		NowMS:     nowMS,
		Diversity: 0.4,
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"episodes": eps})
}

func (s *Server) handleFriendsList(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.friends == nil {
		writeJSON(w, http.StatusOK, messaging.FriendList{})
		return
	}
	chars, _ := s.store.ListCharacters()
	others := make([]string, 0, len(chars))
	for _, c := range chars {
		others = append(others, c.ID)
	}
	writeJSON(w, http.StatusOK, s.friends.ListOf(id, others))
}

func (s *Server) handleFriendsAdd(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Actor string `json:"actor"`
		Other string `json:"other"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Actor == "" || body.Other == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "actor and other required"})
		return
	}
	if s.friends == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "friends store unavailable"})
		return
	}
	ch, err := s.friends.Add(body.Actor, body.Other)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"change": ch})
}

func (s *Server) handleFriendsRemove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Actor string `json:"actor"`
		Other string `json:"other"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Actor == "" || body.Other == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "actor and other required"})
		return
	}
	if s.friends == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "friends store unavailable"})
		return
	}
	ch, err := s.friends.Remove(body.Actor, body.Other)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"change": ch})
}

func (s *Server) handleMemoryFTSSearch(w http.ResponseWriter, r *http.Request) {
	if s.memIndex == nil {
		writeJSON(w, http.StatusOK, map[string]any{"hits": []any{}})
		return
	}
	q := r.URL.Query().Get("q")
	scope := r.URL.Query().Get("scope")
	hits, err := s.memIndex.SearchFTS(scope, q, 10)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	if hits == nil {
		hits = []memory.IndexedHit{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"hits": hits})
}

func (s *Server) handlePlaceRoutes(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.worldMap == nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("place %q not found", id)})
		return
	}
	if _, ok := s.worldMap.Places[id]; !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": fmt.Sprintf("place %q not found", id)})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"placeId": id,
		"routes":  s.worldMap.RoutesFrom(id),
		"visible": s.worldMap.VisibleFrom(id),
	})
}
