package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/f1yingbanana/kazusa-go/internal/desires"
	"github.com/f1yingbanana/kazusa-go/internal/providers"
)

// AllPluginTools lists all 19 plugin tools extracted from kazusa-ref/apps/kazusa/plugins/kazusa/src.
var AllPluginTools = []string{
	"change_state",
	"character_voice",
	"clock_advance",
	"clock_now",
	"clock_set_speed",
	"continue_work",
	"delay_task",
	"grep",
	"knowledge_explain",
	"map_remove_place",
	"map_rename_place",
	"map_route",
	"memory_preview",
	"refresh_skills",
	"set_state",
	"start_task",
	"wiki_lint",
	"world_audit",
	"world_update",
}

// ToolContext identifies who invoked a tool call.
type ToolContext struct {
	AgentID    string
	ChatID     string
	SessionKey string
	RunID      string
	ToolCallID string
	SimTimeMS  int64
}

// ToolHandler executes a registered tool.
type ToolHandler func(ctx context.Context, tc ToolContext, args map[string]any) (string, error)

// ToolSpec pairs an OpenAI-compatible schema with a pure-Go handler.
type ToolSpec struct {
	Def      providers.ToolDef
	Operator bool // true = world/console operator tool (arona/system)
	Handler  ToolHandler
}

// ToolRegistry holds Kazusa's pure-Go plugin tools (replacing OpenClaw's api.registerTool).
type ToolRegistry struct {
	mu    sync.RWMutex
	specs map[string]ToolSpec
}

func NewToolRegistry() *ToolRegistry {
	return &ToolRegistry{specs: make(map[string]ToolSpec)}
}

func (tr *ToolRegistry) Register(spec ToolSpec) {
	if spec.Def.Name == "" || spec.Handler == nil {
		return
	}
	tr.mu.Lock()
	tr.specs[spec.Def.Name] = spec
	tr.mu.Unlock()
}

func (tr *ToolRegistry) Defs(includeOperator bool) []providers.ToolDef {
	tr.mu.RLock()
	defer tr.mu.RUnlock()
	names := make([]string, 0, len(tr.specs))
	for n, sp := range tr.specs {
		if sp.Operator && !includeOperator {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]providers.ToolDef, 0, len(names))
	for _, n := range names {
		out = append(out, tr.specs[n].Def)
	}
	return out
}

