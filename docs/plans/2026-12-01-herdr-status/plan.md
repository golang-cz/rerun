# Program status in herdr: Bubble Tea v2.2 status, legacy herdr reporter

Status: DONE

## Summary
rerun reports build and health status with OSC 7501. Rex shows it; herdr shows nothing.
There are two herdr products, and each needs something different:

- **herdr-core (`hc`)**, and the front ends on it (herdr desktop app, rodeo): reads OSC 7501, but only the record with no `id`.
  rerun sends only records with an `id` (`rerun/<run>/<hash>/build`), so herdr-core ignores all of them.
- **herdr 0.9.5** (the original terminal app): drops OSC 7501 entirely.
  Its sidebar only shows what a program reports with `herdr pane report-agent`.

This branch:
1. upgrades Bubble Tea to v2.2.0, which adds `tea.View.ProgramStatus` (one record with no `id`, written by the renderer);
2. adds a **summary** record with no `id` through `View.ProgramStatus`, so herdr-core, rodeo and the herdr app show rerun;
3. keeps the **per-target** records for Rex, but sends them through the renderer (`tea.Raw`) instead of around it;
4. when running inside herdr 0.9.5, reports the same summary with `herdr pane report-agent` instead of OSC 7501.

Nothing Rex shows today is lost.

## Test results this plan builds on (2026-12-01)
Tested with `hc` 0.1.22, rodeo 0.2.1, herdr 0.9.5 and Rex, reading `hc get <t> --json` and `rex block call program_status`.

| Case | herdr-core | Rex |
|---|---|---|
| Record with no `id`, BEL or `ESC \` | stored, both endings | stored |
| States `working` `error` `done` `idle` `blocked`, and `title`/`msg` | all stored | all stored |
| Record with an `id` | **ignored**: does not set, overwrite or clear the record with no `id` | stored per id |
| `state=clear` with no id | clears | clears **every** record in the pane |
| Program that reported exits | status dropped by herdr-core | record **kept**, so rerun must clear it |
| rerun today (ids only) | `status: null` the whole time | per-target `working` / `error` |

herdr 0.9.5: nothing arrives (tested 2026-11-30).

## User flow
- **Rex:** same per-target records as today, plus one summary record for rerun as a whole.
- **herdr-core / herdr app / rodeo:** the pane appears under agents as `rerun`:
  `working` while anything builds, `error` with "app: build failed" when something fails, `idle` otherwise.
- **herdr 0.9.5:** the pane appears in the agents sidebar as `rerun`: `working`, `blocked` with a message (herdr has no error state), or `idle`.
- **Quit:** every record rerun made is cleared. herdr 0.9.5 gets `release-agent`.
- `RERUN_PROGRAM_STATUS=0` still turns all of it off.

## Design

### Status sink, chosen once at startup
```go
type statusSink interface { sync(targets) tea.Cmd; summary() *tea.ProgramStatus; close() }

