package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/golang-cz/rerun"
)

// Consume exactly one complete OSC frame, with no other bytes in the stream.
func takeStatus(t *testing.T, out *programStatus, topic, state string) map[string]string {
	t.Helper()
	frame := out.queued.String()
	body, start := strings.CutPrefix(frame, "\x1b]7501;")
	body, end := strings.CutSuffix(body, "\x07")
	if !start || !end || strings.ContainsRune(body, '\x1b') || len(frame) > 4096 {
		t.Fatalf("invalid frame: %q", frame)
	}
	fields := map[string]string{}
	for field := range strings.SplitSeq(body, ":") {
		key, value, ok := strings.Cut(field, "=")
		if !ok {
			t.Fatalf("invalid field %q", field)
		}
		fields[key] = value
	}
	if !regexp.MustCompile(`^rerun/[A-Za-z0-9_.+-]{1,32}/[A-Za-z0-9_.+-]{1,32}/`+topic+`$`).MatchString(fields["id"]) || fields["state"] != state {
		t.Fatalf("unexpected report: %q", fields)
	}
	if state != "clear" && fields["app"] != "rerun" {
		t.Fatalf("missing app: %q", fields)
	}
	return fields
}

// statusModel is a TUI that reports program status to out. apply feeds an
// event the way Update does, syncing the report after it.
func statusModel(t *testing.T, targets ...Target) (m *tuiModel, out *programStatus, apply func(event)) {
	t.Helper()
	m = newTestModel(t, targets...)
	out = newProgramStatus(io.Discard)
	m.progStatus = out
	apply = func(ev event) {
		m.applyEvent(ev)
		out.sync(m.targets)
	}
	return m, out, apply
}

func TestProgramStatusBuildAndHealth(t *testing.T) {
	m, out, apply := statusModel(t, Target{Name: "api", Build: "build", Health: "ping", Selected: true})
	now := m.now
	emit := func(ev event) { ev.target = "api"; apply(ev) }
	emit(event{kind: evStarted, at: now})
	emit(event{kind: evHealth, health: healthUnhealthy, runAt: now.Add(-time.Second)})
	emit(event{kind: evOutput, line: "build failed"})
	m.now = now.Add(time.Second)
	m.rebootTarget(0)
	emit(event{kind: evBuildStarted})
	build := takeStatus(t, out, "build", "working")["id"]
	emit(event{kind: evBuildFailed})
	takeStatus(t, out, "build", "error")
	// The failed rebuild left the old run up, so its probes still count.
	emit(event{kind: evHealth, health: healthUnhealthy, runAt: now})
	health := takeStatus(t, out, "health", "error")["id"]
	emit(event{kind: evHealth, health: healthUnhealthy, runAt: now})
	emit(event{kind: evBuildStarted})
	takeStatus(t, out, "build", "working")
	emit(event{kind: evBuildOK})
	if got := takeStatus(t, out, "build", "clear")["id"]; got != build {
		t.Fatalf("cleared %q instead of %q", got, build)
	}
	emit(event{kind: evHealth, health: healthHealthy, runAt: now})
	if got := takeStatus(t, out, "health", "clear")["id"]; got != health {
		t.Fatalf("cleared %q instead of %q", got, health)
	}
}

func TestProgramStatusCleanup(t *testing.T) {
	m, out, apply := statusModel(t, Target{Name: "a"}, Target{Name: "b"})
	emit := func(kind eventKind, target string) { apply(event{kind: kind, target: target}) }
	emit(evBuildStarted, "a")
	emit(evBuildStarted, "b")
	_ = out.queued.String()
	emit(evBuildCancelled, "a")
	a := takeStatus(t, out, "build", "clear")["id"]
	i := m.targetIndex("b")
	m.stopTarget(i)
	out.sync(m.targets)
	b := takeStatus(t, out, "build", "clear")["id"]
	if a == b {
		t.Fatal("targets share a record")
	}
	emit(evBuildFailed, "b") // queued before the runner processes the stop
	if out.queued.buf.Len() > 0 || m.targets[i].state != stateStopped || m.targets[i].buildFailed {
		t.Fatalf("a cancelled build's result reached a stopped row: %q, state %v", out.queued.String(), m.targets[i].state)
	}
	emit(evBuildFailed, "a")
	_ = out.queued.String()
	m.rebuildRows(&configChange{})
	out.sync(m.targets)
	takeStatus(t, out, "build", "clear")
	emit(evBuildFailed, "a") // retired target
	if out.queued.buf.Len() > 0 {
		t.Fatalf("unexpected report after removal: %q", out.queued.String())
	}
}

