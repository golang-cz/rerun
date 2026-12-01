package main

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// statusTarget is where a run reports its status, picked once at startup.
type statusTarget int

const (
	statusOff statusTarget = iota
	// statusOSC sends OSC 7501 records: Rex, herdr-core and the apps on it.
	statusOSC
	// statusHerdrLegacy calls `herdr pane report-agent`: the herdr 0.9.5
	// terminal app drops OSC 7501, so its sidebar only hears the CLI.
	statusHerdrLegacy
)

// detectStatusTarget picks where status goes. RERUN_PROGRAM_STATUS=0 turns it
// off. herdr 0.9.5 sets HERDR_PANE_ID in its panes; herdr-core sets
// HC_TERMINAL_ID and no HERDR_* variables, so a pane with both is herdr-core.
// Everywhere else gets OSC 7501, which terminals without it ignore.
func detectStatusTarget(getenv func(string) string) statusTarget {
	switch {
	case getenv("RERUN_PROGRAM_STATUS") == "0":
		return statusOff
	case getenv("HERDR_PANE_ID") != "" && getenv("HC_TERMINAL_ID") == "":
		return statusHerdrLegacy
	}
	return statusOSC
}

// herdrRunner runs one herdr command.
type herdrRunner func(ctx context.Context, args ...string) error

// runHerdr runs the herdr CLI, with its output in the error.
func runHerdr(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "herdr", args...).CombinedOutput()
	if err != nil {
		if msg := strings.TrimSpace(string(out)); msg != "" {
			return fmt.Errorf("herdr %s: %w: %s", args[1], err, oneLine(msg))
		}
		return fmt.Errorf("herdr %s: %w", args[1], err)
	}
	return nil
}

// herdrCallTimeout bounds one report; herdrReleaseTimeout bounds the release
// on quit, which holds up the exit.
const (
	herdrCallTimeout    = 5 * time.Second
	herdrReleaseTimeout = time.Second
)

// herdrReporter reports rerun's summary to herdr 0.9.5 as the pane's agent
// state. One worker runs the CLI so a slow call never holds up the event loop;
// a state that changes while a call runs replaces any state still waiting.
type herdrReporter struct {
	pane  string
	run   herdrRunner
	onErr func(error)

	latest chan statusReport
	stop   chan struct{}
	done   chan struct{}
	// last is the event loop's last report, so an unchanged state sends nothing.
	last statusReport

	// Owned by the worker until done closes, then by close.
	seq    int64
	failed bool
}

func newHerdrReporter(pane string, run herdrRunner, onErr func(error)) *herdrReporter {
	h := &herdrReporter{
		pane: pane, run: run, onErr: onErr,
		latest: make(chan statusReport, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go h.loop()
	return h
}

// report queues r unless it is the state last queued. It never blocks: the
// event loop is the only sender, so after taking a stale state out the one
// slot is free.
func (h *herdrReporter) report(r statusReport) {
	if h == nil || r == h.last {
		return
	}
	h.last = r
	select {
	case <-h.latest:
	default:
	}
	h.latest <- r
}

func (h *herdrReporter) loop() {
	defer close(h.done)
	for {
		select {
		case r := <-h.latest:
			h.call(herdrAgentArgs("report-agent", h.nextSeq(), h.pane, "--state", herdrState(r.state), "--message", r.msg), herdrCallTimeout)
		case <-h.stop:
			return
		}
	}
}

// close stops the worker and releases the pane, on quit.
func (h *herdrReporter) close() {
	if h == nil {
		return
	}
	select {
	case <-h.stop:
		return
	default:
	}
	close(h.stop)
	<-h.done
	if h.seq > 0 {
		h.call(herdrAgentArgs("release-agent", h.nextSeq(), h.pane), herdrReleaseTimeout)
	}
}

// call runs one command. The first failure turns the reporter off and is
// reported once: a missing or broken herdr must never fail rerun.
func (h *herdrReporter) call(args []string, timeout time.Duration) {
	if h.failed {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := h.run(ctx, args...); err != nil {
		h.failed = true
		if h.onErr != nil {
			h.onErr(err)
		}
	}
}

// nextSeq is a sequence number that keeps rising across runs: herdr drops a
// report whose --seq is not above the source's last one, and an earlier rerun
// in the same pane reported under the same source.
func (h *herdrReporter) nextSeq() int64 {
	h.seq = max(h.seq+1, time.Now().UnixMilli())
	return h.seq
}

// herdrAgentArgs is a `herdr pane` agent command for pane. Flags with an empty
// value are left out.
func herdrAgentArgs(cmd string, seq int64, pane string, flags ...string) []string {
	args := []string{"pane", cmd, "--source", "rerun", "--agent", "rerun", "--seq", strconv.FormatInt(seq, 10)}
	for i := 0; i+1 < len(flags); i += 2 {
		if flags[i+1] != "" {
			args = append(args, flags[i], flags[i+1])
		}
	}
	return append(args, pane)
}

// herdrState maps a program state onto herdr's agent states, which have no
// error: a failure blocks rerun until the user fixes it.
func herdrState(s ansi.ProgramState) string {
	switch s {
	case ansi.ProgramStateWorking:
		return "working"
	case ansi.ProgramStateError, ansi.ProgramStateBlocked:
		return "blocked"
	case ansi.ProgramStateIdle, ansi.ProgramStateDone:
		return "idle"
	}
	return "unknown"
}
