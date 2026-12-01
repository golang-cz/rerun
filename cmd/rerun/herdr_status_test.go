package main

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDetectStatusTarget(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want statusTarget
	}{
		{"plain terminal", nil, statusOSC},
		{"opt out", map[string]string{"RERUN_PROGRAM_STATUS": "0"}, statusOff},
		{"opt out beats herdr", map[string]string{"RERUN_PROGRAM_STATUS": "0", "HERDR_PANE_ID": "p1"}, statusOff},
		{"other values keep it on", map[string]string{"RERUN_PROGRAM_STATUS": "false"}, statusOSC},
		{"herdr 0.9.5", map[string]string{"HERDR_PANE_ID": "p1"}, statusHerdrLegacy},
		{"herdr-core", map[string]string{"HC_TERMINAL_ID": "t1", "HC_SESSION": "work"}, statusOSC},
		{"herdr-core inside a herdr pane", map[string]string{"HERDR_PANE_ID": "p1", "HC_TERMINAL_ID": "t1"}, statusOSC},
	} {
		if got := detectStatusTarget(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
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
	h := newHerdrReporter("p7", f.run, nil)
	h.report(statusReport{"working", "Building api"})
	f.wait(t, 1)
	h.report(statusReport{"working", "Building api"}) // unchanged: nothing sent
	h.report(statusReport{"error", "api: build failed"})
	f.wait(t, 1)
	h.report(reportIdle)
	f.wait(t, 1)
	h.close()
	h.close()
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
	h := newHerdrReporter("p1", f.run, nil)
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
	var errs []error
	var mu sync.Mutex
	h := newHerdrReporter("p1", f.run, func(err error) { mu.Lock(); errs = append(errs, err); mu.Unlock() })
	h.report(statusReport{"working", "Building a"})
	f.wait(t, 1)
	h.report(statusReport{"error", "a: build failed"})
	h.close()
	if n := len(f.snapshot()); n != 1 {
		t.Fatalf("herdr called %d times after failing, want 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "not found") {
		t.Fatalf("errors = %v, want the one failure", errs)
	}
}

func TestHerdrReporterNoReleaseWithoutReport(t *testing.T) {
	f := newFakeHerdr()
	h := newHerdrReporter("p1", f.run, nil)
	h.close()
	if calls := f.snapshot(); len(calls) != 0 {
		t.Fatalf("released a pane it never reported: %q", calls)
	}
	var nilReporter *herdrReporter
	nilReporter.report(reportIdle)
	nilReporter.close()
}

func TestSyncStatusFeedsHerdr(t *testing.T) {
	f := newFakeHerdr()
	m := newTestModel(t, target("api"))
	m.herdr = newHerdrReporter("p1", f.run, nil)
	t.Cleanup(m.herdr.close)
	m.applyEvent(event{kind: evBuildStarted, target: "api"})
	if cmd := m.syncStatus(); cmd != nil {
		t.Fatal("herdr mode queued OSC records")
	}
	f.wait(t, 1)
	if c := f.snapshot()[0]; flag(c, "--state") != "working" || flag(c, "--message") != "Building api" {
		t.Fatalf("reported %q", c)
	}
}
