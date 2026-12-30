package install

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/sbom"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// The VM runs no audit: an operator audits a release from their own machine, from the registry.
func TestTheVMServesNoAudit(t *testing.T) {
	t.Parallel()
	_, d, _, _ := backupVM(t)
	for _, h := range []http.Handler{d.Handler(), asCaller(d, "")} {
		if code := call(t, h, "POST", "/v1/audit", AuditOptions{}, nil); code != 404 && code != 405 {
			t.Errorf("POST /v1/audit: %d", code)
		}
	}
}

// The scanner: the one loaded by tag for an install made offline (never pulled), else pulled by
// digest when missing.
func TestTheScannerIsTheReleasesOwn(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// The scanner in a registry: read with the registry client, loaded into the engine.
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	prefix := strings.TrimPrefix(srv.URL, "http://") + "/acme/notes"
	img, err := random.Image(256, 1)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := img.Digest()
	dst, _ := name.NewDigest(prefix + "/notes-audit@" + h.String())
	if err := remote.Write(dst, img); err != nil {
		t.Fatal(err)
	}
	e.r.Manifest.Artifacts.Images[sbom.Key] = h.String()
	m := e.r.Manifest
	in := e.installer(nil)
	c := registry.New(authn.NewMultiKeychain())
	cf, _ := img.ConfigFile()
	var layers []string
	for _, d := range cf.RootFS.DiffIDs {
		layers = append(layers, `"`+d.String()+`"`)
	}
	asLoaded := `{"ID":"sha256:loaded","Layers":[` + strings.Join(layers, ",") + `],"Config":{}}`
	local := scannerLocal(prefix, "notes", h.Hex)
	if other := scannerLocal(prefix+"x", "notes", h.Hex); other == local || !strings.HasSuffix(local, "/notes-audit:"+h.Hex[:16]) {
		t.Fatalf("local names %s and %s", local, other)
	}
	// test/lib.sh's scanner_fresh computes it so: printf %s <prefix> | sha256sum | cut -c1-8.
	if got := scannerLocal("127.0.0.1:5000/notes", "notes", h.Hex); got != "stowage.local/c29920cd/notes-audit:"+h.Hex[:16] {
		t.Errorf("%s", got)
	}
	src := &auditSource{m: m, prefix: prefix, loaded: prefix, c: c}
	e.docker.loadAs, e.docker.loadInspect = local, asLoaded
	ref, err := in.scannerImage(context.Background(), src)
	if err != nil || ref != "sha256:loaded" || e.docker.loadedBytes == 0 {
		t.Fatalf("loaded: %s %v (%d bytes)", ref, err, e.docker.loadedBytes)
	}
	e.docker.loadedBytes = 0
	if ref, err := in.scannerImage(context.Background(), src); err != nil || ref != "sha256:loaded" || e.docker.loadedBytes != 0 {
		t.Errorf("loaded already: %s %v", ref, err)
	}
	// Another image under its name is loaded over; a load that leaves another one is refused.
	e.docker.loaded[local] = `{"ID":"sha256:other","Layers":["sha256:other"]}`
	if ref, err := in.scannerImage(context.Background(), src); err != nil || ref != "sha256:loaded" || e.docker.loadedBytes == 0 {
		t.Errorf("another image under its name: %s %v", ref, err)
	}
	e.docker.loadInspect = `{"ID":"sha256:other","Layers":["sha256:other"]}`
	e.docker.loaded[local] = e.docker.loadInspect
	if _, err := in.scannerImage(context.Background(), src); err == nil || !strings.Contains(err.Error(), "not the release's scanner") {
		t.Errorf("a load that leaves another image: %v", err)
	}
	// Another command, working directory or user is another image too.
	e.docker.loaded[local] = strings.Replace(asLoaded, `"Config":{}`, `"Config":{"User":"root"}`, 1)
	e.docker.loadInspect = asLoaded
	if ref, err := in.scannerImage(context.Background(), src); err != nil || ref != "sha256:loaded" {
		t.Errorf("another user under its name, loaded over: %s %v", ref, err)
	}
	// A daemon that refuses the load: its reason, not the pipe's.
	delete(e.docker.loaded, local)
	e.docker.loadErr = errors.New("exit status 1: no space left on device")
	if _, err := in.scannerImage(context.Background(), src); err == nil || !strings.Contains(err.Error(), "no space left on device") {
		t.Errorf("a refused load: %v", err)
	}
	e.docker.loadErr = nil
	// Offline: the one loaded by tag under the install's own prefix, whatever --registry reads,
	// checked as well.
	off := &auditSource{m: m, prefix: prefix, loaded: "ghcr.io/acme/notes", c: c, offline: true}
	byTag := "ghcr.io/acme/notes/notes-audit:" + m.Tag
	if _, err := in.scannerImage(context.Background(), off); err == nil || !strings.Contains(err.Error(), "not loaded") {
		t.Errorf("offline, not loaded: %v", err)
	}
	e.docker.loaded[byTag] = asLoaded
	if ref, err := in.scannerImage(context.Background(), off); err != nil || ref != "sha256:loaded" {
		t.Errorf("offline, loaded by tag: %s %v", ref, err)
	}
	e.docker.loaded[byTag] = `{"ID":"sha256:x","Layers":[],"Config":{"Entrypoint":["sh"]}}`
	if _, err := in.scannerImage(context.Background(), off); err == nil || !strings.Contains(err.Error(), "not the release's scanner") {
		t.Errorf("offline, another image under its tag: %v", err)
	}
	e.r.Keys = map[string][]byte{"release.pub": testutil.NewKeySigner(t).PEM}
	offIn := e.installer(func(o *Options) { o.Offline = true })
	if _, err := offIn.Audit(context.Background(), AuditOptions{Version: "1.1.0"}); err == nil || !strings.Contains(err.Error(), "pulls no image") {
		t.Errorf("offline, another release: %v", err)
	}
	e.r.Keys = nil
	if _, err := in.Audit(context.Background(), AuditOptions{}); err == nil || !strings.Contains(err.Error(), "does not sign its releases") {
		t.Errorf("an unsigned project: %v", err)
	}
	// On an operator's machine (no install), --version needs a channel when the installer's release
	// names none (the VM's OS carries one without).
	e.r.Keys = map[string][]byte{"release.pub": testutil.NewKeySigner(t).PEM}
	e.r.Manifest.Channel = ""
	if _, err := in.Audit(context.Background(), AuditOptions{Version: "1.1.0"}); err == nil || !strings.Contains(err.Error(), "--channel is required") {
		t.Errorf("no channel: %v", err)
	}
}

