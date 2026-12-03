package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func systemdInstall(args []string) error {
	prefix := firstPositional(args, "/opt/lazygram")
	if prefix == "" {
		return errors.New("systemd-install prefix must not be empty")
	}
	if !filepath.IsAbs(prefix) || strings.ContainsAny(prefix, "\r\n\t $") {
		return errors.New("systemd-install prefix must be an absolute path without whitespace or newlines")
	}
	prefix = filepath.Clean(prefix)
	if isDryRun(args) {
		fmt.Printf("systemd install: prefix=%s user=%s (dry-run)\n", prefix, envOr("LAZYGRAM_USER", "lazygram"))
		return nil
	}
	if os.Geteuid() != 0 {
		return errors.New("systemd-install must run as root")
	}
	serviceUser := envOr("LAZYGRAM_USER", "lazygram")
	if _, err := user.Lookup(serviceUser); err != nil {
		if err := commandRunner(context.Background(), "", nil, "useradd", "--system", "--home-dir", prefix, "--shell", "/usr/sbin/nologin", serviceUser); err != nil {
			return fmt.Errorf("create service user: %w", err)
		}
	}
	for _, dir := range []string{"/var/lib/lazygram", "/var/log/lazygram"} {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return fmt.Errorf("create %s: %w", dir, err)
		}
		if err := chownUser(dir, serviceUser, serviceUser); err != nil {
			return err
		}
	}
	if err := os.MkdirAll("/etc/lazygram", 0o750); err != nil {
		return fmt.Errorf("create /etc/lazygram: %w", err)
	}
	if err := os.Chmod("/etc/lazygram", 0o750); err != nil {
		return err
	}
	if err := chownUser("/etc/lazygram", "root", serviceUser); err != nil {
		return err
	}
	root, err := repoRoot()
	if err != nil {
		return err
	}
	unit, err := os.ReadFile(filepath.Join(root, "deploy/systemd/lazygram.service"))
	if err != nil {
		return fmt.Errorf("read systemd unit: %w", err)
	}
	unit = bytes.ReplaceAll(unit, []byte("/opt/lazygram"), []byte(prefix))
	if err := os.WriteFile("/etc/systemd/system/lazygram.service", unit, 0o644); err != nil {
		return fmt.Errorf("write systemd unit: %w", err)
	}
	if err := os.Chmod("/etc/systemd/system/lazygram.service", 0o644); err != nil {
		return err
	}
	if _, err := os.Stat("/etc/lazygram/bot.env"); errors.Is(err, fs.ErrNotExist) {
		if err := copyFile(filepath.Join(root, "deploy/systemd/lazygram.env.example"), "/etc/lazygram/bot.env", 0o640); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if _, err := os.Stat("/etc/lazygram/config.toml"); errors.Is(err, fs.ErrNotExist) {
		if err := copyFile(filepath.Join(root, "configs/config.toml.example"), "/etc/lazygram/config.toml", 0o640); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	for _, path := range []string{"/etc/lazygram/bot.env", "/etc/lazygram/config.toml"} {
		if err := os.Chmod(path, 0o640); err != nil {
			return err
		}
		if err := chownUser(path, "root", serviceUser); err != nil {
			return err
		}
	}
	fmt.Fprintln(os.Stderr, "edit /etc/lazygram/config.toml and /etc/lazygram/bot.env before starting lazygram")
	if err := commandRunner(context.Background(), "", nil, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	fmt.Printf("install binaries into %s/bin, then run: systemctl enable --now lazygram.service\n", prefix)
	return nil
}

func systemdRollingDeploy(args []string) error {
	binary := firstPositional(args, "")
	if binary == "" {
		return errors.New("systemd-rolling-deploy requires /path/to/new/lazygramd")
	}
	if _, err := os.Stat(binary); err != nil {
		return fmt.Errorf("new binary: %w", err)
	}
	unit := envOr("LAZYGRAM_UNIT", "lazygram.service")
	healthURL := envOr("LAZYGRAM_HEALTH_URL", "https://127.0.0.1:8080/readyz")
	backup := envOr("LAZYGRAM_BACKUP", "/var/lib/lazygram/lazygramd.previous")
	target := envOr("LAZYGRAM_TARGET", "/opt/lazygram/bin/lazygramd")
	timeout, err := envDurationSeconds("LAZYGRAM_ROLLING_TIMEOUT", 60)
	if err != nil {
		return err
	}
	if isDryRun(args) {
		fmt.Printf("systemd rolling deploy: binary=%s target=%s unit=%s timeout=%s (dry-run)\n", binary, target, unit, timeout)
		return nil
	}
	ctx, stop := signalContext()
	defer stop()
	tmp := target + ".new"
	if err := copyFile(binary, tmp, 0o755); err != nil {
		return err
	}
	defer os.Remove(tmp)
	if _, err := os.Stat(target); err == nil {
		if err := copyFile(target, backup, 0o755); err != nil {
			return fmt.Errorf("backup current binary: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(tmp, target); err != nil {
		return fmt.Errorf("install new binary: %w", err)
	}
	if err := commandRunner(ctx, "", nil, "systemctl", "daemon-reload"); err != nil {
		return err
	}
	if err := commandRunner(ctx, "", nil, "systemctl", "restart", unit); err != nil {
		return rollbackBinary(ctx, unit, target, backup, fmt.Errorf("new deployment failed to start: %w", err))
	}
	if err := waitForHealth(ctx, healthURL, envOr("LAZYGRAM_CURL_CA", ""), timeout); err != nil {
		return rollbackBinary(ctx, unit, target, backup, fmt.Errorf("readiness failed: %w", err))
	}
	fmt.Printf("rolling deployment ready: %s\n", unit)
	return nil
}

func systemdTLSRenew(args []string) error {
	if len(positionalArgs(args)) < 2 {
		return errors.New("systemd-tls-renew requires /path/to/fullchain.pem /path/to/privkey.pem")
	}
	certSrc, keySrc := positionalArgs(args)[0], positionalArgs(args)[1]
	for _, path := range []string{certSrc, keySrc} {
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("TLS input %s: %w", path, err)
		}
	}
	certDst := envOr("LAZYGRAM_CERT", "/etc/lazygram/tls/server.crt")
	keyDst := envOr("LAZYGRAM_KEY", "/etc/lazygram/tls/server.key")
	unit := envOr("LAZYGRAM_UNIT", "lazygram.service")
	owner, group := envOr("LAZYGRAM_TLS_OWNER", "lazygram"), envOr("LAZYGRAM_TLS_GROUP", "lazygram")
	healthURL := envOr("LAZYGRAM_TLS_HEALTH_URL", "https://127.0.0.1:8080/readyz")
	minValid, err := envDurationSeconds("LAZYGRAM_MIN_CERT_SECONDS", 604800)
	if err != nil {
		return err
	}
	if isDryRun(args) {
		fmt.Printf("systemd TLS renew: cert=%s key=%s unit=%s min-valid=%s (dry-run)\n", certSrc, keySrc, unit, minValid)
		return nil
	}
	if os.Geteuid() != 0 {
		return errors.New("systemd-tls-renew must run as root")
	}
	ctx, stop := signalContext()
	defer stop()
	if !filepath.IsAbs(certDst) || !filepath.IsAbs(keyDst) || filepath.Clean(certDst) == filepath.Clean(keyDst) {
		return errors.New("TLS certificate and key destinations must be distinct absolute paths")
	}
	certStageDir, err := makeTLSStageDir(filepath.Dir(certDst), group)
	if err != nil {
		return err
	}
	defer os.RemoveAll(certStageDir)
	keyStageDir := certStageDir
	if filepath.Clean(filepath.Dir(keyDst)) != filepath.Clean(filepath.Dir(certDst)) {
		keyStageDir, err = makeTLSStageDir(filepath.Dir(keyDst), group)
		if err != nil {
			return err
		}
		defer os.RemoveAll(keyStageDir)
	}
	certNew, keyNew := filepath.Join(certStageDir, "server.crt.new"), filepath.Join(keyStageDir, "server.key.new")
	certOld, keyOld := certDst+".old", keyDst+".old"
	if err := createTLSStageFile(certNew, certSrc, 0o640); err != nil {
		return err
	}
	if err := createTLSStageFile(keyNew, keySrc, 0o640); err != nil {
		return err
	}
	if err := chownUser(certNew, owner, group); err != nil {
		return err
	}
	if err := chownUser(keyNew, owner, group); err != nil {
		return err
	}
	if err := commandRunner(ctx, "", nil, "openssl", "x509", "-in", certNew, "-checkend", strconv.FormatInt(int64(minValid/time.Second), 10), "-noout"); err != nil {
		return fmt.Errorf("certificate validity: %w", err)
	}
	if err := commandRunner(ctx, "", nil, "openssl", "rsa", "-in", keyNew, "-check", "-noout"); err != nil {
		if err := commandRunner(ctx, "", nil, "openssl", "pkey", "-in", keyNew, "-check", "-noout"); err != nil {
			return fmt.Errorf("private key validation: %w", err)
		}
	}
	certPub, err := publicKeyDigest(ctx, "x509", certNew, "-pubkey", "-noout")
	if err != nil {
		return err
	}
	keyPub, err := publicKeyDigest(ctx, "pkey", keyNew, "-pubout")
	if err != nil {
		return err
	}
	if certPub != keyPub {
		return errors.New("certificate and private key do not match")
	}
	_ = os.Remove(certOld)
	_ = os.Remove(keyOld)
	if _, err := os.Lstat(certDst); err == nil {
		if err := os.Link(certDst, certOld); err != nil {
			return fmt.Errorf("preserve current certificate: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if _, err := os.Lstat(keyDst); err == nil {
		if err := os.Link(keyDst, keyOld); err != nil {
			_ = os.Remove(certOld)
			return fmt.Errorf("preserve current private key: %w", err)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		_ = os.Remove(certOld)
		return err
	}
	if err := os.Rename(certNew, certDst); err != nil {
		restoreTLS(certDst, keyDst, certOld, keyOld)
		return err
	}
	if err := os.Rename(keyNew, keyDst); err != nil {
		restoreTLS(certDst, keyDst, certOld, keyOld)
		return err
	}
	if err := commandRunner(ctx, "", nil, "systemctl", "reload-or-restart", unit); err != nil || !healthCheck(ctx, healthURL) {
		restoreTLS(certDst, keyDst, certOld, keyOld)
		_ = commandRunner(ctx, "", nil, "systemctl", "restart", unit)
		if err != nil {
			return fmt.Errorf("TLS reload: %w", err)
		}
		return errors.New("TLS health check failed")
	}
	_ = os.Remove(certOld)
	_ = os.Remove(keyOld)
	fmt.Printf("TLS material installed and %s reloaded\n", unit)
	return nil
}

func makeTLSStageDir(dir, group string) (string, error) {
	if err := ensureRootControlledTLSDir(dir, group); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(dir, ".lazygram-tls-stage-")
	if err != nil {
		return "", fmt.Errorf("create TLS staging directory: %w", err)
	}
	if err := os.Chmod(stage, 0o700); err != nil {
		_ = os.RemoveAll(stage)
		return "", err
	}
	if err := chownUser(stage, "root", "root"); err != nil {
		_ = os.RemoveAll(stage)
		return "", err
	}
	return stage, nil
}

// ensureRootControlledTLSDir rejects symlinks and untrusted writable ancestors,
// then makes the destination directory root-owned and non-writable by the service.
func ensureRootControlledTLSDir(dir, group string) error {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	abs = filepath.Clean(abs)
	parts := strings.Split(strings.TrimPrefix(abs, string(filepath.Separator)), string(filepath.Separator))
	current := string(filepath.Separator)
	for i, part := range parts {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		last := i == len(parts)-1
		info, err := os.Lstat(current)
		if errors.Is(err, fs.ErrNotExist) {
			mode := fs.FileMode(0o755)
			if last {
				mode = 0o750
			}
			if err := os.Mkdir(current, mode); err != nil && !errors.Is(err, fs.ErrExist) {
				return fmt.Errorf("create TLS directory %s: %w", current, err)
			}
			info, err = os.Lstat(current)
		}
		if err != nil {
			return fmt.Errorf("inspect TLS directory %s: %w", current, err)
		}
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("TLS directory component %s is not a real directory", current)
		}
		if !last {
			if !isRootControlledDirectory(info) {
				return fmt.Errorf("TLS directory ancestor %s is not root-controlled", current)
			}
			continue
		}
		if err := os.Chmod(current, 0o750); err != nil {
			return fmt.Errorf("secure TLS directory %s: %w", current, err)
		}
		if err := chownUser(current, "root", group); err != nil {
			return err
		}
	}
	return nil
}

func isRootControlledDirectory(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == 0 && info.IsDir() && info.Mode().Perm()&0o022 == 0
}

func createTLSStageFile(dst, src string, mode fs.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create TLS staging file %s: %w", dst, err)
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(dst)
		}
	}()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("TLS staging path %s is not a regular file", dst)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write TLS staging file %s: %w", dst, err)
	}
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("set TLS staging permissions %s: %w", dst, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close TLS staging file %s: %w", dst, err)
	}
	ok = true
	return nil
}

func copyFile(src, dst string, mode fs.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, mode); err != nil {
		return fmt.Errorf("write %s: %w", dst, err)
	}
	return os.Chmod(dst, mode)
}
func chownUser(path, owner, group string) error {
	u, err := user.Lookup(owner)
	if err != nil {
		return fmt.Errorf("lookup owner %s: %w", owner, err)
	}
	g, err := user.LookupGroup(group)
	if err != nil {
		return fmt.Errorf("lookup group %s: %w", group, err)
	}
	uid, _ := strconv.Atoi(u.Uid)
	gid, _ := strconv.Atoi(g.Gid)
	if err := os.Chown(path, uid, gid); err != nil {
		return fmt.Errorf("chown %s: %w", path, err)
	}
	return nil
}
func rollbackBinary(ctx context.Context, unit, target, backup string, cause error) error {
	if _, err := os.Stat(backup); err == nil {
		if err := copyFile(backup, target, 0o755); err == nil {
			_ = commandRunner(ctx, "", nil, "systemctl", "restart", unit)
		}
	}
	return cause
}
func waitForHealth(ctx context.Context, url, ca string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if healthCheckWithCA(ctx, url, ca) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return errors.New("health endpoint did not become ready")
}
func healthCheck(ctx context.Context, url string) bool { return healthCheckWithCA(ctx, url, "") }
func healthCheckWithCA(ctx context.Context, url, ca string) bool {
	args := []string{"-fsS", "--max-time", "5"}
	if ca != "" {
		args = append(args, "--cacert", ca)
	}
	args = append(args, url)
	return commandRunner(ctx, "", nil, "curl", args...) == nil
}
func publicKeyDigest(ctx context.Context, kind, path string, args ...string) (string, error) {
	cmdArgs := append([]string{kind, "-in", path}, args...)
	out, _, err := runCaptured(ctx, "", nil, "openssl", cmdArgs...)
	if err != nil {
		return "", fmt.Errorf("read public key: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(bytes.TrimSpace(out))), nil
}
func restoreTLS(cert, key, certOld, keyOld string) {
	_ = os.Remove(cert)
	_ = os.Remove(key)
	if _, err := os.Lstat(certOld); err == nil {
		_ = os.Rename(certOld, cert)
	}
	if _, err := os.Lstat(keyOld); err == nil {
		_ = os.Rename(keyOld, key)
	}
}
func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
func envDurationSeconds(name string, fallback int) (time.Duration, error) {
	value := envOr(name, strconv.Itoa(fallback))
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return time.Duration(n) * time.Second, nil
}
func positionalArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, arg := range args {
		if arg != "--dry-run" && !strings.HasPrefix(arg, "--") {
			out = append(out, arg)
		}
	}
	return out
}
func firstPositional(args []string, fallback string) string {
	values := positionalArgs(args)
	if len(values) > 0 {
		return values[0]
	}
	return fallback
}
