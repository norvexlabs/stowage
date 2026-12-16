package ui

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"charm.land/lipgloss/v2"
)

// RunLog is the log of a long run (a ship, a promote) on its writer. Plain, it is the writer
// itself: every write passes through as it is, and Step, Finish and the progress (progress.go) do
// nothing, so a log in a pipe or a file is the text the run printed before it had styles.
//
// Styled, it takes the log line by line: each line indented under the step it belongs to, a
// "warning:" prefix in the warning style; Step prints a header line as a step starts, and Finish a
// checklist of the steps, the one a failed run stopped in marked. A push's progress bar is the
// last line, erased before each log line and drawn again after it. Output the run's tools stream
// to the terminal themselves (Docker's builds) is never written through it: it comes between the
// header lines unchanged, and no bar is drawn while it runs (a bar is drawn only by a transfer).
type RunLog struct {
	w  io.Writer
	on bool

	mu      sync.Mutex
	partial []byte    // a line not ended yet
	steps   []runStep // the steps started, in order
	bar     transfers // the transfers in progress (progress.go)
	drawn   bool      // the bar's line is on the terminal
	drewAt  time.Time // when the bar was last drawn
	now     func() time.Time
	spin    *Spinner // the spinner the log is written through while it spins (Spin), nil when none
}

// runStep is a step of the run and the warnings logged while it ran.
type runStep struct {
	name     string
	warnings int
}

// RunLog is the run log of p's writer: styled when p is.
func (p Printer) RunLog() *RunLog {
	return &RunLog{w: p.W, on: p.On, now: time.Now}
}

var (
	stepMark  = "▸"
	doneMark  = "✓"
	warnMark  = "!"
	failMark  = "✗"
	stepStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Cyan)
)

// Write logs b. Plain, it is written as it is; styled, each complete line is written styled, and
// what follows the last newline waits for the rest of its line.
func (l *RunLog) Write(b []byte) (int, error) {
	if !l.on {
		return l.w.Write(b)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.partial = append(l.partial, b...)
	for {
		i := bytes.IndexByte(l.partial, '\n')
		if i < 0 {
			break
		}
		line := string(l.partial[:i])
		l.partial = l.partial[i+1:]
		if err := l.line(line); err != nil {
			return 0, err
		}
	}
	return len(b), nil
}

// line writes one log line styled, the bar erased first and drawn again after it. Called with mu
// held.
func (l *RunLog) line(s string) error {
	l.erase()
	text := s
	if rest, ok := strings.CutPrefix(s, "warning: "); ok {
		text = warn.Render("warning:") + " " + rest
		if n := len(l.steps); n > 0 {
			l.steps[n-1].warnings++
		}
	}
	if len(l.steps) > 0 {
		text = "  " + text
	}
	if _, err := fmt.Fprintln(l.out(), text); err != nil {
		return err
	}
	l.draw(true)
	return nil
}

// Step starts the run's step name: styled, its header line; a step of the name the current one
// has goes on under its header. Plain, nothing.
func (l *RunLog) Step(name string) {
	if !l.on {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if n := len(l.steps); n > 0 && l.steps[n-1].name == name {
		return
	}
	l.flush()
	l.erase()
	l.steps = append(l.steps, runStep{name: name})
	fmt.Fprintln(l.out(), stepStyle.Render(stepMark+" "+name))
	l.draw(true)
}

// Finish ends the run: styled, its bar erased, a line not ended written, then the checklist of
// its steps — each done, done with warnings (their number), or, the last one when err is set,
// where the run stopped. Plain, or with no step started, nothing.
func (l *RunLog) Finish(err error) {
	if !l.on {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flush()
	l.erase()
	l.bar = transfers{}
	if len(l.steps) == 0 {
		return
	}
	fmt.Fprintln(l.out())
	for i, s := range l.steps {
		mark, style := doneMark, ok
		text := s.name
		if s.warnings > 0 {
			mark, style = warnMark, warn
			text += fmt.Sprintf(" (%d warning%s)", s.warnings, plural(s.warnings))
		}
		if err != nil && i == len(l.steps)-1 {
			mark, style = failMark, failed
			text += " — stopped here"
		}
		fmt.Fprintf(l.out(), "%s %s\n", style.Render(mark), text)
	}
	l.steps = nil
}

// Spin shows a spinner and msg below the log until the spinner's Stop, as Printer.Spin does on
// the log's writer, styled when the log is: while it spins, what the log writes (a line another
// goroutine logs, a registry's resume) goes through the spinner, its line erased first, so the two
// never share a line. Plain, the spinner prints nothing and the log is written as it is.
func (l *RunLog) Spin(msg string) *Spinner {
	s := Printer{W: l.w, On: l.on}.Spin(msg)
	if !l.on {
		return s
	}
	s.stopped = func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.spin == s {
			l.spin = nil
		}
	}
	l.mu.Lock()
	l.spin = s
	l.mu.Unlock()
	return s
}

// out is where the styled log writes: the spinner under way, else the log's writer. Called with
// mu held.
func (l *RunLog) out() io.Writer {
	if l.spin != nil {
		return l.spin
	}
	return l.w
}

// flush writes a line not ended as a line. Called with mu held.
func (l *RunLog) flush() {
	if len(l.partial) > 0 {
		s := string(l.partial)
		l.partial = nil
		_ = l.line(s)
	}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
