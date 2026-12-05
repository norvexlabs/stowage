package tofupkg

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
)

const lockName = ".terraform.lock.hcl"

var (
	lockProvider   = regexp.MustCompile(`^provider\s+"([^"\\]+)"\s*\{$`)
	lockAttr       = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_-]*)\s*=\s*"[^"\\]*"$`)
	lockHashesOpen = regexp.MustCompile(`^hashes\s*=\s*\[$`)
	lockHashesLine = regexp.MustCompile(`^hashes\s*=\s*\[(.*)\]$`)
	lockItem       = regexp.MustCompile(`^"([^"\\]*)",?$`)
	lockListItem   = regexp.MustCompile(`^\s*"([^"\\]*)"\s*(,|$)`)
)

// LockHashes reads a .terraform.lock.hcl as `tofu` writes it and returns, per provider address,
// its distinct h1: hashes count. It reads `provider "<addr>" {` blocks and the quoted strings of
// their `hashes = [ ... ]` list (one per line, as tofu writes them, trailing comma optional; also
// accept the list on one line). Anything it cannot read as that format is an error naming the
// line number (fail closed: the fix, `tofu providers lock`, rewrites it in tofu's format). Comments
// (#, //) and blank lines are skipped. A duplicate provider block is an error.
func LockHashes(data []byte) (map[string]int, error) {
	const (
		top = iota
		inProvider
		inHashes
	)
	counts := map[string]int{}
	state := top
	var (
		addr      string
		h1        map[string]bool
		attrs     map[string]bool
		startLine int
	)
	closeProvider := func() { counts[addr] = len(h1) }
	addHash := func(h string) {
		if strings.HasPrefix(h, "h1:") && len(h) > len("h1:") {
			h1[h] = true
		}
	}
	for i, raw := range strings.Split(string(data), "\n") {
		n := i + 1
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "//") {
			continue
		}
		switch state {
		case top:
			m := lockProvider.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("line %d: want a provider \"<address>\" { block", n)
			}
			if _, dup := counts[m[1]]; dup {
				return nil, fmt.Errorf("line %d: duplicate provider %s", n, m[1])
			}
			addr, h1, attrs, startLine = m[1], map[string]bool{}, map[string]bool{}, n
			counts[addr] = 0
			state = inProvider
		case inProvider:
			if line == "}" {
				closeProvider()
				state = top
				continue
			}
			key := ""
			var m []string
			switch {
			case lockHashesOpen.MatchString(line):
				key, state = "hashes", inHashes
			case lockHashesLine.MatchString(line):
				key = "hashes"
				items, err := listItems(lockHashesLine.FindStringSubmatch(line)[1])
				if err != nil {
					return nil, fmt.Errorf("line %d: %w", n, err)
				}
				for _, h := range items {
					addHash(h)
				}
			default:
				if m = lockAttr.FindStringSubmatch(line); m == nil {
					return nil, fmt.Errorf("line %d: want `key = \"value\"`, `hashes = [` or `}` in provider %s", n, addr)
				}
				key = m[1]
			}
			if attrs[key] {
				return nil, fmt.Errorf("line %d: duplicate %s in provider %s", n, key, addr)
			}
			attrs[key] = true
		case inHashes:
			if line == "]" {
				state = inProvider
				continue
			}
			m := lockItem.FindStringSubmatch(line)
			if m == nil {
				return nil, fmt.Errorf("line %d: want a quoted hash or ] in provider %s's hashes", n, addr)
			}
			addHash(m[1])
		}
	}
	if state != top {
		return nil, fmt.Errorf("line %d: provider %s is not closed", startLine, addr)
	}
	return counts, nil
}

// listItems reads the inside of a one-line list: quoted strings separated by commas, a trailing
// comma allowed.
func listItems(s string) ([]string, error) {
	var items []string
	for strings.TrimSpace(s) != "" {
		m := lockListItem.FindStringSubmatch(s)
		if m == nil {
			return nil, errors.New("want quoted hashes separated by commas")
		}
		items = append(items, m[1])
		s = s[len(m[0]):]
	}
	return items, nil
}

