package main

import (
	"fmt"
	"io"
	"strings"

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

// newStatusSink picks where status goes. RERUN_PROGRAM_STATUS=0 turns it off;
// otherwise it is OSC 7501, which terminals without it ignore. term is the
// terminal itself, for the last clear once the renderer has let go.
//
// herdr 0.9.5 swallows OSC 7501, so inside it the summary also goes out
// through the herdr CLI, and notice shows a line in the stream if that fails.
// herdr 0.9.5 sets HERDR_PANE_ID in its panes; herdr-core sets HC_TERMINAL_ID
// and no HERDR_* variables, so a pane with both is herdr-core.
func newStatusSink(getenv func(string) string, term io.Writer, notice func(string)) statusSink {
	if getenv("RERUN_PROGRAM_STATUS") == "0" {
		return noStatus{}
	}
	s := newProgramStatus(term)
	if pane := getenv("HERDR_PANE_ID"); pane != "" && getenv("HC_TERMINAL_ID") == "" {
		s.herdr = newHerdrReporter(pane, runHerdr, func(err error) {
			notice("herdr status off: " + err.Error())
		})
	}
	return s
}

// noStatus reports nothing: RERUN_PROGRAM_STATUS=0, and models built in tests.
type noStatus struct{}

func (noStatus) sync([]*tuiTarget) tea.Cmd   { return nil }
func (noStatus) summary() *tea.ProgramStatus { return nil }
func (noStatus) close()                      {}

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

// rowReport is what one row's build and health cells say; the zero report
// means none. Both the per-row records and the summary come from it, so they
// can never disagree.
type rowReport struct {
	target        string
	build, health statusReport
}

// rowReports reads every row once. A compose row's health is its container's,
// not the service's, and a stopped row says nothing.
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

// summarize is rerun as a whole: an error names the failing targets, else
// anything building is working, else idle.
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
