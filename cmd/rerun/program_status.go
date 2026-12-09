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

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// newProgramStatusFromEnv returns nil when RERUN_PROGRAM_STATUS=0.
// herdr 0.9.5 swallows OSC 7501, so it also gets the summary via its CLI.
// herdr-core sets HC_TERMINAL_ID, which tells it apart from herdr 0.9.5.
func newProgramStatusFromEnv(getenv func(string) string, term io.Writer, notice func(string)) *programStatus {
	if getenv("RERUN_PROGRAM_STATUS") == "0" {
		return nil
	}
	s := newProgramStatus(term)
	if pane := getenv("HERDR_PANE_ID"); pane != "" && getenv("HC_TERMINAL_ID") == "" {
		s.herdr = newHerdrReporter(pane, runHerdr, func(err error) {
			notice("herdr status off: " + err.Error())
		})
	}
	return s
}

type statusReport struct {
	state ansi.ProgramState
	msg   string
}

var (
	reportBuilding    = statusReport{ansi.ProgramStateWorking, "Building"}
	reportBuildFailed = statusReport{ansi.ProgramStateError, "Build failed"}
	reportUnhealthy   = statusReport{ansi.ProgramStateError, "Health check failed"}
	reportIdle        = statusReport{state: ansi.ProgramStateIdle}
)

// targetStatus excludes stopped rows and compose rows (their health belongs to the container).
func targetStatus(t *tuiTarget) (build, health statusReport) {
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

// summarize reports errors before builds in progress, naming the affected targets.
func summarize(targets []*tuiTarget) statusReport {
	var failed, unhealthy, building []string
	for _, t := range targets {
		build, health := targetStatus(t)
		switch build {
		case reportBuildFailed:
			failed = append(failed, t.spec.Name)
		case reportBuilding:
			building = append(building, t.spec.Name)
		}
		if health == reportUnhealthy {
			unhealthy = append(unhealthy, t.spec.Name)
		}
	}
	var errs []string
	if len(failed) > 0 {
		errs = append(errs, nameList(failed)+": build failed")
	}
	if len(unhealthy) > 0 {
		errs = append(errs, nameList(unhealthy)+": health check failed")
	}
	switch {
	case len(errs) > 0:
		return statusReport{ansi.ProgramStateError, strings.Join(errs, "; ")}
	case len(building) > 0:
		return statusReport{ansi.ProgramStateWorking, "Building " + nameList(building)}
	}
	return reportIdle
}

// nameList names up to three targets, then counts the rest.
func nameList(names []string) string {
	if len(names) <= 3 {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(names[:2], ", "), len(names)-2)
}

// programStatus mirrors each row's build and health to the terminal as OSC 7501; nil reports nothing.
type programStatus struct {
	term   io.Writer
	run    string
	active map[statusKey]statusReport
	// queued carries the per-row records through tea.Raw; the summary rides on View instead.
	queued statusQueue
	// whole stays zero until the first non-idle summary.
	whole statusReport
	// herdr, inside herdr 0.9.5, also gets the summary through its CLI.
	herdr *herdrReporter
}

type statusKey struct{ target, topic string }

func newProgramStatus(term io.Writer) *programStatus {
	return &programStatus{term: term, run: runID(), active: make(map[statusKey]statusReport)}
}

func (s *programStatus) summary() *tea.ProgramStatus {
	// Nil until a summary was published: a nil later would make Bubble Tea clear the pane.
	if s == nil || s.whole == (statusReport{}) {
		return nil
	}
	return &tea.ProgramStatus{State: s.whole.state, App: "rerun", Message: s.whole.msg}
}

// statusQueue holds records in sync order even if tea.Raw commands arrive out of order.
// String drains the queue: only the terminal writer should format it, never a logger or filter.
type statusQueue struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (q *statusQueue) add(seq string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.buf.WriteString(seq)
}

func (q *statusQueue) empty() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.buf.Len() == 0
}

func (q *statusQueue) String() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.buf.String()
	q.buf.Reset()
	return out
}

// runID names this run's subtree; two rerun instances on one target must not share records.
func runID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

// sync queues the records that changed and returns the Raw that writes them, or nil.
func (s *programStatus) sync(targets []*tuiTarget) tea.Cmd {
	if s == nil {
		return nil
	}
	next := summarize(targets)
	if s.whole != (statusReport{}) || next != reportIdle {
		s.whole = next
		if s.herdr != nil {
			s.herdr.report(next)
		}
	}
	if next == reportIdle && len(s.active) == 0 {
		return nil
	}
	want := make(map[statusKey]statusReport)
	for _, t := range targets {
		build, health := targetStatus(t)
		if build != (statusReport{}) {
			want[statusKey{t.spec.Name, "build"}] = build
		}
		if health != (statusReport{}) {
			want[statusKey{t.spec.Name, "health"}] = health
		}
	}
	// Only what changed pays for a sort or a hash. An idle spinner tick sends nothing.
	var clears, reports []statusKey
	for k := range s.active {
		if _, ok := want[k]; !ok {
			clears = append(clears, k)
		}
	}
	for k, r := range want {
		if s.active[k] != r {
			reports = append(reports, k)
		}
	}
	if len(clears) == 0 && len(reports) == 0 {
		return nil
	}
	byKey := func(a, b statusKey) int {
		return cmp.Or(cmp.Compare(a.target, b.target), cmp.Compare(a.topic, b.topic))
	}
	slices.SortFunc(clears, byKey)
	slices.SortFunc(reports, byKey)
	for _, k := range clears {
		s.queued.add(ansi.ClearProgramStatusID(s.idFor(k)))
		delete(s.active, k)
	}
	for _, k := range reports {
		r := want[k]
		seq := ansi.SetProgramStatus(ansi.ProgramStatus{
			State: r.state, ID: s.idFor(k), App: "rerun", Title: k.target, Message: r.msg,
		})
		// An id or state the protocol rejects is not stored, so the next sync retries it.
		if seq == "" {
			continue
		}
		s.queued.add(seq)
		s.active[k] = r
	}
	if s.queued.empty() {
		return nil
	}
	return tea.Raw(&s.queued)
}

func (s *programStatus) idFor(k statusKey) string {
	hash := sha256.Sum256([]byte(k.target))
	return fmt.Sprintf("rerun/%s/%x/%s", s.run, hash[:12], k.topic)
}

// close clears the pane-wide summary and all per-target records after the renderer exits.
func (s *programStatus) close() {
	if s == nil {
		return
	}
	if s.whole != (statusReport{}) {
		io.WriteString(s.term, ansi.ClearProgramStatus)
	}
	if s.herdr != nil {
		s.herdr.close()
	}
}