func TestProgramStatusStartBeforeStopAck(t *testing.T) {
	m, out, apply := statusModel(t, target("api"))
	r := m.targets[0].runner
	apply(event{kind: evStarted, target: "api", at: m.now})
	press(m, "s")
	stop := nextCtrl(t, r)
	m.now = m.now.Add(time.Minute)
	press(m, " ")
	if got := queuedCtrl(t, r); got != ctrlStart {
		t.Fatalf("control = %v, want start", got)
	}
	if !m.targets[0].lastStart.Equal(m.now) {
		t.Fatal("the stopped run's uptime carried into the next one")
	}
	apply(event{kind: evBuildFailed, target: "api"}) // queued before the stop was processed
	apply(event{kind: evRunnerErr, target: "api", err: fmt.Errorf("old spawn failed")})
	r.handleControl(t.Context(), stop)
	apply(<-m.events)
	apply(event{kind: evBuildStarted, target: "api"})
	takeStatus(t, out, "build", "working")
	press(m, "s")
	if got := queuedCtrl(t, r); got != ctrlStop {
		t.Fatalf("control = %v, want stop during replacement build", got)
	}
	takeStatus(t, out, "build", "clear")
}

func TestProgramStatusRejectedStopKeepsBuild(t *testing.T) {
	m, out, apply := statusModel(t, target("api"))
	apply(event{kind: evBuildStarted, target: "api"})
	takeStatus(t, out, "build", "working")
	for m.targets[0].runner.control(ctrlReboot) {
	}
	m.stopTarget(0)
	out.sync(m.targets)
	if out.queued.buf.Len() > 0 || !m.targets[0].building {
		t.Fatal("a rejected stop cleared the build")
	}
}

func TestProgramStatusRetryAfterSpawnFailure(t *testing.T) {
	m, out, apply := statusModel(t, target("api"))
	apply(event{kind: evStarted, target: "api", at: m.now})
	apply(event{kind: evHealth, target: "api", runAt: m.now, health: healthUnhealthy})
	takeStatus(t, out, "health", "error")
	apply(event{kind: evRunnerErr, target: "api", err: fmt.Errorf("spawn failed")})
	takeStatus(t, out, "health", "clear")
	m.rebootTarget(0)
	out.sync(m.targets)
	if out.queued.buf.Len() > 0 {
		t.Fatal("retry reported the previous process's health")
	}
}

func TestProgramStatusReloadDropsBuild(t *testing.T) {
	spec := Target{Name: "api", Build: "old", Start: startManual}
	m, out, apply := statusModel(t, spec)
	spec.Build = "replacement"
	apply(event{kind: evBuildStarted, target: "api"})
	takeStatus(t, out, "build", "working")
	m.rebuildRows(&configChange{targets: []Target{spec}, runners: m.group.runners})
	out.sync(m.targets)
	if out.queued.buf.Len() > 0 {
		t.Fatalf("reconciliation cleared an ongoing build: %q", out.queued.String())
	}

	spec.Build = ""
	r := m.targets[0].runner
	r.build = &buildJob{} // the replacement build still in flight
	r.handleControl(t.Context(), ctrlMsg{kind: ctrlSpec, target: &spec})
	apply(<-m.events)
	takeStatus(t, out, "build", "clear")
}

func TestProgramStatusReloadDropsFailedBuild(t *testing.T) {
	spec := Target{Name: "api", Build: "old", Start: startManual}
	m, out, apply := statusModel(t, spec)
	apply(event{kind: evBuildFailed, target: "api"})
	takeStatus(t, out, "build", "error")
	spec.Build = ""
	m.targets[0].runner.handleControl(t.Context(), ctrlMsg{kind: ctrlSpec, target: &spec})
	select {
	case ev := <-m.events:
		apply(ev)
	default:
		t.Fatal("removing the build step did not retire its failed result")
	}
	takeStatus(t, out, "build", "clear")
}

