package security

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

type Audit struct {
	At                          time.Time
	Principal, Action, Decision string
}
type AuditLog struct {
	mu         sync.Mutex
	Entries    []Audit
	MaxEntries int
	Path       string
}

func (a *AuditLog) Record(principal, action, decision string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	entry := Audit{time.Now().UTC(), principal, action, decision}
	a.Entries = append(a.Entries, entry)
	max := a.MaxEntries
	if max <= 0 {
		max = 10000
	}
	if len(a.Entries) > max {
		a.Entries = append([]Audit(nil), a.Entries[len(a.Entries)-max:]...)
	}
	if a.Path != "" {
		clean := func(value string) string {
			return strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(value)
		}
		line := clean(entry.Principal) + "\t" + clean(entry.Action) + "\t" + clean(entry.Decision) + "\t" + entry.At.Format(time.RFC3339Nano) + "\n"
		file, err := os.OpenFile(a.Path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return fmt.Errorf("open audit log %q: %w", a.Path, err)
		}
		written, writeErr := file.WriteString(line)
		if writeErr == nil && written != len(line) {
			writeErr = io.ErrShortWrite
		}
		closeErr := file.Close()
		if writeErr != nil {
			return fmt.Errorf("write audit log %q: %w", a.Path, writeErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close audit log %q: %w", a.Path, closeErr)
		}
	}
	return nil
}

func (a *AuditLog) Snapshot() []Audit {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Audit(nil), a.Entries...)
}

type ACL struct {
	mu    sync.RWMutex
	rules map[string]map[string]bool
	Audit *AuditLog
	Lua   *LuaPolicyManager
}

func NewACL() *ACL {
	return &ACL{rules: map[string]map[string]bool{}, Audit: &AuditLog{MaxEntries: 10000}}
}
func (a *ACL) Grant(principal, cap string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rules[principal] == nil {
		a.rules[principal] = map[string]bool{}
	}
	a.rules[principal][cap] = true
}
func (a *ACL) Check(principal, cap string) bool {
	allowed, err := a.CheckWithError(principal, cap)
	if err != nil {
		log.Printf("audit persistence failed during ACL check: %v", err)
		return false
	}
	return allowed
}

// CheckWithError checks a Go ACL grant and records the decision. When durable
// audit persistence is configured but fails, the check fails closed.
func (a *ACL) CheckWithError(principal, cap string) (bool, error) {
	a.mu.RLock()
	ok := a.rules[principal][cap]
	a.mu.RUnlock()
	if a.Audit != nil {
		d := "blocked"
		if ok {
			d = "allowed"
		}
		if err := a.Audit.Record(principal, cap, d); err != nil {
			return false, err
		}
	}
	return ok, nil
}

// CheckWithPayload keeps Go ACL grants authoritative and lets Lua further
// narrow a decision; Lua cannot grant a capability absent from the ACL.
func (a *ACL) CheckWithPayload(ctx context.Context, principal, cap string, payload []byte) bool {
	allowed, err := a.CheckWithPayloadError(ctx, principal, cap, payload)
	if err != nil {
		log.Printf("audit or Lua policy error during ACL check: %v", err)
		return false
	}
	return allowed
}

// CheckWithPayloadError returns policy and audit failures to callers that need
// to distinguish an operational failure from an ordinary denied decision.
func (a *ACL) CheckWithPayloadError(ctx context.Context, principal, cap string, payload []byte) (bool, error) {
	a.mu.RLock()
	allowed := a.rules[principal][cap]
	luaPolicy := a.Lua
	a.mu.RUnlock()
	decision := allowed
	var policyErr error
	if allowed && luaPolicy != nil {
		decision, policyErr = luaPolicy.Authorize(ctx, principal, cap, payload)
		if policyErr != nil {
			decision = false
		}
	}
	if a.Audit != nil {
		entryDecision := "blocked"
		if decision {
			entryDecision = "allowed"
		}
		if err := a.Audit.Record(principal, cap, entryDecision); err != nil {
			return false, err
		}
	}
	if policyErr != nil {
		return false, policyErr
	}
	return decision, nil
}
func MTLSConfig(ca *x509.CertPool, cert tls.Certificate) (*tls.Config, error) {
	if ca == nil {
		return nil, fmt.Errorf("CA pool required")
	}
	return &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: ca, ClientCAs: ca, MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert}, nil
}
func LogAudit(a Audit) {
	log.Printf("audit principal=%s action=%s decision=%s", a.Principal, a.Action, a.Decision)
}
