package infra

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ll-tg/lazygram/lazygram/api"
	"github.com/ll-tg/lazygram/lazygram/security"
)

func TestLeaseCoordinatorPreservesLongNodeID(t *testing.T) {
	path := t.TempDir() + "/lease"
	nodeID := strings.Repeat("node-", 12)
	owner := &LeaseCoordinator{NodeID: nodeID, LeasePath: path, TTL: time.Minute}
	acquired, err := owner.Acquire(time.Now())
	if err != nil || !acquired {
		t.Fatalf("Acquire() = %v, %v", acquired, err)
	}
	acquired, err = owner.Renew(time.Now())
	if err != nil || !acquired {
		t.Fatalf("Renew() for same long NodeID = %v, %v", acquired, err)
	}
	other := &LeaseCoordinator{NodeID: "another-node", LeasePath: path, TTL: time.Minute}
	acquired, err = other.Acquire(time.Now())
	if err != nil || acquired {
		t.Fatalf("other node Acquire() = %v, %v; expected active lease conflict", acquired, err)
	}
	if err := owner.Release(); err != nil {
		t.Fatalf("Release() = %v", err)
	}
}

func TestDurableQueueRequiresOpenBeforeAdmissionAndReadiness(t *testing.T) {
	queue := &Queue{SpoolPath: t.TempDir() + "/queue.spool"}
	if queue.Ready() {
		t.Fatal("durable queue is ready before Open")
	}
	if queue.Push(Update{ID: 1, Kind: "test"}) {
		t.Fatal("durable queue accepted an update before Open")
	}
	if err := queue.Open(); err != nil {
		t.Fatalf("Open() = %v", err)
	}
	if !queue.Ready() {
		t.Fatal("opened durable queue is not ready")
	}
	if !queue.Push(Update{ID: 1, Kind: "test"}) {
		t.Fatal("opened durable queue rejected an update")
	}
	blocker := t.TempDir() + "/not-a-directory"
	if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	failed := &Queue{SpoolPath: blocker + "/queue.spool"}
	if err := failed.Open(); err == nil {
		t.Fatal("Open() unexpectedly succeeded beneath a regular file")
	}
	if failed.Ready() {
		t.Fatal("durable queue reported ready after Open failed")
	}
}

