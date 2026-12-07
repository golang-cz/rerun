package rerun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/denormal/go-gitignore"
	"github.com/fsnotify/fsnotify"
)

// errClosed aborts the initial walk when Close lands while it runs.
var errClosed = errors.New("watcher closed")

type Watcher struct {
	watcher      *fsnotify.Watcher
	watch        map[string]struct{}
	ignore       map[string]struct{}
	ignoreDirs   map[string]struct{}
	ignoreFiles  map[string]struct{}
	gitignores   map[string]*gitignoreFile   // dir -> its .gitignore, when one exists
	checked      map[string]struct{}         // dirs already looked up in gitignores, hit or miss
	repoRoots    map[string]string           // dir -> enclosing git root, "" when none
	excludes     map[string][]*gitignoreFile // repo root -> info/exclude then the global excludes file
	dirIgnored   map[string]bool             // dir -> whether git ignores it, so events skip the ancestor walk
	stamps       map[string]ruleStamp        // every rule file read (or found missing) -> what it looked like then
	stampsAt     time.Time
	rulesMu      sync.Mutex                     // the rule caches belong to the event goroutine; this only fences tests that probe gitignored directly
	pinned       map[string]struct{}            // explicit on: roots, never ignored themselves
	globs        []watchGlob                    // glob entries; each event under a glob's base must match one
	plainRoots   []string                       // non-glob entries; every event under one is kept
	fileOnlyDirs map[string]map[string]struct{} // dir -> single-file roots watched through it
	fullyWatched map[string]struct{}            // dirs watched by the directory walk
	hashes       map[string]uint64              // file -> content hash at its last event, to drop saves that changed nothing
	seed         maphash.Seed                   // fixed per watcher so stored hashes stay comparable
	done         chan struct{}
	watchOnce    sync.Once
	closeOnce    sync.Once

	respectGitignore bool
	stderr           io.Writer
}

type ChangeSet struct {
	FirstFile string
	Files     map[string]struct{}
	// Ops is the fsnotify operation last seen for each file in Files, so a
	// front-end can tell a created file from a written or removed one.
	Ops   map[string]fsnotify.Op
	Error error
}

func NewWatcher() (*Watcher, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}

	w := &Watcher{
		watcher:          watcher,
		watch:            make(map[string]struct{}),
		ignore:           make(map[string]struct{}),
		ignoreDirs:       make(map[string]struct{}),
		ignoreFiles:      make(map[string]struct{}),
		gitignores:       make(map[string]*gitignoreFile),
		checked:          make(map[string]struct{}),
		repoRoots:        make(map[string]string),
		excludes:         make(map[string][]*gitignoreFile),
		dirIgnored:       make(map[string]bool),
		stamps:           make(map[string]ruleStamp),
		pinned:           make(map[string]struct{}),
		fileOnlyDirs:     make(map[string]map[string]struct{}),
		fullyWatched:     make(map[string]struct{}),
		hashes:           make(map[string]uint64),
		seed:             maphash.MakeSeed(),
		respectGitignore: true,
		stderr:           os.Stderr,
		done:             make(chan struct{}),
	}

	return w, nil
}

// RespectGitignore turns .gitignore filtering on or off. It is on by default
// and must be configured before Watch.
func (w *Watcher) RespectGitignore(enabled bool) {
	w.respectGitignore = enabled
}

// Add registers a path to watch. Configure watches before calling Watch.
func (w *Watcher) Add(paths ...string) {
	for _, path := range paths {
		w.watch[path] = struct{}{}
	}
}

// Ignore registers a path or glob to skip. Configure ignores before Watch.
func (w *Watcher) Ignore(paths ...string) {
	for _, path := range paths {
		w.ignore[path] = struct{}{}
	}
}