func TestProgramStatusDoesNotInferComposeServiceHealth(t *testing.T) {
	m, out, apply := statusModel(t, Target{Name: "db", Kind: composeKind})
	apply(event{kind: evStarted, target: "db", at: m.now})
	apply(event{kind: evHealth, target: "db", runAt: m.now, health: healthUnhealthy})
	if out.queued.buf.Len() > 0 {
		t.Fatalf("reported container health as service health: %q", out.queued.String())
	}
}

func TestProgramStatusWireLimitsAndShutdown(t *testing.T) {
	var quit bytes.Buffer
	s := newProgramStatus(&quit)
	name := "a/\x1b:\x07\x80" + strings.Repeat("界", 100)
	rows := []*tuiTarget{{spec: Target{Name: name}, state: stateExited, buildFailed: true}}
	if s.sync(rows) == nil {
		t.Fatal("queued records but no command to write them")
	}
	fields := takeStatus(t, s, "build", "error")
	if s.sync(rows) != nil {
		t.Fatal("an unchanged sync still asks for a write")
	}
	title, err := base64.StdEncoding.DecodeString(fields["title"])
	if err != nil || len(title) > 192 || !utf8.Valid(title) || !strings.HasPrefix(string(title), "a/:") || printable(string(title), false) != string(title) {
		t.Fatalf("invalid title: %q (%v)", title, err)
	}
	if fields["msg"] != base64.StdEncoding.EncodeToString([]byte("Build failed")) {
		t.Fatalf("bad message %q", fields["msg"])
	}
	s.close()
	if got, want := quit.String(), ansi.ClearProgramStatusID("rerun/"+s.run)+ansi.ClearProgramStatus; got != want {
		t.Fatalf("shutdown output %q, want %q", got, want)
	}
}

// The queue keeps report order however the tea.Raw commands carrying it are
// scheduled: the first write takes everything, later ones find it empty.
func TestStatusFlushKeepsOrderAcrossWrites(t *testing.T) {
	m, out, _ := statusModel(t, target("api"))
	m.applyEvent(event{kind: evBuildStarted, target: "api"})
	first := out.sync(m.targets)
	m.applyEvent(event{kind: evBuildFailed, target: "api"})
	second := out.sync(m.targets)
	if first == nil || second == nil {
		t.Fatal("a sync with records returned no command")
	}
	raw := func(c tea.Cmd) string { return fmt.Sprint(c().(tea.RawMsg).Msg) }
	got := raw(second) + raw(first) // the later command runs first
	if strings.Index(got, "state=working") > strings.Index(got, "state=error") || strings.Count(got, "\x1b]7501;") != 2 {
		t.Fatalf("records out of order: %q", got)
	}
	if out.queued.buf.Len() > 0 {
		t.Fatal("records left behind")
	}
}

func TestPendingStopDrainKeepsOutputDropsRunState(t *testing.T) {
	m := newTestModel(t, target("api"))
	row := m.targets[0]
	m.applyEvent(event{kind: evStarted, target: "api", at: m.now})
	press(m, "s")
	if row.pendingStops != 1 {
		t.Fatalf("pendingStops = %d, want 1", row.pendingStops)
	}
	lines := len(row.lines)
	m.applyEvent(event{kind: evChanged, target: "api", change: rerun.ChangeSet{FirstFile: "a.go", Files: map[string]struct{}{"a.go": {}}}, restarts: true})
	m.applyEvent(event{kind: evLoop, target: "api", line: "a.go", files: []string{"a.go"}})
	m.applyEvent(event{kind: evOutput, target: "api", line: "late line"})
	if got := row.lastChange; got.FirstFile != "" || len(got.Files) != 0 {
		t.Fatalf("a change landed on the stopped row: %+v", got)
	}
	if row.restartBatch != 0 || row.loopFile != "" {
		t.Fatalf("a stopped run's event landed: restart %d, loop %q", row.restartBatch, row.loopFile)
	}
	if n := len(row.lines); n != lines+1 || row.lines[n-1].text != "late line" {
		t.Fatalf("shutdown output did not land in the pane: %d lines added", n-lines)
	}
	if row.state != stateStopped || row.exitLabel != "" {
		t.Fatalf("state = %v %q, want stopped", row.state, row.exitLabel)
	}
}

