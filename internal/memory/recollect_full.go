package memory

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"
)

// StorySought mirrors `STORY.sought` in kazusa-ref `memory/retrieve.ts:150` (#292).
const StorySought = 0.55

func entityNearness(e RenderEntityInput) float64 {
	for _, sig := range e.Signals {
		if sig == SigMention {
			return math.Inf(1)
		}
	}
	if e.Recalled != nil {
		return *e.Recalled
	}
	return 0
}

// NearestStory returns the personal story entity nearest to the query, preferring mentions (#292).
func NearestStory(entities []RenderEntityInput) (RenderEntityInput, bool) {
	var best RenderEntityInput
	found := false
	for _, e := range entities {
		if e.Personal == nil || e.Personal.Kind != "story" {
			continue
		}
		if !found || entityNearness(e) > entityNearness(best) {
			best = e
			found = true
		}
	}
	return best, found
}

// WithNearestStory ensures the nearest sought story keeps a slot in `kept` when its nearness >= StorySought (#292).
func WithNearestStory(found []RenderEntityInput, kept []RenderEntityInput) []RenderEntityInput {
	if len(kept) == 0 {
		return kept
	}
	story, ok := NearestStory(found)
	if !ok {
		return kept
	}
	for _, k := range kept {
		if k.ID == story.ID {
			return kept
		}
	}
	if entityNearness(story) < StorySought {
		return kept
	}
	out := make([]RenderEntityInput, len(kept))
	copy(out, kept)
	out[len(out)-1] = story
	return out
}

// EpisodeRecallOptions configures episode search inside `RecallMode`.
type EpisodeRecallOptions struct {
	Count     int
	Weights   map[string]float64
	Diversity float64
	Tokens    int
	FadeHours float64
	Context   []string
}

// RecallMode mirrors `RecallMode` in kazusa-ref `memory/recollect.ts`.
type RecallMode struct {
	Episodes     EpisodeRecallOptions
	Signals      []RetrievalSignal
	MaxEntities  int
	EpisodePages *bool
	Associations *bool
	NoteSources  *bool
	StorySources bool
}

// ActiveRecall mirrors `ACTIVE_RECALL` in kazusa-ref `memory/recollect.ts`.
var ActiveRecall = RecallMode{
	Episodes: EpisodeRecallOptions{
		Count:     4,
		Tokens:    2000,
		Weights:   map[string]float64{"text": 1},
		Diversity: 1,
	},
	Signals:      []RetrievalSignal{SigMention, SigKeyword, SigSemantic, SigStory},
	MaxEntities:  5,
	StorySources: true,
}

// RecollectedEpisode is the minimal episode shape used by `Recollect`.
type RecollectedEpisode struct {
	ID    string
	Lines []string
}

// RecollectQuery carries search parameters passed to a `ChatReaderFunc`.
type RecollectQuery struct {
	Texts       []string
	Context     string
	Speakers    []string
	ChatID      string
	Cues        []NoteSourceCue
	RecencyFrom int64
	RecencyNow  int64
	MaxEpisodes int
	Diversity   float64
	Budget      int
	Weights     map[string]float64
}

// ChatReaderFunc mirrors `ChatReader` in kazusa-ref `memory/recollect.ts`.
type ChatReaderFunc func(agentID string, q RecollectQuery) []RecollectedEpisode

// Recollection mirrors `Recollection` in kazusa-ref `memory/recollect.ts`.
type Recollection struct {
	Entities []RetrievedEntity
	Episodes []RecollectedEpisode
}

var reLastSpeakerChat = regexp.MustCompile("(?m)^\\s*-\\s*\\[[^\\]`]*`((?:user:)?[^`]+)`[^\\]]*\\]\\s*\\(chat:([^)]+)\\)")

func hasAnySignal(signals, allowed []RetrievalSignal) bool {
	if len(allowed) == 0 {
		return true
	}
	for _, s := range signals {
		for _, a := range allowed {
			if s == a {
				return true
			}
		}
	}
	return false
}

