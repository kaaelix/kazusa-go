package perception

import "math"

// Habit is how a character behaves with their phone (lasting trait).
type Habit string

const (
	HabitSlow     Habit = "SLOW"
	HabitOrdinary Habit = "ORDINARY"
	HabitFloods   Habit = "FLOODS"
)

// ReplyWeights mirrors `WEIGHTS` in kazusa-ref `perception/reply-score.ts`.
type ReplyWeights struct {
	Talk          float64 `yaml:"talk"`
	Ask           float64 `yaml:"ask"`
	Stuck         float64 `yaml:"stuck"`
	None          float64 `yaml:"none"`
	Some          float64 `yaml:"some"`
	Friend        float64 `yaml:"friend"`
	Compels       float64 `yaml:"compels"`
	Spark         float64 `yaml:"spark"`
	Slow          float64 `yaml:"slow"`
	Floods        float64 `yaml:"floods"`
	No            float64 `yaml:"no"`
	Peek          float64 `yaml:"peek"`
	FloodsPeek    float64 `yaml:"floodsPeek"`
	TiresFrom     float64 `yaml:"tiresFrom"`
	PerText       float64 `yaml:"perText"`
	FloodsPerText float64 `yaml:"floodsPerText"`
	TiresMost     float64 `yaml:"tiresMost"`
	PerChat       float64 `yaml:"perChat"`
	ChatsMost     float64 `yaml:"chatsMost"`
	Ease          float64 `yaml:"ease"`
	Bar           float64 `yaml:"bar"`
	GroupFrom     float64 `yaml:"groupFrom"`
	PerLine       float64 `yaml:"perLine"`
	PerOwn        float64 `yaml:"perOwn"`
	OutsiderOwn   float64 `yaml:"outsiderOwn"`
	Closed        float64 `yaml:"closed"`
	Holds         int     `yaml:"holds"`
}

func DefaultReplyWeights() ReplyWeights {
	return ReplyWeights{
		Talk:          1.05,
		Ask:           3.93,
		Stuck:         5,
		None:          0.2,
		Some:          0.91,
		Friend:        1,
		Compels:       1.1,
		Spark:         0.7,
		Slow:          -0.35,
		Floods:        0.63,
		No:            3.4,
		Peek:          1.5,
		FloodsPeek:    0.5,
		TiresFrom:     2,
		PerText:       0.4,
		FloodsPerText: 0.06,
		TiresMost:     6,
		PerChat:       0.2,
		ChatsMost:     0.6,
		Ease:          0.4,
		Bar:           1,
		GroupFrom:     3,
		PerLine:       0.1,
		PerOwn:        0.4,
		OutsiderOwn:   6,
		Closed:        90,
		Holds:         1,
	}
}

// AgainConfig mirrors `AGAIN` in kazusa-ref `perception/reply-score.ts`.
type AgainConfig struct {
	Minutes []float64 `yaml:"minutes"`
	Ask     float64   `yaml:"ask"`
	Talk    float64   `yaml:"talk"`
	Slow    float64   `yaml:"slow"`
	Compels float64   `yaml:"compels"`
	None    float64   `yaml:"none"`
}

func DefaultAgainConfig() AgainConfig {
	return AgainConfig{
		Minutes: []float64{3, 6},
		Ask:     10,
		Talk:    60,
		Slow:    2,
		Compels: 0.6,
		None:    2,
	}
}

type GroupCounts struct {
	Named bool
	Mine  int
}

type ReplyCounts struct {
	Texts       int
	Live        int
	HasAgo      bool
	Ago         float64
	HasMinLeft  bool
	MinutesLeft float64
	Asleep      bool
	Player      bool
	Outsider    bool
	Group       *GroupCounts
}

type ReplyVerdict struct {
	When    string  `json:"when"` // "now", "later", "break", "rest"
	Minutes float64 `json:"minutes,omitempty"`
}

const (
	soonMin   = 0.25
	glanceMin = 1.5
	inHandMin = 10
	goingMin  = 30
	putOffMin = 15
)

