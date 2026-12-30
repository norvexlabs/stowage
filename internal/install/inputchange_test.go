package install

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/spec"
)

// keep makes the release's Secret what the last run applied, as the cluster holds it.
func (e *kubeEnv) keep() {
	e.t.Helper()
	for _, o := range e.f.applied {
		if md := o["metadata"].(map[string]any); o["kind"] == "Secret" && md["name"] == "notes-stowage" {
			raw, err := json.Marshal(o)
			if err != nil {
				e.t.Fatal(err)
			}
			e.f.secret, e.f.applied = string(raw), nil
			return
		}
	}
	e.t.Fatal("no Secret applied")
}

// The values a run is given change what an install records in one way, on a Docker re-run and on a
// Kubernetes upgrade of the same release.
func TestGivenValuesChangeTheRecordedAlike(t *testing.T) {
	t.Parallel()
	inputs := func(s *spec.Spec) {
		s.Inputs = append(s.Inputs, spec.Input{Key: "REGION", Prompt: "r"}, inputWithDefault("LINK", "https://${REGION}"),
			inputWithDefault("PAGE", "${LINK}/x"), spec.Input{Key: "KNOB", Prompt: "k", Advanced: true})
	}
	recorded := map[string]string{"REGION": "eu", "LINK": "https://eu", "PAGE": "https://eu/x", "KNOB": "5"}
	for name, c := range map[string]struct {
		set, answers map[string]string
		drop         string            // of recorded, before the run
		want         map[string]string // what differs from recorded; "-" is not recorded
		err          string
	}{
		"nothing":                       {},
		"followed twice":                {set: map[string]string{"REGION": "us"}, want: map[string]string{"REGION": "us", "LINK": "https://us", "PAGE": "https://us/x"}},
		"by --answers":                  {answers: map[string]string{"REGION": "us"}, want: map[string]string{"REGION": "us", "LINK": "https://us", "PAGE": "https://us/x"}},
		"--set wins":                    {set: map[string]string{"REGION": "ap"}, answers: map[string]string{"REGION": "us"}, want: map[string]string{"REGION": "ap", "LINK": "https://ap", "PAGE": "https://ap/x"}},
		"a follower given too":          {set: map[string]string{"REGION": "us", "LINK": "cdn"}, want: map[string]string{"REGION": "us", "LINK": "cdn", "PAGE": "cdn/x"}},
		"a follower given its value":    {set: map[string]string{"REGION": "us", "LINK": "https://eu"}, want: map[string]string{"REGION": "us"}},
		"emptied":                       {set: map[string]string{"REGION": ""}, want: map[string]string{"REGION": "", "LINK": "https://", "PAGE": "https:///x"}},
		"advanced":                      {set: map[string]string{"KNOB": "6"}, want: map[string]string{"KNOB": "6"}},
		"advanced emptied":              {set: map[string]string{"KNOB": ""}, want: map[string]string{"KNOB": "-"}},
		"advanced emptied by --answers": {answers: map[string]string{"KNOB": ""}, want: map[string]string{"KNOB": "-"}},
		"advanced emptied, not there":   {set: map[string]string{"KNOB": ""}, drop: "KNOB", want: map[string]string{"KNOB": "-"}},
		"required emptied":              {set: map[string]string{"ADMIN_EMAIL": ""}, err: "ADMIN_EMAIL is required"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := maps.Clone(recorded)
			delete(start, c.drop)
			want := maps.Clone(start)
			maps.Copy(want, c.want)
			give := func(o *Options) { o.Set, o.Answers = c.set, c.answers }
			check := func(where string, err error, get func(string) (string, bool)) {
				t.Helper()
				if c.err != "" {
					if !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), c.err) {
						t.Errorf("%s: %v", where, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("%s: %v", where, err)
				}
				for k, w := range want {
					v, ok := get(k)
					if !ok {
						v = "-"
					}
					if v != w {
						t.Errorf("%s: %s=%q, want %q", where, k, v, w)
					}
				}
			}

			e := newEnv(t)
			inputs(e.r.Spec)
			first := map[string]string{"REGION": "eu"}
			if c.drop != "KNOB" {
				first["KNOB"] = "5"
			}
			if err := e.install(func(o *Options) { o.Set = first }); err != nil {
				t.Fatal(err)
			}
			err := e.install(give)
			check("Docker", err, e.readEnv().Get)

			k := newKubeEnv(t, spec.Provider{Name: "none"})
			k.release = k.at("1.0.0", 1, inputs)
			k.runs("1.0.0", 1)
			held := maps.Clone(start)
			maps.Copy(held, map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p"})
			k.stored(held, ours)
			err = k.installer(give).K8sUpgrade(context.Background())
			data := k.secretData("notes-stowage")
			check("Kubernetes", err, func(key string) (string, bool) { v, ok := data[key]; return v, ok })
		})
	}
}

