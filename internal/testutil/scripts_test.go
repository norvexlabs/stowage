package testutil

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// pipeSep finds a line's separators: || (no pipe), | and |& (a pipe).
var pipeSep = regexp.MustCompile(`\|\||\|&?`)

// stopsEarly is an option that makes grep quit before its input's end: -q, -m, -l or -L in a
// short-option group, or its long name.
var stopsEarly = regexp.MustCompile(`^(-[A-Za-z0-9]*[qmlL][A-Za-z0-9]*|--quiet|--silent|--max-count(=.*)?|--files-with(out)?-match(es)?)$`)

// negation is a ! that starts a pipeline: at the line's start, after a list operator or a
// keyword that a pipeline follows.
var negation = regexp.MustCompile(`(^|[;&|({]\s*|\b(if|elif|while|until|then|do|else)\s+)!\s`)

// helper is drained or lacks, test/lib.sh's greps that read their input to its end.
var helper = regexp.MustCompile(`\b(drained|lacks)\b`)

// closesEarly reports whether a pipeline element may stop reading before its input's end: one
// that runs grep with an option that stops it early, or head, behind any wrapper. It reads the
// element's words, its quotes blanked (code), so a program a quote holds (awk's exit, sed's q) is
// not read: such a program reads its input to its end (awk 'NR == 1 {…}').
func closesEarly(stage string) bool {
	f := strings.Fields(stage)
	for i, w := range f {
		if w == "head" {
			return true
		}
		if (w == "grep" || w == "egrep" || w == "fgrep") && slices.ContainsFunc(f[i+1:], stopsEarly.MatchString) {
			return true
		}
	}
	return false
}

