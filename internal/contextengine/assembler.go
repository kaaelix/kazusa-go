package contextengine

import (
	"fmt"
	"strings"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/characters"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
	"github.com/f1yingbanana/kazusa-go/internal/store"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
)

func FormatSimTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("Mon 2006-01-02 15:04")
}

func FormatAgo(tsMS, nowMS int64) string {
	// Match `formatAgo` in kazusa-ref `context-engine/format.ts:27-42` 1:1.
	mins := floorDiv64(nowMS-tsMS, 60_000)
	if mins < 2 {
		return "just now"
	}
	if mins < 60 {
		return fmt.Sprintf("%d min ago", mins)
	}
	hrs := mins / 60
	if hrs < 12 {
		return fmt.Sprintf("%d h ago", hrs)
	}
	days := floorDiv64(nowMS, 86_400_000) - floorDiv64(tsMS, 86_400_000)
	if days <= 0 {
		return fmt.Sprintf("%d h ago", hrs)
	}
	if days == 1 {
		return "yesterday"
	}
	s := FormatSimTime(tsMS)
	if len(s) >= 14 {
		return s[:14]
	}
	return s
}

func floorDiv64(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

type TurnInput struct {
	Character      store.Character
	Card           *characters.CharacterCard
	Place          store.Place
	Position       location.Position
	Nearby         []store.Character
	Desires        map[string]float64
	DesiresCfg     desires.Config
	ActiveTask     *taskman.ActiveTask
	Familiar       []memory.RankedEntity
	Memories       []store.MemoryNote
	RecentMessages []store.Message
	SimTimeMS      int64
}

// BuildMessages constructs a token-efficient prompt mirroring Kazusa's context-engine.
func BuildMessages(in TurnInput) []providers.ChatMessage {
	var sys strings.Builder
	sys.WriteString("You are ")
	sys.WriteString(in.Character.Name)
	sys.WriteString(" in a living multi-agent world simulation.\n")
	if in.Card != nil && in.Card.Text != "" {
		sys.WriteString("\n## Character Card\n")
		sys.WriteString(in.Card.Text)
		sys.WriteString("\n")
	} else if in.Character.Prompt != "" {
		sys.WriteString("\n## Persona\n")
		sys.WriteString(in.Character.Prompt)
		sys.WriteString("\n")
	}

	if in.Card != nil {
		if voice, ok := characters.Voice(in.Card.Page); ok {
			sys.WriteString("\n## Inner Voice\n")
			sys.WriteString(voice.Who)
			sys.WriteString("\n")
		}
	}

	sys.WriteString("\n## Action Format\n")
	sys.WriteString(`Reply ONLY with a compact JSON object: {"action":"speak"|"move"|"task"|"silent","say":"...","moveTo":"place_id","task":{"type":"socializing","description":"...","minutes":20}}`)

	var usr strings.Builder
	usr.WriteString("Time: ")
	usr.WriteString(FormatSimTime(in.SimTimeMS))
	usr.WriteString("\n")

	if in.Position.Kind == "traveling" {
		usr.WriteString(fmt.Sprintf("Location: Traveling from %s toward %s (near %s)\n", in.Position.From, in.Position.Trip.To, in.Position.Near))
	} else {
		usr.WriteString(fmt.Sprintf("Location: %s (%s) - %s\n", in.Place.Name, in.Place.ID, in.Place.Description))
	}

	if len(in.Nearby) > 0 {
		names := make([]string, 0, len(in.Nearby))
		for _, n := range in.Nearby {
			if n.ID != in.Character.ID {
				names = append(names, fmt.Sprintf("%s (%s)", n.Name, n.Activity))
			}
		}
		if len(names) > 0 {
			usr.WriteString("People here: ")
			usr.WriteString(strings.Join(names, ", "))
			usr.WriteString("\n")
		}
	}

	if in.ActiveTask != nil {
		usr.WriteString("Current activity: ")
		usr.WriteString(taskman.SummaryLine(*in.ActiveTask))
		usr.WriteString("\n")
	}

	if len(in.Desires) > 0 {
		var dParts []string
		for _, d := range in.DesiresCfg.Catalog {
			if v, ok := in.Desires[d.Name]; ok {
				dParts = append(dParts, fmt.Sprintf("%s=%s", d.Name, desires.StateOf(in.DesiresCfg, v)))
			}
		}
		if len(dParts) > 0 {
			usr.WriteString("Desires: ")
			usr.WriteString(strings.Join(dParts, ", "))
			usr.WriteString("\n")
		}
	}

	if len(in.Memories) > 0 {
		usr.WriteString("\nRecent Memories:\n")
		for _, m := range in.Memories {
			usr.WriteString(fmt.Sprintf("- [%s] %s\n", m.Topic, m.Content))
		}
	}

	if len(in.RecentMessages) > 0 {
		usr.WriteString("\nRecent Scene Lines:\n")
		for i := len(in.RecentMessages) - 1; i >= 0; i-- {
			msg := in.RecentMessages[i]
			usr.WriteString(fmt.Sprintf("[%s %s] %s\n", msg.ActorID, FormatAgo(int64(msg.SimTime), in.SimTimeMS), msg.Content))
		}
	}

	return []providers.ChatMessage{
		{Role: "system", Content: sys.String()},
		{Role: "user", Content: usr.String()},
	}
}
