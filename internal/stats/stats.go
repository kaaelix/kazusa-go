package stats

import (
	"fmt"
	"strings"
)

type Band struct {
	Name    string  `json:"name"`
	Min     float64 `json:"min"`
	Meaning string  `json:"meaning,omitempty"`
}

type Definition struct {
	Name    string  `json:"name"`
	On      string  `json:"on"`    // "character", "pair", "world"
	Shown   string  `json:"shown"` // "self", "everyone", "nobody"
	Initial float64 `json:"initial"`
	Bands   []Band  `json:"bands"`
}

type Record struct {
	Own    map[string]float64            `json:"own"`
	Toward map[string]map[string]float64 `json:"toward"`
}

func BandOf(def Definition, val float64) Band {
	var out Band
	if len(def.Bands) > 0 {
		out = def.Bands[0]
	}
	for _, b := range def.Bands {
		if val >= b.Min {
			out = b
		}
	}
	return out
}

func StatsText(catalog []Definition, rec Record, towardLabels map[string]string) string {
	var lines []string
	var ownParts []string
	for _, def := range catalog {
		if def.Shown == "nobody" || def.On != "character" {
			continue
		}
		val := def.Initial
		if v, ok := rec.Own[def.Name]; ok {
			val = v
		}
		b := BandOf(def, val)
		if b.Meaning != "" {
			ownParts = append(ownParts, fmt.Sprintf("%s: %s (%s)", def.Name, b.Name, b.Meaning))
		} else {
			ownParts = append(ownParts, fmt.Sprintf("%s: %s", def.Name, b.Name))
		}
	}
	if len(ownParts) > 0 {
		lines = append(lines, strings.Join(ownParts, "; "))
	}
	for targetID, label := range towardLabels {
		var pairParts []string
		for _, def := range catalog {
			if def.Shown == "nobody" || def.On != "pair" {
				continue
			}
			val := def.Initial
			if m, ok := rec.Toward[targetID]; ok {
				if v, ok2 := m[def.Name]; ok2 {
					val = v
				}
			}
			b := BandOf(def, val)
			pairParts = append(pairParts, fmt.Sprintf("%s: %s", def.Name, b.Name))
		}
		if len(pairParts) > 0 {
			lines = append(lines, fmt.Sprintf("Toward %s: %s", label, strings.Join(pairParts, "; ")))
		}
	}
	return strings.Join(lines, "\n")
}
