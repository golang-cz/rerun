package main

import (
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
)

// hintDuration is how long a transient hint stays in the bottom line.
const hintDuration = 3 * time.Second

// noticeDuration is how long an info notice stays; errors wait for a key press.
const noticeDuration = 4 * time.Second

// doubleClickWindow is how close two row clicks must be to stop/start the row.
const doubleClickWindow = 400 * time.Millisecond

type (
	tickMsg      time.Time
	spinTickMsg  struct{}
	interruptMsg struct{}
	eventsMsg    struct{ events []event }
)

func tickCmd() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// spinInterval is the spinner's frame time; the fast tick runs only while a build does.
const spinInterval = 120 * time.Millisecond

func spinCmd() tea.Cmd {
	return tea.Tick(spinInterval, func(time.Time) tea.Msg { return spinTickMsg{} })
}

// anyBuilding reports whether a build is in flight.
func (m *tuiModel) anyBuilding() bool {
	for _, t := range m.targets {
		if t.building {
			return true
		}
	}
	return false
}

// startSpin starts the fast tick when a build runs and none is ticking.
func (m *tuiModel) startSpin() tea.Cmd {
	if m.spinning || !m.anyBuilding() && !m.imports.scanning {
		return nil
	}
	m.spinning = true
	return spinCmd()
}

// waitForEvents reads the next batch of runner events. Batching keeps a
// chatty target from forcing one redraw per line.
func waitForEvents(ch <-chan event, stop <-chan struct{}) tea.Cmd {
	return func() tea.Msg {
		select {
		case ev := <-ch:
			batch := []event{ev}
			for len(batch) < maxEventBatch {
				select {
				case ev := <-ch:
					batch = append(batch, ev)
				default:
					return eventsMsg{batch}
				}
			}
			return eventsMsg{batch}
		case <-stop:
			return interruptMsg{}
		}
	}
}

func (m *tuiModel) Init() tea.Cmd {
	// The background query is a msg, so the runtime reads the reply while the TUI runs.
	return tea.Batch(tickCmd(), waitForEvents(m.events, m.stop), tea.RequestBackgroundColor, m.autoOpenLinks())
}

func (m *tuiModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	// A motion report changes no row, so it skips the cursor follow and the
	// status sync every other message runs.
	if mm, ok := msg.(tea.MouseMotionMsg); ok {
		return m.handleMouse(mm)
	}
	if _, ok := msg.(tea.ResumeMsg); ok {
		m.progStatus.resume()
	}
	model, cmd := m.update(msg)
	return model, tea.Batch(cmd, m.progStatus.sync(m.targets))
}

func (m *tuiModel) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	defer m.keepCursor(m.cursor, m.cursorKey())
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clearSelection()
		// Re-slice the pane for the new width and re-clamp paneCol.
		m.vpDirty = true
		// A rule's cut and its expansion depend on the width, so the rows are redone too.
		m.dispDirty = true
		m.fitEvents()
		m.fitOriginal()
		return m, nil

	case tea.BackgroundColorMsg:
		m.isDark = msg.IsDark()
		m.styles = newTUIStyles(m.isDark)
		return m, nil

	case importScanMsg:
		m.importScanned(msg)
		return m, nil

	case spinTickMsg:
		if !m.anyBuilding() && !m.imports.scanning {
			m.spinning = false
			return m, nil
		}
		m.spin++
		return m, spinCmd()

	case tickMsg:
		m.now = time.Time(msg)
		m.trimAged()
		m.fitEvents()
		return m, tickCmd()

	case eventsMsg:
		return m, tea.Batch(m.applyEvents(msg.events), waitForEvents(m.events, m.stop))

	case openExitMsg:
		switch {
		case msg.err != nil:
			m.showNotice(fmt.Sprintf("link: %s did not start: %v", msg.first, msg.err), true)
		case msg.code != 0:
			m.showNotice(fmt.Sprintf("link: %s exited %d", msg.first, msg.code), true)
		}
		return m, nil

	case tea.KeyPressMsg:
		return m.handleKey(msg)

	case tea.PasteMsg:
		return m.handlePaste(msg)

	case tea.MouseMsg:
		return m.handleMouse(msg)

	case tea.BlurMsg:
		// A focus loss can take the mouse-up with it; never keep a press armed.
		m.clearSelection()
		return m, nil

	case interruptMsg:
		return m, tea.Quit
	}
	return m, nil
}