// heredoc is a here-document's start in a line: its delimiter, quoted or not (a here-string's
// <<< is none).
var heredoc = regexp.MustCompile(`(?:^|[^<])(<<)-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)

// frame is a level of the shell's quoting: the quote it is in (0, '\” or '"') and, for a command
// substitution opened in double quotes, the parentheses open in it.
type frame struct {
	quote  byte
	parens int
}

// code is a script's lines as the shell reads them for pipes: what a quote holds blanked (each of
// its characters an underscore, the quotes kept: a line's code is as long as the line, its
// comment aside), and an arithmetic expansion's $((…)) too; the quoting carried on to the next
// line; a comment cut; a here-document's body an empty line. A command substitution in double
// quotes, "$(…)", is code of its own, its quotes nested. What a quote holds runs elsewhere (a
// remote shell, a program's own language) or is a word: never this script's pipeline. It reports
// whether the script ends out of every quote and here-document: a script that does not was
// misread, and every line after the misreading hidden.
func code(script string) ([]string, bool) {
	lines := strings.Split(script, "\n")
	out := make([]string, len(lines))
	st := []frame{{}} // the quoting levels, innermost last
	var body string   // the delimiter of the here-document whose body this line is in
	for n, line := range lines {
		if body != "" {
			if strings.TrimLeft(line, "\t") == body {
				body = ""
			}
			continue
		}
		var b strings.Builder
		for i := 0; i < len(line); i++ {
			c, top := line[i], &st[len(st)-1]
			switch {
			case top.quote == '\'':
				if c == '\'' {
					top.quote = 0
					b.WriteByte(c)
				} else {
					b.WriteByte('_')
				}
			case top.quote == '"' && c == '"':
				top.quote = 0
				b.WriteByte(c)
			case c == '\\' && i+1 < len(line):
				i++
				b.WriteString("__")
			case strings.HasPrefix(line[i:], "$(("):
				end := strings.Index(line[i:], "))")
				if end < 0 {
					end = len(line) - i - 2
				}
				b.WriteString(strings.Repeat("_", end+2))
				i += end + 1
			case top.quote == '"' && strings.HasPrefix(line[i:], "$("):
				st = append(st, frame{})
				b.WriteString("$(")
				i++
			case top.quote == '"':
				b.WriteByte('_')
			case c == '\'' || c == '"':
				top.quote = c
				b.WriteByte(c)
			case c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t'):
				i = len(line)
			case c == '(' && len(st) > 1:
				top.parens++
				b.WriteByte(c)
			case c == ')' && len(st) > 1 && top.parens == 0:
				st = st[:len(st)-1] // back in the double quotes the substitution opened in
				b.WriteByte(c)
			case c == ')' && len(st) > 1:
				top.parens--
				b.WriteByte(c)
			default:
				b.WriteByte(c)
			}
		}
		out[n] = b.String()
		if len(st) == 1 && st[0].quote == 0 { // a here-document's delimiter, its << in the code
			for _, m := range heredoc.FindAllStringSubmatchIndex(line, -1) {
				if m[2] < len(out[n]) && out[n][m[2]] == '<' {
					body = line[m[4]:m[5]]
					break
				}
			}
		}
	}
	return out, len(st) == 1 && st[0].quote == 0 && body == ""
}

// earlyPipes returns the 1-based lines of a shell script that pipe into a command that may stop
// reading early (closesEarly), or negate drained or lacks (a negated grep passes on its failure),
// in its code (code: quotes, comments and here-documents aside). A pipe ending a line (| or |&, a
// trailing backslash aside) carries its pipeline, and the pipeline's negation, on past blank lines
// and comments. A script misread is line 0.
func earlyPipes(script string) []int {
	var found []int
	open, negated := false, false // the previous line of code ended with a pipe; its pipeline negated
	lines, ok := code(script)
	if !ok {
		return []int{0}
	}
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		t = strings.TrimSpace(strings.TrimSuffix(t, `\`))
		stages := pipeSep.Split(t, -1)
		bad := open && closesEarly(stages[0])
		for k, sep := range pipeSep.FindAllString(t, -1) {
			if sep != "||" && closesEarly(stages[k+1]) {
				bad = true
			}
		}
		negated = (open && negated) || negation.MatchString(t)
		if negated && helper.MatchString(t) {
			bad = true
		}
		if bad {
			found = append(found, i+1)
		}
		open = (strings.HasSuffix(t, "|") && !strings.HasSuffix(t, "||")) || strings.HasSuffix(t, "|&")
	}
	return found
}

func TestEarlyPipes(t *testing.T) {
	t.Parallel()
	for script, want := range map[string]string{
		"cmd | grep -q x || fail":                          "[1]",
		"cmd |grep -qxF x":                                 "[1]",
		"cmd 2>&1 | grep -Eq x":                            "[1]",
		"cmd | grep -E -q x":                               "[1]",
		"cmd | grep x -q":                                  "[1]",
		"cmd | grep -A 3 -q x":                             "[1]",
		"cmd | grep -e x --quiet":                          "[1]",
		"cmd | grep -m1 x":                                 "[1]",
		"cmd | grep --max-count=1 x":                       "[1]",
		"cmd | head -1":                                    "[1]",
		"cmd |& grep -q x":                                 "[1]",
		"cmd | sudo -u ops grep -q x":                      "[1]",
		"cmd | env LC_ALL=C grep -q x":                     "[1]",
		"cmd | timeout --signal KILL 5 grep -q x":          "[1]",
		"cmd |\n\tgrep -q x":                               "[2]",
		"cmd | \\\n\tgrep -q x":                            "[2]",
		"cmd |&\n\tgrep -q x":                              "[2]",
		"cmd | # why\n\tgrep -q x":                         "[2]",
		"cmd |\n\n# note\n\tgrep -q x":                     "[4]",
		"cmd | tr -d ' ' | grep -q EFIPART":                "[1]",
		"cmd | grep -c x | grep -q 1":                      "[1]",
		"python3 -c 'import x\nprint(x)' | grep -qx 201":   "[2]",
		`echo "the api's env" | grep -q 'X' || fail`:       "[1]",
		`on_vm 'a | grep -q "^i"' || fail`:                 "[]",
		"grep -qxE 'a (no|b)' f && grep -qx c f ||":        "[]",
		"on_vm '\n\ta | grep -q x\n' || fail":              "[]",
		"cat <<'EOF'\na | grep -q x\nEOF\ncmd | grep -q y": "[4]",
		"cmd | grep -q x # it's said":                      "[1]",
		"if ! cmd | drained -q x; then fail; fi":           "[1]",
		"until ! cmd | lacks -q x; do :; done":             "[1]",
		"! cmd |\n\tdrained -q x || fail":                  "[2]",
		"x=$(a) || cmd |\n\tdrained -q x":                  "[]",
		`[[ $(a) == "$(cmd | head -1)" ]]`:                 "[1]",
		`x="$(cmd | grep -q "$y")"`:                        "[1]",
		`x="$(a "(b)" | sed -n 1p) | head"`:                "[]",
		`x="a $(b (c)) | head"`:                            "[]",
		"read a <<<\"text\"\ncmd | grep -q x":              "[2]",
		"cmd | sudo head -1":                               "[1]",
		"cmd | grep -l x":                                  "[1]",
		"x=$((a | b)); cmd | sed -n 1p":                    "[]",
		"cmd | awk 'NR == 1 {print $1}'":                   "[]",
		"cmd # | grep -q x":                                "[]",
		"! cmd | drained -q x || fail":                     "[1]",
		"! cmd | lacks -q x || fail":                       "[1]",
		"[[ a ]] && ! cmd | drained -q x":                  "[1]",
		"cmd | drained -q x":                               "[]",
		"cmd | drained -m1 x":                              "[]",
		"cmd | lacks -q x || fail":                         "[]",
		"cmd | sed -n 1p":                                  "[]",
		"[[ a ]] || grep -q x f":                           "[]",
		"cmd ||\n\tgrep -q x f":                            "[]",
		"grep -q x f":                                      "[]",
		"cmd | grep x >/dev/null":                          "[]",
		"cmd | grep -v q":                                  "[]",
		"# `<command> | grep -q` under":                    "[]",
		"cmd |\nok\ngrep -q x f":                           "[]",
		`on_vm 'a | grep "^i" >/dev/null'`:                 "[]",
	} {
		if got := fmtInts(earlyPipes(script)); got != want {
			t.Errorf("%q: %s, want %s", script, got, want)
		}
	}
}

func fmtInts(v []int) string {
	s := make([]string, len(v))
	for i, n := range v {
		s[i] = strconv.Itoa(n)
	}
	return "[" + strings.Join(s, " ") + "]"
}

// No suite script (test/) pipes into a command that may stop reading early: under pipefail, grep
// quitting at its first match (or head at its last line) kills the command still writing with
// SIGPIPE, and the check fails whatever it found. The suites pipe into test/lib.sh's drained or
// lacks, which read their input to its end, or sed -n 1p.
func TestNoSuitePipeClosesEarly(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..", "test")
	var found []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".sh") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, n := range earlyPipes(string(b)) {
			found = append(found, p+":"+strconv.Itoa(n))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(found) > 0 {
		t.Errorf("a pipe into grep -q, -m or head, or a negated drained or lacks, or a script misread (line 0: a quote or here-document left open) (pipe into test/lib.sh's drained or lacks, or sed -n 1p; a remote command checks with grep … >/dev/null): %v", found)
	}
}
