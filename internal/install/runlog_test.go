package install

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/norvexlabs/stowage/internal/tune"
	"github.com/norvexlabs/stowage/internal/ui"
)

// styledLogFile is a log the run styles: a file standing for its terminal.
func styledLogFile(t *testing.T) (*os.File, Options) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f, Options{Log: f, term: &runTerm{f: f}}
}

func readLog(t *testing.T, f *os.File) string {
	t.Helper()
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// With no terminal, the log is written as it is and a wait is the log itself: a tool streaming to
// it gets the very writer (a terminal's descriptor passes to it as before).
func TestPlainLogAndWait(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	o := Options{Log: &b}
	o.logf("warning: %s", "x")
	w, stop := o.wait("pulling")
	if w != io.Writer(&b) {
		t.Errorf("a plain wait's writer is %T", w)
	}
	stop()
	if b.String() != "warning: x\n" {
		t.Errorf("%q", b.String())
	}
	// A terminal the log no longer is (a job's log), or a result going out as JSON: plain too.
	f, styled := styledLogFile(t)
	for name, o := range map[string]Options{"another log": {Log: &b, term: styled.term}, "--json": {Log: f, Machine: &b, term: styled.term}} {
		if o.styledLog() != nil {
			t.Errorf("%s: styled", name)
		}
		if w, stop := o.wait("x"); w != o.Log {
			t.Errorf("%s: the wait's writer is %T", name, w)
		} else {
			stop()
		}
	}
}

// On its terminal, a log line is styled, its text kept; a wait's spinner takes the lines logged
// meanwhile, a wait within it is the same one, and once it stops the log is the terminal again.
func TestStyledLogAndWait(t *testing.T) {
	t.Parallel()
	f, o := styledLogFile(t)
	o.logf("warning: %s", "x")
	w, stop := o.wait("pulling api")
	if _, ok := w.(*ui.Wait); !ok {
		t.Fatalf("the wait's writer is %T", w)
	}
	if inner, stopInner := o.wait("again"); inner != w {
		t.Error("a wait within a wait is another")
	} else {
		stopInner()
	}
	if o.logOut() != w || o.term.out() != w {
		t.Error("the log's output is not the wait under way")
	}
	o.logf("pulling %s", "api")
	io.WriteString(w, "sha256:1")
	io.WriteString(o.logOut(), "1\n")
	stop()
	stop()
	if o.term.wait != nil || o.logOut() != io.Writer(f) {
		t.Error("the stopped wait is still the log's")
	}
	out := readLog(t, f)
	if !strings.HasPrefix(out, ui.Printer{On: true}.Warn("warning:")+" x\n") {
		t.Errorf("the warning is not styled: %q", out)
	}
	// Each line logged during the wait erases the spinner's line first; the tool's output, written in
	// two pieces, is one line.
	if got := ansi.Strip(out); !strings.Contains(got, "\rpulling api\n") || !strings.Contains(got, "\rsha256:11\n") {
		t.Errorf("%q", got)
	}
}

// What a registry client logs (a download's resume) goes where the log goes when it is written:
// through the wait under way, its spinner's line erased first; plain, to the log itself.
func TestRegistryLogGoesThroughTheWait(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	if w := (&Options{Log: &b}).logWriter(); w != io.Writer(&b) {
		t.Errorf("plain, the registry's log is %T", w)
	}
	f, o := styledLogFile(t)
	reg := o.logWriter()
	_, stop := o.wait("reading the releases")
	io.WriteString(reg, "download x: EOF; resuming at 3 of 9 bytes\n")
	stop()
	io.WriteString(reg, "after\n")
	out := readLog(t, f)
	if !strings.Contains(out, "\r\x1b[2Kdownload x: EOF; resuming at 3 of 9 bytes\n") || !strings.HasSuffix(out, "\r\x1b[2Kafter\n") {
		t.Errorf("%q", out)
	}
}

// On a terminal, a download is a bar on the last line, which each line logged erases first; once
// it ends the bar is erased and the log is the terminal again. A wait's spinner holds the line:
// no bar is shown then, and the download says its progress as lines.
func TestStyledDownloadIsABar(t *testing.T) {
	t.Parallel()
	f, o := styledLogFile(t)
	reg := o.logWriter()
	if !o.term.Progress("atlas.qcow2", 5, 10) {
		t.Fatal("the bar is not shown")
	}
	io.WriteString(reg, "download atlas.qcow2: EOF; resuming at 5 of 10 bytes\n")
	o.term.ProgressDone("atlas.qcow2")
	o.term.ProgressDone("atlas.qcow2")
	if o.term.bar != nil || o.term.out() != io.Writer(f) {
		t.Error("the ended bar is still the log's")
	}
	out := readLog(t, f)
	if got := ansi.Strip(out); !strings.Contains(got, "atlas.qcow2") || !strings.Contains(got, "5 B of 10 B (50 %)") || !strings.Contains(out, "\r\x1b[2Kdownload atlas.qcow2: EOF") || !strings.HasSuffix(out, "\r\x1b[2K") {
		t.Errorf("%q", out)
	}
	_, stop := o.wait("pulling")
	defer stop()
	if o.term.Progress("atlas.qcow2", 5, 10) || o.term.bar != nil {
		t.Error("a bar is shown under a wait's spinner")
	}
}

// A lock's wait is logged once it begins, a spinner below it on a terminal until it ends; a lock
// taken at once says nothing.
func TestLockWait(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	o := Options{Log: &b}
	_, stop := o.lockWait("waiting for x")
	stop()
	waiting, stop := o.lockWait("waiting for x")
	waiting()
	stop()
	if b.String() != "waiting for x\n" {
		t.Errorf("plain: %q", b.String())
	}
	f, so := styledLogFile(t)
	waiting, stop = so.lockWait("waiting for x")
	waiting()
	if so.term.wait == nil {
		t.Error("no spinner while the lock is waited for")
	}
	stop()
	if so.term.wait != nil {
		t.Error("the spinner outlives the wait")
	}
	if got := ansi.Strip(readLog(t, f)); !strings.HasPrefix(got, "waiting for x\n") || !strings.Contains(got, "waiting for the lock") {
		t.Errorf("%q", got)
	}
}

func TestImageName(t *testing.T) {
	t.Parallel()
	for ref, want := range map[string]string{
		"ghcr.io/acme/notes/notes-api@sha256:11": "notes-api",
		"localhost:5000/notes-web:1.0":           "notes-web",
		"postgres":                               "postgres",
	} {
		if got := imageName(ref); got != want {
			t.Errorf("%s: %q", ref, got)
		}
	}
}

// Styled, the services are a table with a header holding every cell, the down ones said below
// it as plain does.
func TestStyledServices(t *testing.T) {
	t.Parallel()
	list := []Service{
		{Service: "api", State: "running", Health: "healthy", Image: "notes-api@sha256:11"},
		{Service: "web", State: "running", Health: "starting", Image: "notes-web"},
		{Service: "seed", State: "exited", Image: "notes-api"},
		{Service: "worker", State: "exited", ExitCode: 1, Image: "notes-worker"},
	}
	var b bytes.Buffer
	if err := printServices(ui.Printer{W: &b, On: true}, list); err != nil {
		t.Fatal(err)
	}
	got := ansi.Strip(b.String())
	for _, want := range []string{"SERVICE", "STATE", "IMAGE", "running (healthy)", "running (starting)", "notes-api@sha256:11", "worker", "down: worker exited 1\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q:\n%s", want, got)
		}
	}
	if !strings.Contains(b.String(), ui.Printer{On: true}.Error("exited")) || !strings.Contains(b.String(), ui.Printer{On: true}.OK("running (healthy)")) {
		t.Errorf("the states are not coloured: %q", b.String())
	}
}

