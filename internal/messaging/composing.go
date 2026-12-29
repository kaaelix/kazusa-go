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

// ComposingMs computes typing/speaking duration in sim ms (isSticker=true uses 1.5s pick time).
func ComposingMs(text string, isSticker bool, medium Medium, rates ComposingRates) int64 {
	seconds := 0.0
	if isSticker {
		seconds = stickerSeconds
	} else {
		for _, r := range text {
			seconds += secondsOfRune(r, medium, rates)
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

func saidUpTo(runes []rune, fraction float64, rates ComposingRates) int {
	total := 0.0
	for _, r := range runes {
		total += secondsOfRune(r, MediumSpeaking, rates)
	}
	if fraction < 0 {
		fraction = 0
	}
	reached := total * fraction
	spent := 0.0
	end := 0
	for ; end < len(runes); end++ {
		sec := secondsOfRune(runes[end], MediumSpeaking, rates)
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
	runes := []rune(text)
	end := saidUpTo(runes, fraction, rates)
	if end < len(runes) && spacedRune(runes[end]) {
		for end > 0 && spacedRune(runes[end-1]) {
			end--
		}
	}
	kept := strings.TrimRightFunc(string(runes[:end]), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsPunct(r)
	})
	for _, r := range kept {
		if secondsOfRune(r, MediumSpeaking, rates) > 0 {
			return kept
		}
	}
	return ""
}

// SayingOf returns the character-by-character reveal prefix at `fraction`.
func SayingOf(text string, fraction float64, rates ComposingRates) string {
	if fraction >= 1 {
		return text
	}
	if fraction <= 0 {
		return ""
	}
	runes := []rune(text)
	return string(runes[:saidUpTo(runes, fraction, rates)])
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
