package infra

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type Handler func(context.Context, Update) error
type Update struct {
	ID         int64
	Kind       string
	Payload    []byte
	Attempts   int
	RoutingKey string
}

type Queue struct {
	mu        sync.Mutex
	items     []Update
	inflight  map[int64]Update
	Capacity  int
	SpoolPath string
	notify    chan struct{}
	opened    bool
	openErr   error
}

type QueueStats struct {
	Depth      int
	Inflight   int
	SpoolBytes int64
	Durable    bool
}

func (q *Queue) Stats() QueueStats {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	stats := QueueStats{Depth: len(q.items), Inflight: len(q.inflight), Durable: q.SpoolPath != ""}
	if q.SpoolPath != "" {
		if info, err := os.Stat(q.SpoolPath); err == nil {
			stats.SpoolBytes = info.Size()
		}
	}
	return stats
}

func (q *Queue) Ready() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.openErr == nil && (q.SpoolPath == "" || q.opened)
}

const queueFrameHeader = 16

func (q *Queue) init() {
	if q.notify == nil {
		q.notify = make(chan struct{}, 1)
	}
	if q.inflight == nil {
		q.inflight = make(map[int64]Update)
	}
}

// Open loads the durable queue before the webhook begins accepting updates.
// An empty SpoolPath keeps the historical memory-only behavior.
func (q *Queue) Open() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	if q.opened {
		return q.openErr
	}
	q.opened = true
	if q.SpoolPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(q.SpoolPath), 0o750); err != nil {
		q.openErr = err
		return err
	}
	file, err := os.OpenFile(q.SpoolPath, os.O_RDWR, 0)
	if os.IsNotExist(err) {
		file, err = os.OpenFile(q.SpoolPath, os.O_CREATE|os.O_WRONLY, 0o640)
		if err == nil {
			err = file.Close()
		}
		if err != nil {
			q.openErr = err
		}
		return err
	}
	if err != nil {
		q.openErr = err
		return err
	}
	defer file.Close()
	validEnd := int64(0)
	for {
		var header [queueFrameHeader]byte
		if _, err := io.ReadFull(file, header[:]); err == io.EOF {
			break
		} else if err == io.ErrUnexpectedEOF {
			if truncateErr := file.Truncate(validEnd); truncateErr != nil {
				q.openErr = fmt.Errorf("truncate queue spool tail: %w", truncateErr)
				return q.openErr
			}
			break
		} else if err != nil {
			q.openErr = fmt.Errorf("read queue spool: %w", err)
			return q.openErr
		}
		kindLen := binary.BigEndian.Uint32(header[0:4])
		payloadLen := binary.BigEndian.Uint32(header[4:8])
		id := int64(binary.BigEndian.Uint64(header[8:16]))
		if kindLen > 1<<20 || payloadLen > 64<<20 {
			q.openErr = fmt.Errorf("queue spool frame is too large")
			return q.openErr
		}
		kind := make([]byte, kindLen)
		payload := make([]byte, payloadLen)
		if _, err := io.ReadFull(file, kind); err != nil {
			if err == io.ErrUnexpectedEOF || err == io.EOF {
				if truncateErr := file.Truncate(validEnd); truncateErr != nil {
					q.openErr = fmt.Errorf("truncate queue spool tail: %w", truncateErr)
					return q.openErr
				}
				break
			}
			q.openErr = fmt.Errorf("read queue kind: %w", err)
			return q.openErr
		}
		if _, err := io.ReadFull(file, payload); err != nil {
			if err == io.ErrUnexpectedEOF || err == io.EOF {
				if truncateErr := file.Truncate(validEnd); truncateErr != nil {
					q.openErr = fmt.Errorf("truncate queue spool tail: %w", truncateErr)
					return q.openErr
				}
				break
			}
			q.openErr = fmt.Errorf("read queue payload: %w", err)
			return q.openErr
		}
		q.items = append(q.items, Update{ID: id, Kind: string(kind), Payload: payload})
		if position, seekErr := file.Seek(0, io.SeekCurrent); seekErr == nil {
			validEnd = position
		}
	}
	return nil
}

