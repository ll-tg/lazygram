package security

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestLuaPolicyHookTimeout(t *testing.T) {
	manager := NewLuaPolicyManager()
	manager.Timeout = 40 * time.Millisecond
	defer manager.Close()
	if err := manager.Reload(context.Background(), []byte(`function before_update(update) while true do end end`)); err != nil {
		t.Fatalf("load non-terminating hook: %v", err)
	}

	started := time.Now()
	_, err := manager.Middleware(context.Background(), []byte(`{}`))
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("expected non-terminating hook to time out")
	}
	if elapsed > time.Second {
		t.Fatalf("hook exceeded timeout by too much: elapsed %s", elapsed)
	}
}

func TestLuaPolicyHookHonorsEarlierCallerDeadline(t *testing.T) {
	manager := NewLuaPolicyManager()
	manager.Timeout = time.Second
	defer manager.Close()
	if err := manager.Reload(context.Background(), []byte(`function before_update(update) while true do end end`)); err != nil {
		t.Fatalf("load non-terminating hook: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, err := manager.Middleware(ctx, []byte(`{}`))
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("expected caller deadline to stop the hook")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("hook did not preserve the earlier caller deadline: elapsed %s", elapsed)
	}
}

func TestAuditLogRecordReturnsPersistenceError(t *testing.T) {
	path := filepath.Clean(t.TempDir()) // A directory cannot be opened as an append-only log file.
	log := &AuditLog{Path: path}
	if err := log.Record("principal", "action", "allowed"); err == nil {
		t.Fatal("expected writing an audit log to a directory path to fail")
	}
	if entries := log.Snapshot(); len(entries) != 1 {
		t.Fatalf("in-memory audit entry should still be recorded after persistence failure, got %d entries", len(entries))
	}
}

func TestACLCheckFailsClosedWhenAuditPersistenceFails(t *testing.T) {
	acl := NewACL()
	acl.Grant("principal", "send")
	acl.Audit = &AuditLog{Path: filepath.Clean(t.TempDir())}
	if allowed, err := acl.CheckWithError("principal", "send"); err == nil || allowed {
		t.Fatalf("CheckWithError() = %v, %v; want denied with persistence error", allowed, err)
	}
	if acl.Check("principal", "send") {
		t.Fatal("Check() allowed a request when durable audit persistence failed")
	}
}

func TestACLRecordsLuaDenialAsBlocked(t *testing.T) {
	manager := NewLuaPolicyManager()
	defer manager.Close()
	if err := manager.Reload(context.Background(), []byte(`function authorize(input) return false end`)); err != nil {
		t.Fatalf("load denying policy: %v", err)
	}
	acl := NewACL()
	acl.Grant("principal", "send")
	acl.Lua = manager
	allowed, err := acl.CheckWithPayloadError(context.Background(), "principal", "send", []byte(`{}`))
	if err != nil || allowed {
		t.Fatalf("CheckWithPayloadError() = %v, %v; want denied without error", allowed, err)
	}
	entries := acl.Audit.Snapshot()
	if len(entries) != 1 || entries[0].Decision != "blocked" {
		t.Fatalf("audit entries = %#v; want one blocked decision", entries)
	}
}
