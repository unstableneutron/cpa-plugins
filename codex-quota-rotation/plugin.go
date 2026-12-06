package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/unstableneutron/cpa-plugins/internal/nativeabi"
)

const (
	methodSchedulerPick      = "scheduler.pick"
	methodManagementRegister = "management.register"
	methodHostLog            = "host.log"
)

type handler struct {
	mu        sync.Mutex
	cancel    context.CancelFunc
	done      chan struct{}
	config    observerConfig
	key       string
	closed    bool
	aliasKey  [32]byte
	log       func(level, message string, fields map[string]any)
	scheduler atomic.Pointer[requestScheduler]
}

func newHandler(log func(string, string, map[string]any)) *handler {
	h := &handler{log: log}
	_, _ = rand.Read(h.aliasKey[:])
	return h
}

func (h *handler) Call(method string, request json.RawMessage) (any, *nativeabi.Error) {
	switch method {
	case methodSchedulerPick:
		if scheduler := h.scheduler.Load(); scheduler != nil {
			return scheduler.pick(request, time.Now())
		}
		return schedulerPickResponse{}, nil
	case methodManagementRegister:
		// c17030730 requires a capability to activate a plugin. An empty
		// Management API manifest activates the observer without adding routes.
		return struct{}{}, nil
	case nativeabi.MethodPluginRegister, nativeabi.MethodPluginReconfigure:
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.closed {
			return nil, &nativeabi.Error{Code: "plugin_unavailable", Message: "observer is shut down"}
		}
		var req struct {
			ConfigYAML []byte `json:"config_yaml"`
		}
		if err := json.Unmarshal(request, &req); err != nil {
			h.stopLocked()
			return nil, &nativeabi.Error{Code: "invalid_request", Message: "decode lifecycle request"}
		}
		cfg, err := parseConfig(req.ConfigYAML)
		if err != nil {
			// Failed reconfigure drops the host activation record. Do not
			// continue to poll with the old configuration in the background.
			h.stopLocked()
			return nil, &nativeabi.Error{Code: "invalid_config", Message: err.Error()}
		}
		var key string
		if cfg.Endpoint != nil {
			key = strings.TrimSpace(os.Getenv(managementKeyEnv))
			if key == "" || strings.IndexFunc(key, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
				h.stopLocked()
				return nil, &nativeabi.Error{Code: "invalid_config", Message: managementKeyEnv + " must contain a management key"}
			}
		}
		// CPA can reapply equivalent config several times at startup. Do not
		// start another poll, including after terminal management auth failure.
		if h.cancel != nil && key == h.key && reflect.DeepEqual(cfg, h.config) {
			return registration(cfg.Active), nil
		}
		var scheduler *requestScheduler
		if cfg.Active {
			scheduler = newRequestScheduler(cfg)
		}
		// Replace the policy without a pass-through gap. The old poller can
		// only publish to its own scheduler while it drains.
		h.scheduler.Store(scheduler)
		h.stopObserverLocked()
		if cfg.Endpoint != nil {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			h.cancel, h.done = cancel, done
			h.config, h.key = cfg, key
			go func() {
				defer close(done)
				runObserver(ctx, cfg, key, h.aliasKey, h.log, scheduler)
			}()
		}
		return registration(cfg.Active), nil
	case nativeabi.MethodPluginQuiesce, nativeabi.MethodPluginShutdown:
		h.stop(method == nativeabi.MethodPluginShutdown)
		return struct{}{}, nil
	default:
		return nil, &nativeabi.Error{Code: "unsupported_method", Message: "unsupported plugin method"}
	}
}

func (h *handler) stop(closed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = h.closed || closed
	h.stopLocked()
}

func (h *handler) stopLocked() {
	h.scheduler.Store(nil)
	h.stopObserverLocked()
}

func (h *handler) stopObserverLocked() {
	if h.cancel != nil {
		h.cancel()
		<-h.done
		h.cancel, h.done = nil, nil
		h.config, h.key = observerConfig{}, ""
	}
}

func registration(active bool) any {
	version := nativeabi.Version
	if version == "dev" {
		version = "0.1.0-dev"
	}
	capabilities := map[string]bool{"management_api": true}
	if active {
		capabilities["scheduler"] = true
		capabilities["scheduler_across_priorities"] = true
	}
	return map[string]any{
		"schema_version": nativeabi.SchemaVersion,
		"metadata": map[string]string{
			"Name":             "Codex and Claude quota rotation",
			"Version":          version,
			"Author":           "unstableneutron",
			"GitHubRepository": "https://github.com/unstableneutron/cpa-plugins",
		},
		"capabilities": capabilities,
	}
}
