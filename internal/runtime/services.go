package runtime

import (
	"context"
	"fmt"
	"sync"
)

// AllServices lists all 4 OpenClaw background services declared by kazusa-ref.
var AllServices = []string{
	"kazusa-first-play",
	"kazusa-machine",
	"kazusa-messaging",
	"kazusa-welcome",
}

// AllRPCMethods lists all 7 OpenClaw gateway RPC methods declared by kazusa-ref.
var AllRPCMethods = []string{
	"clock.advance",
	"clock.now",
	"clock.setSpeed",
	"clock.time",
	"desires.configure",
	"desires.get",
	"location.place",
}

// ServiceFn runs a background service until ctx is canceled.
type ServiceFn func(ctx context.Context) error

// RPCHandler executes a gateway RPC method with JSON-like params.
type RPCHandler func(ctx context.Context, params map[string]any) (any, error)

// ServiceStatus captures live state for one managed background service.
type ServiceStatus struct {
	ID      string `json:"id"`
	Running bool   `json:"running"`
	LastErr string `json:"lastError,omitempty"`
}

// Runtime owns the pure-Go hook bus, managed services, RPC methods, and tool registry.
type Runtime struct {
	Bus *Bus

	mu       sync.Mutex
	services map[string]ServiceFn
	statuses map[string]*ServiceStatus
	rpc      map[string]RPCHandler
	tools    *ToolRegistry
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func New() *Runtime {
	return &Runtime{
		Bus:      NewBus(),
		services: make(map[string]ServiceFn),
		statuses: make(map[string]*ServiceStatus),
		rpc:      make(map[string]RPCHandler),
		tools:    NewToolRegistry(),
	}
}

func (r *Runtime) RegisterService(id string, fn ServiceFn) {
	if id == "" || fn == nil {
		return
	}
	r.mu.Lock()
	r.services[id] = fn
	r.statuses[id] = &ServiceStatus{ID: id}
	r.mu.Unlock()
}

func (r *Runtime) RegisterRPC(method string, fn RPCHandler) {
	if method == "" || fn == nil {
		return
	}
	r.mu.Lock()
	r.rpc[method] = fn
	r.mu.Unlock()
}

func (r *Runtime) CallRPC(ctx context.Context, method string, params map[string]any) (any, error) {
	r.mu.Lock()
	fn, ok := r.rpc[method]
	r.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("unknown rpc method: %s", method)
	}
	return fn(ctx, params)
}

func (r *Runtime) Tools() *ToolRegistry {
	return r.tools
}

func (r *Runtime) Start(parent context.Context) {
	r.mu.Lock()
	if r.cancel != nil {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	r.Bus.Emit(ctx, HookGatewayStart, &HookEvent{})
	for id, fn := range r.services {
		st := r.statuses[id]
		st.Running = true
		st.LastErr = ""
		idCopy, fnCopy, stCopy := id, fn, st
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			err := fnCopy(ctx)
			r.mu.Lock()
			stCopy.Running = false
			if err != nil && ctx.Err() == nil {
				stCopy.LastErr = err.Error()
			}
			r.mu.Unlock()
			_ = idCopy
		}()
	}
	r.mu.Unlock()
}

func (r *Runtime) Stop() {
	r.mu.Lock()
	cancel := r.cancel
	r.cancel = nil
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		r.wg.Wait()
	}
	r.Bus.Emit(context.Background(), HookGatewayStop, &HookEvent{})
}

func (r *Runtime) Snapshot() map[string]any {
	r.mu.Lock()
	svcs := make([]ServiceStatus, 0, len(r.statuses))
	for _, st := range r.statuses {
		svcs = append(svcs, *st)
	}
	rpcNames := make([]string, 0, len(r.rpc))
	for m := range r.rpc {
		rpcNames = append(rpcNames, m)
	}
	r.mu.Unlock()
	return map[string]any{
		"hooks":          len(AllHooks),
		"hookHandlers":   r.Bus.RegisteredCounts(),
		"hookEmits":      r.Bus.Stats(),
		"services":       svcs,
		"rpcMethods":     rpcNames,
		"registeredTools": r.tools.Names(),
		"pluginToolsAll": len(AllPluginTools),
	}
}
