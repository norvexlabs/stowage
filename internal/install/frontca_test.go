package install

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	"time"

	"github.com/norvexlabs/stowage/internal/spec"
	"go.yaml.in/yaml/v3"
)

// testRoot is a P-256 root CA's (or, with ca false, a leaf's) PEM certificate and key.
func testRoot(t *testing.T, ca bool) (cert, key []byte) {
	t.Helper()
	return testRootOn(t, elliptic.P256(), ca)
}

// testRootOn is testRoot with a key on curve.
func testRootOn(t *testing.T, curve elliptic.Curve, ca bool) (cert, key []byte) {
	t.Helper()
	k, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Local Root"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour),
		IsCA: ca, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd})
}

func TestAFrontCAIsARootAndItsKey(t *testing.T) {
	t.Parallel()
	cert, key := testRoot(t, true)
	other, otherKey := testRoot(t, true)
	leaf, leafKey := testRoot(t, false)
	if ca, err := parseFrontCA(cert, key); err != nil || ca.Cert != string(cert) || ca.Key != string(key) {
		t.Fatalf("%v %+v", err, ca)
	}
	for what, c := range map[string]struct {
		cert, key []byte
		want      string
	}{
		"not PEM":       {[]byte("x"), key, "not PEM"},
		"another's key": {cert, otherKey, "does not go with the certificate"},
		"not a CA":      {leaf, leafKey, "not a CA's"},
		"a key as cert": {key, key, "not PEM"},
	} {
		if _, err := parseFrontCA(c.cert, c.key); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", what, err)
		}
	}
	if c, k, err := splitPEM(append(append([]byte{}, cert...), key...)); err != nil || !bytes.Equal(c, cert) || !bytes.Equal(k, key) {
		t.Errorf("split: %v", err)
	}
	for what, out := range map[string][]byte{"the key alone": key, "two certificates": append(append(append([]byte{}, cert...), other...), key...), "nothing": []byte("x\n")} {
		if _, _, err := splitPEM(out); err == nil {
			t.Errorf("%s: split", what)
		}
	}
}

// The scripts the front's image runs, run here by sh on a directory standing in for its volume.
func TestTheFrontCAScriptsWriteAndReadTheRoot(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	data := t.TempDir()
	at := func(script string) string {
		return strings.NewReplacer(localCADir, data+"/caddy/pki/authorities/local", localLeavesDir, data+"/caddy/certificates/local").Replace(script)
	}
	run := func(script string, stdin []byte) ([]byte, error) {
		c := exec.Command("sh", "-c", at(script))
		c.Stdin = bytes.NewReader(stdin)
		return c.Output()
	}
	if out, err := run(frontCAReadShell, nil); err != nil || len(out) != 0 {
		t.Fatalf("no CA yet: %v %q", err, out)
	}
	dir := filepath.Join(data, "caddy/pki/authorities/local")
	leaves := filepath.Join(data, "caddy/certificates/local/app.example.org")
	for _, d := range []string{dir, leaves} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"root.crt", "root.key", "intermediate.crt", "intermediate.key"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("an earlier root's\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cert, key := testRoot(t, true)
	if out, err := run(frontCAWriteShell(false, false), append(append([]byte{}, cert...), key...)); err != nil {
		t.Fatalf("write: %v %s", err, out)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "root.crt")); !bytes.Equal(got, cert) {
		t.Errorf("root.crt:\n%s", got)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "root.key")); !bytes.Equal(got, key) {
		t.Errorf("root.key:\n%s", got)
	}
	if fi, err := os.Stat(filepath.Join(dir, "root.key")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("root.key: %v %v", err, fi)
	}
	for _, p := range []string{filepath.Join(dir, "intermediate.crt"), filepath.Join(dir, "intermediate.key"), filepath.Join(data, "caddy/certificates/local"), filepath.Join(dir, ".restore")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s stayed: %v", p, err)
		}
	}
	out, err := run(frontCAReadShell, nil)
	if c, k, serr := splitPEM(out); err != nil || serr != nil || !bytes.Equal(c, cert) || !bytes.Equal(k, key) {
		t.Fatalf("read back: %v %v\n%s", err, serr, out)
	}
	// Half a root is refused, the one there kept.
	if _, err := run(frontCAWriteShell(false, false), cert); err == nil {
		t.Error("a certificate without its key was written")
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "root.key")); !bytes.Equal(got, key) {
		t.Error("a refused write replaced the key")
	}
}

