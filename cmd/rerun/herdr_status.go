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

// herdrCallTimeout bounds one report; herdrReleaseTimeout bounds the release on quit, which holds up the exit.
const (
	herdrCallTimeout    = 5 * time.Second
	herdrReleaseTimeout = time.Second
)

// herdrReporter reports the summary to herdr 0.9.5 as the pane's agent state, off the event loop.
type herdrReporter struct {
	pane  string
	run   herdrRunner
	onErr func(error)
	// ctx ends the worker's calls when close starts.
	ctx    context.Context
	cancel context.CancelFunc
	latest chan statusReport
	stop   chan struct{}
	done   chan struct{}
	// last is the event loop's last queued state, so an unchanged state sends nothing.
	last statusReport
	// seq, reported and failed belong to the worker until done closes.
	seq      int64
	reported bool
	failed   bool
}

func newHerdrReporter(pane string, run herdrRunner, onErr func(error)) *herdrReporter {
	ctx, cancel := context.WithCancel(context.Background())
	h := &herdrReporter{
		pane: pane, run: run, onErr: onErr,
		ctx: ctx, cancel: cancel,
		latest: make(chan statusReport, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}
	go h.loop()
	return h
}

// report queues r unless it is the state last queued. It never blocks: the
// event loop is the only sender, so after taking a stale state out the slot is free.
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
		// Stop wins over a queued state, so no call starts after close.
		select {
		case <-h.stop:
			return
		default:
		}
		select {
		case r := <-h.latest:
			h.send(r)
		case <-h.stop:
			return
		}
	}
}

// send reports r unless herdr already failed: a broken herdr must never fail rerun.
func (h *herdrReporter) send(r statusReport) {
	if h.failed {
		return
	}
	flags := []string{"--state", herdrState(r.state)}
	if r.msg != "" {
		flags = append(flags, "--message", oneLine(r.msg))
	}
	err := h.call(h.ctx, "report-agent", herdrCallTimeout, flags...)
	if err == nil || h.ctx.Err() != nil {
		// close cut a call short, but it may have reached herdr, so the pane needs a release.
		h.reported = true
		return
	}
	h.failed = true
	h.onErr(fmt.Errorf("herdr pane report-agent: %w", err))
}

// close stops the worker, cuts short any call in flight, and releases the pane if rerun ever reported to it.
func (h *herdrReporter) close() {
	close(h.stop)
	h.cancel()
	<-h.done
	h.release()
}

// release hands the pane back on a fresh context: the cancelled one would fail it.
func (h *herdrReporter) release() {
	if !h.reported {
		return
	}
	if err := h.call(context.Background(), "release-agent", herdrReleaseTimeout); err != nil {
		h.onErr(fmt.Errorf("herdr pane release-agent: %w", err))
	}
}

// call runs `herdr pane cmd`; herdr drops a --seq at or below the source's last one.
func (h *herdrReporter) call(parent context.Context, cmd string, timeout time.Duration, flags ...string) error {
	h.seq = max(h.seq+1, time.Now().UnixMilli())
	args := []string{"pane", cmd, "--source", "rerun", "--agent", "rerun", "--seq", strconv.FormatInt(h.seq, 10)}
	args = append(append(args, flags...), h.pane)
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	return h.run(ctx, args...)
}

// herdrState maps a program state to herdr's states, which have no error: blocked stops rerun.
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
