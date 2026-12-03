package bridge

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadFileWithinRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "upload.txt"), []byte("allowed"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := readFileWithinRoot(root, "upload.txt")
	if err != nil || string(got) != "allowed" {
		t.Fatalf("read allowed file = %q, %v; want %q, nil", got, err, "allowed")
	}

	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, requested := range []string{"../secret.txt", outside} {
		if _, err := readFileWithinRoot(root, requested); err == nil {
			t.Errorf("readFileWithinRoot(%q) unexpectedly succeeded", requested)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "escape.txt")); err != nil {
		t.Fatal(err)
	}
	if _, err := readFileWithinRoot(root, "escape.txt"); err == nil {
		t.Fatal("readFileWithinRoot followed a symlink outside the source directory")
	}
}

func TestReadFileWithinRootRequiresRoot(t *testing.T) {
	if _, err := readFileWithinRoot("", "upload.txt"); err == nil {
		t.Fatal("readFileWithinRoot without an allowed root unexpectedly succeeded")
	}
}
