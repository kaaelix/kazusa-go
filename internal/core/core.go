package core

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// --- person-label.ts ---

// PersonLabel mirrors `personLabel` in kazusa-ref `person-label.ts`.
func PersonLabel(name, id string) string {
	if name != "" && name != id {
		return name + " `" + id + "`"
	}
	return "`" + id + "`"
}

// --- deadline.ts ---

// Deadline mirrors `Deadline` in kazusa-ref `deadline.ts`.
type Deadline struct {
	Ctx      context.Context
	timedOut atomic.Bool
	cancel   context.CancelFunc
	stop     func() bool
}

// DeadlineContext mirrors `deadlineSignal` in kazusa-ref `deadline.ts`.
// Caller must invoke Dispose when done to release timers and parent listeners.
func DeadlineContext(parent context.Context, d time.Duration) *Deadline {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancelCause(parent)
	dl := &Deadline{
		Ctx:    ctx,
		cancel: func() { cancel(nil) },
	}
	timer := time.AfterFunc(d, func() {
		dl.timedOut.Store(true)
		cancel(context.DeadlineExceeded)
	})
	stopParent := context.AfterFunc(parent, func() {
		timer.Stop()
	})
	dl.stop = func() bool {
		stopParent()
		return timer.Stop()
	}
	return dl
}

func (d *Deadline) TimedOut() bool { return d.timedOut.Load() }

func (d *Deadline) Dispose() {
	if d.stop != nil {
		d.stop()
	}
	if d.cancel != nil {
		d.cancel()
	}
}

// --- shutdown.ts ---

// Lifetime manages process shutdown cancellation matching `shutdown.ts`.
type Lifetime struct {
	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelCauseFunc
}

func NewLifetime() *Lifetime {
	ctx, cancel := context.WithCancelCause(context.Background())
	return &Lifetime{ctx: ctx, cancel: cancel}
}

func (l *Lifetime) Begin() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() != nil {
		l.ctx, l.cancel = context.WithCancelCause(context.Background())
	}
}

func (l *Lifetime) Context() context.Context {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ctx
}

func (l *Lifetime) NoteShutdown(reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ctx.Err() == nil {
		l.cancel(errors.New("Gateway stopping (" + reason + ")"))
	}
}

func (l *Lifetime) Follow(parent context.Context) {
	if parent == nil {
		return
	}
	l.mu.Lock()
	cur := l.ctx
	l.mu.Unlock()
	if parent.Err() != nil {
		l.NoteShutdown("draining")
		return
	}
	go func() {
		select {
		case <-parent.Done():
			l.mu.Lock()
			same := l.ctx == cur
			l.mu.Unlock()
			if same {
				l.NoteShutdown("draining")
			}
		case <-cur.Done():
		}
	}()
}

// --- identity.ts ---

var reOperatorID = regexp.MustCompile(`^user:[a-z0-9][a-z0-9_-]*$`)

// Operator mirrors `Operator` in kazusa-ref `identity.ts`.
type Operator struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	DefaultCharacter string `json:"defaultCharacter,omitempty"`
}

func (o Operator) Validate() error {
	if !reOperatorID.MatchString(o.ID) || strings.TrimSpace(o.Name) == "" {
		return errors.New(`Kazusa needs user: { "id": "user:<name>", "name": "<name>" }`)
	}
	return nil
}

func IsUser(id string) bool     { return strings.HasPrefix(id, "user:") }
func IsGuest(id string) bool    { return strings.HasPrefix(id, "guest:") }
func IsOutsider(id string) bool { return IsUser(id) || IsGuest(id) }

// InvolvesUser mirrors `involvesUser` in kazusa-ref `identity.ts`.
func InvolvesUser(actors []string, payload map[string]any) bool {
	for _, a := range actors {
		if IsUser(a) {
			return true
		}
	}
	if lines, ok := payload["lines"].([]any); ok {
		for _, item := range lines {
			if m, ok := item.(map[string]any); ok {
				if sender, ok := m["sender"].(string); ok && IsUser(sender) {
					return true
				}
			}
		}
	}
	return false
}

// --- user-settings.ts ---

// LinkedAccount mirrors `LinkedAccountSchema` in `user-settings.ts`.
type LinkedAccount struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	LinkedAt int64  `json:"linkedAt"`
}

// UserSettings mirrors `UserSettingsSchema` in `user-settings.ts`.
type UserSettings struct {
	Discord *LinkedAccount `json:"discord,omitempty"`
}

// UserSettingsStore mirrors `createUserSettings` in `user-settings.ts`,
// optionally backed by SQLite so linked accounts survive restarts.
type UserSettingsStore struct {
	mu      sync.RWMutex
	records map[string]UserSettings
	backend LedgerBackend
}

func NewUserSettingsStore() *UserSettingsStore {
	return &UserSettingsStore{records: make(map[string]UserSettings)}
}

func NewPersistentUserSettingsStore(backend LedgerBackend) *UserSettingsStore {
	s := &UserSettingsStore{
		records: make(map[string]UserSettings),
		backend: backend,
	}
	if backend != nil {
		var saved map[string]UserSettings
		if backend.GetAgentJSON("__global__", "user_settings", &saved) && len(saved) > 0 {
			s.records = saved
		}
	}
	return s
}

func (s *UserSettingsStore) persistLocked() {
	if s.backend != nil {
		_ = s.backend.SetAgentJSON("__global__", "user_settings", s.records)
	}
}

func (s *UserSettingsStore) Get(userID string) UserSettings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.records[userID]
}

func (s *UserSettingsStore) Set(userID string, settings UserSettings) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if settings.Discord == nil {
		delete(s.records, userID)
		s.persistLocked()
		return
	}
	cp := *settings.Discord
	s.records[userID] = UserSettings{Discord: &cp}
	s.persistLocked()
}

func (s *UserSettingsStore) ByDiscord(accountID string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for uid, st := range s.records {
		if st.Discord != nil && st.Discord.ID == accountID {
			return uid, true
		}
	}
	return "", false
}

// --- world-access.ts ---

// WorldAccessFile matches `WORLD_ACCESS_FILE` in kazusa-ref `packages/client/src/access.ts:21`.
const WorldAccessFile = ".state/kazusa/access.json"

// MayPlay mirrors `mayPlay` in kazusa-ref `world-access.ts`.
func MayPlay(worldDir, person string) bool {
	raw, err := os.ReadFile(filepath.Join(worldDir, filepath.FromSlash(WorldAccessFile)))
	if err != nil {
		return false
	}
	var doc struct {
		Members []struct {
			ID   string `json:"id"`
			Role string `json:"role"`
		} `json:"members"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return false
	}
	for _, m := range doc.Members {
		if m.Role == "play" && "user:invited-"+m.ID == person {
			return true
		}
	}
	return false
}