// WikiCuesFromEntities extracts dated note source cues from retrieved entities.
func WikiCuesFromEntities(wm *WorldModel, entities []RetrievedEntity, limit int) []NoteSourceCue {
	if limit <= 0 {
		limit = MaxNoteSources
	}
	var out []NoteSourceCue
	for _, e := range entities {
		if len(out) >= limit {
			break
		}
		for _, n := range e.Page.Notes {
			if len(out) >= limit {
				break
			}
			t, err := time.Parse("2006-01-02", n.Date)
			if err != nil {
				continue
			}
			from := t.UTC().UnixMilli()
			var speakers []string
			if m := reNoteSpeaker.FindStringSubmatch(n.Source); len(m) == 2 {
				speakers = []string{m[1], "user:" + m[1]}
			}
			out = append(out, NoteSourceCue{
				ID:       fmt.Sprintf("%s#%d", e.ID, len(out)),
				Words:    n.Text,
				FromMS:   from,
				ToMS:     from + DayMS,
				Speakers: speakers,
			})
		}
	}
	return out
}

// Recollect mirrors `recollect` in kazusa-ref `memory/recollect.ts`.
func Recollect(wm *WorldModel, idx *IndexDB, chats ChatReaderFunc, req RetrieveRequest, nowMS int64, mode RecallMode) Recollection {
	runWiki := func(recalled []RecollectedEpisode) []RetrievedEntity {
		r := req
		if len(recalled) > 0 && (mode.EpisodePages == nil || *mode.EpisodePages) {
			lim := EpisodePages
			if len(recalled) < lim {
				lim = len(recalled)
			}
			var extra []string
			for _, ep := range recalled[:lim] {
				extra = append(extra, strings.Join(ep.Lines, "\n"))
			}
			r.Stimulus = strings.TrimSpace(r.Stimulus + "\n" + strings.Join(extra, "\n"))
		}
		ranked := Retrieve(wm, idx, r)
		var out []RetrievedEntity
		for _, e := range ranked {
			if hasAnySignal(e.Signals, mode.Signals) {
				out = append(out, e)
				if mode.MaxEntities > 0 && len(out) >= mode.MaxEntities {
					break
				}
			}
		}
		return out
	}

	if chats == nil {
		return Recollection{Entities: runWiki(nil)}
	}
	var cues []NoteSourceCue
	if mode.NoteSources == nil || *mode.NoteSources {
		cues = WikiCuesFromEntities(wm, runWiki(nil), MaxNoteSources)
	}

	var speakers []string
	chatID := ""
	matches := reLastSpeakerChat.FindAllStringSubmatch(req.Stimulus, -1)
	if len(matches) > 0 && mode.Episodes.FadeHours > 0 {
		last := matches[len(matches)-1]
		speakers = []string{last[1]}
		chatID = last[2]
	}

	ctxLine := ""
	if len(mode.Episodes.Context) > 0 {
		ctxLine = strings.Join(mode.Episodes.Context, "\n")
	}
	recencyFrom := int64(0)
	if mode.Episodes.FadeHours > 0 {
		recencyFrom = nowMS - int64(mode.Episodes.FadeHours*3_600_000)
	}
	episodes := chats(req.AgentID, RecollectQuery{
		Texts:       []string{req.Stimulus},
		Context:     ctxLine,
		Speakers:    speakers,
		ChatID:      chatID,
		Cues:        cues,
		RecencyFrom: recencyFrom,
		RecencyNow:  nowMS,
		MaxEpisodes: mode.Episodes.Count,
		Diversity:   mode.Episodes.Diversity,
		Budget:      mode.Episodes.Tokens,
		Weights:     mode.Episodes.Weights,
	})
	return Recollection{
		Entities: runWiki(episodes),
		Episodes: episodes,
	}
}
