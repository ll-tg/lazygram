package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var commandRunner = runCommand

func runCommand(ctx context.Context, dir string, env []string, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return commandExitError(cmd.Run())
}

func runCaptured(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := commandExitError(cmd.Run())
	return stdout.Bytes(), stderr.Bytes(), err
}

func runLanguage(ctx context.Context, dir string, env []string, name, input string, args ...string) ([]byte, []byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if env != nil {
		cmd.Env = env
	}
	cmd.Stdin = strings.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	return stdout.Bytes(), stderr.Bytes(), commandExitError(cmd.Run())
}

func commandExitError(err error) error {
	if err == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return &toolExitError{code: exitErr.ExitCode(), err: err}
	}
	return err
}

type toolExitError struct {
	code int
	err  error
}

func (e *toolExitError) Error() string { return e.err.Error() }
func (e *toolExitError) Unwrap() error { return e.err }

func positiveEnv(name string, fallback int) (int, error) {
	value := os.Getenv(name)
	if value == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return n, nil
}

func isDryRun(args []string) bool {
	for _, arg := range args {
		if arg == "--dry-run" {
			return true
		}
	}
	return false
}

func repoRoot() (string, error) {
	return os.Getwd()
}

func removeGenerated(root string) error {
	var first error
	for _, path := range []string{"generated", "crates/lazygram-core/generated", "lazygram/api/generated_methods.go", "crates/target"} {
		if err := os.RemoveAll(filepath.Join(root, path)); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func noJSON(root string) error {
	cmd := exec.Command("git", "-C", root, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	files, err := cmd.Output()
	if err != nil {
		return err
	}
	for _, file := range bytes.Split(files, []byte{0}) {
		name := string(file)
		if strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".jsonc") {
			return fmt.Errorf("JSON artifact found: %s", filepath.Join(root, name))
		}
	}
	return nil
}

func runIterations(ctx context.Context, iterations int, label string, commands [][]string, root string) error {
	for i := 1; i <= iterations; i++ {
		fmt.Printf("%s iteration %d/%d\n", label, i, iterations)
		for _, command := range commands {
			if err := commandRunner(ctx, root, nil, command[0], command[1:]...); err != nil {
				return err
			}
		}
	}
	return nil
}

func stabilitySmoke(args []string) error {
	iterations, err := positiveEnv("LAZYGRAM_SMOKE_ITERATIONS", 3)
	if err != nil {
		return err
	}
	if isDryRun(args) {
		fmt.Printf("stability smoke: %d iteration(s)\n", iterations)
		return nil
	}
	root, err := repoRoot()
	if err != nil {
		return err
	}
	ctx := context.Background()
	commands := [][]string{{"go", "build", "./..."}, {"go", "build", "-race", "./lazygram/..."}, {"go", "vet", "./..."}}
	if err := runIterations(ctx, iterations, "stability smoke", commands, root); err != nil {
		return err
	}
	if err := noJSON(root); err != nil {
		return err
	}
	return nil
}

func crashRecoverySmoke(args []string) error {
	iterations, err := positiveEnv("LAZYGRAM_CRASH_ITERATIONS", 5)
	if err != nil {
		return err
	}
	if isDryRun(args) {
		fmt.Printf("crash-recovery smoke: %d iteration(s)\n", iterations)
		return nil
	}
	root, err := repoRoot()
	if err != nil {
		return err
	}
	commands := [][]string{{"go", "build", "./lazygram/infra"}, {"go", "build", "./lazygram/security"}, {"go", "vet", "./lazygram/..."}}
	if err := runIterations(context.Background(), iterations, "crash-recovery", commands, root); err != nil {
		return err
	}
	fmt.Println("crash-recovery smoke: PASS")
	return nil
}

func securityAudit(args []string) error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	if isDryRun(args) {
		fmt.Println("dependency security audit: dry-run")
		return nil
	}
	if _, err := exec.LookPath("go"); err != nil {
		return errors.New("go is required")
	}
	if _, err := exec.LookPath("cargo"); err != nil {
		return errors.New("cargo is required")
	}
	defer removeGenerated(root)
	env := append(os.Environ(), "GOTOOLCHAIN="+firstEnv("GOTOOLCHAIN", "go1.27.4"))
	if err := commandRunner(context.Background(), root, env, "go", "run", "./cmd/lazygram-tools", "generate"); err != nil {
		return err
	}
	fmt.Println("Go vulnerability scan")
	if err := commandRunner(context.Background(), root, env, "go", "run", "golang.org/x/vuln/cmd/govulncheck@latest", "./..."); err != nil {
		return err
	}
	fmt.Println("Rust dependency audit")
	if err := commandRunner(context.Background(), filepath.Join(root, "crates"), nil, "cargo", "audit"); err != nil {
		return err
	}
	fmt.Println("dependency security audit: PASS")
	return nil
}

func firstEnv(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func releaseGate(args []string) error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	if isDryRun(args) {
		fmt.Println("lazygram private release gate: dry-run")
		return nil
	}
	defer removeGenerated(root)
	// The shell gate supplied shorter smoke defaults without overriding caller values.
	oldSmoke, hadSmoke := os.LookupEnv("LAZYGRAM_SMOKE_ITERATIONS")
	oldCrash, hadCrash := os.LookupEnv("LAZYGRAM_CRASH_ITERATIONS")
	if !hadSmoke {
		_ = os.Setenv("LAZYGRAM_SMOKE_ITERATIONS", "1")
	}
	if !hadCrash {
		_ = os.Setenv("LAZYGRAM_CRASH_ITERATIONS", "2")
	}
	defer func() {
		if hadSmoke {
			_ = os.Setenv("LAZYGRAM_SMOKE_ITERATIONS", oldSmoke)
		} else {
			_ = os.Unsetenv("LAZYGRAM_SMOKE_ITERATIONS")
		}
		if hadCrash {
			_ = os.Setenv("LAZYGRAM_CRASH_ITERATIONS", oldCrash)
		} else {
			_ = os.Unsetenv("LAZYGRAM_CRASH_ITERATIONS")
		}
	}()
	steps := [][]string{
		{"go", "run", "./cmd/lazygram-tools", "check-toolchain"},
		{"go", "run", "./cmd/lazygram-tools", "check-api"},
		{"go", "run", "./cmd/lazygram-tools", "generate"},
		{"protoc", "--go_out=.", "--go_opt=module=github.com/ll-tg/lazygram", "--go-grpc_out=.", "--go-grpc_opt=module=github.com/ll-tg/lazygram", "proto/lazygram.proto"},
		{"go", "test", "./..."},
		{"go", "test", "-race", "./lazygram/..."},
		{"go", "vet", "./..."},
		{"cargo", "fmt", "--manifest-path", "crates/Cargo.toml", "--all", "--", "--check"},
		{"cargo", "test", "--workspace", "--manifest-path", "crates/Cargo.toml"},
		{"cargo", "clippy", "--workspace", "--manifest-path", "crates/Cargo.toml", "--all-targets", "--all-features", "--", "-D", "warnings"},
	}
	for _, step := range steps {
		if err := commandRunner(context.Background(), root, nil, step[0], step[1:]...); err != nil {
			return err
		}
	}
	if err := stabilitySmoke(nil); err != nil {
		return err
	}
	if err := crashRecoverySmoke(nil); err != nil {
		return err
	}
	if err := noJSON(root); err != nil {
		return err
	}
	if err := removeGenerated(root); err != nil {
		return err
	}
	for _, path := range []string{"generated/api.go", "generated/api_methods.rs", "crates/lazygram-core/generated/api_methods.rs", "lazygram/api/generated_methods.go"} {
		if _, statErr := os.Stat(filepath.Join(root, path)); !os.IsNotExist(statErr) {
			return fmt.Errorf("generated artifact remains: %s", path)
		}
	}
	fmt.Println("lazygram private release gate: PASS")
	return nil
}

func soakTest(args []string) error {
	duration, err := positiveEnv("LAZYGRAM_SOAK_SECONDS", 86400)
	if err != nil {
		return err
	}
	interval, err := positiveEnv("LAZYGRAM_SOAK_INTERVAL_SECONDS", 60)
	if err != nil {
		return err
	}
	if isDryRun(args) {
		fmt.Printf("soak test: duration=%ds interval=%ds\n", duration, interval)
		return nil
	}
	ctx, stop := signalContext()
	defer stop()
	deadline := time.NewTimer(time.Duration(duration) * time.Second)
	defer deadline.Stop()
	for {
		fmt.Println(time.Now().UTC().Format("2006-01-02T15:04:05Z"))
		if err := commandRunner(ctx, "", nil, "go", "test", "./lazygram/infra", "./lazygram/security"); err != nil {
			if ctx.Err() != nil {
				fmt.Fprintln(os.Stderr, "soak test interrupted")
				return nil
			}
			return err
		}
		if pgrep, err := exec.LookPath("pgrep"); err == nil {
			out, _, _ := runCaptured(ctx, "", nil, pgrep, "-c", "lazygramd")
			fmt.Printf("go processes: %s", out)
		}
		timer := time.NewTimer(time.Duration(interval) * time.Second)
		select {
		case <-deadline.C:
			timer.Stop()
			fmt.Println("soak test completed")
			return nil
		case <-ctx.Done():
			timer.Stop()
			fmt.Fprintln(os.Stderr, "soak test interrupted")
			return nil
		case <-timer.C:
		}
	}
}

func signalContext() (context.Context, context.CancelFunc) {
	return signalNotifyContext(context.Background())
}

// Isolated behind a variable so unit tests can avoid installing process signal handlers.
var signalNotifyContext = func(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
}

func testLanguageIsolation(args []string) error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	cli := firstEnv("LAZYGRAM_CLI", filepath.Join(root, "target/debug/lazygram"))
	fixture := firstEnv("LAZYGRAM_LANGUAGE_FIXTURE", filepath.Join(root, "examples/all-languages.lz"))
	if isDryRun(args) {
		fmt.Println("CONCURRENT_LANGUAGE_ISOLATION=dry-run")
		return nil
	}
	if info, err := os.Stat(cli); err != nil || info.Mode()&0111 == 0 {
		return fmt.Errorf("lazygram CLI not found or not executable: %s", cli)
	}
	if _, err := os.Stat(fixture); err != nil {
		return fmt.Errorf("language fixture not found: %s", fixture)
	}
	tmp, err := os.MkdirTemp("", "lazygram-language-isolation-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	langs := []string{"go", "lua", "rs", "rb", "py", "cpp", "js", "ts"}
	markers := []string{"go-ok", "lua-ok", "rs-ok", "rb-ok", "py-ok", "cpp-ok", "js-ok", "ts-ok"}
	env := append(os.Environ(), "LAZYGRAM_ALLOW_BLOCKS=go.run,lua.run,rs.run,rb.run,py.run,cpp.run,js.run,ts.run")
	timeout := 90
	if value := os.Getenv("LAZYGRAM_TEST_TIMEOUT"); value != "" {
		timeout, err = strconv.Atoi(value)
		if err != nil || timeout < 1 {
			return errors.New("LAZYGRAM_TEST_TIMEOUT must be a positive integer")
		}
	}
	type result struct {
		lang, output, stderr string
		err                  error
	}
	jobs := make(chan string)
	results := make(chan result, len(langs))
	var wg sync.WaitGroup
	for worker := 0; worker < len(langs); worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for lang := range jobs {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeout)*time.Second)
				stdout, stderr, runErr := runLanguage(ctx, root, env, cli, fmt.Sprintf("/%s\n__lazygram_shutdown__\n", lang), fixture, "--stdin", "--framed", "--native-max-output-bytes", "1048576")
				cancel()
				results <- result{lang: lang, output: string(stdout), stderr: string(stderr), err: runErr}
			}
		}()
	}
	go func() {
		for _, lang := range langs {
			jobs <- lang
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()
	all := make(map[string]result, len(langs))
	for item := range results {
		all[item.lang] = item
	}
	status := 0
	for i, lang := range langs {
		item := all[lang]
		if item.err != nil {
			fmt.Fprintf(os.Stderr, "FAIL %s: process exited unsuccessfully\n", lang)
			status = 1
		}
		if !strings.Contains(item.output, markers[i]) {
			fmt.Fprintf(os.Stderr, "FAIL %s: missing marker %s; output=%q\n", lang, markers[i], item.output)
			status = 1
		}
		for j, marker := range markers {
			if j != i && strings.Contains(item.output, marker) {
				fmt.Fprintf(os.Stderr, "FAIL %s: cross-talk marker %s; output=%q\n", lang, marker, item.output)
				status = 1
			}
		}
		if item.stderr != "" {
			fmt.Fprintf(os.Stderr, "FAIL %s: unexpected stderr=%q\n", lang, item.stderr)
			status = 1
		}
		fmt.Printf("[%s] %s\n", lang, item.output)
	}
	if status != 0 {
		return &toolExitError{code: status, err: errors.New("language isolation failed")}
	}
	fmt.Println("CONCURRENT_LANGUAGE_ISOLATION=PASS")
	return nil
}