// A value the running release derived follows what its default names though the new release rewords
// that default: given with the upgrade on Kubernetes, or after it, there and on Docker. The upgrade
// alone keeps it, and one the operator gave stays theirs.
func TestARewordedDefaultIsStillFollowed(t *testing.T) {
	t.Parallel()
	// ZONE is an input the new release adds: taking it is no change to what an upgrade alone keeps.
	old := func(s *spec.Spec) {
		s.Inputs = append(s.Inputs, spec.Input{Key: "REGION", Prompt: "r"}, inputWithDefault("LINK", "https://${REGION}"))
	}
	reworded := func(s *spec.Spec) {
		s.Inputs = append(s.Inputs, spec.Input{Key: "REGION", Prompt: "r"}, inputWithDefault("ZONE", "-a"), inputWithDefault("LINK", "https://${REGION}${ZONE}/v2"))
	}
	us := map[string]string{"REGION": "us"}
	for name, c := range map[string]struct{ recorded, want string }{
		"derived":        {"https://eu", "https://us-a/v2"},
		"the operator's": {"https://cdn", "https://cdn"},
	} {
		kube := func() *kubeEnv {
			e := newKubeEnv(t, spec.Provider{Name: "none"})
			e.publishWith("1.0.0", old)
			e.runs("1.0.0", 1)
			e.release = e.at("2.0.0", 1, reworded)
			e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p", "REGION": "eu", "LINK": c.recorded}, ours)
			return e
		}
		up := func(e *kubeEnv, set map[string]string) string {
			t.Helper()
			if err := e.installer(func(o *Options) { o.Set = set }).K8sUpgrade(context.Background()); err != nil {
				t.Fatalf("%s: %v\n%s", name, err, e.log)
			}
			return e.secretData("notes-stowage")["LINK"]
		}
		if got := up(kube(), us); got != c.want {
			t.Errorf("%s: Kubernetes, with the upgrade: %q, want %q", name, got, c.want)
		}
		e := kube()
		if got := up(e, nil); got != c.recorded {
			t.Errorf("%s: Kubernetes, the upgrade alone: %q", name, got)
		}
		e.keep()
		e.runs("2.0.0", 1)
		if got := up(e, us); got != c.want {
			t.Errorf("%s: Kubernetes, after the upgrade: %q, want %q", name, got, c.want)
		}

		d := newEnv(t)
		old(d.r.Spec)
		first := map[string]string{"REGION": "eu"}
		if c.recorded != "https://eu" {
			first["LINK"] = c.recorded
		}
		if err := d.install(func(o *Options) { o.Set = first }); err != nil {
			t.Fatal(err)
		}
		d.to("2.0.0", reworded)
		if err := d.upgrade(nil); err != nil {
			t.Fatalf("%v\n%s", err, d.log)
		}
		if got := get(d.readEnv(), "LINK"); got != c.recorded {
			t.Errorf("%s: Docker, the upgrade alone: %q", name, got)
		}
		if err := d.install(func(o *Options) { o.Set = us }); err != nil {
			t.Fatal(err)
		}
		if got := get(d.readEnv(), "LINK"); got != c.want {
			t.Errorf("%s: Docker, after the upgrade: %q, want %q", name, got, c.want)
		}
	}
}

// An advanced input emptied on Kubernetes is said, its readers restart, and the same command again
// after a run that failed restarts them too.
func TestK8sAnAdvancedInputEmptiedRestartsItsReaders(t *testing.T) {
	t.Parallel()
	e := upgradeEnv(t)
	for i := range e.release.Spec.Inputs {
		if in := &e.release.Spec.Inputs[i]; in.Key == "REGION" {
			in.Advanced = true
		}
	}
	give := func(dry bool) *Installer {
		return e.installer(func(o *Options) {
			o.Set, o.DryRun = map[string]string{"REGION": ""}, dry
			o.Answers = map[string]string{"REGION": "us"}
		})
	}
	if err := give(true).K8sUpgrade(context.Background()); err != nil || !strings.Contains(e.out.String(), "  REGION removed\n") {
		t.Errorf("--dry-run: %v\n%s", err, e.out)
	}
	for _, again := range []bool{false, true} {
		e.log.Reset()
		if err := give(false).K8sUpgrade(context.Background()); err != nil {
			t.Fatal(err)
		}
		data := e.secretData("notes-stowage")
		if _, ok := data["REGION"]; ok || strings.Contains(e.log.String(), "removing REGION\n") == again {
			t.Errorf("again %v: %v\n%s", again, data, e.log)
		}
		if got := restarted(e); !slices.Contains(got, "deployment/notes-region") {
			t.Errorf("again %v: restarted %q", again, got)
		}
		e.keep()
		e.f.calls = nil
	}
}

