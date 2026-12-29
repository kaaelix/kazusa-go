package voices

import "testing"

func TestMomentSpacingAndScore(t *testing.T) {
	now := int64(10 * 3_600_000)
	if got := Spacing(now, nil, false, 0); got != 1 {
		t.Fatalf("expected 1 with no history, got %v", got)
	}
	if got := Spacing(now, []int64{now - 30*60_000}, false, 0); got != 0 {
		t.Fatalf("expected 0 within quiet hour, got %v", got)
	}
	if got := Spacing(now, []int64{now - 2*3_600_000, now - 3*3_600_000, now - 4*3_600_000}, false, 0); got != 0 {
		t.Fatalf("expected 0 at daily cap, got %v", got)
	}
	w := MomentWeights{
		Limit:  0.5,
		Them:   map[string]float64{"CLOSE": 1},
		Around: map[string]float64{"FINE": 1},
		News:   map[string]float64{"STORY": 1},
		Still:  map[string]float64{"FREE": 0.4},
		Moving: map[string]float64{"FREE": 0.8},
	}
	s := Score(w, MomentAnswers{Them: "CLOSE", Around: "FINE", News: "STORY", Typing: "FREE"}, true, 1, 1)
	if s != 0.9 {
		t.Fatalf("expected 0.9 score moving, got %v", s)
	}
}
