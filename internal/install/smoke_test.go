//go:build dockersmoke

// A real Docker run of the installer: a throwaway registry, a one-service stack, the front, and a
// request through it. Run with `make smoke-install` (needs Docker).
package install

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"github.com/norvexlabs/stowage/internal/testutil"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/front"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/project"
	publisher "github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
)

const (
	smokeRegistry = "ghcr.io/project-zot/zot-linux-amd64:v2.1.22@sha256:46f688dc26315a35a247e1784368829e66a67bf91de94c7d8d1645044fac1d5b"
	smokeImage    = "busybox:1.37@sha256:a7dbc319b1438115a207e11930dc4bb3e643dcb3ec0bdd694bb36cd8fad289ec"
)

func sh(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command(args[0], args[1:]...).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// smokeRun records a run as test/lib.sh does, for test/sweep.sh to judge what it names: a random id
// (r and 8 hex digits) and the directory stowage-e2e.<run> in the user's cache, holding the PID
// namespace and the PID of this process, and the run's work directory, work, where its installs
// live: a run killed before its cleanups leaves them there, and the sweep, finding its PID dead,
// removes the directory, then the stacks whose install directory is gone. Removed when the test
// ends. It returns the run and its work directory.
func smokeRun(t *testing.T) (string, string) {
	t.Helper()
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	ns, err := os.Readlink("/proc/self/ns/pid")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	for {
		b := make([]byte, 4)
		_, _ = rand.Read(b)
		run := "r" + hex.EncodeToString(b)
		d := filepath.Join(cache, "stowage-e2e."+run)
		if err := os.Mkdir(d, 0o700); os.IsExist(err) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		// The work directory before the PID files: one that does not go keeps the run judged by its PID.
		t.Cleanup(func() {
			for _, p := range []string{filepath.Join(d, "work"), d} {
				if err := os.RemoveAll(p); err != nil {
					t.Errorf("the run's directory is left: %v", err)
					return
				}
			}
		})
		// The namespace before the PID: a directory without a PID is one being made, live.
		if err := os.WriteFile(filepath.Join(d, ".pidns"), []byte(ns+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, ".pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		work := filepath.Join(d, "work")
		if err := os.Mkdir(work, 0o700); err != nil {
			t.Fatal(err)
		}
		return run, work
	}
}

// removeRegistryImages removes every image the engine holds from the registry at reg, by each of
// its references there (a tag, or a digest it was pulled by): the image goes with its last one,
// and the host's own references to the same image stay.
func removeRegistryImages(t *testing.T, reg string) {
	ids, err := exec.Command("docker", "images", "--quiet", "--no-trunc").Output()
	if err != nil {
		t.Logf("the registry's images are left: docker images: %v", err)
		return
	}
	uniq := slices.Compact(slices.Sorted(slices.Values(strings.Fields(string(ids)))))
	if len(uniq) == 0 {
		return
	}
	out, err := exec.Command("docker", append([]string{"image", "inspect", "--format", "{{range .RepoTags}}{{println .}}{{end}}{{range .RepoDigests}}{{println .}}{{end}}"}, uniq...)...).Output()
	if err != nil && len(out) == 0 { // an image removed since the listing fails the inspect: the others are read
		t.Logf("the registry's images are left: docker image inspect: %v", err)
		return
	}
	var refs []string
	for _, ref := range strings.Fields(string(out)) {
		if strings.HasPrefix(ref, reg+"/") && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return
	}
	if out, err := exec.Command("docker", append([]string{"rmi"}, refs...)...).CombinedOutput(); err != nil {
		t.Logf("the registry's images: docker rmi: %v: %s", err, out)
	}
}

// publishedPort is the host port Docker published a container's port on.
func publishedPort(t *testing.T, container string, port int) int {
	t.Helper()
	out := sh(t, "docker", "port", container, fmt.Sprintf("%d/tcp", port))
	_, p, err := net.SplitHostPort(strings.SplitN(out, "\n", 2)[0])
	n, perr := strconv.Atoi(p)
	if err != nil || perr != nil {
		t.Fatalf("%s publishes no port for %d: %q", container, port, out)
	}
	return n
}

func TestSmokeInstallServesThroughTheFront(t *testing.T) {
	run, work := smokeRun(t)
	_ = os.MkdirAll(filepath.Join(work, "zot"), 0o755)
	_ = os.WriteFile(filepath.Join(work, "zot/config.json"), []byte(`{"storage":{"rootDirectory":"/etc/zot/data"},"http":{"address":"0.0.0.0","port":"5000"},"log":{"level":"warn"}}`), 0o644)
	// Named by the run, as test/lib.sh names its registries; published on a port Docker picks and
	// binds at once.
	cname := "stowage-e2e-zot-" + run
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", cname).Run() })
	sh(t, "docker", "run", "-d", "--name", cname, "--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), "-p", "127.0.0.1::5000", "-v", filepath.Join(work, "zot")+":/etc/zot", smokeRegistry, "serve", "/etc/zot/config.json")
	reg := fmt.Sprintf("127.0.0.1:%d", publishedPort(t, cname, 5000))
	// Run after the stacks' own cleanups, which free the images they used.
	t.Cleanup(func() { removeRegistryImages(t, reg) })
	for i := 0; i < 50; i++ {
		if r, err := http.Get("http://" + reg + "/v2/"); err == nil {
			r.Body.Close()
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	sh(t, "docker", "pull", "-q", smokeImage)
	repo := reg + "/smoke/notes-web"
	sh(t, "docker", "tag", smokeImage, repo+":1")
	sh(t, "docker", "push", "-q", repo+":1")
	ref, _ := name.ParseReference(repo + ":1")
	desc, err := remote.Head(ref)
	if err != nil {
		t.Fatal(err)
	}
	// The front, built from its recipe by ship's builder, published next to the project's images.
	frontRepo := reg + "/smoke/notes-" + front.Key
	b := &publisher.DockerBuilder{WorkDir: filepath.Join(work, "build"), Stderr: os.Stderr}
	fimg, cleanup, err := b.Build(context.Background(), &project.Project{Spec: &spec.Spec{Name: "notes"}},
		publisher.BuildRequest{Image: front.Key, Inputs: "sha256:smoke" + run, Recipe: front.Dockerfile})
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		t.Fatal(err)
	}
	fref, _ := name.ParseReference(frontRepo + ":1")
	if err := remote.Write(fref, fimg); err != nil {
		t.Fatal(err)
	}
	fdesc, err := remote.Head(fref)
	if err != nil {
		t.Fatal(err)
	}

	appPort := freePort(t)
	s := &spec.Spec{Name: "notes",
		Registry: spec.Registry{Prefix: reg + "/smoke", Pull: spec.Provider{Name: "none"}},
		Images:   map[string]spec.Image{"web": {Ref: smokeImage}},
		Front: spec.Front{Portal: "app", TLSModes: []string{"byo", "internal", "none"}, LoopbackPorts: map[string]int{"app": appPort},
			Routes:    []spec.Route{{Name: "app", DomainInput: "APP_DOMAIN", Upstream: "web:8080", StripHeaders: []string{"X-Auth-Request-*", "X-Tenant"}}},
			PublishCA: &spec.PublishCA{Volume: "ca"}},
		// The hook mints a token once (it comes back on the next run), reads a recorded value,
		// reaches the stack on its network and reports its capabilities.
		Hooks: spec.Hooks{Provision: &spec.Provider{Name: "container", Config: map[string]any{
			"image": "web", "outputs": "credentials.txt", "env": []any{}, // it reads only what it returned and the URL
			"cmd": []any{"sh", "-c", `echo provisioning >&2
echo "TOKEN=${TOKEN:-$(head -c 8 /dev/urandom | od -An -tx1 | tr -d ' \n')}"
echo "SEEN_URL=$STOWAGE_URL_APP"
echo "PAGE=$(wget -qO- http://web:8080/)"
awk '/^CapEff/{print "CAPS="$2}' /proc/self/status`},
		}}},
		// The "database" is busybox with a pg_dump; the schema command reads the migration number
		// and the rollback barriers the web service publishes.
		Database: &spec.Database{Engine: "postgres", Service: "postgres", Name: "notes", Roles: spec.Roles{Migrate: "notes", App: "notes"},
			SchemaCompat: spec.Provider{Name: "command", Config: map[string]any{"image": "web", "cmd": []any{"sh", "-c", `req=$(cat)
case "$req" in
*schema.current*) echo "{\"version\": \"$(wget -qO- http://web:8080/schema)\"}" ;;
*schema.barrier_after*) echo "{\"barriers\": [$(wget -qO- http://web:8080/barriers)]}" ;;
*schema.reads_newer*) echo '{"reads_newer": true}' ;;
*) exit 2 ;;
esac`}, "env": []any{}}}},
	}
	// release v is at migration v; barriers is the JSON list of rollback barriers it carries.
	build := func(v int, barriers string) (*Release, string) {
		version := fmt.Sprintf("%d.0.0", v)
		m := &release.Manifest{SchemaVersion: release.SchemaVersion, Name: "notes", ShortName: "notes", ProjectVersion: version, Revision: 1, ReleaseSeq: v, Channel: "stable", Tag: version,
			Date: time.Now(), Inputs: "sha256:in", Scheme: release.Scheme{Provider: "semver"},
			Artifacts: release.Artifacts{ // pulled by digest: the IDs are not read
				Images:    map[string]string{"web": desc.Digest.String(), front.Key: fdesc.Digest.String()},
				Manifests: map[string]string{"web": desc.Digest.String(), front.Key: fdesc.Digest.String()},
				Configs:   map[string]string{"web": desc.Digest.String(), front.Key: fdesc.Digest.String()}}}
		compose := fmt.Sprintf(`services:
  web:
    image: ${STOWAGE_IMAGE_WEB}
    command: ["sh", "-c", "mkdir -p /www && echo \"url=$$PUBLIC_URL v=%d\" > /www/index.html && echo %d > /www/schema && echo '%s' > /www/barriers && exec httpd -f -p 8080 -h /www"]
    environment:
      PUBLIC_URL: ${STOWAGE_URL_APP}
    volumes:
      - ca:/ca:ro
  postgres:
    image: ${STOWAGE_IMAGE_WEB}
    command: ["sh", "-c", "mkdir -p /usr/local/bin && printf '#!/bin/sh\\necho \"-- dump of $$3\"\\n' > /usr/local/bin/pg_dump && chmod +x /usr/local/bin/pg_dump && exec sleep 86400"]
volumes:
  ca: {}
`, v, v, strings.ReplaceAll(barriers, `"`, `\"`))
		r := &Release{Manifest: m, Spec: s, Compose: []byte(compose)}
		man, err := m.Encode()
		if err != nil {
			t.Fatal(err)
		}
		specJSON, _ := json.Marshal(s)
		var buf bytes.Buffer
		if err := payload.Write(&buf, strings.NewReader("exe"), payload.Files{payload.Release: man, payload.Spec: specJSON, payload.Compose: []byte(compose)}); err != nil {
			t.Fatal(err)
		}
		exe := filepath.Join(work, "notes-stow-"+version)
		if err := testutil.WriteExecutable(exe, buf.Bytes()); err != nil {
			t.Fatal(err)
		}
		return r, exe
	}
	r, self := build(1, "")
	smokeCloudflareCaddyfile(t, work, frontRepo+"@"+fdesc.Digest.String(), s.Front)

	dir := filepath.Join(work, "stowage-smoke-notes")
	var out, log bytes.Buffer
	in := &Installer{R: r, O: Options{Dir: dir, Out: &out, Log: &log, Docker: ExecTool{Bin: "docker"}, Self: self}}
	downAtEnd(t, in)
	if err := in.Install(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", appPort))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	want := fmt.Sprintf("url=http://localhost:%d v=1", appPort)
	if resp.StatusCode != 200 || strings.TrimSpace(string(body)) != want {
		t.Fatalf("GET through the front: %d %q, want %q\n%s", resp.StatusCode, body, want, log.String())
	}
	// The front runs confined: its own user, every capability dropped, no privilege gain, a read-only
	// root — and running, so its binary carries no file capability the kernel would refuse it.
	fenv, err := ReadEnvFile(filepath.Join(dir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	project, ok := fenv.Get("COMPOSE_PROJECT_NAME")
	if !ok || project == "" {
		t.Fatal("no compose project recorded")
	}
	conf, err := exec.Command("docker", "inspect", "--format", "{{.Config.User}} {{.HostConfig.CapDrop}} {{.HostConfig.SecurityOpt}} {{.HostConfig.ReadonlyRootfs}} {{.State.Running}}", project+"-"+FrontService+"-1").Output()
	if err != nil || strings.TrimSpace(string(conf)) != fmt.Sprintf("%d:%d [ALL] [no-new-privileges:true] true true", FrontUID, FrontUID) {
		t.Fatalf("the front's confinement: %q %v", conf, err)
	}

	outs, err := ReadEnvFile(filepath.Join(dir, ProvisionEnv))
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	token := get(outs, "TOKEN")
	if len(token) != 16 || get(outs, "SEEN_URL") != fmt.Sprintf("http://localhost:%d", appPort) ||
		get(outs, "PAGE") != "url="+get(outs, "SEEN_URL")+" v=1" || get(outs, "CAPS") != "0000000000000000" {
		t.Fatalf("hook outputs: %v %q %q %q %q\n%s", outs.Keys(), token, get(outs, "SEEN_URL"), get(outs, "PAGE"), get(outs, "CAPS"), log.String())
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "credentials.txt")); err != nil || !strings.Contains(string(raw), "TOKEN="+token+"\n") {
		t.Fatalf("credentials.txt: %q %v", raw, err)
	}

	// A re-run brings the same stack up again, with nothing re-decided, and provisions again:
	// the hook gets its token back.
	if err := in.Install(context.Background()); err != nil {
		t.Fatalf("re-run: %v\n%s", err, log.String())
	}
	if outs, _ := ReadEnvFile(filepath.Join(dir, ProvisionEnv)); get(outs, "TOKEN") != token {
		t.Fatalf("the re-run minted another token: %q, was %q", get(outs, "TOKEN"), token)
	}
	// A re-run given another port moves the front there, and the URL the stack reads with it; the
	// next moves it back.
	for _, port := range []int{freePort(t), appPort} {
		in.O.Ports = map[string]int{"app": port}
		if err := in.Install(context.Background()); err != nil {
			t.Fatalf("re-run --ports app=%d: %v\n%s", port, err, log.String())
		}
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
		if err != nil {
			t.Fatalf("after --ports app=%d: %v\n%s", port, err, log.String())
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if want := fmt.Sprintf("url=http://localhost:%d v=1", port); strings.TrimSpace(string(body)) != want {
			t.Fatalf("after --ports app=%d: %q, want %q", port, body, want)
		}
	}
	in.O.Ports = nil
	// Another install, in loopback mode on the IPv6 loopback address: compose takes the bare
	// address in the port, the stack its bracketed URL.
	dir6 := filepath.Join(work, "stowage-smoke-notes-v6")
	port6 := freePort(t)
	// With --ipv6: the stack's network has IPv6, and the front an IPv6 address on it.
	ipv6 := true
	in6 := &Installer{R: r, O: Options{Dir: dir6, Out: io.Discard, Log: &log, Docker: ExecTool{Bin: "docker"}, Self: self, Address: "::1", Ports: map[string]int{"app": port6}, IPv6: &ipv6}}
	downAtEnd(t, in6)
	if err := in6.Install(context.Background()); err != nil {
		t.Fatalf("install on ::1: %v\n%s", err, log.String())
	}
	if resp, err := http.Get(fmt.Sprintf("http://[::1]:%d/", port6)); err != nil {
		t.Fatalf("GET on ::1: %v", err)
	} else {
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if want := fmt.Sprintf("url=http://[::1]:%d v=1", port6); strings.TrimSpace(string(body)) != want {
			t.Fatalf("GET on ::1: %q, want %q", body, want)
		}
	}
	env6, _ := ReadEnvFile(filepath.Join(dir6, ".env"))
	project6, _ := env6.Get("COMPOSE_PROJECT_NAME")
	net6, err := exec.Command("docker", "network", "inspect", "--format", "{{.EnableIPv6}}", project6+"_default").Output()
	if err != nil || strings.TrimSpace(string(net6)) != "true" {
		t.Fatalf("the stack's network: IPv6 %q %v", net6, err)
	}
	front6, err := exec.Command("docker", "inspect", "--format", "{{range .NetworkSettings.Networks}}{{.GlobalIPv6Address}}{{end}}", project6+"-"+FrontService+"-1").Output()
	if err != nil || !strings.Contains(string(front6), ":") {
		t.Fatalf("the front's IPv6 address: %q %v", front6, err)
	}
	if _, err := in6.Compose(context.Background(), env6, io.Discard, "down", "--volumes"); err != nil {
		t.Fatalf("down on ::1: %v", err)
	}
	out.Reset()
	if err := in.Status(context.Background()); err != nil || !strings.Contains(out.String(), "stowage-front") {
		t.Fatalf("status: %v\n%s", err, out.String())
	}

	// Upgrade to 2 (migration 2), go back to 1: the database moved, no barrier, and 1 reads newer.
	page := func() string {
		t.Helper()
		resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", appPort))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return strings.TrimSpace(string(b))
	}
	// child runs an installer a run starts (a rollback's re-run of the kept one) in this process,
	// as its file's release: the installers here are payloads without a program.
	var child func(context.Context, string, []string) error
	child = func(ctx context.Context, exe string, args []string) error {
		files, err := payload.Read(exe)
		if err != nil {
			return err
		}
		r, err := Load(files)
		if err != nil {
			return err
		}
		in := &Installer{R: r, O: Options{Out: &out, Log: &log, Docker: ExecTool{Bin: "docker"}, Self: exe, Exec: child}}
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "--dir":
				i++
				in.O.Dir = args[i]
			case "--no-input":
			case "--no-provision":
				in.O.NoProvision = true
			case "--offline":
				in.O.Offline = true
			default:
				return fmt.Errorf("no flag %s", args[i])
			}
		}
		return in.Install(ctx)
	}
	// step runs the installer of version, which carries barriers, then the stack serves serves.
	step := func(what string, version int, barriers string, run func(*Installer) error, serves int) error {
		t.Helper()
		r, self := build(version, barriers)
		in := &Installer{R: r, O: Options{Dir: dir, Out: &out, Log: &log, Docker: ExecTool{Bin: "docker"}, Self: self, Exec: child}}
		err := run(in)
		if want := fmt.Sprintf("v=%d", serves); !strings.HasSuffix(page(), want) {
			t.Fatalf("%s (%v): serves %q, want %s\n%s", what, err, page(), want, log.String())
		}
		return err
	}
	upgrade := func(in *Installer) error { return in.Upgrade(context.Background()) }
	rollback := func(in *Installer) error { return in.Rollback(context.Background()) }
	if err := step("upgrade to 2", 2, "", upgrade, 2); err != nil {
		t.Fatalf("upgrade to 2: %v\n%s", err, log.String())
	}
	snaps, _ := filepath.Glob(filepath.Join(dir, SnapshotsDir, "*.sql.gz"))
	if len(snaps) != 1 {
		t.Fatalf("snapshots: %v", snaps)
	}
	if f, err := os.Open(snaps[0]); err != nil {
		t.Fatal(err)
	} else if zr, err := gzip.NewReader(f); err != nil {
		t.Fatal(err)
	} else if dump, _ := io.ReadAll(zr); strings.TrimSpace(string(dump)) != "-- dump of notes" {
		t.Fatalf("snapshot: %q", dump)
	}
	if outs, _ := ReadEnvFile(filepath.Join(dir, ProvisionEnv)); get(outs, "TOKEN") != token || !strings.HasSuffix(get(outs, "PAGE"), "v=2") {
		t.Fatalf("not provisioned again after the upgrade: %v", outs.Keys())
	}
	if err := step("rollback to 1", 2, "", rollback, 1); err != nil {
		t.Fatalf("rollback to 1: %v\n%s", err, log.String())
	}
	// Upgrade to 3, whose migration 3 is a rollback barrier: going back is refused.
	if err := step("upgrade to 3", 3, `"3 (drop the old table)"`, upgrade, 3); err != nil {
		t.Fatalf("upgrade to 3: %v\n%s", err, log.String())
	}
	err = step("rollback from 3", 3, `"3 (drop the old table)"`, rollback, 3)
	if err == nil || !strings.Contains(err.Error(), "the database carries 3 (drop the old table)") || !strings.Contains(err.Error(), filepath.Join(dir, SnapshotsDir)) {
		t.Fatalf("rollback over a barrier: %v\n%s", err, log.String())
	}

	// Behind TLS, on other ports than 80 and 443: the local CA, then the operator's certificate and
	// its CA. Each one's CA reaches the stack (publish_ca), and serves: what the front presents
	// chains to it. Then the byo install moves to internal, and back.
	ca, cert, key := writeCAChain(t, "notes.smoke.test")
	// served is the certificate the front presents on httpsPort once it chains to the CA the stack
	// reads (the web service's /ca/ca.crt), and that CA.
	served := func(in *Installer, httpsPort int) (*x509.Certificate, []byte) {
		t.Helper()
		env, err := ReadEnvFile(filepath.Join(in.O.Dir, ".env"))
		if err != nil {
			t.Fatal(err)
		}
		c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // checked below against the published CA
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", httpsPort))
			}}}
		var last error
		for i := 0; i < 100; i++ {
			time.Sleep(200 * time.Millisecond)
			// As a user other than root: the services read it.
			pub, err := in.Compose(context.Background(), env, nil, "exec", "-T", "-u", "65534", "web", "cat", "/ca/ca.crt")
			if err != nil {
				last = fmt.Errorf("the stack has no CA: %w", err)
				continue
			}
			resp, err := c.Get(fmt.Sprintf("https://notes.smoke.test:%d/", httpsPort))
			if err != nil {
				last = err
				continue
			}
			resp.Body.Close()
			roots := x509.NewCertPool()
			roots.AppendCertsFromPEM(pub)
			inter := x509.NewCertPool()
			for _, c := range resp.TLS.PeerCertificates[1:] {
				inter.AddCert(c)
			}
			leaf := resp.TLS.PeerCertificates[0]
			if _, last = leaf.Verify(x509.VerifyOptions{DNSName: "notes.smoke.test", Roots: roots, Intermediates: inter}); last == nil {
				return leaf, pub
			}
		}
		t.Fatalf("%s: what the front serves never chained to the published CA: %v\n%s", in.O.Dir, last, log.String())
		return nil, nil
	}
	for _, mode := range []string{"internal", "byo"} {
		dir := filepath.Join(work, "stowage-smoke-notes-"+mode)
		httpPort, httpsPort := freePort(t), freePort(t)
		out.Reset()
		in := &Installer{R: r, O: Options{Dir: dir, Out: &out, Log: &log, Docker: ExecTool{Bin: "docker"}, TLS: mode,
			Domains: map[string]string{"app": "notes.smoke.test"}, HTTPPort: httpPort, HTTPSPort: httpsPort}}
		if mode == "byo" {
			in.O.Cert, in.O.Key, in.O.CA = cert, key, ca
		}
		downAtEnd(t, in)
		if err := in.Install(context.Background()); err != nil {
			t.Fatalf("%s: %v\n%s", mode, err, log.String())
		}
		// The domain resolves to this host's published port; the certificate is not one a client trusts.
		c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // a test CA, checked below by name
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", httpsPort))
			}}}
		var resp *http.Response
		for i := 0; i < 50; i++ { // the local CA issues on the first handshake
			if resp, err = c.Get(fmt.Sprintf("https://notes.smoke.test:%d/", httpsPort)); err == nil {
				break
			}
			time.Sleep(200 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("%s: %v\n%s", mode, err, log.String())
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		want := fmt.Sprintf("url=https://notes.smoke.test:%d v=1", httpsPort)
		if resp.StatusCode != 200 || strings.TrimSpace(string(body)) != want {
			t.Fatalf("%s: GET through the front: %d %q, want %q", mode, resp.StatusCode, body, want)
		}
		if err := resp.TLS.PeerCertificates[0].VerifyHostname("notes.smoke.test"); err != nil {
			t.Errorf("%s: %v", mode, err)
		}
		// Plain HTTP is sent to the HTTPS port the host publishes.
		plain := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, fmt.Sprintf("127.0.0.1:%d", httpPort))
			}}}
		if r, err := plain.Get(fmt.Sprintf("http://notes.smoke.test:%d/x", httpPort)); err != nil {
			t.Errorf("%s: plain HTTP: %v", mode, err)
		} else if r.Body.Close(); r.Header.Get("Location") != fmt.Sprintf("https://notes.smoke.test:%d/x", httpsPort) {
			t.Errorf("%s: plain HTTP: %d to %q", mode, r.StatusCode, r.Header.Get("Location"))
		}
		hsts := resp.Header.Get("Strict-Transport-Security")
		if (mode == "internal") != (hsts == "") {
			t.Errorf("%s: Strict-Transport-Security %q", mode, hsts)
		}
		if raw, _ := os.ReadFile(cert); mode == "byo" && !bytes.Contains(raw, pemBody(resp.TLS.PeerCertificates[0].Raw)) {
			t.Errorf("byo served another certificate than the operator's")
		}
		leaf, pub := served(in, httpsPort)
		if want, _ := os.ReadFile(ca); mode == "byo" && !bytes.Equal(pub, want) {
			t.Errorf("byo published %q, not the --ca given", pub)
		}
		if mode == "internal" {
			// A new install's root is P-384, and signs the leaf itself.
			signedByRoot(t, leaf, pub, true)
			// A machine made again from the secrets export: its front issues from the same root.
			env, err := ReadEnvFile(filepath.Join(dir, ".env"))
			if err != nil {
				t.Fatal(err)
			}
			f, err := in.exportSecrets(context.Background(), env)
			if err != nil || f.FrontCA == nil || !bytes.Equal([]byte(f.FrontCA.Cert), pub) {
				t.Fatalf("the export does not carry the published root: %v\n%s", err, log.String())
			}
			plain, err := yaml.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			again := filepath.Join(work, "stowage-smoke-notes-internal-again")
			httpPort2, httpsPort2 := freePort(t), freePort(t)
			in2 := &Installer{R: r, O: Options{Dir: again, Out: &out, Log: &log, Docker: ExecTool{Bin: "docker"}, TLS: "internal", Secrets: plain,
				Domains: map[string]string{"app": "notes.smoke.test"}, HTTPPort: httpPort2, HTTPSPort: httpsPort2}}
			downAtEnd(t, in2)
			if err := in2.Install(context.Background()); err != nil {
				t.Fatalf("the install made again: %v\n%s", err, log.String())
			}
			leaf2, pub2 := served(in2, httpsPort2)
			if !bytes.Equal(pub2, pub) {
				t.Fatalf("the install made again publishes another root:\n%s\nnot\n%s", pub2, pub)
			}
			signedByRoot(t, leaf2, pub2, true)
			// One made again from a P-256 root (an install's from before): kept, and its leaves
			// issued through Caddy's intermediate as before.
			old := p256Root(t)
			f.FrontCA = old
			if plain, err = yaml.Marshal(f); err != nil {
				t.Fatal(err)
			}
			kept := filepath.Join(work, "stowage-smoke-notes-internal-p256")
			httpPort3, httpsPort3 := freePort(t), freePort(t)
			in3 := &Installer{R: r, O: Options{Dir: kept, Out: &out, Log: &log, Docker: ExecTool{Bin: "docker"}, TLS: "internal", Secrets: plain,
				Domains: map[string]string{"app": "notes.smoke.test"}, HTTPPort: httpPort3, HTTPSPort: httpsPort3}}
			downAtEnd(t, in3)
			if err := in3.Install(context.Background()); err != nil {
				t.Fatalf("the install made again from a P-256 root: %v\n%s", err, log.String())
			}
			leaf3, pub3 := served(in3, httpsPort3)
			if !bytes.Equal(pub3, []byte(old.Cert)) {
				t.Fatalf("the install made again from a P-256 root publishes another:\n%s", pub3)
			}
			signedByRoot(t, leaf3, pub3, false)
			continue
		}
		// The byo install moves to the local CA: its certificate and key go, the local CA's root
		// is published; then back to the operator's certificate.
		in.O.TLS, in.O.Cert, in.O.Key, in.O.CA, in.O.Domains, in.O.HTTPPort, in.O.HTTPSPort = "internal", "", "", "", nil, 0, 0
		if err := in.Install(context.Background()); err != nil {
			t.Fatalf("byo to internal: %v\n%s", err, log.String())
		}
		leaf, pub = served(in, httpsPort)
		raw, _ := os.ReadFile(cert)
		if want, _ := os.ReadFile(ca); bytes.Contains(raw, pemBody(leaf.Raw)) || bytes.Equal(pub, want) {
			t.Errorf("after the move to internal the front still serves the operator's certificate, or the stack reads its CA")
		}
		if _, err := os.Stat(filepath.Join(dir, TLSDir)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("tls/ stayed after the move to internal: %v", err)
		}
		// The move made the install's first local root: P-384.
		signedByRoot(t, leaf, pub, true)
		in.O.TLS, in.O.Cert, in.O.Key, in.O.CA = "byo", cert, key, ca
		if err := in.Install(context.Background()); err != nil {
			t.Fatalf("internal to byo: %v\n%s", err, log.String())
		}
		leaf, pub = served(in, httpsPort)
		if !bytes.Contains(raw, pemBody(leaf.Raw)) {
			t.Errorf("back in byo the front serves another certificate than the operator's")
		}
		if want, _ := os.ReadFile(ca); !bytes.Equal(pub, want) {
			t.Errorf("back in byo the stack reads %q, not the --ca given", pub)
		}
	}
	smokeIPv6Client(t, r, work, &log)
}