// frontCAEnv is an install whose front's volume holds root (a PEM certificate and key), as the
// fake Docker answers its read; a restore's write succeeds.
func frontCAEnv(t *testing.T, root []byte) *env {
	t.Helper()
	e := newEnv(t)
	e.vars["APP_DOMAIN"], e.vars["API_DOMAIN"] = "app.example.org", "api.example.org"
	answer := e.docker.answer
	e.docker.answer = func(a string) ([]byte, bool, error) {
		switch {
		// The read as root with the read-search capability alone, the write as the front's user.
		case strings.Contains(a, " run --rm --no-deps -T --user 0 --cap-add DAC_READ_SEARCH --label "+ReaderLabel+"=") && strings.Contains(a, " --entrypoint sh "+FrontService+" -c "+frontCAReadShell):
			return root, true, nil
		case strings.Contains(a, " run --rm --no-deps -T --entrypoint sh "+FrontService+" -c set -e; umask 077; d="+localCADir+";"):
			return nil, true, nil
		}
		if answer != nil {
			return answer(a)
		}
		return nil, false, nil
	}
	return e
}

func TestTheFrontCAGoesThroughADisasterRecovery(t *testing.T) {
	t.Parallel()
	cert, key := testRoot(t, true)
	e := frontCAEnv(t, append(append([]byte{}, cert...), key...))
	if err := e.install(func(o *Options) { o.TLS = "internal" }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	f, err := e.installer(nil).exportSecrets(context.Background(), e.readEnv())
	if err != nil || f.FrontCA == nil || f.FrontCA.Cert != string(cert) || f.FrontCA.Key != string(key) {
		t.Fatalf("export: %v %+v", err, f.FrontCA)
	}
	plain, err := yaml.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	// The machine made again: the root goes into the front's volume before the first up.
	e.dir = filepath.Join(t.TempDir(), "notes")
	e.docker.calls = nil
	if err := e.install(func(o *Options) { o.TLS = "internal"; o.Secrets = plain }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	var rm, load, up = -1, -1, -1
	for i, c := range e.docker.calls {
		a := strings.Join(c.Args, " ")
		switch {
		case strings.HasSuffix(a, " rm --stop --force "+FrontService) && rm < 0:
			rm = i
		case strings.HasSuffix(a, frontCAWriteShell(false, false)) && load < 0:
			load = i
			if raw, _ := readAllOf(c); string(raw) != string(cert)+string(key) {
				t.Errorf("the restore wrote:\n%s", raw)
			}
		case slices.Contains(c.Args, "--detach") && up < 0: // the front's first start
			up = i
		}
	}
	if rm < 0 || load < rm || up < load {
		t.Fatalf("rm %d, load %d, up %d: the root is not in the volume before the front first starts", rm, load, up)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCARestore)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record stayed once loaded: %v", err)
	}
	if !strings.Contains(e.log.String(), "the front's local CA is the one --secrets gave") {
		t.Errorf("not said:\n%s", e.log)
	}
	// A start without a record loads nothing.
	e.docker.calls = nil
	if err := e.install(nil); err != nil {
		t.Fatalf("re-run: %v\n%s", err, e.log)
	}
	for _, c := range e.docker.calls {
		if strings.HasSuffix(strings.Join(c.Args, " "), frontCAWriteShell(false, false)) {
			t.Fatal("a re-run loaded the root again")
		}
	}
}

// readAllOf is what a call was given on standard input.
func readAllOf(c Cmd) ([]byte, error) {
	if c.Stdin == nil {
		return nil, nil
	}
	var b bytes.Buffer
	_, err := b.ReadFrom(c.Stdin)
	return b.Bytes(), err
}

// A certificate and key without their last line break (a YAML block stripped of it) are
// recorded each on lines of their own, as the write splits them.
func TestARestoredFrontCAIsRecordedLineByLine(t *testing.T) {
	t.Parallel()
	cert, key := testRoot(t, true)
	e := frontCAEnv(t, nil)
	plain, _ := yaml.Marshal(SecretsFile{Project: "notes", Export: true, Secrets: map[string]string{}, FrontCA: &FrontCA{Cert: strings.TrimSuffix(string(cert), "\n"), Key: strings.TrimSuffix(string(key), "\n")}})
	in := e.installer(func(o *Options) { o.Secrets = plain })
	f, err := in.readSecrets(plain)
	if err != nil {
		t.Fatal(err)
	}
	in.restored = f
	if err := os.MkdirAll(e.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := in.writeRestoredFrontCA("internal"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(e.dir, FrontCARestore)); string(got) != string(cert)+string(key) {
		t.Errorf("recorded:\n%s", got)
	}
}

func TestAFrontCALoadThatFailsIsTriedAgain(t *testing.T) {
	t.Parallel()
	cert, key := testRoot(t, true)
	e := frontCAEnv(t, nil)
	plain, err := yaml.Marshal(SecretsFile{Project: "notes", Export: true, Secrets: map[string]string{}, FrontCA: &FrontCA{Cert: string(cert), Key: string(key)}})
	if err != nil {
		t.Fatal(err)
	}
	answer := e.docker.answer
	failing := true
	e.docker.answer = func(a string) ([]byte, bool, error) {
		if failing && strings.HasSuffix(a, frontCAWriteShell(false, false)) {
			return nil, true, errors.New("no space left")
		}
		return answer(a)
	}
	if err := e.install(func(o *Options) { o.TLS = "internal"; o.Secrets = plain }); err == nil || !strings.Contains(err.Error(), "the front's local CA, into its volume: no space left") {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCARestore)); err != nil {
		t.Fatalf("the record went with the load: %v", err)
	}
	failing = false
	if err := e.install(nil); err != nil {
		t.Fatalf("re-run: %v\n%s", err, e.log)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCARestore)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the re-run did not load it: %v", err)
	}
}