// Watch starts the event goroutine and returns its ChangeSet channel. It is
// single-use: a second call returns a nil channel.
func (w *Watcher) Watch(delay time.Duration) <-chan ChangeSet {
	var changes chan ChangeSet

	w.watchOnce.Do(func() {
		// resolve add + ignore paths
		// Globs are matched per event, so files created later still count.
		var roots []string
		for path := range w.watch {
			if !isWatchGlob(path) {
				w.plainRoots = append(w.plainRoots, filepath.Clean(path))
				roots = append(roots, path)
				continue
			}
			base, pattern := splitGlob(path)
			w.globs = append(w.globs, watchGlob{base: base, pattern: pattern})
			roots = append(roots, base)
		}

		// Pins are global: an explicit on: root survives any ignore, and warns once
		// when .gitignore above it disagrees.
		for _, root := range roots {
			clean := filepath.Clean(root)
			if _, ok := w.pinned[clean]; ok {
				continue
			}
			w.pinned[clean] = struct{}{}

			if !w.respectGitignore {
				continue
			}
			if info, err := os.Stat(root); err == nil && ancestorIgnored(clean, info.IsDir()) {
				fmt.Fprintf(w.stderr, "rerun: warning: %s is .gitignored\n", clean)
			}
		}

		for _, root := range roots {
			if w.closed() {
				break
			}
			w.walkRoot(root, nil)
		}

		changes = make(chan ChangeSet, 1)

		go func() {
			defer close(changes)

			// deliver hands the change to the consumer unless Close won the race.
			deliver := func(change ChangeSet) bool {
				select {
				case <-w.done:
					return false
				default:
				}
				select {
				case changes <- change:
					return true
				case <-w.done:
					return false
				}
			}

			for {
				change := ChangeSet{
					Files: make(map[string]struct{}),
					Ops:   make(map[string]fsnotify.Op),
				}

				// A nil timeoutC blocks forever, so no timer is needed before
				// the first event; the real timer is created on that event.
				var timeoutC <-chan time.Time
				var timer *time.Timer
				stopTimer := func() {
					if timer != nil {
						timer.Stop()
					}
				}

			deliverLoop:
				for {
					select {
					case event, ok := <-w.watcher.Events:
						if !ok {
							stopTimer()
							return
						}

						// Pure CHMOD only: kqueue merges a save into Write|Chmod.
						if event.Op == fsnotify.Chmod {
							continue
						}

						if !w.keepsEvent(event.Name) {
							continue
						}

						// A rule edit must reach the very next event's decision.
						if filepath.Base(event.Name) == ".gitignore" {
							w.rulesMu.Lock()
							w.stampsAt = time.Time{}
							w.rulesMu.Unlock()
						}

						// NOTE: ignoreDirs is already ignored because it's never added to the watcher.
						if _, ok := w.ignoreFiles[event.Name]; ok || w.excepted(event.Name) {
							continue
						}
						// A removed ignored dir can no longer be told apart by stat.
						if _, ok := w.ignoreDirs[event.Name]; ok {
							continue
						}

						isDir := event.Op&(fsnotify.Create|fsnotify.Write) != 0 && eventIsDir(event.Name)
						if w.gitignored(event.Name, isDir) {
							if isDir {
								w.ignoreDirs[event.Name] = struct{}{}
							}
							continue
						}

						keep := w.globKept(event.Name)
						if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
							// One dir event stands for every file below it, whatever the dir is named.
							if w.forgetDir(event.Name) {
								keep = true
							}
							delete(w.hashes, event.Name)
						} else if keep && !isDir && w.sameContent(event.Name) {
							continue
						}
						// A new dir is walked even if its name misses the globs; the walk filters its files.
						newDir := event.Op&fsnotify.Create != 0 && isDir
						if !keep && !newDir {
							continue
						}

						// A dir made after startup is invisible to fsnotify until
						// added, and files created in it before then raise no event.
						if newDir {
							w.forgetDir(event.Name)
							seen := 0
							w.walkRoot(event.Name, func(file string) bool {
								if seen == newDirFileCap {
									return false
								}
								seen++
								if w.globKept(file) {
									change.Files[file] = struct{}{}
									change.Ops[file] |= fsnotify.Create
								}
								return true
							})
							if seen == newDirFileCap && keep {
								change.Files[event.Name] = struct{}{}
								change.Ops[event.Name] |= fsnotify.Create
							}
						}

						// A dir that only fed the walk leaves nothing to deliver.
						if !keep && len(change.Files) == 0 {
							continue
						}

						if timeoutC == nil {
							timer = time.NewTimer(delay)
							timeoutC = timer.C
						} else {
							resetTimer(timer, delay)
						}

						if keep {
							if len(change.Files) == 0 {
								change.FirstFile = event.Name
							}
							change.Files[event.Name] = struct{}{}
							// Merged, not replaced: a create arrives with its write, and the
							// create is the interesting half.
							change.Ops[event.Name] |= event.Op
						}

					case err, ok := <-w.watcher.Errors:
						if !ok {
							stopTimer()
							return
						}
						change.Error = err
						if !deliver(change) {
							stopTimer()
							return
						}
						stopTimer()
						break deliverLoop

					case <-timeoutC:
						if !deliver(change) {
							stopTimer()
							return
						}
						stopTimer()
						break deliverLoop

					case <-w.done:
						stopTimer()
						return
					}
				}
			}
		}()
	})

	return changes
}

