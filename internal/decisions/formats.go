package decisions

import (
	"encoding/json"
	"strings"
)

// DecisionFormat mirrors `DecisionFormat` in kazusa-ref `decisions/formats.ts`.
type DecisionFormat string

const (
	FormatSystemOne DecisionFormat = ""
	FormatGoogle    DecisionFormat = "google"
	FormatOpenAI    DecisionFormat = "openai"

	DefaultInstructions = "Judge this from the state."
)

type Question struct {
	Type         string            `json:"type"` // "choice" | "score" | "boolean"
	Instructions any               `json:"instructions,omitempty"`
	Criteria     any               `json:"criteria,omitempty"`
}

type Batch struct {
	State     any                 `json:"state"`
	Questions map[string]Question `json:"questions"`
}

type Answer struct {
	Type            string             `json:"type"` // "choice" | "score" | "boolean" | "noul"
	Choice          string             `json:"choice,omitempty"`
	Score           float64            `json:"score,omitempty"`
	ProbabilityTrue float64            `json:"probabilityTrue,omitempty"`
	Noul            float64            `json:"noul,omitempty"`
	Confidence      *float64           `json:"confidence,omitempty"`
	Probabilities   map[string]float64 `json:"probabilities,omitempty"`
	Scores          []float64          `json:"scores,omitempty"`
}

type Usage struct {
	InputTokens  int     `json:"input_tokens"`
	OutputTokens int     `json:"output_tokens"`
	Cost         *float64 `json:"cost,omitempty"`
	UpstreamCost *float64 `json:"upstream_inference_cost,omitempty"`
}