func newStatusSink(getenv func(string) string, term io.Writer, notice func(string)) statusSink
```
- `RERUN_PROGRAM_STATUS=0` → `noStatus`.
- Otherwise → `programStatus` (OSC 7501). Terminals that don't understand it ignore it. No support query: Claude Code had timeout trouble with herdr-core's reply, and sending blind is enough.
- `HERDR_PANE_ID` set and `HC_TERMINAL_ID` unset → the same `programStatus`, with a `herdrReporter` attached that also gets the summary.
  herdr 0.9.5 sets `HERDR_PANE_ID` and swallows OSC 7501 (checked 2026-12-01: a Rex pane running herdr receives no records), so the OSC records are harmless there.
  herdr-core panes set `HC_TERMINAL_ID`/`HC_SESSION` and no `HERDR_*` (checked in rodeo).

### One source of truth: the rows
- `rowReports(targets) []rowReport` reads each row's build and health cells once per sync.
- New `summarize(rows) statusReport`, a pure function:
  - any build or health error → `error`, message names the targets ("app: build failed", "app, web: build failed", "api: health check failed");
  - else anything building → `working`, "Building app" or "Building 3 targets";
  - else → `idle`.
- The per-target records and `summarize` read the same `[]rowReport`, so they can never disagree.

### OSC target (Rex, herdr-core)
- **Summary:** `View()` sets `v.ProgramStatus = &tea.ProgramStatus{State, App: "rerun", Title, Message}` from `summarize`, with no `ID`.
  The renderer sends it only when it changes and resends it if the terminal is restored.
  Once set it is never nil while running: a nil makes the renderer send a clear with no id, which in Rex wipes the per-target records too.
- **Per target:** `programStatus.sync` keeps its diffing, but builds sequences with `ansi.SetProgramStatus` / `ansi.ClearProgramStatusID`
  (this drops the hand-written format strings, base64 and title trimming) and appends them to a mutex-guarded queue.
  `Update` returns `tea.Raw(queue)` when the queue is non-empty. `queue.String()` empties it.
  Bubble Tea calls `fmt.Sprint` on the `RawMsg` on its event loop (`tea.go:933`), so whichever `RawMsg` runs first sends everything queued so far, in order. Async commands can't reorder a clear after its error.
- **`lockedStdout` goes.** All output goes through the renderer, which resolves review finding #6 (writes around the renderer).
- **Quit:** after `program.Run` returns, the renderer is gone. rerun writes `ansi.ClearProgramStatus` once to stdout, clearing the summary and every per-target record.
  This also clears records other programs left in that pane earlier. Accepted: rerun owned the pane while it ran.

### Legacy herdr target (herdr 0.9.5)
- `herdrReporter` with one worker goroutine and a latest-wins channel of size 1: a slow `herdr` call never blocks the event loop, and stale states are skipped.
- On each summary change: `herdr pane report-agent --source rerun --agent rerun --state <s> [--message <m>] --seq <n> $HERDR_PANE_ID`.
  `error` → `blocked` with the message. `--seq` increases, so herdr drops an out-of-order report.
- On quit: `herdr pane release-agent --source rerun --agent rerun --seq <n> $HERDR_PANE_ID`, waiting up to ~1 s.
- OSC still goes out in this mode: herdr 0.9.5 swallows it, so it costs nothing and keeps one code path.
- The command runner is a field (`func(ctx, args ...string) error`), so tests don't run `herdr`.
- A failed or missing `herdr` call is logged once to the event stream and then disables the reporter. It never fails rerun.

### Where the code goes
- `status.go`: `statusSink`, `newStatusSink`, `noStatus`, `rowReports`, `summarize`.
- `program_status.go`: the OSC sink, its per-target `sync` and the locked `statusQueue`.
- `herdr_status.go`: `herdrReporter`.
- `tui_view.go`: one line in `View()`. `tui_update.go`: `Update` batches the sink's command after every message but mouse motion.
- `tui.go`: start-up picks the sink, quit closes it. `tui.go` is already over 2,000 lines, so it gets no new logic beyond the wiring.

## Steps (one commit each, tests green after each)
1. **Upgrade** Bubble Tea v2.2.0, Bubbles v2.2.2, Lipgloss v2.1.1, `x/ansi` v0.12.0 (the change already in go.mod). Run tests and `make lint`. No behavior change.
2. **Per-target records through the renderer:** `ansi` helpers, `tea.Raw` queue, remove `lockedStdout`.
   Rex sees the same records; only the ending changes from `ESC \` to BEL.
   Adapt `program_status_test.go` to read the queue.
3. **Summary record:** `summarize` + `View.ProgramStatus` + clear on quit. Table tests for `summarize`; a test that `View()` carries it.
4. **Legacy herdr reporter:** `newStatusSink` + `herdrReporter`. Table tests for sink selection; reporter tests with a fake runner:
   arguments, mapping, increasing `--seq`, latest wins, release on quit, disables itself after a failure.
5. **Docs:** README section on terminal status (Rex, herdr-core/app/rodeo, herdr 0.9.5, `RERUN_PROGRAM_STATUS=0`).

## Manual check before merge
Run the same matrix as the test above, with a two-target project where one build can be made to fail:
- Rex directly: per-target records + summary; all cleared after quit.
- rodeo on a test `hc` session: `hc get <t> --json` shows `working`, then `error` "app: build failed", then `idle`; null after quit.
- herdr 0.9.5: the agents sidebar shows `rerun` working / blocked / idle; it is released after quit.
- `RERUN_PROGRAM_STATUS=0`: nothing anywhere.

## Out of scope
- Asking herdr 0.9.5 to support OSC 7501 (its issue #5069 was closed as a feature request).
- Per-target status in herdr-core: it reads one record per pane.
- Progress percentages, and `blocked` states for rerun itself.

## Open decisions
- **Summary when all is well:** `idle` (rerun always shows as an agent in herdr) vs no record until the first build.
  Recommended: `idle`, since the summary can't go back to nil without clearing everything.
- **Quit:** clear every record (recommended) vs leave a final `error` visible after rerun exits.
- **Legacy herdr:** `report-agent` (agents sidebar, recommended) vs `report-metadata` (display only).
