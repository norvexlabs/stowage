// Package tofupkg builds, checks and unpacks an OpenTofu module package: a project's directory of
// OpenTofu root modules shipped to an OCI registry as OpenTofu's module package (an OCI image
// manifest of artifact type ArtifactType, an empty config and exactly one layer of media type
// LayerMediaType: a zip whose root is the package root).
//
// Layout contract: each directory directly under the package root, `modules` aside, is a root
// module and holds its .terraform.lock.hcl; child modules (the project's and vendored ones) live
// under modules/<name>/. Files directly at the package root are allowed.
package tofupkg

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf16"
)

const (
	ArtifactType    = "application/vnd.opentofu.modulepkg"
	LayerMediaType  = "archive/zip"
	ConfigMediaType = "application/vnd.oci.empty.v1+json"
	// MaxSize bounds a package: its zip, and the sum of its files unpacked.
	MaxSize = 64 << 20
	// MaxFiles bounds the entries of a package.
	MaxFiles = 10000
)

// Platforms are the operators' platforms every root's lock file holds a hash for.
var Platforms = []string{"darwin_amd64", "darwin_arm64", "linux_amd64", "linux_arm64"}

// File is one file of a package: its slash-separated path relative to the package root, its mode
// (0o755 when the source had any execute bit, else 0o644), its content.
type File struct {
	Path string
	Mode fs.FileMode
	Data []byte
}

// limits bounds a package; the exported functions use defaultLimits, tests smaller ones.
type limits struct {
	files int
	size  int64
}

var defaultLimits = limits{files: MaxFiles, size: MaxSize}

// zipTime is every entry's modification time, so equal files give equal zips.
var zipTime = time.Date(1980, 1, 1, 0, 0, 0, 0, time.UTC)