func TestPendingStopDrainShowsWatcherErr(t *testing.T) {
	m := newTestModel(t, target("api"))
	m.applyEvent(event{kind: evStarted, target: "api", at: m.now})
	press(m, "s")
	m.applyEvent(event{kind: evWatcherErr, target: "api", err: errors.New("too many open files")})
	if !strings.Contains(m.notice, "watcher error: too many open files") || !m.noticeErr {
		t.Fatalf("notice = %q (err %v), want the watcher error", m.notice, m.noticeErr)
	}
}

func TestPendingStopDrainRunnerErrShowsNoticeKeepsState(t *testing.T) {
	m := newTestModel(t, target("api"))
	row := m.targets[0]
	m.applyEvent(event{kind: evStarted, target: "api", at: m.now})
	press(m, "s")
	m.applyEvent(event{kind: evRunnerErr, target: "api", err: errors.New("old spawn failed")})
	if !strings.Contains(m.notice, "old spawn failed") || !m.noticeErr {
		t.Fatalf("notice = %q (err %v), want the spawn error", m.notice, m.noticeErr)
	}
	if row.state != stateStopped || row.exitLabel != "" {
		t.Fatalf("state = %v %q, want stopped", row.state, row.exitLabel)
	}
}

func TestStopAckNeverGoesNegative(t *testing.T) {
	m := newTestModel(t, target("api"))
	row := m.targets[0]
	m.applyEvent(event{kind: evStarted, target: "api", at: m.now})
	press(m, "s")
	if row.pendingStops != 1 {
		t.Fatalf("pendingStops = %d, want 1", row.pendingStops)
	}
	m.applyEvent(event{kind: evStopAck, target: "api"})
	m.applyEvent(event{kind: evStopAck, target: "api"}) // duplicate, or a late one
	if row.pendingStops != 0 {
		t.Fatalf("pendingStops = %d, want 0", row.pendingStops)
	}
}

func TestProgramStatusRunNamespace(t *testing.T) {
	one, two := newProgramStatus(io.Discard), newProgramStatus(io.Discard)
	if one.run == two.run {
		t.Fatalf("both runs use the namespace %q", one.run)
	}
	rows := []*tuiTarget{{spec: Target{Name: "api"}, state: stateExited, buildFailed: true}}
	one.sync(rows)
	two.sync(rows)
	if id := takeStatus(t, one, "build", "error")["id"]; !strings.HasPrefix(id, "rerun/"+one.run+"/") {
		t.Fatalf("id %q is outside this run's subtree", id)
	}
	if id := takeStatus(t, two, "build", "error")["id"]; !strings.HasPrefix(id, "rerun/"+two.run+"/") {
		t.Fatalf("id %q is outside this run's subtree", id)
	}
}

