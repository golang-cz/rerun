package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestNewProgramStatusFromEnv(t *testing.T) {
	kindOf := func(s *programStatus) string {
		switch {
		case s == nil:
			return "off"
		case s.herdr != nil:
			return "osc+herdr"
		}
		return "osc"
	}
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"plain terminal", nil, "osc"},
		{"opt out", map[string]string{"RERUN_PROGRAM_STATUS": "0"}, "off"},
		{"opt out beats herdr", map[string]string{"RERUN_PROGRAM_STATUS": "0", "HERDR_PANE_ID": "p1"}, "off"},
		{"other values keep it on", map[string]string{"RERUN_PROGRAM_STATUS": "false"}, "osc"},
		{"herdr 0.9.5", map[string]string{"HERDR_PANE_ID": "p1"}, "osc+herdr"},
		{"herdr-core", map[string]string{"HC_TERMINAL_ID": "t1", "HC_SESSION": "work"}, "osc"},
		{"herdr-core inside a herdr pane", map[string]string{"HERDR_PANE_ID": "p1", "HC_TERMINAL_ID": "t1"}, "osc"},
	} {
		s := newProgramStatusFromEnv(func(k string) string { return tc.env[k] }, io.Discard, func(string) {})
		if got := kindOf(s); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
		s.close() // a herdr reporter that never reported releases nothing
	}
}

// fakeHerdr records herdr commands. With gate set, each call announces itself
// on entered and then waits for the gate to open.
type fakeHerdr struct {
	mu      sync.Mutex
	calls   [][]string
	gate    chan struct{}
	entered chan struct{}
	fail    error
	seen    chan struct{}
}

func newFakeHerdr() *fakeHerdr {
	return &fakeHerdr{seen: make(chan struct{}, 64), entered: make(chan struct{}, 64)}
}

func (f *fakeHerdr) run(_ context.Context, args ...string) error {
	if f.gate != nil {
		f.entered <- struct{}{}
		<-f.gate
	}
	f.mu.Lock()
	f.calls = append(f.calls, args)
	f.mu.Unlock()
	f.seen <- struct{}{}
	return f.fail
}

func (f *fakeHerdr) wait(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-f.seen:
		case <-time.After(5 * time.Second):
			t.Fatal("herdr was not called")
		}
	}
}

func (f *fakeHerdr) snapshot() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

func flag(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestHerdrReporterReportsAndReleases(t *testing.T) {
	f := newFakeHerdr()
	h := newHerdrReporter("p7", f.run, func(error) {})
	h.report(statusReport{"working", "Building api"})
	f.wait(t, 1)
	h.report(statusReport{"working", "Building api"}) // unchanged: nothing sent
	h.report(statusReport{"error", "api: build failed"})
	f.wait(t, 1)
	h.report(reportIdle)
	f.wait(t, 1)
	h.close()
	h.close() // a repeated close must not release twice
	calls := f.snapshot()
	if len(calls) != 4 {
		t.Fatalf("got %d calls, want 4: %q", len(calls), calls)
	}
	want := []struct{ cmd, state, msg string }{
		{"report-agent", "working", "Building api"},
		{"report-agent", "blocked", "api: build failed"},
		{"report-agent", "idle", ""},
		{"release-agent", "", ""},
	}
	var lastSeq int64
	for i, c := range calls {
		w := want[i]
		if c[0] != "pane" || c[1] != w.cmd || c[len(c)-1] != "p7" ||
			flag(c, "--source") != "rerun" || flag(c, "--agent") != "rerun" ||
			flag(c, "--state") != w.state || flag(c, "--message") != w.msg {
			t.Fatalf("call %d = %q, want %+v", i, c, w)
		}
		seq, err := strconv.ParseInt(flag(c, "--seq"), 10, 64)
		if err != nil || seq <= lastSeq {
			t.Fatalf("seq %q did not rise past %d", flag(c, "--seq"), lastSeq)
		}
		lastSeq = seq
	}
	if slices.Contains(calls[2], "--message") {
		t.Fatalf("an empty message was sent: %q", calls[2])
	}
}

// States that change while a call runs collapse into the newest one.
func TestHerdrReporterLatestWins(t *testing.T) {
	f := newFakeHerdr()
	f.gate = make(chan struct{})
	h := newHerdrReporter("p1", f.run, func(error) {})
	h.report(statusReport{"working", "Building a"})
	<-f.entered // the worker took it and is inside the call
	h.report(statusReport{"working", "Building a, b"})
	h.report(statusReport{"error", "a: build failed"})
	close(f.gate)
	f.wait(t, 2)
	h.close()
	f.wait(t, 1)
	var msgs []string
	for _, c := range f.snapshot() {
		if c[1] == "report-agent" {
			msgs = append(msgs, flag(c, "--message"))
		}
	}
	if !slices.Equal(msgs, []string{"Building a", "a: build failed"}) {
		t.Fatalf("reported %q, want the first and the newest", msgs)
	}
}

func TestHerdrReporterTurnsOffAfterFailure(t *testing.T) {
	f := newFakeHerdr()
	f.fail = errors.New("herdr: not found")
	var failures []error
	h := newHerdrReporter("p1", f.run, func(err error) { failures = append(failures, err) })
	h.report(statusReport{"working", "Building a"})
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not exit after the CLI failed")
	}
	h.report(statusReport{"error", "a: build failed"})
	h.report(reportIdle) // replacing a queued state doesn't need a live worker
	h.close()
	if n := len(f.snapshot()); n != 1 {
		t.Fatalf("herdr called %d times after failing, want 1", n)
	}
	if len(failures) != 1 || !errors.Is(failures[0], f.fail) {
		t.Fatalf("errors = %v, want the one failure", failures)
	}
}