// maxHashBytes caps the files hashed per event; bigger ones always pass.
const maxHashBytes = 10 << 20

// sameContent reports whether name's bytes match its hash from the last event,
// and stores the new hash. Unknown, unreadable and oversized files report false.
func (w *Watcher) sameContent(name string) bool {
	info, err := os.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if info.Size() > maxHashBytes {
		delete(w.hashes, name)
		return false
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return false
	}
	sum := maphash.Bytes(w.seed, data)
	prev, known := w.hashes[name]
	w.hashes[name] = sum
	return known && prev == sum
}

// newDirFileCap keeps a huge tree dropped into a watched dir from stalling event draining.
const newDirFileCap = 5000

// walkRoot watches root and everything below it that no ignore rule excludes.
// found receives each kept file; after it returns false only watches are added.
func (w *Watcher) walkRoot(root string, found func(file string) bool) {
	capped := false
	filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if w.closed() {
			return errClosed
		}

		if !info.IsDir() {
			if capped {
				return nil
			}

			if w.excepted(path) {
				w.ignoreFiles[path] = struct{}{}
				return nil
			}

			if w.gitignored(path, false) {
				w.ignoreFiles[path] = struct{}{}
				return nil
			}

			if found != nil && !found(path) {
				capped = true
			}

			// Watch the parent: an atomic save renames over the file and orphans a watch on its inode.
			if path == root {
				w.addFileOnly(path)
			}

			return nil
		}

		// Dirs
		if strings.HasSuffix(path, ".git") {
			return filepath.SkipDir
		}

		if _, ok := w.ignore[path]; ok {
			w.ignoreDirs[path] = struct{}{}
			return filepath.SkipDir
		}

		// Nothing deeper can match an anchored, ** free glob, so watching it only adds noise.
		if w.beyondGlobReach(path) {
			return filepath.SkipDir
		}

		// Glob-ignored dirs must be skipped, or writes under them retrigger the target.
		for ignorePath := range w.ignore {
			if strings.Contains(ignorePath, "*") && matchGlobPattern(ignorePath, path) {
				w.ignoreDirs[path] = struct{}{}
				return filepath.SkipDir
			}
		}

		if w.gitignored(path, true) {
			w.ignoreDirs[path] = struct{}{}
			return filepath.SkipDir
		}

		// A .gitignore covers a directory's contents, never the directory itself.
		w.rulesMu.Lock()
		w.loadGitignore(filepath.Clean(path))
		w.fullyWatched[filepath.Clean(path)] = struct{}{}
		w.rulesMu.Unlock()
		w.watcher.Add(path)
		return nil
	})
}

func (w *Watcher) excepted(path string) bool {
	for ignorePath := range w.ignore {
		if path == ignorePath || strings.HasPrefix(path, ignorePath+string(os.PathSeparator)) {
			return true
		}
		if strings.Contains(ignorePath, "*") && matchGlobPattern(ignorePath, path) {
			return true
		}
	}
	return false
}

// forgetDir keeps a removed dir's cache entries from leaking into its recreation.
// It reports whether dir was a watched directory.
func (w *Watcher) forgetDir(dir string) bool {
	w.rulesMu.Lock()
	defer w.rulesMu.Unlock()
	clean := filepath.Clean(dir)
	// Most events are plain files; the O(1) miss spares them the prefix scans.
	if _, ok := w.fullyWatched[clean]; !ok {
		return false
	}
	below := clean + string(os.PathSeparator)
	under := func(p string) bool { return p == clean || strings.HasPrefix(p, below) }
	for _, m := range []map[string]struct{}{w.fullyWatched, w.ignoreFiles, w.checked} {
		for p := range m {
			if under(p) {
				delete(m, p)
			}
		}
	}
	for p := range w.gitignores {
		if under(p) {
			delete(w.gitignores, p)
		}
	}
	for p := range w.dirIgnored {
		if under(p) {
			delete(w.dirIgnored, p)
		}
	}
	return true
}

