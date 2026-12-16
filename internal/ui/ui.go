// Package ui is the terminal output of Stowage's commands (`stowage` and each `<short>-stow`):
// whether a writer gets styled output, the styles, tables and a spinner for waits. Styled output is
// for a person at a terminal; everywhere else (a pipe, a file, --json, accessible mode, NO_COLOR)
// every function here prints exactly the plain text the command printed before it had styles, so
// a program reading the output never sees a difference.
package ui

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"charm.land/bubbles/v2/spinner"
	"charm.land/lipgloss/v2"
	"charm.land/lipgloss/v2/table"
	"golang.org/x/term"
)

// Accessible reports whether the environment asks for plain, line-by-line output and prompts:
// ACCESSIBLE set to a non-empty value, or TERM=dumb. It is the one rule the prompts and the styles
// share; lookupEnv is os.LookupEnv but in tests.
func Accessible(lookupEnv func(string) (string, bool)) bool {
	a, _ := lookupEnv("ACCESSIBLE")
	t, _ := lookupEnv("TERM")
	return a != "" || t == "dumb"
}

// Styled reports whether output to w is styled: w is a terminal, plain (--json, --sarif or
// --accessible given) is false, the environment does not ask for accessible mode (Accessible) and
// NO_COLOR is unset (https://no-color.org: set to anything, even empty, it turns styles off).
func Styled(w io.Writer, plain bool, lookupEnv func(string) (string, bool)) bool {
	f, ok := w.(*os.File)
	return styled(ok && term.IsTerminal(int(f.Fd())), plain, lookupEnv)
}

func styled(terminal, plain bool, lookupEnv func(string) (string, bool)) bool {
	if plain || Accessible(lookupEnv) {
		return false
	}
	if _, set := lookupEnv("NO_COLOR"); set {
		return false
	}
	return terminal
}

// PlainArgs reports whether a command line asks for machine output (--json, --sarif, with or
// without a value) or accessible mode (--accessible): what a printer made before the flags are
// parsed (the error a run ends with) reads to stay plain.
func PlainArgs(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		name, _, _ := strings.Cut(a, "=")
		switch name {
		case "--json", "--sarif", "--accessible":
			return true
		}
	}
	return false
}

// Printer writes to W, styled when On.
type Printer struct {
	W  io.Writer
	On bool
}

// New is the printer of w: styled per Styled with the process's environment.
func New(w io.Writer, plain bool) Printer {
	return Printer{W: w, On: Styled(w, plain, os.LookupEnv)}
}

var (
	heading = lipgloss.NewStyle().Bold(true)
	ok      = lipgloss.NewStyle().Foreground(lipgloss.Green).Bold(true)
	warn    = lipgloss.NewStyle().Foreground(lipgloss.Yellow).Bold(true)
	failed  = lipgloss.NewStyle().Foreground(lipgloss.Red).Bold(true)
	dim     = lipgloss.NewStyle().Foreground(lipgloss.BrightBlack)
	key     = lipgloss.NewStyle().Foreground(lipgloss.Cyan)
)

// Width is the width in columns of the terminal p writes to when it is styled; 0 when it is not, or
// the width cannot be read: plain output never depends on a terminal.
func (p Printer) Width() int {
	f, ok := p.W.(*os.File)
	if !p.On || !ok {
		return 0
	}
	w, _, err := term.GetSize(int(f.Fd()))
	if err != nil {
		return 0
	}
	return w
}

func (p Printer) style(s lipgloss.Style, text string) string {
	if !p.On {
		return text
	}
	return s.Render(text)
}

// Heading is text as a heading.
func (p Printer) Heading(text string) string { return p.style(heading, text) }

// Bold is text in bold, its colour the terminal's.
func (p Printer) Bold(text string) string { return p.style(heading, text) }

// OK is text as a success.
func (p Printer) OK(text string) string { return p.style(ok, text) }

// Warn is text as a warning.
func (p Printer) Warn(text string) string { return p.style(warn, text) }

// Error is text as an error.
func (p Printer) Error(text string) string { return p.style(failed, text) }

// Dim is text of lesser weight.
func (p Printer) Dim(text string) string { return p.style(dim, text) }

// Warning prints "warning: <msg>" and a newline, the prefix styled.
func (p Printer) Warning(msg string) {
	fmt.Fprintf(p.W, "%s %s\n", p.Warn("warning:"), msg)
}

