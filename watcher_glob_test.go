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

func TestWatchGlobDeliversRenamedDirHoldingMatches(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "base")
	sub := filepath.Join(base, "sub")
	mkdirs(t, sub)
	writeFiles(t, filepath.Join(sub, "a.go"))
	changes := startGlobWatch(t, filepath.Join(base, "**", "*.go"))

	if err := os.Rename(sub, filepath.Join(dir, "moved")); err != nil {
		t.Fatal(err)
	}
	select {
	case change := <-changes:
		if len(change.Files) == 0 {
			t.Fatal("empty ChangeSet")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no change after moving a dir holding a match out of the base")
	}
}

func TestUnderDirRoot(t *testing.T) {
	sep := string(os.PathSeparator)
	if !underDir(sep, sep+"foo") || !underDir(sep, sep) {
		t.Fatal("root base must cover absolute paths")
	}
	if underDir(sep, "foo") {
		t.Fatal("root base must not cover relative paths")
	}
	if underDir(sep+"a", sep+"ab") {
		t.Fatal("sibling prefix matched")
	}
}

func TestWatchMixedPlainAndGlobFiltersOnlyGlobPaths(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "plain")
	globDir := filepath.Join(dir, "globbed")
	mkdirs(t, plain, globDir)

	w, err := NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	w.Add(plain, filepath.Join(globDir, "*.go"))
	changes := w.Watch(20 * time.Millisecond)
	t.Cleanup(func() { w.Close() })

	writeFiles(t, filepath.Join(globDir, "skip.txt"))
	assertNoChange(t, changes, 300*time.Millisecond)

	txt := filepath.Join(plain, "keep.txt")
	if change := writeUntilChange(t, changes, txt, 2*time.Second); change.Files[txt] != struct{}{} {
		t.Fatalf("ChangeSet files = %v, want %s", change.Files, txt)
	}
}

func TestWatchGlobWithSlashIsAnchored(t *testing.T) {
	if matchGlob("cmd/*.go", "cmd/sub/cmd/x.go", true) {
		t.Fatal("anchored cmd/*.go matched a deeper cmd/")
	}
	if !matchGlob("cmd/*.go", "cmd/x.go", true) || !matchGlob("*.go", "a/b/x.go", true) {
		t.Fatal("anchored match lost a legitimate hit")
	}
	if !matchGlob("cmd/*.go", "cmd/sub/cmd/x.go", false) {
		t.Fatal("unanchored matcher must keep suffix semantics for --except")
	}
}

func TestWatchGlobStopsWalkingAtPatternDepth(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "src", "deep")
	mkdirs(t, deep)

	w, err := NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	w.Add(filepath.Join(dir, "src", "*.go"))
	w.Watch(20 * time.Millisecond)
	t.Cleanup(func() { w.Close() })

	if _, ok := w.fullyWatched[filepath.Join(dir, "src")]; !ok {
		t.Fatal("src not watched")
	}
	if _, ok := w.fullyWatched[deep]; ok {
		t.Fatal("src/deep watched though src/*.go cannot match below src")
	}
}

func TestWatchGlobSkipsGitignoredSubdir(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	mkdirs(t, ".git", "ignored")
	writeGitignore(t, ".", "ignored/\n")
	changes := startGlobWatch(t, "*.go")

	writeFiles(t, filepath.Join("ignored", "x.go"))
	assertNoChange(t, changes, 300*time.Millisecond)
}

func TestWatchGlobMissingBaseMatchesMissingPlainPath(t *testing.T) {
	dir := t.TempDir()
	for _, entry := range []string{filepath.Join(dir, "gone"), filepath.Join(dir, "gone", "*.go")} {
		changes := startGlobWatch(t, entry)
		assertNoChange(t, changes, 100*time.Millisecond)
	}
}