// addFileOnly watches file's parent dir and keeps only events for file.
func (w *Watcher) addFileOnly(file string) {
	clean := filepath.Clean(file)
	dir := filepath.Dir(clean)
	w.watcher.Add(dir)
	if w.fileOnlyDirs[dir] == nil {
		w.fileOnlyDirs[dir] = make(map[string]struct{})
	}
	w.fileOnlyDirs[dir][clean] = struct{}{}
}

// keepsEvent reports whether an event for name passes the single-file filter.
func (w *Watcher) keepsEvent(name string) bool {
	clean := filepath.Clean(name)
	dir := filepath.Dir(clean)
	files, ok := w.fileOnlyDirs[dir]
	if !ok {
		return true
	}
	if _, ok := w.fullyWatched[dir]; ok {
		return true
	}
	_, ok = files[clean]
	return ok
}

// globKept reports whether a plain watch or a glob wants name.
func (w *Watcher) globKept(name string) bool {
	if len(w.globs) == 0 {
		return true
	}
	clean := filepath.Clean(name)
	for _, root := range w.plainRoots {
		if underDir(root, clean) {
			return true
		}
	}
	for _, g := range w.globs {
		if underDir(g.base, clean) && matchGlob(g.pattern, clean, true) {
			return true
		}
	}
	return false
}

// beyondGlobReach reports whether dir sits so deep that no glob can match anything inside it.
func (w *Watcher) beyondGlobReach(dir string) bool {
	if len(w.globs) == 0 {
		return false
	}
	clean := filepath.Clean(dir)
	for _, root := range w.plainRoots {
		if underDir(root, clean) {
			return false
		}
	}
	covered := false
	for _, g := range w.globs {
		if !underDir(g.base, clean) {
			continue
		}
		covered = true
		// A slash-free pattern matches at any depth, and ** spans segments.
		if !strings.Contains(g.pattern, "/") || strings.Contains(g.pattern, "**") {
			return false
		}
		if segmentCount(clean) < segmentCount(g.pattern) {
			return false
		}
	}
	return covered
}

func segmentCount(path string) int {
	switch path {
	case ".":
		return 0
	case string(os.PathSeparator):
		return 1
	}
	return len(strings.Split(filepath.ToSlash(path), "/"))
}

// underDir reports whether path is dir or sits below it, with "." covering every relative path.
func underDir(dir, path string) bool {
	if dir == "." {
		return !filepath.IsAbs(path)
	}
	prefix := dir
	if !strings.HasSuffix(prefix, string(os.PathSeparator)) {
		prefix += string(os.PathSeparator)
	}
	return path == dir || strings.HasPrefix(path, prefix)
}

// gitignoreFile is a parsed .gitignore anchored at base.
type gitignoreFile struct {
	base string
	gi   gitignore.GitIgnore
}

// match reports whether rel is ignored, and separately whether a pattern
// matched at all: a deeper .gitignore that does not match falls through to a
// shallower one.
func (g *gitignoreFile) match(rel string, isDir bool) (ignored, matched bool) {
	m := g.gi.Relative(rel, isDir)
	if m == nil {
		return false, false
	}
	return m.Ignore(), true
}

// readGitignore parses dir's .gitignore, or returns nil when there is none.
func readGitignore(dir string) *gitignoreFile {
	data, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		return nil
	}
	return &gitignoreFile{base: dir, gi: gitignore.New(bytes.NewReader(data), dir, nil)}
}

// loadGitignore caches a directory's .gitignore for the event-time checks.
func (w *Watcher) loadGitignore(dir string) {
	if !w.respectGitignore {
		return
	}
	if _, ok := w.checked[dir]; ok {
		return
	}
	w.checked[dir] = struct{}{}
	w.stamp(filepath.Join(dir, ".gitignore"))
	if g := readGitignore(dir); g != nil {
		w.gitignores[dir] = g
	}
}

// ruleStamp is what a rule file looked like when the watcher read it.
type ruleStamp struct {
	mod    time.Time
	size   int64
	exists bool
}

func statRule(path string) ruleStamp {
	info, err := os.Stat(path)
	if err != nil {
		return ruleStamp{}
	}
	return ruleStamp{mod: info.ModTime(), size: info.Size(), exists: true}
}

func (w *Watcher) stamp(path string) {
	w.stamps[path] = statRule(path)
}

