package runtime

import (
	"context"
	"testing"
)

func TestRuntimeHooksServicesToolsAndRPC(t *testing.T) {
	rt := New()
	if len(AllHooks) != 17 {
		t.Fatalf("expected 17 OpenClaw hooks, got %d", len(AllHooks))
	}
	if len(AllServices) != 4 {
		t.Fatalf("expected 4 services, got %d", len(AllServices))
	}
	if len(AllRPCMethods) != 7 {
		t.Fatalf("expected 7 RPC methods, got %d", len(AllRPCMethods))
	}
	if len(AllPluginTools) != 21 {
		t.Fatalf("expected 21 plugin tools, got %d", len(AllPluginTools))
	}

	var order []string
	rt.Bus.On(HookBeforeToolCall, func(_ context.Context, ev *HookEvent) error {
		order = append(order, "before:"+ev.ToolName)
		if ev.ToolName == "blocked" {
			ev.Cancel = true
			ev.Reason = "denied"
		}
		return nil
	})
	rt.Bus.On(HookAfterToolCall, func(_ context.Context, ev *HookEvent) error {
		order = append(order, "after:"+ev.ToolName)
		return nil
	})

	RegisterAllPluginTools(rt.Tools(), ToolDeps{
		ClockNow: func(_ context.Context, _ ToolContext, _ map[string]any) (string, error) {
			return `{"simTime":123}`, nil
		},
	})
	if len(rt.Tools().Names()) != 21 {
		t.Fatalf("expected 21 registered tools, got %d", len(rt.Tools().Names()))
	}

	out, err := rt.Tools().Execute(context.Background(), rt.Bus, ToolContext{AgentID: "arona"}, "clock_now", "{}")
	if err != nil || out != `{"simTime":123}` {
		t.Fatalf("clock_now failed: %v %q", err, out)
	}
	if len(order) != 2 || order[0] != "before:clock_now" || order[1] != "after:clock_now" {
		t.Fatalf("unexpected hook order: %v", order)
	}

	rt.RegisterRPC("clock.now", func(_ context.Context, _ map[string]any) (any, error) {
		return map[string]any{"simTime": 123}, nil
	})
	res, err := rt.CallRPC(context.Background(), "clock.now", nil)
	if err != nil || res == nil {
		t.Fatalf("rpc clock.now failed: %v %v", err, res)
	}

	started := make(chan struct{}, 1)
	rt.RegisterService("kazusa-machine", func(ctx context.Context) error {
		started <- struct{}{}
		<-ctx.Done()
		return nil
	})
	rt.Start(context.Background())
	<-started
	rt.Stop()

	stats := rt.Bus.Stats()
	if stats[string(HookGatewayStart)] != 1 || stats[string(HookGatewayStop)] != 1 {
		t.Fatalf("expected gateway start/stop counts == 1, got %v", stats)
	}
}
