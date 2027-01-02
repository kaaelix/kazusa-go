package decisions

import (
	"encoding/json"
	"fmt"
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
	Type         string         `json:"type"` // "choice" | "score" | "boolean"
	Instructions any            `json:"instructions,omitempty"`
	Criteria     any            `json:"criteria,omitempty"`
	Extra        map[string]any `json:"-"`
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
	switch s := v.(type) {
	case []any:
		return s
	case []string:
		out := make([]any, len(s))
		for i, x := range s {
			out[i] = x
		}
		return out
	case []map[string]any:
		out := make([]any, len(s))
		for i, x := range s {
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
			entry := make(map[string]any, len(q.Extra)+3)
			for ek, ev := range q.Extra {
				entry[ek] = ev
			}
			entry["type"] = typ
			entry["instructions"] = inst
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
		if rawVal, exists := raw["total_input_tokens"]; exists && rawVal != nil {
			v, ok := rawVal.(float64)
			if !ok {
				return nil
			}
			u.InputTokens = int(v)
		}
		if rawVal, exists := raw["total_output_tokens"]; exists && rawVal != nil {
			v, ok := rawVal.(float64)
			if !ok {
				return nil
			}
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
// Always returns parsed `usage` even when answer validation fails (`decisions/jev.ts:485-488`).
func ToSystemOne(format DecisionFormat, model string, body map[string]any) (outModel string, answers map[string]Answer, usage *Usage, ok bool) {
	usage = SystemOneUsage(format, body)
	answers = make(map[string]Answer)

	if format == FormatOpenAI {
		m, exists := body["model"].(string)
		if !exists || m == "" {
			return "", nil, usage, false
		}
		outModel = m
		arr, isArr := body["answers"].([]any)
		if !isArr {
			return "", nil, usage, false
		}
		for _, item := range arr {
			m, isMap := item.(map[string]any)
			if !isMap {
				return "", nil, usage, false
			}
			typ, hasType := m["type"].(string)
			if !hasType || typ == "" {
				return "", nil, usage, false
			}
			name, _ := m["name"].(string)
			if typ == "refusal" || name == "" {
				continue
			}
			if typ == "predicate" {
				prob, okProb := m["probability"].(float64)
				if !okProb {
					return "", nil, usage, false
				}
				answers[name] = Answer{Type: "noul", Noul: prob}
				continue
			}
			if typ != "choice" && typ != "score" {
				return "", nil, usage, false
			}
			ans := Answer{Type: typ, Probabilities: make(map[string]float64)}
			if typ == "choice" {
				c, okC := m["choice"].(string)
				if !okC || c == "" {
					return "", nil, usage, false
				}
				ans.Choice = c
			}
			if typ == "score" {
				s, okS := m["score"].(float64)
				if !okS {
					return "", nil, usage, false
				}
				ans.Score = s
			}
			if cf, okCF := m["confidence"].(float64); okCF {
				ans.Confidence = &cf
			}
			rawProbs, hasProbs := m["probabilities"]
			if hasProbs && rawProbs != nil {
				probs, okP := rawProbs.([]any)
				if !okP {
					return "", nil, usage, false
				}
				for _, p := range probs {
					pm, okPM := p.(map[string]any)
					if !okPM {
						return "", nil, usage, false
					}
					pv, okPV := pm["probability"].(float64)
					if !okPV {
						return "", nil, usage, false
					}
					var key string
					switch kv := pm["value"].(type) {
					case string:
						key = kv
					case float64:
						key = fmt.Sprint(kv)
					case bool:
						key = fmt.Sprint(kv)
					default:
						return "", nil, usage, false
					}
					ans.Probabilities[key] = pv
				}
			} else {
				return "", nil, usage, false
			}
			answers[name] = ans
		}
		return outModel, answers, usage, true
	}

	outModel = model
	if m, exists := body["model"].(string); exists && m != "" {
		outModel = m
	}
	rawAns, isMap := body["answers"].(map[string]any)
	if !isMap {
		return "", nil, usage, false
	}
	for id, item := range rawAns {
		m, okItem := item.(map[string]any)
		if !okItem {
			return "", nil, usage, false
		}
		typ, hasType := m["type"].(string)
		if !hasType || typ == "" {
			return "", nil, usage, false
		}
		if typ == "refusal" {
			continue
		}
		ans := Answer{Type: typ}
		switch typ {
		case "noul":
			n, okN := m["noul"].(float64)
			if !okN {
				return "", nil, usage, false
			}
			ans.Noul = n
		case "choice":
			c, okC := m["choice"].(string)
			if !okC {
				return "", nil, usage, false
			}
			ans.Choice = c
		case "score":
			s, okS := m["score"].(float64)
			if !okS {
				return "", nil, usage, false
			}
			ans.Score = s
		default:
			return "", nil, usage, false
		}
		if c, okCF := m["confidence"].(float64); okCF {
			ans.Confidence = &c
		}
		if typ == "choice" || typ == "score" {
			pm, okPM := m["probabilities"].(map[string]any)
			if !okPM {
				return "", nil, usage, false
			}
			ans.Probabilities = make(map[string]float64, len(pm))
			for k, v := range pm {
				f, okF := v.(float64)
				if !okF {
					return "", nil, usage, false
				}
				ans.Probabilities[k] = f
			}
		}
		answers[id] = ans
	}
	return outModel, answers, usage, true
}
