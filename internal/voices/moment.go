package voices

import "math"

const (
	voiceHourMS  = 3_600_000.0
	voiceQuietMS = voiceHourMS
	voiceEasedMS = 4 * voiceHourMS
	voicePerDay  = 3
)

type MomentAnswers struct {
	Them   string // "ABOVE", "DISTANT", "JUNIOR", "CLOSE"
	News   string // "ONE_LINE", "NOTHING", "LIVELY", "STORY"
	Typing string // "FREE", "AWKWARD", "HARD"
	Around string // "HUSH", "SOME", "FINE"
}

type MomentWeights struct {
	Limit  float64
	Them   map[string]float64
	News   map[string]float64
	Still  map[string]float64
	Moving map[string]float64
	Around map[string]float64
}

// Spacing mirrors `spacing` in kazusa-ref `voices/moment.ts`: returns 0..1 multiplier.
func Spacing(nowMS int64, sentMS []int64, hasTrip bool, tripFromMS int64) float64 {
	if hasTrip {
		for _, at := range sentMS {
			if at <= nowMS && at >= tripFromMS {
				return 0
			}
		}
	}
	var todayCount int
	var latest int64 = -1
	dayAgo := nowMS - int64(24*voiceHourMS)
	for _, at := range sentMS {
		if at <= nowMS && at > dayAgo {
			todayCount++
			if at > latest {
				latest = at
			}
		}
	}
	if todayCount >= voicePerDay {
		return 0
	}
	if todayCount == 0 {
		return 1
	}
	since := float64(nowMS - latest)
	if since < voiceQuietMS {
		return 0
	}
	return math.Min(1.0, 0.5+(0.5*(since-voiceQuietMS))/(voiceEasedMS-voiceQuietMS))
}

// Score mirrors `score` in kazusa-ref `voices/moment.ts`.
func Score(w MomentWeights, a MomentAnswers, moving bool, spaced, habit float64) float64 {
	typingWeights := w.Still
	if moving {
		typingWeights = w.Moving
	}
	return w.Them[a.Them] * w.Around[a.Around] * ((w.News[a.News] + typingWeights[a.Typing]) / 2.0) * spaced * habit
}