// Styled, docker ps is the services' table, read from Compose's JSON.
func TestStyledDockerPs(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	// A declared service with no container is listed, and down, as status says.
	st := &stackOf{services: "api\nworker\n"}
	st.set(`{"ID":"c1","Service":"api","State":"running","Image":"notes-api"}`+"\n", "")
	e.docker.answer = st.answer
	in := e.installer(nil)
	env, err := in.open()
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := in.psTable(context.Background(), env, ui.Printer{W: &b, On: true}); err != nil {
		t.Fatal(err)
	}
	if got := ansi.Strip(b.String()); !strings.Contains(got, "SERVICE") || !strings.Contains(got, "api") || !strings.Contains(got, "notes-api") || !strings.Contains(got, "down: worker ") {
		t.Errorf("%q", got)
	}
}

// Styled, tune's report is a table with a header, its cells those of the plain one.
func TestStyledTune(t *testing.T) {
	t.Parallel()
	items := []tune.Item{
		{State: tune.OK, Kind: "sysctl", Name: "vm.swappiness", Have: "10", Want: "10"},
		{State: tune.Differs, Kind: "module", Name: "tun", Have: "absent", Want: "present"},
		{State: tune.Advice, Kind: "nic", Name: "eth0", Have: "ethtool is not installed", Want: ""},
	}
	var b bytes.Buffer
	if err := printTune(ui.Printer{W: &b, On: true}, items); err != nil {
		t.Fatal(err)
	}
	got := ansi.Strip(b.String())
	for _, want := range []string{"STATE", "SETTING", "sysctl vm.swappiness", "10 → 10", "absent → present", "ethtool is not installed", "advice"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q:\n%s", want, got)
		}
	}
}

// Styled, a job's log lines get the run log's styles, indented as plain.
func TestStyledJobLog(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	f := &jobEvents{pr: ui.Printer{On: true}}
	(&hostClient{}).logged(&b, f, JobStatus{Log: []string{"warning: x", "dumping the database"}, LogTotal: 2})
	if !strings.HasPrefix(b.String(), "  "+ui.Printer{On: true}.Warn("warning:")) || ansi.Strip(b.String()) != "  warning: x\n  dumping the database\n" || f.since != 2 {
		t.Errorf("%q", b.String())
	}
}
