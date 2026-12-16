package ui

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// Off, a run log is its writer: every write passes through as it is, a line not ended included,
// and the steps, the progress and Finish print nothing.
func TestPlainRunLogPassesThrough(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	l := Printer{W: &b}.RunLog()
	l.Step("plan")
	fmt.Fprint(l, "image api: build\nwarning: x")
	if l.Progress("disk", 10, 100) {
		t.Error("plain progress shown")
	}
	fmt.Fprint(l, " y\n")
	l.ProgressDone("disk")
	l.Step("release")
	l.Finish(errors.New("stopped"))
	if want := "image api: build\nwarning: x y\n"; b.String() != want {
		t.Errorf("%q, want %q", b.String(), want)
	}
}

// On, a step prints its header once, the lines logged under it are indented, a warning counted;
// Finish prints the checklist, the step a failed run stopped in marked, a line not ended written.
func TestStyledRunLogIsAChecklist(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	l := Printer{W: &b, On: true}.RunLog()
	fmt.Fprintln(l, "before any step")
	l.Step("plan")
	l.Step("plan")
	fmt.Fprint(l, "image api: bu")
	fmt.Fprint(l, "ild\nwarning: one\n")
	l.Step("audit")
	fmt.Fprintln(l, "warning: two")
	fmt.Fprintln(l, "warning: three")
	l.Step("release")
	fmt.Fprint(l, "not ended")
	l.Finish(errors.New("refused"))
	want := "before any step\n" +
		"▸ plan\n" +
		"  image api: build\n" +
		"  warning: one\n" +
		"▸ audit\n" +
		"  warning: two\n" +
		"  warning: three\n" +
		"▸ release\n" +
		"  not ended\n" +
		"\n" +
		"! plan (1 warning)\n" +
		"! audit (2 warnings)\n" +
		"✗ release — stopped here\n"
	if got := ansi.Strip(b.String()); got != want || got == b.String() {
		t.Errorf("%s\nwant\n%s", got, want)
	}
	// A run that succeeds marks each step done; Finish again, or with no step, prints nothing.
	b.Reset()
	l.Step("plan")
	l.Finish(nil)
	l.Finish(nil)
	if got := ansi.Strip(b.String()); got != "▸ plan\n\n✓ plan\n" {
		t.Errorf("%q", got)
	}
}

// fakeClock is a clock a test moves.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *fakeClock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

// On, a transfer's progress is a bar on the last line, redrawn at most every redrawEvery, erased
// before a log line and drawn again after it; transfers at once share it; done, it is erased.
func TestStyledProgressIsABarOnTheLastLine(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	l := Printer{W: &b, On: true}.RunLog()
	c := &fakeClock{t: time.Unix(0, 0)}
	l.now = c.now
	if l.Progress("disk.qcow2", 0, 0) || b.Len() != 0 { // a size not known: nothing
		t.Fatalf("unknown size drew %q", b.String())
	}
	if !l.Progress("disk.qcow2", 512<<20, 2<<30) {
		t.Error("styled progress not shown")
	}
	first := b.String()
	if s := ansi.Strip(first); !strings.HasPrefix(first, eraseLine) || !strings.Contains(s, "disk.qcow2") || !strings.HasSuffix(s, "512.0 MiB of 2.0 GiB (25 %)") {
		t.Fatalf("bar %q", s)
	}
	l.Progress("disk.qcow2", 1<<30, 2<<30) // within redrawEvery: not drawn
	if b.String() != first {
		t.Fatalf("redrawn within %s: %q", redrawEvery, b.String())
	}
	c.add(redrawEvery)
	l.Progress("disk.qcow2", 1<<30, 2<<30)
	if !strings.HasSuffix(ansi.Strip(b.String()), "1.0 GiB of 2.0 GiB (50 %)") {
		t.Fatalf("not redrawn after %s: %q", redrawEvery, ansi.Strip(b.String()))
	}
	// A log line erases the bar's line first, then the bar is drawn below it.
	b.Reset()
	fmt.Fprintln(l, "push disk.qcow2: retry")
	if out := b.String(); !strings.HasPrefix(out, eraseLine+"push disk.qcow2: retry\n"+eraseLine) || !strings.Contains(ansi.Strip(out), "(50 %)") {
		t.Fatalf("line under the bar: %q", out)
	}
	// Two transfers share the line, summed.
	l.Progress("disk.raw", 0, 2<<30)
	c.add(redrawEvery)
	l.Progress("disk.raw", 1<<30, 2<<30)
	if s := ansi.Strip(b.String()); !strings.HasSuffix(s, "2.0 GiB of 4.0 GiB (50 %)") || !strings.Contains(s, "2 transfers") {
		t.Fatalf("two transfers: %q", s)
	}
	l.ProgressDone("disk.unknown") // not begun: nothing
	l.ProgressDone("disk.raw")
	if s := ansi.Strip(b.String()); !strings.HasSuffix(s, "1.0 GiB of 2.0 GiB (50 %)") {
		t.Fatalf("one left: %q", s)
	}
	b.Reset()
	l.ProgressDone("disk.qcow2")
	if b.String() != eraseLine {
		t.Fatalf("done: %q", b.String())
	}
	// No bar left: a log line is written alone.
	b.Reset()
	fmt.Fprintln(l, "after")
	if b.String() != "after\n" {
		t.Fatalf("%q", b.String())
	}
}