// WeighReply is a direct 1:1 port of `weighReply` in kazusa-ref `perception/reply-score.ts`.
func WeighReply(scores map[string]string, habit Habit, counts ReplyCounts, w ReplyWeights) (ReplyVerdict, bool) {
	need := scores["need"]
	pullRaw := scores["pull"]
	free := scores["free"]
	spark := scores["spark"]

	needWeights := map[string]float64{"TALK": w.Talk, "ASK": w.Ask, "STUCK": w.Stuck}
	pullWeights := map[string]float64{"NONE": w.None, "SOME": w.Some, "FRIEND": w.Friend, "COMPELS": w.Compels}
	freeWeights := map[string]float64{"NO": w.No, "PEEK": w.Peek, "YES": 0}
	sparkWeights := map[string]float64{"NO": 0, "SOME": w.Spark / 2, "STRONG": w.Spark}
	habitWeights := map[Habit]float64{HabitSlow: w.Slow, HabitOrdinary: 0, HabitFloods: w.Floods}

	if need != "NOTHING" {
		if _, ok := needWeights[need]; !ok {
			return ReplyVerdict{}, false
		}
	}
	if _, ok := pullWeights[pullRaw]; !ok {
		return ReplyVerdict{}, false
	}
	if _, ok := freeWeights[free]; !ok {
		return ReplyVerdict{}, false
	}
	if _, ok := sparkWeights[spark]; !ok {
		return ReplyVerdict{}, false
	}
	if counts.Group != nil {
		if d := scores["duty"]; d != "NO" && d != "YES" {
			return ReplyVerdict{}, false
		}
	}
	if need == "NOTHING" {
		return ReplyVerdict{When: "rest"}, true
	}

	named := true
	if counts.Group != nil {
		named = counts.Group.Named
	}
	visitor := counts.Group != nil && named && counts.Outsider
	pull := pullRaw
	if (counts.Player || visitor) && pullRaw != "COMPELS" {
		pull = "FRIEND"
	}
	duty := counts.Group != nil && scores["duty"] == "YES"
	real := need != "TALK"

	if counts.Asleep {
		morning := false
		if counts.Group != nil {
			morning = named && (real || counts.Player)
		} else {
			morning = real || counts.Player || counts.Texts <= inHandMin
		}
		if morning {
			return ReplyVerdict{When: "break"}, true
		}
		return ReplyVerdict{When: "rest"}, true
	}

	if duty && (named || real) {
		return ReplyVerdict{When: "now", Minutes: soonMin}, true
	}

	floods := habit == HabitFloods
	want := needWeights[need]*pullWeights[pull] + sparkWeights[spark] + habitWeights[habit]
	hands := freeWeights[free]
	if free == "PEEK" && floods {
		hands = w.FloodsPeek
	}

	ease := 1.0
	if named && counts.Player {
		ease = 0
	} else if named && real {
		ease = w.Ease
	}

	var lengthRaw float64
	if visitor {
		lengthRaw = w.PerOwn * math.Max(0, float64(counts.Group.Mine)-w.OutsiderOwn)
	} else if counts.Group != nil {
		lengthRaw = w.PerLine*math.Max(0, float64(counts.Texts)-w.GroupFrom) + w.PerOwn*float64(counts.Group.Mine)
	} else {
		rate := w.PerText
		if floods {
			rate = w.FloodsPerText
		}
		lengthRaw = rate * math.Max(0, float64(counts.Texts)-w.TiresFrom)
	}
	length := ease * math.Min(w.TiresMost, lengthRaw)

	chats := 0.0
	if !visitor {
		chats = ease * math.Min(w.ChatsMost, w.PerChat*float64(counts.Live))
	}

	called := counts.Group != nil && named && (need == "STUCK" || (counts.Player && free != "NO"))
	if called || want-hands-length-chats >= w.Bar {
		mins := glanceMin
		if need == "STUCK" || (counts.HasAgo && counts.Ago <= inHandMin) {
			mins = soonMin
		}
		return ReplyVerdict{When: "now", Minutes: mins}, true
	}

	if counts.Group != nil {
		owed := (named && (real || counts.Player)) || (!named && need == "STUCK" && want >= w.Bar)
		if !owed {
			return ReplyVerdict{When: "rest"}, true
		}
	} else if !real && !counts.Player {
		going := counts.HasAgo && counts.Ago <= goingMin
		if free == "YES" || counts.Texts > inHandMin || (going && pull != "COMPELS") {
			return ReplyVerdict{When: "rest"}, true
		}
	}

	if free == "YES" || !counts.HasMinLeft {
		return ReplyVerdict{When: "later", Minutes: putOffMin}, true
	}
	return ReplyVerdict{When: "break"}, true
}

// Patience is a direct 1:1 port of `patience` in kazusa-ref `perception/reply-score.ts`.
func Patience(scores map[string]string, habit Habit, again AgainConfig, look int) (float64, bool) {
	if look < 0 || look >= len(again.Minutes) {
		return 0, false
	}
	left := scores["left"]
	pull := scores["pull"]
	free := scores["free"]
	if free != "NO" && free != "PEEK" && free != "YES" {
		return 0, false
	}
	leftMults := map[string]float64{"STUCK": 1, "ASK": again.Ask, "TALK": again.Talk}
	pullMults := map[string]float64{"NONE": again.None, "SOME": 1, "FRIEND": 1, "COMPELS": again.Compels}
	if left != "NOTHING" {
		if _, ok := leftMults[left]; !ok {
			return 0, false
		}
	}
	if _, ok := pullMults[pull]; !ok {
		return 0, false
	}
	minutes := again.Minutes[look]
	if habit == HabitFloods {
		return minutes, true
	}
	if left == "NOTHING" || (left == "TALK" && look > 0) {
		return 0, false
	}
	slowMult := 1.0
	if habit == HabitSlow {
		slowMult = again.Slow
	}
	return minutes * leftMults[left] * slowMult * pullMults[pull], true
}