func TestAFrontCAOutsideTheInternalModeIsLeftOut(t *testing.T) {
	t.Parallel()
	cert, key := testRoot(t, true)
	e := frontCAEnv(t, append(append([]byte{}, cert...), key...))
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	f, err := e.installer(nil).exportSecrets(context.Background(), e.readEnv())
	if err != nil || f.FrontCA != nil {
		t.Fatalf("loopback mode exported %v %+v", err, f.FrontCA)
	}
	f.FrontCA = &FrontCA{Cert: string(cert), Key: string(key)}
	plain, _ := yaml.Marshal(f)
	e.dir = filepath.Join(t.TempDir(), "notes")
	if err := e.install(func(o *Options) { o.Secrets = plain }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCARestore)); !errors.Is(err, os.ErrNotExist) || !strings.Contains(e.log.String(), "the front's local CA is left out: this install's TLS mode is none, not internal") {
		t.Errorf("%v\n%s", err, e.log)
	}
}

func TestAnExportOfAFrontWithoutACA(t *testing.T) {
	t.Parallel()
	for what, c := range map[string]struct {
		out  []byte
		want string
	}{
		"none yet": {nil, ""},
		"garbage":  {[]byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), "warning: the front's local CA (" + localCADir + ")"},
	} {
		e := frontCAEnv(t, c.out)
		if err := e.install(func(o *Options) { o.TLS = "internal" }); err != nil {
			t.Fatal(err)
		}
		f, err := e.installer(nil).exportSecrets(context.Background(), e.readEnv())
		// The secrets go out either way: a CA that cannot be read is a warning.
		said := cmp.Or(c.want, "the front has made no local CA yet")
		if err != nil || f.FrontCA != nil || f.Secrets["SESSION_SECRET"] == "" || !strings.Contains(e.log.String(), said) {
			t.Errorf("%s: %v %+v\n%s", what, err, f, e.log)
		}
	}
}

