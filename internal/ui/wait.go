package ui

import (
	"bytes"
	"io"
	"sync"
)

// Wait is a spinner over a wait whose output streams on as it runs (a tool's, a job's log): what
// is written to it is printed a whole line at a time above the spinner, so a line the tool writes
// in pieces is never erased by the spinner's next frame. Not styled, it is p's writer as it is.
type Wait struct {
	w    io.Writer
	s    *Spinner // nil when not styled
	mu   sync.Mutex
	buf  []byte // a line not ended yet
	done bool
}

// Wait starts a spinner and msg on p's writer, until Stop. Not styled, it prints nothing and
// every write goes through as it is, when it is made.
func (p Printer) Wait(msg string) *Wait {
	w := &Wait{w: p.W}
	if p.On {
		w.s = p.Spin(msg)
	}
	return w
}

// Write prints each whole line of b above the spinner, keeping a last unended one for the next
// write or Stop; once stopped, or not styled, it writes b as it is.
func (w *Wait) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.s == nil || w.done {
		return w.w.Write(b)
	}
	w.buf = append(w.buf, b...)
	if i := bytes.LastIndexByte(w.buf, '\n'); i >= 0 {
		lines := w.buf[:i+1]
		_, err := w.s.Write(lines)
		w.buf = append(w.buf[:0:0], w.buf[i+1:]...)
		if err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

// Stop ends the spinner, erasing its line, then prints the unended line it kept; a second call
// does nothing.
func (w *Wait) Stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.s == nil || w.done {
		return
	}
	w.done = true
	w.s.Stop()
	if len(w.buf) > 0 {
		_, _ = w.w.Write(w.buf)
		w.buf = nil
	}
}
