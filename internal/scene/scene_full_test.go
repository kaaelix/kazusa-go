package scene

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSceneTimesBackdropsAndRestingPortrait(t *testing.T) {
	times, err := ValidateSceneTimes([]SceneTimeBand{{Name: "night", From: "19:00"}, {Name: "day", From: "06:00"}})
	if err != nil || times[0].Name != "day" {
		t.Fatalf("expected sorted times, got %+v err=%v", times, err)
	}
	if _, err := ValidateSceneTimes([]SceneTimeBand{{Name: "day", From: "06:00"}, {Name: "dusk", From: "06:00"}}); err == nil {
		t.Fatalf("expected duplicate from error")
	}

	lib := t.TempDir()
	cafe := filepath.Join(lib, "cafe")
	_ = os.MkdirAll(cafe, 0o755)
	_ = os.WriteFile(filepath.Join(cafe, "rain-dusk.png"), []byte("PNG"), 0o644)
	_ = os.WriteFile(filepath.Join(cafe, "backdrops.json"), []byte(`{"states":{"rain":"Raining"}}`), 0o644)
	bs, ok := ReadBackdropSet(lib, "cafe")
	if !ok || bs.Files["rain-dusk"].State != "rain" || bs.Files["rain-dusk"].Time != "dusk" {
		t.Fatalf("unexpected backdrop set: ok=%v %+v", ok, bs)
	}

	rp, ok := RestingPortrait([]PortraitItem{
		{Name: "maid-happy", Outfit: "maid", Mood: "happy"},
		{Name: "smug", Mood: "smug"},
		{Name: "calm", Mood: "calm"},
	})
	if !ok || rp.Name != "calm" {
		t.Fatalf("expected calm resting portrait, got ok=%v %+v", ok, rp)
	}
}
