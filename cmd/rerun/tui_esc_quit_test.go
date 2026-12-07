package main

import "testing"

// esc on an idle main view asks to quit, the same modal q opens.
func TestEscOnIdleViewOpensQuitModal(t *testing.T) {
	m := newTestModel(t, target("web"))
	press(m, "esc")
	if !m.confirmQuit {
		t.Fatal("esc on an idle view did not open the quit modal")
	}
}

// esc peels the focused pane first; the quit modal waits for the next esc.
func TestEscOnFocusedPaneDoesNotOpenQuitModal(t *testing.T) {
	m := newTestModel(t, target("web"))
	m.paneFocus = true
	press(m, "esc")
	if m.confirmQuit || m.paneFocus {
		t.Fatalf("esc on a focused pane: confirmQuit=%v paneFocus=%v, want the pane unfocused and no modal", m.confirmQuit, m.paneFocus)
	}
}

// esc clears a live scope before it can ask to quit.
func TestEscOnScopedViewClearsScopeFirst(t *testing.T) {
	m := newTestModel(t, target("web"))
	m.applyScope(0, "")
	press(m, "esc")
	if m.confirmQuit || m.solo >= 0 {
		t.Fatalf("esc on a scoped view: confirmQuit=%v solo=%d, want the scope cleared and no modal", m.confirmQuit, m.solo)
	}
}

// A frozen selection is cleared by esc before the quit prompt is considered.
func TestEscOnSelectionDoesNotOpenQuitModal(t *testing.T) {
	m := newTestModel(t, target("web"))
	anchor := 0
	m.selAnchor = &anchor
	press(m, "esc")
	if m.confirmQuit || m.selAnchor != nil {
		t.Fatalf("esc on a selection: confirmQuit=%v selAnchor=%v, want the selection cleared and no modal", m.confirmQuit, m.selAnchor)
	}
}

// Esc inside the quit modal cancels it and does not reopen it.
func TestEscInsideQuitModalCancels(t *testing.T) {
	m := newTestModel(t, target("web"))
	m.confirmQuit = true
	cmd := press(m, "esc")
	if m.confirmQuit {
		t.Fatal("esc inside the quit modal left it open")
	}
	if cmd != nil {
		t.Fatal("esc inside the quit modal returned a command, want none")
	}
}
