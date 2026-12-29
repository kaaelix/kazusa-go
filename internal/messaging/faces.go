package messaging

import "sort"

type PortraitInfo struct {
	Mood   string
	Outfit string
}

type PortraitSet struct {
	Default   string
	Portraits map[string]PortraitInfo
}

type FaceRef struct {
	Name string `json:"name"`
	Seen string `json:"seen,omitempty"`
}

type FacedBubble struct {
	Text string   `json:"text"`
	Type string   `json:"type,omitempty"`
	Face *FaceRef `json:"face,omitempty"`
}

func FaceTag(mood string) string {
	return "[face=" + mood + "]"
}

// FaceMoods mirrors `faceMoods` in kazusa-ref `messaging/faces.ts`.
func FaceMoods(set PortraitSet, worn string) []string {
	if set.Default == "" {
		return nil
	}
	collect := func(outfit string) []string {
		seen := make(map[string]bool)
		var out []string
		for _, p := range set.Portraits {
			if p.Outfit == outfit && !seen[p.Mood] {
				seen[p.Mood] = true
				out = append(out, p.Mood)
			}
		}
		return out
	}
	moods := collect(worn)
	if len(moods) == 0 {
		moods = collect("")
	}
	sort.Strings(moods)
	return moods
}

// KnownMoods mirrors `knownMoods` in kazusa-ref `messaging/faces.ts`.
func KnownMoods(set PortraitSet) []string {
	if set.Default == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, p := range set.Portraits {
		if !seen[p.Mood] {
			seen[p.Mood] = true
			out = append(out, p.Mood)
		}
	}
	sort.Strings(out)
	return out
}

// SayFaces mirrors `sayFaces` in kazusa-ref `messaging/faces.ts`: only emits `seen` when the face changes.
func SayFaces(bubbles []struct {
	Text string
	Type string
	Face string
}, shown string) []FacedBubble {
	last := shown
	out := make([]FacedBubble, len(bubbles))
	for i, b := range bubbles {
		fb := FacedBubble{Text: b.Text, Type: b.Type}
		if b.Face != "" {
			ref := &FaceRef{Name: b.Face}
			if b.Face != last {
				ref.Seen = FaceTag(b.Face)
			}
			last = b.Face
			fb.Face = ref
		}
		out[i] = fb
	}
	return out
}
