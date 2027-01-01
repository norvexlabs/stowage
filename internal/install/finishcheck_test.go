package install

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"

	"github.com/norvexlabs/stowage/internal/spec"
)

// finishChecking makes SESSION_SECRET a rotated secret with a finish check.
func finishChecking(s *spec.Spec) {
	rotating(s)
	for i := range s.Secrets {
		if s.Secrets[i].Key == "SESSION_SECRET" {
			s.Secrets[i].FinishCheck = &spec.HandoffStep{Image: "api", Cmd: []string{"rotated"}, Env: []string{"SESSION_SECRET"}}
		}
	}
}

func TestAFinishCheckHoldsThePreviousValueOnDocker(t *testing.T) {
	e := newEnv(t)
	finishChecking(e.r.Spec)
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	rotate := func(pass string) error {
		e.docker.calls, e.docker.kitFile = nil, ""
		return e.installer(nil).RotateSecret(context.Background(), "SESSION_SECRET", pass)
	}
	checked := func() bool { return e.docker.kitFile != "" }
	// A pass out of its order, and the two before --finish, ask nothing.
	for _, pass := range []string{RotateStage, RotateFinish, RotateSwap} {
		if err := rotate(pass); (err != nil) != (pass == RotateFinish) || checked() {
			t.Fatalf("%s: %v, checked %v", pass, err, checked())
		}
	}
	again := " secrets rotate SESSION_SECRET --finish --dir " + e.dir
	before := e.file(".env")
	for _, c := range []struct {
		name string
		err  error
		said string
		want string
	}{
		{"needed", exitCode(1), "starting\n\x1b[31m12 values left\x1b[0m\n\n", "SESSION_SECRET_PREVIOUS is kept: its finish_check (exit 1) says it is still needed: 12 values left; `"},
		{"unknown", exitCode(2), "", "SESSION_SECRET_PREVIOUS is kept: its finish_check (exit 2) could not tell whether it is still needed; `"},
	} {
		e.docker.kitErr, e.docker.kitSays = c.err, c.said
		err := rotate(RotateFinish)
		if r, ok := Refusal(err); !ok || !strings.Contains(err.Error(), c.want) || !strings.HasSuffix(r.Fix, again) {
			t.Errorf("%s: %v (%+v), want a refusal holding %q", c.name, err, r, c.want)
		}
		if !checked() || e.file(".env") != before || len(e.docker.ran("--detach")) != 0 {
			t.Errorf("%s: checked %v; the values or the stack changed", c.name, checked())
		}
	}
	// One that did not run to its end is no answer.
	e.docker.kitErr, e.docker.kitSays = errors.New("no such image"), ""
	if err := rotate(RotateFinish); err == nil || !strings.Contains(err.Error(), "SESSION_SECRET_PREVIOUS is kept, as its finish_check did not run to its end: no such image") || e.file(".env") != before {
		t.Errorf("a check that did not run: %v", err)
	}
	// Nor is one whose command was not found, or that was killed.
	for _, code := range []int{125, 127, 137} {
		e.docker.kitErr, e.docker.kitSays = exitCode(code), "exec: no such file\n"
		err := rotate(RotateFinish)
		if want := fmt.Sprintf("did not run to its end: it ended with exit status %d: its command could not be run, or was killed: exec: no such file", code); err == nil || isRefused(err) || !strings.Contains(err.Error(), want) || e.file(".env") != before {
			t.Errorf("exit %d: %v", code, err)
		}
	}
	e.docker.kitErr, e.docker.kitSays = exitCode(124), ""
	if err := rotate(RotateFinish); !isRefused(err) {
		t.Errorf("exit 124: %v", err)
	}
	// Data still to be restored may need the old value, whatever an empty database says.
	e.docker.kitErr = nil
	marker := filepath.Join(e.dir, restoreAwaitedFile)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := rotate(RotateFinish); !isRefused(err) || !strings.Contains(err.Error(), "the install awaits its data") || checked() || e.file(".env") != before {
		t.Errorf("awaiting its data: %v, checked %v", err, checked())
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := rotate(RotateFinish); err != nil || !checked() {
		t.Fatalf("agreed: %v, checked %v\n%s", err, checked(), e.log)
	}
	if !slices.Contains(e.docker.kitEnv, "COMPOSE_PROGRESS=quiet") || !strings.Contains(e.docker.kitFile, "SESSION_SECRET") || strings.Contains(e.docker.kitFile, "POSTGRES_PASSWORD") {
		t.Errorf("the check's container:\n%s", e.docker.kitFile)
	}
	if v := get(e.readEnv(), "SESSION_SECRET_PREVIOUS"); v != "" {
		t.Errorf("the previous value stayed: %q", v)
	}
	// Run again, it drops nothing, so asks nothing.
	if err := rotate(RotateFinish); err != nil || checked() {
		t.Errorf("again: %v, checked %v", err, checked())
	}
}

// k8sSwapped is a release on Kubernetes whose SESSION_SECRET was swapped, its finish check still to agree.
func k8sSwapped(t *testing.T) (*kubeEnv, map[string]string) {
	t.Helper()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.release = e.at("1.0.0", 1, finishChecking)
	if err := e.installer(nil).K8sInstall(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	rec := e.secretData("notes-stowage")
	rec["SESSION_SECRET_PREVIOUS"], rec["SESSION_SECRET_ACCEPTED"] = "old", "old"
	e.runs("1.0.0", 1)
	e.stored(rec, ours)
	e.f.created, e.f.job, e.f.calls, e.f.patches = nil, "", nil, nil
	return e, rec
}

// stepEnds makes the Job's one container end with code, having said said; before runs as it does.
func (e *kubeEnv) stepEnds(code int, said string, before func()) {
	e.f.runJob = func(map[string]any) (string, string, map[string]string) {
		if before != nil {
			before()
		}
		pod, _ := json.Marshal(map[string]any{"items": []any{map[string]any{"metadata": map[string]any{"name": "notes-stowage-x1"}, "status": map[string]any{"phase": "Running",
			"containerStatuses": []any{
				map[string]any{"name": "a-mesh", "state": map[string]any{"running": map[string]any{}}},
				map[string]any{"name": "a-log", "state": map[string]any{"terminated": map[string]any{"exitCode": 0}}},
				map[string]any{"name": "provision", "state": map[string]any{"terminated": map[string]any{"exitCode": code}}}}}}}})
		return string(pod), e.f.outputs, map[string]string{"provision": said}
	}
}

// heldSecret is what the release's Secret holds now, a run having written it or not.
func (e *kubeEnv) heldSecret(t *testing.T) map[string]string {
	t.Helper()
	got, err := e.installer(nil).readSecret(context.Background(), "notes-stowage")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestAFinishCheckHoldsThePreviousValueOnKubernetes(t *testing.T) {
	t.Parallel()
	e, rec := k8sSwapped(t)
	finish := func() error {
		return e.installer(func(o *Options) {
			o.InstallerImage = func(context.Context, string) (string, error) { return "", errors.New("the registry was read") }
		}).K8sRotateSecret(context.Background(), "SESSION_SECRET", RotateFinish)
	}
	kept := func(what string) {
		t.Helper()
		if got := e.heldSecret(t); !maps.Equal(got, rec) {
			t.Errorf("%s: the Secret changed: %v", what, got)
		}
		if n := len(e.f.ran("kubectl rollout")); n != 0 {
			t.Errorf("%s: %d rollouts", what, n)
		}
	}
	for code, want := range map[int]string{
		1: "SESSION_SECRET_PREVIOUS is kept: its finish_check (exit 1) says it is still needed: 12 values left; `notes-stow k8s secrets rotate SESSION_SECRET --finish --namespace notes --release notes` asks again",
		2: "SESSION_SECRET_PREVIOUS is kept: its finish_check (exit 2) could not tell whether it is still needed: 12 values left; ",
	} {
		e.stepEnds(code, "12 values left\n", nil)
		e.f.job = ""
		if err := finish(); !isRefused(err) || !strings.Contains(err.Error(), want) {
			t.Errorf("exit %d: %v", code, err)
		}
		kept(fmt.Sprint("exit ", code))
		if len(e.f.ran("kubectl delete job --selector stowage.dev/run=")) == 0 {
			t.Errorf("exit %d: the Job stays", code)
		}
	}
	// The Job: the step's container alone, its value by reference, no account nor token.
	pod := e.f.created["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	if n := len(pod["containers"].([]any)); n != 1 || pod["initContainers"] != nil || pod["serviceAccountName"] != nil || pod["automountServiceAccountToken"] != false {
		t.Errorf("the pod %v", pod)
	}
	c := pod["containers"].([]any)[0].(map[string]any)
	if fmt.Sprint(c["command"]) != "[rotated]" || envOf(c)["SESSION_SECRET"] != "notes-stowage/SESSION_SECRET" {
		t.Errorf("the container %v", c)
	}
	var vols, mounts []string
	for _, v := range pod["volumes"].([]any) {
		vols = append(vols, v.(map[string]any)["name"].(string))
	}
	for _, v := range c["volumeMounts"].([]any) {
		mounts = append(mounts, v.(map[string]any)["name"].(string))
	}
	if !slices.Equal(vols, []string{"tmp"}) || !slices.Equal(mounts, vols) {
		t.Errorf("volumes %v, mounts %v", vols, mounts)
	}
	// Stopped, a check may exit 0 with its work half done: its deadline, a drain, an eviction.
	for what, pod := range map[string]string{
		"deleted": `{"metadata":{"name":"x","deletionTimestamp":"2027-01-01T00:00:00Z"},"status":{"phase":"Running",%s}}`,
		"evicted": `{"metadata":{"name":"x"},"status":{"phase":"Failed","reason":"Evicted",%s}}`,
	} {
		e.f.job = ""
		e.f.runJob = func(map[string]any) (string, string, map[string]string) {
			return `{"items":[` + fmt.Sprintf(pod, `"containerStatuses":[{"name":"provision","state":{"terminated":{"exitCode":0}}}]`) + `]}`, e.f.outputs, nil
		}
		if err := finish(); err == nil || isRefused(err) || !strings.Contains(err.Error(), "did not run to its end: the pod x was stopped (") {
			t.Errorf("%s: %v", what, err)
		}
		kept(what)
	}
	// A Job that did not run to its end, an account that may not make one, a hook under way: no answer.
	e.f.job = ""
	e.f.runJob = func(map[string]any) (string, string, map[string]string) {
		return `{"items":[{"metadata":{"name":"x"},"status":{"phase":"Failed"}}]}`, e.f.outputs, nil
	}
	if err := finish(); err == nil || !strings.Contains(err.Error(), "did not run to its end: the pod x ended (Failed) without its container's exit status") {
		t.Errorf("evicted: %v", err)
	}
	kept("evicted")
	e.stepEnds(0, "", nil)
	e.f.job, e.f.denied, e.f.created = "", []string{"create jobs.batch"}, nil
	if err := finish(); err == nil || !strings.Contains(err.Error(), "a finish_check runs as a Job of its own, and this account may not, in notes: create jobs.batch") || e.f.created != nil {
		t.Errorf("denied: %v", err)
	}
	kept("denied")
	e.f.denied = nil
	running, _ := json.Marshal(map[string]any{"metadata": map[string]any{"name": "notes-stowage", "labels": ours}, "status": map[string]any{"active": 1}})
	e.f.job = string(running)
	deleted := len(e.f.ran("kubectl delete job"))
	if err := finish(); err == nil || !strings.Contains(err.Error(), "still runs") || e.f.created != nil || len(e.f.ran("kubectl delete job")) != deleted {
		t.Errorf("a hook under way: %v", err)
	}
	kept("a hook under way")
	// Data still to be restored may need the old value, whatever an empty database says.
	e.f.job, e.f.created = "", nil
	e.stepEnds(0, "", nil)
	was := e.f.outputs
	awaiting := maps.Clone(ours)
	awaiting[restoreAwaitedLabel] = "true"
	raw, _ := json.Marshal(map[string]any{"metadata": map[string]any{"labels": awaiting}, "data": map[string]string{}})
	e.f.outputs = string(raw)
	if err := finish(); !isRefused(err) || !strings.Contains(err.Error(), "the install awaits its data") || e.f.created != nil {
		t.Errorf("awaiting its data: %v, a Job %v", err, e.f.created != nil)
	}
	kept("awaiting its data")
	e.f.outputs = was
	// Another run's Job in the place of this one's, whose end was not read: no answer, and not deleted.
	e.f.job, e.f.created = "", nil
	e.f.runJob = func(map[string]any) (string, string, map[string]string) {
		e.f.job = `{"metadata":{"name":"notes-stowage","labels":{"stowage.dev/run":"another"}},"status":{"active":1}}`
		return `{"items":[]}`, e.f.outputs, nil
	}
	if err := finish(); err == nil || !strings.Contains(err.Error(), "the Job notes-stowage: another run replaced it with a Job of its own before how it ended was read") {
		t.Errorf("replaced: %v", err)
	}
	kept("replaced")
	label := e.f.created["metadata"].(map[string]any)["labels"].(map[string]any)["stowage.dev/run"].(string)
	podLabel := e.f.created["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["labels"].(map[string]any)["stowage.dev/run"]
	if label == "" || podLabel != label || len(e.f.ran("kubectl get pods --selector job-name=notes-stowage,stowage.dev/run="+label)) == 0 || len(e.f.ran("kubectl delete job --selector stowage.dev/run="+label)) != 1 {
		t.Errorf("run label %q, the pod's %v", label, podLabel)
	}
	// Another run's values, recorded while the check ran, are never dropped on its answer.
	e.f.job = ""
	e.stepEnds(0, "", func() {
		other := maps.Clone(rec)
		other["SESSION_SECRET_PREVIOUS"] = "newer"
		e.stored(other, ours)
	})
	if err := finish(); !isRefused(err) || !strings.Contains(err.Error(), "SESSION_SECRET_PREVIOUS changed while its finish_check ran") || e.heldSecret(t)["SESSION_SECRET_PREVIOUS"] != "newer" {
		t.Errorf("a rotation meanwhile: %v", err)
	}
	e.stored(rec, ours)
	e.f.job = ""
	e.stepEnds(0, "", nil)
	if err := finish(); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if got := e.heldSecret(t); got["SESSION_SECRET_PREVIOUS"] != "" || got["SESSION_SECRET"] != rec["SESSION_SECRET"] {
		t.Errorf("after --finish: %v", got)
	}
	// Nothing left to drop: no Job.
	e.f.created = nil
	if err := finish(); err != nil || e.f.created != nil {
		t.Errorf("again: %v, a Job %v", err, e.f.created != nil)
	}
}

// An install made again from an export awaits its data when a finish check has to read it, without a
// backup of the release's or a hook to wait for it.
func TestAFinishCheckWaitsForTheDataOfAnInstallMadeAgain(t *testing.T) {
	t.Parallel()
	plain, _ := dockerExport(t, "")
	with := func(s *spec.Spec) {
		bothSecretInputs(s)
		finishChecking(s)
		s.Backup, s.Hooks.Provision = nil, nil
	}
	d := newEnv(t)
	d.r, d.self = testInstallerWith(t, "1.0.0", with)
	if err := d.install(func(o *Options) { o.Secrets = plain }); err != nil {
		t.Fatalf("%v\n%s", err, d.log)
	}
	if !d.installer(nil).restoreAwaited() {
		t.Errorf("Docker does not await\n%s", d.log)
	}

	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.release = e.at("1.0.0", 1, with)
	if err := e.installer(func(o *Options) { o.Secrets = plain }).K8sInstall(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	awaits := func() bool {
		t.Helper()
		awaited, err := e.installer(nil).k8sAwaitsData(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return awaited
	}
	if !awaits() || !strings.Contains(e.log.String(), "the release awaits the data of the install the file came from") {
		t.Errorf("Kubernetes does not await\n%s", e.log)
	}
	// The wait is written before the release's Secret, which refuses --secrets once there: a run cut
	// off between the two is run again with it.
	c := newKubeEnv(t, spec.Provider{Name: "none"})
	c.release = c.at("1.0.0", 1, with)
	c.f.patchErr = errors.New("cut off")
	if err := c.installer(func(o *Options) { o.Secrets = plain }).K8sInstall(context.Background()); err == nil || c.secretData("notes-stowage") != nil {
		t.Errorf("cut off: %v, the release's Secret written %v", err, c.secretData("notes-stowage") != nil)
	}
	// Run again without the export, it is a plain install: the wait left goes, with its values.
	c.f.patchErr = nil
	c.f.outputs = `{"metadata":{"labels":{"app.kubernetes.io/managed-by":"stowage","app.kubernetes.io/part-of":"notes","app.kubernetes.io/instance":"notes","` + restoreAwaitedLabel + `":"true"}},"data":{"OLD":"b2xk"}}`
	left := c.f.outputs
	if change, err := c.installer(nil).k8sRestoredOutputs(context.Background()); err != nil || change != nil {
		t.Errorf("without --secrets: %v, %v", change, err)
	}
	if err := c.installer(func(o *Options) { o.Set = map[string]string{"SMTP_PASSWORD": "pw"} }).K8sInstall(context.Background()); err != nil || len(c.f.ran("kubectl delete secret notes-stowage-provision")) != 1 || strings.Contains(c.log.String(), "awaits its data") {
		t.Errorf("a plain install after one cut off: %v\n%s", err, c.log)
	}
	// Run again with it, a key an earlier export gave is removed.
	c = newKubeEnv(t, spec.Provider{Name: "none"})
	c.release = c.at("1.0.0", 1, with)
	c.f.outputs = left
	if err := c.installer(func(o *Options) { o.Secrets = plain }).K8sInstall(context.Background()); err != nil || len(c.f.patches) != 1 || !strings.Contains(c.f.patches[0], `"OLD":null`) {
		t.Errorf("a key left: %v, patches %q", err, c.f.patches)
	}
	// Another tool's Secret of the name refuses the run before anything changes.
	c = newKubeEnv(t, spec.Provider{Name: "none"})
	c.release = c.at("1.0.0", 1, with)
	c.f.outputs = `{"metadata":{"labels":{}},"data":{}}`
	if err := c.installer(func(o *Options) { o.Secrets = plain }).K8sInstall(context.Background()); err == nil || !strings.Contains(err.Error(), "notes-stowage-provision") || len(c.f.applied) != 0 {
		t.Errorf("another tool's Secret: %v, applied %d", err, len(c.f.applied))
	}
	e.runs("1.0.0", 1)
	e.f.patchErr = errors.New("forbidden")
	if err := e.installer(nil).K8sProvision(context.Background()); err == nil || !strings.Contains(err.Error(), "the release still awaits its data") {
		t.Errorf("a label not removed: %v", err)
	}
	e.f.patchErr = nil
	if err := e.installer(nil).K8sProvision(context.Background()); err != nil || awaits() || e.f.created != nil {
		t.Errorf("provision: %v, still awaiting %v", err, awaits())
	}
	if err := e.installer(nil).K8sProvision(context.Background()); err == nil || !strings.Contains(err.Error(), "notes has no provision hook") {
		t.Errorf("provision again: %v", err)
	}
}

// The verb every message names for ending the wait is there, hook or not.
func TestK8sProvisionIsAVerbWithAFinishCheck(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{"with a finish check": true, "without": false} {
		r, self := testInstallerWith(t, "1.0.0", func(s *spec.Spec) {
			if want {
				finishChecking(s)
			}
			s.Hooks.Provision = nil
		})
		c, _, err := Command(r, self, io.Discard, io.Discard).Find([]string{"k8s", "provision"})
		if got := err == nil && c.Name() == "provision"; got != want {
			t.Errorf("%s: a verb %v, want %v", name, got, want)
		}
	}
}

// reset-db ends the wait too, on a release without a hook: the label goes with its Secret.
func TestK8sResetEndsTheWaitOfAFinishCheck(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]int{"with a finish check": 1, "without": 0} {
		e := newKubeEnv(t, spec.Provider{Name: "none"})
		e.release = e.at("1.0.0", 1, func(s *spec.Spec) {
			if want == 1 {
				finishChecking(s)
			}
			s.Hooks.Provision = nil
		})
		e.runs("1.0.0", 1)
		e.f.manifest = resetManifest
		if err := e.reset(func(o *Options) { o.Yes = true }); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, e.log)
		}
		if n := len(e.f.ran("kubectl delete secret notes-stowage-provision")); n != want {
			t.Errorf("%s: the provision Secret deleted %d times, want %d", name, n, want)
		}
	}
}

// A secret the export holds is given to an advanced input too, and an exported variable never is.
func TestAnAdvancedSecretInputComesBackFromAnExport(t *testing.T) {
	with := func(s *spec.Spec) {
		s.Inputs = append(s.Inputs, spec.Input{Key: "TLS_KEY", Prompt: "k", Type: spec.InputFile, Secret: true, Advanced: true},
			spec.Input{Key: "TOKEN", Prompt: "t", Secret: true, Advanced: true})
	}
	v := encodeFileInput([]byte("the key"))
	a := newEnv(t)
	with(a.r.Spec)
	a.vars["TOKEN"] = "exported"
	if err := a.install(func(o *Options) { o.Set = map[string]string{"TLS_KEY": v} }); err != nil {
		t.Fatal(err)
	}
	if _, ok := a.readEnv().Get("TOKEN"); ok {
		t.Error("an exported variable was recorded")
	}
	if err := a.install(func(o *Options) { o.Set = map[string]string{"TOKEN": "given"} }); err != nil {
		t.Fatal(err)
	}
	key, _ := age.GenerateX25519Identity()
	raw, err := a.installer(nil).ExportSecrets([]string{key.Recipient().String()})
	if err != nil {
		t.Fatal(err)
	}
	plain := decrypt(t, raw, key)
	b := newEnv(t)
	with(b.r.Spec)
	if err := b.install(func(o *Options) { o.Secrets = plain }); err != nil {
		t.Fatalf("%v\n%s", err, b.log)
	}
	if get(b.readEnv(), "TLS_KEY") != v || get(b.readEnv(), "TOKEN") != "given" {
		t.Errorf("on Docker: TLS_KEY %q, TOKEN %q", get(b.readEnv(), "TLS_KEY"), get(b.readEnv(), "TOKEN"))
	}
	k := newKubeEnv(t, spec.Provider{Name: "none"})
	k.release = k.at("1.0.0", 1, with)
	if err := k.installer(func(o *Options) { o.Secrets = plain }).K8sInstall(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, k.log)
	}
	if d := k.secretData("notes-stowage"); d["TLS_KEY"] != v || d["TOKEN"] != "given" {
		t.Errorf("on Kubernetes: %q, %q", d["TLS_KEY"], d["TOKEN"])
	}
}

func TestLastSaid(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"":                       "",
		"\n \n":                  "",
		"a\nb\n\n":               "b",
		"a\r\n":                  "a",
		"x\x1b[2Ky\x07z\xff":     "xy z",
		strings.Repeat("é", 301): strings.Repeat("é", 300) + "…",
		strings.Repeat("é", 300): strings.Repeat("é", 300),
	} {
		if got := lastSaid([]byte(in)); got != want {
			t.Errorf("lastSaid(%q) = %q, want %q", in, got, want)
		}
	}
}

// An advanced file input nobody gives is never asked nor recorded, and its file is there, empty.
func TestAnAdvancedFileInputLeftAlone(t *testing.T) {
	ca := func(s *spec.Spec) {
		s.Inputs = append(s.Inputs, spec.Input{Key: "CA", Prompt: "CA", Type: spec.InputFile, Advanced: true}, spec.Input{Key: "TEAM", Prompt: "Team"})
	}
	e := newEnv(t)
	ca(e.r.Spec)
	p := &fakePrompter{answers: map[string]string{"TEAM": "core"}}
	if err := e.install(func(o *Options) { o.Prompt = p; o.TLS = Loopback }); err != nil {
		t.Fatal(err)
	}
	for _, f := range p.forms {
		if slices.ContainsFunc(f.Questions, func(q Question) bool { return q.Key == "CA" }) {
			t.Error("asked")
		}
	}
	content := func() string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(e.dir, get(e.readEnv(), "STOWAGE_INPUT_FILE_CA")))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	status := func() string {
		e.out.Reset()
		if err := e.installer(nil).Status(context.Background()); err != nil {
			t.Fatal(err)
		}
		return e.out.String()
	}
	if _, ok := e.readEnv().Get("CA"); ok || content() != "" || !strings.Contains(status(), "tunable   CA=(not set)\n") {
		t.Errorf("recorded %v, holding %q\n%s", ok, content(), status())
	}
	v := encodeFileInput([]byte("the ca"))
	if err := e.install(func(o *Options) { o.Set = map[string]string{"CA": v} }); err != nil {
		t.Fatal(err)
	}
	if s := status(); content() != "the ca" || !strings.Contains(s, "tunable   CA="+fileLogDigest(v)+"\n") || strings.Contains(s, v) {
		t.Errorf("holding %q\n%s", content(), s)
	}
	if err := e.install(func(o *Options) { o.Set = map[string]string{"CA": ""} }); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.readEnv().Get("CA"); ok || content() != "" {
		t.Errorf("emptied: recorded %v, holding %q", ok, content())
	}

	// On Kubernetes its file is in the files Secret, and a hook listing it gets it.
	k := newKubeEnv(t, spec.Provider{Name: "none"})
	k.release = k.at("1.0.0", 1, func(s *spec.Spec) {
		ca(s)
		s.Hooks.Provision.Config["env"] = []any{"ADMIN_EMAIL", "CA"}
	})
	k.hookRuns("Succeeded", "", nil)
	if err := k.installer(func(o *Options) { o.NoProvision = false }).K8sInstall(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, k.log)
	}
	if _, ok := k.secretData("notes-stowage")["CA"]; ok {
		t.Error("recorded on Kubernetes")
	}
	if v, ok := k.secretData("notes-stowage-files")["CA"]; !ok || v != "" {
		t.Errorf("the files Secret holds %q, %v", v, ok)
	}
	if env := envOf(k.container("provision")); env["STOWAGE_INPUT_FILE_CA"] != HookInputsDir+"/CA" {
		t.Errorf("the hook's env %v", env)
	}
}
