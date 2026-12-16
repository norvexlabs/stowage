package ui

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"text/tabwriter"
	"time"

	"github.com/charmbracelet/x/ansi"
)

func env(vars map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := vars[k]; return v, ok }
}

func TestStyledOnlyOnATerminalAskingForNothingPlain(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		terminal bool
		plain    bool
		vars     map[string]string
		want     bool
	}{
		{"a terminal", true, false, map[string]string{"TERM": "xterm-256color"}, true},
		{"no terminal", false, false, nil, false},
		{"--json", true, true, nil, false},
		{"ACCESSIBLE", true, false, map[string]string{"ACCESSIBLE": "1"}, false},
		{"ACCESSIBLE empty", true, false, map[string]string{"ACCESSIBLE": ""}, true},
		{"TERM=dumb", true, false, map[string]string{"TERM": "dumb"}, false},
		{"NO_COLOR", true, false, map[string]string{"NO_COLOR": "1"}, false},
		{"NO_COLOR empty", true, false, map[string]string{"NO_COLOR": ""}, false},
	} {
		if got := styled(c.terminal, c.plain, env(c.vars)); got != c.want {
			t.Errorf("%s: styled %v, want %v", c.name, got, c.want)
		}
	}
	// A buffer is no terminal, whatever the environment.
	if Styled(&bytes.Buffer{}, false, env(nil)) {
		t.Error("a buffer styled")
	}
}

func TestPlainArgs(t *testing.T) {
	t.Parallel()
	for args, want := range map[string]bool{
		"status":                 false,
		"status --json":          true,
		"audit --sarif=out.json": true,
		"install --accessible":   true,
		"releases --json=false":  true, // plain all the same: an error under it is no worse plain
		"exec api -- cat --json": false,
		"verify --jsonx":         false,
	} {
		if got := PlainArgs(strings.Fields(args)); got != want {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
}

// Off, every helper prints the text a command printed before it had styles.
func TestPlainPrinterPrintsThePlainText(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	p := Printer{W: &b}
	for _, f := range []func(string) string{p.Heading, p.Bold, p.OK, p.Warn, p.Error, p.Dim} {
		if got := f("text · ü"); got != "text · ü" {
			t.Errorf("styled off: %q", got)
		}
	}
	if w := p.Width(); w != 0 {
		t.Errorf("plain, a width of %d", w)
	}
	if w := (Printer{W: os.Stdout}).Width(); w != 0 {
		t.Errorf("plain on a file, a width of %d", w)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if n := (Printer{W: w, On: true}).Width(); n != 0 {
		t.Errorf("styled on a pipe, a width of %d", n)
	}
	p.Warning("the disk is full")
	p.ErrorLine("error:", fmt.Errorf("refusing: x"))
	if want := "warning: the disk is full\nerror: refusing: x\n"; b.String() != want {
		t.Errorf("%q, want %q", b.String(), want)
	}
}

// Field, off, is fmt's "%-*s %s\n" for any key and width (a key longer than the width included).
func TestPlainFieldIsFmtPadding(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(1, 2))
	keys := []string{"", "os", "registry", "endpoint", "a-long-route-name", "dür", "ca·x"}
	for range 500 {
		k, width := keys[r.IntN(len(keys))], r.IntN(14)
		var b bytes.Buffer
		Printer{W: &b}.Field(width, k, "value")
		if want := fmt.Sprintf("%-*s %s\n", width, k, "value"); b.String() != want {
			t.Fatalf("Field(%d, %q): %q, want %q", width, k, b.String(), want)
		}
	}
	// Styled, the key is padded on its text: the values line up as plain.
	var b bytes.Buffer
	Printer{W: &b, On: true}.Field(9, "tune", "default")
	if got := ansi.Strip(b.String()); got != "tune      default\n" || got == b.String() {
		t.Errorf("styled field %q (stripped %q)", b.String(), got)
	}
}

// Table, off, is the text/tabwriter layout the commands printed: columns two spaces apart, a short
// row ending early, an empty last cell padded.
func TestPlainTableIsTabwriter(t *testing.T) {
	t.Parallel()
	headers := []string{"NAME", "SIZE", "TIME"}
	rows := [][]string{{"a", "1.0 GiB", "2026-10-10T03:00:00Z"}, {"a-longer-name", "0.0 GiB", "2026", "a note"}, {"b", "", ""}}
	var want bytes.Buffer
	tw := tabwriter.NewWriter(&want, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tSIZE\tTIME")
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	if err := tw.Flush(); err != nil {
		t.Fatal(err)
	}
	var got bytes.Buffer
	if err := (Printer{W: &got}).Table(headers, rows); err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Errorf("plain table:\n%q\nwant:\n%q", got.String(), want.String())
	}
}

func TestStyledTableHoldsEveryCell(t *testing.T) {
	t.Parallel()
	rows := [][]string{{"beta", "1.0.0"}, {"stable", "0.9.0", "yanked: broken"}}
	var b bytes.Buffer
	if err := (Printer{W: &b, On: true}).Table([]string{"CHANNEL", "VERSION", "YANKED"}, rows); err != nil {
		t.Fatal(err)
	}
	plain := ansi.Strip(b.String())
	if plain == b.String() {
		t.Errorf("not styled: %q", b.String())
	}
	lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("%d lines:\n%s", len(lines), plain)
	}
	for i, cells := range [][]string{{"CHANNEL", "VERSION", "YANKED"}, rows[0], rows[1]} {
		for _, c := range cells {
			if !strings.Contains(lines[i], c) {
				t.Errorf("line %d %q lacks %q", i, lines[i], c)
			}
		}
	}
	for _, l := range strings.Split(b.String(), "\n") {
		if strings.HasSuffix(l, " ") {
			t.Errorf("a line ends padded: %q", l)
		}
	}
	// The columns line up: VERSION's column starts where 1.0.0 and 0.9.0 do.
	if col := strings.Index(lines[0], "VERSION"); strings.Index(lines[1], "1.0.0") != col || strings.Index(lines[2], "0.9.0") != col {
		t.Errorf("columns apart:\n%s", plain)
	}
}

// syncBuffer is a buffer the spinner's goroutine and the test share.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Off, a spinner prints nothing and passes the lines written to it through.
func TestPlainSpinnerPrintsNothing(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	s := Printer{W: &b}.Spin("waiting")
	fmt.Fprintln(s, "warning: skipping x")
	s.Stop()
	s.Stop()
	if b.String() != "warning: skipping x\n" {
		t.Errorf("%q", b.String())
	}
}

// On, it draws its frames, erases its line before a line written meanwhile, and erases it at Stop.
func TestSpinnerDrawsAndErases(t *testing.T) {
	t.Parallel()
	var b syncBuffer
	s := spin(&b, true, "waiting", []string{"A", "B"}, time.Millisecond)
	for !strings.Contains(ansi.Strip(b.String()), "B waiting") {
		time.Sleep(time.Millisecond)
	}
	fmt.Fprintln(s, "warning: skipping x")
	s.Stop()
	s.Stop()
	out := b.String()
	if !strings.Contains(out, eraseLine+"warning: skipping x\n") || !strings.HasSuffix(out, eraseLine) {
		t.Errorf("%q", out)
	}
	// Stopped, it is a plain writer: nothing erased any more.
	fmt.Fprintln(s, "after")
	if b.String() != out+"after\n" {
		t.Errorf("%q", b.String())
	}
}