// smokeIPv6Client installs the stack behind TLS with an allowlist on its route, and calls the front
// from this host's own IPv6 address: with --ipv6 the front sees that address, so an allowlist
// holding it serves and one without it refuses (403); without --ipv6 the front sees the bridge's
// IPv4 gateway, which the same allowlist refuses. A host with no global IPv6 address skips it.
func smokeIPv6Client(t *testing.T, r *Release, work string, log *bytes.Buffer) {
	t.Helper()
	h6 := hostIPv6()
	if !h6.IsValid() {
		t.Log("this host has no global IPv6 address: the IPv6 client is not checked")
		return
	}
	s := *r.Spec
	s.Front.Routes = slices.Clone(s.Front.Routes)
	s.Front.Routes[0].AllowInput = "ALLOW"
	s.Inputs = append(slices.Clone(s.Inputs), spec.Input{Key: "ALLOW", Optional: true})
	r6 := *r
	r6.Spec = &s
	dir := filepath.Join(work, "stowage-smoke-notes-ipv6-client")
	httpPort, httpsPort := freePort(t), freePort(t)
	in := &Installer{R: &r6, O: Options{Dir: dir, Out: io.Discard, Log: log, Docker: ExecTool{Bin: "docker"}, TLS: "internal",
		Domains: map[string]string{"app": "notes.smoke.test"}, HTTPPort: httpPort, HTTPSPort: httpsPort}}
	downAtEnd(t, in)
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // the local CA: what is checked is the status
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp6", net.JoinHostPort(h6.String(), strconv.Itoa(httpsPort)))
		}}}
	self := netip.PrefixFrom(h6, 128).String()
	on, off := true, false
	for _, c6 := range []struct {
		what  string
		ipv6  *bool
		allow string
		want  int
	}{
		{"--ipv6, the allowlist holds this host", &on, self, 200},
		{"--ipv6, the allowlist holds another network", &on, "2001:db8::/32", 403},
		{"--ipv6=false, the allowlist holds this host", &off, self, 403},
	} {
		in.O.IPv6, in.O.Set = c6.ipv6, map[string]string{"ALLOW": c6.allow}
		if err := in.Install(context.Background()); err != nil {
			t.Fatalf("%s: %v\n%s", c6.what, err, log.String())
		}
		in.O.Domains, in.O.HTTPPort, in.O.HTTPSPort = nil, 0, 0 // a re-run keeps what the install recorded
		var resp *http.Response
		var err error
		// The local CA issues on the first handshake; the upstream may still be starting (5xx).
		for i := 0; i < 50; i++ {
			if resp, err = c.Get(fmt.Sprintf("https://notes.smoke.test:%d/", httpsPort)); err == nil {
				if resp.Body.Close(); resp.StatusCode < 500 {
					break
				}
			}
			time.Sleep(200 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("%s: GET from %s: %v", c6.what, h6, err)
		}
		if resp.StatusCode != c6.want {
			t.Fatalf("%s: GET from %s: %d, want %d", c6.what, h6, resp.StatusCode, c6.want)
		}
	}
}

