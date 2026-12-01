package main

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// statusQueue holds OSC 7501 records until the renderer writes them. sync
// appends on the model's event loop; String empties the queue when Bubble Tea
// writes a tea.Raw carrying it, also on the event loop. Whichever RawMsg runs
// first writes everything queued so far, in order, so the async tea.Raw
// commands can never put an old error after its clear.
type statusQueue struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (q *statusQueue) Write(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.buf.Write(p)
}

// String returns the queued records and empties the queue.
func (q *statusQueue) String() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	s := q.buf.String()
	q.buf.Reset()
	return s
}

func (q *statusQueue) pending() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.buf.Len() > 0
}

// programStatus mirrors each row's build and health cells to the terminal as
// OSC 7501 program status. It holds no state of its own beyond what it last
// reported: sync derives every record from the rows.
type programStatus struct {
	out    *statusQueue
	run    string
	active map[statusKey]statusRecord
}

type statusKey struct{ target, topic string }

type statusReport struct {
	state ansi.ProgramState
	msg   string
}

// statusRecord is the id a record was reported under, so a change reuses it
// instead of hashing the target again.
type statusRecord struct {
	id   string
	last statusReport
}

var (
	reportBuilding    = statusReport{ansi.ProgramStateWorking, "Building"}
	reportBuildFailed = statusReport{ansi.ProgramStateError, "Build failed"}
	reportUnhealthy   = statusReport{ansi.ProgramStateError, "Health check failed"}
)

func newProgramStatus() *programStatus {
	return &programStatus{out: &statusQueue{}, run: runID(), active: map[statusKey]statusRecord{}}
}

// cmd hands the queued records to the renderer, or is nil when none are queued.
func (s *programStatus) cmd() tea.Cmd {
	if s == nil || !s.out.pending() {
		return nil
	}
	return tea.Raw(s.out)
}

// runID names this run's subtree: two rerun instances watching the same target
// must not share records.
func runID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

// rowReports is what a row's cells say. A compose row's health is its
// container's, not the service's, and a stopped row reports nothing.
// The zero report means none.
func rowReports(t *tuiTarget) (build, health statusReport) {
	if t.spec.Kind == composeKind || t.state == stateStopped {
		return
	}
	switch {
	case t.building:
		build = reportBuilding
	case t.buildFailed:
		build = reportBuildFailed
	}
	if t.runStarted && t.state.up() && t.health == healthUnhealthy {
		health = reportUnhealthy
	}
	return
}

// sync reports every record that changed since the last call and clears the
// ones no row holds any more, removed rows included. It runs on the model's
// event loop, not in a tea.Cmd: asynchronous writes could put an old error after its clear.
func (s *programStatus) sync(targets []*tuiTarget) {
	if s == nil {
		return
	}
	if s.active == nil {
		s.active = map[statusKey]statusRecord{}
	}
	want := make(map[statusKey]statusReport, 2*len(targets))
	for _, t := range targets {
		build, health := rowReports(t)
		if build != (statusReport{}) {
			want[statusKey{t.spec.Name, "build"}] = build
		}
		if health != (statusReport{}) {
			want[statusKey{t.spec.Name, "health"}] = health
		}
	}
	// Only what changed pays for a flag lookup, a sort, or a hash. An idle
	// spinner tick sends nothing.
	var clears, reports []statusKey
	for k := range s.active {
		if _, ok := want[k]; !ok {
			clears = append(clears, k)
		}
	}
	for k, r := range want {
		if rec, ok := s.active[k]; !ok || rec.last != r {
			reports = append(reports, k)
		}
	}
	if len(clears) == 0 && len(reports) == 0 {
		return
	}
	byKey := func(a, b statusKey) int {
		return cmp.Or(cmp.Compare(a.target, b.target), cmp.Compare(a.topic, b.topic))
	}
	slices.SortFunc(clears, byKey)
	slices.SortFunc(reports, byKey)
	for _, k := range clears {
		io.WriteString(s.out, ansi.ClearProgramStatusID(s.idFor(k)))
		delete(s.active, k)
	}
	for _, k := range reports {
		r := want[k]
		id := s.idFor(k)
		io.WriteString(s.out, ansi.SetProgramStatus(ansi.ProgramStatus{
			State: r.state, ID: id, App: "rerun", Title: statusTitle(k.target), Message: r.msg,
		}))
		s.active[k] = statusRecord{id: id, last: r}
	}
}

// idFor is the record's id, computed once per target and key.
func (s *programStatus) idFor(k statusKey) string {
	if rec, ok := s.active[k]; ok {
		return rec.id
	}
	hash := sha256.Sum256([]byte(k.target))
	return fmt.Sprintf("rerun/%s/%x/%s", s.run, hash[:12], k.topic)
}

// close clears this run's subtree to w, on quit. The renderer is gone by then,
// so w is the terminal itself.
func (s *programStatus) close(w io.Writer) {
	if s != nil && len(s.active) > 0 {
		io.WriteString(w, ansi.ClearProgramStatusID("rerun/"+s.run))
		clear(s.active)
	}
}

// statusTitle is the target name as printable UTF-8 of at most 192 bytes.
func statusTitle(name string) string {
	title := printable(name, false)
	if len(title) <= 192 {
		return title
	}
	n := 192
	for n > 0 && !utf8.RuneStart(title[n]) {
		n--
	}
	return title[:n]
}
