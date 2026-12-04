package infra

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

func TestDecodeTelegramEventBuildsInlineQueryContext(t *testing.T) {
	payload := []byte(`{"update_id":44,"inline_query":{"id":"inline-9","from":{"id":77},"query":"cats"}}`)
	chatID, text, callbackID, kind, context, err := decodeTelegramEvent(payload)
	if err != nil {
		t.Fatal(err)
	}
	if chatID != 0 || text != "cats" || callbackID != "" || kind != "inline_query" {
		t.Fatalf("decoded event = (%d, %q, %q, %q)", chatID, text, callbackID, kind)
	}
	for key, want := range map[string]string{
		"update_id":       "44",
		"event_id":        "inline-9",
		"inline_query_id": "inline-9",
		"user_id":         "77",
		"query":           "cats",
		"text":            "cats",
	} {
		if got := context[key]; got != want {
			t.Errorf("context[%q] = %q, want %q", key, got, want)
		}
	}
}

func TestDecodeTelegramEventBuildsCallbackContext(t *testing.T) {
	payload := []byte(`{"update_id":45,"callback_query":{"id":"callback-3","from":{"id":77},"data":"approve","message":{"message_id":12,"chat":{"id":-99},"text":"old"}}}`)
	chatID, text, callbackID, kind, context, err := decodeTelegramEvent(payload)
	if err != nil {
		t.Fatal(err)
	}
	if chatID != -99 || text != "approve" || callbackID != "callback-3" || kind != "callback_query" {
		t.Fatalf("decoded event = (%d, %q, %q, %q)", chatID, text, callbackID, kind)
	}
	for key, want := range map[string]string{
		"update_id":         "45",
		"callback_query_id": "callback-3",
		"chat_id":           "-99",
		"message_id":        "12",
		"user_id":           "77",
		"data":              "approve",
	} {
		if got := context[key]; got != want {
			t.Errorf("context[%q] = %q, want %q", key, got, want)
		}
	}
}

func TestDecodeAPIActionBatch(t *testing.T) {
	first := hex.EncodeToString([]byte("@api|sendMessage|text=4869"))
	second := hex.EncodeToString([]byte("@api|sendPhoto|photo=75726c"))
	actions, recognized, err := DecodeAPIActionBatch("@batch|" + first + "|" + second)
	if err != nil || !recognized || len(actions) != 2 {
		t.Fatalf("DecodeAPIActionBatch() = (%v, %v, %v)", actions, recognized, err)
	}
	if actions[0].Method != "sendMessage" || actions[0].Params["text"] != "Hi" || actions[1].Method != "sendPhoto" {
		t.Fatalf("decoded batch = %#v", actions)
	}
	if _, _, err := DecodeAPIActionBatch("@batch|not-hex|abcd"); err == nil {
		t.Fatal("expected malformed batch error")
	}
}

func TestDecodeChannelSetupAction(t *testing.T) {
	encode := func(value string) string { return hex.EncodeToString([]byte(value)) }
	value := "@channel_setup|channel=" + encode("@mychannel") + "|success=" + encode("ok") + "|error=" + encode("failed")
	action, recognized, err := DecodeChannelSetupAction(value)
	if err != nil || !recognized {
		t.Fatalf("DecodeChannelSetupAction() = (%#v, %v, %v)", action, recognized, err)
	}
	if action.Channel != "@mychannel" || action.Success != "ok" || action.Error != "failed" {
		t.Fatalf("decoded channel setup = %#v", action)
	}
	if _, _, err := DecodeChannelSetupAction("@channel_setup|channel=not-hex|success=6f6b|error=6661696c6564"); err == nil {
		t.Fatal("expected malformed channel setup error")
	}
}

func TestSourceRunnerHelperProcess(t *testing.T) {
	if os.Getenv("LAZYGRAM_SOURCE_RUNNER_HELPER") != "1" {
		return
	}
	addr := os.Getenv("LAZYGRAM_SOURCE_RUNNER_ADDR")
	certFile := os.Getenv("LAZYGRAM_SOURCE_RUNNER_CERT")
	keyFile := os.Getenv("LAZYGRAM_SOURCE_RUNNER_KEY")
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
	})))
	if err := server.Serve(listener); err != nil {
		t.Fatal(err)
	}
}