// hostIPv6 is the global IPv6 address this host sends from (a UDP socket connected to a global
// address: the kernel picks the source, a usable one, and nothing is sent); the zero Addr when it
// has none.
func hostIPv6() netip.Addr {
	c, err := net.Dial("udp6", "[2001:4860:4860::8888]:53")
	if err != nil {
		return netip.Addr{}
	}
	defer c.Close()
	a := c.LocalAddr().(*net.UDPAddr).AddrPort().Addr()
	if !a.IsGlobalUnicast() || a.Is4In6() {
		return netip.Addr{}
	}
	return a
}

// The dns-cloudflare Caddyfile is one the published front loads: its Cloudflare plugin is there and
// takes the token from the environment, in the user-token form longer than a classic token. Issuing would need a real zone.
func smokeCloudflareCaddyfile(t *testing.T, work, frontRef string, f spec.Front) {
	t.Helper()
	dir := filepath.Join(work, "dns-cloudflare")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The route asks an authentication service, serves an allowlist only and requires a client
	// certificate the client CA issued: Caddy takes all three, the CA loaded where the front reads it.
	// Another asks for a login, beside its own allowlist.
	f.Routes = append(slices.Clone(f.Routes), spec.Route{Name: "api", DomainInput: "API_DOMAIN", Upstream: "web:8080"})
	f.Routes[0].ForwardAuth = &spec.ForwardAuth{AddressInput: "AUTH", URIInput: "AUTH_URI", CopyHeaders: []string{"X-Auth-Request-User"}}
	f.Routes[0].AllowInput = "ALLOW"
	f.Routes[0].ClientAuth = true
	f.Routes[1].BasicAuth = &spec.BasicAuth{User: "ops", Secret: "OPS_PASSWORD"}
	f.Routes[1].AllowInput = "ALLOW"
	vals := map[string]string{"AUTH": "http://auth:4180", "AUTH_URI": "/oauth2/auth?rd=x", "ALLOW": "10.0.0.0/8, 192.0.2.7", "OPS_PASSWORD": "secret"}
	logins, err := (&Installer{O: Options{Dir: work}}).logins(f, func(k string) string { return vals[k] }, work)
	if err != nil {
		t.Fatal(err)
	}
	cf := tlsCaddyfile(f, nil, "dns-cloudflare", map[string]string{"app": "notes.smoke.test", "api": "api.smoke.test"}, acmeIssuer{Email: "ops@example.com"}, "443", true, func(k string) string { return vals[k] }, logins)
	if !strings.Contains(cf, "client_auth") || !strings.Contains(cf, "basic_auth {\n\t\t\tops $2a$") {
		t.Fatalf("no client authentication or login in:\n%s", cf)
	}
	ca, _, _ := writeCAChain(t, "client")
	if err := os.Chmod(ca, 0o644); err != nil { // the front reads it as its own user
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte(cf), 0o644); err != nil {
		t.Fatal(err)
	}
	out := sh(t, "docker", "run", "--rm", "-e", "CLOUDFLARE_API_TOKEN=cfut_"+strings.Repeat("x", 60), "-v", dir+":/c:ro", "-v", ca+":"+clientCAPath+":ro", frontRef,
		"caddy", "validate", "--config", "/c/Caddyfile", "--adapter", "caddyfile")
	if !strings.Contains(out, "Valid configuration") {
		t.Fatalf("the dns-cloudflare Caddyfile:\n%s\n%s", cf, out)
	}
}

