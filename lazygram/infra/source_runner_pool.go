package infra

import (
	"context"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"time"
)

const DefaultSourceRunnerCount = 9

type sourceRunnerBackend interface {
	Start(context.Context) error
	Stop() error
	Close() error
	Ready() bool
	HandleReply(context.Context, Update) (string, int64, string, map[string]string, error)
	Reload([]byte) error
}

type sourceRunnerFactory func(*SourceRunner) sourceRunnerBackend

type runnerSlot struct {
	runner     sourceRunnerBackend
	inFlight   int
	nextRetry  time.Time
	retryDelay time.Duration
}

// SourceRunnerPool owns the fixed fleet of Rust VM runners. A single runner
// failure is isolated from the remaining fleet; startup is intentionally
// stricter and requires every configured runner to come up.
type SourceRunnerPool struct {
	Command        string
	Source         string
	BotToken       string
	Addr           string
	Cert           string
	Key            string
	CA             string
	AllowedBlocks  []string
	MaxOutputBytes int
	MaxProcesses   int

	Count        int
	RestartBase  time.Duration
	RestartMax   time.Duration
	StartTimeout time.Duration

	lifecycle    sync.Mutex
	mu           sync.Mutex
	reload       sync.Mutex
	slots        []runnerSlot
	next         int
	ctx          context.Context
	cancel       context.CancelFunc
	stopped      bool
	wg           sync.WaitGroup
	factory      sourceRunnerFactory
	latestSource []byte
}

func DeriveSourceRunnerAddr(base string, index int) (string, error) {
	if index < 0 {
		return "", fmt.Errorf("runner index must be non-negative")
	}
	host, portText, err := net.SplitHostPort(base)
	if err != nil {
		return "", fmt.Errorf("invalid runner address %q: %w", base, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535-index {
		return "", fmt.Errorf("runner port %q cannot derive index %d", portText, index)
	}
	return net.JoinHostPort(host, strconv.Itoa(port+index)), nil
}

func (p *SourceRunnerPool) runnerCount() int {
	if p.Count <= 0 {
		return DefaultSourceRunnerCount
	}
	return p.Count
}

func (p *SourceRunnerPool) makeRunner(addr string) sourceRunnerBackend {
	cfg := SourceRunner{Command: p.Command, Source: p.Source, BotToken: p.BotToken, Addr: addr, Cert: p.Cert, Key: p.Key, CA: p.CA,
		AllowedBlocks: append([]string(nil), p.AllowedBlocks...), MaxOutputBytes: p.MaxOutputBytes, MaxProcesses: p.MaxProcesses}
	if p.factory != nil {
		return p.factory(&cfg)
	}
	return &cfg
}

func (p *SourceRunnerPool) Start(parent context.Context) error {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	initialSource, err := os.ReadFile(p.Source)
	if err != nil {
		return fmt.Errorf("read source runner pool source: %w", err)
	}
	p.mu.Lock()
	if p.ctx != nil && !p.stopped {
		p.mu.Unlock()
		return fmt.Errorf("source runner pool already started")
	}
	count := p.runnerCount()
	p.slots = make([]runnerSlot, count)
	p.stopped = false
	p.ctx, p.cancel = context.WithCancel(parent)
	ctx := p.ctx
	p.latestSource = append(p.latestSource[:0], initialSource...)
	p.mu.Unlock()

	for i := 0; i < count; i++ {
		addr, err := DeriveSourceRunnerAddr(p.Addr, i)
		if err == nil {
			runner := p.makeRunner(addr)
			startCtx := ctx
			if p.StartTimeout > 0 {
				var cancel context.CancelFunc
				startCtx, cancel = context.WithTimeout(ctx, p.StartTimeout)
				err = runner.Start(startCtx)
				cancel()
			} else {
				err = runner.Start(startCtx)
			}
			if err == nil {
				p.mu.Lock()
				p.slots[i].runner = runner
				p.mu.Unlock()
			}
		}
		if err != nil {
			_ = p.stop()
			return fmt.Errorf("start source runner %d: %w", i, err)
		}
	}
	p.wg.Add(1)
	go p.supervise(ctx)
	return nil
}

func (p *SourceRunnerPool) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return false
	}
	for _, slot := range p.slots {
		if slot.runner != nil && slot.runner.Ready() {
			return true
		}
	}
	return false
}

func (p *SourceRunnerPool) supervise(ctx context.Context) {
	defer p.wg.Done()
	interval := p.RestartBase
	if interval <= 0 {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.restartUnhealthy()
		}
	}
}

