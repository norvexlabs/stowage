package install

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/spec"
)

// maxEnvLine bounds a line ReadEnvFile reads, above any line the installer writes.
const maxEnvLine = 1 << 20

// EnvFile is an install's `.env`: KEY='value' lines in a stable order. Compose's dotenv reads a
// single-quoted value literally — no $ expansion, no # comment, no escapes — so a value is written
// as given; one holding a quote, a line break or a NUL cannot be written that way and is refused.
type EnvFile struct {
	keys []string
	vals map[string]string
	// projectTwice: the file read sets projectVar twice, to different names (checkProject).
	projectTwice bool
}

// NewEnvFile returns an empty file.
func NewEnvFile() *EnvFile { return &EnvFile{vals: map[string]string{}} }

// Set sets key, keeping its first position.
func (e *EnvFile) Set(key, value string) {
	if _, ok := e.vals[key]; !ok {
		e.keys = append(e.keys, key)
	}
	e.vals[key] = value
}

// Delete removes key.
func (e *EnvFile) Delete(key string) {
	if _, ok := e.vals[key]; ok {
		delete(e.vals, key)
		e.keys = slices.DeleteFunc(e.keys, func(k string) bool { return k == key })
	}
}

// Get returns key's value.
func (e *EnvFile) Get(key string) (string, bool) {
	v, ok := e.vals[key]
	return v, ok
}

// Keys returns the keys in file order.
func (e *EnvFile) Keys() []string { return append([]string(nil), e.keys...) }

// ReadEnvFile reads a file written by WriteFile.
func ReadEnvFile(path string) (*EnvFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseEnv(path, raw)
}

// recordKey is the key every install's record holds (decide writes it first among Stowage's): a
// .env without it is not one the installer wrote.
const recordKey = "STOWAGE_NAME"

// notRecordError is a .env in an install's place that the installer did not write: it holds no
// recordKey. The directory holds no install (a source checkout's own .env, for one).
type notRecordError struct{ path string }

func (e notRecordError) Error() string {
	return fmt.Sprintf("%s is not an install's record (it holds no %s; the installer did not write it)", e.path, recordKey)
}

// readRecord reads an install's record, the .env at path. One holding no recordKey — read, or not
// read with no line starting "STOWAGE_NAME=" — is notRecordError; one that does not read but holds
// such a line is a damaged record, refused with what does not read in it (its keys are unknown).
func readRecord(path string) (*EnvFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	env, err := parseEnv(path, raw)
	if err != nil {
		for line := range strings.Lines(string(raw)) {
			if strings.HasPrefix(line, recordKey+"=") {
				return nil, err
			}
		}
		return nil, notRecordError{path}
	}
	if _, ok := env.Get(recordKey); !ok {
		return nil, notRecordError{path}
	}
	return env, nil
}

// hasRecord reports whether the install directory holds an install's record: a .env, unless one
// the installer did not write (readRecord); one that cannot be read or does not parse is one.
func (in *Installer) hasRecord() bool {
	if !fileExists(in.path(envName)) {
		return false
	}
	_, err := readRecord(in.path(envName))
	return !isNotRecord(err)
}

// isNotRecord reports whether err is a .env the installer did not write.
func isNotRecord(err error) bool {
	var nr notRecordError
	return errors.As(err, &nr)
}

// parseEnv parses raw, the file at path, as WriteFile writes it.
func parseEnv(path string, raw []byte) (*EnvFile, error) {
	e := NewEnvFile()
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, maxEnvLine)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || !providers.EnvName.MatchString(k) || len(v) < 2 || v[0] != '\'' || v[len(v)-1] != '\'' {
			return nil, fmt.Errorf("%s:%d: not KEY='value'", path, n)
		}
		v = v[1 : len(v)-1]
		if was, ok := e.vals[k]; ok && k == projectVar && was != v {
			e.projectTwice = true
		}
		e.Set(k, v)
	}
	return e, sc.Err()
}

// WriteFile writes the file with mode 0600, replacing it atomically.
func (e *EnvFile) WriteFile(path string) error {
	if err := e.Check(); err != nil {
		return err
	}
	var b bytes.Buffer
	for _, k := range e.keys {
		fmt.Fprintf(&b, "%s='%s'\n", k, e.vals[k])
	}
	return writePrivate(path, b.Bytes())
}

// maxEnvTotal bounds the recorded values' sum: Environ hands every one to each compose and hook
// process, whose environment (with provision.env's maxProvisionTotal and the caller's own) stays
// under Linux's 2 MiB argument limit at the default stack.
const maxEnvTotal = 1 << 20

// Check refuses a value the file cannot hold as written (spec.CheckEnvValue), and a file whose
// values total more than maxEnvTotal bytes (each counted as KEY=value and its NUL).
func (e *EnvFile) Check() error {
	total := 0
	for _, k := range e.keys {
		if err := spec.CheckEnvValue(e.vals[k]); err != nil {
			return fmt.Errorf("%s: %w", k, err)
		}
		total += len(k) + len(e.vals[k]) + 2
	}
	if total > maxEnvTotal {
		largest := append([]string(nil), e.keys...)
		slices.SortStableFunc(largest, func(a, b string) int { return len(e.vals[b]) - len(e.vals[a]) })
		return fmt.Errorf("the recorded values total %d bytes, over %d: a process's environment holds no more; give the largest inputs (%s) shorter values",
			total, maxEnvTotal, strings.Join(largest[:min(2, len(largest))], ", "))
	}
	return nil
}

// Environ returns env without the keys the file records, so a shell export never overrides what
// the install recorded, then the file's own values.
func (e *EnvFile) Environ(env []string) []string {
	out := make([]string, 0, len(env)+len(e.keys))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, recorded := e.vals[k]; !recorded {
			out = append(out, kv)
		}
	}
	for _, k := range e.keys {
		out = append(out, k+"="+e.vals[k])
	}
	return out
}
