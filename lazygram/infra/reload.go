package infra

import (
	"context"
	"os"
	"time"
)

type HotReloader struct {
	Path    string
	Every   time.Duration
	Reload  func([]byte) error
	OnError func(error)
}

func (h HotReloader) Run(ctx context.Context) error {
	if h.Path == "" || h.Reload == nil {
		return nil
	}
	interval := h.Every
	if interval <= 0 {
		interval = time.Second
	}
	var mod time.Time
	if info, err := os.Stat(h.Path); err == nil {
		mod = info.ModTime()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			info, err := os.Stat(h.Path)
			if err != nil {
				if h.OnError != nil {
					h.OnError(err)
				}
				continue
			}
			if info.ModTime().After(mod) {
				data, err := os.ReadFile(h.Path)
				if err != nil {
					if h.OnError != nil {
						h.OnError(err)
					}
					continue
				}
				if err := h.Reload(data); err != nil {
					if h.OnError != nil {
						h.OnError(err)
					}
					continue
				}
				mod = info.ModTime()
			}
		}
	}
}
