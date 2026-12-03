package infra

import (
	"fmt"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"
)

type Metrics struct {
	QueueEnqueued    atomic.Uint64
	QueueRejected    atomic.Uint64
	QueueProcessed   atomic.Uint64
	QueueFailed      atomic.Uint64
	QueueRetried     atomic.Uint64
	DeadLetters      atomic.Uint64
	WebhookAccepted  atomic.Uint64
	WebhookRejected  atomic.Uint64
	PollingRequests  atomic.Uint64
	PollingErrors    atomic.Uint64
	TelegramRequests atomic.Uint64
	TelegramErrors   atomic.Uint64
	PolicyErrors     atomic.Uint64
	PolicyRejected   atomic.Uint64
	DedupEvictions   atomic.Uint64
	started          time.Time
}

func NewMetrics() *Metrics { return &Metrics{started: time.Now()} }
func (m *Metrics) Handler(q *Queue) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		depth, inflight, spool := 0, 0, int64(0)
		durable := 0
		if q != nil {
			s := q.Stats()
			depth, inflight, spool = s.Depth, s.Inflight, s.SpoolBytes
			if s.Durable {
				durable = 1
			}
		}
		fmt.Fprintf(w, "# TYPE lazygram_queue_depth gauge\nlazygram_queue_depth %d\n# TYPE lazygram_queue_inflight gauge\nlazygram_queue_inflight %d\n# TYPE lazygram_queue_spool_bytes gauge\nlazygram_queue_spool_bytes %d\n# TYPE lazygram_queue_durable gauge\nlazygram_queue_durable %d\n", depth, inflight, spool, durable)
		write := func(name string, v uint64) {
			fmt.Fprintf(w, "# TYPE lazygram_%s counter\nlazygram_%s %s\n", name, name, strconv.FormatUint(v, 10))
		}
		write("queue_enqueued_total", m.QueueEnqueued.Load())
		write("queue_rejected_total", m.QueueRejected.Load())
		write("queue_processed_total", m.QueueProcessed.Load())
		write("queue_failed_total", m.QueueFailed.Load())
		write("queue_retried_total", m.QueueRetried.Load())
		write("dead_letters_total", m.DeadLetters.Load())
		write("webhook_accepted_total", m.WebhookAccepted.Load())
		write("webhook_rejected_total", m.WebhookRejected.Load())
		write("polling_requests_total", m.PollingRequests.Load())
		write("polling_errors_total", m.PollingErrors.Load())
		write("telegram_requests_total", m.TelegramRequests.Load())
		write("telegram_errors_total", m.TelegramErrors.Load())
		write("policy_errors_total", m.PolicyErrors.Load())
		write("policy_rejected_total", m.PolicyRejected.Load())
		write("dedup_evictions_total", m.DedupEvictions.Load())
		fmt.Fprintf(w, "# TYPE lazygram_uptime_seconds gauge\nlazygram_uptime_seconds %.3f\n", time.Since(m.started).Seconds())
	})
}