func (m *tuiModel) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Any key ends a frozen selection, except the ones that act on it; copy feedback survives its 3s window.
	hadSelection := m.selAnchor != nil
	if !m.keepsSelection(msg.String()) {
		m.clearSelection()
	}

	// The quit confirm is routed first, so enter after q quits instead of closing the modal.
	if m.cfgErr != "" && !m.confirmQuit {
		switch msg.String() {
		case "esc", "ctrl+[", "enter", "ctrl+m":
			m.cfgErr = ""
			return m, nil
		case "ctrl+c":
			m.cfgErr = ""
		case "q":
			if m.inputMode != inputNone {
				return m, nil
			}
			m.cfgErr = ""
		default:
			return m, nil
		}
	}

	// ctrl+k and g open the finder from the list, not over the bar, help or quit confirm.
	if (msg.String() == "ctrl+k" || msg.String() == "g") && !m.finder.open && !m.imports.open && !m.eventsModal.open && !m.original.open && m.inputMode == inputNone && !m.help && !m.confirmQuit {
		m.finder = finderState{open: true}
		return m, nil
	}
	if m.finder.open {
		return m.handleFinderKey(msg)
	}

	// The import picker owns every key while it is up, as the finder does.
	if m.imports.open {
		return m.handleImportKey(msg)
	}

	// The fs events modal owns every key while it is up, the way the finder does.
	if m.eventsModal.open {
		return m.handleEventsKey(msg)
	}

	// The open-original modal owns every key while it is up, like the events modal.
	if m.original.open {
		return m.handleOriginalKey(msg)
	}

	// An open bar owns every key but Ctrl-C, so `q`, `?` and `/` are typed
	// into the query instead of running their commands.
	if m.inputMode != inputNone {
		return m.handleBarKey(msg)
	}
	m.dismissErrorNotice()

	if m.help {
		switch msg.String() {
		case "ctrl+c":
			return m, tea.Quit
		case "q":
			// Quit asks from the frame, so the help overlay closes into the confirm.
			m.help = false
			m.confirmQuit = true
		case "?":
			if m.helpAll {
				m.help = false
			}
			m.helpAll = true
			m.helpTop = 0
		case "m":
			m.helpAll = true
			m.helpTop = 0
		case "j", "down":
			m.helpScroll(1)
		case "k", "up":
			m.helpScroll(-1)
		case "pgdown":
			m.helpScroll(m.helpRows())
		case "pgup":
			m.helpScroll(-m.helpRows())
		case "esc", "ctrl+[", "enter", "ctrl+m", "space":
			m.help = false
		}
		return m, nil
	}

	// A pending quit confirm consumes its own key: enter or a second ctrl+c
	// goes, esc/q dismiss, and every other key cancels then runs as usual.
	if m.confirmQuit {
		m.confirmQuit = false
		switch msg.String() {
		case "enter", "ctrl+m", "ctrl+c":
			return m, tea.Quit
		case "esc", "ctrl+[", "q":
			return m, nil
		}
	}

	switch msg.String() {
	case "ctrl+c":
		m.confirmQuit = true

	case "q":
		m.confirmQuit = true

	case "?", "shift+?", "shift+/":
		m.help = true
		m.helpAll = false
		m.helpTop = 0

	case "/", "f":
		m.openBar()

	case "ctrl+g":
		m.searchJump(1)

	// The enhanced decoder spells the same key ctrl+shift+g.
	case "ctrl+shift+g":
		m.searchJump(-1)

	case "ctrl+l":
		// iTerm2's Cmd+K clears without telling the app, so the repaint must reach every cell.
		m.clearKey()
		return m, tea.ClearScreen

	case "[", "shift+up":
		if m.listFocused() {
			m.jumpGroup(-1)
		} else if msg.String() == "shift+up" {
			m.extendSelection(-1)
		}

	case "]", "shift+down":
		if m.listFocused() {
			m.jumpGroup(1)
		} else if msg.String() == "shift+down" {
			m.extendSelection(1)
		}

	case "b":
		m.toggleList()
	case "t":
		m.showTimes = !m.showTimes
		m.dispDirty, m.vpDirty = true, true // the pane's rules gain or lose their clock times

	case "c":
		return m, m.copyKey()

	case "n":
		m.searchJump(1)

	case "N", "shift+n":
		m.searchJump(-1)

	case "esc", "ctrl+[":
		switch {
		case m.paneFocus && m.listShown():
			m.paneFocus = false
		default:
			if !m.follow {
				m.goLive()
				break
			}
			// Hidden, the list owns no visible cursor, so esc brings it back instead of widening scope.
			if !m.listShown() {
				m.listHidden = false
				m.paneFocus = false
				break
			}
			before := m.scopeState()
			m.escList()
			if m.scopeState() != before {
				break
			}
			// Esc asks to quit only once nothing is left to peel back, never quits on its own.
			if !hadSelection {
				m.confirmQuit = true
			}
		}

	case "up":
		m.stepSelection(-1)

	case "down":
		m.stepSelection(1)

	case "k":
		m.moveCursor(-1)

	case "j":
		m.moveCursor(1)

	case "left":
		if m.paneFocus {
			if m.arrowCollapse() {
				break
			}
			if m.paneCol > 0 {
				m.paneCol--
				m.vpDirty = true
			} else if m.listShown() {
				m.paneFocus = false
			}
		} else if m.listFocused() {
			m.treeLeft()
		}

	case "right":
		if !m.paneFocus {
			if m.listFocused() && m.treeRight() {
				break
			}
			m.focusPane()
		} else if !m.arrowExpand() {
			m.paneCol++
			m.vpDirty = true
		}

	case "home":
		if m.paneFocus {
			m.vp.SetYOffset(0)
			m.paneCol = 0
			m.follow = false
			m.pending = 0
			m.vpDirty = true
		} else {
			m.cursor = 0
			m.liveSelect()
		}

	case "end":
		if m.paneFocus {
			m.follow = true
			m.pending = 0
			m.vp.GotoBottom()
		} else {
			m.cursor = max(0, m.listLen()-1)
			m.liveSelect()
		}

	case "enter", "ctrl+m":
		switch {
		case m.paneFocus:
			m.toggleCursorExpand()
		default:
			m.enterRow()
		}

	case "a":
		if m.paneFocus {
			m.pickCursorKey()
		}

	case "=":
		if m.paneFocus {
			m.pickCursorValue()
		}

	case "ctrl+s":
		m.saveColumns()

	case "space":
		// The pane owns the keys, so space jumps to the tail like end.
		if m.paneFocus {
			m.goLive()
			break
		}
		if r, ok := m.cursorRow(); ok {
			m.toggleRow(r)
		}

	case "s":
		m.stopRow()

	case "m":
		if r, ok := m.cursorRow(); ok {
			m.muteRow(r)
		}

	case "d":
		if r, ok := m.cursorRow(); ok && !r.header && !r.more {
			m.toggleDrop(r.target)
		}

	case "r":
		if r, ok := m.cursorRow(); ok {
			m.rebootRow(r)
		}

	case "e":
		m.openEvents()

	case "I":
		return m, m.openImports()

	case "o":
		m.openLinks()

	case "i":
		if m.paneFocus {
			m.openOriginal()
		} else {
			m.showHint("i inspects a pane line · → focuses the pane")
		}

	case "ctrl+o":
		if i := m.cursorTarget(); i >= 0 {
			return m, m.openTarget(i)
		}
		m.showNotice("ctrl+o opens a target's link", false)

	case "alt+i":
		// The Ghostty cmd+a spelling; the query input keeps its own select-all.
		if m.paneFocus {
			m.selectAllPane()
		}

	case "pgup":
		m.scrollUp(m.pageStep())

	case "pgdown":
		m.scrollDown(m.pageStep())

	case "ctrl+u":
		m.scrollUp(max(1, m.vp.Height()/2))

	case "ctrl+d":
		m.scrollDown(max(1, m.vp.Height()/2))
	}
	return m, nil
}

