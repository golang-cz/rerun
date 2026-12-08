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

// rowReport is one row's build and health; records and summary both derive from it.
type rowReport struct {
	target        string
	build, health statusReport
}

// rowReports reads every row once. A compose row's health is its container's, not the service's.
func rowReports(targets []*tuiTarget) []rowReport {
	rows := make([]rowReport, len(targets))
	for i, t := range targets {
		rows[i].target = t.spec.Name
		if t.spec.Kind == composeKind || t.state == stateStopped {
			continue
		}
		switch {
		case t.building:
			rows[i].build = reportBuilding
		case t.buildFailed:
			rows[i].build = reportBuildFailed
		}
		if t.runStarted && t.state.up() && t.health == healthUnhealthy {
			rows[i].health = reportUnhealthy
		}
	}
	return rows
}

// summarize is rerun as a whole: an error names the failing targets, else anything building is working.
func summarize(rows []rowReport) statusReport {
	var failed, unhealthy, building []string
	for _, r := range rows {
		switch r.build {
		case reportBuildFailed:
			failed = append(failed, r.target)
		case reportBuilding:
			building = append(building, r.target)
		}
		if r.health == reportUnhealthy {
			unhealthy = append(unhealthy, r.target)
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
	active map[statusKey]statusRecord
	// queued carries the per-row records through tea.Raw; the summary rides on View instead.
	queued *statusQueue
	// whole is the summary View reports; it starts idle.
	whole statusReport
	// anyRecord and anySummary tell close what the terminal may still hold.
	anyRecord, anySummary bool
	// herdr, inside herdr 0.9.5, also gets the summary through its CLI.
	herdr *herdrReporter
}

type statusKey struct{ target, topic string }

// statusRecord keeps the id a record was reported under, so a change reuses it.
type statusRecord struct {
	id   string
	last statusReport
}

func newProgramStatus(term io.Writer) *programStatus {
	return &programStatus{
		term: term, run: runID(), active: map[statusKey]statusRecord{},
		queued: &statusQueue{}, whole: reportIdle,
	}
}

func (s *programStatus) summary() *tea.ProgramStatus {
	// Nil until a summary was published: a nil later would make Bubble Tea clear the pane.
	if s == nil || !s.anySummary {
		return nil
	}
	return &tea.ProgramStatus{State: s.whole.state, App: "rerun", Message: s.whole.msg}
}

// statusQueue holds records until a tea.Raw writes them, in order.
type statusQueue struct {
	buf strings.Builder
}

func (q *statusQueue) add(seq string) {
	q.buf.WriteString(seq)
}

func (q *statusQueue) String() string {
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
	rows := rowReports(targets)
	s.whole = summarize(rows)
	if s.whole != reportIdle {
		s.anySummary = true
	}
	if s.herdr != nil {
		s.herdr.report(s.whole)
	}
	want := make(map[statusKey]statusReport, 2*len(rows))
	for _, r := range rows {
		if r.build != (statusReport{}) {
			want[statusKey{r.target, "build"}] = r.build
		}
		if r.health != (statusReport{}) {
			want[statusKey{r.target, "health"}] = r.health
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
		s.queued.add(ansi.ClearProgramStatusID(s.idFor(k)))
		delete(s.active, k)
	}
	for _, k := range reports {
		r := want[k]
		id := s.idFor(k)
		seq := ansi.SetProgramStatus(ansi.ProgramStatus{
			State: r.state, ID: id, App: "rerun", Title: statusTitle(k.target), Message: r.msg,
		})
		// An id or state the protocol rejects is not stored, so the next sync retries it.
		if seq == "" {
			continue
		}
		s.queued.add(seq)
		s.active[k] = statusRecord{id: id, last: r}
		s.anyRecord = true
	}
	return tea.Raw(s.queued)
}

// idFor is the record's id: stable per run, target and topic, so a resume re-sends the same ids.
func (s *programStatus) idFor(k statusKey) string {
	if rec, ok := s.active[k]; ok {
		return rec.id
	}
	hash := sha256.Sum256([]byte(k.target))
	return fmt.Sprintf("rerun/%s/%x/%s", s.run, hash[:12], k.topic)
}

// resume forgets the records so the next sync re-sends them: suspend may have cost the terminal its copies.
func (s *programStatus) resume() {
	if s == nil {
		return
	}
	clear(s.active)
}

// close clears this run's records on quit, straight to term: the renderer is gone by then.
func (s *programStatus) close() {
	if s == nil {
		return
	}
	if s.anyRecord {
		io.WriteString(s.term, ansi.ClearProgramStatusID("rerun/"+s.run))
	}
	// The no-id clear wipes every record in the pane, so it goes only if we published a summary.
	if s.anySummary {
		io.WriteString(s.term, ansi.ClearProgramStatus)
	}
	if s.herdr != nil {
		s.herdr.close()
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
