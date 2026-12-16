package testutil

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// promptRead is a question asked around the prompter: a line read from standard input with fmt's
// Scan functions or a reader of os.Stdin, a password read by x/term, or a "[y/N]" asked by hand.
// Every question goes through internal/install's Prompter (huh's forms, its accessible line mode),
// which also works without a terminal (flags, --answers, --yes, --no-input).
var promptRead = regexp.MustCompile(`fmt\.(Scan|Fscan)(f|ln)?\(|term\.ReadPassword\(|bufio\.New(Reader|Scanner)\(os\.Stdin\)|\[[yY]/[nN]\]`)

// promptFile is the one file that reads answers: the prompter's.
var promptFile = filepath.Join("internal", "install", "prompt.go")

func TestNoPromptBypassesTheForms(t *testing.T) {
	t.Parallel()
	root := filepath.Join("..", "..")
	var found []string
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			if rel, _ := filepath.Rel(root, p); rel == promptFile {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(b), "\n") {
				if promptRead.MatchString(line) {
					found = append(found, p+":"+strconv.Itoa(i+1))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(found) > 0 {
		t.Errorf("a question asked around the prompter (ask it with internal/install's Prompter, which uses huh): %v", found)
	}
}

// Each way of asking around the prompter is caught; reading a file or a pipe is not.
func TestPromptReadMatches(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		`fmt.Scanln(&answer)`, `fmt.Fscan(os.Stdin, &v)`, `fmt.Scanf("%s", &v)`,
		`pw, err := term.ReadPassword(int(os.Stdin.Fd()))`,
		`r := bufio.NewReader(os.Stdin)`, `sc := bufio.NewScanner(os.Stdin)`,
		`fmt.Fprint(w, "Delete it? [y/N] ")`,
	} {
		if !promptRead.MatchString(line) {
			t.Errorf("not caught: %s", line)
		}
	}
	for _, line := range []string{`bufio.NewReader(f)`, `io.ReadAll(io.LimitReader(stdin, n))`, `fmt.Sprintf("%s", v)`} {
		if promptRead.MatchString(line) {
			t.Errorf("caught: %s", line)
		}
	}
}