// handlePaste routes a paste where a keystroke would go; a closed input ignores it.
func (m *tuiModel) handlePaste(msg tea.PasteMsg) (tea.Model, tea.Cmd) {
	m.clearSelection()

	if m.cfgErr != "" && !m.confirmQuit {
		return m, nil
	}

	switch {
	case m.finder.open:
		m.finderPaste(msg.Content)
	case m.imports.open:
		m.importPaste(msg.Content)
	case m.inputMode != inputNone:
		m.inputInsert(msg.Content)
	}
	return m, nil
}

// stepSelection is one ↑/↓ step, routed to the focused pane.
func (m *tuiModel) stepSelection(delta int) {
	if m.paneFocus {
		m.moveCursorRow(delta)
		return
	}
	m.moveCursor(delta)
}

func (m *tuiModel) moveCursor(delta int) {
	m.cursor = min(max(m.cursor+delta, 0), max(0, m.listLen()-1))
	m.liveSelect()
}

func (m *tuiModel) toggleTarget(i int) {
	if m.targets[i].state.up() {
		m.stopTarget(i)
		return
	}
	m.startTarget(i)
}

// Clears the pending count with the tail, so the ↓ N new marker goes too.
func (m *tuiModel) goLive() {
	m.follow = true
	m.pending = 0
	m.paneCurPlaced = false
	m.vp.GotoBottom()
}