// An export whose read of the front's CA a lifecycle run cut (its container killed, or the read
// failing while such a run is under way) fails, on Docker and on the VM, and leaves no file: one
// without the CA would pass for whole. A read that fails otherwise is a warning.
func TestAnExportCutByALifecycleRunFails(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		err    error
		locked bool
		says   string
	}{
		"killed":        {exitCode(137), false, "its container was killed (exit 137)"},
		"beside a run":  {errors.New("network notes_default not found"), true, "network notes_default not found"},
		"another error": {errors.New("no such image"), false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := frontCAEnv(t, nil)
			if err := e.install(func(o *Options) { o.TLS = "internal" }); err != nil {
				t.Fatal(err)
			}
			e.docker.answer = func(a string) ([]byte, bool, error) {
				return nil, strings.HasSuffix(a, frontCAReadShell), c.err
			}
			if c.locked {
				unlock, err := lockFile(filepath.Join(e.dir, lifecycleLock))
				if err != nil {
					t.Fatal(err)
				}
				defer unlock()
			}
			key, _ := age.GenerateX25519Identity()
			raw, err := e.installer(nil).ExportSecrets([]string{key.Recipient().String()})
			if c.says == "" {
				if err != nil || len(raw) == 0 || !strings.Contains(e.log.String(), "warning: the front's local CA: no such image") {
					t.Fatalf("%v\n%s", err, e.log)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.says) || !strings.Contains(err.Error(), "run this again") || raw != nil {
				t.Fatalf("%v, %d bytes", err, len(raw))
			}
			var answer errOf
			if code := call(t, daemon(e, &fakeHost{}).Handler(), "POST", "/v1/secrets/export", SecretsExportRequest{Recipients: []string{key.Recipient().String()}}, &answer); code == 200 || !strings.Contains(answer.Error, c.says) {
				t.Errorf("the VM: %d %+v", code, answer)
			}
		})
	}
}

func TestASecretsFileWithABadFrontCAIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cert, _ := testRoot(t, true)
	_, other := testRoot(t, true)
	plain, _ := yaml.Marshal(SecretsFile{Project: "notes", Export: true, Secrets: map[string]string{}, FrontCA: &FrontCA{Cert: string(cert), Key: string(other)}})
	if _, err := e.installer(nil).readSecrets(plain); err == nil || !strings.Contains(err.Error(), "--secrets: front_ca: the key does not go with the certificate") {
		t.Errorf("%v", err)
	}
}

func TestANewFrontCAIsAP384Root(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	ca, err := newFrontCA("notes", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseFrontCA([]byte(ca.Cert), []byte(ca.Key)); err != nil {
		t.Fatalf("not a root and its key: %v", err)
	}
	b, _ := pem.Decode([]byte(ca.Cert))
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	k, ok := c.PublicKey.(*ecdsa.PublicKey)
	if !ok || k.Curve != elliptic.P384() || c.SignatureAlgorithm != x509.ECDSAWithSHA384 || c.MaxPathLen != 1 || c.MaxPathLenZero ||
		c.KeyUsage != x509.KeyUsageCertSign|x509.KeyUsageCRLSign || c.CheckSignatureFrom(c) != nil ||
		c.Subject.CommonName != "notes Local CA 2026 "+spkiID(t, c) || !c.NotAfter.Equal(now.Add(3652*24*time.Hour)) {
		t.Errorf("%T %v %v pathlen %d %v usage %v %q until %v", c.PublicKey, ok, c.SignatureAlgorithm, c.MaxPathLen, c.MaxPathLenZero, c.KeyUsage, c.Subject.CommonName, c.NotAfter)
	}
	// Each root's name is its own: a second root of the same project, the same year, differs.
	again, err := newFrontCA("notes", now)
	if err != nil {
		t.Fatal(err)
	}
	if ab, _ := pem.Decode([]byte(again.Cert)); ab == nil {
		t.Fatal("not PEM")
	} else if ac, err := x509.ParseCertificate(ab.Bytes); err != nil || ac.Subject.CommonName == c.Subject.CommonName {
		t.Errorf("two roots share a name: %q %v", c.Subject.CommonName, err)
	}
	// The longest name a project may have keeps the common name within X.509's 64 characters.
	long := strings.Repeat("a", 40)
	if !spec.NamePattern.MatchString(long) || spec.NamePattern.MatchString(long+"a") {
		t.Fatal("the longest project name is no longer 40 characters")
	}
	if lc, err := newFrontCA(long, now); err != nil {
		t.Fatal(err)
	} else if lb, _ := pem.Decode([]byte(lc.Cert)); lb == nil {
		t.Fatal("not PEM")
	} else if c, err := x509.ParseCertificate(lb.Bytes); err != nil {
		t.Error(err)
	} else if len(c.Subject.CommonName) != 63 {
		t.Errorf("%q is %d characters, not 63", c.Subject.CommonName, len(c.Subject.CommonName))
	}
	if kb, _ := pem.Decode([]byte(ca.Key)); kb == nil || kb.Type != "EC PRIVATE KEY" {
		t.Errorf("the key is not SEC 1, as Caddy writes its own: %v", kb)
	}
	// A P-384 or P-521 root signs its leaves itself; a P-256 or an RSA root keeps the intermediate.
	p256, _ := testRoot(t, true)
	p521, _ := testRootOn(t, elliptic.P521(), true)
	rk, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: now, NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &rk.PublicKey, rk)
	if err != nil {
		t.Fatal(err)
	}
	for what, c := range map[string]struct {
		cert []byte
		want bool
	}{
		"new": {[]byte(ca.Cert), true}, "P-521": {p521, true}, "P-256": {p256, false},
		"RSA": {pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), false}, "not PEM": {[]byte("x"), false},
		"not a certificate": {[]byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), false},
	} {
		if got := signsWithRoot(c.cert); got != c.want {
			t.Errorf("%s: signs with root %v", what, got)
		}
	}
}