func TestDurableQueueAckFailureRetainsInflightUpdate(t *testing.T) {
	root := t.TempDir()
	spoolDir := root + "/spool"
	if err := os.Mkdir(spoolDir, 0o700); err != nil {
		t.Fatal(err)
	}
	spoolPath := spoolDir + "/queue.spool"
	queue := &Queue{SpoolPath: spoolPath}
	if err := queue.Open(); err != nil {
		t.Fatalf("Open() = %v", err)
	}
	if !queue.Push(Update{ID: 8, Kind: "test", Payload: []byte("payload")}) {
		t.Fatal("queue rejected update")
	}
	update, ok := queue.Pop()
	if !ok {
		t.Fatal("queue did not return update")
	}
	backupDir := spoolDir + ".saved"
	if err := os.Rename(spoolDir, backupDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(spoolDir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := queue.Ack(update.ID); err == nil {
		t.Fatal("ACK unexpectedly succeeded while the spool directory was unavailable")
	}
	if stats := queue.Stats(); stats.Inflight != 1 {
		t.Fatalf("inflight update lost after failed ACK: %#v", stats)
	}
	if err := os.Remove(spoolDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(backupDir, spoolDir); err != nil {
		t.Fatal(err)
	}
	if err := queue.Ack(update.ID); err != nil {
		t.Fatalf("retry ACK after restoring spool directory: %v", err)
	}
	reopened := &Queue{SpoolPath: spoolPath}
	if err := reopened.Open(); err != nil {
		t.Fatalf("reopen acknowledged queue: %v", err)
	}
	if stats := reopened.Stats(); stats.Depth != 0 || stats.Inflight != 0 {
		t.Fatalf("acknowledged update returned after restart: %#v", stats)
	}
}

func testTelegramClient(server *httptest.Server) *api.Client {
	client := &api.Client{Token: "test-token", HTTP: server.Client(), BaseURL: server.URL}
	client.Rate.Interval = 0
	return client
}

func newPolicy(t *testing.T, source string) *security.LuaPolicyManager {
	t.Helper()
	manager := security.NewLuaPolicyManager()
	if err := manager.Reload(context.Background(), []byte(source)); err != nil {
		t.Fatalf("load policy: %v", err)
	}
	t.Cleanup(manager.Close)
	return manager
}

func waitFor(t *testing.T, timeout time.Duration, predicate func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if predicate() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(message)
}

func TestPollerPolicyDenialAdvancesAndPersistsOffset(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":41,"message":{"text":"denied"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	defer server.Close()
	offsetPath := t.TempDir() + "/offset"
	queue := &Queue{SpoolPath: t.TempDir() + "/queue.spool"}
	if err := queue.Open(); err != nil {
		t.Fatalf("Open() = %v", err)
	}
	poller := &Poller{Config: PollerConfig{
		Client: testTelegramClient(server), Queue: queue, Offset: OffsetStore{Path: offsetPath},
		Policy:     newPolicy(t, `function authorize(input) return false end`),
		BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, Timeout: time.Second,
	}}
	if err := poller.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer poller.Stop()
	waitFor(t, 2*time.Second, func() bool {
		offset, err := (OffsetStore{Path: offsetPath}).Load()
		return err == nil && offset == 42
	}, "policy-denied update did not advance the persisted offset")
	if queue.Stats().Depth != 0 {
		t.Fatalf("policy-denied update was enqueued; depth=%d", queue.Stats().Depth)
	}
}

func TestPollerPersistsMemoryQueueOffsetForPolicyDroppedUpdate(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":71,"message":{"text":"denied"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	defer server.Close()
	offsetPath := t.TempDir() + "/offset"
	queue := &Queue{}
	poller := &Poller{Config: PollerConfig{
		Client: testTelegramClient(server), Queue: queue, Offset: OffsetStore{Path: offsetPath},
		Policy:     newPolicy(t, `function authorize(input) return false end`),
		BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, Timeout: time.Second,
	}}
	if err := poller.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer poller.Stop()
	waitFor(t, 2*time.Second, func() bool {
		offset, err := (OffsetStore{Path: offsetPath}).Load()
		return err == nil && offset == 72
	}, "memory-only policy-dropped update did not persist its safe offset")
	if stats := queue.Stats(); stats.Depth != 0 || stats.Inflight != 0 {
		t.Fatalf("policy-dropped update changed queue state: %#v", stats)
	}
}

func TestPollerRejectsTransformThatChangesUpdateID(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":51,"message":{"text":"x"}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
	}))
	defer server.Close()
	offsetPath := t.TempDir() + "/offset"
	queue := &Queue{SpoolPath: t.TempDir() + "/queue.spool"}
	if err := queue.Open(); err != nil {
		t.Fatalf("Open() = %v", err)
	}
	policy := newPolicy(t, `function transform(input) input.update_id = input.update_id + 100 return input end`)
	poller := &Poller{Config: PollerConfig{
		Client: testTelegramClient(server), Queue: queue, Offset: OffsetStore{Path: offsetPath},
		Policy:     policy,
		BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, Timeout: time.Second,
	}}
	if err := poller.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer poller.Stop()
	waitFor(t, 2*time.Second, func() bool {
		offset, err := (OffsetStore{Path: offsetPath}).Load()
		return err == nil && offset == 52
	}, "update-ID-changing transform did not advance the original update offset")
	if queue.Stats().Depth != 0 {
		t.Fatalf("update-ID-changing transform was enqueued; depth=%d", queue.Stats().Depth)
	}
	request := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"update_id":51,"message":{"text":"x"}}`))
	request.Header.Set("X-Telegram-Bot-Api-Secret-Token", "secret")
	recorder := httptest.NewRecorder()
	(&Webhook{Queue: queue, Secret: "secret", Policy: policy}).Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("webhook status for changed update_id=%d; want %d", recorder.Code, http.StatusBadRequest)
	}
}

func TestPollerDoesNotPersistOffsetForMemoryOnlyQueue(t *testing.T) {
	secondOffset := make(chan string, 1)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"ok":true,"result":[{"update_id":61,"message":{"text":"accepted"}},{"update_id":62,"message":{"text":"denied"}}]}`))
			return
		}
		select {
		case secondOffset <- r.URL.Query().Get("offset"):
		default:
		}
		<-r.Context().Done()
	}))
	defer server.Close()
	offsetPath := t.TempDir() + "/offset"
	queue := &Queue{}
	poller := &Poller{Config: PollerConfig{
		Client: testTelegramClient(server), Queue: queue, Offset: OffsetStore{Path: offsetPath},
		Policy:     newPolicy(t, `function authorize(input) return input.update.update_id ~= 62 end`),
		BackoffMin: time.Millisecond, BackoffMax: 5 * time.Millisecond, Timeout: time.Second,
	}}
	if err := poller.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer poller.Stop()
	select {
	case offset := <-secondOffset:
		if offset != "63" {
			t.Fatalf("next request offset=%q; want 63", offset)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("poller did not request the next offset")
	}
	if stats := queue.Stats(); stats.Depth != 1 {
		t.Fatalf("memory queue depth=%d; want 1", stats.Depth)
	}
	if offset, err := (OffsetStore{Path: offsetPath}).Load(); err != nil || offset != 0 {
		t.Fatalf("persisted offset=%d, err=%v; memory-only admission must not checkpoint", offset, err)
	}
}

