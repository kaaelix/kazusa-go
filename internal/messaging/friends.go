package messaging

import (
	"sort"
	"strings"
	"sync"

	"github.com/f1yingbanana/kazusa-go/internal/store"
)

type FriendAsked struct {
	By       string `json:"by"`
	Declined bool   `json:"declined,omitempty"`
}

type Friendship struct {
	Friends bool         `json:"friends"`
	Asked   *FriendAsked `json:"asked,omitempty"`
	EndedBy string       `json:"endedBy,omitempty"`
}

type FriendChange string

const (
	FriendAskedChange    FriendChange = "asked"
	FriendAccepted       FriendChange = "accepted"
	FriendAlreadyFriends FriendChange = "already-friends"
	FriendAlreadyAsked   FriendChange = "already-asked"
	FriendDeleted        FriendChange = "deleted"
	FriendDeclined       FriendChange = "declined"
	FriendWithdrawn      FriendChange = "withdrawn"
	FriendNotFriends     FriendChange = "not-friends"
)

type FriendList struct {
	Friends  []string `json:"friends"`
	Incoming []string `json:"incoming"`
	Outgoing []string `json:"outgoing"`
}

func pairKey(a, b string) string {
	s := []string{a, b}
	sort.Strings(s)
	return s[0] + ":" + s[1]
}

// isUser matches kazusa-ref `identity.ts:37-39`: strictly `user:` prefix.
func isUser(id string) bool {
	return strings.HasPrefix(id, "user:")
}

func isGuest(id string) bool {
	return strings.HasPrefix(id, "guest:")
}

func isOutsider(id string) bool {
	return isUser(id) || isGuest(id)
}

// FriendsManager is a 1:1 port of `Friends` in kazusa-ref `messaging/friends.ts`.
type FriendsManager struct {
	mu             sync.RWMutex
	store          *store.Store
	knownFromStart func(a, b string) bool
	cache          map[string]Friendship
}

func NewFriendsManager(st *store.Store, knownFromStart func(a, b string) bool) *FriendsManager {
	if knownFromStart == nil {
		knownFromStart = func(_, _ string) bool { return false }
	}
	fm := &FriendsManager{
		store:          st,
		knownFromStart: knownFromStart,
		cache:          make(map[string]Friendship),
	}
	_ = st.GetWorldJSON("friends", &fm.cache)
	return fm
}

func (f *FriendsManager) Between(a, b string) Friendship {
	key := pairKey(a, b)
	f.mu.RLock()
	p, ok := f.cache[key]
	f.mu.RUnlock()
	if ok {
		return p
	}
	return Friendship{Friends: f.knownFromStart(a, b) && f.knownFromStart(b, a)}
}

func (f *FriendsManager) CanText(a, b string) bool {
	if a == b || isOutsider(a) || isOutsider(b) {
		return true
	}
	return f.Between(a, b).Friends
}

func (f *FriendsManager) save(a, b string, p Friendship) error {
	f.mu.Lock()
	f.cache[pairKey(a, b)] = p
	err := f.store.SetWorldJSON("friends", f.cache)
	f.mu.Unlock()
	return err
}

func (f *FriendsManager) Add(actor, other string) (FriendChange, error) {
	p := f.Between(actor, other)
	if p.Friends {
		return FriendAlreadyFriends, nil
	}
	if p.Asked != nil && p.Asked.By == other {
		return FriendAccepted, f.save(actor, other, Friendship{Friends: true})
	}
	if p.Asked != nil {
		return FriendAlreadyAsked, nil
	}
	return FriendAskedChange, f.save(actor, other, Friendship{Friends: false, Asked: &FriendAsked{By: actor}})
}

func (f *FriendsManager) Remove(actor, other string) (FriendChange, error) {
	p := f.Between(actor, other)
	if p.Friends {
		return FriendDeleted, f.save(actor, other, Friendship{Friends: false, EndedBy: actor})
	}
	if p.Asked == nil {
		return FriendNotFriends, nil
	}
	if p.Asked.By != other {
		return FriendWithdrawn, f.save(actor, other, Friendship{Friends: false})
	}
	if p.Asked.Declined {
		return FriendNotFriends, nil
	}
	asked := *p.Asked
	asked.Declined = true
	return FriendDeclined, f.save(actor, other, Friendship{Friends: false, Asked: &asked})
}

func (f *FriendsManager) ListOf(id string, others []string) FriendList {
	var out FriendList
	for _, other := range others {
		if other == id {
			continue
		}
		p := f.Between(id, other)
		switch {
		case p.Friends:
			out.Friends = append(out.Friends, other)
		case p.Asked != nil && p.Asked.By == id:
			out.Outgoing = append(out.Outgoing, other)
		case p.Asked != nil && !p.Asked.Declined:
			out.Incoming = append(out.Incoming, other)
		}
	}
	return out
}