// ErrorLine prints "<prefix> <msg>" and a newline, the prefix styled as an error.
func (p Printer) ErrorLine(prefix string, msg any) {
	fmt.Fprintf(p.W, "%s %v\n", p.Error(prefix), msg)
}

// Field prints one line of a key/value listing: the key padded to width, a space, the value. The
// padding is counted on the key's plain text, so a styled key lines up as the plain one does.
func (p Printer) Field(width int, k, value string) {
	pad := ""
	if n := width - len([]rune(k)); n > 0 {
		pad = strings.Repeat(" ", n)
	}
	fmt.Fprintf(p.W, "%s%s %s\n", p.style(key, k), pad, value)
}

// Table prints headers and rows. Plain, it is the text/tabwriter layout every table printed before
// (columns two spaces apart, cells padded with spaces, a row's cells joined by tabs: a short row
// ends early); styled, a lipgloss table with a bold header and no border.
func (p Printer) Table(headers []string, rows [][]string) error {
	if !p.On {
		tw := tabwriter.NewWriter(p.W, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, strings.Join(headers, "\t"))
		for _, r := range rows {
			fmt.Fprintln(tw, strings.Join(r, "\t"))
		}
		return tw.Flush()
	}
	width := len(headers)
	for _, r := range rows {
		width = max(width, len(r))
	}
	full := make([][]string, len(rows))
	for i, r := range rows {
		full[i] = append(append([]string{}, r...), make([]string, width-len(r))...)
	}
	hs := append(append([]string{}, headers...), make([]string, width-len(headers))...)
	t := table.New().Headers(hs...).Rows(full...).
		Border(lipgloss.HiddenBorder()).BorderTop(false).BorderBottom(false).BorderLeft(false).BorderRight(false).
		BorderHeader(false).BorderColumn(false).
		StyleFunc(func(row, _ int) lipgloss.Style {
			s := lipgloss.NewStyle().PaddingRight(2)
			if row == table.HeaderRow {
				return s.Inherit(heading).Foreground(lipgloss.Cyan)
			}
			return s
		})
	// Each line without the padding of its last cell, which a narrow terminal would wrap.
	lines := strings.Split(strings.TrimRight(t.Render(), "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	_, err := fmt.Fprintln(p.W, strings.Join(lines, "\n"))
	return err
}

// Spinner is a wait shown on a terminal: bubbles' MiniDot frames and a message, redrawn until
// Stop. It is also a writer: a line written while it spins (a warning the wait logs) erases the
// spinner's line first, and the next frame draws below it.
type Spinner struct {
	w    io.Writer
	on   bool
	mu   sync.Mutex
	done chan struct{}
	wg   sync.WaitGroup
	once sync.Once
	// stopped, when set, is called once Stop ended the spinner (RunLog.Spin's: the log no longer
	// writes through it).
	stopped func()
}

// Spin shows a spinner and msg on p's writer until Stop, which erases its line. Not styled, it
// prints nothing and its writer passes every write through: a wait in a log or a pipe prints what
// it printed before.
func (p Printer) Spin(msg string) *Spinner {
	return spin(p.W, p.On, msg, spinner.MiniDot.Frames, spinner.MiniDot.FPS)
}

func spin(w io.Writer, on bool, msg string, frames []string, every time.Duration) *Spinner {
	s := &Spinner{w: w, on: on, done: make(chan struct{})}
	if !on {
		return s
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(every)
		defer t.Stop()
		for i := 0; ; i++ {
			s.mu.Lock()
			fmt.Fprintf(w, "%s%s %s", eraseLine, dim.Render(frames[i%len(frames)]), dim.Render(msg))
			s.mu.Unlock()
			select {
			case <-s.done:
				s.mu.Lock()
				fmt.Fprint(w, eraseLine) // the output that follows starts on a clean line
				s.mu.Unlock()
				return
			case <-t.C:
			}
		}
	}()
	return s
}

// eraseLine returns the cursor to the line's start and erases the line.
const eraseLine = "\r\x1b[2K"

// Write writes b to the spinner's writer; while it spins, its line erased first.
func (s *Spinner) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.on {
		if _, err := io.WriteString(s.w, eraseLine); err != nil {
			return 0, err
		}
	}
	return s.w.Write(b)
}

// Stop ends the spinner and erases its line; a second call does nothing.
func (s *Spinner) Stop() {
	s.once.Do(func() {
		close(s.done)
		s.wg.Wait()
		s.mu.Lock()
		s.on = false
		s.mu.Unlock()
		if s.stopped != nil {
			s.stopped()
		}
	})
}
