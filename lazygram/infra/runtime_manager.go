package infra

import (
	"context"
	"fmt"
	"sync"
)

// Runtime owns the long-lived infrastructure lifecycle. Language runtimes are
// attached through Handler; this keeps reloads atomic at the worker boundary.
type Runtime struct {
	Queue     *Queue
	Workers   *WorkerPool
	Scheduler *Scheduler
	Reload    *HotReloader
	Reloads   []*HotReloader
	mu        sync.Mutex
	running   bool
	cancel    context.CancelFunc
}

func (r *Runtime) Start(parent context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.running {
		return fmt.Errorf("runtime already running")
	}
	if r.Queue == nil {
		r.Queue = &Queue{Capacity: 1024}
	}
	ctx, cancel := context.WithCancel(parent)
	r.cancel = cancel
	if r.Workers != nil {
		if r.Workers.Queue == nil {
			r.Workers.Queue = r.Queue
		}
		r.Workers.Start(ctx)
	}
	if r.Scheduler != nil {
		r.Scheduler.Start(ctx)
	}
	if r.Reload != nil {
		go func() { _ = r.Reload.Run(ctx) }()
	}
	for _, reloader := range r.Reloads {
		if reloader != nil {
			go func(h *HotReloader) { _ = h.Run(ctx) }(reloader)
		}
	}
	r.running = true
	return nil
}

func (r *Runtime) Stop() {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	cancel := r.cancel
	r.running = false
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if r.Scheduler != nil {
		r.Scheduler.Stop()
	}
	if r.Workers != nil {
		r.Workers.Stop()
	}
}