// Finish erases a bar still drawn, and forgets its transfers.
func TestFinishErasesTheBar(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	l := Printer{W: &b, On: true}.RunLog()
	l.Progress("x", 1, 2)
	l.Finish(errors.New("stopped"))
	if !strings.HasSuffix(b.String(), eraseLine) {
		t.Fatalf("%q", b.String())
	}
	b.Reset()
	fmt.Fprintln(l, "after")
	if b.String() != "after\n" {
		t.Fatalf("a bar drawn again after Finish: %q", b.String())
	}
}

// Writes and progress from several goroutines (a push beside the run's log) are serialized.
func TestRunLogIsSafeForConcurrentUse(t *testing.T) {
	t.Parallel()
	var b syncBuffer
	l := Printer{W: &b, On: true}.RunLog()
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for j := range 50 {
				fmt.Fprintf(l, "line %d %d\n", i, j)
				l.Progress(fmt.Sprint(i), int64(j), 50)
			}
			l.ProgressDone(fmt.Sprint(i))
		})
	}
	wg.Wait()
	l.Finish(nil)
	if n := strings.Count(ansi.Strip(b.String()), "line "); n != 200 {
		t.Errorf("%d lines", n)
	}
}

// ByteSize on both sides of each unit.
func TestByteSize(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1<<20 - 1: "1.0 MiB", 1023*1024 + 900: "1023.9 KiB", 1 << 20: "1.0 MiB", 1 << 30: "1.0 GiB", 5 << 40: "5120.0 GiB"} {
		if got := ByteSize(n); got != want {
			t.Errorf("ByteSize(%d) = %q, want %q", n, got, want)
		}
	}
}

// The bar's line fits 80 columns whatever its label and sizes: a wrapped line is not erased whole.
func TestTheBarFitsALine(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	l := Printer{W: &b, On: true}.RunLog()
	l.Progress("a-disk-image-with-a-very-long-title.qcow2", 1<<40-1<<20, 1<<40-1)
	s := strings.TrimPrefix(ansi.Strip(b.String()), "\r")
	if w := ansi.StringWidth(s); w > 80 || !strings.Contains(s, "…") {
		t.Errorf("%d columns: %q", w, s)
	}
}

// Styled, a line the log takes while its spinner spins goes through the spinner: the spinner's
// line erased first, so the two never share a line; once stopped, the log writes as before.
func TestStyledRunLogWritesThroughItsSpinner(t *testing.T) {
	t.Parallel()
	var b syncBuffer
	l := Printer{W: &b, On: true}.RunLog()
	s := l.Spin("reading the registry")
	for !strings.Contains(ansi.Strip(b.String()), "reading the registry") {
		time.Sleep(time.Millisecond)
	}
	fmt.Fprintln(l, "download x: EOF; resuming at 3 of 9 bytes")
	s.Stop()
	out := b.String()
	if !strings.Contains(out, eraseLine+"download x: EOF; resuming at 3 of 9 bytes\n") {
		t.Errorf("the line was not written through the spinner: %q", out)
	}
	fmt.Fprintln(l, "after")
	if b.String() != out+"after\n" {
		t.Errorf("stopped, the log writes as it is: %q", b.String())
	}
}

// Plain, the log's spinner prints nothing and the log's lines pass as they are.
func TestPlainRunLogSpinnerPrintsNothing(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	l := Printer{W: &b}.RunLog()
	s := l.Spin("reading the registry")
	fmt.Fprintln(l, "download x: EOF; resuming at 3 of 9 bytes")
	s.Stop()
	if b.String() != "download x: EOF; resuming at 3 of 9 bytes\n" {
		t.Errorf("%q", b.String())
	}
}
