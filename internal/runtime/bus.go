package runtime

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
)

// HookName matches every OpenClaw lifecycle hook used by kazusa-ref (`api.on(...)`).
type HookName string

const (
	HookAfterCompaction    HookName = "after_compaction"
	HookAfterToolCall      HookName = "after_tool_call"
	HookAgentEnd           HookName = "agent_end"
	HookBeforeAgentReply   HookName = "before_agent_reply"
	HookBeforeAgentRun     HookName = "before_agent_run"
	HookBeforeCompaction   HookName = "before_compaction"
	HookBeforeDispatch     HookName = "before_dispatch"
	HookBeforeModelResolve HookName = "before_model_resolve"
	HookBeforePromptBuild  HookName = "before_prompt_build"
	HookBeforeToolCall     HookName = "before_tool_call"
	HookCronReconciled     HookName = "cron_reconciled"
	HookGatewayStart       HookName = "gateway_start"
	HookGatewayStop        HookName = "gateway_stop"
	HookLLMInput           HookName = "llm_input"
	HookLLMOutput          HookName = "llm_output"
	HookModelCallEnded     HookName = "model_call_ended"
	HookModelCallStarted   HookName = "model_call_started"
)

// AllHooks lists all 17 OpenClaw lifecycle hooks replaced by this pure-Go bus.
var AllHooks = []HookName{
	HookAfterCompaction,
	HookAfterToolCall,
	HookAgentEnd,
	HookBeforeAgentReply,
	HookBeforeAgentRun,
	HookBeforeCompaction,
	HookBeforeDispatch,
	HookBeforeModelResolve,
	HookBeforePromptBuild,
	HookBeforeToolCall,
	HookCronReconciled,
	HookGatewayStart,
	HookGatewayStop,
	HookLLMInput,
	HookLLMOutput,
	HookModelCallEnded,
	HookModelCallStarted,
}

// HookEvent carries mutable lifecycle state through hook handlers.
type HookEvent struct {
	Hook      HookName
	AgentID   string
	RunID     string
	ChatID    string
	SimTimeMS int64
	Model     string
	Provider  string
	System    string
	Prompt    string
	Reply     string
	ToolName  string
	ToolArgs  string
	ToolOut   string
	Err       error
	PromptTok int
	CompTok   int
	Cancel    bool
	Reason    string
	Meta      map[string]any
}

// HookHandler handles a lifecycle hook event. Returning a non-nil error logs it
// without crashing the bus; setting ev.Cancel = true vetoes cancellable hooks.
type HookHandler func(ctx context.Context, ev *HookEvent) error

// Bus is the pure-Go replacement for OpenClaw's plugin lifecycle hook bus.
type Bus struct {
	mu       sync.RWMutex
	handlers map[HookName][]HookHandler
	counts   map[HookName]*atomic.Int64
}

func NewBus() *Bus {
	counts := make(map[HookName]*atomic.Int64, len(AllHooks))
	for _, h := range AllHooks {
		counts[h] = &atomic.Int64{}
	}
	return &Bus{
		handlers: make(map[HookName][]HookHandler),
		counts:   counts,
	}
}

func (b *Bus) On(hook HookName, fn HookHandler) {
	if fn == nil {
		return
	}
	b.mu.Lock()
	b.handlers[hook] = append(b.handlers[hook], fn)
	if b.counts[hook] == nil {
		b.counts[hook] = &atomic.Int64{}
	}
	b.mu.Unlock()
}

func isCancellableHook(h HookName) bool {
	switch h {
	case HookBeforeDispatch, HookBeforeAgentRun, HookBeforeAgentReply, HookBeforeToolCall:
		return true
	default:
		return false
	}
}

func (b *Bus) Emit(ctx context.Context, hook HookName, ev *HookEvent) {
	if ev == nil {
		ev = &HookEvent{}
	}
	ev.Hook = hook
	b.mu.Lock()
	list := append([]HookHandler(nil), b.handlers[hook]...)
	cnt := b.counts[hook]
	if cnt == nil {
		cnt = &atomic.Int64{}
		b.counts[hook] = cnt
	}
	b.mu.Unlock()
	cnt.Add(1)
	cancellable := isCancellableHook(hook)
	for _, fn := range list {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("[runtime] hook %s panic: %v", hook, r)
				}
			}()
			if err := fn(ctx, ev); err != nil {
				log.Printf("[runtime] hook %s error: %v", hook, err)
			}
		}()
		if cancellable && ev.Cancel {
			return
		}
	}
}

func (b *Bus) Stats() map[string]int64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make(map[string]int64, len(b.counts))
	for k, v := range b.counts {
		out[string(k)] = v.Load()
	}
	return out
}

func (b *Bus) RegisteredCounts() map[string]int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make(map[string]int, len(b.handlers))
	for k, v := range b.handlers {
		out[string(k)] = len(v)
	}
	return out
}