// refreshRules polls rule files because those outside the watched tree raise no event.
func (w *Watcher) refreshRules() {
	now := time.Now()
	if now.Sub(w.stampsAt) < time.Second {
		return
	}
	w.stampsAt = now
	changed := false
	for path, was := range w.stamps {
		if statRule(path) != was {
			changed = true
			break
		}
	}
	if !changed {
		return
	}
	clear(w.gitignores)
	clear(w.checked)
	clear(w.dirIgnored)
	clear(w.excludes)
	clear(w.ignoreFiles)
	clear(w.stamps)
}

// repoRoot returns dir's enclosing git root, cached so events skip the disk walk.
func (w *Watcher) repoRoot(dir string) string {
	if root, ok := w.repoRoots[dir]; ok {
		return root
	}
	root := gitRoot(dir)
	w.repoRoots[dir] = root
	return root
}

// gitignored mirrors git: an ignored ancestor dir excludes everything below it, negations or not.
func (w *Watcher) gitignored(path string, isDir bool) bool {
	if !w.respectGitignore {
		return false
	}
	w.rulesMu.Lock()
	defer w.rulesMu.Unlock()
	w.refreshRules()
	clean := filepath.Clean(path)
	if _, ok := w.pinned[clean]; ok {
		return false
	}
	if w.ancestorDirIgnored(filepath.Dir(clean)) {
		return true
	}
	return w.ruleIgnored(clean, isDir)
}

// ancestorDirIgnored stops at a pinned root, which the user named and so is watched whatever sits above it.
func (w *Watcher) ancestorDirIgnored(dir string) bool {
	stop := w.repoRoot(dir)
	if stop == "" || dir == stop {
		return false
	}
	if _, ok := w.pinned[dir]; ok {
		return false
	}
	if ignored, ok := w.dirIgnored[dir]; ok {
		return ignored
	}
	ignored := w.ancestorDirIgnored(filepath.Dir(dir)) || w.ruleIgnored(dir, true)
	w.dirIgnored[dir] = ignored
	return ignored
}

// ruleIgnored follows git's precedence: .gitignore deepest first, then info/exclude, then the global file.
func (w *Watcher) ruleIgnored(clean string, isDir bool) bool {
	// Git scopes .gitignore files to their repo, so nothing above it counts.
	stop := w.repoRoot(filepath.Dir(clean))
	for dir := filepath.Dir(clean); ; {
		// Watch roots below a repo never visit the repo root, so its rules must
		// be pulled in on demand as the chain is walked.
		if stop != "" {
			w.loadGitignore(dir)
		}
		if g := w.gitignores[dir]; g != nil {
			if rel, err := filepath.Rel(dir, clean); err == nil {
				if ignored, matched := g.match(rel, isDir); matched {
					return ignored
				}
			}
		}
		if dir == stop {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
	if stop == "" {
		return false
	}
	for _, g := range w.repoExcludes(stop) {
		if rel, err := filepath.Rel(stop, clean); err == nil {
			if ignored, matched := g.match(rel, isDir); matched {
				return ignored
			}
		}
	}
	return false
}

func (w *Watcher) repoExcludes(root string) []*gitignoreFile {
	if files, ok := w.excludes[root]; ok {
		return files
	}
	var files []*gitignoreFile
	for _, path := range excludeFiles(root) {
		w.stamp(path)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		files = append(files, &gitignoreFile{base: root, gi: gitignore.New(bytes.NewReader(data), root, nil)})
	}
	w.excludes[root] = files
	return files
}

// excludeFiles falls back to git's default paths when the git binary is unavailable.
func excludeFiles(root string) []string {
	info := filepath.Join(root, ".git", "info", "exclude")
	if out, err := gitOutput(root, "rev-parse", "--git-path", "info/exclude"); err == nil && out != "" {
		info = out
		if !filepath.IsAbs(info) {
			info = filepath.Join(root, info)
		}
	}

	global := ""
	if out, err := gitOutput(root, "config", "--get", "core.excludesFile"); err == nil {
		global = out
	}
	home, _ := os.UserHomeDir()
	switch {
	case global == "~" || strings.HasPrefix(global, "~/"):
		global = filepath.Join(home, strings.TrimPrefix(global, "~"))
	case global != "":
	case os.Getenv("XDG_CONFIG_HOME") != "":
		global = filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "git", "ignore")
	case home != "":
		global = filepath.Join(home, ".config", "git", "ignore")
	}
	return []string{info, global}
}

// gitOutput is time-boxed so a hung git can never stall the event loop.
func gitOutput(dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output()
	return strings.TrimSpace(string(out)), err
}

// ancestorIgnored reports whether a .gitignore above a pinned root ignores it.
// Only files up to the enclosing git repository count, as git scopes them.
func ancestorIgnored(root string, isDir bool) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}

	start := filepath.Dir(absRoot)
	stop := gitRoot(start)
	dirs := []string{}
	for dir := start; ; {
		dirs = append(dirs, dir)
		if stop != "" && dir == stop {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}

	for _, dir := range dirs {
		g := readGitignore(dir)
		if g == nil {
			continue
		}
		rel, err := filepath.Rel(dir, absRoot)
		if err != nil {
			continue
		}
		if ignored, matched := g.match(rel, isDir); matched {
			return ignored
		}
	}
	return false
}

