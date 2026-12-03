package infra

import (
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

type DeadLetterQueue struct {
	Path     string
	MaxBytes int64
	mu       sync.Mutex
}

func (d *DeadLetterQueue) Append(u Update, cause error) error {
	if d == nil || d.Path == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(d.Path), 0o750); err != nil {
		return err
	}
	f, err := os.OpenFile(d.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
	if err != nil {
		return err
	}
	defer f.Close()
	kind := []byte(u.Kind)
	msg := []byte(cause.Error())
	if len(kind) > 1<<20 || len(u.Payload) > 64<<20 || len(msg) > 1<<20 {
		return fmt.Errorf("dead-letter record too large")
	}
	var h [28]byte
	binary.BigEndian.PutUint32(h[0:4], uint32(len(kind)))
	binary.BigEndian.PutUint32(h[4:8], uint32(len(u.Payload)))
	binary.BigEndian.PutUint32(h[8:12], uint32(len(msg)))
	binary.BigEndian.PutUint64(h[12:20], uint64(u.ID))
	binary.BigEndian.PutUint32(h[20:24], uint32(u.Attempts))
	binary.BigEndian.PutUint32(h[24:28], uint32(0x4c444c31))
	if max := d.MaxBytes; max > 0 {
		if info, e := f.Stat(); e == nil && info.Size()+int64(len(h)+len(kind)+len(u.Payload)+len(msg)) > max {
			return fmt.Errorf("dead-letter queue size limit reached")
		}
	}
	if _, err = f.Write(h[:]); err != nil {
		return err
	}
	if _, err = f.Write(kind); err != nil {
		return err
	}
	if _, err = f.Write(u.Payload); err != nil {
		return err
	}
	if _, err = f.Write(msg); err != nil {
		return err
	}
	return f.Sync()
}
func (d *DeadLetterQueue) ReadAll() ([]DeadLetter, error) {
	if d == nil || d.Path == "" {
		return nil, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	f, e := os.Open(d.Path)
	if os.IsNotExist(e) {
		return nil, nil
	}
	if e != nil {
		return nil, e
	}
	defer f.Close()
	var out []DeadLetter
	for {
		var h [28]byte
		if _, e = io.ReadFull(f, h[:]); e == io.EOF {
			break
		}
		if e != nil {
			return nil, e
		}
		if binary.BigEndian.Uint32(h[24:28]) != 0x4c444c31 {
			return nil, fmt.Errorf("invalid dead-letter frame")
		}
		kl, pl, ml := binary.BigEndian.Uint32(h[0:4]), binary.BigEndian.Uint32(h[4:8]), binary.BigEndian.Uint32(h[8:12])
		if kl > 1<<20 || pl > 64<<20 || ml > 1<<20 {
			return nil, fmt.Errorf("dead-letter frame too large")
		}
		kb := make([]byte, kl)
		pb := make([]byte, pl)
		mb := make([]byte, ml)
		if _, e = io.ReadFull(f, kb); e != nil {
			return nil, e
		}
		if _, e = io.ReadFull(f, pb); e != nil {
			return nil, e
		}
		if _, e = io.ReadFull(f, mb); e != nil {
			return nil, e
		}
		out = append(out, DeadLetter{Update: Update{ID: int64(binary.BigEndian.Uint64(h[12:20])), Attempts: int(binary.BigEndian.Uint32(h[20:24])), Kind: string(kb), Payload: pb}, Error: string(mb)})
	}
	return out, nil
}

type DeadLetter struct {
	Update Update
	Error  string
}
