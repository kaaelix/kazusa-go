package contextengine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDecisionContextAndHelpers(t *testing.T) {
	// Whole-word Latin vs CJK matching
	names := NamesOf("ann-id", "Ann Smith", "", []string{"Annie"})
	if AddressesThem("Hey Anna!", "group", 4, names) {
		t.Fatal("Ann must not match Anna")
	}
	if !AddressesThem("Hey @Ann, look!", "group", 4, names) {
		t.Fatal("expected Ann to match")
	}
	if !AddressesThem("おはようカズサ", "group", 4, []string{"カズサ"}) {
		t.Fatal("non-Latin name should match substring")
	}
	if !AddressesThem("hello", "direct", 2, nil) {
		t.Fatal("direct chat always addresses them")
	}

	// TruncateText counts suffix and keeps UTF-8 valid
	long := strings.Repeat("あいうえお ", 200)
	tr := TruncateText(long, 30)
	if !strings.HasSuffix(tr, "\n[truncated]") {
		t.Fatalf("expected truncated suffix, got tail %q", tr[len(tr)-20:])
	}
	if EstimateTokens(tr) > 30 {
		t.Fatalf("expected <=30 tokens, got %d", EstimateTokens(tr))
	}

	// ReadCharacterFiles splits Identity / Soul and reads MEMORY.md
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws, "MEMORY.md"), []byte("remember ramen"), 0o644)
	cf := ReadCharacterFiles(ws, "---\nname: Kazusa\n---\nIntro\n\n## Personality\nCool.")
	if !strings.Contains(cf.Identity, "Intro") || !strings.HasPrefix(cf.Soul, "## Personality") || cf.Memory != "remember ramen" {
		t.Fatalf("unexpected CharacterFiles: %+v", cf)
	}

	// Budget compaction drops optional sections in order
	res, err := AssembleDecisionContext(DecisionContextRequest{
		AgentID:              "kazusa",
		SimTimeMS:            time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli(),
		BrainStatus:          "idle",
		Files:                cf,
		RecentChannelContext: []string{strings.Repeat("hist ", 1500)},
		PendingQueue:         []string{"p1"},
		PersonalWiki:         []string{"w1"},
		IncomingBundle:       []string{"hello"},
		Config: DecisionBudgetConfig{
			DecisionMaxTokens:         900,
			DecisionIdentityMaxTokens: 100,
			DecisionSoulMaxTokens:     100,
			DecisionMemoryMaxTokens:   100,
			DecisionWikiMaxTokens:     100,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res["recentChannelContext"].([]string)) != 0 {
		t.Fatal("expected oversized recentChannelContext to be dropped to fit budget")
	}

	// Format helpers
	if got := FormatSessionHeader("agent:kazusa:chat:direct:sensei"); got != "chat:direct:sensei" {
		t.Fatalf("unexpected header: %s", got)
	}
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC).UnixMilli()
	if got := FormatDayFrom("2026-12-29", now); got != "tomorrow" {
		t.Fatalf("expected tomorrow, got %s", got)
	}
}