// An OS bundle or a disk the registry does not hold (a mirror exported without them) is left
// out, logged; any other artifact is read whether or not it is there.
func TestAnAuditReadsWhatAMirrorCarries(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	prefix := strings.TrimPrefix(srv.URL, "http://") + "/acme/notes"
	push := func(repo string) string {
		img, err := random.Image(64, 1)
		if err != nil {
			t.Fatal(err)
		}
		h, _ := img.Digest()
		dst, _ := name.NewDigest(prefix + "/notes-" + repo + "@" + h.String())
		if err := remote.Write(dst, img); err != nil {
			t.Fatal(err)
		}
		return h.String()
	}
	m := *e.r.Manifest
	gone := "sha256:" + strings.Repeat("e", 64)
	m.Artifacts.Images = map[string]string{"api": gone}
	m.Artifacts.Installer, m.Artifacts.OS = gone, push("os")
	m.Artifacts.Disks = map[string]string{"qcow2": push("disk"), "raw": gone}
	src := &auditSource{m: &m, prefix: prefix, c: registry.New(authn.NewMultiKeychain())}
	in := e.installer(nil)
	targets, err := carriedAll(t, in, src)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tg := range targets {
		names = append(names, tg.Name)
	}
	if got := strings.Join(names, " "); got != "api installer os disk-qcow2" {
		t.Errorf("targets %s", got)
	}
	if !strings.Contains(e.log.String(), "disk-raw sha256:eeeeeeeeeeee is not in "+prefix+" (a mirror carries the shapes and the disk formats its export named): not read") {
		t.Errorf("log %s", e.log)
	}
	// The audit without --os says the VM's OS is left out only where audit --os can read it: a
	// mirror holding any of it.
	holds := func(what string, want bool) {
		t.Helper()
		all, err := releaseTargets(context.Background(), src)
		if err != nil {
			t.Fatal(err)
		}
		if got := in.holdsOS(context.Background(), src, all); got != want {
			t.Errorf("%s: holds the VM's OS %v", what, got)
		}
	}
	holds("a mirror holding the bundle and a disk", true)
	m.Artifacts.OS = gone
	holds("a mirror holding a disk", true)
	if targets, err = carriedAll(t, in, src); err != nil || len(targets) != 3 {
		t.Errorf("without the OS bundle: %v %v", targets, err)
	}
	m.Artifacts.Disks = map[string]string{"raw": gone}
	holds("a mirror holding none of it", false)
	m.Artifacts.Disks = map[string]string{"qcow2": gone, "raw": gone}
	// The project's own registry holds the whole release: nothing is left out, its error reported.
	e.r.Spec.Registry.Prefix = prefix
	holds("the project's registry", true)
	if targets, err = carriedAll(t, in, src); err != nil || len(targets) != 5 {
		t.Errorf("the project's registry: %v %v", targets, err)
	}
	// A mirror that does not answer: logged, read as holding none.
	e.r.Spec.Registry.Prefix = "r.example/acme"
	m.Artifacts.OS = push("os")
	all, err := releaseTargets(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	srv.Close()
	if in.holdsOS(context.Background(), src, all) || !strings.Contains(e.log.String(), "holds the VM's OS is not known (") {
		t.Errorf("a mirror that does not answer:\n%s", e.log)
	}
}

// An install recorded by tag was made offline; the VM, preloaded, is not; another project's
// directory is refused.
func TestAuditOfflineAndProject(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := e.installer(nil)
	env := func(lines ...string) *EnvFile {
		path := filepath.Join(t.TempDir(), ".env")
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := ReadEnvFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	byTag, byDigest := env("STOWAGE_IMAGE_API='r/notes-api:stable-1.0.0'"), env("STOWAGE_IMAGE_API='r/notes-api@sha256:"+strings.Repeat("a", 64)+"'")
	if !in.auditOffline(byTag, nil) || in.auditOffline(byDigest, nil) || in.auditOffline(nil, os.ErrNotExist) {
		t.Error("offline as the install's images are recorded")
	}
	if !e.installer(func(o *Options) { o.Offline = true }).auditOffline(nil, os.ErrNotExist) {
		t.Error("--offline")
	}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, envName), []byte("STOWAGE_NAME='atlas'\nSTOWAGE_PROJECT_VERSION='1'\nSTOWAGE_REVISION='1'\nCOMPOSE_PROJECT_NAME='atlas-1'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Audit(context.Background(), AuditOptions{}); err == nil || !strings.Contains(err.Error(), `holds an install of "atlas"`) {
		t.Errorf("another project's directory: %v", err)
	}
}

// A VM's disk is the app's space and Kairos's; an OVA's never under the capacity it declares.
func TestDiskGiB(t *testing.T) {
	t.Parallel()
	b := bootDisk{osMiB: map[string]int64{"qcow2": 23000, "ova": 23000}}
	if got := b.diskGiB("qcow2", 20); got != 43 {
		t.Errorf("qcow2: %d", got)
	}
	if got := b.diskGiB("ova", 20); got != 64 {
		t.Errorf("ova: %d", got)
	}
	if got := b.diskGiB("ova", 50); got != 73 {
		t.Errorf("ova, larger: %d", got)
	}
	// An OVA declaring more than 64 GiB (Kairos's 60000 MiB and 8 GiB beyond): never under it.
	big := bootDisk{osMiB: map[string]int64{"ova": 60000}}
	if got := big.diskGiB("ova", 4); got != (60000+8192+1023)/1024 {
		t.Errorf("ova, a large bundle: %d", got)
	}
	// The image's own size: an OVA's declared capacity, Kairos's share for a format grown.
	if q, o, l := b.imageGiB("qcow2"), b.imageGiB("ova"), big.imageGiB("ova"); q != b.osGiB("qcow2") || q != 23 || o != 64 || l != (60000+8192+1023)/1024 {
		t.Errorf("image: qcow2 %d, ova %d, large ova %d", q, o, l)
	}
}

// carriedAll is carried of every target of src's release.
func carriedAll(t *testing.T, in *Installer, src *auditSource) ([]sbom.Target, error) {
	t.Helper()
	all, err := releaseTargets(context.Background(), src)
	if err != nil {
		return nil, err
	}
	return in.carried(context.Background(), src, all)
}

// The trust of an audit: an install whose record does not read is refused (its keys unknown),
// and so is a --registry that names no registry.
func TestAuditRefusesWhatItCannotTrust(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.r.Keys = map[string][]byte{"release.pub": testutil.NewKeySigner(t).PEM}
	if err := os.MkdirAll(e.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.dir, envName), []byte("STOWAGE_NAME='notes'\nnot KEY=value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.installer(nil).Audit(context.Background(), AuditOptions{}); err == nil || !strings.Contains(err.Error(), e.dir) || !strings.Contains(err.Error(), "not KEY='value'") {
		t.Errorf("an unreadable record: %v", err)
	}
	// A .env the installer did not write is no install: the audit goes on with this installer's
	// release (which, here, carries no scanner).
	for _, foreign := range []string{"not KEY=value\n", "DATABASE_URL='postgres://dev'\n"} {
		if err := os.WriteFile(filepath.Join(e.dir, envName), []byte(foreign), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := e.installer(nil).Audit(context.Background(), AuditOptions{}); err == nil || !strings.Contains(err.Error(), "carries no scanner") {
			t.Errorf("a foreign .env %q: %v", foreign, err)
		}
	}
	f := newEnv(t)
	f.r.Keys = e.r.Keys
	for _, bad := range []string{"mirror", "mirror.example/Bad"} {
		in := f.installer(func(o *Options) { o.Registry = bad })
		if _, err := in.Audit(context.Background(), AuditOptions{}); err == nil || !strings.Contains(err.Error(), "--registry") {
			t.Errorf("--registry %s: %v", bad, err)
		}
	}
}

// The OS's share of a disk rounds up, with the slack, on both sides of a GiB.
func TestOSGiBRoundsUp(t *testing.T) {
	t.Parallel()
	for mib, want := range map[int64]int{1024 - diskSlackMiB: 1, 1025 - diskSlackMiB: 2, 2048 - diskSlackMiB: 2, 2049 - diskSlackMiB: 3} {
		b := bootDisk{osMiB: map[string]int64{"raw": mib}}
		if got := b.osGiB("raw"); got != want {
			t.Errorf("%d MiB: %d GiB, want %d", mib, got, want)
		}
	}
}

// The gate record is read off the installer's index, attested by a key the installer trusts:
// --fail-on gate refuses (exit 3) a release that carries none, before any scan, and goes on with
// one; a record by another key is none.
func TestAnAuditReadsTheReleasesGateRecord(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	prefix := strings.TrimPrefix(srv.URL, "http://") + "/acme/notes"
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	h, _ := img.Digest()
	inst, _ := name.NewDigest(prefix + "/notes-installer@" + h.String())
	if err := remote.Write(inst, img); err != nil {
		t.Fatal(err)
	}
	signer := testutil.NewKeySigner(t)
	e.r.Keys = map[string][]byte{"release.pub": signer.PEM}
	e.r.Spec.Registry.Prefix = prefix
	e.r.Manifest.Artifacts.Images = map[string]string{sbom.Key: "sha256:" + strings.Repeat("a", 64)}
	e.r.Manifest.Artifacts.Installer = h.String()
	in := e.installer(nil)

	_, err = in.Audit(context.Background(), AuditOptions{Gate: true})
	r, ok := Refusal(err)
	if !ok || !strings.Contains(r.Reason, "--fail-on gate: notes ") || !strings.Contains(r.Reason, "records no audit gate") || r.Fix != "give a severity instead: --fail-on high" {
		t.Fatalf("no record: %v (refusal %v)", err, ok)
	}
	if e.docker.loadedBytes != 0 {
		t.Fatal("the scanner was loaded before the refusal")
	}

	other := testutil.NewKeySigner(t)
	other.Predicate, other.Body = sbom.GatePredicateType, []byte(`{"fail_on":"high","fixable_only":true,"allow":[]}`)
	other.Sign(t, inst)
	if _, err := in.Audit(context.Background(), AuditOptions{Gate: true}); err == nil || !strings.Contains(err.Error(), "records no audit gate") {
		t.Fatalf("a record by an untrusted key: %v", err)
	}

	signer.Predicate, signer.Body = sbom.GatePredicateType, []byte(`{"fail_on":"high","fixable_only":true,"allow":[{"id":"GO-1","artifact":"os","reason":"not reached","expires":"2027-03-31"}]}`)
	signer.Sign(t, inst)
	c := registry.New(authn.NewMultiKeychain())
	trust, err := trusted("this installer", e.r.Keys)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := attestedGate(c, trust)(context.Background(), inst)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := sbom.ReadGate(doc)
	if err != nil || rec.FailOn != "high" || len(rec.Allow) != 1 || rec.Allow[0].Reason != "not reached" {
		t.Fatalf("record %+v %v", rec, err)
	}
	// With the record, the audit goes on past it (to the scanner, absent from this registry).
	if _, err := in.Audit(context.Background(), AuditOptions{Gate: true}); err == nil || strings.Contains(err.Error(), "audit gate") {
		t.Fatalf("with a record: %v", err)
	}
	// A record that does not decode is an error under --fail-on gate, and logged without it.
	signer.Body = []byte(`{"fail_on":"high","since":"x"}`)
	signer.Created = time.Now().Add(time.Minute)
	signer.Sign(t, inst)
	if _, err := in.Audit(context.Background(), AuditOptions{Gate: true}); err == nil || !strings.Contains(err.Error(), `unknown field "since"`) {
		t.Fatalf("a bad record under --fail-on gate: %v", err)
	}
	if _, ok := Refusal(err); ok {
		t.Fatal("a bad record is a refusal")
	}
	if _, err := in.Audit(context.Background(), AuditOptions{}); err == nil || strings.Contains(err.Error(), "audit gate") {
		t.Fatalf("a bad record without --fail-on gate: %v", err)
	}
	if !strings.Contains(e.log.String(), "its findings are judged without it") {
		t.Errorf("the bad record is not logged:\n%s", e.log)
	}
	// --os on a release without a VM OS is refused before any scan; on a mirror holding none of
	// it, too.
	e.docker.loadedBytes = 0
	_, err = in.Audit(context.Background(), AuditOptions{OS: true})
	if r, ok := Refusal(err); !ok || !strings.Contains(r.Reason, "--os: notes ") || !strings.Contains(r.Reason, "carries no VM OS") || !strings.Contains(r.Fix, "leave out --os") {
		t.Errorf("--os without a VM OS: %v", err)
	}
	e.r.Manifest.Artifacts.OS = "sha256:" + strings.Repeat("b", 64)
	mirror := e.installer(func(o *Options) { o.Registry = strings.TrimPrefix(srv.URL, "http://") + "/site/notes" })
	_, err = mirror.Audit(context.Background(), AuditOptions{OS: true})
	if r, ok := Refusal(err); !ok || !strings.Contains(r.Reason, "/site/notes holds none of notes ") || !strings.Contains(r.Fix, "kairos shape") {
		t.Errorf("--os on a mirror without the VM OS: %v", err)
	}
	if e.docker.loadedBytes != 0 {
		t.Error("the scanner was loaded before an --os refusal")
	}
}

// An installer's copy of its release names no installer digest: one that cannot be read from the
// release's tag leaves the gate record unread, said for the verdict (gateNote), and is an error
// under --fail-on gate.
func TestAnUnreadInstallerSaysWhyNoGateIsApplied(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	m := *e.r.Manifest
	m.Artifacts.Installer = ""
	src := &auditSource{m: &m, prefix: strings.TrimPrefix(srv.URL, "http://") + "/acme/notes", c: registry.New(authn.NewMultiKeychain())}
	in := e.installer(nil)
	if err := in.withInstaller(context.Background(), src, false); err != nil || !strings.HasPrefix(src.gateNote, "the installer, which carries its record, is not read (") {
		t.Errorf("without --fail-on gate: %v, note %q", err, src.gateNote)
	}
	src.gateNote = ""
	if err := in.withInstaller(context.Background(), src, true); err == nil || !strings.HasPrefix(err.Error(), "--fail-on gate: ") {
		t.Errorf("--fail-on gate: %v", err)
	}
}

// The print's hints are the run's own command line: the program's path, its arguments and the
// flags given (a slice's values joined, a value quoted where a shell needs it), but --all, --json,
// --sarif and --fail-on; the help names the program and the standard formats.
func TestAuditAgainIsTheRunsOwnCommandLine(t *testing.T) {
	t.Parallel()
	var got string
	root := &cobra.Command{Use: "notes-stow"}
	root.PersistentFlags().String("dir", ".", "")
	audit := &cobra.Command{Use: "audit", Long: sbom.AuditLong("notes-stow"), RunE: func(cmd *cobra.Command, args []string) error {
		got = AuditAgain(cmd, args)
		return nil
	}}
	audit.Flags().String("channel", "", "")
	audit.Flags().String("fail-on", "none", "")
	audit.Flags().Bool("all", false, "")
	audit.Flags().Bool("json", false, "")
	audit.Flags().Bool("sarif", false, "")
	audit.Flags().Bool("os", false, "")
	audit.Flags().Bool("offline", true, "")
	audit.Flags().StringSlice("shapes", nil, "")
	root.AddCommand(audit)
	root.SetArgs([]string{"audit", "1.0.0", "--dir", "/srv/my notes", "--fail-on", "gate", "--all", "--json", "--sarif", "--channel", "beta", "--os", "--offline=false", "--shapes", "docker,kairos"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if want := "notes-stow audit 1.0.0 --channel=beta --dir='/srv/my notes' --offline=false --os --shapes=docker,kairos"; got != want {
		t.Errorf("%q, want %q", got, want)
	}
	for _, want := range []string{"notes-stow audit --all", "notes-stow sbom export DIR", "--vex DIR/api.openvex.json", "Stowage's own shape", "notes-stow audit --sarif", "--sarif gives every finding"} {
		if !strings.Contains(audit.Long, want) {
			t.Errorf("the help lacks %q:\n%s", want, audit.Long)
		}
	}
	if long := sbom.ExportLong("stowage"); !strings.Contains(long, "stowage audit scans the same documents") || !strings.Contains(long, "OpenVEX") {
		t.Errorf("sbom export's help:\n%s", long)
	}
}

// The installer's audit takes one format: --sarif with --json or --all is refused, naming the
// flags, before anything is read.
func TestInstallerAuditSARIFRefusesAnotherFormat(t *testing.T) {
	t.Parallel()
	r, self := testInstaller(t, "1.0.0")
	for _, other := range []string{"--json", "--all"} {
		cmd := Command(r, self, io.Discard, io.Discard)
		cmd.SetArgs([]string{"audit", "--sarif", other, "--dir", t.TempDir()})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "[all json sarif]") {
			t.Errorf("--sarif %s: %v", other, err)
		}
	}
}
