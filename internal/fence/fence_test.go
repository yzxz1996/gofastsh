package fence

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFenceAllowsInsideAndBlocksEscape(t *testing.T) {
	tmp := t.TempDir()
	sub := filepath.Join(tmp, "project")
	if err := os.MkdirAll(filepath.Join(sub, "src"), 0o755); err != nil {
		t.Fatal(err)
	}

	f, err := New(sub)
	if err != nil {
		t.Fatalf("New fence: %v", err)
	}
	if !f.Enabled() {
		t.Fatal("expected fence enabled")
	}

	// Inside existing and non-existing paths allowed
	if _, err := f.ResolvePath(sub, "src/main.go"); err != nil {
		t.Fatalf("expected inside path allowed, got: %v", err)
	}
	if _, err := f.ResolvePath(sub, filepath.Join("newdir", "nested", "file.txt")); err != nil {
		t.Fatalf("expected non-existent inside path allowed, got: %v", err)
	}

	// Parent escape blocked
	if _, err := f.ResolvePath(sub, filepath.Join("..", "secret.txt")); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot for ../ escape, got: %v", err)
	}

	// Prefix confusion attack (e.g. project2 vs project) blocked
	sibling := filepath.Join(tmp, "project2", "a.txt")
	if _, err := f.ResolvePath(sub, sibling); !errors.Is(err, ErrOutsideRoot) {
		t.Fatalf("expected ErrOutsideRoot for sibling prefix confusion, got: %v", err)
	}
}

func TestFenceDisabledAllowsAnyPath(t *testing.T) {
	f, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	if f.Enabled() {
		t.Fatal("expected disabled")
	}
	wd, err := f.ResolveCwd("")
	if err != nil || wd == "" {
		t.Fatalf("ResolveCwd failed: %q %v", wd, err)
	}
}