// The new root's write keeps a root already there, snippet and all; a restore replaces it and
// says by the snippet whether it signs its leaves itself.
func TestTheFrontCAScriptsSignAndKeep(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	data := t.TempDir()
	run := func(script string, stdin []byte) (string, error) {
		c := exec.Command("sh", "-c", strings.NewReplacer(localCADir, data+"/caddy/pki/authorities/local", localLeavesDir, data+"/caddy/certificates/local").Replace(script))
		c.Stdin = bytes.NewReader(stdin)
		out, err := c.Output()
		return string(out), err
	}
	dir := filepath.Join(data, "caddy/pki/authorities/local")
	snippet := filepath.Join(dir, localSignSnippet)
	read := func(name string) string {
		raw, _ := os.ReadFile(filepath.Join(dir, name))
		return string(raw)
	}
	if ok, err := filepath.Match(localSignGlob, localCADir+"/"+localSignSnippet); !ok || err != nil {
		t.Fatalf("the Caddyfile's import %s does not match the snippet %s: %v", localSignGlob, localSignSnippet, err)
	}
	ca, err := newFrontCA("notes", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// Into an empty volume: written, with the snippet Caddy imports.
	if out, err := run(frontCAWriteShell(true, true), []byte(ca.Cert+ca.Key)); err != nil || out != "" {
		t.Fatalf("%v %q", err, out)
	}
	if read("root.crt") != ca.Cert || read("root.key") != ca.Key || read(localSignSnippet) != "sign_with_root\n" {
		t.Fatalf("root %q key %q snippet %q", read("root.crt"), read("root.key"), read(localSignSnippet))
	}
	// A root there is kept as it is, with what it issued.
	other, err := newFrontCA("notes", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "intermediate.crt"), []byte("Caddy's\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run(frontCAWriteShell(true, true), []byte(other.Cert+other.Key)); err != nil || out != "kept\n" {
		t.Fatalf("%v %q", err, out)
	}
	if read("root.crt") != ca.Cert || read("intermediate.crt") != "Caddy's\n" || read(localSignSnippet) != "sign_with_root\n" {
		t.Fatal("a kept root was touched")
	}
	// A restore of a P-256 root replaces it and drops the snippet: Caddy's intermediate again.
	cert, key := testRoot(t, true)
	if out, err := run(frontCAWriteShell(false, false), append(append([]byte{}, cert...), key...)); err != nil || out != "" {
		t.Fatalf("%v %q", err, out)
	}
	if _, err := os.Stat(snippet); read("root.crt") != string(cert) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restored %q, snippet %v", read("root.crt"), err)
	}
	// A restore of a P-384 root writes it back; a half root is refused before the snippet changes.
	if _, err := run(frontCAWriteShell(true, false), []byte(other.Cert+other.Key)); err != nil || read(localSignSnippet) != "sign_with_root\n" || read("root.crt") != other.Cert {
		t.Fatalf("%v: snippet %q", err, read(localSignSnippet))
	}
	for what, half := range map[string][]byte{"the certificate alone": cert, "the key alone": key} {
		if _, err := run(frontCAWriteShell(false, false), half); err == nil || read(localSignSnippet) != "sign_with_root\n" || read("root.crt") != other.Cert || read("root.key") != other.Key {
			t.Fatalf("%s: %v, snippet %q", what, err, read(localSignSnippet))
		}
	}
	// An empty root.crt (a crash's) is no root to keep.
	if err := os.WriteFile(filepath.Join(dir, "root.crt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run(frontCAWriteShell(true, true), []byte(ca.Cert+ca.Key)); err != nil || out != "" || read("root.crt") != ca.Cert {
		t.Fatalf("an empty root kept: %v %q", err, out)
	}
}

// newRootWrites are the calls of e's fake Docker that wrote a new root, with what each was given.
func newRootWrites(e *env) []string {
	var got []string
	for _, c := range e.docker.calls {
		if strings.HasSuffix(strings.Join(c.Args, " "), " -c "+frontCAWriteShell(true, true)) {
			raw, _ := readAllOf(c)
			got = append(got, string(raw))
		}
	}
	return got
}

func TestANewInternalInstallPlacesAP384Root(t *testing.T) {
	t.Parallel()
	e := frontCAEnv(t, nil)
	if err := e.install(func(o *Options) { o.TLS = "internal" }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	got := newRootWrites(e)
	if len(got) != 1 {
		t.Fatalf("%d new roots written", len(got))
	}
	cert, key, err := splitPEM([]byte(got[0]))
	if err != nil || !signsWithRoot(cert) {
		t.Fatalf("not a P-384 root: %v\n%s", err, got[0])
	}
	if _, err := parseFrontCA(cert, key); err != nil {
		t.Fatal(err)
	}
	load, up := -1, -1
	for i, c := range e.docker.calls {
		a := strings.Join(c.Args, " ")
		switch {
		case strings.HasSuffix(a, frontCAWriteShell(true, true)) && load < 0:
			load = i
		case slices.Contains(c.Args, "--detach") && up < 0:
			up = i
		}
	}
	if load < 0 || up < load {
		t.Fatalf("load %d, up %d: the root is not in the volume before the front first starts", load, up)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCANew)); !errors.Is(err, os.ErrNotExist) || !strings.Contains(e.log.String(), "the front's local CA is a new P-384 root") {
		t.Errorf("record %v\n%s", err, e.log)
	}
	// A re-run in the same mode makes none.
	e.docker.calls = nil
	if err := e.install(nil); err != nil {
		t.Fatalf("re-run: %v\n%s", err, e.log)
	}
	if got := newRootWrites(e); len(got) != 0 {
		t.Errorf("a re-run wrote a new root")
	}
}

func TestANewRootMeetingAVolumesRootKeepsIt(t *testing.T) {
	t.Parallel()
	e := frontCAEnv(t, nil)
	answer := e.docker.answer
	e.docker.answer = func(a string) ([]byte, bool, error) {
		if strings.HasSuffix(a, frontCAWriteShell(true, true)) {
			return []byte("kept\n"), true, nil
		}
		return answer(a)
	}
	if err := e.install(func(o *Options) { o.TLS = "internal" }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if !strings.Contains(e.log.String(), "the front's local CA is the one its volume holds") || strings.Contains(e.log.String(), "a new P-384 root") {
		t.Errorf("not said:\n%s", e.log)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCANew)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record stayed: %v", err)
	}
}

// A write that fails keeps the record, and the re-run places that same root.
func TestANewRootThatFailsIsPlacedByTheReRun(t *testing.T) {
	t.Parallel()
	e := frontCAEnv(t, nil)
	answer := e.docker.answer
	failing := true
	e.docker.answer = func(a string) ([]byte, bool, error) {
		if failing && strings.HasSuffix(a, frontCAWriteShell(true, true)) {
			return nil, true, errors.New("no space left")
		}
		return answer(a)
	}
	if err := e.install(func(o *Options) { o.TLS = "internal" }); err == nil || !strings.Contains(err.Error(), "the front's local CA, into its volume: no space left") {
		t.Fatalf("%v\n%s", err, e.log)
	}
	first := newRootWrites(e)
	failing = false
	if err := e.install(nil); err != nil {
		t.Fatalf("re-run: %v\n%s", err, e.log)
	}
	if got := newRootWrites(e); len(first) != 1 || len(got) != 2 || got[1] != first[0] {
		t.Errorf("the re-run placed another root, or none: %d then %d", len(first), len(got))
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCANew)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the record stayed: %v", err)
	}
}

