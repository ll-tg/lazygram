package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInstallBinaryPairRestoresPreviousExecutablesOnEitherFailure(t *testing.T) {
	for _, failedName := range []string{"lazygramd", "lazygram-runner"} {
		t.Run(failedName, func(t *testing.T) {
			root := t.TempDir()
			sourceDir := filepath.Join(root, "source")
			bin := filepath.Join(root, "bin")
			if err := os.MkdirAll(sourceDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(bin, 0o755); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"lazygramd", "lazygram-runner"} {
				if err := os.WriteFile(filepath.Join(sourceDir, name), []byte("new-"+name), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(bin, name), []byte("old-"+name), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			injected := errors.New("injected activation failure")
			rename := func(oldPath, newPath string) error {
				if filepath.Base(oldPath) == failedName && filepath.Base(newPath) == failedName && strings.Contains(oldPath, ".lazygram-bin-stage-") {
					return injected
				}
				return os.Rename(oldPath, newPath)
			}
			err := installBinaryPairWithRename(sourceDir, bin, rename)
			if err == nil || !strings.Contains(err.Error(), "install "+failedName) {
				t.Fatalf("install error = %v, want activation failure for %s", err, failedName)
			}
			for _, name := range []string{"lazygramd", "lazygram-runner"} {
				got, err := os.ReadFile(filepath.Join(bin, name))
				if err != nil {
					t.Fatalf("read restored %s: %v", name, err)
				}
				if want := "old-" + name; string(got) != want {
					t.Errorf("%s after rollback = %q, want %q", name, got, want)
				}
			}
		})
	}
}
