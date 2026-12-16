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
	// bar is the log while a download shows its progress bar on the last line (Progress): each
	// line written erases the bar first and draws it again after; nil when none is shown.
	bar       *ui.RunLog
	transfers map[string]bool // the downloads the bar shows, by label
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

// out is the wait under way, else the progress bar's log while one is shown, else the terminal.
func (t *runTerm) out() io.Writer {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wait != nil {
		return t.wait
	}
	if t.bar != nil {
		return t.bar
	}
	return t.f
}

// Write writes b where the log goes now (out): what a registry client logs (a download's resume)
// erases a spinner's line or a bar first, and never shares it.
func (t *runTerm) Write(b []byte) (int, error) { return t.out().Write(b) }

// Progress shows a download on a bar on the terminal's last line (ui.RunLog.Progress), reporting
// whether it shows it: not while a wait's spinner holds that line, nor with total unknown.
func (t *runTerm) Progress(label string, done, total int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.wait != nil || total <= 0 {
		return false
	}
	if t.bar == nil {
		t.bar = ui.Printer{W: t.f, On: true}.RunLog()
		t.transfers = map[string]bool{}
	}
	t.transfers[label] = true
	return t.bar.Progress(label, done, total)
}

// ProgressDone ends the download label's bar; once none is left, the bar's line is erased and the
// log written to the terminal again.
func (t *runTerm) ProgressDone(label string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.transfers[label] {
		return
	}
	delete(t.transfers, label)
	t.bar.ProgressDone(label)
	if len(t.transfers) == 0 {
		t.bar.Finish(nil) // a line not ended yet, written; no step was started, so no checklist
		t.bar, t.transfers = nil, nil
	}
}

// logWriter is where what the run logs from outside Options (a registry client's resumes, a
// download's progress lines) is written: on a styled terminal, through the wait or the bar under
// way when it is written (runTerm.Write); else the log itself.
func (o *Options) logWriter() io.Writer {
	if t := o.styledLog(); t != nil {
		return t
	}
	return o.Log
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

// lockWait is the wait for a lock another run holds: waiting, which flock.Take calls once the
// wait begins, logs msg and, on a terminal, shows a spinner until stop, called once Take returns
// (it does nothing when Take never waited).
func (o *Options) lockWait(msg string) (waiting func(), stop func()) {
	end := func() {}
	waiting = func() {
		o.logf("%s", msg)
		_, end = o.wait("waiting for the lock")
	}
	return waiting, func() { end() }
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
