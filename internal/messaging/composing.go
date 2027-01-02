package messaging

import (
	"math"
	"strings"
	"unicode"
)

type Medium string

const (
	MediumTyping   Medium = "typing"
	MediumSpeaking Medium = "speaking"
)

type ScriptRates struct {
	Letters float64
	Han     float64
	Kana    float64
	Hangul  float64
}

type ComposingRates struct {
	Speaking ScriptRates
	Typing   ScriptRates
}

// DefaultComposingRates mirrors `COMPOSING_RATES` in kazusa-ref `packages/client/src/speech.ts`.
func DefaultComposingRates() ComposingRates {
	return ComposingRates{
		Speaking: ScriptRates{Letters: 12, Han: 5, Kana: 8, Hangul: 7},
		Typing:   ScriptRates{Letters: 3, Han: 0.75, Kana: 1.5, Hangul: 1.2},
	}
}

const (
	stickerSeconds = 1.5
	minSeconds     = 0.3
)

func isKana(r rune) bool {
	return unicode.In(r, unicode.Hiragana, unicode.Katakana)
}

func isSpoken(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r)
}

func secondsOfRune(r rune, medium Medium, rates ComposingRates) float64 {
	rate := rates.Speaking
	if medium == MediumTyping {
		rate = rates.Typing
	}
	switch {
	case unicode.In(r, unicode.Han):
		return 1.0 / rate.Han
	case isKana(r):
		return 1.0 / rate.Kana
	case unicode.In(r, unicode.Hangul):
		return 1.0 / rate.Hangul
	case medium == MediumTyping || isSpoken(r):
		return 1.0 / rate.Letters
	default:
		return 0
	}
}

func isGraphemeExtend(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me, unicode.Mc) ||
		r == 0xFE0E || r == 0xFE0F ||
		(r >= 0x1F3FB && r <= 0x1F3FF) ||
		(r >= 0xE0020 && r <= 0xE007F)
}

func isRegionalIndicator(r rune) bool {
	return r >= 0x1F1E6 && r <= 0x1F1FF
}

// splitGraphemes segments text into grapheme clusters without external deps,
// matching `Intl.Segmenter(..., { granularity: "grapheme" })` for CRLF, combining marks,
// skin-tone/VS/tag sequences, ZWJ emoji chains, and regional indicator pairs.
func splitGraphemes(text string) []string {
	rs := []rune(text)
	if len(rs) == 0 {
		return nil
	}
	out := make([]string, 0, len(rs))
	for i := 0; i < len(rs); {
		start := i
		r := rs[i]
		i++
		if r == '\r' && i < len(rs) && rs[i] == '\n' {
			i++
			out = append(out, string(rs[start:i]))
			continue
		}
		if isRegionalIndicator(r) {
			if i < len(rs) && isRegionalIndicator(rs[i]) {
				i++
			}
			for i < len(rs) && isGraphemeExtend(rs[i]) {
				i++
			}
			out = append(out, string(rs[start:i]))
			continue
		}
		for i < len(rs) {
			if isGraphemeExtend(rs[i]) {
				i++
				continue
			}
			if rs[i] == 0x200D && i+1 < len(rs) {
				i += 2
				continue
			}
			break
		}
		out = append(out, string(rs[start:i]))
	}
	return out
}

func secondsOfCluster(cluster string, medium Medium, rates ComposingRates) float64 {
	var first rune
	for _, r := range cluster {
		first = r
		break
	}
	return secondsOfRune(first, medium, rates)
}

func spacedCluster(cluster string) bool {
	var first rune
	for _, r := range cluster {
		first = r
		break
	}
	return spacedRune(first)
}

// ComposingMs computes typing/speaking duration in sim ms (isSticker=true uses 1.5s pick time).
func ComposingMs(text string, isSticker bool, medium Medium, rates ComposingRates) int64 {
	seconds := 0.0
	if isSticker {
		seconds = stickerSeconds
	} else {
		for _, g := range splitGraphemes(text) {
			seconds += secondsOfCluster(g, medium, rates)
		}
	}
	if seconds < minSeconds {
		seconds = minSeconds
	}
	return int64(math.Round(1000.0 * seconds))
}

func spacedRune(r rune) bool {
	return isSpoken(r) && !unicode.In(r, unicode.Han) && !isKana(r)
}

func saidUpTo(clusters []string, fraction float64, rates ComposingRates) int {
	total := 0.0
	for _, g := range clusters {
		total += secondsOfCluster(g, MediumSpeaking, rates)
	}
	if fraction < 0 {
		fraction = 0
	}
	reached := total * fraction
	spent := 0.0
	end := 0
	for ; end < len(clusters); end++ {
		sec := secondsOfCluster(clusters[end], MediumSpeaking, rates)
		if spent+sec > reached+1e-9 {
			break
		}
		spent += sec
	}
	return end
}

// HeardOf returns the whole-unit prefix heard when interrupted at `fraction`.
func HeardOf(text string, fraction float64, rates ComposingRates) string {
	if fraction >= 1 {
		return text
	}
	clusters := splitGraphemes(text)
	end := saidUpTo(clusters, fraction, rates)
	if end < len(clusters) && spacedCluster(clusters[end]) {
		for end > 0 && spacedCluster(clusters[end-1]) {
			end--
		}
	}
	kept := strings.TrimRightFunc(strings.Join(clusters[:end], ""), func(r rune) bool {
		return isJSSpace(r) || unicode.IsPunct(r)
	})
	for _, g := range splitGraphemes(kept) {
		if secondsOfCluster(g, MediumSpeaking, rates) > 0 {
			return kept
		}
	}
	return ""
}

// SayingOf returns the grapheme-by-grapheme reveal prefix at `fraction`.
func SayingOf(text string, fraction float64, rates ComposingRates) string {
	if fraction >= 1 {
		return text
	}
	if !(fraction > 0) {
		return ""
	}
	clusters := splitGraphemes(text)
	return strings.Join(clusters[:saidUpTo(clusters, fraction, rates)], "")
}

// CutOff formats an interrupted line as `heard—`.
func CutOff(text string, fraction float64, rates ComposingRates) string {
	if fraction >= 1 {
		return text
	}
	heard := HeardOf(text, fraction, rates)
	if heard == "" {
		return ""
	}
	return heard + "—"
}
