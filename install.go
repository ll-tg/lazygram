package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

const repository = "https://github.com/ll-tg/lazygram.git"

func main() {
	if err := install(); err != nil {
		fmt.Fprintln(os.Stderr, "lazygram install:", err)
		os.Exit(1)
	}
}

func install() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	root := filepath.Join(home, ".local", "lib", "lazygram")
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(root), 0o755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(filepath.Dir(root), ".lazygram-stage-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	if err := run("git", "clone", "--depth", "1", repository, stage); err != nil {
		return fmt.Errorf("clone source: %w", err)
	}
	if _, err := exec.LookPath("cargo"); err != nil {
		if runtime.GOOS == "windows" {
			return fmt.Errorf("Cargo is missing; install Rust 1.100.0 with rustup and run this command again")
		}
		if err := run("sh", "-c", "curl --proto '=https' --tlsv1.2 -sSf https://sh.rustup.rs | sh -s -- -y --default-toolchain 1.100.0"); err != nil {
			return fmt.Errorf("install Rust toolchain: %w", err)
		}
		cargoBin := filepath.Join(home, ".cargo", "bin")
		_ = os.Setenv("PATH", cargoBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	if err := runIn(stage, "go", "run", "./cmd/lazygram-tools", "generate"); err != nil {
		return fmt.Errorf("generate API bindings: %w", err)
	}
	if err := runIn(stage, "cargo", "build", "--release", "--manifest-path", "crates/Cargo.toml", "-p", "lazygram"); err != nil {
		return fmt.Errorf("build Rust runner: %w", err)
	}
	stageBin := filepath.Join(stage, ".installer-bin")
	if err := os.MkdirAll(stageBin, 0o755); err != nil {
		return fmt.Errorf("prepare staged binaries: %w", err)
	}
	if err := runIn(stage, "go", "build", "-o", filepath.Join(stageBin, "lazygramd"), "./cmd/lazygram"); err != nil {
		return fmt.Errorf("build Go daemon: %w", err)
	}
	if err := copyFile(filepath.Join(stage, "crates", "target", "release", "lazygram"), filepath.Join(stageBin, "lazygram-runner"), 0o755); err != nil {
		return fmt.Errorf("stage Rust runner: %w", err)
	}
	backup := root + ".previous-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	hadPrevious := false
	if _, err := os.Stat(root); err == nil {
		if err := os.Rename(root, backup); err != nil {
			return fmt.Errorf("preserve previous installation: %w", err)
		}
		hadPrevious = true
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.Rename(stage, root); err != nil {
		if hadPrevious {
			_ = os.Rename(backup, root)
		}
		return fmt.Errorf("activate new installation: %w", err)
	}
	if err := installBinaryPair(filepath.Join(root, ".installer-bin"), bin); err != nil {
		_ = os.RemoveAll(root)
		if hadPrevious {
			_ = os.Rename(backup, root)
		}
		return err
	}
	if err := os.RemoveAll(filepath.Join(root, ".installer-bin")); err != nil {
		return fmt.Errorf("clean staged binaries: %w", err)
	}
	if hadPrevious {
		if err := os.RemoveAll(backup); err != nil {
			return fmt.Errorf("remove previous installation: %w", err)
		}
	}
	fmt.Printf("lazygram installed in %s\n", bin)
	fmt.Println("Add this directory to PATH: export PATH=\"$HOME/.local/bin:$PATH\"")
	fmt.Println("Run the daemon with: lazygramd -config /path/to/config.toml -runner $HOME/.local/bin/lazygram-runner")
	return nil
}

func installBinaryPair(sourceDir, bin string) error {
	return installBinaryPairWithRename(sourceDir, bin, os.Rename)
}

func installBinaryPairWithRename(sourceDir, bin string, rename func(string, string) error) error {
	stage, err := os.MkdirTemp(bin, ".lazygram-bin-stage-")
	if err != nil {
		return fmt.Errorf("prepare executable transaction: %w", err)
	}
	defer os.RemoveAll(stage)

	names := []string{"lazygramd", "lazygram-runner"}
	staged := make([]string, len(names))
	targets := make([]string, len(names))
	backups := make([]string, len(names))
	movedOld := make([]bool, len(names))
	installed := make([]bool, len(names))
	for i, name := range names {
		staged[i] = filepath.Join(stage, name)
		targets[i] = filepath.Join(bin, name)
		backups[i] = filepath.Join(stage, "previous-"+name)
		if err := copyFile(filepath.Join(sourceDir, name), staged[i], 0o755); err != nil {
			return fmt.Errorf("stage %s: %w", name, err)
		}
	}
	rollback := func(cause error) error {
		var rollbackErr error
		for i := len(names) - 1; i >= 0; i-- {
			if installed[i] {
				if err := os.Remove(targets[i]); err != nil && !os.IsNotExist(err) && rollbackErr == nil {
					rollbackErr = fmt.Errorf("remove partially installed %s: %w", names[i], err)
				}
			}
			if movedOld[i] {
				if err := rename(backups[i], targets[i]); err != nil && rollbackErr == nil {
					rollbackErr = fmt.Errorf("restore previous %s: %w", names[i], err)
				}
			}
		}
		if rollbackErr != nil {
			return fmt.Errorf("%w (executable rollback failed: %v)", cause, rollbackErr)
		}
		return cause
	}
	for i, name := range names {
		if _, err := os.Lstat(targets[i]); err == nil {
			if err := rename(targets[i], backups[i]); err != nil {
				return rollback(fmt.Errorf("preserve previous %s: %w", name, err))
			}
			movedOld[i] = true
		} else if !os.IsNotExist(err) {
			return rollback(fmt.Errorf("inspect existing %s: %w", name, err))
		}
	}
	for i, name := range names {
		if err := rename(staged[i], targets[i]); err != nil {
			return rollback(fmt.Errorf("install %s: %w", name, err))
		}
		installed[i] = true
	}
	return nil
}

func run(name string, args ...string) error { return runIn("", name, args...) }

func runIn(dir, name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr, cmd.Stdin = os.Stdout, os.Stderr, os.Stdin
	return cmd.Run()
}

func copyFile(source, destination string, mode os.FileMode) error {
	data, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	if err := os.WriteFile(destination, data, mode); err != nil {
		return err
	}
	return os.Chmod(destination, mode)
}
