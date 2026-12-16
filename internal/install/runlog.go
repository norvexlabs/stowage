package install

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/norvexlabs/stowage/internal/ui"
)

// runTerm is the terminal a run's log is styled on: its lines styled (ui.Printer.LogLine) and its
// waits shown by a spinner (Options.wait). Every copy of the run's Options shares it.
type runTerm struct {
	f    *os.File
	mu   sync.Mutex
	wait *ui.Wait // the wait under way, nil when none
}

// newRunTerm is the terminal the run's log, log, is styled on: nil when its output is plain — not
// a terminal, --json, --sarif or --accessible on the command line, accessible mode, NO_COLOR
// (ui.Styled).
func newRunTerm(log io.Writer) *runTerm {
	f, ok := log.(*os.File)
	if !ok || !runPrinter(f).On {
		return nil
	}
	return &runTerm{f: f}
}

// runPrinter is the printer of w for this run: styled per ui.Styled, the command line's --json,
// --sarif and --accessible making it plain.
func runPrinter(w io.Writer) ui.Printer { return ui.New(w, ui.PlainArgs(os.Args[1:])) }

// styledLog is the terminal the log is styled on: nil when the run has none, when its log is no
// longer that terminal (a job's log, a buffer) or when its result goes out as JSON.
func (o *Options) styledLog() *runTerm {
	t := o.term
	if t == nil || o.Machine != nil {
		return nil
	}
	if f, ok := o.Log.(*os.File); !ok || f != t.f {
		return nil
	}
	return t
}

func (o *Options) logf(format string, a ...any) {
	t := o.styledLog()
	if t == nil {
		fmt.Fprintf(o.Log, format+"\n", a...)
		return
	}
	_, _ = io.WriteString(t.out(), ui.Printer{W: t.f, On: true}.LogLine(fmt.Sprintf(format, a...))+"\n")
}

// logOut is where output the log carries as it is (a tool's, a pod's log) is written: the wait
// under way when there is one, so its spinner's line is erased first, else the log.
func (o *Options) logOut() io.Writer {
	if t := o.styledLog(); t != nil {
		return t.out()
	}
	return o.Log
}

// out is the wait under way, else the terminal.
func (t *runTerm) out() io.Writer {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wait != nil {
		return t.wait
	}
	return t.f
}

// wait shows a spinner and msg below the log while a wait lasts, until stop: log is where the
// wait's own output (a tool's) goes, a whole line at a time above the spinner. Plain, log is
// o.Log itself and nothing more is printed. A wait within a wait is the first one's.
func (o *Options) wait(msg string) (log io.Writer, stop func()) {
	t := o.styledLog()
	if t == nil {
		return o.Log, func() {}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wait != nil {
		return t.wait, func() {}
	}
	w := ui.Printer{W: t.f, On: true}.Wait(msg)
	t.wait = w
	return w, func() {
		w.Stop() // a line written meanwhile goes through the stopped wait as it is
		t.mu.Lock()
		if t.wait == w {
			t.wait = nil
		}
		t.mu.Unlock()
	}
}

// imageName is the image ref names, its repository's last element without a tag or digest: what a
// spinner's short line shows.
func imageName(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndexByte(ref, '/'); i >= 0 {
		ref = ref[i+1:]
	}
	name, _, _ := strings.Cut(ref, ":")
	return name
}

// helmWaited runs helm with args, its output on the log, a spinner and msg shown while it runs
// (Options.wait): an install, an upgrade, a rollback or an uninstall that waits for the cluster.
func (in *Installer) helmWaited(ctx context.Context, msg string, args []string) error {
	log, stop := in.O.wait(msg)
	defer stop()
	_, err := in.helm(ctx, Cmd{Args: args, Stream: log})
	return err
}
