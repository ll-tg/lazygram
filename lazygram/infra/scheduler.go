package infra

import (
	"context"
	"sync"
	"time"
)

type ScheduledTask struct {
	Every time.Duration
	Run   func(context.Context) error
}
type Scheduler struct {
	mu      sync.Mutex
	tasks   []ScheduledTask
	cancel  context.CancelFunc
	wg      sync.WaitGroup
	started bool
}

func (s *Scheduler) Add(task ScheduledTask) {
	if task.Every > 0 && task.Run != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.tasks = append(s.tasks, task)
	}
}
func (s *Scheduler) Start(parent context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	s.cancel = cancel
	s.started = true
	tasks := append([]ScheduledTask(nil), s.tasks...)
	for _, task := range tasks {
		task := task
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			ticker := time.NewTicker(task.Every)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					_ = task.Run(ctx)
				}
			}
		}()
	}
}
func (s *Scheduler) Stop() {
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return
	}
	cancel := s.cancel
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
	s.mu.Lock()
	s.cancel = nil
	s.started = false
	s.mu.Unlock()
}
