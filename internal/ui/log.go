package ui

import (
	"strings"
	"unicode"
)

// LogLine is one line of a run's log as p prints it. Styled, a leading "warning:" is a warning,
// "error:" an error, "note:" a key, a tool's prefix ("helm:", "kubectl:", "tuning:") dimmed, and
// the verb a step starts with ("pulling", "starting", "restoring"…) bold; plain, the line as it
// is. Only the line's start is read: the rest is never changed.
func (p Printer) LogLine(line string) string {
	if !p.On {
		return line
	}
	for _, m := range []struct {
		prefix string
		style  func(string) string
	}{
		{"warning:", p.Warn},
		{"error:", p.Error},
		{"note:", p.Key},
	} {
		if rest, ok := strings.CutPrefix(line, m.prefix); ok && (rest == "" || rest[0] == ' ') {
			return m.style(m.prefix) + rest
		}
	}
	if tool, rest, ok := strings.Cut(line, ": "); ok && toolPrefix[tool] {
		return p.Dim(tool+":") + " " + p.LogLine(rest)
	}
	if verb, rest, ok := strings.Cut(line, " "); ok && stepVerb(verb) {
		return p.Heading(verb) + " " + rest
	}
	return line
}

// Key is text as a key, as Field shows its keys.
func (p Printer) Key(text string) string { return p.style(key, text) }

// toolPrefix are the tools a log line may be prefixed with, the line being what that tool does.
var toolPrefix = map[string]bool{"helm": true, "kubectl": true, "tuning": true}

// notVerbs are words ending in "ing" a line may start with that are no step's verb.
var notVerbs = map[string]bool{"nothing": true, "something": true, "everything": true, "anything": true, "string": true, "during": true}

// stepVerb reports whether w is the present participle a step's line starts with: lower-case
// letters ending in "ing", at least six of them ("pulling", not "ring"), and not a word that is no
// verb ("nothing").
func stepVerb(w string) bool {
	if len(w) < 6 || !strings.HasSuffix(w, "ing") || notVerbs[w] {
		return false
	}
	for _, r := range w {
		if r > unicode.MaxASCII || !unicode.IsLower(r) {
			return false
		}
	}
	return true
}
