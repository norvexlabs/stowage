package sbom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/norvexlabs/stowage/internal/ui"
)

// IndexFile is the export's index, beside the documents.
const IndexFile = "index.json"

// Exported is one artifact of an export: its document's file, or why it has none.
type Exported struct {
	Name string `json:"name"`
	// Platform is an image's platform in its artifact's index (Target.Platform).
	Platform string `json:"platform,omitempty"`
	Digest   string `json:"digest"`
	File     string `json:"file,omitempty"`
	Error    string `json:"error,omitempty"`
	// VEX is the file of the artifact's VEX restated for other tools (ToolVEX), beside its SBOM;
	// absent when it carries none, or none that says a finding is not affected. VEXError is why
	// its VEX could not be read or restated.
	VEX      string `json:"vex,omitempty"`
	VEXError string `json:"vex_error,omitempty"`
}

// Index is what an export wrote: the release, and each artifact's document.
type Index struct {
	Project   string     `json:"project"`
	Version   string     `json:"version"`
	Revision  int        `json:"revision"`
	Channel   string     `json:"channel,omitempty"`
	Tag       string     `json:"tag,omitempty"`
	Format    string     `json:"format"` // the documents' format: spdx-2.3+json
	Artifacts []Exported `json:"artifacts"`
}

// Export writes each target's SBOM, read as attested by a trusted key, into dir as
// exportFile, its VEX (the newest vex reads, restated by ToolVEX) beside it as vexFile, and the
// index (idx, its artifacts filled) as IndexFile. A target without an SBOM, or whose VEX does not
// read, is in the index with its error; Export then fails, once everything else is written.
func Export(ctx context.Context, read Attested, vex AttestedVEX, targets []Target, dir string, idx Index) (Index, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return idx, err
	}
	idx.Format, idx.Artifacts = "spdx-2.3+json", nil
	var missing []string
	for _, t := range targets {
		e := Exported{Name: t.Name, Platform: t.Platform, Digest: t.Digest.DigestStr()}
		var doc []byte
		var err error
		if t.Err != "" {
			err = errors.New(t.Err)
		} else {
			doc, err = read(ctx, t.Digest)
		}
		if err == nil {
			err = Check(doc)
		}
		if err == nil {
			e.File = exportFile(t)
			err = os.MkdirAll(filepath.Join(dir, filepath.Dir(filepath.FromSlash(e.File))), 0o755)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, filepath.FromSlash(e.File)), doc, 0o644)
		}
		if err != nil {
			e.File, e.Error = "", err.Error()
			missing = append(missing, label(t.Name, t.Platform))
		} else if err := exportVEX(ctx, vex, t, doc, dir, &e); err != nil {
			e.VEX, e.VEXError = "", err.Error()
			missing = append(missing, label(t.Name, t.Platform)+"'s VEX")
		}
		idx.Artifacts = append(idx.Artifacts, e)
	}
	raw, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return idx, err
	}
	if err := os.WriteFile(filepath.Join(dir, IndexFile), append(raw, '\n'), 0o644); err != nil {
		return idx, err
	}
	if len(missing) > 0 {
		return idx, fmt.Errorf("sbom export: no SBOM or VEX by a trusted key that reads for %s (the others are in %s; index.json says why)", strings.Join(missing, ", "), dir)
	}
	return idx, nil
}

// exportFile is where Export writes t's document, relative to its directory: <name>.spdx.json,
// and an image of an index <name>/<os>-<arch>[-<variant>].spdx.json, in a folder of the
// artifact's name, which no artifact's own file can be (an image key holds no slash).
func exportFile(t Target) string {
	if t.Platform == "" {
		return t.Name + ".spdx.json"
	}
	return t.Name + "/" + strings.ReplaceAll(t.Platform, "/", "-") + ".spdx.json"
}

// exportVEX writes t's VEX, restated for other tools against its SBOM doc, as vexFile in dir, and
// names it in e: nothing when t carries none or it says nothing is not affected.
func exportVEX(ctx context.Context, vex AttestedVEX, t Target, doc []byte, dir string, e *Exported) error {
	// A file an earlier export wrote there is never left to stand for this release's.
	if err := os.Remove(filepath.Join(dir, filepath.FromSlash(vexFile(t)))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if vex == nil {
		return nil
	}
	v, err := vex(ctx, t.Digest)
	if err != nil || v == nil {
		return err
	}
	out, err := ToolVEX(doc, v)
	if err != nil || out == nil {
		return err
	}
	f := vexFile(t)
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(f)), append(out, '\n'), 0o644); err != nil {
		return err
	}
	e.VEX = f
	return nil
}

// vexFile is where Export writes t's VEX: its SBOM's file, .openvex.json for .spdx.json.
func vexFile(t Target) string {
	return strings.TrimSuffix(exportFile(t), ".spdx.json") + ".openvex.json"
}

// AuditWait is what a spinner says while an audit reads and scans a release's SBOMs.
const AuditWait = "auditing the release: its SBOMs read and scanned"

// ExportLine prints a line of what `sbom export` wrote, an artifact's: its name in a column of 12
// (styled as a key), its digest, its SBOM's path and its VEX's (VEXText); plain, the
// "%-12s %s  %s%s" it always printed.
func ExportLine(p ui.Printer, dir string, a Exported) {
	p.Field(12, a.Name, a.Digest+"  "+filepath.Join(dir, a.File)+VEXText(dir, a))
}

// VEXText is what `sbom export` prints after an artifact's SBOM file: its VEX file in dir, or why
// its VEX was not written; nothing when it carries none.
func VEXText(dir string, e Exported) string {
	switch {
	case e.VEX != "":
		return "  " + filepath.Join(dir, filepath.FromSlash(e.VEX))
	case e.VEXError != "":
		return "  (its VEX: " + e.VEXError + ")"
	}
	return ""
}
