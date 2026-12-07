package rerun

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWatchGlobDeliversFileCreatedAfterStart(t *testing.T) {
	dir := t.TempDir()
	changes := startGlobWatch(t, filepath.Join(dir, "*_test.go"))

	created := filepath.Join(dir, "new_test.go")
	change := writeUntilChange(t, changes, created, 2*time.Second)
	if _, ok := change.Files[created]; !ok {
		t.Fatalf("ChangeSet files = %v, want %s", change.Files, created)
	}
}

func TestWatchGlobIgnoresNonMatchingFileCreatedAfterStart(t *testing.T) {
	dir := t.TempDir()
	changes := startGlobWatch(t, filepath.Join(dir, "*_test.go"))

	writeFiles(t, filepath.Join(dir, "new.go"))
	assertNoChange(t, changes, 300*time.Millisecond)
}

func TestWatchDoubleStarDeliversNestedFileCreatedAfterStart(t *testing.T) {
	dir := t.TempDir()
	changes := startGlobWatch(t, filepath.Join(dir, "**", "*.go"))

	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	created := filepath.Join(sub, "deep.go")
	change := writeUntilChange(t, changes, created, 2*time.Second)
	if _, ok := change.Files[created]; !ok {
		t.Fatalf("ChangeSet files = %v, want %s", change.Files, created)
	}
}

func TestWatchGlobDeliversRemovedMatchingFile(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a_test.go")
	writeFiles(t, a)
	changes := startGlobWatch(t, filepath.Join(dir, "*_test.go"))

	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	select {
	case change := <-changes:
		if _, ok := change.Files[a]; !ok {
			t.Fatalf("ChangeSet files = %v, want %s", change.Files, a)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("no change after removing %s", a)
	}
}

func TestWatchBareGlobMatchesAtDepth(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll("pkg", 0o755); err != nil {
		t.Fatal(err)
	}
	changes := startGlobWatch(t, "*.go")

	created := filepath.Join("pkg", "x.go")
	change := writeUntilChange(t, changes, created, 2*time.Second)
	if _, ok := change.Files[created]; !ok {
		t.Fatalf("ChangeSet files = %v, want %s", change.Files, created)
	}
}

// startGlobWatch watches one glob entry under a fresh watcher and returns its changes.
func startGlobWatch(t *testing.T, glob string) <-chan ChangeSet {
	t.Helper()
	w, err := NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	w.Add(glob)
	changes := w.Watch(20 * time.Millisecond)
	t.Cleanup(func() { w.Close() })
	return changes
}
