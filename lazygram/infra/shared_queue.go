package infra

import (
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"syscall"
	"time"
)

// SharedQueueCoordinator routes updates to deterministic per-node binary inboxes.
// QueueDir must be on shared durable storage. A node atomically renames its inbox
// before draining it, so writers can continue appending during handoff.
type SharedQueueCoordinator struct {
	NodeID   string
	Members  []string
	QueueDir string
	Local    *Queue
	mu       sync.Mutex
}

func lockSharedQueue(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, ".queue.lock"), os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func unlockSharedQueue(f *os.File) {
	if f != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

func (c *SharedQueueCoordinator) owner(key string) string {
	members := append([]string(nil), c.Members...)
	sort.Strings(members)
	if len(members) == 0 {
		return c.NodeID
	}
	var best string
	var score uint32
	for _, m := range members {
		h := fnv.New32a()
		_, _ = h.Write([]byte(key))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(m))
		if best == "" || h.Sum32() > score {
			best, score = m, h.Sum32()
		}
	}
	return best
}
func (c *SharedQueueCoordinator) Enqueue(u Update) bool {
	owner := c.owner(fmt.Sprintf("%s:%d", u.Kind, u.ID))
	if owner == "" || owner == c.NodeID {
		return c.Local != nil && c.Local.Push(u)
	}
	if c.QueueDir == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if os.MkdirAll(c.QueueDir, 0o750) != nil {
		return false
	}
	lock, err := lockSharedQueue(c.QueueDir)
	if err != nil {
		return false
	}
	defer unlockSharedQueue(lock)
	return appendQueueFrame(filepath.Join(c.QueueDir, owner+".inbox"), u) == nil
}
func (c *SharedQueueCoordinator) DrainOwned() int {
	if c.QueueDir == "" || c.Local == nil {
		return 0
	}
	path := filepath.Join(c.QueueDir, c.NodeID+".inbox")
	drain := path + ".drain"
	c.mu.Lock()
	lock, lockErr := lockSharedQueue(c.QueueDir)
	if lockErr != nil {
		c.mu.Unlock()
		return 0
	}
	_, drainErr := os.Stat(drain)
	err := error(nil)
	if os.IsNotExist(drainErr) {
		err = os.Rename(path, drain)
	} else if drainErr != nil {
		err = drainErr
	}
	unlockSharedQueue(lock)
	c.mu.Unlock()
	if err != nil && !os.IsNotExist(err) {
		return 0
	}
	if _, statErr := os.Stat(drain); statErr != nil {
		return 0
	}
	q := &Queue{Capacity: c.Local.Capacity, SpoolPath: drain}
	if q.Open() != nil {
		return 0
	}
	n := 0
	for {
		u, ok := q.Pop()
		if !ok {
			break
		}
		if !c.Local.Push(u) {
			q.Nack(u)
			break
		}
		if err := q.Ack(u.ID); err != nil {
			q.Nack(u)
			break
		}
		n++
	}
	stats := q.Stats()
	if stats.Depth == 0 && stats.Inflight == 0 {
		_ = os.Remove(drain)
	}
	return n
}
func (c *SharedQueueCoordinator) Run(done <-chan struct{}) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			c.DrainOwned()
		}
	}
}