// A script's upgrade that failed after it wrote the Secret runs again: the input it adds is still
// none of the running release's, whatever the Secret holds. One that release declares, recorded or
// not, is a change to it; when it does not read, the Secret tells.
func TestABootstrapK8sUpgradeThatFailedRunsAgain(t *testing.T) {
	t.Parallel()
	adds := func(s *spec.Spec) { s.Inputs = append(s.Inputs, spec.Input{Key: "NEW", Prompt: "n"}) }
	knob := func(s *spec.Spec) { s.Inputs = append(s.Inputs, spec.Input{Key: "KNOB", Prompt: "k", Advanced: true}) }
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.publishWith("0.9.0", knob)
	e.runs("0.9.0", 1)
	e.release = e.at("1.0.0", 1, func(s *spec.Spec) { knob(s); adds(s) })
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p"}, ours)
	run := func(set map[string]string) error {
		in := e.installer(func(o *Options) { o.Set = set })
		b := *in.R
		b.Bootstrap = true
		in.R = &b
		return in.K8sUpgrade(context.Background())
	}
	given := map[string]string{"NEW": "x"}
	e.f.upErr = errors.New("NOT READY")
	if err := run(given); err == nil || !strings.Contains(err.Error(), "NOT READY") {
		t.Fatalf("first: %v", err)
	}
	e.keep()
	e.f.upErr = nil
	if err := run(given); err != nil || e.secretData("notes-stowage")["NEW"] != "x" {
		t.Fatalf("again: %v\n%s", err, e.log)
	}
	if err := run(map[string]string{"KNOB": "5"}); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "an upgrade with --set (or --set-file) would move it") {
		t.Errorf("an input of the running release, not recorded: %v", err)
	}
	e.runs("0.8.0", 1) // not published
	if err := run(given); !errors.As(err, new(Refused)) || !strings.Contains(err.Error(), "would move it") {
		t.Errorf("not read: %v", err)
	}
}

// The Secret lists the inputs it derived, exactly: one given the value its default gives is the
// operator's from there, neither followed nor left out of an export, as on Docker.
func TestK8sTheSecretListsWhatIsDerived(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.release = e.at("1.0.0", 1, func(s *spec.Spec) {
		s.Inputs = append(s.Inputs, spec.Input{Key: "REGION", Prompt: "r"}, inputWithDefault("LINK", "https://${REGION}"), inputWithDefault("PAGE", "p-${REGION}"))
	})
	e.runs("1.0.0", 1)
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p", "REGION": "eu", "LINK": "https://eu", "PAGE": "p-eu"}, ours)
	for _, set := range []map[string]string{{"LINK": "https://eu"}, {"REGION": "us"}} {
		if err := e.installer(func(o *Options) { o.Set = set }).K8sUpgrade(context.Background()); err != nil {
			t.Fatal(err)
		}
		e.keep()
	}
	if !strings.Contains(e.f.secret, `"annotations":{"stowage.dev/derived":"PAGE"}`) {
		t.Errorf("annotations: %s", e.f.secret)
	}
	in := e.installer(nil)
	rec, err := in.k8sRecorded(context.Background())
	if err != nil || rec["LINK"] != "https://eu" || rec["PAGE"] != "p-us" {
		t.Errorf("%v: %v", err, rec)
	}
	key, _ := age.GenerateX25519Identity()
	raw, err := in.K8sExportSecrets(context.Background(), []string{key.Recipient().String()})
	if err != nil {
		t.Fatal(err)
	}
	var f SecretsFile
	if err := yaml.Unmarshal(decrypt(t, raw, key), &f); err != nil {
		t.Fatal(err)
	}
	if g := f.Given; g == nil || g.Inputs["LINK"] != "https://eu" || g.Inputs["PAGE"] != "" {
		t.Errorf("given %+v", g)
	}
}

// derivedOf is the annotation listing the derived inputs on the release's Secret as last applied.
func (e *kubeEnv) derivedOf() (string, bool) {
	e.t.Helper()
	for _, o := range e.f.applied {
		if md := o["metadata"].(map[string]any); o["kind"] == "Secret" && md["name"] == "notes-stowage" {
			a, _ := md["annotations"].(map[string]any)
			v, ok := a[derivedAnnotation].(string)
			return v, ok
		}
	}
	e.t.Fatal("no Secret applied")
	return "", false
}