// modeOf is a package file's mode: 0o755 when perm has any execute bit, else 0o644.
func modeOf(perm fs.FileMode) fs.FileMode {
	if perm&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

// checkPath refuses a package path that is not clean, relative and slash-separated, or that
// another operating system would read as something else (a backslash, a drive letter).
func checkPath(p string) error {
	switch {
	case strings.HasPrefix(p, "/"):
		return fmt.Errorf("%q: absolute path", p)
	case strings.ContainsAny(p, "\\\x00"):
		return fmt.Errorf("%q: backslash or NUL in path", p)
	case len(p) >= 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')):
		return fmt.Errorf("%q: drive letter in path", p)
	case path.Clean(p) != p:
		return fmt.Errorf("%q: path is not clean", p)
	}
	for _, el := range strings.Split(p, "/") {
		if el == ".." || el == "." {
			return fmt.Errorf("%q: %q element in path", p, el)
		}
	}
	return nil
}

// sortFiles orders files by Path.
func sortFiles(files []File) {
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
}

// validate checks a set of package files sorted by Path: every path and mode valid, no
// duplicate, no file whose path is a directory of another, within lim.
func validate(files []File, lim limits) error {
	if len(files) > lim.files {
		return fmt.Errorf("%d files, more than %d", len(files), lim.files)
	}
	seen := make(map[string]bool, len(files))
	var total int64
	for _, f := range files {
		if err := checkPath(f.Path); err != nil {
			return err
		}
		if f.Mode != 0o644 && f.Mode != 0o755 {
			return fmt.Errorf("%s: mode %v, want 0644 or 0755", f.Path, f.Mode)
		}
		if seen[f.Path] {
			return fmt.Errorf("%s: duplicate path", f.Path)
		}
		seen[f.Path] = true
		total += int64(len(f.Data))
		if total > lim.size {
			return fmt.Errorf("files over %d bytes in all", lim.size)
		}
	}
	for _, f := range files {
		for i := strings.IndexByte(f.Path, '/'); i >= 0; i = nextSlash(f.Path, i) {
			if seen[f.Path[:i]] {
				return fmt.Errorf("%s: %s is both a file and a directory", f.Path, f.Path[:i])
			}
		}
	}
	return nil
}

// nextSlash is the index of the next '/' in p after i, or -1.
func nextSlash(p string, i int) int {
	j := strings.IndexByte(p[i+1:], '/')
	if j < 0 {
		return -1
	}
	return i + 1 + j
}

// skippedDir reports whether a directory is never packaged.
func skippedDir(name string) bool {
	return name == ".terraform" || name == ".terraform.d" || name == ".git"
}

// skippedFile reports whether a file is never packaged: state, variable values, backend
// settings, crash logs, the CLI's configuration and override files, which belong to one operator's
// working copy (and may hold its credentials), not to the package.
func skippedFile(name string) bool {
	switch name {
	case ".terraform.tfstate.lock.info", ".terraformrc", "terraform.rc", ".tofurc", "tofu.rc",
		"override.tf", "override.tf.json", "override.tofu", "override.tofu.json":
		return true
	}
	if strings.Contains(name, ".tfstate.") || (strings.HasPrefix(name, "crash.") && strings.HasSuffix(name, ".log")) {
		return true
	}
	for _, s := range []string{
		".tfstate", ".tfvars", ".tfvars.json", ".tfbackend",
		"_override.tf", "_override.tf.json", "_override.tofu", "_override.tofu.json",
	} {
		if strings.HasSuffix(name, s) {
			return true
		}
	}
	return false
}

// Files reads the package's files under dir, sorted by Path. Skipped (never packaged): any
// directory named .terraform, .terraform.d or .git, the files skippedFile names, and
// modules/<name> for each name of vendored — a working copy of a module the package vendors,
// which a project may keep for its own init and lock: the pinned package takes its place. A
// symlink is packaged as a copy of its target when it is relative, written clean, and names a
// regular file the package holds itself; any other symlink is refused (never
// followed outside dir), as is any other non-regular file, naming its path relative to dir. A saved
// plan or a plan or state as JSON is refused. Refused too: more than MaxFiles files, or more than
// MaxSize bytes in all. Errors name paths relative to dir, never dir's own.
func Files(dir string, vendored []string) ([]File, error) {
	return readFiles(dir, vendored, defaultLimits)
}

func readFiles(dir string, vendored []string, lim limits) ([]File, error) {
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, relErr(err)
	}
	if !st.IsDir() {
		return nil, errors.New("not a directory (a symlink is never followed)")
	}
	working := map[string]bool{}
	for _, n := range vendored {
		working["modules/"+n] = true
	}
	var files []File
	var total int64
	// The symlinks to package, by path: each is resolved once every regular file is read.
	links := map[string]string{}
	err = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		rel, rerr := filepath.Rel(dir, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, relErr(err))
		}
		if p == dir {
			return nil
		}
		// A working copy is skipped whatever it is: a directory, or a link to a checkout.
		if working[rel] {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if skippedDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if skippedFile(d.Name()) {
			return nil
		}
		if err := checkPath(rel); err != nil {
			return err
		}
		if len(files)+len(links) >= lim.files {
			return fmt.Errorf("more than %d files", lim.files)
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return fmt.Errorf("%s: %w", rel, relErr(err))
			}
			links[rel] = target
			return nil
		}
		data, perm, err := readRegular(p, rel, lim.size-total)
		if errors.Is(err, errTooBig) {
			return fmt.Errorf("more than %d bytes in all", lim.size)
		}
		if err != nil {
			return err
		}
		if savedPlan(data) {
			return fmt.Errorf("%s: a saved plan (tofu plan -out), which holds the state and the variables' values: keep it outside the package's directory", rel)
		}
		if jsonPlanOrState(data) {
			return fmt.Errorf("%s: a plan, a state, outputs or a run's log as JSON (tofu show -json, state pull, output -json, plan|apply -json), which hold the variables', the resources' or the outputs' values: keep it outside the package's directory", rel)
		}
		total += int64(len(data))
		files = append(files, File{Path: rel, Mode: modeOf(perm), Data: data})
		return nil
	})
	if err != nil {
		return nil, err
	}
	if files, err = copyLinks(files, links, lim.size, total); err != nil {
		return nil, err
	}
	sortFiles(files)
	return files, nil
}

// copyLinks adds each link of links (path → target) to files as a copy of the regular file it
// names, refusing a link that is absolute, not written clean (path.Clean: its `..` then all lead),
// leaves the package, or names anything but a regular file of files (a directory, a link, a skipped
// or missing file), and copies taking the package over size bytes in all (total read so far). What
// the link names on disk is then the file copied.
func copyLinks(files []File, links map[string]string, size, total int64) ([]File, error) {
	byPath := make(map[string]File, len(files))
	for _, f := range files {
		byPath[f.Path] = f
	}
	for _, rel := range sortedKeys(links) {
		target := links[rel]
		refuse := func(why string) error {
			return fmt.Errorf("%s: a symbolic link %s; a symbolic link is packaged only as a relative link to a regular file the package holds, written clean (share a directory as a child module, modules/<name> with a name no opentofu.modules entry takes, or link each of its files)", rel, why)
		}
		// An absolute target, or one leaving the package, is not named: it may spell the host's
		// path to dir.
		if filepath.IsAbs(target) || strings.HasPrefix(target, "/") {
			return nil, refuse("to an absolute path")
		}
		// Written clean (no `.`, no empty element, no `..` after a name), its `..` all lead: every
		// element after them is a directory the walk entered or the file it read.
		if path.Clean(target) != target {
			return nil, refuse(fmt.Sprintf("to %q, which is not written clean (no . or empty element, its .. leading)", target))
		}
		at := strings.Split(path.Dir(rel), "/")
		if at[0] == "." {
			at = nil
		}
		for _, el := range strings.Split(target, "/") {
			if el != ".." {
				at = append(at, el)
				continue
			}
			if len(at) == 0 {
				return nil, refuse("to a target outside the package's directory")
			}
			at = at[:len(at)-1]
		}
		f, ok := byPath[strings.Join(at, "/")]
		if !ok {
			return nil, refuse(fmt.Sprintf("to %q, which is not a regular file the package holds (a directory, a link, a skipped or missing file)", target))
		}
		if total += int64(len(f.Data)); total > size {
			return nil, fmt.Errorf("more than %d bytes in all", size)
		}
		files = append(files, File{Path: rel, Mode: f.Mode, Data: f.Data})
	}
	return files, nil
}