func TestWorkerPoolDuplicateStartKeepsCancellation(t *testing.T) {
	queue := &Queue{}
	started := make(chan struct{}, 2)
	done := make(chan struct{}, 2)
	pool := &WorkerPool{Queue: queue, Workers: 1, Handler: func(ctx context.Context, _ Update) error {
		started <- struct{}{}
		<-ctx.Done()
		done <- struct{}{}
		return ctx.Err()
	}}
	pool.Start(context.Background())
	pool.Start(context.Background())
	queue.Push(Update{ID: 1})
	queue.Push(Update{ID: 2})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	select {
	case <-started:
		t.Fatal("duplicate Start launched a second worker set")
	case <-time.After(40 * time.Millisecond):
	}
	pool.Stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("worker did not observe cancellation")
	}
}

func TestWorkerPoolPostAckHookRunsAfterQueueAck(t *testing.T) {
	queue := &Queue{}
	if !queue.Push(Update{ID: 77, Kind: "test"}) {
		t.Fatal("queue rejected test update")
	}
	acked := make(chan bool, 1)
	pool := &WorkerPool{
		Queue: queue, Workers: 1,
		Handler: func(context.Context, Update) error { return nil },
		OnAck: func(Update) error {
			acked <- queue.Stats().Inflight == 0
			return nil
		},
	}
	pool.Start(context.Background())
	defer pool.Stop()
	select {
	case afterAck := <-acked:
		if !afterAck {
			t.Fatal("post-ACK hook ran while the update was still inflight")
		}
	case <-time.After(time.Second):
		t.Fatal("post-ACK hook did not run")
	}
}