func (tr *ToolRegistry) Names() []string {
	tr.mu.RLock()
	defer tr.mu.RUnlock()
	names := make([]string, 0, len(tr.specs))
	for n := range tr.specs {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// ValidateToolArgs mirrors kazusa-ref's Zod schema validation before executing a tool handler.
func ValidateToolArgs(schema map[string]any, args map[string]any) error {
	if schema == nil {
		return nil
	}
	props, _ := schema["properties"].(map[string]any)
	// Check required fields.
	var req []string
	switch rv := schema["required"].(type) {
	case []string:
		req = rv
	case []any:
		for _, x := range rv {
			if s, ok := x.(string); ok {
				req = append(req, s)
			}
		}
	}
	for _, field := range req {
		val, exists := args[field]
		if !exists {
			return fmt.Errorf("missing required parameter %q", field)
		}
		if val == nil {
			allowsNull := false
			if pdef, ok := props[field].(map[string]any); ok {
				for _, ut := range asStringSlice(pdef["type"]) {
					if ut == "null" {
						allowsNull = true
						break
					}
				}
			}
			if !allowsNull {
				return fmt.Errorf("missing required parameter %q", field)
			}
			continue
		}
		if pdef, ok := props[field].(map[string]any); ok {
			if ptype, _ := pdef["type"].(string); ptype == "string" {
				s, ok := val.(string)
				if !ok {
					return fmt.Errorf("parameter %q must be a string", field)
				}
				allowEmpty := field == "newText" || field == "content"
				if minL, hasMin := asInt(pdef["minLength"]); hasMin {
					if utf8.RuneCountInString(strings.TrimSpace(s)) < minL {
						return fmt.Errorf("parameter %q must be at least %d characters", field, minL)
					}
				} else if !allowEmpty && strings.TrimSpace(s) == "" {
					return fmt.Errorf("parameter %q must be a non-empty string", field)
				}
			}
		}
	}
	if addl, ok := schema["additionalProperties"].(bool); ok && !addl {
		for k := range args {
			if _, exists := props[k]; !exists {
				return fmt.Errorf("unknown parameter %q", k)
			}
		}
	}
	// Check types, enums, and array/numeric/string bounds on provided fields.
	for k, val := range args {
		pdef, ok := props[k].(map[string]any)
		if !ok {
			continue
		}
		if unionTypes := asStringSlice(pdef["type"]); len(unionTypes) > 0 {
			matched := false
			for _, ut := range unionTypes {
				switch ut {
				case "string":
					if _, ok := val.(string); ok {
						matched = true
					}
				case "number":
					if n, ok := val.(float64); ok && !math.IsNaN(n) && !math.IsInf(n, 0) {
						matched = true
					}
				case "integer":
					if n, ok := val.(float64); ok && !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n {
						matched = true
					}
				case "boolean":
					if _, ok := val.(bool); ok {
						matched = true
					}
				case "array":
					if _, ok := val.([]any); ok {
						matched = true
					}
				case "object":
					if _, ok := val.(map[string]any); ok {
						matched = true
					}
				case "null":
					if val == nil {
						matched = true
					}
				}
				if matched {
					break
				}
			}
			if !matched {
				return fmt.Errorf("parameter %q must be one of types %s", k, strings.Join(unionTypes, "|"))
			}
			if s, ok := val.(string); ok {
				if enums := asStringSlice(pdef["enum"]); len(enums) > 0 {
					found := false
					for _, e := range enums {
						if s == e {
							found = true
							break
						}
					}
					if !found {
						return fmt.Errorf("invalid %q=%q: must be one of %s", k, s, strings.Join(enums, ", "))
					}
				}
			}
			continue
		}
		if val == nil {
			continue
		}
		ptype, _ := pdef["type"].(string)
		switch ptype {
		case "string":
			s, ok := val.(string)
			if !ok {
				return fmt.Errorf("parameter %q must be a string", k)
			}
			rc := utf8.RuneCountInString(strings.TrimSpace(s))
			if minL, ok := asInt(pdef["minLength"]); ok && rc < minL {
				return fmt.Errorf("parameter %q must be at least %d characters", k, minL)
			}
			if maxL, ok := asInt(pdef["maxLength"]); ok && utf8.RuneCountInString(s) > maxL {
				return fmt.Errorf("parameter %q must be at most %d characters", k, maxL)
			}
			if enums := asStringSlice(pdef["enum"]); len(enums) > 0 {
				matched := false
				for _, e := range enums {
					if s == e {
						matched = true
						break
					}
				}
				if !matched {
					return fmt.Errorf("invalid %q=%q: must be one of %s", k, s, strings.Join(enums, ", "))
				}
			}
		case "number", "integer":
			n, ok := val.(float64)
			if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
				return fmt.Errorf("parameter %q must be a finite number", k)
			}
			if ptype == "integer" && math.Trunc(n) != n {
				return fmt.Errorf("parameter %q must be an integer", k)
			}
			if minV, ok := pdef["minimum"].(float64); ok && n < minV {
				return fmt.Errorf("parameter %q must be >= %v", k, minV)
			}
			if maxV, ok := pdef["maximum"].(float64); ok && n > maxV {
				return fmt.Errorf("parameter %q must be <= %v", k, maxV)
			}
		case "boolean":
			if _, ok := val.(bool); !ok {
				return fmt.Errorf("parameter %q must be a boolean", k)
			}
		case "array":
			arr, ok := val.([]any)
			if !ok {
				return fmt.Errorf("parameter %q must be an array", k)
			}
			if minI, ok := asInt(pdef["minItems"]); ok && len(arr) < minI {
				return fmt.Errorf("parameter %q requires at least %d item(s)", k, minI)
			}
		case "object":
			if _, ok := val.(map[string]any); !ok {
				return fmt.Errorf("parameter %q must be an object", k)
			}
		}
	}
	return nil
}

func asInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case float64:
		return int(n), true
	default:
		return 0, false
	}
}

func asStringSlice(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, x := range s {
			if str, ok := x.(string); ok {
				out = append(out, str)
			}
		}
		return out
	default:
		return nil
	}
}