func (p *SourceRunnerPool) restartUnhealthy() {
	p.reload.Lock()
	defer p.reload.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	for i := range p.slots {
		slot := &p.slots[i]
		if slot.runner == nil || slot.runner.Ready() || time.Now().Before(slot.nextRetry) {
			continue
		}
		runner := slot.runner
		_ = runner.Close()
		addr, err := DeriveSourceRunnerAddr(p.Addr, i)
		if err != nil {
			slot.retryDelay = p.nextRestartDelay(slot.retryDelay)
			slot.nextRetry = time.Now().Add(slot.retryDelay)
			continue
		}
		fresh := p.makeRunner(addr)
		ctx := p.ctx
		if p.StartTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, p.StartTimeout)
			err = fresh.Start(ctx)
			cancel()
		} else {
			err = fresh.Start(ctx)
		}
		if err == nil && len(p.latestSource) > 0 {
			err = fresh.Reload(p.latestSource)
		}
		if err == nil {
			slot.runner = fresh
			slot.nextRetry = time.Time{}
			slot.retryDelay = 0
		} else {
			_ = fresh.Close()
			slot.retryDelay = p.nextRestartDelay(slot.retryDelay)
			slot.nextRetry = time.Now().Add(slot.retryDelay)
		}
	}
}

func (p *SourceRunnerPool) nextRestartDelay(previous time.Duration) time.Duration {
	base := p.RestartBase
	if base <= 0 {
		base = time.Second
	}
	max := p.RestartMax
	if max <= 0 {
		max = 30 * time.Second
	}
	if previous <= 0 || base >= max {
		return base
	}
	d := previous * 2
	if d > max {
		d = max
	}
	return d
}

func (p *SourceRunnerPool) HandleReply(ctx context.Context, update Update) (string, int64, string, map[string]string, error) {
	p.reload.Lock()
	defer p.reload.Unlock()
	tried := make(map[int]bool)
	for {
		p.mu.Lock()
		if p.stopped {
			p.mu.Unlock()
			return "", 0, "", nil, fmt.Errorf("source runner pool is stopped")
		}
		best := -1
		for i := range p.slots {
			if tried[i] || p.slots[i].runner == nil || !p.slots[i].runner.Ready() {
				continue
			}
			if best < 0 || p.slots[i].inFlight < p.slots[best].inFlight {
				best = i
			}
		}
		if best >= 0 {
			p.slots[best].inFlight++
			runner := p.slots[best].runner
			p.mu.Unlock()
			tried[best] = true
			reply, chatID, callbackID, routeContext, err := runner.HandleReply(ctx, update)
			p.mu.Lock()
			p.slots[best].inFlight--
			p.mu.Unlock()
			if err == nil || ctx.Err() != nil {
				return reply, chatID, callbackID, routeContext, err
			}
			continue
		}
		p.mu.Unlock()
		return "", 0, "", nil, fmt.Errorf("no healthy source runners")
	}
}

func (p *SourceRunnerPool) Handle(ctx context.Context, update Update) error {
	_, _, _, _, err := p.HandleReply(ctx, update)
	return err
}

func (p *SourceRunnerPool) Reload(source []byte) error {
	p.reload.Lock()
	defer p.reload.Unlock()
	p.mu.Lock()
	slots := append([]runnerSlot(nil), p.slots...)
	previousSource := append([]byte(nil), p.latestSource...)
	if p.stopped {
		p.mu.Unlock()
		return fmt.Errorf("source runner pool is stopped")
	}
	p.mu.Unlock()
	for i := range slots {
		if slots[i].runner == nil {
			continue
		}
		if err := slots[i].runner.Reload(source); err != nil {
			first := fmt.Errorf("reload source runner %d: %w", i, err)
			var rollbackErrors []error
			for j := i; j >= 0; j-- {
				if slots[j].runner == nil {
					continue
				}
				if rollbackErr := slots[j].runner.Reload(previousSource); rollbackErr != nil {
					rollbackErrors = append(rollbackErrors, fmt.Errorf("rollback source runner %d: %w", j, rollbackErr))
				}
			}
			if len(rollbackErrors) > 0 {
				// If any runner could not return to the baseline, take the entire
				// fleet out of service rather than expose mixed source versions.
				for j := range slots {
					if slots[j].runner != nil {
						if stopErr := slots[j].runner.Stop(); stopErr != nil {
							rollbackErrors = append(rollbackErrors, fmt.Errorf("stop source runner %d after rollback failure: %w", j, stopErr))
						}
					}
				}
				for _, rollbackErr := range rollbackErrors {
					first = fmt.Errorf("%w; %v", first, rollbackErr)
				}
			}
			return first
		}
	}
	p.mu.Lock()
	p.latestSource = append(p.latestSource[:0], source...)
	p.mu.Unlock()
	return nil
}

func (p *SourceRunnerPool) Stop() error {
	p.lifecycle.Lock()
	defer p.lifecycle.Unlock()
	return p.stop()
}

func (p *SourceRunnerPool) stop() error {
	p.mu.Lock()
	if p.stopped && p.ctx == nil {
		p.mu.Unlock()
		return nil
	}
	p.stopped = true
	cancel := p.cancel
	p.ctx, p.cancel = nil, nil
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.wg.Wait()
	p.reload.Lock()
	defer p.reload.Unlock()
	p.mu.Lock()
	slots := append([]runnerSlot(nil), p.slots...)
	p.slots = nil
	p.mu.Unlock()
	var first error
	for i := range slots {
		if slots[i].runner != nil {
			if err := slots[i].runner.Close(); err != nil && first == nil {
				first = fmt.Errorf("stop source runner %d: %w", i, err)
			}
		}
	}
	return first
}