// pemBody is the base64 text a PEM file carries for der.
func pemBody(der []byte) []byte {
	b := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return bytes.Join(bytes.Split(b, []byte("\n"))[1:3], []byte("\n"))
}

// downAtEnd takes the stack of in's install down when the test ends, its volumes too; a failure
// fails the test, as the stack would outlive it.
func downAtEnd(t *testing.T, in *Installer) {
	t.Helper()
	t.Cleanup(func() {
		env, err := ReadEnvFile(filepath.Join(in.O.Dir, ".env"))
		if errors.Is(err, os.ErrNotExist) {
			return // never installed
		}
		if err == nil {
			var out []byte
			if out, err = in.Compose(context.Background(), env, io.Discard, "down", "--volumes"); err != nil {
				err = fmt.Errorf("%w: %s", err, out)
			}
		}
		if err != nil {
			t.Errorf("the stack in %s is left up: %v", in.O.Dir, err)
		}
	})
}

// signedByRoot checks the published root pub against the leaf the front served: a P-384 root
// signing it itself (direct), or a P-256 root under which Caddy's intermediate signs it.
func signedByRoot(t *testing.T, leaf *x509.Certificate, pub []byte, direct bool) {
	t.Helper()
	b, _ := pem.Decode(pub)
	if b == nil {
		t.Fatalf("the published root is not PEM: %q", pub)
	}
	root, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := root.PublicKey.(*ecdsa.PublicKey)
	if k == nil || (k.Curve == elliptic.P384()) != direct || (leaf.CheckSignatureFrom(root) == nil) != direct {
		t.Errorf("root %q (%T), leaf issued by %q: want the root signing it itself %v", root.Subject.CommonName, root.PublicKey, leaf.Issuer.CommonName, direct)
	}
}

// p256Root is a P-256 local CA root valid ten years, as Caddy makes one.
func p256Root(t *testing.T) *FrontCA {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "Caddy Local Authority - 2026 ECC Root"}, NotBefore: now.Add(-time.Hour),
		NotAfter: now.Add(3652 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, MaxPathLen: 1, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	kd, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	return &FrontCA{Cert: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), Key: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))}
}
