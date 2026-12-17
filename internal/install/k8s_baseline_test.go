package install

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// publishAt puts version (revision 1) in the kubeEnv's registry at schema baseline b, tagged as
// `runs` records it, with its installer image carrying the spec that declares the baseline.
func (e *kubeEnv) publishAt(version string, b int) {
	e.publishWith(version, atBaseline(b))
}

// publishWith is publishAt with the spec mod changes.
func (e *kubeEnv) publishWith(version string, mod func(*spec.Spec)) {
	e.publishExe(version, mod, nil)
}

// publishExe is publishWith with exe changing the installer's file before it is pushed.
func (e *kubeEnv) publishExe(version string, mod func(*spec.Spec), change func(path string)) {
	t := e.t
	r, exe := testInstallerOf(t, version, 1, func(s *spec.Spec) {
		e.spec(s)
		mod(s)
	}, func(m *release.Manifest) {
		m.Artifacts.Chart = &release.Chart{Repository: "charts/notes-stable", Version: "0.1.0", Digest: e.digest}
	})
	if change != nil {
		change(exe)
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	p := &pubEnv{env: &env{t: t}, prefix: e.prefix}
	m := *r.Manifest
	m.Artifacts.Installer = p.pushInstaller("notes-stow", raw)
	p.putRelease(m.Tag, &m)
}

// baselineKube runs 1.0.0 at schema baseline from, with this installer carrying 2.0.0 at to.
func baselineKube(t *testing.T, from, to int) *kubeEnv {
	t.Helper()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.publishAt("1.0.0", from)
	e.runs("1.0.0", 1)
	e.release = e.at("2.0.0", 1, atBaseline(to))
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p"}, ours)
	e.f.manifest = resetManifest
	e.f.claims = []string{"data-notes-postgres-0"}
	return e
}

func TestK8sUpgradeAcrossASchemaBaselineIsRefused(t *testing.T) {
	t.Parallel()
	e := baselineKube(t, 1, 2)
	err := e.installer(nil).K8sUpgrade(context.Background())
	if err == nil || !strings.Contains(err.Error(), "notes 2.0.0 starts schema baseline 2, and release notes in notes runs notes 1.0.0, at baseline 1") ||
		!strings.Contains(err.Error(), "`notes-stow k8s reset-db --namespace notes --release notes --new-baseline` wipes it") {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if len(e.f.applied) != 0 || len(e.f.ran("helm upgrade")) != 0 {
		t.Error("changed the cluster")
	}
	// Positive control: the same baseline upgrades.
	e = baselineKube(t, 2, 2)
	if err := e.installer(nil).K8sUpgrade(context.Background()); err != nil {
		t.Fatalf("same baseline: %v\n%s", err, e.log)
	}
	if len(e.f.ran("helm upgrade")) != 1 {
		t.Errorf("same baseline did not upgrade")
	}
}

// An upgrade reads the payload of the running release's installer once: its check that it
// carries the release, and what the upgrade learns of that release, share it.
func TestK8sUpgradeReadsTheRunningInstallerOnce(t *testing.T) {
	e := baselineKube(t, 2, 2)
	var mu sync.Mutex
	n := 0
	t.Cleanup(func() { readPayload = payload.Read })
	readPayload = func(p string) (payload.Files, error) {
		mu.Lock()
		n++
		mu.Unlock()
		return payload.Read(p)
	}
	if err := e.installer(nil).K8sUpgrade(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if n != 1 {
		t.Errorf("the payload read %d times", n)
	}
}

// A baseline that cannot be told (the running release's manifest is not in the registry) is
// logged and not checked, as on Docker.
func TestK8sUpgradeWithAnUnknownBaselineIsNotRefused(t *testing.T) {
	t.Parallel()
	e := baselineKube(t, 1, 2)
	e.runs("1.0.1", 1) // never published
	if err := e.installer(nil).K8sUpgrade(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if !strings.Contains(e.log.String(), "the schema baseline of notes 1.0.1 is not known") {
		t.Errorf("log %s", e.log)
	}
}

func TestK8sResetCrossesASchemaBaselineOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	yes := func(o *Options) { o.Yes = true }
	e := baselineKube(t, 1, 2)
	if err := e.reset(yes); !isRefused(err) || !strings.Contains(err.Error(), "at schema baseline 1, and this installer carries 2.0.0 (revision 1), at baseline 2: `notes-stow k8s reset-db --namespace notes --release notes --new-baseline` wipes it and installs 2.0.0") {
		t.Fatalf("without the flag: %v", err)
	}
	if n := len(e.f.ran("helm uninstall")); n != 0 {
		t.Fatalf("%d uninstalls without the flag", n)
	}
	// The dry run names the release it installs instead.
	if err := e.reset(func(o *Options) { o.NewBaseline, o.DryRun = true, true }); err != nil ||
		!strings.Contains(e.out.String(), "then install notes 2.0.0, at the new schema baseline, with the same values") {
		t.Fatalf("dry run: %v %s", err, e.out)
	}
	e.out.Reset()
	if err := e.reset(func(o *Options) { o.Yes, o.NewBaseline = true, true }); err != nil {
		t.Fatalf("with the flag: %v\n%s", err, e.log)
	}
	if len(e.f.ran("helm uninstall")) != 1 || len(e.f.ran("helm upgrade")) != 1 || string(e.f.chart) != string(e.chart) {
		t.Errorf("uninstalls %d, installs %d", len(e.f.ran("helm uninstall")), len(e.f.ran("helm upgrade")))
	}
	if !strings.Contains(e.out.String(), "runs notes 2.0.0 (revision 1), as first installed") {
		t.Errorf("out %s", e.out)
	}
}

func TestK8sResetNewBaselineRefusals(t *testing.T) {
	t.Parallel()
	flag := func(o *Options) { o.Yes, o.NewBaseline = true, true }
	// Another release at the same baseline: an upgrade moves it, the flag wipes nothing.
	e := baselineKube(t, 2, 2)
	if err := e.reset(flag); err == nil || !strings.Contains(err.Error(), "--new-baseline only crosses a baseline; `notes-stow k8s upgrade --namespace notes --release notes` moves it") {
		t.Errorf("same baseline: %v", err)
	}
	// The release this installer carries: the flag has nothing to install instead.
	e = baselineKube(t, 1, 2)
	e.publishAt("2.0.0", 2)
	e.runs("2.0.0", 1)
	if err := e.reset(flag); err == nil || !strings.Contains(err.Error(), "already runs notes 2.0.0 (revision 1): --new-baseline installs another release") {
		t.Errorf("same release: %v", err)
	}
	// Another release whose baseline cannot be told: refused, never wiped on a guess.
	e = baselineKube(t, 1, 2)
	e.runs("1.0.1", 1)
	if err := e.reset(flag); err == nil || !strings.Contains(err.Error(), "the schema baseline of notes 1.0.1, which release notes in notes runs, cannot be told") {
		t.Errorf("unknown baseline: %v", err)
	}
	// A running release signed by no key this installer trusts reads as not known: refused too.
	e = baselineKube(t, 1, 2)
	e.release.Keys = map[string][]byte{"release.pub": testutil.NewKeySigner(t).PEM}
	if err := e.reset(flag); err == nil || !strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("unsigned: %v", err)
	}
	if n := len(e.f.ran("helm uninstall")); n != 0 {
		t.Errorf("%d uninstalls", n)
	}
}

// The new release's Secrets are written before the wipe: a secret it adds reaches the cluster.
func TestK8sResetAcrossABaselineWritesWhatTheNewReleaseAdds(t *testing.T) {
	t.Parallel()
	e := baselineKube(t, 1, 2)
	e.release = e.at("2.0.0", 1, func(s *spec.Spec) {
		atBaseline(2)(s)
		s.Secrets = append(s.Secrets, spec.Secret{Key: "NEW_KEY", Gen: "hex16"})
	})
	if err := e.reset(func(o *Options) { o.NewBaseline, o.DryRun = true, true }); err != nil ||
		!strings.HasPrefix(e.out.String(), "a run would write the secrets and inputs notes 2.0.0 adds (NEW_KEY), uninstall release notes") {
		t.Fatalf("dry run: %v %s", err, e.out)
	}
	if err := e.reset(func(o *Options) { o.Yes, o.NewBaseline = true, true }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if got := e.secretData("notes-stowage"); len(got["NEW_KEY"]) != 32 || got["SESSION_SECRET"] != "s" {
		t.Errorf("secret %v", got)
	}
	// Written before the uninstall, so a failure after it never leaves the key missing.
	var applied, uninstalled int
	for i, c := range e.f.calls {
		s := strings.Join(c, " ")
		if strings.HasPrefix(s, "kubectl apply") && applied == 0 {
			applied = i + 1
		}
		if strings.HasPrefix(s, "helm uninstall") {
			uninstalled = i + 1
		}
	}
	if applied == 0 || uninstalled == 0 || applied > uninstalled {
		t.Errorf("apply %d, uninstall %d", applied, uninstalled)
	}
}

// A refusal across a baseline names no --given, which reset-db does not take.
func TestK8sResetAcrossABaselineRefusalsNameNoGiven(t *testing.T) {
	t.Parallel()
	declares := func(s *spec.Spec) {
		atBaseline(2)(s)
		s.Inputs = append(s.Inputs, spec.Input{Key: "CA", Prompt: "CA", Type: spec.InputFile, Optional: true})
	}
	for name, c := range map[string]struct {
		stored map[string]string
		set    map[string]string
		want   string
	}{
		"a value it keeps": {map[string]string{"ADMIN_EMAIL": "a@example.org"}, map[string]string{"ADMIN_EMAIL": "b@example.org"}, "recorded at the install"},
		"unreadable":       {map[string]string{"CA": "text"}, nil, "declares it as"},
	} {
		e := baselineKube(t, 1, 2)
		e.release = e.at("2.0.0", 1, declares)
		c.stored["SESSION_SECRET"], c.stored["POSTGRES_PASSWORD"] = "s", "p"
		e.stored(c.stored, ours)
		err := e.reset(func(o *Options) { o.Yes, o.NewBaseline, o.Set = true, true, c.set })
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "--given") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A release across a baseline that adds a file input writes the files Secret, and the install after
// the wipe names it: the values read back from the release do not.
func TestK8sResetAcrossABaselineNamesTheFilesSecret(t *testing.T) {
	t.Parallel()
	e := baselineKube(t, 1, 2)
	e.release = e.at("2.0.0", 1, func(s *spec.Spec) {
		atBaseline(2)(s)
		s.Inputs = append(s.Inputs, spec.Input{Key: "CA", Prompt: "CA", Type: spec.InputFile, Optional: true})
	})
	set := map[string]string{"CA": encodeFileInput([]byte("the file"))}
	if err := e.reset(func(o *Options) { o.Yes, o.NewBaseline, o.Set = true, true, set }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if got := e.secretData("notes-stowage-files")["CA"]; got != "the file" {
		t.Errorf("files %v", e.secretData("notes-stowage-files"))
	}
	if n := len(e.f.given); n == 0 || !strings.Contains(e.f.given[n-1], "files: notes-stowage-files\n") {
		t.Errorf("values %q", e.f.given)
	}
}

// An upgrade to a release that no longer declares an input drops its value from the release's
// Secret, saying so; a key the old hook declared it returns, and the new one does not, leaves the
// outputs Secret.
func TestK8sUpgradeDropsWhatTheReleaseRemoved(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.publishWith("1.0.0", func(s *spec.Spec) {
		atBaseline(1)(s)
		s.Inputs = append(s.Inputs, spec.Input{Key: "OLD_KNOB", Prompt: "old"})
		s.Hooks.Provision.Config["returns"] = []any{"OLD_KEY"}
	})
	e.runs("1.0.0", 1)
	e.release = e.at("2.0.0", 1, atBaseline(1))
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p", "OLD_KNOB": "x"}, ours)
	if err := e.installer(nil).K8sUpgrade(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if d := e.secretData("notes-stowage"); d["OLD_KNOB"] != "" || d["ADMIN_EMAIL"] != "a@example.org" {
		t.Errorf("Secret %v", d)
	}
	if !strings.Contains(e.log.String(), "input OLD_KNOB is not in notes 2.0.0: dropped") {
		t.Errorf("log %s", e.log)
	}
	if r := removedBy(mustRelease(t, e, "1.0.0"), e.release); strings.Join(r.returns, ",") != "OLD_KEY" || strings.Join(r.inputs, ",") != "OLD_KNOB" {
		t.Errorf("removed %+v", r)
	}
}

// mustRelease is version's release as publishAt made it, read back from its installer.
func mustRelease(t *testing.T, e *kubeEnv, version string) *Release {
	t.Helper()
	cur := &deployed{Registry: e.prefix}
	cur.Release.Name, cur.Release.Version, cur.Release.Revision, cur.Release.Tag = "notes", version, 1, version
	r, err := e.installer(nil).k8sRunning(context.Background(), cur, e.prefix)
	if err != nil {
		t.Fatal(err)
	}
	if r.Release == nil {
		t.Fatal(r.foreign())
	}
	return r.Release
}

// The running release another Stowage built (its spec refused whole: a field this one dropped)
// still tells its baseline: --new-baseline crosses it, and an upgrade across it is refused.
func TestK8sAnotherStowagesReleaseTellsItsBaseline(t *testing.T) {
	t.Parallel()
	foreign := func(e *kubeEnv) {
		e.publishExe("1.0.0", atBaseline(1), func(exe string) { droppedField(e.t, exe) })
	}
	e := baselineKube(t, 1, 2)
	foreign(e)
	if err := e.installer(nil).K8sUpgrade(context.Background()); err == nil || !strings.Contains(err.Error(), "at baseline 1") {
		t.Fatalf("upgrade: %v\n%s", err, e.log)
	}
	if !strings.Contains(e.log.String(), `unknown field "Retired"`) {
		t.Errorf("why its inputs are kept is not said: %s", e.log)
	}
	e = baselineKube(t, 1, 2)
	foreign(e)
	if err := e.reset(func(o *Options) { o.Yes, o.NewBaseline = true, true }); err != nil {
		t.Fatalf("--new-baseline: %v\n%s", err, e.log)
	}
	if len(e.f.ran("helm uninstall")) != 1 || len(e.f.ran("helm upgrade")) != 1 {
		t.Errorf("uninstalls %d, installs %d", len(e.f.ran("helm uninstall")), len(e.f.ran("helm upgrade")))
	}
}

// droppedField gives the spec in the installer at exe a field this Stowage does not know, its
// manifest unchanged (the release's in the registry is that one).
func droppedField(t *testing.T, exe string) {
	t.Helper()
	files, err := payload.Read(exe)
	if err != nil {
		t.Fatal(err)
	}
	files[payload.Spec] = append([]byte(`{"Retired":1,`), files[payload.Spec][1:]...)
	var buf bytes.Buffer
	if err := payload.Write(&buf, strings.NewReader("exe"), files); err != nil {
		t.Fatal(err)
	}
	if err := testutil.WriteExecutable(exe, buf.Bytes()); err != nil {
		t.Fatal(err)
	}
}
