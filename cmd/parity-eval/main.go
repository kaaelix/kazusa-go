package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/f1yingbanana/kazusa-go/internal/bridges"
	"github.com/f1yingbanana/kazusa-go/internal/contextengine"
	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/location"
	"github.com/f1yingbanana/kazusa-go/internal/markdown"
	"github.com/f1yingbanana/kazusa-go/internal/memory"
	"github.com/f1yingbanana/kazusa-go/internal/messaging"
	"github.com/f1yingbanana/kazusa-go/internal/perception"
	"github.com/f1yingbanana/kazusa-go/internal/skills"
	"github.com/f1yingbanana/kazusa-go/internal/stats"
	"github.com/f1yingbanana/kazusa-go/internal/taskman"
	"github.com/f1yingbanana/kazusa-go/internal/voices"
	"github.com/f1yingbanana/kazusa-go/internal/worldupdate"
)

type req struct {
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args"`
}

func main() {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read stdin: %v\n", err)
		os.Exit(1)
	}
	var batch []req
	if err := json.Unmarshal(raw, &batch); err != nil {
		fmt.Fprintf(os.Stderr, "decode batch: %v\n", err)
		os.Exit(1)
	}
	results := make([]any, len(batch))
	for i, r := range batch {
		switch r.Op {
		case "weighReply":
			var p struct {
				Scores map[string]string      `json:"scores"`
				Habit  string                 `json:"habit"`
				Counts perception.ReplyCounts `json:"counts"`
			}
			_ = json.Unmarshal(r.Args, &p)
			v, ok := perception.WeighReply(p.Scores, perception.Habit(p.Habit), p.Counts, perception.DefaultReplyWeights())
			if !ok {
				results[i] = nil
			} else {
				results[i] = v
			}
		case "desiresLevelsAt":
			var p struct {
				Rec *desires.DesireRecord `json:"record"`
				At  int64                 `json:"at"`
			}
			_ = json.Unmarshal(r.Args, &p)
			cfg := desires.DefaultConfig()
			lvls := desires.LevelsAt(cfg, p.Rec, p.At)
			states := map[string]string{}
			for k, v := range lvls {
				states[k] = desires.StateOf(cfg, v)
			}
			results[i] = map[string]any{"levels": lvls, "states": states}
		case "desiresStartAndLevels":
			var p struct {
				AnchorAt int64             `json:"anchorAt"`
				Until    int64             `json:"until"`
				Effects  map[string]string `json:"effects"`
				EvalAt   int64             `json:"evalAt"`
			}
			_ = json.Unmarshal(r.Args, &p)
			cfg := desires.DefaultConfig()
			anchored := desires.AnchorAt(cfg, nil, p.AnchorAt)
			started := desires.StartEffects(cfg, anchored, desires.TaskRef{ID: "t1", Until: p.Until}, p.Effects)
			lvls := desires.LevelsAt(cfg, &started, p.EvalAt)
			results[i] = lvls
		case "withNote":
			var p struct {
				Raw       string `json:"raw"`
				Date      string `json:"date"`
				Source    string `json:"source"`
				Certainty string `json:"certainty"`
				Text      string `json:"text"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = memory.WithNote(p.Raw, memory.NewNote{
				Date: p.Date, Source: p.Source, Certainty: p.Certainty, Text: p.Text,
			})
		case "withPlan":
			var p struct {
				Raw  string `json:"raw"`
				Date string `json:"date"`
				Plan string `json:"plan"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = memory.WithPlan(p.Raw, p.Date, p.Plan)
		case "withField":
			var p struct {
				Raw   string `json:"raw"`
				Field string `json:"field"`
				Value string `json:"value"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = memory.WithField(p.Raw, p.Field, p.Value)
		case "linesAndTidy":
			var p struct {
				Text  string `json:"text"`
				Aloud bool   `json:"aloud"`
			}
			_ = json.Unmarshal(r.Args, &p)
			ls := messaging.Lines(p.Text)
			results[i] = map[string]any{"lines": ls, "tidy": messaging.TidyBubbles(ls, p.Aloud)}
		case "composingMs":
			var p struct {
				Text      string `json:"text"`
				IsSticker bool   `json:"isSticker"`
				Medium    string `json:"medium"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = messaging.ComposingMs(p.Text, p.IsSticker, messaging.Medium(p.Medium), messaging.DefaultComposingRates())
		case "addressesThem":
			var p struct {
				Text        string   `json:"text"`
				ChatKind    string   `json:"chatKind"`
				MemberCount int      `json:"memberCount"`
				Names       []string `json:"names"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = contextengine.AddressesThem(p.Text, p.ChatKind, p.MemberCount, p.Names)
		case "ledgerCutoff":
			var p struct {
				SimTimeMS int64 `json:"simTimeMs"`
				Hours     int   `json:"hours"`
				GridHours int   `json:"gridHours"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = contextengine.LedgerCutoff(p.SimTimeMS, p.Hours, p.GridHours)
		case "locationMap":
			var p struct {
				PlaceTexts []string `json:"placeTexts"`
				From       string   `json:"from"`
				To         string   `json:"to"`
				LabelOf    string   `json:"labelOf"`
				VisibleOf  string   `json:"visibleOf"`
			}
			_ = json.Unmarshal(r.Args, &p)
			places := make([]location.Place, 0, len(p.PlaceTexts))
			for _, txt := range p.PlaceTexts {
				if pl, err := location.ParsePlace(txt); err == nil {
					places = append(places, pl)
				}
			}
			wm := location.BuildMap(places, nil)
			route, err := wm.RouteBetweenFull(p.From, p.To)
			errStr := ""
			desc := ""
			if err != nil {
				errStr = err.Error()
			} else {
				desc = location.DescribeTravelRoute(route)
			}
			results[i] = map[string]any{
				"error":     errStr,
				"minutes":   route.Minutes,
				"legs":      route.Legs,
				"describe":  desc,
				"label":     wm.PlaceLabelFull(p.LabelOf),
				"ancestors": wm.Ancestors(p.LabelOf),
				"visible":   wm.VisibleFromFull(p.VisibleOf),
			}
		case "locationCrossings":
			var p struct {
				A        location.ActorLocation `json:"a"`
				B        location.ActorLocation `json:"b"`
				Now      int64                  `json:"now"`
				WindowMS int64                  `json:"windowMs"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = location.Crossings(p.A, p.B, p.Now, p.WindowMS)
		case "seededRoll":
			var p struct {
				Parts []any `json:"parts"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = location.SeededRoll(p.Parts)
		case "familiarityUses":
			var p struct {
				Sender   string   `json:"sender"`
				Audience []string `json:"audience"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = memory.UsesOfMessage(p.Sender, p.Audience)
		case "familiarityWithUse":
			var p struct {
				Record memory.FamiliarityRecord `json:"record"`
				ID     string                   `json:"id"`
				At     int64                    `json:"at"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = memory.WithUse(p.Record, p.ID, p.At, memory.DefaultFamiliarityConfig())
		case "familiarityActivation":
			var p struct {
				Uses  memory.Uses `json:"uses"`
				Now   int64       `json:"now"`
				Decay float64     `json:"decay"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = memory.Activation(p.Uses, p.Now, p.Decay)
		case "statsEval":
			var p struct {
				Catalog []stats.StatDef  `json:"catalog"`
				Record  *stats.FullRecord `json:"record"`
				Changes map[string]any   `json:"changes"`
				Present []stats.PresentPerson `json:"present"`
			}
			_ = json.Unmarshal(r.Args, &p)
			ch := stats.OwnChanges(p.Catalog, p.Record, p.Changes)
			rec := stats.FullRecord{}
			if p.Record != nil {
				rec = *p.Record
			}
			for _, c := range ch {
				ent := stats.StatEntry{Value: c.Value, At: 1000, By: "character"}
				rec = stats.WithEntry(&rec, stats.StatTarget{Name: c.Stat.Name, Toward: c.Toward}, &ent)
			}
			txt := stats.StatsTextFull(stats.StatsView{
				Catalog: p.Catalog,
				Record:  &rec,
				Present: p.Present,
			})
			results[i] = map[string]any{"changes": ch, "text": txt, "record": rec}
		case "frontmatter":
			var p struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(r.Args, &p)
			data, body, err := markdown.ReadFrontmatter[map[string]any](p.Text)
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			results[i] = map[string]any{"data": data, "body": body, "error": errStr}
		case "conversationId":
			var p struct {
				Participant string `json:"participant"`
				SessionKey  string `json:"sessionKey"`
			}
			_ = json.Unmarshal(r.Args, &p)
			cid, err := messaging.CanonicalConversationID(p.Participant, p.SessionKey)
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			results[i] = map[string]any{"chatId": cid, "error": errStr}
		case "stimulusKey":
			var p struct {
				SessionKey string `json:"sessionKey"`
				ID         string `json:"id"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = perception.StimulusKeySHA256(p.SessionKey, p.ID)
		case "mergeMarkdown":
			var p struct {
				Base     *string                 `json:"base"`
				Template string                  `json:"template"`
				Live     string                  `json:"live"`
				Policy   worldupdate.MergePolicy `json:"policy"`
			}
			_ = json.Unmarshal(r.Args, &p)
			res := worldupdate.MergeMarkdown(p.Base, p.Template, p.Live, p.Policy)
			var cParts []string
			for _, c := range res.Conflicts {
				cParts = append(cParts, c.Part)
			}
			results[i] = map[string]any{
				"text":       res.Text,
				"conflicts":  cParts,
				"keptTheirs": res.KeptTheirs,
			}
		case "sameMarkdown":
			var p struct {
				A      string   `json:"a"`
				B      string   `json:"b"`
				Ignore []string `json:"ignore"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = worldupdate.SameMarkdown(p.A, p.B, p.Ignore...)
		case "bridgeHelpers":
			var p struct {
				Platform   string            `json:"platform"`
				AccountID  string            `json:"accountId"`
				RawName    string            `json:"rawName"`
				WebhookRaw string            `json:"webhookRaw"`
				MentionTxt string            `json:"mentionText"`
				Names      map[string]string `json:"names"`
				ReadableIn string            `json:"readableIn"`
				Mentions   map[string]string `json:"mentions"`
			}
			_ = json.Unmarshal(r.Args, &p)
			mt, ids := bridges.WithMentions(p.MentionTxt, p.Names)
			results[i] = map[string]any{
				"guestId":     bridges.GuestID(p.Platform, p.AccountID),
				"guestName":   bridges.GuestName(p.RawName),
				"webhookName": bridges.WebhookName(p.WebhookRaw),
				"withMention": mt,
				"mentionIds":  ids,
				"readable":    bridges.Readable(p.ReadableIn, p.Mentions, "", false),
			}
		case "voiceHelpers":
			var p struct {
				Pasted    string               `json:"pasted"`
				WavB64    string               `json:"wavB64"`
				NowMS     int64                `json:"nowMs"`
				SentMS    []int64              `json:"sentMs"`
				HasTrip   bool                 `json:"hasTrip"`
				TripFrom  int64                `json:"tripFromMs"`
				Weights   voices.MomentWeights `json:"weights"`
				Answers   voices.MomentAnswers `json:"answers"`
				Moving    bool                 `json:"moving"`
				Habit     float64              `json:"habit"`
				Style     string               `json:"style"`
				Source    string               `json:"source"`
				Mood      string               `json:"mood"`
				Angle     bool                 `json:"angle"`
			}
			_ = json.Unmarshal(r.Args, &p)
			vid, ok := voices.VoiceIDIn(p.Pasted)
			wav, _ := base64.StdEncoding.DecodeString(p.WavB64)
			sp := voices.Spacing(p.NowMS, p.SentMS, p.HasTrip, p.TripFrom)
			sc := voices.Score(p.Weights, p.Answers, p.Moving, sp, p.Habit)
			results[i] = map[string]any{
				"voiceId":     vid,
				"voiceIdOk":   ok,
				"isWave":      voices.IsWave(wav),
				"waveSeconds": voices.WaveSeconds(wav),
				"spacing":     sp,
				"score":       sc,
				"cue":         voices.SpeakingCue(p.Style, p.Source, p.Mood, p.Angle),
			}
		case "ttsMock":
			var p struct {
				BaseURL string `json:"baseUrl"`
				APIKey  string `json:"apiKey"`
				VoiceID string `json:"voiceId"`
				Text    string `json:"text"`
			}
			_ = json.Unmarshal(r.Args, &p)
			cl := voices.NewClient(p.BaseURL, p.APIKey)
			data, ct, err := cl.Speak(context.Background(), voices.SpeakRequest{Provider: "irodori", VoiceID: p.VoiceID, Text: p.Text})
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			results[i] = map[string]any{"b64": base64.StdEncoding.EncodeToString(data), "contentType": ct, "error": errStr}
		case "embedMock":
			var p struct {
				BaseURL string   `json:"baseUrl"`
				APIKey  string   `json:"apiKey"`
				Model   string   `json:"model"`
				Texts   []string `json:"texts"`
			}
			_ = json.Unmarshal(r.Args, &p)
			emb := memory.NewOpenAIBatchEmbedder(p.BaseURL, p.Model, "openai", func() string { return p.APIKey }, nil)
			vecs, err := emb.Embed(context.Background(), p.Texts, 10*time.Second)
			errStr := ""
			if err != nil {
				errStr = err.Error()
			}
			results[i] = map[string]any{"vectors": vecs, "error": errStr}
		case "taskmanNotesWithin":
			var p struct {
				Notes     []taskman.TurnNote `json:"notes"`
				MaxTokens int                `json:"maxTokens"`
			}
			_ = json.Unmarshal(r.Args, &p)
			kept := taskman.NotesWithin(p.Notes, p.MaxTokens, func(n taskman.TurnNote) int {
				return len(n.Text)
			})
			results[i] = kept
		case "skillRevision":
			var p struct {
				Name   string            `json:"name"`
				Copies []skills.SkillCopy `json:"copies"`
				Cwd    string            `json:"cwd"`
			}
			_ = json.Unmarshal(r.Args, &p)
			results[i] = skills.SkillRevision(p.Name, p.Copies, p.Cwd)
		default:
			results[i] = map[string]string{"error": "unknown op: " + r.Op}
		}
	}
	out, _ := json.Marshal(results)
	_, _ = os.Stdout.Write(out)
}
