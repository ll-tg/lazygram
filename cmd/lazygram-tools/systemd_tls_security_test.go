package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCreateTLSStageFileDoesNotFollowPrecreatedSymlink(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.pem")
	target := filepath.Join(dir, "protected-key")
	stage := filepath.Join(dir, "key.new")
	if err := os.WriteFile(source, []byte("new private key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("must remain unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, stage); err != nil {
		t.Fatal(err)
	}

	if err := createTLSStageFile(stage, source, 0o640); err == nil {
		t.Fatal("staging through a precreated symlink unexpectedly succeeded")
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "must remain unchanged" {
		t.Fatalf("symlink target was modified: %q", got)
	}
	info, err := os.Lstat(stage)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("precreated staging symlink was unexpectedly replaced")
	}
}

func TestCreateTLSStageFileCreatesRestrictiveRegularFile(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.pem")
	stage := filepath.Join(dir, "stage.pem")
	if err := os.WriteFile(source, []byte("private key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := createTLSStageFile(stage, source, 0o640); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(stage)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("staged key is not a regular file: %v", info.Mode())
	}
	if got := info.Mode().Perm(); got != 0o640 {
		t.Fatalf("staged key permissions = %04o, want 0640", got)
	}
}