func TestWorkerPoolPostAckHookRunsAfterDeadLetterAck(t *testing.T) {
	queue := &Queue{}
	if !queue.Push(Update{ID: 78, Kind: "test"}) {
		t.Fatal("queue rejected test update")
	}
	acked := make(chan bool, 1)
	pool := &WorkerPool{
		Queue: queue, Workers: 1, MaxRetries: 1, RetryBase: time.Millisecond,
		DeadLetters: &DeadLetterQueue{Path: t.TempDir() + "/deadletters"},
		Handler:     func(context.Context, Update) error { return errors.New("permanent handler failure") },
		OnAck: func(Update) error {
			acked <- queue.Stats().Inflight == 0
			return nil
		},
	}
	pool.Start(context.Background())
	defer pool.Stop()
	select {
	case afterAck := <-acked:
		if !afterAck {
			t.Fatal("post-ACK hook ran while dead-lettered update was still inflight")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("post-ACK hook did not run after dead-letter ACK")
	}
}

func TestSchedulerDuplicateStartKeepsCancellation(t *testing.T) {
	started := make(chan struct{}, 2)
	done := make(chan struct{}, 2)
	scheduler := &Scheduler{}
	scheduler.Add(ScheduledTask{Every: 5 * time.Millisecond, Run: func(ctx context.Context) error {
		started <- struct{}{}
		<-ctx.Done()
		done <- struct{}{}
		return ctx.Err()
	}})
	scheduler.Start(context.Background())
	scheduler.Start(context.Background())
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("scheduled task did not start")
	}
	select {
	case <-started:
		t.Fatal("duplicate Start launched a second scheduler set")
	case <-time.After(40 * time.Millisecond):
	}
	scheduler.Stop()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduled task did not observe cancellation")
	}
}

func TestClusterFailoverRetainsOriginalRoutingKey(t *testing.T) {
	cluster := NewCluster()
	cluster.Upsert(Node{ID: "dead", Healthy: true})
	cluster.Upsert(Node{ID: "live-a", Healthy: true})
	cluster.Upsert(Node{ID: "live-b", Healthy: true})
	key := ""
	for i := 0; i < 10000; i++ {
		candidate := fmt.Sprintf("routing-key-%d", i)
		owner, ok := cluster.Owner(candidate)
		kindOwner, kindOK := cluster.Owner("route-kind")
		if ok && owner.ID == "dead" && kindOK && kindOwner.ID != "dead" {
			key = candidate
			break
		}
	}
	if key == "" {
		t.Fatal("could not find deterministic routing-key test case")
	}
	runtime := NewClusterRuntime(cluster)
	if node, ok := runtime.Enqueue(key, Update{ID: 1, Kind: "route-kind"}); !ok || node.ID != "dead" {
		t.Fatalf("Enqueue() = %q, %v; want dead node", node.ID, ok)
	}
	cluster.Remove("dead")
	expected, ok := cluster.Owner(key)
	if !ok {
		t.Fatal("no healthy failover owner")
	}
	if moved := runtime.Failover("dead"); moved != 1 {
		t.Fatalf("Failover() moved %d updates; want 1", moved)
	}
	items := runtime.Drain(expected.ID, 1)
	if len(items) != 1 || items[0].RoutingKey != key {
		t.Fatalf("update did not move to original routing-key owner: %#v", items)
	}
}

func TestPollerRetriesWebhookClearWithBackoff(t *testing.T) {
	firstAttempt := make(chan time.Time, 1)
	secondAttempt := make(chan time.Time, 1)
	var deletes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/deleteWebhook"):
			n := deletes.Add(1)
			if n == 1 {
				firstAttempt <- time.Now()
				_, _ = w.Write([]byte(`{"ok":false,"error_code":500,"description":"temporary"}`))
				return
			}
			if n == 2 {
				secondAttempt <- time.Now()
			}
			_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
		case strings.HasSuffix(r.URL.Path, "/getUpdates"):
			_, _ = w.Write([]byte(`{"ok":true,"result":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	poller := &Poller{Config: PollerConfig{
		Client: testTelegramClient(server), Queue: &Queue{}, ClearWebhook: true,
		BackoffMin: 40 * time.Millisecond, BackoffMax: 40 * time.Millisecond, Timeout: time.Second,
	}}
	if err := poller.Start(context.Background()); err != nil {
		t.Fatalf("Start() = %v", err)
	}
	defer poller.Stop()
	var first, second time.Time
	select {
	case first = <-firstAttempt:
	case <-time.After(time.Second):
		t.Fatal("first deleteWebhook attempt did not occur")
	}
	select {
	case second = <-secondAttempt:
	case <-time.After(time.Second):
		t.Fatal("deleteWebhook was not retried")
	}
	if delay := second.Sub(first); delay < 30*time.Millisecond {
		t.Fatalf("deleteWebhook retry delay=%v; expected backoff", delay)
	}
}
