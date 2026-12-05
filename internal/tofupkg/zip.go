package tofupkg

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
)

var moduleName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// Vendor adds module (the files of a module package, as Unpack returns them) to files under
// modules/<name>/, returning the merged list sorted by Path. name must match
// ^[a-z0-9][a-z0-9_-]*$. Refused: files already holding anything under modules/<name>/ (the
// directory would be both the project's and the vendored module's), and a total over
// MaxFiles/MaxSize.
func Vendor(files []File, name string, module []File) ([]File, error) {
	return vendor(files, name, module, defaultLimits)
}

func vendor(files []File, name string, module []File, lim limits) ([]File, error) {
	if !moduleName.MatchString(name) {
		return nil, fmt.Errorf("module name %q: want lower-case letters, digits, - and _, starting with a letter or digit", name)
	}
	dir := "modules/" + name
	for _, f := range files {
		if f.Path == dir || strings.HasPrefix(f.Path, dir+"/") {
			return nil, fmt.Errorf("%s: the package already holds %s; the vendored module %s needs that directory", dir, f.Path, name)
		}
	}
	merged := slices.Clone(files)
	for _, f := range module {
		if err := checkPath(f.Path); err != nil {
			return nil, fmt.Errorf("module %s: %w", name, err)
		}
		merged = append(merged, File{Path: dir + "/" + f.Path, Mode: f.Mode, Data: f.Data})
	}
	sortFiles(merged)
	if err := validate(merged, lim); err != nil {
		return nil, fmt.Errorf("vendoring module %s: %w", name, err)
	}
	return merged, nil
}

// Build writes files as one deterministic zip: entries in Path order, each a regular file with its
// Mode, Modified fixed at 1980-01-01T00:00:00Z, Deflate; no directory entries, no comment. Two
// calls on equal files give equal bytes. It refuses a path Unpack would refuse, a mode other than
// 0644 or 0755, and duplicates.
func Build(files []File) ([]byte, error) {
	return build(files, defaultLimits)
}

func build(files []File, lim limits) ([]byte, error) {
	sorted := slices.Clone(files)
	sortFiles(sorted)
	if err := validate(sorted, lim); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range sorted {
		h := &zip.FileHeader{Name: f.Path, Method: zip.Deflate, Modified: zipTime}
		h.SetMode(f.Mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f.Path, err)
		}
		if _, err := w.Write(f.Data); err != nil {
			return nil, fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Unpack reads a package's zip. Every entry name must be a clean, relative, slash-separated path
// (no leading /, no `..` or `.` element, no backslash, no drive letter, not empty); a directory
// entry (name ending in /) is skipped; any other entry that is not a regular file is refused;
// duplicates are refused, and a file whose path is a directory of another; more than MaxFiles
// entries or more than MaxSize bytes unpacked are refused, counted while reading, never trusting
// the sizes the zip declares. Modes are as in File. Returns files sorted by Path; errors name the
// entry.
func Unpack(zipData []byte) ([]File, error) {
	return unpack(zipData, defaultLimits)
}

func unpack(zipData []byte, lim limits) ([]File, error) {
	if int64(len(zipData)) > lim.size {
		return nil, fmt.Errorf("package zip of %d bytes, more than %d", len(zipData), lim.size)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipData), int64(len(zipData)))
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		return nil, fmt.Errorf("package zip: %w", err)
	}
	if len(zr.File) > lim.files {
		return nil, fmt.Errorf("package zip of %d entries, more than %d", len(zr.File), lim.files)
	}
	var files []File
	var total int64
	for _, zf := range zr.File {
		name := zf.Name
		if strings.HasSuffix(name, "/") {
			if err := checkPath(strings.TrimSuffix(name, "/")); err != nil {
				return nil, fmt.Errorf("entry %q: %w", name, err)
			}
			continue
		}
		if err := checkPath(name); err != nil {
			return nil, fmt.Errorf("entry %q: %w", name, err)
		}
		mode := zf.Mode()
		if !mode.IsRegular() {
			return nil, fmt.Errorf("entry %s: not a regular file (%v)", name, mode.Type())
		}
		data, err := readEntry(zf, lim.size-total)
		if errors.Is(err, errTooBig) {
			return nil, fmt.Errorf("entry %s: package over %d bytes unpacked", name, lim.size)
		}
		if err != nil {
			return nil, fmt.Errorf("entry %s: %w", name, err)
		}
		total += int64(len(data))
		files = append(files, File{Path: name, Mode: modeOf(mode.Perm()), Data: data})
	}
	sortFiles(files)
	if err := validate(files, lim); err != nil {
		return nil, fmt.Errorf("package zip: entry %w", err)
	}
	return files, nil
}