// lockFix is the command that writes a root's lock file with a hash for every platform.
func lockFix(root string) string {
	root = shellWord(root)
	var b strings.Builder
	fmt.Fprintf(&b, "tofu -chdir=%s init -backend=false && tofu -chdir=%s providers lock", root, root)
	for _, p := range Platforms {
		fmt.Fprintf(&b, " -platform=%s", p)
	}
	return b.String()
}

// shellWord is p as one word of a POSIX shell: as it is when it holds only safe characters, else
// single-quoted.
func shellWord(p string) string {
	if strings.Trim(p, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._/-") == "" {
		return p
	}
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
}

// CheckRoots checks the layout contract on a package's files (as Files returns them, before
// vendoring): there is at least one root; each directory directly under the root but `modules`
// holds at least one *.tf or *.tofu file directly in it and a .terraform.lock.hcl directly in it;
// every provider its lock file names has at least len(Platforms) distinct h1: hashes. It returns
// every problem, each an error naming the root directory and the exact fix. Paths in messages are
// relative to the package root; the fixes' commands run from where dir (the package's directory,
// as the caller names it) is; with modules vendored, they say a root calling one needs its working
// copy at modules/<name> to be initialised. The errors are sorted by message.
func CheckRoots(dir string, files []File, vendored []string) []error {
	working := ""
	if len(vendored) > 0 {
		mod := path.Join(dir, "modules", "<name>")
		working = fmt.Sprintf(" (a root calling a vendored module needs a working copy at %s first: its package's zip unpacked there, `oras pull <opentofu.modules reference>` then `unzip <file> -d %s`, or a checkout of its source at that version; ship replaces it with the pinned package)", mod, shellWord(mod))
	}
	type root struct {
		config bool
		lock   []byte
		locked bool
	}
	roots := map[string]*root{}
	for _, f := range files {
		dir, rest, ok := strings.Cut(f.Path, "/")
		if !ok || dir == "modules" {
			continue
		}
		r := roots[dir]
		if r == nil {
			r = &root{}
			roots[dir] = r
		}
		if strings.Contains(rest, "/") {
			continue
		}
		switch {
		case rest == lockName:
			r.lock, r.locked = f.Data, true
		case path.Ext(rest) == ".tf" || path.Ext(rest) == ".tofu":
			r.config = true
		}
	}
	if len(roots) == 0 {
		return []error{errors.New("no root module: put each root in its own directory directly under the package")}
	}
	var errs []error
	for _, name := range sortedKeys(roots) {
		r := roots[name]
		if !r.config {
			errs = append(errs, fmt.Errorf("%s: no .tf or .tofu file directly in it; a directory directly under the package is a root module, a child module goes under modules/", name))
		}
		if !r.locked {
			errs = append(errs, fmt.Errorf("%s: no %s; run `%s`%s (a root that uses no provider: an empty %s)", name, lockName, lockFix(path.Join(dir, name)), working, lockName))
			continue
		}
		counts, err := LockHashes(r.lock)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s/%s: %w; run `%s`%s", name, lockName, err, lockFix(path.Join(dir, name)), working))
			continue
		}
		for _, addr := range sortedKeys(counts) {
			if n := counts[addr]; n < len(Platforms) {
				noun := "hashes"
				if n == 1 {
					noun = "hash"
				}
				errs = append(errs, fmt.Errorf("%s: provider %s has %d h1 %s, fewer than one per platform (%d); run `%s`%s", name, addr, n, noun, len(Platforms), lockFix(path.Join(dir, name)), working))
			}
		}
	}
	slices.SortFunc(errs, func(a, b error) int { return strings.Compare(a.Error(), b.Error()) })
	return errs
}

// sortedKeys returns m's keys in order.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
