package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestNoJSONIgnoresGitIgnoredArtifacts(t *testing.T) {
	root := t.TempDir()
	if err := exec.Command("git", "-C", root, "init", "--quiet").Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("build/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	build := filepath.Join(root, "build")
	if err := os.MkdirAll(build, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(build, "metadata.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := noJSON(root); err != nil {
		t.Fatalf("ignored build artifact failed the check: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "tracked-policy.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := noJSON(root); err == nil {
		t.Fatal("non-ignored JSON file unexpectedly passed the check")
	}
}