// scrollUp freezes the tail: new lines collect behind the `↓ N new` marker.
// A gesture that cannot move the window (nothing above it) leaves the tail live.
func (m *tuiModel) scrollUp(n int) {
	before := m.vp.YOffset()
	m.vp.SetYOffset(before - n)
	// A wheel tick that cannot move the window keeps an armed press.
	if m.vp.YOffset() == before {
		return
	}
	m.clearSelection()
	if m.follow {
		m.pauseTail()
	}
}

// pauseTail freezes the pane on its rows, with the cursor left on the newest line.
func (m *tuiModel) pauseTail() {
	if m.follow && m.paneLen() > 0 {
		m.setPaneCursor(m.paneCursorRow())
	}
	m.paneCurPlaced = false
	m.follow = false
	m.pending = 0
}

// pageStep is a full pane while it owns the keys, half a pane otherwise.
func (m *tuiModel) pageStep() int {
	if m.paneFocus {
		return max(1, m.vp.Height())
	}
	return max(1, m.vp.Height()/2)
}

// scrollDown resumes following once the pane is back at the bottom.
func (m *tuiModel) scrollDown(n int) {
	before := m.vp.YOffset()
	m.vp.SetYOffset(before + n)
	if m.vp.YOffset() != before {
		m.clearSelection()
	}
	if m.vp.AtBottom() {
		m.follow = true
		m.pending = 0
	}
}