// AsText mirrors `asText` in `decisions/formats.ts`.
func AsText(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	if m, ok := v.(map[string]any); ok {
		if d, ok := m["description"].(string); ok {
			return d
		}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func inputText(state any) string {
	if s, ok := state.(string); ok {
		return s
	}
	b, _ := json.Marshal(state)
	return string(b)
}

func instructionsOf(q Question) string {
	if q.Instructions == nil {
		return DefaultInstructions
	}
	return AsText(q.Instructions)
}

func criteriaMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	if ms, ok := v.(map[string]string); ok {
		out := make(map[string]any, len(ms))
		for k, val := range ms {
			out[k] = val
		}
		return out
	}
	return nil
}

func criteriaSlice(v any) []any {
	if s, ok := v.([]any); ok {
		return s
	}
	if ss, ok := v.([]string); ok {
		out := make([]any, len(ss))
		for i, x := range ss {
			out[i] = x
		}
		return out
	}
	return nil
}

// RequestBody converts a Batch to System One, Google, or OpenAI Decisions wire format.
func RequestBody(format DecisionFormat, model string, batch Batch, plain bool) map[string]any {
	switch format {
	case FormatOpenAI:
		qs := make([]map[string]any, 0, len(batch.Questions))
		for id, q := range batch.Questions {
			inst := instructionsOf(q)
			switch q.Type {
			case "choice":
				cm := criteriaMap(q.Criteria)
				choices := make([]map[string]any, 0, len(cm))
				for k, v := range cm {
					choices = append(choices, map[string]any{"value": k, "description": AsText(v)})
				}
				qs = append(qs, map[string]any{"type": "choice", "name": id, "instructions": inst, "choices": choices})
			case "score":
				cs := criteriaSlice(q.Criteria)
				levels := make([]map[string]any, 0, len(cs))
				for _, v := range cs {
					levels = append(levels, map[string]any{"label": AsText(v)})
				}
				qs = append(qs, map[string]any{"type": "score", "name": id, "instructions": inst, "levels": levels})
			default:
				parts := []string{inst}
				if cm := criteriaMap(q.Criteria); cm != nil {
					if y, ok := cm["true"]; ok && y != nil {
						parts = append(parts, "True: "+AsText(y))
					}
					if n, ok := cm["false"]; ok && n != nil {
						parts = append(parts, "False: "+AsText(n))
					}
				}
				qs = append(qs, map[string]any{"type": "predicate", "name": id, "instructions": strings.Join(parts, "\n")})
			}
		}
		return map[string]any{"model": model, "input": inputText(batch.State), "questions": qs}

	case FormatGoogle:
		qs := make(map[string]any, len(batch.Questions))
		for id, q := range batch.Questions {
			inst := instructionsOf(q)
			switch q.Type {
			case "choice":
				cm := criteriaMap(q.Criteria)
				out := make(map[string]string, len(cm))
				for k, v := range cm {
					out[k] = AsText(v)
				}
				qs[id] = map[string]any{"type": "choice", "instructions": inst, "criteria": out}
			case "score":
				cs := criteriaSlice(q.Criteria)
				out := make([]string, 0, len(cs))
				for _, v := range cs {
					out = append(out, AsText(v))
				}
				qs[id] = map[string]any{"type": "score", "instructions": inst, "criteria": out}
			default:
				entry := map[string]any{"type": "noul", "instructions": inst}
				if cm := criteriaMap(q.Criteria); cm != nil {
					crit := map[string]string{}
					if y, ok := cm["true"]; ok && y != nil {
						crit["true_description"] = AsText(y)
					}
					if n, ok := cm["false"]; ok && n != nil {
						crit["false_description"] = AsText(n)
					}
					if len(crit) > 0 {
						entry["criteria"] = crit
					}
				}
				qs[id] = entry
			}
		}
		return map[string]any{"model": model, "input": inputText(batch.State), "questions": qs}

	default:
		qs := make(map[string]any, len(batch.Questions))
		for id, q := range batch.Questions {
			inst := q.Instructions
			if inst == nil {
				inst = DefaultInstructions
			}
			typ := q.Type
			if typ == "boolean" {
				typ = "noul"
			}
			crit := q.Criteria
			if q.Type == "score" && plain {
				cs := criteriaSlice(q.Criteria)
				out := make([]string, 0, len(cs))
				for _, v := range cs {
					out = append(out, AsText(v))
				}
				crit = out
			}
			entry := map[string]any{"type": typ, "instructions": inst}
			if crit != nil {
				entry["criteria"] = crit
			}
			qs[id] = entry
		}
		return map[string]any{"model": model, "state": batch.State, "questions": qs}
	}
}

// SystemOneUsage normalizes Google/OpenAI/System One usage payloads.
func SystemOneUsage(format DecisionFormat, body map[string]any) *Usage {
	raw, ok := body["usage"].(map[string]any)
	if !ok {
		return nil
	}
	if format == FormatGoogle {
		u := &Usage{}
		if v, ok := raw["total_input_tokens"].(float64); ok {
			u.InputTokens = int(v)
		}
		if v, ok := raw["total_output_tokens"].(float64); ok {
			u.OutputTokens = int(v)
		}
		return u
	}
	u := &Usage{}
	if v, ok := raw["input_tokens"].(float64); ok {
		u.InputTokens = int(v)
	}
	if v, ok := raw["output_tokens"].(float64); ok {
		u.OutputTokens = int(v)
	}
	if v, ok := raw["cost"].(float64); ok {
		u.Cost = &v
	}
	if cd, ok := raw["cost_details"].(map[string]any); ok {
		if up, ok := cd["upstream_inference_cost"].(float64); ok {
			u.UpstreamCost = &up
		}
	}
	return u
}

// Billed computes best-effort USD cost (`billed` in `decisions/jev.ts`).
func Billed(u *Usage) (float64, bool) {
	if u == nil {
		return 0, false
	}
	if u.UpstreamCost != nil {
		base := 0.0
		if u.Cost != nil {
			base = *u.Cost
		}
		return *u.UpstreamCost + base, true
	}
	if u.Cost != nil {
		return *u.Cost, true
	}
	return 0, false
}

// ToSystemOne normalizes Google/OpenAI/System One responses, filtering out `refusal` answers.
func ToSystemOne(format DecisionFormat, model string, body map[string]any) (outModel string, answers map[string]Answer, usage *Usage, ok bool) {
	outModel = model
	if m, exists := body["model"].(string); exists && m != "" {
		outModel = m
	}
	usage = SystemOneUsage(format, body)
	answers = make(map[string]Answer)

	if format == FormatOpenAI {
		arr, isArr := body["answers"].([]any)
		if !isArr {
			return "", nil, nil, false
		}
		for _, item := range arr {
			m, isMap := item.(map[string]any)
			if !isMap {
				continue
			}
			typ, _ := m["type"].(string)
			name, _ := m["name"].(string)
			if typ == "refusal" || name == "" {
				continue
			}
			if typ == "predicate" {
				prob, _ := m["probability"].(float64)
				answers[name] = Answer{Type: "noul", Noul: prob}
				continue
			}
			ans := Answer{Type: typ, Probabilities: make(map[string]float64)}
			if c, ok := m["choice"].(string); ok {
				ans.Choice = c
			}
			if s, ok := m["score"].(float64); ok {
				ans.Score = s
			}
			if cf, ok := m["confidence"].(float64); ok {
				ans.Confidence = &cf
			}
			if probs, ok := m["probabilities"].([]any); ok {
				for _, p := range probs {
					if pm, ok := p.(map[string]any); ok {
						if pv, ok := pm["probability"].(float64); ok {
							ans.Probabilities[AsText(pm["value"])] = pv
						}
					}
				}
			}
			answers[name] = ans
		}
		return outModel, answers, usage, true
	}

	rawAns, isMap := body["answers"].(map[string]any)
	if !isMap {
		if res, ok := body["result"].(map[string]any); ok {
			rawAns, isMap = res["answers"].(map[string]any)
		}
	}
	if !isMap {
		return "", nil, nil, false
	}
	for id, item := range rawAns {
		m, ok := item.(map[string]any)
		if !ok {
			if s, okStr := item.(string); okStr && s != "" {
				answers[id] = Answer{Type: "choice", Choice: s}
			}
			continue
		}
		typ, _ := m["type"].(string)
		if typ == "refusal" {
			continue
		}
		if typ == "" {
			if _, ok := m["choice"].(string); ok {
				typ = "choice"
			} else if _, ok := m["score"].(float64); ok {
				typ = "score"
			} else if _, ok := m["noul"].(float64); ok {
				typ = "noul"
			}
		}
		ans := Answer{Type: typ}
		switch typ {
		case "noul":
			ans.Noul, _ = m["noul"].(float64)
		case "choice":
			ans.Choice, _ = m["choice"].(string)
		case "score":
			ans.Score, _ = m["score"].(float64)
		}
		if c, ok := m["confidence"].(float64); ok {
			ans.Confidence = &c
		}
		if pm, ok := m["probabilities"].(map[string]any); ok {
			ans.Probabilities = make(map[string]float64, len(pm))
			for k, v := range pm {
				if f, ok := v.(float64); ok {
					ans.Probabilities[k] = f
				}
			}
		}
		answers[id] = ans
	}
	return outModel, answers, usage, true
}