func (tr *ToolRegistry) Execute(ctx context.Context, bus *Bus, tc ToolContext, name, argsJSON string) (string, error) {
	tr.mu.RLock()
	sp, ok := tr.specs[name]
	tr.mu.RUnlock()
	if !ok {
		return "", fmt.Errorf("unknown tool: %s", name)
	}
	var args map[string]any
	if argsJSON != "" {
		if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
			return "", fmt.Errorf("invalid JSON arguments for %s: %v", name, err)
		}
	}
	if args == nil {
		args = map[string]any{}
	}
	if err := ValidateToolArgs(sp.Def.Parameters, args); err != nil {
		return "", err
	}
	ev := &HookEvent{
		AgentID:   tc.AgentID,
		ChatID:    tc.ChatID,
		RunID:     tc.RunID,
		SimTimeMS: tc.SimTimeMS,
		ToolName:  name,
		ToolArgs:  argsJSON,
	}
	if tc.ToolCallID != "" || tc.SessionKey != "" {
		ev.Meta = map[string]any{}
		if tc.ToolCallID != "" {
			ev.Meta["toolCallId"] = tc.ToolCallID
		}
		if tc.SessionKey != "" {
			ev.Meta["sessionKey"] = tc.SessionKey
		}
	}
	if bus != nil {
		bus.Emit(ctx, HookBeforeToolCall, ev)
		if ev.Cancel {
			reason := ev.Reason
			if reason == "" {
				reason = "cancelled by before_tool_call hook"
			}
			return "", fmt.Errorf("%s", reason)
		}
	}
	out, err := sp.Handler(ctx, tc, args)
	ev.ToolOut = out
	ev.Err = err
	if bus != nil {
		bus.Emit(ctx, HookAfterToolCall, ev)
	}
	return out, err
}

// ToolDeps supplies domain callbacks to register all 19 original Kazusa plugin tools.
type ToolDeps struct {
	DesiresConfig     *desires.Config
	ChangeState       ToolHandler
	CharacterVoice    ToolHandler
	ClockAdvance      ToolHandler
	ClockNow          ToolHandler
	ClockSetSpeed     ToolHandler
	ContinueWork      ToolHandler
	DelayTask         ToolHandler
	Grep              ToolHandler
	KnowledgeExplain  ToolHandler
	MapRemovePlace   ToolHandler
	MapRenamePlace   ToolHandler
	MapRoute         ToolHandler
	MemoryPreview    ToolHandler
	RefreshSkills    ToolHandler
	SetState          ToolHandler
	StartTask         ToolHandler
	WikiLint          ToolHandler
	WorldAudit        ToolHandler
	WorldUpdate       ToolHandler
}

