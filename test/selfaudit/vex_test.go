package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/sbom"
)

const appSBOM = `{"spdxVersion":"SPDX-2.3",
 "packages":[{"SPDXID":"SPDXRef-Package-net","externalRefs":[{"referenceType":"purl","referenceLocator":"pkg:golang/golang.org/x/net@v0.55.0"}]}],
 "files":[{"SPDXID":"SPDXRef-File-app","fileName":"usr/bin/caddy","checksums":[{"algorithm":"SHA256","checksumValue":"` + "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" + `"}]}],
 "relationships":[{"spdxElementId":"SPDXRef-Package-net","relatedSpdxElement":"SPDXRef-File-app","relationshipType":"OTHER","comment":"evident-by: x"}]}`

const answer = `{"config":{"scanner_version":"v1.11.0","db_last_modified":"2026-12-14T09:00:00Z","scan_level":"symbol","scan_mode":"binary"}}
{"osv":{"id":"GO-1"}}
{"finding":{"osv":"GO-1","trace":[{"module":"golang.org/x/net","version":"v0.55.0"}]}}
`

// judgeReading reads each program through open, and answers err, or answer when nil.
type judgeReading struct {
	err  error
	read []string
}

func (j *judgeReading) Judge(ctx context.Context, b sbom.Binary, open func(context.Context) (io.ReadCloser, error)) ([]byte, error) {
	rc, err := open(ctx)
	if err != nil {
		return nil, err
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	j.read = append(j.read, string(data))
	if j.err != nil {
		return nil, j.err
	}
	return []byte(answer), nil
}

// A subject's program is read from its image through a container never started, removed after,
// and judged into its VEX; a judge failing makes none, and once the database failed no other is
// judged.
func TestTheSelfAuditJudgesEachSubjectsPrograms(t *testing.T) {
	t.Parallel()
	var calls []string
	docker := func(_ context.Context, stdout *bytes.Buffer, args ...string) error {
		calls = append(calls, strings.Join(args, " "))
		switch args[0] {
		case "create":
			stdout.WriteString("c1\n")
		case "cp":
			tw := tar.NewWriter(stdout)
			_ = tw.WriteHeader(&tar.Header{Name: "caddy", Mode: 0o755, Size: 6, Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte("binary"))
			_ = tw.Close()
		}
		return nil
	}
	judge := &judgeReading{}
	var logged []string
	j := &judging{judge: judge, docker: docker, logf: func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }}
	d, _ := name.NewDigest("stowage.local/self-audit/front@sha256:" + strings.Repeat("1", 64))
	vex := j.vex(context.Background(), "front", d, []byte(appSBOM), "stowage-self-audit/front:latest", "")
	if !strings.Contains(string(vex), `"@id":"pkg:oci/stowage-front@sha256%3A`+strings.Repeat("1", 64)+`#usr/bin/caddy"`) || !strings.Contains(string(vex), `"status":"not_affected"`) {
		t.Errorf("%s", vex)
	}
	want := []string{"create stowage-self-audit/front:latest /self-audit-never-runs", "cp c1:/usr/bin/caddy -", "rm c1"}
	if strings.Join(calls, "|") != strings.Join(want, "|") || len(judge.read) != 1 || judge.read[0] != "binary" {
		t.Errorf("%q %q", calls, judge.read)
	}
	judge.err = errors.New("cannot read it")
	if vex := j.vex(context.Background(), "front", d, []byte(appSBOM), "stowage-self-audit/front:latest", ""); vex != nil || j.stopped {
		t.Errorf("a program not judged made a VEX, or stopped the judging: %s", vex)
	}
	judge.err = fmt.Errorf("%w: no answer", publish.ErrDatabase)
	_ = j.vex(context.Background(), "front", d, []byte(appSBOM), "stowage-self-audit/front:latest", "")
	judge.read = nil
	if vex := j.vex(context.Background(), "backup", d, []byte(appSBOM), "stowage-self-audit/backup:latest", ""); vex != nil || len(judge.read) != 0 {
		t.Errorf("judged on after the database failed: %s %q", vex, judge.read)
	}
}

func TestFileFromTarIsTheFileDockerCpWrote(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	_ = tw.WriteHeader(&tar.Header{Name: "bin", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "grype", Mode: 0o755, Size: 2, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("go"))
	_ = tw.Close()
	rc, err := fileFromTar(b.Bytes(), "grype")
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(rc); string(data) != "go" {
		t.Errorf("%q", data)
	}
	if _, err := fileFromTar(b.Bytes(), "other"); err == nil {
		t.Error("a missing file was found")
	}
}