// --secrets gives the root: none is made, and a P-384 one signs its leaves itself.
func TestARestoredP384RootSignsItsLeaves(t *testing.T) {
	t.Parallel()
	ca, err := newFrontCA("notes", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	e := frontCAEnv(t, nil)
	plain, _ := yaml.Marshal(SecretsFile{Project: "notes", Export: true, Secrets: map[string]string{}, FrontCA: ca})
	if err := e.install(func(o *Options) { o.TLS = "internal"; o.Secrets = plain }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	restored := 0
	for _, c := range e.docker.calls {
		a := strings.Join(c.Args, " ")
		switch {
		case strings.HasSuffix(a, " -c "+frontCAWriteShell(true, false)):
			restored++
		case strings.HasSuffix(a, " -c "+frontCAWriteShell(false, false)):
			t.Error("a P-384 root restored without its snippet")
		}
	}
	if restored != 1 || len(newRootWrites(e)) != 0 {
		t.Errorf("%d restores, %d new roots", restored, len(newRootWrites(e)))
	}
}

// A re-run entering the internal mode makes a root; one leaving it drops a record not yet placed.
func TestAReRunEnteringTheInternalModeMakesARoot(t *testing.T) {
	t.Parallel()
	e := frontCAEnv(t, nil)
	if err := e.install(func(o *Options) { tlsDomains(o); o.TLS = "acme" }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCANew)); !errors.Is(err, os.ErrNotExist) || len(newRootWrites(e)) != 0 {
		t.Fatalf("an acme install made a local root: %v", err)
	}
	e.docker.calls = nil
	if err := e.install(func(o *Options) { o.TLS = "internal" }); err != nil {
		t.Fatalf("to internal: %v\n%s", err, e.log)
	}
	if got := newRootWrites(e); len(got) != 1 {
		t.Fatalf("%d new roots", len(got))
	}
	e.docker.calls = nil
	if err := e.install(func(o *Options) { o.TLS = "acme" }); err != nil {
		t.Fatalf("to acme: %v\n%s", err, e.log)
	}
	if err := os.WriteFile(filepath.Join(e.dir, FrontCANew), []byte("left by a run that failed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.install(nil); err != nil {
		t.Fatalf("re-run: %v\n%s", err, e.log)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCANew)); !errors.Is(err, os.ErrNotExist) || len(newRootWrites(e)) != 0 {
		t.Errorf("outside the internal mode the record stayed, or was placed: %v", err)
	}
}

func TestALoopbackInstallMakesNoRoot(t *testing.T) {
	t.Parallel()
	e := frontCAEnv(t, nil)
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCANew)); !errors.Is(err, os.ErrNotExist) || len(newRootWrites(e)) != 0 {
		t.Errorf("a loopback install made a local root: %v", err)
	}
}

// A record left for a release that no longer has a front is dropped, never placed through a
// front service the stack does not have.
func TestANewRootRecordWithoutAFrontIsDropped(t *testing.T) {
	t.Parallel()
	e := frontCAEnv(t, nil)
	if err := e.install(func(o *Options) { o.TLS = "internal" }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if err := os.WriteFile(filepath.Join(e.dir, FrontCANew), []byte("left by a run that failed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := e.installer(nil)
	in.R.Spec.Front = spec.Front{}
	e.docker.calls = nil
	if err := in.loadFrontCA(context.Background(), e.readEnv()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(e.dir, FrontCANew)); !errors.Is(err, os.ErrNotExist) || len(e.docker.calls) != 0 {
		t.Errorf("record %v, %d docker calls", err, len(e.docker.calls))
	}
}

// spkiID is the first 4 bytes of the SHA-256 of c's raw SubjectPublicKeyInfo, in upper hex, as
// `openssl x509 -pubkey -noout | openssl pkey -pubin -outform DER | sha256sum` gives it.
func spkiID(t *testing.T, c *x509.Certificate) string {
	t.Helper()
	sum := sha256.Sum256(c.RawSubjectPublicKeyInfo)
	return fmt.Sprintf("%X", sum[:4])
}
