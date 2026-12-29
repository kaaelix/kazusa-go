package memory

import (
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/markdown"
)

type memFamStore struct {
	values map[string]FamiliarityRecord
}

func newMemFamStore() *memFamStore {
	return &memFamStore{values: make(map[string]FamiliarityRecord)}
}

func (m *memFamStore) Lookup(key string) (FamiliarityRecord, bool) {
	v, ok := m.values[key]
	return v, ok
}

func (m *memFamStore) Register(key string, rec FamiliarityRecord) error {
	m.values[key] = rec
	return nil
}

func TestFamiliarityParity(t *testing.T) {
	const hour = int64(3_600_000)
	nowTime, _ := time.Parse(time.RFC3339, "2026-10-23T12:00:00Z")
	now := nowTime.UnixMilli()
	cfg := FamiliarityConfig{Decay: 0.5, RecentKeep: 4, EpisodeHours: 24}

	t.Run("counts one use a day, timed at that day's latest contact", func(t *testing.T) {
		var rec FamiliarityRecord
		rec = WithUse(rec, "natsu", now, cfg)
		same := WithUse(rec, "natsu", now+5*60_000, cfg)
		if !sameFamiliarityRecord(rec, same) {
			t.Fatalf("expected unchanged record for contact within 1 hour")
		}
		rec = WithUse(rec, "natsu", now+9*hour, cfg)
		if rec["natsu"].Count != 1 || !reflect.DeepEqual(rec["natsu"].Recent, []int64{now + 9*hour}) {
			t.Fatalf("unexpected episode update: %+v", rec["natsu"])
		}
		rec = WithUse(rec, "natsu", now+25*hour, cfg)
		if rec["natsu"].Count != 2 {
			t.Fatalf("expected count=2 next day, got %d", rec["natsu"].Count)
		}
	})

	t.Run("keeps only the latest uses and estimates the rest from count", func(t *testing.T) {
		var rec FamiliarityRecord
		for day := int64(0); day < 10; day++ {
			rec = WithUse(rec, "home", now+day*24*hour, cfg)
		}
		got := rec["home"]
		wantRecent := []int64{now + 6*24*hour, now + 7*24*hour, now + 8*24*hour, now + 9*24*hour}
		if got.Count != 10 || got.First != now || !reflect.DeepEqual(got.Recent, wantRecent) {
			t.Fatalf("unexpected hybrid history: %+v", got)
		}
	})

	t.Run("ranks recent above old, and frequent above once", func(t *testing.T) {
		at := func(h int64) int64 { return now - h*hour }
		once := func(h int64) Uses {
			ts := at(h)
			return Uses{Recent: []int64{ts}, Count: 1, First: ts, Since: ts}
		}
		if !(Activation(once(1), now, 0.5) > Activation(once(48), now, 0.5)) {
			t.Fatalf("expected recent > old")
		}
		daily := Uses{
			Recent: []int64{at(72), at(48), at(24), at(2)},
			Count:  10,
			First:  at(240),
			Since:  at(2),
		}
		if !(Activation(daily, now, 0.5) > Activation(once(1), now, 0.5)) {
			t.Fatalf("expected daily > once")
		}
	})

	t.Run("usesOfMessage makes sender familiar to each recipient, and small chat to sender", func(t *testing.T) {
		got := UsesOfMessage("natsu", []string{"natsu", "kazusa", "user:sensei"})
		want := []MessageUse{
			{AgentID: "kazusa", IDs: []string{"natsu"}},
			{AgentID: "natsu", IDs: []string{"kazusa", "user:sensei"}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		crowd := []string{"natsu", "c0", "c1", "c2", "c3", "c4", "c5", "c6", "c7"}
		if gotCrowd := UsesOfMessage("natsu", crowd); len(gotCrowd) != 8 {
			t.Fatalf("expected 8 uses for crowd, got %d: %+v", len(gotCrowd), gotCrowd)
		}
	})

	t.Run("scores what they did and their own pages by when they last moved", func(t *testing.T) {
		svc := NewFamiliarityService(newMemFamStore(), cfg)
		if err := svc.Use("kazusa", []string{"user:sensei", "kazusa"}, now-hour); err != nil {
			t.Fatal(err)
		}
		scores := svc.Scores("kazusa", now, []markdown.Page{
			{ID: "natsu", Kind: "person", Seen: "2026-10-20"},
			{ID: "sensei", Kind: "person"},
			{ID: "airi", Kind: "person"},
		})
		keys := make([]string, 0, len(scores))
		for k := range scores {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if !reflect.DeepEqual(keys, []string{"natsu", "sensei"}) {
			t.Fatalf("expected [natsu sensei], got %v", keys)
		}
		if !(scores["sensei"] > scores["natsu"]) {
			t.Fatalf("expected sensei > natsu, got %v vs %v", scores["sensei"], scores["natsu"])
		}
	})

	t.Run("since lists latest first and includes 1-hour coalesced overlap", func(t *testing.T) {
		svc := NewFamiliarityService(newMemFamStore(), cfg)
		_ = svc.Use("kazusa", []string{"natsu"}, now-30*hour)
		_ = svc.Use("kazusa", []string{"airi"}, now-5*hour)
		_ = svc.Use("kazusa", []string{"user:sensei"}, now-hour)
		if got := svc.Since("kazusa", now-12*hour); !reflect.DeepEqual(got, []string{"sensei", "airi"}) {
			t.Fatalf("expected [sensei airi], got %v", got)
		}

		svc2 := NewFamiliarityService(newMemFamStore(), cfg)
		_ = svc2.Use("kazusa", []string{"natsu"}, now-10*60_000)
		_ = svc2.Use("kazusa", []string{"natsu"}, now+20*60_000)
		if got := svc2.Since("kazusa", now); !reflect.DeepEqual(got, []string{"natsu"}) {
			t.Fatalf("expected [natsu] across boundary, got %v", got)
		}
		if got := svc2.Since("kazusa", now+hour); len(got) != 0 {
			t.Fatalf("expected empty after hour, got %v", got)
		}
	})
}

func TestFamiliarityActivation(t *testing.T) {
	cfg := DefaultFamiliarityConfig()
	var rec FamiliarityRecord
	rec = WithUse(rec, "reisa", 1_000_000, cfg)
	rec = WithUse(rec, "reisa", 1_000_000+10*3_600_000, cfg)
	rec = WithUse(rec, "natsu", 1_000_000, cfg)

	ranked := TopFamiliar(rec, 1_000_000+12*3_600_000, cfg.Decay, 5)
	if len(ranked) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(ranked))
	}
	if ranked[0].ID != "reisa" {
		t.Fatalf("expected reisa on top, got %s", ranked[0].ID)
	}
}
