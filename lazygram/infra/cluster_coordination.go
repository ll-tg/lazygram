package infra

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// LeaseCoordinator provides a durable single-owner lease for a Telegram bot.
// LeasePath must live on shared durable storage visible to all nodes. It is
// intentionally a binary lease record, not an application database.
type LeaseCoordinator struct {
	NodeID    string
	LeasePath string
	TTL       time.Duration
	mu        sync.Mutex
	epoch     uint64
}

func (c *LeaseCoordinator) lock() (*os.File, error) {
	f, err := os.OpenFile(c.LeasePath+".lock", os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}
func unlockLease(f *os.File) {
	if f != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

var leaseRecordMagic = []byte("LGL2")

func decodeLeaseRecord(b []byte) (expires int64, epoch uint64, nodeID string, err error) {
	if len(b) >= 24 && bytes.Equal(b[:4], leaseRecordMagic) {
		nodeLen := int(binary.BigEndian.Uint32(b[20:24]))
		if nodeLen != len(b)-24 {
			return 0, 0, "", fmt.Errorf("invalid lease node ID length")
		}
		return int64(binary.BigEndian.Uint64(b[4:12])), binary.BigEndian.Uint64(b[12:20]), string(b[24:]), nil
	}
	// Read the original fixed-width format for leases written by older versions.
	if len(b) >= 32 {
		return int64(binary.BigEndian.Uint64(b[0:8])), binary.BigEndian.Uint64(b[8:16]), string(bytes.TrimRight(b[16:32], "\x00")), nil
	}
	return 0, 0, "", fmt.Errorf("invalid lease record")
}

func (c *LeaseCoordinator) Acquire(now time.Time) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.NodeID == "" || c.LeasePath == "" {
		return true, nil
	}
	if c.TTL <= 0 {
		c.TTL = 15 * time.Second
	}
	if err := os.MkdirAll(filepath.Dir(c.LeasePath), 0o750); err != nil {
		return false, err
	}
	lock, err := c.lock()
	if err != nil {
		return false, err
	}
	defer unlockLease(lock)
	b, err := os.ReadFile(c.LeasePath)
	if err == nil {
		expires, epoch, nodeID, decodeErr := decodeLeaseRecord(b)
		if decodeErr != nil {
			return false, decodeErr
		}
		if time.Unix(0, expires).After(now) && nodeID != c.NodeID {
			return false, nil
		}
		c.epoch = epoch + 1
	}
	if os.IsNotExist(err) {
		c.epoch = 1
	} else if err != nil {
		return false, err
	}
	record := make([]byte, 24+len(c.NodeID))
	copy(record[:4], leaseRecordMagic)
	binary.BigEndian.PutUint64(record[4:12], uint64(now.Add(c.TTL).UnixNano()))
	binary.BigEndian.PutUint64(record[12:20], c.epoch)
	binary.BigEndian.PutUint32(record[20:24], uint32(len(c.NodeID)))
	copy(record[24:], c.NodeID)
	tmp := c.LeasePath + ".tmp"
	if err := os.WriteFile(tmp, record, 0o640); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, c.LeasePath)
}
func (c *LeaseCoordinator) Renew(now time.Time) (bool, error) { return c.Acquire(now) }
func (c *LeaseCoordinator) Release() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlockLease(lock)
	b, err := os.ReadFile(c.LeasePath)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	_, _, nodeID, decodeErr := decodeLeaseRecord(b)
	if decodeErr != nil || nodeID != c.NodeID {
		return fmt.Errorf("lease owned by another node")
	}
	return os.Remove(c.LeasePath)
}
