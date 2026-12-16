package ui

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// Plain, a log line is printed as it is, whatever it holds.
func TestPlainLogLineIsTheLine(t *testing.T) {
	t.Parallel()
	p := Printer{}
	for _, l := range []string{"warning: x", "error: y", "note: z", "helm: installing notes", "pulling api", "", "\tpulling"} {
		if got := p.LogLine(l); got != l {
			t.Errorf("%q: %q", l, got)
		}
	}
}

// Styled, a log line's text is never changed, and each kind of start gets its style.
func TestStyledLogLineStylesItsStartAlone(t *testing.T) {
	t.Parallel()
	p := Printer{On: true}
	for _, c := range []struct{ line, styled string }{
		{"warning: the disk is full", p.Warn("warning:")},
		{"error: no answer", p.Error("error:")},
		{"note: the key is P-256", p.Key("note:")},
		{"helm: installing notes 1.0.0", p.Dim("helm:") + " " + p.Heading("installing")},
		{"kubectl: warning: gone", p.Dim("kubectl:") + " " + p.Warn("warning:")},
		{"pulling ghcr.io/acme/notes-api", p.Heading("pulling")},
		{"restoring the volume", p.Heading("restoring")},
	} {
		got := p.LogLine(c.line)
		if !strings.HasPrefix(got, c.styled) || ansi.Strip(got) != c.line {
			t.Errorf("%q: %q, want it to start with %q", c.line, got, c.styled)
		}
	}
	// No style: a word that is no step's verb, a prefix not followed by a space, an upper-case or
	// short word, a tool not listed.
	for _, l := range []string{"nothing differs", "warning:x", "Pulling x", "ring x", "docker: x", "the stack starts", "pulling"} {
		if got := p.LogLine(l); got != l {
			t.Errorf("%q styled: %q", l, got)
		}
	}
}

// Whatever the line, styling only adds escapes: stripped, it is the line.
func TestStyledLogLineKeepsAnyText(t *testing.T) {
	t.Parallel()
	words := []string{"warning:", "error:", "note:", "helm:", "pulling", "nothing", " ", "x", "\t", "é", "ing", ": ", "\n", "%s", "\x1b[0m"}
	r := rand.New(rand.NewPCG(1, 2))
	p := Printer{On: true}
	for range 2000 {
		var b strings.Builder
		for range r.IntN(6) {
			b.WriteString(words[r.IntN(len(words))])
		}
		l := b.String()
		if got := ansi.Strip(p.LogLine(l)); got != ansi.Strip(l) {
			t.Fatalf("%q: %q", l, got)
		}
	}
}

// Plain, a wait prints nothing and every write goes through as it is, at once.
func TestPlainWaitIsItsWriter(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	w := Printer{W: &b}.Wait("pulling")
	fmt.Fprint(w, "sha256:")
	if b.String() != "sha256:" {
		t.Errorf("a piece was held: %q", b.String())
	}
	fmt.Fprint(w, "abc\n")
	w.Stop()
	w.Stop()
	if b.String() != "sha256:abc\n" {
		t.Errorf("%q", b.String())
	}
}

// Styled, a line written in pieces is printed whole above the spinner, never erased by it; the
// piece left at Stop is printed once the spinner's line is erased.
func TestStyledWaitPrintsWholeLines(t *testing.T) {
	t.Parallel()
	var b syncBuffer
	w := Printer{W: &b, On: true}.Wait("pulling")
	fmt.Fprint(w, "sha256:")
	if strings.Contains(ansi.Strip(b.String()), "sha256:") {
		t.Errorf("a piece was printed, which the next frame erases: %q", b.String())
	}
	fmt.Fprint(w, "abc\nnext ")
	fmt.Fprint(w, "line\nlast")
	w.Stop()
	out := b.String()
	if !strings.Contains(out, eraseLine+"sha256:abc\n") || !strings.Contains(out, eraseLine+"next line\n") || !strings.HasSuffix(out, eraseLine+"last") {
		t.Errorf("%q", out)
	}
	w.Stop()
	fmt.Fprint(w, " after\n")
	if b.String() != out+" after\n" {
		t.Errorf("stopped, it is a plain writer: %q", b.String())
	}
}