func TestSourceRunnerReloadFailureRestoresPreviousProcess(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.lz")
	if err := os.WriteFile(sourcePath, []byte("working source"), 0o600); err != nil {
		t.Fatal(err)
	}
	certPath, keyPath, caPath := writeRunnerTestCertificates(t, dir)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()

	command := filepath.Join(dir, "runner")
	script := `#!/bin/sh
source="$1"
if grep -q 'broken reload source' "$source"; then exit 17; fi
shift
while [ "$#" -gt 0 ]; do
  case "$1" in
    --listen) addr="$2"; shift 2 ;;
    --cert) cert="$2"; shift 2 ;;
    --key) key="$2"; shift 2 ;;
    --native-max-output-bytes) [ "$2" = "4096" ] || exit 18; shift 2 ;;
    *) shift ;;
  esac
done
LAZYGRAM_SOURCE_RUNNER_HELPER=1 \
LAZYGRAM_SOURCE_RUNNER_ADDR="$addr" \
LAZYGRAM_SOURCE_RUNNER_CERT="$cert" \
LAZYGRAM_SOURCE_RUNNER_KEY="$key" \
exec "$LAZYGRAM_TEST_BINARY" -test.run='^TestSourceRunnerHelperProcess$'
`
	if err := os.WriteFile(command, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	testBinary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LAZYGRAM_TEST_BINARY", testBinary)
	runner := &SourceRunner{
		Command: command, Source: sourcePath, Addr: addr,
		Cert: certPath, Key: keyPath, CA: caPath,
		MaxOutputBytes: 4096,
	}
	var snapshotPath string
	t.Cleanup(func() {
		if err := runner.Close(); err != nil {
			t.Errorf("close runner: %v", err)
		}
		if snapshotPath != "" {
			if _, err := os.Stat(snapshotPath); !os.IsNotExist(err) {
				t.Errorf("source snapshot still exists after Close: stat error=%v", err)
			}
		}
	})
	if err := runner.Start(context.Background()); err != nil {
		t.Fatalf("start baseline runner: %v", err)
	}
	if !runner.Ready() {
		t.Fatal("baseline runner is not ready")
	}
	runner.mu.Lock()
	snapshotPath = runner.runtimeSource
	runner.mu.Unlock()
	if snapshotPath == "" || filepath.Dir(snapshotPath) == filepath.Dir(sourcePath) {
		t.Fatalf("source snapshot %q must be outside the source directory %q", snapshotPath, filepath.Dir(sourcePath))
	}

	if err := os.WriteFile(sourcePath, []byte("broken reload source"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = runner.Reload([]byte("broken reload source"))
	if err == nil {
		t.Fatal("expected reload failure")
	}
	if !runner.Ready() {
		t.Fatal("runner is not ready after failed reload; previous process was not restored")
	}
	runner.mu.Lock()
	previousSourcePath := runner.runtimeSource
	runner.mu.Unlock()
	if previousSourcePath == "" {
		t.Fatal("runner lost its preserved source snapshot")
	}
	previousSource, err := os.ReadFile(previousSourcePath)
	if err != nil {
		t.Fatalf("read restored source snapshot: %v", err)
	}
	if string(previousSource) != "working source" {
		t.Fatalf("restored source = %q, want original working source", previousSource)
	}
}

func writeRunnerTestCertificates(t *testing.T, dir string) (certPath, keyPath, caPath string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		DNSNames:              []string{"localhost"},
		NotBefore:             time.Now().Add(-time.Minute),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = filepath.Join(dir, "runner.crt")
	keyPath = filepath.Join(dir, "runner.key")
	caPath = filepath.Join(dir, "runner-ca.crt")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	for path, content := range map[string][]byte{certPath: certPEM, keyPath: keyPEM, caPath: certPEM} {
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return certPath, keyPath, caPath
}

type fakeReloadRunner struct {
	sourcePath    string
	version       string
	ready         bool
	failCandidate bool
	failRollback  bool
}

func (r *fakeReloadRunner) Start(context.Context) error {
	source, err := os.ReadFile(r.sourcePath)
	if err != nil {
		return err
	}
	r.version, r.ready = string(source), true
	return nil
}
func (r *fakeReloadRunner) Stop() error  { r.ready = false; return nil }
func (r *fakeReloadRunner) Close() error { return r.Stop() }
func (r *fakeReloadRunner) Ready() bool  { return r.ready }
func (r *fakeReloadRunner) HandleReply(context.Context, Update) (string, int64, string, map[string]string, error) {
	return "", 0, "", nil, nil
}
func (r *fakeReloadRunner) Reload(source []byte) error {
	value := string(source)
	if value == "candidate" && r.failCandidate {
		return context.DeadlineExceeded
	}
	if value == "baseline" && r.failRollback && r.version == "candidate" {
		return context.Canceled
	}
	r.version = value
	return nil
}

func TestSourceRunnerPoolReloadFailureRollsBackEarlierSlots(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.lz")
	if err := os.WriteFile(sourcePath, []byte("baseline"), 0o600); err != nil {
		t.Fatal(err)
	}
	var runners []*fakeReloadRunner
	pool := &SourceRunnerPool{
		Source: sourcePath, Addr: "127.0.0.1:24000", Count: 3,
		factory: func(cfg *SourceRunner) sourceRunnerBackend {
			runner := &fakeReloadRunner{sourcePath: cfg.Source}
			runners = append(runners, runner)
			return runner
		},
	}
	if err := pool.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Stop() })
	runners[2].failCandidate = true

	if err := pool.Reload([]byte("candidate")); err == nil {
		t.Fatal("expected later-slot reload failure")
	}
	for i, runner := range runners {
		if runner.version != "baseline" {
			t.Errorf("runner %d source = %q, want baseline after rollback", i, runner.version)
		}
	}
}

func TestSourceRunnerPoolRollbackFailureStopsEntireFleet(t *testing.T) {
	dir := t.TempDir()
	sourcePath := filepath.Join(dir, "source.lz")
	if err := os.WriteFile(sourcePath, []byte("baseline"), 0o600); err != nil {
		t.Fatal(err)
	}
	var runners []*fakeReloadRunner
	pool := &SourceRunnerPool{
		Source: sourcePath, Addr: "127.0.0.1:24100", Count: 2,
		factory: func(cfg *SourceRunner) sourceRunnerBackend {
			runner := &fakeReloadRunner{sourcePath: cfg.Source}
			runners = append(runners, runner)
			return runner
		},
	}
	if err := pool.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Stop() })
	runners[0].failRollback = true
	runners[1].failCandidate = true

	if err := pool.Reload([]byte("candidate")); err == nil {
		t.Fatal("expected reload and rollback failure")
	}
	for i, runner := range runners {
		if runner.Ready() {
			t.Errorf("runner %d remained ready after rollback failure", i)
		}
	}
}
