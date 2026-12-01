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
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// statusSink is where a run reports its status, picked once at startup by
// newStatusSink. Every method runs on the model's event loop, except close,
// which runs once after it.
type statusSink interface {
	// sync reports the rows and returns the command that writes anything
	// the renderer has to carry, or nil.
	sync(targets []*tuiTarget) tea.Cmd
	// summary is the record with no id, for View, or nil.
	summary() *tea.ProgramStatus
	// close clears everything this run reported, on quit.
	close()
}

// newStatusSink picks where status goes. RERUN_PROGRAM_STATUS=0 turns it off.
// herdr 0.9.5 sets HERDR_PANE_ID in its panes and drops OSC 7501, so its
// sidebar only hears the CLI; herdr-core sets HC_TERMINAL_ID and no HERDR_*
// variables, so a pane with both is herdr-core. Everywhere else gets OSC 7501,
// which terminals without it ignore. term is the terminal itself, for the
// last clear once the renderer has let go; notice shows a line in the stream.
func newStatusSink(getenv func(string) string, term io.Writer, notice func(string)) statusSink {
	switch {
	case getenv("RERUN_PROGRAM_STATUS") == "0":
		return noStatus{}
	case getenv("HERDR_PANE_ID") != "" && getenv("HC_TERMINAL_ID") == "":
		return newHerdrReporter(getenv("HERDR_PANE_ID"), runHerdr, func(err error) {
			notice("herdr status off: " + err.Error())
		})
	}
	return newProgramStatus(term)
}

// noStatus reports nothing: RERUN_PROGRAM_STATUS=0, and models built in tests.
type noStatus struct{}

func (noStatus) sync([]*tuiTarget) tea.Cmd   { return nil }
func (noStatus) summary() *tea.ProgramStatus { return nil }
func (noStatus) close()                      {}

// programStatus mirrors each row's build and health cells to the terminal as
// OSC 7501 program status: one record per row and cell under this run's
// subtree, for terminals that list them (Rex), and a summary in the record
// with no id, the only one herdr-core reads. It holds no state of its own
// beyond what it last reported: sync derives every record from the rows.
//
// The summary rides on View, so Bubble Tea writes it and re-sends it when the
// program resumes. The per-row records go out through tea.Raw, which Bubble
// Tea runs as concurrent commands that can arrive out of order; queued keeps
// them until a statusFlush takes them all, so an old error never lands after
// its clear.
type programStatus struct {
	term   io.Writer
	run    string
	active map[statusKey]statusRecord
	queued strings.Builder
	// whole is the summary View reports. It starts idle and never goes back
	// to none: clearing the record with no id clears every record in the pane.
	whole statusReport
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
	reportIdle        = statusReport{state: ansi.ProgramStateIdle}
)

func newProgramStatus(term io.Writer) *programStatus {
	return &programStatus{term: term, run: runID(), active: map[statusKey]statusRecord{}, whole: reportIdle}
}

func (s *programStatus) summary() *tea.ProgramStatus {
	return &tea.ProgramStatus{State: s.whole.state, App: "rerun", Message: s.whole.msg}
}

// take returns the queued records and empties the queue.
func (s *programStatus) take() string {
	q := s.queued.String()
	s.queued.Reset()
	return q
}

// statusFlush is what a tea.Raw carries: Bubble Tea formats it with fmt.Sprint
// when it writes the message, on the event loop, and String takes every record
// queued by then. A later flush finds the queue empty and writes nothing.
type statusFlush struct{ s *programStatus }

func (f statusFlush) String() string { return f.s.take() }

// runID names this run's subtree: two rerun instances watching the same target
// must not share records.
func runID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

// rowStatus is what a row's cells say. A compose row's health is its
// container's, not the service's, and a stopped row says nothing.
type rowStatus struct{ building, buildFailed, unhealthy bool }

func rowStatusOf(t *tuiTarget) rowStatus {
	if t.spec.Kind == composeKind || t.state == stateStopped {
		return rowStatus{}
	}
	return rowStatus{
		building:    t.building,
		buildFailed: !t.building && t.buildFailed,
		unhealthy:   t.runStarted && t.state.up() && t.health == healthUnhealthy,
	}
}

// build and health are the row's records; the zero report means none.
func (r rowStatus) build() statusReport {
	switch {
	case r.building:
		return reportBuilding
	case r.buildFailed:
		return reportBuildFailed
	}
	return statusReport{}
}

func (r rowStatus) health() statusReport {
	if r.unhealthy {
		return reportUnhealthy
	}
	return statusReport{}
}

// sync queues every record that changed since the last call and clears the
// ones no row holds any more, removed rows included, and returns the flush
// that writes them, or nil when nothing changed.
func (s *programStatus) sync(targets []*tuiTarget) tea.Cmd {
	s.whole = summarize(targets)
	want := make(map[statusKey]statusReport, 2*len(targets))
	for _, t := range targets {
		row := rowStatusOf(t)
		if build := row.build(); build != (statusReport{}) {
			want[statusKey{t.spec.Name, "build"}] = build
		}
		if health := row.health(); health != (statusReport{}) {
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
		return nil
	}
	byKey := func(a, b statusKey) int {
		return cmp.Or(cmp.Compare(a.target, b.target), cmp.Compare(a.topic, b.topic))
	}
	slices.SortFunc(clears, byKey)
	slices.SortFunc(reports, byKey)
	for _, k := range clears {
		s.queued.WriteString(ansi.ClearProgramStatusID(s.idFor(k)))
		delete(s.active, k)
	}
	for _, k := range reports {
		r := want[k]
		id := s.idFor(k)
		s.queued.WriteString(ansi.SetProgramStatus(ansi.ProgramStatus{
			State: r.state, ID: id, App: "rerun", Title: statusTitle(k.target), Message: r.msg,
		}))
		s.active[k] = statusRecord{id: id, last: r}
	}
	return tea.Raw(statusFlush{s})
}

// summarize is rerun as a whole, from the same cells the per-row records
// come from: an error names the failing targets, else anything building is
// working, else idle.
func summarize(targets []*tuiTarget) statusReport {
	var failed, unhealthy, building []string
	for _, t := range targets {
		row := rowStatusOf(t)
		if row.buildFailed {
			failed = append(failed, t.spec.Name)
		}
		if row.building {
			building = append(building, t.spec.Name)
		}
		if row.unhealthy {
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
	case len(building) > 3:
		return statusReport{ansi.ProgramStateWorking, fmt.Sprintf("Building %d targets", len(building))}
	case len(building) > 0:
		return statusReport{ansi.ProgramStateWorking, "Building " + strings.Join(building, ", ")}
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

// idFor is the record's id, computed once per target and key.
func (s *programStatus) idFor(k statusKey) string {
	if rec, ok := s.active[k]; ok {
		return rec.id
	}
	hash := sha256.Sum256([]byte(k.target))
	return fmt.Sprintf("rerun/%s/%x/%s", s.run, hash[:12], k.topic)
}

// close clears every record in the pane, on quit: the summary has no id, so
// it cannot be cleared alone, and Rex keeps a record after its program exits.
// The renderer is gone by then, so the clear goes to the terminal itself.
func (s *programStatus) close() {
	io.WriteString(s.term, ansi.ClearProgramStatus)
	clear(s.active)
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