// savedPlan reports whether data is a plan `tofu plan -out` saved: a zip archive holding a tfplan
// entry. Its name is the operator's choice, so it is known by its content.
func savedPlan(data []byte) bool {
	if !bytes.HasPrefix(data, []byte("PK\x03\x04")) {
		return false
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return false
	}
	for _, f := range z.File {
		if f.Name == "tfplan" {
			return true
		}
	}
	return false
}

// jsonPlanOrState reports whether data is a plan, a state or outputs as JSON, which hold the
// variables', the resources' or the outputs' values: what `tofu show -json` prints of a plan or a
// state (format_version and the values it shows), a state as `tofu state pull` prints it (lineage,
// serial and its resources or outputs), or `tofu output -json`'s object (every member an output:
// sensitive, type and value).
func jsonPlanOrState(data []byte) bool {
	data = utf8Text(data)
	if !bytes.HasPrefix(bytes.TrimLeft(data, " \t\r\n"), []byte("{")) {
		return false
	}
	var o map[string]json.RawMessage
	if json.Unmarshal(data, &o) != nil {
		return jsonLog(data)
	}
	if len(o) == 0 {
		return false
	}
	has := func(m map[string]json.RawMessage, keys ...string) bool {
		for _, k := range keys {
			if _, ok := m[k]; !ok {
				return false
			}
		}
		return true
	}
	if has(o, "format_version") {
		for _, k := range []string{"planned_values", "prior_state", "values", "variables", "resource_changes"} {
			if has(o, k) {
				return true
			}
		}
	}
	if has(o, "lineage", "serial") && (has(o, "resources") || has(o, "outputs")) {
		return true
	}
	for _, v := range o {
		var out map[string]json.RawMessage
		if json.Unmarshal(v, &out) != nil || !has(out, "sensitive", "type", "value") {
			return false
		}
	}
	return true
}

// jsonLog reports whether data is a run's machine-readable log (`tofu plan|apply -json`: one
// object a line, each with @level), whose outputs message holds every output's value.
func jsonLog(data []byte) bool {
	for _, line := range bytes.Split(data, []byte("\n")) {
		var o map[string]json.RawMessage
		if json.Unmarshal(bytes.TrimSpace(line), &o) == nil {
			if _, ok := o["@level"]; ok {
				return true
			}
		}
	}
	return false
}

// utf8Text is data without a UTF-8 byte-order mark, and UTF-16 text (by its mark, as a Windows
// shell's redirection writes it) as UTF-8; any other data as it is.
func utf8Text(data []byte) []byte {
	if b, ok := bytes.CutPrefix(data, []byte{0xef, 0xbb, 0xbf}); ok {
		return b
	}
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		order = binary.LittleEndian
	case bytes.HasPrefix(data, []byte{0xfe, 0xff}):
		order = binary.BigEndian
	default:
		return data
	}
	units := make([]uint16, (len(data)-2)/2)
	for i := range units {
		units[i] = order.Uint16(data[2+2*i:])
	}
	return []byte(string(utf16.Decode(units)))
}

// relErr is err without the absolute paths a *PathError or an *os.LinkError carries: its
// operation and cause.
func relErr(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return fmt.Errorf("%s: %w", le.Op, le.Err)
	}
	return err
}

// readRegular reads the file at p, refusing anything but a regular file (a symlink, never
// followed; a device or a FIFO, never opened), a file replaced between its check and its read, and
// a file over room bytes.
func readRegular(p, rel string, room int64) ([]byte, fs.FileMode, error) {
	before, err := os.Lstat(p)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", rel, relErr(err))
	}
	if !before.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s: not a regular file (%v); a package holds regular files only", rel, before.Mode().Type())
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", rel, relErr(err))
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", rel, relErr(err))
	}
	if !st.Mode().IsRegular() || !os.SameFile(before, st) {
		return nil, 0, fmt.Errorf("%s: changed while read; a package holds regular files only", rel)
	}
	data, err := io.ReadAll(io.LimitReader(f, room+1))
	if err != nil {
		return nil, 0, fmt.Errorf("%s: %w", rel, err)
	}
	if int64(len(data)) > room {
		return nil, 0, errTooBig
	}
	return data, st.Mode().Perm(), nil
}

// errTooBig is readRegular's refusal of a file over the room left.
var errTooBig = errors.New("over the size left")