// RegisterAllPluginTools registers all 19 Kazusa plugin tools on tr.
func RegisterAllPluginTools(tr *ToolRegistry, d ToolDeps) {
	reg := func(name, desc string, props map[string]any, req []string, op bool, h ToolHandler) {
		if h == nil {
			h = func(_ context.Context, _ ToolContext, _ map[string]any) (string, error) {
				return "", fmt.Errorf("tool %s not configured", name)
			}
		}
		if props == nil {
			props = map[string]any{}
		}
		params := map[string]any{"type": "object", "properties": props}
		if len(req) > 0 {
			params["required"] = req
		}
		tr.Register(ToolSpec{
			Def:      providers.ToolDef{Name: name, Description: desc, Parameters: params},
			Operator: op,
			Handler:  h,
		})
	}
	str := func(d string) map[string]any { return map[string]any{"type": "string", "description": d} }
	num := func(d string) map[string]any { return map[string]any{"type": "number", "description": d} }
	obj := func(d string) map[string]any { return map[string]any{"type": "object", "description": d} }
	taskTypeEnum := map[string]any{
		"type":        "string",
		"enum":        []string{"sleeping", "traveling", "eating", "studying", "working", "socializing", "having fun", "miscellaneous"},
		"description": "What kind of activity",
	}

	reg("change_state", "Change one of your own stats (e.g. outfit or condition).", map[string]any{
		"name":  str("stat name"),
		"value": map[string]any{"type": []string{"string", "number"}, "description": "new value"},
	}, []string{"name", "value"}, false, d.ChangeState)
	reg("character_voice", "Manage a character's TTS voice: show, search (ElevenLabs Voice Library), pick, describe, style, or remove.", map[string]any{
		"action":      map[string]any{"type": "string", "enum": []string{"show", "search", "describe", "pick", "style", "remove"}, "description": "Voice action"},
		"character":   str("character id"),
		"id":          str("alias for character id"),
		"voice":       str("voice id or Voice Library URL for pick"),
		"description": str("voice description for describe"),
		"style":       str("speaking style cue for style"),
		"query":       str("search keywords for ElevenLabs Voice Library"),
	}, nil, true, d.CharacterVoice)
	reg("clock_advance", "Advance simulation time forward by minutes.", map[string]any{"minutes": num("minutes to advance")}, []string{"minutes"}, true, d.ClockAdvance)
	reg("clock_now", "Read current simulation clock time and speed.", nil, nil, true, d.ClockNow)
	reg("clock_set_speed", "Set simulation clock speed (0 = paused).", map[string]any{"speed": num("speed multiplier")}, []string{"speed"}, true, d.ClockSetSpeed)
	reg("continue_work", "Request continuation of current work/task on the next tick.", map[string]any{"note": str("continuation note")}, []string{"note"}, true, d.ContinueWork)
	reg("delay_task", "Extend the current active task deadline by minutes.", map[string]any{
		"minutesLeft": num("How much longer in minutes"),
		"reason":      str("Why it's taking longer"),
		"monologue":   str("One or two sentences of what was running through your head"),
		"afterwards":  desires.DelayAfterwardsParameter(),
	}, []string{"minutesLeft", "afterwards"}, false, d.DelayTask)
	reg("grep", "Search inside world and repo files safely.", map[string]any{
		"pattern":    str("regex or literal pattern"),
		"ignoreCase": map[string]any{"type": "boolean", "description": "case-insensitive search"},
		"path":       str("optional subdirectory or file path relative to repo root"),
		"glob":       str("optional filename glob filter (e.g. '*.md')"),
		"maxResults": num("maximum matching lines to return"),
	}, []string{"pattern"}, true, d.Grep)
	reg("knowledge_explain", "Explain who knows about a wiki page or section.", map[string]any{
		"agent": str("character id"),
		"page":  str("optional wiki page id"),
		"id":    str("alias for page id"),
	}, []string{"agent"}, true, d.KnowledgeExplain)
	reg("map_remove_place", "Remove a place from the world map.", map[string]any{"id": str("place id")}, []string{"id"}, true, d.MapRemovePlace)
	reg("map_rename_place", "Rename an existing place ID on the world map.", map[string]any{
		"from": str("current place id"),
		"to":   str("new place id"),
		"id":   str("alias for from"),
		"name": str("display name when updating title"),
	}, nil, true, d.MapRenamePlace)
	reg("map_route", "Find routes and connected places from a place id.", map[string]any{"from": str("origin place id"), "to": str("destination place id")}, []string{"from"}, true, d.MapRoute)
	reg("memory_preview", "Preview what a character would recall for a query or text.", map[string]any{
		"agent":   str("character id"),
		"agentId": str("alias for character id"),
		"text":    str("query or message text to preview memory recall against"),
	}, []string{"agent", "text"}, true, d.MemoryPreview)
	reg("refresh_skills", "Rescan world and character skills from disk.", map[string]any{"agentId": str("character id (default self)")}, nil, true, d.RefreshSkills)
	reg("set_state", "Set a structured stat entry for a character or the world.", map[string]any{
		"characterId": str("target character id (omit for world state)"),
		"name":        str("stat name"),
		"toward":      str("optional target actor"),
		"value":       map[string]any{"type": []string{"string", "number", "null"}, "description": "value or null to reset"},
	}, []string{"name", "value"}, true, d.SetState)
	desiresCfg := desires.DefaultConfig()
	if d.DesiresConfig != nil && len(d.DesiresConfig.Catalog) > 0 && len(d.DesiresConfig.States) >= 2 {
		desiresCfg = *d.DesiresConfig
	}
	reg("start_task", "Choose what you do next, starting now.", map[string]any{
		"type":        taskTypeEnum,
		"description": str("What you're doing, plain words, what and where"),
		"duration":    num("How long it'll take from now in minutes (at least 10)"),
		"where":       str("traveling"),
		"afterwards":  desires.AfterwardsParameter(desiresCfg),
		"changes":     obj("State/outfit changes when starting, e.g. {\"outfit\":\"pajamas\"}"),
		"summary":     str("Plain record of how your previous activity went"),
		"monologue":   str("One or two sentences of what you thought about the previous activity"),
	}, []string{"type", "description", "duration", "where", "afterwards"}, false, d.StartTask)
	reg("wiki_lint", "Run structural lint checks over the world wiki.", map[string]any{
		"agent": str("optional character id to scope lint"),
	}, nil, true, d.WikiLint)
	reg("world_audit", "Report current world counts, clock state, and active tasks.", nil, nil, true, d.WorldAudit)
	reg("world_update", "Bring this world up to a newer downloaded release (actions: check, apply, conflicts, show, finish).", map[string]any{
		"action":  map[string]any{"type": "string", "enum": []string{"check", "apply", "conflicts", "show", "finish"}, "description": "Update action"},
		"layout":  map[string]any{"type": "string", "enum": []string{"keep", "reset"}, "description": "Keep arranged map positions or reset to creator's"},
		"rehome":  map[string]any{"type": "string", "enum": []string{"stale", "all"}, "description": "Move only stranded characters or everyone home on finish"},
		"path":    str("Relative file path for action=show"),
		"version": map[string]any{"type": "string", "enum": []string{"new", "old", "update"}, "description": "Version to inspect for action=show"},
	}, []string{"action"}, true, d.WorldUpdate)
}