// A run that writes the Secret and decides no input leaves its list of derived ones as it was: the
// same keys, none, or no list at all.
func TestK8sRotateKeepsTheListOfDerivedInputs(t *testing.T) {
	t.Parallel()
	for name, list := range map[string]*string{"two": ptr("LINK,PAGE"), "empty": ptr(""), "no list": nil} {
		e := newKubeEnv(t, spec.Provider{Name: "none"})
		e.release = e.at("1.0.0", 1, rotating)
		if err := e.installer(nil).K8sInstall(context.Background()); err != nil {
			t.Fatalf("%v\n%s", err, e.log)
		}
		e.runs("1.0.0", 1)
		md := map[string]any{"name": "notes-stowage", "labels": ours}
		if list != nil {
			md["annotations"] = map[string]string{derivedAnnotation: *list}
		}
		data := map[string][]byte{}
		for k, v := range e.secretData("notes-stowage") {
			data[k] = []byte(v)
		}
		raw, _ := json.Marshal(map[string]any{"metadata": md, "data": data})
		e.f.secret, e.f.applied = string(raw), nil
		if err := e.installer(nil).K8sRotateSecret(context.Background(), "SESSION_SECRET", RotateStage); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, e.log)
		}
		if got, ok := e.derivedOf(); ok != (list != nil) || ok && got != *list {
			t.Errorf("%s: %q, listed %v", name, got, ok)
		}
	}
}

// Across a schema baseline too, a value the running release derived is listed though the new
// release rewords its default.
func TestK8sResetAcrossABaselineListsWhatTheRunningReleaseDerived(t *testing.T) {
	t.Parallel()
	link := func(b int, def string) func(*spec.Spec) {
		return func(s *spec.Spec) {
			atBaseline(b)(s)
			s.Inputs = append(s.Inputs, spec.Input{Key: "REGION", Prompt: "r"}, inputWithDefault("LINK", def))
		}
	}
	e := baselineKube(t, 1, 2)
	e.publishWith("1.0.0", link(1, "https://${REGION}"))
	e.release = e.at("2.0.0", 1, link(2, "https://${REGION}/v2"))
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p", "REGION": "eu", "LINK": "https://eu"}, ours)
	if err := e.reset(func(o *Options) { o.Yes, o.NewBaseline = true, true }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if got, _ := e.derivedOf(); got != "LINK" || e.secretData("notes-stowage")["LINK"] != "https://eu" {
		t.Errorf("listed %q, %v", got, e.secretData("notes-stowage"))
	}
}

// An export leaves out a derived input only when the install made again from it would derive the
// value recorded: one the release's default, reworded since, no longer gives is exported, as is one
// the operator gave, though the default gives it too.
func TestAnExportHoldsADerivedValueTheDefaultNoLongerGives(t *testing.T) {
	t.Parallel()
	inputs := func(link string) func(*spec.Spec) {
		return func(s *spec.Spec) {
			s.Inputs = append(s.Inputs, spec.Input{Key: "REGION", Prompt: "r"}, inputWithDefault("LINK", link), inputWithDefault("PAGE", "p-${REGION}"), inputWithDefault("GIVEN", "g-${REGION}"))
		}
	}
	check := func(where string, g *Given) {
		t.Helper()
		if g == nil || g.Inputs["LINK"] != "https://eu" || g.Inputs["REGION"] != "eu" || g.Inputs["PAGE"] != "" || g.Inputs["GIVEN"] != "g-eu" {
			t.Errorf("%s: %+v", where, g)
		}
	}
	d := newEnv(t)
	inputs("https://${REGION}")(d.r.Spec)
	if err := d.install(func(o *Options) { o.Set = map[string]string{"REGION": "eu", "GIVEN": "g-eu"} }); err != nil {
		t.Fatal(err)
	}
	d.to("2.0.0", inputs("https://${REGION}/v2"))
	if err := d.upgrade(nil); err != nil {
		t.Fatalf("%v\n%s", err, d.log)
	}
	f, _ := exported(t, d)
	check("Docker", f.Given)

	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.release = e.at("2.0.0", 1, inputs("https://${REGION}/v2"))
	e.runs("2.0.0", 1)
	data := map[string][]byte{"ADMIN_EMAIL": []byte("a@example.org"), "SESSION_SECRET": []byte("s"), "POSTGRES_PASSWORD": []byte("p"),
		"REGION": []byte("eu"), "LINK": []byte("https://eu"), "PAGE": []byte("p-eu"), "GIVEN": []byte("g-eu")}
	raw, _ := json.Marshal(map[string]any{"metadata": map[string]any{"labels": ours, "annotations": map[string]string{derivedAnnotation: "LINK,PAGE"}}, "data": data})
	e.f.secret = string(raw)
	key, _ := age.GenerateX25519Identity()
	out, err := e.installer(nil).K8sExportSecrets(context.Background(), []string{key.Recipient().String()})
	if err != nil {
		t.Fatal(err)
	}
	var s SecretsFile
	if err := yaml.Unmarshal(decrypt(t, out, key), &s); err != nil {
		t.Fatal(err)
	}
	check("Kubernetes", s.Given)
}
