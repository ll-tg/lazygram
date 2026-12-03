package infra

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ll-tg/lazygram/lazygram/security"
)

type UpdateDeduplicator struct {
	mu         sync.Mutex
	seen       map[int64]time.Time
	pending    map[int64]time.Time
	Window     time.Duration
	MaxEntries int
	Evictions  *atomic.Uint64
}

func (d *UpdateDeduplicator) Accept(id int64) bool {
	accepted, committed := d.Reserve(id)
	if !accepted || committed {
		return false
	}
	d.Commit(id)
	return true
}

// Reserve claims an ID before enqueue. A committed ID returns (true, true),
// while an in-flight reservation returns (false, false) so callers can retry.
func (d *UpdateDeduplicator) Reserve(id int64) (accepted, committed bool) {
	if d == nil || id <= 0 {
		return true, false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.seen == nil {
		d.seen = map[int64]time.Time{}
	}
	if d.pending == nil {
		d.pending = map[int64]time.Time{}
	}
	now := time.Now()
	window := d.Window
	if window <= 0 {
		window = 10 * time.Minute
	}
	for key, at := range d.seen {
		if now.Sub(at) > window {
			delete(d.seen, key)
		}
	}
	for key, at := range d.pending {
		if now.Sub(at) > window {
			delete(d.pending, key)
		}
	}
	if _, exists := d.seen[id]; exists {
		return true, true
	}
	if _, exists := d.pending[id]; exists {
		return false, false
	}
	limit := d.MaxEntries
	if limit <= 0 {
		limit = 100_000
	}
	if len(d.seen) >= limit {
		var oldestID int64
		var oldest time.Time
		for key, at := range d.seen {
			if oldest.IsZero() || at.Before(oldest) {
				oldestID, oldest = key, at
			}
		}
		if !oldest.IsZero() {
			delete(d.seen, oldestID)
			if d.Evictions != nil {
				d.Evictions.Add(1)
			}
		}
	}
	d.pending[id] = now
	return true, false
}

func (d *UpdateDeduplicator) Commit(id int64) {
	if d == nil || id <= 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending != nil {
		delete(d.pending, id)
	}
	if d.seen == nil {
		d.seen = map[int64]time.Time{}
	}
	d.seen[id] = time.Now()
}

func (d *UpdateDeduplicator) Forget(id int64) {
	if d == nil || id <= 0 {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.seen, id)
	delete(d.pending, id)
}

// Webhook accepts Telegram's inbound body as opaque bytes. Parsing is delegated
// to the language/runtime boundary; this ingress layer never uses JSON.
type Webhook struct {
	Queue         *Queue
	MaxBytes      int64
	Secret        string
	Path          string
	Dedup         *UpdateDeduplicator
	Metrics       *Metrics
	MetricsPath   string
	Coordinator   *SharedQueueCoordinator
	Policy        *security.LuaPolicyManager
	RejectUpdates bool
	ReadyCheck    func() bool
	Server        *http.Server
}

func (w *Webhook) Handler() http.Handler {
	max := w.MaxBytes
	if max <= 0 {
		max = 4 << 20
	}
	if w.Dedup != nil && w.Metrics != nil {
		w.Dedup.Evictions = &w.Metrics.DedupEvictions
	}
	return http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/healthz" && req.Method == http.MethodGet {
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write([]byte("ok\n"))
			return
		}
		metricsPath := w.MetricsPath
		if metricsPath == "" {
			metricsPath = "/metrics"
		}
		if req.URL.Path == metricsPath && req.Method == http.MethodGet {
			if w.Metrics == nil {
				http.NotFound(rw, req)
				return
			}
			w.Metrics.Handler(w.Queue).ServeHTTP(rw, req)
			return
		}
		if req.URL.Path == "/readyz" && req.Method == http.MethodGet {
			if w.Queue == nil || !w.Queue.Ready() || (w.ReadyCheck != nil && !w.ReadyCheck()) {
				http.Error(rw, "not ready", http.StatusServiceUnavailable)
				return
			}
			rw.WriteHeader(http.StatusOK)
			_, _ = rw.Write([]byte("ready\n"))
			return
		}
		path := w.Path
		if path == "" {
			path = "/"
		}
		if req.URL.Path != path {
			http.NotFound(rw, req)
			return
		}
		if w.RejectUpdates {
			http.NotFound(rw, req)
			return
		}
		if req.Method != http.MethodPost {
			if w.Metrics != nil {
				w.Metrics.WebhookRejected.Add(1)
			}
			http.Error(rw, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if w.Secret == "" {
			if w.Metrics != nil {
				w.Metrics.WebhookRejected.Add(1)
			}
			http.Error(rw, "webhook secret is not configured", http.StatusInternalServerError)
			return
		}
		providedSecret := req.Header.Get("X-Telegram-Bot-Api-Secret-Token")
		if subtle.ConstantTimeCompare([]byte(providedSecret), []byte(w.Secret)) != 1 {
			if w.Metrics != nil {
				w.Metrics.WebhookRejected.Add(1)
			}
			http.Error(rw, "forbidden", http.StatusForbidden)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(rw, req.Body, max))
		if err != nil {
			if w.Metrics != nil {
				w.Metrics.WebhookRejected.Add(1)
			}
			http.Error(rw, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		if !json.Valid(body) || len(bytes.TrimSpace(body)) == 0 || bytes.TrimSpace(body)[0] != '{' {
			if w.Metrics != nil {
				w.Metrics.WebhookRejected.Add(1)
			}
			http.Error(rw, "invalid Telegram update", http.StatusBadRequest)
			return
		}
		var originalEnvelope struct {
			UpdateID int64 `json:"update_id"`
		}
		if err := json.Unmarshal(body, &originalEnvelope); err != nil || originalEnvelope.UpdateID <= 0 {
			http.Error(rw, "invalid Telegram update_id", http.StatusBadRequest)
			return
		}
		routeHandler := ""
		if w.Policy != nil {
			policyCtx, cancel := context.WithTimeout(req.Context(), 100*time.Millisecond)
			transformed, policyErr := w.Policy.Transform(policyCtx, body)
			if policyErr == nil {
				body = transformed
			}
			if policyErr != nil || !json.Valid(body) || len(body) > int(max) {
				if w.Metrics != nil {
					if policyErr != nil {
						w.Metrics.PolicyErrors.Add(1)
					} else {
						w.Metrics.PolicyRejected.Add(1)
					}
				}
				cancel()
				if w.Metrics != nil {
					w.Metrics.WebhookRejected.Add(1)
				}
				http.Error(rw, "policy transform rejected update", http.StatusBadRequest)
				return
			}
			middleware, middlewareErr := w.Policy.Middleware(policyCtx, body)
			if middlewareErr != nil || !middleware.Allow {
				if w.Metrics != nil {
					if middlewareErr != nil {
						w.Metrics.PolicyErrors.Add(1)
					} else {
						w.Metrics.PolicyRejected.Add(1)
					}
				}
				cancel()
				if w.Metrics != nil {
					w.Metrics.WebhookRejected.Add(1)
				}
				http.Error(rw, "policy middleware rejected update", http.StatusForbidden)
				return
			}
			route, routeErr := w.Policy.Route(policyCtx, body)
			if routeErr != nil || !route.Allow {
				if w.Metrics != nil {
					if routeErr != nil {
						w.Metrics.PolicyErrors.Add(1)
					} else {
						w.Metrics.PolicyRejected.Add(1)
					}
				}
				cancel()
				if w.Metrics != nil {
					w.Metrics.WebhookRejected.Add(1)
				}
				http.Error(rw, "policy route rejected update", http.StatusForbidden)
				return
			}
			routeHandler = route.Handler
			allowed, authErr := w.Policy.Authorize(policyCtx, "telegram", "telegram.receive", body)
			if authErr != nil || !allowed {
				if w.Metrics != nil {
					if authErr != nil {
						w.Metrics.PolicyErrors.Add(1)
					} else {
						w.Metrics.PolicyRejected.Add(1)
					}
				}
				cancel()
				if w.Metrics != nil {
					w.Metrics.WebhookRejected.Add(1)
				}
				http.Error(rw, "policy authorization rejected update", http.StatusForbidden)
				return
			}
			rate, rateErr := w.Policy.Rate(policyCtx, body)
			cancel()
			if rateErr != nil || !rate.Allow {
				if w.Metrics != nil {
					if rateErr != nil {
						w.Metrics.PolicyErrors.Add(1)
					} else {
						w.Metrics.PolicyRejected.Add(1)
					}
					w.Metrics.WebhookRejected.Add(1)
				}
				http.Error(rw, "policy rate rejected update", http.StatusTooManyRequests)
				return
			}
		}
		var envelope struct {
			UpdateID int64 `json:"update_id"`
		}
		if json.Unmarshal(body, &envelope) != nil || envelope.UpdateID <= 0 || envelope.UpdateID != originalEnvelope.UpdateID {
			http.Error(rw, "invalid or changed Telegram update_id", http.StatusBadRequest)
			return
		}
		kind := "telegram.update"
		if routeHandler != "" {
			kind = "telegram.route:" + routeHandler
		}
		reserved, committed := true, false
		if w.Dedup != nil {
			reserved, committed = w.Dedup.Reserve(envelope.UpdateID)
		}
		if !reserved {
			http.Error(rw, "update enqueue in progress", http.StatusServiceUnavailable)
			return
		}
		if committed {
			if w.Metrics != nil {
				w.Metrics.WebhookRejected.Add(1)
			}
			rw.WriteHeader(http.StatusAccepted)
			return
		}
		update := Update{ID: envelope.UpdateID, Kind: kind, Payload: body}
		accepted := false
		if w.Coordinator != nil {
			accepted = w.Coordinator.Enqueue(update)
		} else if w.Queue != nil {
			accepted = w.Queue.Push(update)
		}
		if !accepted {
			if w.Metrics != nil {
				w.Metrics.QueueRejected.Add(1)
				w.Metrics.WebhookRejected.Add(1)
			}
			if envelope.UpdateID > 0 && w.Dedup != nil {
				w.Dedup.Forget(envelope.UpdateID)
			}
			http.Error(rw, "backpressure", http.StatusServiceUnavailable)
			return
		}
		if w.Dedup != nil {
			w.Dedup.Commit(envelope.UpdateID)
		}
		rw.WriteHeader(http.StatusAccepted)
		if w.Metrics != nil {
			w.Metrics.QueueEnqueued.Add(1)
			w.Metrics.WebhookAccepted.Add(1)
		}
	})
}

func (w *Webhook) ListenAndServe(addr string, tlsConfig *tls.Config) error {
	if w.Server != nil {
		return fmt.Errorf("webhook already running")
	}
	w.Server = &http.Server{Addr: addr, Handler: w.Handler(), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	if tlsConfig != nil {
		w.Server.TLSConfig = tlsConfig
		return w.Server.ListenAndServeTLS("", "")
	}
	return w.Server.ListenAndServe()
}

func (w *Webhook) Shutdown(ctx context.Context) error {
	if w.Server == nil {
		return nil
	}
	return w.Server.Shutdown(ctx)
}
