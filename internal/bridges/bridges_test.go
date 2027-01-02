package bridges

import (
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type fakeTransport struct {
	removed []string
	marked  []string
	remErr  error
}

func (f *fakeTransport) Post(string, OutgoingLine) error              { return nil }
func (f *fakeTransport) Remove(_ string, mid string) error            { f.removed = append(f.removed, mid); return f.remErr }
func (f *fakeTransport) MarkUndelivered(_ IncomingLine, why string)   { f.marked = append(f.marked, why) }
func (f *fakeTransport) Check(string) ChannelCheck                    { return ChannelCheck{Name: "gen", Server: "srv"} }

func TestBridgesHelpersAndCoreFlow(t *testing.T) {
	gid := GuestID("discord", "123456789012345678")
	if !strings.HasPrefix(gid, "guest:discord-") || len(gid) < len("guest:discord-")+10 {
		t.Fatalf("unexpected guest id: %s", gid)
	}
	if got := GuestName("  `[Bob]<x>`  "); got != "Bobx" {
		t.Fatalf("unexpected guest name: %q", got)
	}
	if got := WebhookName("Discord Clyde"); !strings.Contains(got, "\u200d") {
		t.Fatalf("expected zwj in webhook name: %q", got)
	}
	out, users := WithMentions("hi @Kasumi and `@Kas` test@Kas.com", map[string]string{"Kasumi": "1", "Kas": "2"})
	if out != "hi <@1> and `@Kas` test@Kas.com" || len(users) != 1 || users[0] != "1" {
		t.Fatalf("unexpected WithMentions: %q %+v", out, users)
	}
	if got := Readable("hey <@1>", map[string]string{"1": "Bob"}, "Dis\u200dcord", true); got != "@Discord hey @Bob" {
		t.Fatalf("unexpected Readable: %q", got)
	}

	ft := &fakeTransport{remErr: ErrMissingPermission}
	var guestText string
	var linkedAcc PlatformAccount
	br := NewCoreBridge(BridgeDeps{
		ChatExists: func(string) bool { return true },
		PersonOf: func(id string) *LinkedPerson {
			if id == "u1" {
				return &LinkedPerson{Person: "user:p1", ActorID: "kazusa", ActorName: "Kazusa"}
			}
			if id == "u2" {
				return &LinkedPerson{Person: "user:p2"}
			}
			return nil
		},
		PostAsCharacter: func(string, LinkedPerson, string, string, *IncomingPicture) (string, error) { return "m1", nil },
		PostAsGuest:     func(_, _, _, text, _ string, _ *IncomingPicture) error { guestText = text; return nil },
		LinkAccount:     func(_ string, acc PlatformAccount) bool { linkedAcc = acc; return true },
	})
	br.SetTransport(ft)
	br.SetLinks(map[string]BridgeLink{"group:g1": {Platform: "discord", ChannelID: "100"}})

	now := time.Now()
	code, _ := br.MakeCode("user:p1", now)
	msg := br.Redeem(code, PlatformAccount{ID: "u1", Name: "Alice"}, now)
	if !strings.HasPrefix(msg, "Linked.") || linkedAcc.ID != "u1" {
		t.Fatalf("unexpected redeem: %q %+v", msg, linkedAcc)
	}
	br.Incoming(IncomingLine{ChannelID: "100", MessageID: "1", AuthorID: "u1", Text: "hello"})
	if br.NoteOf("group:g1") != NoManageMessages {
		t.Fatalf("expected Manage Messages note, got %q", br.NoteOf("group:g1"))
	}
	br.Incoming(IncomingLine{ChannelID: "100", MessageID: "2", AuthorID: "u2", Text: "hi"})
	if len(ft.marked) != 1 || ft.marked[0] != WatchingMsg {
		t.Fatalf("expected watching refusal, got %+v", ft.marked)
	}
	br.Incoming(IncomingLine{ChannelID: "100", MessageID: "3", AuthorID: "g", Author: "Guest", Text: "line1\nline2"})
	if guestText != "line1 line2" {
		t.Fatalf("expected single-line guest text, got %q", guestText)
	}

	// Dynamic slash commands reserve /link and websocket.CloseError 4014 maps cleanly.
	db := &DiscordBridge{}
	db.SetCommands([]SlashCommand{
		{Name: "link", Description: "ignored"},
		{Name: "status", Description: "world status"},
	})
	if _, hasLink := db.commands["link"]; hasLink {
		t.Fatalf("expected reserved /link skipped in SetCommands")
	}
	if _, hasStatus := db.commands["status"]; !hasStatus {
		t.Fatalf("expected custom /status command stored")
	}
	if msg := classifyDiscordOpenError(&websocket.CloseError{Code: 4014, Text: "disallowed"}); !strings.Contains(msg, "Message Content intent") {
		t.Fatalf("expected 4014 refusal message, got %q", msg)
	}
	registerActiveDiscordBridge(db)
	var lost string
	db.SetOnLost(func(r string) { lost = r })
	unregisterActiveDiscordBridge(db)
	if !db.HandleCloseCode(4004) || !strings.Contains(lost, "refused the token") {
		t.Fatalf("expected HandleCloseCode(4004) to invoke onLost, got %q", lost)
	}
}
