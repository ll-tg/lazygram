package infra

import (
	"crypto/tls"
	"fmt"
	"os"
	"sync"
	"time"
)

type TLSReloader struct {
	CertFile, KeyFile string
	Interval          time.Duration
	mu                sync.RWMutex
	cert              tls.Certificate
	modCert, modKey   time.Time
}

func (r *TLSReloader) load() error {
	cert, err := tls.LoadX509KeyPair(r.CertFile, r.KeyFile)
	if err != nil {
		return err
	}
	ci, err := os.Stat(r.CertFile)
	if err != nil {
		return err
	}
	ki, err := os.Stat(r.KeyFile)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.cert = cert
	r.modCert = ci.ModTime()
	r.modKey = ki.ModTime()
	r.mu.Unlock()
	return nil
}
func (r *TLSReloader) maybeReload() error {
	ci, e := os.Stat(r.CertFile)
	if e != nil {
		return e
	}
	ki, e := os.Stat(r.KeyFile)
	if e != nil {
		return e
	}
	r.mu.RLock()
	same := ci.ModTime() == r.modCert && ki.ModTime() == r.modKey
	r.mu.RUnlock()
	if same {
		return nil
	}
	return r.load()
}
func ReloadingTLSConfig(certFile, keyFile string, base *tls.Config, interval time.Duration) (*tls.Config, error) {
	if certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("TLS certificate and key are required")
	}
	r := &TLSReloader{CertFile: certFile, KeyFile: keyFile, Interval: interval}
	if err := r.load(); err != nil {
		return nil, err
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	cfg := base.Clone()
	cfg.Certificates = nil
	cfg.GetCertificate = func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
		_ = r.maybeReload()
		r.mu.RLock()
		defer r.mu.RUnlock()
		return &r.cert, nil
	}
	cfg.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) { _ = r.maybeReload(); return cfg, nil }
	return cfg, nil
}