func (q *Queue) Push(u Update) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	if !q.opened {
		if q.SpoolPath != "" {
			return false
		}
		q.opened = true
	}
	if q.openErr != nil {
		return false
	}
	for _, existing := range q.items {
		if u.ID > 0 && existing.ID == u.ID {
			return true
		}
	}
	if u.ID > 0 {
		if _, exists := q.inflight[u.ID]; exists {
			return true
		}
	}
	if q.Capacity <= 0 {
		q.Capacity = 1024
	}
	if len(q.items)+len(q.inflight) >= q.Capacity {
		return false
	}
	if q.SpoolPath != "" {
		if err := appendQueueFrame(q.SpoolPath, u); err != nil {
			q.openErr = err
			return false
		}
	}
	q.items = append(q.items, u)
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true
}

func (q *Queue) Pop() (Update, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	if len(q.items) == 0 {
		return Update{}, false
	}
	u := q.items[0]
	q.items = q.items[1:]
	q.inflight[u.ID] = u
	return u, true
}

func (q *Queue) PopWait(ctx context.Context) (Update, bool) {
	q.mu.Lock()
	q.init()
	notify := q.notify
	q.mu.Unlock()
	for {
		if u, ok := q.Pop(); ok {
			return u, true
		}
		select {
		case <-ctx.Done():
			return Update{}, false
		case <-notify:
		}
	}
}

// Ack permanently removes a successfully processed durable update. For a
// memory-only queue it is intentionally a no-op.
func (q *Queue) Ack(id int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.init()
	u, ok := q.inflight[id]
	if !ok {
		return nil
	}
	delete(q.inflight, id)
	if q.SpoolPath == "" {
		return nil
	}
	if err := q.compactLocked(); err != nil {
		q.inflight[id] = u
		return err
	}
	return nil
}

// Nack returns an unprocessed update to the tail without acknowledging it.
func (q *Queue) Nack(u Update) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.inflight, u.ID)
	q.items = append(q.items, u)
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func appendQueueFrame(path string, u Update) error {
	if len(u.Kind) > 1<<20 || len(u.Payload) > 64<<20 {
		return fmt.Errorf("queue update is too large")
	}
	var header [queueFrameHeader]byte
	binary.BigEndian.PutUint32(header[0:4], uint32(len(u.Kind)))
	binary.BigEndian.PutUint32(header[4:8], uint32(len(u.Payload)))
	binary.BigEndian.PutUint64(header[8:16], uint64(u.ID))
	frame := make([]byte, 0, len(header)+len(u.Kind)+len(u.Payload))
	frame = append(frame, header[:]...)
	frame = append(frame, u.Kind...)
	frame = append(frame, u.Payload...)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return fmt.Errorf("open queue spool: %w", err)
	}
	defer file.Close()
	if n, err := file.Write(frame); err != nil {
		return err
	} else if n != len(frame) {
		return io.ErrShortWrite
	}
	return file.Sync()
}

func (q *Queue) compactLocked() error {
	dir := filepath.Dir(q.SpoolPath)
	file, err := os.CreateTemp(dir, ".lazygram-queue-*.tmp")
	if err != nil {
		return fmt.Errorf("compact queue spool: %w", err)
	}
	temp := file.Name()
	defer os.Remove(temp)
	if err := file.Chmod(0o640); err != nil {
		_ = file.Close()
		return fmt.Errorf("set compacted queue spool permissions: %w", err)
	}
	write := func(u Update) error {
		if len(u.Kind) > 1<<20 || len(u.Payload) > 64<<20 {
			return fmt.Errorf("queue update is too large")
		}
		var header [queueFrameHeader]byte
		binary.BigEndian.PutUint32(header[0:4], uint32(len(u.Kind)))
		binary.BigEndian.PutUint32(header[4:8], uint32(len(u.Payload)))
		binary.BigEndian.PutUint64(header[8:16], uint64(u.ID))
		if _, err := file.Write(header[:]); err != nil {
			return err
		}
		if _, err := file.WriteString(u.Kind); err != nil {
			return err
		}
		_, err := file.Write(u.Payload)
		return err
	}
	for _, u := range q.items {
		if err := write(u); err != nil {
			_ = file.Close()
			return err
		}
	}
	for _, u := range q.inflight {
		if err := write(u); err != nil {
			_ = file.Close()
			return err
		}
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temp, q.SpoolPath)
}