func TestSummarize(t *testing.T) {
	building := func(name string) *tuiTarget { return &tuiTarget{spec: Target{Name: name}, building: true} }
	failed := func(name string) *tuiTarget { return &tuiTarget{spec: Target{Name: name}, buildFailed: true} }
	unhealthy := func(name string) *tuiTarget {
		return &tuiTarget{spec: Target{Name: name}, state: stateRunning, runStarted: true, health: healthUnhealthy}
	}
	for _, tc := range []struct {
		name string
		rows []*tuiTarget
		want statusReport
	}{
		{"none", nil, reportIdle},
		{"all quiet", []*tuiTarget{{spec: Target{Name: "api"}, state: stateRunning}}, reportIdle},
		{"one building", []*tuiTarget{building("api")}, statusReport{"working", "Building api"}},
		{"three building", []*tuiTarget{building("a"), building("b"), building("c")}, statusReport{"working", "Building a, b, c"}},
		{"many building", []*tuiTarget{building("a"), building("b"), building("c"), building("d")}, statusReport{"working", "Building a, b and 2 more"}},
		{"failure beats building", []*tuiTarget{building("web"), failed("api")}, statusReport{"error", "api: build failed"}},
		{"unhealthy", []*tuiTarget{unhealthy("api")}, statusReport{"error", "api: health check failed"}},
		{"both", []*tuiTarget{failed("a"), unhealthy("b")}, statusReport{"error", "a: build failed; b: health check failed"}},
		{"many failed", []*tuiTarget{failed("a"), failed("b"), failed("c"), failed("d")}, statusReport{"error", "a, b and 2 more: build failed"}},
		{"compose and stopped rows report nothing", []*tuiTarget{
			{spec: Target{Name: "db", Kind: composeKind}, buildFailed: true},
			{spec: Target{Name: "api"}, state: stateStopped, buildFailed: true},
		}, reportIdle},
	} {
		if got := summarize(rowReports(tc.rows)); got != tc.want {
			t.Errorf("%s: summarize = %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

// The summary rides on the view as the record with no id, starts idle so it
// never has to go back to none, and follows the rows.
func TestProgramStatusSummaryInView(t *testing.T) {
	m, _, apply := statusModel(t, target("api"))
	want := func(state tea.ProgramState, msg string) {
		t.Helper()
		got := m.View().ProgramStatus
		if got == nil || got.ID != "" || got.App != "rerun" || got.State != state || got.Message != msg {
			t.Fatalf("view status = %+v, want %s %q", got, state, msg)
		}
	}
	if got := m.View().ProgramStatus; got != nil {
		t.Fatalf("a quiet run published %+v before any summary", got)
	}
	apply(event{kind: evBuildStarted, target: "api"})
	want(tea.ProgramStateWorking, "Building api")
	apply(event{kind: evBuildFailed, target: "api"})
	want(tea.ProgramStateError, "api: build failed")
	apply(event{kind: evBuildStarted, target: "api"})
	apply(event{kind: evBuildOK, target: "api"})
	want(tea.ProgramStateIdle, "")

	m.progStatus = nil
	if got := m.View().ProgramStatus; got != nil {
		t.Fatalf("status off still reports %+v", got)
	}
}

func TestStopTargetClearsHealth(t *testing.T) {
	m := newTestModel(t, target("api"))
	row := m.targets[0]
	row.state, row.runStarted, row.health = stateRunning, true, healthUnhealthy
	m.stopTarget(0)
	if row.health != "" {
		t.Fatalf("a stopped row kept health %q", row.health)
	}
}

// Close clears only this run's subtree, and nothing if it never reported.
func TestProgramStatusCloseClearsOnlyItsSubtree(t *testing.T) {
	var term, quiet bytes.Buffer
	one, two := newProgramStatus(&term), newProgramStatus(io.Discard)
	rows := []*tuiTarget{{spec: Target{Name: "api"}, state: stateExited, buildFailed: true}}
	one.sync(rows)
	two.sync(rows)
	one.close()
	got := term.String()
	if strings.Contains(got, two.run) || !strings.HasPrefix(got, ansi.ClearProgramStatusID("rerun/"+one.run)) {
		t.Fatalf("shutdown output %q, want only this run's subtree first", got)
	}
	newProgramStatus(&quiet).close()
	if quiet.Len() != 0 {
		t.Fatalf("a run that reported nothing wrote %q on quit", quiet.String())
	}
}

// The terminal may have lost the records during a suspend, so resume sends them again.
func TestProgramStatusResumeResendsRecords(t *testing.T) {
	m, out, apply := statusModel(t, target("api"))
	apply(event{kind: evBuildStarted, target: "api"})
	first := takeStatus(t, out, "build", "working")["id"]
	m.Update(tea.ResumeMsg{})
	if got := takeStatus(t, out, "build", "working")["id"]; got != first {
		t.Fatalf("resent %q, want the same record %q", got, first)
	}
}

// An id the protocol rejects is not stored, so a later sync can still report it.
func TestProgramStatusRetriesRejectedRecord(t *testing.T) {
	s := newProgramStatus(io.Discard)
	s.run = strings.Repeat("a", 200) // every id built from it is over the protocol's length limit
	rows := []*tuiTarget{{spec: Target{Name: "api"}, state: stateExited, buildFailed: true}}
	s.sync(rows)
	if len(s.active) != 0 || s.queued.buf.Len() != 0 {
		t.Fatalf("stored a record the protocol rejected: %+v", s.active)
	}
	s.run = runID()
	s.sync(rows)
	takeStatus(t, s, "build", "error")
}