// gitRoot returns the closest ancestor of dir that holds a .git, or "".
func gitRoot(dir string) string {
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// eventIsDir lets directory-only .gitignore patterns match a created dir.
func eventIsDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// resetTimer restarts t for another d. A value a fired timer already parked
// in t.C must be drained first: Reset alone would deliver it at once and split
// the batch the event just extended.
func resetTimer(t *time.Timer, d time.Duration) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// closed reports whether Close has been called.
func (w *Watcher) closed() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

// Close stops the watcher. It is safe to call more than once.
func (w *Watcher) Close() error {
	var err error
	w.closeOnce.Do(func() {
		close(w.done)
		err = w.watcher.Close()
	})
	return err
}

func (c *ChangeSet) String() string {
	files := make([]string, 0, len(c.Files))
	for file := range c.Files {
		files = append(files, file)
	}
	sort.Strings(files)
	return strings.Join(files, "\n")
}

// isWatchGlob reports whether a watch entry is a glob. A literal path that
// happens to hold metachars and exists is a plain path.
func isWatchGlob(entry string) bool {
	if !strings.ContainsAny(entry, "*?[") {
		return false
	}
	_, err := os.Stat(entry)
	return err != nil
}

// watchGlob is a glob watch entry: its static base dir is walked, and events under it must match pattern.
type watchGlob struct {
	base    string
	pattern string
}

// splitGlob returns the static dir before the first wildcard segment, and the cleaned pattern.
func splitGlob(entry string) (base, pattern string) {
	pattern = filepath.Clean(entry)
	segs := strings.Split(filepath.ToSlash(pattern), "/")
	n := 0
	for n < len(segs) && !strings.ContainsAny(segs[n], "*?[") {
		n++
	}
	switch {
	case n == 0:
		return ".", pattern
	case strings.Join(segs[:n], "/") == "":
		return "/", pattern
	default:
		return filepath.FromSlash(strings.Join(segs[:n], "/")), pattern
	}
}

// matchGlobPattern reports whether path matches pattern. The pattern is
// relative, so it matches any suffix of the path: `dir/*.md` matches
// `dir/a.md` and `/abs/dir/a.md`, but not `dir/sub/a.md`. `**` spans segments.
func matchGlobPattern(pattern, path string) bool {
	return matchGlob(pattern, path, false)
}

// matchGlob is matchGlobPattern with an anchored mode: a pattern holding a
// slash then matches from the start of path, and only a slash-free one matches at any depth.
func matchGlob(pattern, path string, anchored bool) bool {
	patternSegs := strings.Split(filepath.ToSlash(pattern), "/")
	pathSegs := strings.Split(filepath.ToSlash(path), "/")

	if anchored && len(patternSegs) > 1 {
		return matchSegments(patternSegs, pathSegs)
	}
	for i := 0; i <= len(pathSegs); i++ {
		if matchSegments(patternSegs, pathSegs[i:]) {
			return true
		}
	}
	return false
}

// matchSegments matches path segments against pattern segments, with "**"
// absorbing any number of segments.
func matchSegments(patternSegs, pathSegs []string) bool {
	for len(patternSegs) > 0 {
		if patternSegs[0] == "**" {
			if matchSegments(patternSegs[1:], pathSegs) {
				return true
			}
			if len(pathSegs) == 0 {
				return false
			}
			pathSegs = pathSegs[1:]
			continue
		}
		if len(pathSegs) == 0 {
			return false
		}
		matched, err := filepath.Match(patternSegs[0], pathSegs[0])
		if err != nil || !matched {
			return false
		}
		patternSegs, pathSegs = patternSegs[1:], pathSegs[1:]
	}
	return len(pathSegs) == 0
}
