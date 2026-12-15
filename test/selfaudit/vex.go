package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/sbom"
)

// runDocker runs the docker CLI with args, its standard output to stdout.
type runDocker func(ctx context.Context, stdout *bytes.Buffer, args ...string) error

// judging is the self-audit's judgement of its subjects' Go programs, as a ship judges a
// release's: the same judge, and a VEX of a subject only when each of its programs was judged.
// Once the database could not be read, no other program is judged.
type judging struct {
	judge   publish.VEXJudge
	docker  runDocker
	logf    func(string, ...any)
	stopped bool
}

// vex is the VEX of the subject named n (digest d, SBOM doc): its programs read from the image
// tagged tag, or, with no tag, from the file at file (a binary the SBOM is of). nil when it lists
// no Go program or one could not be judged.
func (j *judging) vex(ctx context.Context, n string, d name.Digest, doc []byte, tag, file string) []byte {
	if j.stopped {
		return nil
	}
	bins, err := sbom.GoBinaries(doc)
	if err != nil {
		j.logf("vex: %s: %v: no VEX made", n, err)
		return nil
	}
	var judged []sbom.Judged
	for _, b := range bins {
		open := func(ctx context.Context) (io.ReadCloser, error) {
			if tag == "" {
				return os.Open(file)
			}
			return fromImage(ctx, j.docker, tag, b.Path)
		}
		answer, err := j.judge.Judge(ctx, b, open)
		if errors.Is(err, publish.ErrNoSymbols) {
			j.logf("vex: %s %s: %v: not judged", n, b.Path, err)
			continue
		}
		if err != nil {
			if errors.Is(err, publish.ErrDatabase) {
				j.stopped = true
				j.logf("vex: %s %s: %v: no VEX is made of it, nor of any subject after it", n, b.Path, err)
			} else {
				j.logf("vex: %s %s: %v: no VEX is made of it", n, b.Path, err)
			}
			return nil
		}
		judged = append(judged, sbom.Judged{Binary: b, Answer: answer})
	}
	vex, err := sbom.MakeVEX("pkg:oci/stowage-"+n+"@"+strings.ReplaceAll(d.DigestStr(), ":", "%3A"), "stowage", judged)
	if err != nil {
		j.logf("vex: %s: %v: no VEX made", n, err)
		return nil
	}
	return vex
}

// fromImage reads the file at p of the image tagged tag, through a container made of it and
// never started (docker create, docker cp), removed after.
func fromImage(ctx context.Context, docker runDocker, tag, p string) (io.ReadCloser, error) {
	var id bytes.Buffer
	// A command is given so an image with neither entrypoint nor command can be made a container.
	if err := docker(ctx, &id, "create", tag, "/self-audit-never-runs"); err != nil {
		return nil, fmt.Errorf("docker create %s: %w", tag, err)
	}
	c := strings.TrimSpace(id.String())
	defer func() { _ = docker(context.WithoutCancel(ctx), &bytes.Buffer{}, "rm", c) }()
	var archive bytes.Buffer
	if err := docker(ctx, &archive, "cp", c+":"+p, "-"); err != nil {
		return nil, fmt.Errorf("docker cp %s:%s: %w", tag, p, err)
	}
	return fileFromTar(archive.Bytes(), path.Base(p))
}

// fileFromTar is the regular file named base in the tar archive docker cp writes of one file.
func fileFromTar(archive []byte, base string) (io.ReadCloser, error) {
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := tr.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("docker cp wrote no file %s", base)
			}
			return nil, err
		}
		if h.Typeflag == tar.TypeReg && path.Base(h.Name) == base {
			data, err := io.ReadAll(tr)
			if err != nil {
				return nil, err
			}
			return io.NopCloser(bytes.NewReader(data)), nil
		}
	}
}
