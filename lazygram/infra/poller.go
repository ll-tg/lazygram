package infra

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/ll-tg/lazygram/lazygram/api"
	"github.com/ll-tg/lazygram/lazygram/security"
)

type OffsetStore struct{ Path string }

func (s OffsetStore) Load() (int64, error) {
	if s.Path == "" {
		return 0, nil
	}
	b, err := os.ReadFile(s.Path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if len(b) != 20 || string(b[:4]) != "LGO1" {
		return 0, fmt.Errorf("invalid polling offset file")
	}
	if crc32.ChecksumIEEE(b[:12]) != binary.BigEndian.Uint32(b[12:16]) {
		return 0, fmt.Errorf("polling offset checksum mismatch")
	}
	return int64(binary.BigEndian.Uint64(b[4:12])), nil
}
func (s OffsetStore) Save(offset int64) error {
	if s.Path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o750); err != nil {
		return err
	}
	b := make([]byte, 20)
	copy(b[:4], "LGO1")
	binary.BigEndian.PutUint64(b[4:12], uint64(offset))
	binary.BigEndian.PutUint32(b[12:16], crc32.ChecksumIEEE(b[:12]))
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o640); err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY, 0o640)
	if err == nil {
		_ = f.Sync()
		_ = f.Close()
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

type PollerConfig struct {
	Client       *api.Client
	Queue        *Queue
	Offset       OffsetStore
	Limit        int
	Timeout      time.Duration
	BackoffMin   time.Duration
	BackoffMax   time.Duration
	Metrics      *Metrics
	Coordinator  *LeaseCoordinator
	ClearWebhook bool
	Policy       *security.LuaPolicyManager
}
type Poller struct {
	Config               PollerConfig
	mu                   sync.Mutex
	cancel               context.CancelFunc
	wg                   sync.WaitGroup
	running              bool
	ready                bool
	lastOffset           int64
	offsetPersistBlocked bool
	err                  error
}

func (p *Poller) Start(parent context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.running {
		return fmt.Errorf("poller already running")
	}
	if p.Config.Client == nil || p.Config.Queue == nil {
		return fmt.Errorf("poller client and queue are required")
	}
	if !p.Config.Queue.Ready() {
		return fmt.Errorf("poller queue is not ready")
	}
	off, err := p.Config.Offset.Load()
	if err != nil {
		return err
	}
	p.lastOffset = off
	queueStats := p.Config.Queue.Stats()
	p.offsetPersistBlocked = !queueStats.Durable && (queueStats.Depth > 0 || queueStats.Inflight > 0)
	ctx, cancel := context.WithCancel(parent)
	p.cancel = cancel
	p.running = true
	p.ready = false
	p.err = nil
	p.wg.Add(1)
	go p.loop(ctx)
	return nil
}
func (p *Poller) Stop() {
	p.mu.Lock()
	cancel := p.cancel
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.wg.Wait()
	p.mu.Lock()
	p.running = false
	p.ready = false
	p.mu.Unlock()
}
func (p *Poller) Err() error { p.mu.Lock(); defer p.mu.Unlock(); return p.err }
func (p *Poller) Ready() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running && p.ready && p.err == nil
}
func (p *Poller) loop(ctx context.Context) {
	defer p.wg.Done()
	min := p.Config.BackoffMin
	if min <= 0 {
		min = time.Second
	}
	max := p.Config.BackoffMax
	if max <= 0 {
		max = 30 * time.Second
	}
	backoff := min
	webhookCleared := false
	owned := p.Config.Coordinator == nil
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		if p.Config.Coordinator != nil {
			wasOwned := owned
			acquired, err := p.Config.Coordinator.Acquire(time.Now())
			if err != nil {
				owned = false
				p.setErr(err)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				continue
			}
			if !acquired {
				owned = false
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
				continue
			}
			owned = true
			if !wasOwned {
				off, loadErr := p.Config.Offset.Load()
				if loadErr != nil {
					owned = false
					p.setErr(loadErr)
					continue
				}
				p.mu.Lock()
				p.lastOffset = off
				p.mu.Unlock()
			}
			if _, renewErr := p.Config.Coordinator.Renew(time.Now()); renewErr != nil {
				owned = false
				p.setErr(renewErr)
				continue
			}
		}
		if p.Config.ClearWebhook && !webhookCleared {
			if _, err := p.Config.Client.CallFormChecked(ctx, "deleteWebhook", map[string]string{"drop_pending_updates": "false"}); err != nil {
				p.setErr(fmt.Errorf("clear Telegram webhook for polling: %w", err))
				p.setReady(false)
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < max {
					backoff *= 2
					if backoff > max {
						backoff = max
					}
				}
				continue
			}
			webhookCleared = true
		}
		params := map[string]string{"offset": fmt.Sprint(p.lastOffset), "limit": fmt.Sprint(p.Config.Limit), "timeout": fmt.Sprint(int(p.Config.Timeout / time.Second))}
		if p.Config.Limit <= 0 {
			params["limit"] = "100"
		}
		if p.Config.Timeout <= 0 {
			params["timeout"] = "25"
		}
		leaseCtx, stopLease := context.WithCancel(ctx)
		leaseLost := make(chan struct{}, 1)
		if p.Config.Coordinator != nil {
			ttl := p.Config.Coordinator.TTL
			if ttl <= 0 {
				ttl = 15 * time.Second
			}
			interval := ttl / 3
			if interval < time.Second {
				interval = time.Second
			}
			go func() {
				ticker := time.NewTicker(interval)
				defer ticker.Stop()
				for {
					select {
					case <-leaseCtx.Done():
						return
					case now := <-ticker.C:
						ok, renewErr := p.Config.Coordinator.Renew(now)
						if renewErr != nil {
							p.setErr(renewErr)
						}
						if !ok || renewErr != nil {
							select {
							case leaseLost <- struct{}{}:
							default:
							}
							stopLease()
							return
						}
					}
				}
			}()
		}
		requestCtx, cancel := context.WithTimeout(leaseCtx, p.Config.Timeout+10*time.Second)
		if p.Config.Metrics != nil {
			p.Config.Metrics.PollingRequests.Add(1)
		}
		response, err := p.Config.Client.CallGETChecked(requestCtx, "getUpdates", params)
		cancel()
		select {
		case <-leaseLost:
			stopLease()
			owned = false
			continue
		default:
		}
		if err != nil {
			stopLease()
			if p.Config.Metrics != nil {
				p.Config.Metrics.PollingErrors.Add(1)
			}
			p.setReady(false)
			p.setErr(err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			if backoff < max {
				backoff *= 2
				if backoff > max {
					backoff = max
				}
			}
			continue
		}
		updates, err := api.DecodeResult[[]json.RawMessage](response)
		if err != nil {
			stopLease()
			p.setReady(false)
			p.setErr(err)
			continue
		}
		batchOK := true
		leaseLostBatch := false
		for _, raw := range updates {
			select {
			case <-leaseLost:
				leaseLostBatch = true
				batchOK = false
			default:
			}
			if leaseLostBatch {
				break
			}
			var envelope struct {
				UpdateID int64 `json:"update_id"`
			}
			if json.Unmarshal(raw, &envelope) != nil || envelope.UpdateID <= 0 {
				continue
			}
			payload := append([]byte(nil), raw...)
			kind := "telegram.update"
			if p.Config.Policy != nil {
				policyCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				transformed, policyErr := p.Config.Policy.Transform(policyCtx, payload)
				if policyErr == nil {
					payload = transformed
				}
				var transformedEnvelope struct {
					UpdateID int64 `json:"update_id"`
				}
				if policyErr == nil && (json.Unmarshal(payload, &transformedEnvelope) != nil || transformedEnvelope.UpdateID != envelope.UpdateID) {
					cancel()
					if p.Config.Metrics != nil {
						p.Config.Metrics.PolicyRejected.Add(1)
					}
					if err := p.advanceOffset(envelope.UpdateID, p.canPersistOffset()); err != nil {
						stopLease()
						p.setErr(err)
						return
					}
					continue
				}
				middleware, middlewareErr := p.Config.Policy.Middleware(policyCtx, payload)
				route, routeErr := p.Config.Policy.Route(policyCtx, payload)
				allowed, authErr := p.Config.Policy.Authorize(policyCtx, "telegram", "telegram.receive", payload)
				rate, rateErr := p.Config.Policy.Rate(policyCtx, payload)
				cancel()
				if policyErr != nil || middlewareErr != nil || !middleware.Allow || routeErr != nil || authErr != nil || rateErr != nil || !route.Allow || !allowed || !rate.Allow {
					if p.Config.Metrics != nil {
						if policyErr != nil || middlewareErr != nil || routeErr != nil || authErr != nil || rateErr != nil {
							p.Config.Metrics.PolicyErrors.Add(1)
						} else {
							p.Config.Metrics.PolicyRejected.Add(1)
						}
					}
					if err := p.advanceOffset(envelope.UpdateID, p.canPersistOffset()); err != nil {
						stopLease()
						p.setErr(err)
						return
					}
					continue
				}
				if route.Handler != "" {
					kind = "telegram.route:" + route.Handler
				}
			}
			if !p.Config.Queue.Push(Update{ID: envelope.UpdateID, Kind: kind, Payload: payload}) {
				if p.Config.Metrics != nil {
					p.Config.Metrics.QueueRejected.Add(1)
				}
				p.setErr(ErrBackpressure)
				batchOK = false
				break
			}
			select {
			case <-leaseLost:
				leaseLostBatch = true
				batchOK = false
			default:
			}
			if leaseLostBatch {
				break
			}
			if p.Config.Metrics != nil {
				p.Config.Metrics.QueueEnqueued.Add(1)
			}
			durable := p.Config.Queue.Stats().Durable
			if !durable {
				p.mu.Lock()
				p.offsetPersistBlocked = true
				p.mu.Unlock()
			}
			if err := p.advanceOffset(envelope.UpdateID, durable && p.canPersistOffset()); err != nil {
				stopLease()
				p.setErr(err)
				return
			}
		}
		stopLease()
		if !batchOK {
			p.setReady(false)
			if leaseLostBatch {
				owned = false
				continue
			}
			continue
		}
		p.setErr(nil)
		p.setReady(true)
		backoff = min
	}
}
func (p *Poller) setErr(err error) { p.mu.Lock(); p.err = err; p.mu.Unlock() }

func (p *Poller) setReady(ready bool) { p.mu.Lock(); p.ready = ready; p.mu.Unlock() }

func (p *Poller) canPersistOffset() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.offsetPersistBlocked
}

func (p *Poller) advanceOffset(updateID int64, persist bool) error {
	p.lastOffset = updateID + 1
	if persist {
		return p.Config.Offset.Save(p.lastOffset)
	}
	return nil
}
