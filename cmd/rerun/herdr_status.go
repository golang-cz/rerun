package main

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// herdrRunner runs one herdr command.
type herdrRunner func(ctx context.Context, args ...string) error

// runHerdr runs the herdr CLI, with its output in the error.
func runHerdr(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, "herdr", args...).CombinedOutput()
	if msg := strings.TrimSpace(string(out)); err != nil && msg != "" {
		return fmt.Errorf("%w: %s", err, oneLine(msg))
	}
	return err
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
	latest chan statusReport
	stop   chan struct{}
	done   chan struct{}
	// last is the event loop's last report, so an unchanged state sends nothing.
	last statusReport
	// cli belongs to the worker until done closes, then to close.
	cli herdrCLI
}

func newHerdrReporter(pane string, run herdrRunner, onErr func(error)) *herdrReporter {
	h := &herdrReporter{
		latest: make(chan statusReport, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
		cli:    herdrCLI{pane: pane, run: run, onErr: onErr},
	}
	go h.loop()
	return h
}

func (h *herdrReporter) sync(targets []*tuiTarget) tea.Cmd {
	h.report(summarize(targets))
	return nil
}

// summary is nil: herdr 0.9.5 drops OSC 7501, so View carries nothing.
func (h *herdrReporter) summary() *tea.ProgramStatus { return nil }

// report queues r unless it is the state last queued. It never blocks: the
// event loop is the only sender, so after taking a stale state out the one
// slot is free.
func (h *herdrReporter) report(r statusReport) {
	if r == h.last {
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
			h.cli.report(r)
		case <-h.stop:
			return
		}
	}
}

// close stops the worker and releases the pane, on quit.
func (h *herdrReporter) close() {
	close(h.stop)
	<-h.done
	h.cli.release()
}

// herdrCLI is the `herdr pane` agent commands for one pane.
type herdrCLI struct {
	pane  string
	run   herdrRunner
	onErr func(error)
	// seq is the last --seq sent; failed turns the CLI off for good.
	seq    int64
	failed bool
}

func (c *herdrCLI) report(r statusReport) {
	flags := []string{"--state", herdrState(r.state)}
	if r.msg != "" {
		flags = append(flags, "--message", r.msg)
	}
	c.call("report-agent", herdrCallTimeout, flags...)
}

// release hands the pane back, if rerun ever reported to it.
func (c *herdrCLI) release() {
	if c.seq > 0 {
		c.call("release-agent", herdrReleaseTimeout)
	}
}

// call runs `herdr pane cmd` for the pane. The first failure turns the CLI
// off and is reported once: a missing or broken herdr must never fail rerun.
func (c *herdrCLI) call(cmd string, timeout time.Duration, flags ...string) {
	if c.failed {
		return
	}
	args := []string{"pane", cmd, "--source", "rerun", "--agent", "rerun", "--seq", strconv.FormatInt(c.nextSeq(), 10)}
	args = append(append(args, flags...), c.pane)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if err := c.run(ctx, args...); err != nil {
		c.failed = true
		if c.onErr != nil {
			c.onErr(fmt.Errorf("herdr pane %s: %w", cmd, err))
		}
	}
}

// nextSeq is a sequence number that keeps rising across runs: herdr drops a
// report whose --seq is not above the source's last one, and an earlier rerun
// in the same pane reported under the same source.
func (c *herdrCLI) nextSeq() int64 {
	c.seq = max(c.seq+1, time.Now().UnixMilli())
	return c.seq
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