func TestQuietSyncDoesNotClaimHerdrPane(t *testing.T) {
	var term bytes.Buffer
	s := newProgramStatus(&term)
	f := newFakeHerdr()
	s.herdr = newHerdrReporter("p1", f.run, func(err error) { t.Error(err) })
	defer s.herdr.close()
	rows := []*tuiTarget{{spec: Target{Name: "api"}, state: stateRunning}}
	if cmd := s.sync(rows); cmd != nil || s.summary() != nil {
		t.Fatal("quiet sync published OSC status")
	}
	if got := s.herdr.last; got != (statusReport{}) {
		t.Fatalf("quiet sync queued a herdr report: %+v", got)
	}
	s.close()
	if calls := f.snapshot(); len(calls) != 0 || term.Len() != 0 {
		t.Fatalf("quiet run made herdr calls %q or wrote %q", calls, term.String())
	}
}

// Inside herdr 0.9.5 the OSC records and the summary still go out, since
// herdr swallows them, and the summary also reaches the herdr CLI.
func TestSyncStatusFeedsHerdr(t *testing.T) {
	f := newFakeHerdr()
	m, out, _ := statusModel(t, target("api"))
	out.herdr = newHerdrReporter("p1", f.run, func(error) {})
	t.Cleanup(out.close)
	m.applyEvent(event{kind: evBuildStarted, target: "api"})
	if cmd := m.progStatus.sync(m.targets); cmd == nil {
		t.Fatal("herdr mode dropped the OSC records")
	}
	if got := m.View().ProgramStatus; got == nil || got.Message != "Building api" {
		t.Fatalf("view status = %+v, want the summary", got)
	}
	f.wait(t, 1)
	if c := f.snapshot()[0]; flag(c, "--state") != "working" || flag(c, "--message") != "Building api" {
		t.Fatalf("reported %q", c)
	}
}

// Close must not wait out a report stuck in the CLI: the quit would hang on it.
func TestHerdrCloseDoesNotWaitForInFlightReport(t *testing.T) {
	entered := make(chan struct{})
	released := make(chan struct{}, 1)
	run := func(ctx context.Context, args ...string) error {
		if args[1] == "release-agent" {
			released <- struct{}{}
			return nil
		}
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	h := newHerdrReporter("p1", run, func(err error) { t.Errorf("a cut-short call reported a failure: %v", err) })
	h.report(statusReport{"working", "Building a"})
	<-entered
	start := time.Now()
	h.close()
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("close took %v with a report in flight", d)
	}
	select {
	case <-released:
	default:
		t.Fatal("quitting during the first report did not release the pane")
	}
}

// A report that fails after a good one must not keep the pane held by rerun.
func TestHerdrReleasesAfterLaterFailure(t *testing.T) {
	seen := make(chan string, 8)
	failed := make(chan error, 1)
	calls := 0
	run := func(_ context.Context, args ...string) error {
		calls++
		seen <- args[1]
		if calls == 2 {
			return errors.New("timeout")
		}
		return nil
	}
	h := newHerdrReporter("p1", run, func(err error) { failed <- err })
	h.report(statusReport{"working", "Building a"})
	<-seen
	h.report(statusReport{"error", "a: build failed"})
	<-failed // the worker has processed the failure before close can cut anything short
	h.close()
	var got []string
	for len(seen) > 0 {
		got = append(got, <-seen)
	}
	if !slices.Equal(got, []string{"report-agent", "release-agent"}) {
		t.Fatalf("calls after close = %q, want the failed report then one release-agent", got)
	}
}

func TestHerdrReporterKeepsMessageOneLine(t *testing.T) {
	f := newFakeHerdr()
	h := newHerdrReporter("p1", f.run, func(error) {})
	h.report(statusReport{"working", "Building a\n\tb"})
	f.wait(t, 1)
	h.close()
	if got := flag(f.snapshot()[0], "--message"); got != "Building a b" {
		t.Fatalf("message = %q, want one line", got)
	}
}
