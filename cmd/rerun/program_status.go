package main

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// programStatus mirrors each row's build and health cells to the terminal as
// OSC 7501 program status: one record per row and cell under this run's
// subtree, for terminals that list them (Rex), and a summary in the record
// with no id, the only one herdr-core reads. It holds no state of its own
// beyond what it last reported: sync derives every record from the rows.
//
// The summary rides on View, so Bubble Tea writes it and re-sends it when the
// program resumes. The per-row records go out through tea.Raw, which Bubble
// Tea runs as concurrent commands that can arrive out of order; see
// statusQueue.
type programStatus struct {
	term   io.Writer
	run    string
	active map[statusKey]statusRecord
	queued *statusQueue
	// whole is the summary View reports. It starts idle and never goes back
	// to none: clearing the record with no id clears every record in the pane.
	whole statusReport
	// herdr, inside herdr 0.9.5, also gets the summary through its CLI.
	herdr *herdrReporter
}

type statusKey struct{ target, topic string }

// statusRecord is the id a record was reported under, so a change reuses it
// instead of hashing the target again.
type statusRecord struct {
	id   string
	last statusReport
}

func newProgramStatus(term io.Writer) *programStatus {
	return &programStatus{
		term: term, run: runID(), active: map[statusKey]statusRecord{},
		queued: &statusQueue{}, whole: reportIdle,
	}
}

func (s *programStatus) summary() *tea.ProgramStatus {
	return &tea.ProgramStatus{State: s.whole.state, App: "rerun", Message: s.whole.msg}
}

// statusQueue holds records until a tea.Raw writes them. Bubble Tea formats a
// Raw's value with fmt.Sprint when it writes it, and String takes everything
// queued by then, in order: whichever Raw lands first carries every record,
// and the later ones find the queue empty. The lock keeps that true wherever
// String runs, so an old error never lands after its clear.
type statusQueue struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (q *statusQueue) add(seq string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.buf.WriteString(seq)
}

func (q *statusQueue) String() string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.buf.String()
	q.buf.Reset()
	return out
}

// runID names this run's subtree: two rerun instances watching the same target
// must not share records.
func runID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", os.Getpid())
	}
	return hex.EncodeToString(b[:])
}

// sync updates the summary, queues every record that changed since the last
// call and clears the ones no row holds any more, removed rows included. It
// returns the Raw that writes them, or nil when no record changed.
func (s *programStatus) sync(targets []*tuiTarget) tea.Cmd {
	rows := rowReports(targets)
	s.whole = summarize(rows)
	if s.herdr != nil {
		s.herdr.report(s.whole)
	}
	want := make(map[statusKey]statusReport, 2*len(rows))
	for _, r := range rows {
		if r.build != (statusReport{}) {
			want[statusKey{r.target, "build"}] = r.build
		}
		if r.health != (statusReport{}) {
			want[statusKey{r.target, "health"}] = r.health
		}
	}
	// Only what changed pays for a sort or a hash. An idle spinner tick
	// sends nothing.
	var clears, reports []statusKey
	for k := range s.active {
		if _, ok := want[k]; !ok {
			clears = append(clears, k)
		}
	}
	for k, r := range want {
		if rec, ok := s.active[k]; !ok || rec.last != r {
			reports = append(reports, k)
		}
	}
	if len(clears) == 0 && len(reports) == 0 {
		return nil
	}
	byKey := func(a, b statusKey) int {
		return cmp.Or(cmp.Compare(a.target, b.target), cmp.Compare(a.topic, b.topic))
	}
	slices.SortFunc(clears, byKey)
	slices.SortFunc(reports, byKey)
	for _, k := range clears {
		s.queued.add(ansi.ClearProgramStatusID(s.idFor(k)))
		delete(s.active, k)
	}
	for _, k := range reports {
		r := want[k]
		id := s.idFor(k)
		s.queued.add(ansi.SetProgramStatus(ansi.ProgramStatus{
			State: r.state, ID: id, App: "rerun", Title: statusTitle(k.target), Message: r.msg,
		}))
		s.active[k] = statusRecord{id: id, last: r}
	}
	return tea.Raw(s.queued)
}

// idFor is the record's id, computed once per target and key.
func (s *programStatus) idFor(k statusKey) string {
	if rec, ok := s.active[k]; ok {
		return rec.id
	}
	hash := sha256.Sum256([]byte(k.target))
	return fmt.Sprintf("rerun/%s/%x/%s", s.run, hash[:12], k.topic)
}

// close clears every record in the pane, on quit: the summary has no id, so
// it cannot be cleared alone, and Rex keeps a record after its program exits.
// The renderer is gone by then, so the clear goes to the terminal itself.
func (s *programStatus) close() {
	io.WriteString(s.term, ansi.ClearProgramStatus)
	clear(s.active)
	if s.herdr != nil {
		s.herdr.close()
	}
}

// statusTitle is the target name as printable UTF-8 of at most 192 bytes.
func statusTitle(name string) string {
	title := printable(name, false)
	if len(title) <= 192 {
		return title
	}
	n := 192
	for n > 0 && !utf8.RuneStart(title[n]) {
		n--
	}
	return title[:n]
}