func (m *tuiModel) handleMouse(msg tea.MouseMsg) (tea.Model, tea.Cmd) {
	// A release resolves its press even over a modal, which swallows every
	// other mouse event; otherwise a release eaten by the modal stays armed.
	if rel, ok := msg.(tea.MouseReleaseMsg); ok {
		// Any release ends the press; only a left one acts on it. Otherwise a
		// right-button release would leave the anchor armed for a stray copy.
		if rel.Button == tea.MouseLeft {
			return m, m.releasePane(rel.X, rel.Y)
		}
		m.clearSelection()
		return m, nil
	}
	if m.help || m.confirmQuit || m.cfgErr != "" || m.finder.open || m.imports.open || m.eventsModal.open || m.original.open {
		return m, nil
	}
	e := msg.Mouse()

	switch msg.(type) {
	case tea.MouseWheelMsg:
		// The left column scrolls the target window and keeps the selection: clicks pick rows.
		// The divider and the log pane keep scrolling the stream.
		onList := e.X < m.layout.leftW
		shift := e.Mod.Contains(tea.ModShift)
		switch {
		case e.Button == tea.MouseWheelLeft && !onList, e.Button == tea.MouseWheelUp && shift && !onList:
			m.panBy(-wheelCols)
		case e.Button == tea.MouseWheelRight && !onList, e.Button == tea.MouseWheelDown && shift && !onList:
			m.panBy(wheelCols)
		case e.Button == tea.MouseWheelUp:
			if onList {
				m.scrollList(-1)
			} else {
				m.scrollUp(3)
			}
		case e.Button == tea.MouseWheelDown:
			if onList {
				m.scrollList(1)
			} else {
				m.scrollDown(3)
			}
		}
		return m, nil

	case tea.MouseMotionMsg:
		// Motion only drags an existing selection: a bare hover never starts one.
		if m.selAnchor != nil && !m.selKey {
			// One moved cell makes the press a drag, so its release never clicks;
			// a motion report on the press cell itself is not a gesture.
			if e.X != m.selCellX || e.Y != m.selCellY {
				m.selMoved = true
				m.dragSelection(e.Y)
			}
			return m, nil
		}
		row := m.rowAt(e.X, e.Y)
		// Only a row change alters the frame; wiggles inside one row must not.
		if row != m.hover {
			m.hover = row
		}
		return m, nil
	}

	if _, ok := msg.(tea.MouseClickMsg); ok && e.Button == tea.MouseRight {
		m.rightClick(e.X, e.Y)
		return m, nil
	}

	if _, ok := msg.(tea.MouseClickMsg); !ok || e.Button != tea.MouseLeft {
		return m, nil
	}

	if m.layout.marker.contains(e.X, e.Y) {
		m.clearSelection()
		m.follow = true
		m.pending = 0
		m.vp.GotoBottom()
		return m, nil
	}

	// A press in the log pane anchors a selection instead of acting on rows.
	// The release decides: a drag copies its range; a same-cell click toggles
	// an expandable line and copies any other. Past the content, the press does nothing.
	if m.inPaneHeader(e.X, e.Y) {
		m.clickHeader(e.X-m.layout.leftW-1, e.Y)
		return m, nil
	}
	if m.inPane(e.X, e.Y) {
		m.clickPane(e.X, e.Y)
		return m, nil
	}

	m.clearSelection()

	// The fs row opens the modal, like `e`.
	if e.X < m.layout.leftW && e.Y == 0 {
		m.openEvents()
		return m, nil
	}

	row := m.rowAt(e.X, e.Y)
	if row < 0 {
		return m, nil
	}
	r, _ := m.listRowAt(row)
	// The arrow cell folds or expands a header; its name cell selects it as before.
	if r.header && e.X == r.indent() {
		m.toggleFold(row)
		return m, nil
	}
	if r.more {
		m.cursor = row
		m.expandMore(r)
		return m, nil
	}

	m.cursor = row
	m.paneFocus = false
	m.liveSelect()
	// The second click of a pair acts on the row, keeping the selection.
	double := m.lastClick == row && time.Since(m.lastClickAt) < doubleClickWindow
	if double {
		m.doubleClickRow(row, r)
		m.lastClick = -1 // a fast third click must not read as another double
	} else {
		m.lastClick = row
	}
	m.lastClickAt = time.Now()
	return m, nil
}

// rightClick stops the target or group under a right-click, after moving the cursor there as a left click does.
func (m *tuiModel) rightClick(x, y int) {
	row := m.rowAt(x, y)
	if row < 0 {
		return
	}
	r, ok := m.listRowAt(row)
	if !ok || r.more {
		return
	}
	m.cursor = row
	m.paneFocus = false
	m.liveSelect()
	if r.header {
		m.stopTargets(r.members)
		return
	}
	if m.targets[r.target].state.stoppable() {
		m.stopTarget(r.target)
	}
}

// doubleClickRow is a list double-click: a header folds, a stopped target starts, a running one reboots, and none stops.
func (m *tuiModel) doubleClickRow(row int, r listRow) {
	switch {
	case r.header:
		m.toggleFold(row)
	case !m.targets[r.target].state.up():
		m.toggleTarget(r.target)
	default:
		m.rebootRow(r)
	}
}

// clearSelection drops the frozen selection highlight and the press state.
func (m *tuiModel) clearSelection() { m.selAnchor, m.selMoved, m.selKey = nil, false, false }

// keepsSelection reports whether key acts on the selection instead of ending it:
// c copies it, i inspects it, and shift+arrows in the pane grow it.
func (m *tuiModel) keepsSelection(key string) bool {
	if m.cfgErr != "" || m.confirmQuit || m.help || m.finder.open || m.imports.open || m.eventsModal.open || m.original.open || m.inputMode != inputNone {
		return false
	}
	switch key {
	case "c":
		return true
	case "i", "shift+up", "shift+down":
		return m.paneFocus
	}
	return false
}

// copyKey copies the selected lines, else the pane cursor's line.
func (m *tuiModel) copyKey() tea.Cmd {
	if m.selAnchor != nil {
		return m.copySelection()
	}
	if m.paneLen() == 0 {
		return nil
	}
	// An expansion row copies the line it belongs to, as a click on it would.
	row := m.lineRow(m.rowInfo(m.paneCursorRow()).raw)
	m.selAnchor, m.selEnd, m.selKey = &row, row, false
	return m.copySelection()
}