type WorkerPool struct {
	Queue        *Queue
	Handler      Handler
	OnError      func(Update, error)
	OnAck        func(Update) error
	OnDeadLetter func(Update, error)
	DeadLetters  *DeadLetterQueue
	Workers      int
	MaxRetries   int
	RetryBase    time.Duration
	mu           sync.Mutex
	started      bool
	cancel       context.CancelFunc
	group        sync.WaitGroup
}

func (p *WorkerPool) Start(ctx context.Context) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.started {
		return
	}
	if p.Queue == nil || p.Handler == nil {
		return
	}
	ctx, p.cancel = context.WithCancel(ctx)
	p.started = true
	if p.Workers < 1 {
		p.Workers = 1
	}
	for i := 0; i < p.Workers; i++ {
		p.group.Add(1)
		go func() {
			defer p.group.Done()
			for {
				select {
				case <-ctx.Done():
					return
				default:
					if u, ok := p.Queue.PopWait(ctx); ok {
						if err := p.execute(ctx, u); err != nil {
							u.Attempts++
							if p.MaxRetries > 0 && u.Attempts > p.MaxRetries {
								deadLettered := p.DeadLetters != nil && p.DeadLetters.Path != ""
								if deadLettered {
									if deadErr := p.appendDeadLetter(ctx, u, err); deadErr != nil {
										deadLettered = false
										log.Printf("lazygram dead-letter append update=%d: %v; retaining update", u.ID, deadErr)
									}
								}
								if !deadLettered {
									if delay := p.retryDelay(u.Attempts); delay > 0 {
										select {
										case <-ctx.Done():
										case <-time.After(delay):
										}
									}
									p.Queue.Nack(u)
									if p.OnError != nil {
										p.OnError(u, err)
									} else {
										log.Printf("lazygram update=%d retained because dead-letter durability is unavailable", u.ID)
									}
									continue
								}
								if p.OnDeadLetter != nil {
									p.OnDeadLetter(u, err)
								} else {
									log.Printf("lazygram dead-letter update=%d kind=%s after %d retries: %v", u.ID, u.Kind, u.Attempts-1, err)
								}
								if ackErr := p.Queue.Ack(u.ID); ackErr != nil {
									p.Queue.Nack(u)
									log.Printf("lazygram dead-letter ack update=%d: %v", u.ID, ackErr)
								} else if p.OnAck != nil {
									if postAckErr := p.OnAck(u); postAckErr != nil {
										log.Printf("lazygram post-dead-letter-ack update=%d: %v", u.ID, postAckErr)
									}
								}
							} else {
								if delay := p.retryDelay(u.Attempts); delay > 0 {
									select {
									case <-ctx.Done():
									case <-time.After(delay):
									}
								}
								p.Queue.Nack(u)
							}
							if p.OnError != nil {
								p.OnError(u, err)
							} else {
								log.Printf("lazygram worker update=%d kind=%s: %v", u.ID, u.Kind, err)
							}
						} else {
							p.acknowledge(u)
						}
					}
				}
			}
		}()
	}
}

func (p *WorkerPool) acknowledge(u Update) {
	if err := p.Queue.Ack(u.ID); err != nil {
		p.Queue.Nack(u)
		log.Printf("lazygram queue ack update=%d: %v", u.ID, err)
		return
	}
	if p.OnAck != nil {
		if err := p.OnAck(u); err != nil {
			log.Printf("lazygram post-ack update=%d: %v", u.ID, err)
		}
	}
}

func (p *WorkerPool) retryDelay(attempt int) time.Duration {
	base := p.RetryBase
	if base <= 0 {
		base = time.Second
	}
	if attempt > 6 {
		attempt = 6
	}
	return base * time.Duration(1<<(attempt-1))
}

func (p *WorkerPool) appendDeadLetter(ctx context.Context, u Update, handlerErr error) error {
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if err := p.DeadLetters.Append(u, handlerErr); err == nil {
			return nil
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(p.retryDelay(attempt + 1)):
		}
	}
	return lastErr
}

func (p *WorkerPool) execute(ctx context.Context, u Update) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("worker handler panic: %v", recovered)
		}
	}()
	return p.Handler(ctx, u)
}

func (p *WorkerPool) Stop() {
	p.mu.Lock()
	if !p.started {
		p.mu.Unlock()
		return
	}
	cancel := p.cancel
	p.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	p.group.Wait()
	p.mu.Lock()
	p.cancel = nil
	p.started = false
	p.mu.Unlock()
}

var ErrBackpressure = errors.New("queue backpressure")