// readEntry reads one zip entry, refusing more than room bytes whatever its header declares.
func readEntry(zf *zip.File, room int64) ([]byte, error) {
	rc, err := zf.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, room+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > room {
		return nil, errTooBig
	}
	return data, nil
}

// Extract unpacks zipData into dir, which Writable must accept: dir does not exist yet. Its files
// are written into a new temporary directory beside dir (files 0644 or 0755, directories 0755),
// then renamed to dir in one step: two runs racing for dir leave one whole package there and the
// other refused, and a failure it returns leaves no dir and nothing behind.
func Extract(zipData []byte, dir string) error {
	if err := Writable(dir); err != nil {
		return err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	files, err := Unpack(zipData)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(abs), "."+filepath.Base(abs)+".partial-*")
	if err != nil {
		return fmt.Errorf("%s: %w", dir, relErr(err))
	}
	if err := writeTree(tmp, files); err != nil {
		_ = os.RemoveAll(tmp)
		return relErr(err)
	}
	if beforeRename != nil {
		beforeRename()
	}
	// os.Rename refuses a directory at abs (made since it was checked) rather than replace it.
	if err := os.Rename(tmp, abs); err != nil {
		_ = os.RemoveAll(tmp)
		if errors.Is(err, fs.ErrExist) || errors.Is(err, syscall.ENOTEMPTY) {
			return existsErr(dir)
		}
		return fmt.Errorf("%s: %w", dir, relErr(err))
	}
	return nil
}

// beforeRename, when set (by a test), runs between the write and the rename.
var beforeRename func()

// existsErr is Writable's refusal of a dir that exists.
func existsErr(dir string) error {
	return &NotWritable{fmt.Sprintf("%s exists", dir), "name a directory that does not exist yet (its parent must): the package is unpacked whole into a new one"}
}

// NotWritable is Writable's answer that dir cannot take a package, with the fix; any other error
// is one Writable could not tell through.
type NotWritable struct{ Reason, Fix string }

func (e *NotWritable) Error() string { return e.Reason }

// Writable reports whether a package can be extracted into dir: nil when dir does not exist and
// its parent is a directory; a *NotWritable naming dir when it exists (a symbolic link included,
// never followed), is not given, or its parent does not exist or is not a directory; another
// error when it could not tell. dir is made absolute first, so "roots/" names roots, in the
// directory it is in.
func Writable(dir string) error {
	if dir == "" {
		return &NotWritable{"no directory given", "name a directory that does not exist yet, to unpack it in"}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	parent := filepath.Dir(abs)
	_, lerr := os.Lstat(abs)
	if lerr == nil {
		return existsErr(dir)
	}
	pst, err := os.Stat(parent)
	switch {
	case errors.Is(err, os.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
		return &NotWritable{fmt.Sprintf("%s: its parent %s does not exist", dir, parent), "create " + parent + " first"}
	case err != nil:
		return fmt.Errorf("%s: %w", dir, relErr(err))
	case !pst.IsDir():
		return &NotWritable{fmt.Sprintf("%s: its parent %s is not a directory", dir, parent), "name a directory that does not exist yet, in an existing directory"}
	case !errors.Is(lerr, os.ErrNotExist):
		return fmt.Errorf("%s: %w", dir, relErr(lerr))
	}
	return nil
}

// writeTree writes files under root: directories 0755, files 0644 or 0755, whatever the umask.
func writeTree(root string, files []File) error {
	if err := os.Chmod(root, 0o755); err != nil {
		return err
	}
	made := map[string]bool{".": true}
	var mkdirs func(d string) error
	mkdirs = func(d string) error {
		if made[d] {
			return nil
		}
		if err := mkdirs(path.Dir(d)); err != nil {
			return err
		}
		p := filepath.Join(root, filepath.FromSlash(d))
		if err := os.Mkdir(p, 0o755); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o755); err != nil {
			return err
		}
		made[d] = true
		return nil
	}
	for _, f := range files {
		if err := mkdirs(path.Dir(f.Path)); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
		if err := writeFile(filepath.Join(root, filepath.FromSlash(f.Path)), f); err != nil {
			return fmt.Errorf("%s: %w", f.Path, err)
		}
	}
	return nil
}

func writeFile(p string, f File) error {
	out, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, f.Mode)
	if err != nil {
		return err
	}
	if _, err := out.Write(f.Data); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(f.Mode); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