// extendSelection moves the pane cursor by delta rows and stretches the selection to it.
func (m *tuiModel) extendSelection(delta int) {
	if m.paneLen() == 0 {
		return
	}
	if m.selAnchor == nil {
		anchor := m.paneCursorRow()
		m.selAnchor = &anchor
		m.selKey = true
	}
	m.moveCursorRow(delta)
	m.selEnd = m.paneCursorRow()
}

// titleHeight is the pane's fixed header height, above the viewport.
func (m *tuiModel) titleHeight() int { return m.headerRows() }

// inPane reports whether a screen cell is inside the pane's viewport rows.
func (m *tuiModel) inPane(x, y int) bool {
	if x <= m.layout.leftW || x >= m.width {
		return false
	}
	return y >= m.titleHeight() && y < m.titleHeight()+m.vp.Height()
}

// paneRow resolves a screen cell to a content index in the pane's raw lines,
// or -1 when the cell is outside the pane or past the content.
func (m *tuiModel) paneRow(x, y int) int {
	if !m.inPane(x, y) {
		return -1
	}
	idx := m.vp.YOffset() + y - m.titleHeight()
	if idx < 0 || idx >= m.paneLen() {
		return -1
	}
	return idx
}

// paneRowAt clamps any pointer row into the pane's content, so a drag that
// leaves the viewport still selects the nearest line. The marker row is not
// content: it overwrites the line behind it, so it is not selectable either.
func (m *tuiModel) paneRowAt(y int) int {
	n := m.paneLen()
	if n == 0 {
		return -1
	}
	last := m.vp.Height() - 1
	if !m.follow && m.pending > 0 {
		last-- // the `↓ N new` marker owns this row
	}
	last = max(last, 0)
	row := min(max(y-m.titleHeight(), 0), last)
	idx := m.vp.YOffset() + row
	return min(max(idx, 0), n-1)
}

// dragSelection moves the frozen selection's end to the row under the pointer.
func (m *tuiModel) dragSelection(y int) {
	if m.selAnchor == nil {
		return
	}
	// The drag, not the press, freezes the tail: only a real selection gesture
	// stops the stream.
	if m.follow {
		m.pauseTail()
	}
	if idx := m.paneRowAt(y); idx >= 0 {
		m.selEnd = idx
	}
}

// copySelection sends the selection to the clipboard and clears the highlight.
// A click without a drag copies one line.
func (m *tuiModel) copySelection() tea.Cmd {
	if m.selAnchor == nil {
		return nil
	}
	anchor := *m.selAnchor
	m.selAnchor = nil

	lo, hi := anchor, m.selEnd
	if lo > hi {
		lo, hi = hi, lo
	}
	lo = max(lo, 0)
	hi = min(hi, m.paneLen()-1)
	if lo > hi {
		return nil
	}

	raw := m.copyLines(lo, hi)
	if len(raw) == 0 {
		return nil
	}
	payload, n, truncated := copyPayload(raw)
	if payload == "" {
		// Non-empty selection with nothing copied means one line is over the cap.
		m.copyHint = "line too long — not copied"
		m.copyUntil = m.now.Add(hintDuration)
		return nil
	}
	m.copyHint = copyMessage(n, truncated)
	m.copyUntil = m.now.Add(hintDuration)
	return copyToClipboard(payload)
}

// rowAt resolves a screen cell to a list row index, or -1 for none. The fs row
// at the top and the version row at the bottom are never list rows.
func (m *tuiModel) rowAt(x, y int) int {
	if y < 1 || y >= m.height-1 || x < 0 || x >= m.layout.leftW {
		return -1
	}
	idx := m.layout.offset + y - 1
	if idx < 0 || idx >= m.listLen() {
		return -1
	}
	return idx
}

// wheelCols is the columns one sideways wheel tick pans the log pane.
const wheelCols = 4

// panBy pans the log pane sideways; the next frame clamps it to the longest line.
func (m *tuiModel) panBy(cols int) {
	m.paneCol = max(0, m.paneCol+cols)
	m.vpDirty = true
}
