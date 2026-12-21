package install

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
)

// choiceRelease is a release whose model service's image DEVICE chooses (cpu, or gpu with a GPU),
// whose extra service runs only with the profile extra on, and whose provision hook runs tools.
func choiceRelease() *Installer {
	s := &spec.Spec{
		Images: map[string]spec.Image{"model": {}, "model-gpu": {}, "extra": {}, "tools": {}, "web": {}},
		Inputs: []spec.Input{{Key: "DEVICE", Default: "cpu"}, {Key: "EXTRA", Profile: "extra"}},
		Services: map[string]spec.Service{"model": {Image: &spec.ImageChoice{Input: "DEVICE", Choices: map[string]spec.Choice{
			"cpu": {Image: "model"}, "gpu": {Image: "model-gpu", GPU: true}}}}},
		Hooks: spec.Hooks{Provision: &spec.Provider{Name: "command", Config: map[string]any{"image": "tools"}}},
	}
	compose := `services:
  web: { image: "${STOWAGE_IMAGE_WEB}" }
  model: { image: "${STOWAGE_IMAGE_MODEL}" }
  extra: { image: "${STOWAGE_IMAGE_EXTRA}", profiles: [extra] }
`
	return &Installer{R: &Release{Spec: s, Compose: []byte(compose)}}
}

// An install runs, so pulls, the chosen image alone, a profile's images only while it is on, and
// the hooks' always.
func TestRunImagesTakeTheChoiceAndTheProfilesOn(t *testing.T) {
	t.Parallel()
	in := choiceRelease()
	for _, c := range []struct {
		vals map[string]string
		want []string
	}{
		{map[string]string{"DEVICE": "cpu"}, []string{"model", "tools", "web"}},
		{map[string]string{"DEVICE": "gpu"}, []string{"model-gpu", "tools", "web"}},
		{map[string]string{"DEVICE": "cpu", ProfilesVar: "extra"}, []string{"extra", "model", "tools", "web"}},
		{map[string]string{"DEVICE": "cpu", ProfilesVar: "other,extra"}, []string{"extra", "model", "tools", "web"}},
		{map[string]string{"DEVICE": "cpu", ProfilesVar: "extras"}, []string{"model", "tools", "web"}},
	} {
		got, err := in.runImages(func(k string) string { return c.vals[k] })
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%v: %v %v, want %v", c.vals, got, err, c.want)
		}
	}
	if _, err := in.runImages(func(k string) string { return map[string]string{"DEVICE": "tpu"}[k] }); err == nil || !strings.Contains(err.Error(), `DEVICE: "tpu" chooses no image of model (services.model.image.choices: cpu, gpu): a re-run of the install`) {
		t.Errorf("a recorded value choosing no image: %v", err)
	}
	in.R.Compose = []byte("services: [")
	if _, err := in.runImages(func(string) string { return "" }); err == nil {
		t.Error("a compose file that does not read lists images")
	}
}

// The input's check refuses a value choosing no image, naming the choices; the install's other
// inputs are not checked by it.
func TestImagePickRefusesAValueChoosingNone(t *testing.T) {
	t.Parallel()
	in := choiceRelease()
	pick := in.imagePick("DEVICE")
	if pick == nil || pick("cpu") != nil || pick("gpu") != nil {
		t.Fatal("the choices are refused")
	}
	if err := pick("tpu"); err == nil || err.Error() != `"tpu" chooses no image of model (services.model.image.choices: cpu, gpu)` {
		t.Errorf("tpu: %v", err)
	}
	if in.imagePick("EXTRA") != nil {
		t.Error("an input choosing no image is checked")
	}
}

// The override gives the chosen image, and for a GPU choice the NVIDIA reservation; a service on
// the host API keeps its entry beside it.
func TestOverrideRunsTheChosenImageAndItsGPU(t *testing.T) {
	t.Parallel()
	in := choiceRelease()
	for _, c := range []struct {
		device, image string
		gpu           bool
	}{{"cpu", "${STOWAGE_IMAGE_MODEL}", false}, {"gpu", "${STOWAGE_IMAGE_MODEL_GPU}", true}} {
		chosen := chosenServices(in.R.Spec.Chosen(func(string) string { return c.device }))
		host := hostAPI{dir: "/run/x", services: []string{"model"}}
		raw, err := frontCompose(spec.Front{}, nil, func(string) string { return "" }, "internal", host, "sha256:x", "", false, false, false, false, nil, nil, false, FrontUID, chosen)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Services map[string]struct {
				Image  string         `yaml:"image"`
				Env    map[string]any `yaml:"environment"`
				Deploy *struct {
					Resources struct {
						Reservations struct {
							Devices []struct {
								Driver       string   `yaml:"driver"`
								Count        int      `yaml:"count"`
								Capabilities []string `yaml:"capabilities"`
							} `yaml:"devices"`
						} `yaml:"reservations"`
					} `yaml:"resources"`
				} `yaml:"deploy"`
			} `yaml:"services"`
		}
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		m := doc.Services["model"]
		if m.Image != c.image || len(m.Env) == 0 {
			t.Errorf("%s: %+v\n%s", c.device, m, raw)
		}
		switch {
		case !c.gpu && m.Deploy != nil:
			t.Errorf("cpu asks for a device:\n%s", raw)
		case c.gpu && (m.Deploy == nil || len(m.Deploy.Resources.Reservations.Devices) != 1):
			t.Errorf("gpu asks for no device:\n%s", raw)
		case c.gpu:
			if d := m.Deploy.Resources.Reservations.Devices[0]; d.Driver != "nvidia" || d.Count != 1 || !slices.Equal(d.Capabilities, []string{"gpu"}) {
				t.Errorf("gpu device %+v", d)
			}
		}
		if _, ok := doc.Services["web"]; ok {
			t.Errorf("a service whose image no input chooses is in the override:\n%s", raw)
		}
	}
}

// The chart's stowage.services names the chosen key and its GPU, by service.
func TestK8sValuesNameTheChoice(t *testing.T) {
	t.Parallel()
	in := choiceRelease()
	raw, err := yaml.Marshal(k8sChosen(in.R.Spec.Chosen(func(string) string { return "gpu" })))
	if err != nil || strings.TrimSpace(string(raw)) != "model:\n    gpu: true\n    image: model-gpu" {
		t.Errorf("%v\n%s", err, raw)
	}
	if got := in.R.Spec.Chosen(func(string) string { return "tpu" }); len(got) != 0 {
		t.Errorf("a value choosing nothing chose %v", got)
	}
}

// A start pulls and checks the images the install runs alone: the recorded file names every key,
// and the choice not taken, like a profile off, is not pulled.
func TestStackImagesAreTheImagesRun(t *testing.T) {
	t.Parallel()
	in := choiceRelease()
	in.R.Manifest = &release.Manifest{}
	env := NewEnvFile()
	for _, k := range in.R.Spec.ImageNames() {
		env.Set(ImageVar(k), "registry.example/"+k+"@sha256:x")
	}
	env.Set("DEVICE", "gpu")
	ims, err := in.stackImages(env)
	var refs []string
	for _, im := range ims {
		refs = append(refs, im.ref)
	}
	if want := []string{"registry.example/model-gpu@sha256:x", "registry.example/tools@sha256:x", "registry.example/web@sha256:x"}; err != nil || !slices.Equal(refs, want) {
		t.Errorf("%v %v, want %v", refs, err, want)
	}
}

// choiceEnv is examples/minimal's install with the api service's image chosen by API_BUILD: std
// (its own) or alt (api-alt), recorded in the release as an image of its own.
func choiceEnv(t *testing.T) *env {
	e := newEnv(t)
	e.r, e.self = testInstallerOf(t, "1.0.0", 1, func(s *spec.Spec) {
		s.Images["api-alt"] = s.Images["api"]
		s.Inputs = append(s.Inputs, spec.Input{Key: "API_BUILD", Prompt: "build", Default: "std"})
		if s.Services == nil {
			s.Services = map[string]spec.Service{}
		}
		svc := s.Services["api"]
		svc.Image = &spec.ImageChoice{Input: "API_BUILD", Choices: map[string]spec.Choice{"std": {Image: "api"}, "alt": {Image: "api-alt"}}}
		s.Services["api"] = svc
	}, func(m *release.Manifest) {
		m.Artifacts.Images["api-alt"], m.Artifacts.Configs["api-alt"], m.Artifacts.Manifests["api-alt"] = digest, config, manifest
	})
	return e
}

// An install pulls the chosen image alone; a re-run choosing the other pulls it before it records
// anything, so a pull that fails leaves the install as it was.
func TestARerunPullsTheNewChoiceFirst(t *testing.T) {
	e := choiceEnv(t)
	if err := e.install(nil); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	alt := get(e.readEnv(), ImageVar("api-alt"))
	for _, c := range e.docker.ran("pull") {
		if strings.Contains(strings.Join(c.Args, " "), alt) {
			t.Fatalf("the install pulled the choice not taken: %v", c.Args)
		}
	}
	e.docker.pullErr = errors.New("denied")
	err := e.install(func(o *Options) { o.Set = map[string]string{"API_BUILD": "alt"} })
	if err == nil || get(e.readEnv(), "API_BUILD") != "std" {
		t.Fatalf("a re-run whose new image does not pull: %v, recorded %q\n%s", err, get(e.readEnv(), "API_BUILD"), e.log)
	}
	if !slices.ContainsFunc(e.docker.ran("pull"), func(c Cmd) bool { return strings.Contains(strings.Join(c.Args, " "), "api-alt") }) {
		t.Errorf("the re-run did not try the new choice's image: %v", e.docker.ran("pull"))
	}
	e.docker.pullErr = nil
	if err := e.install(func(o *Options) { o.Set = map[string]string{"API_BUILD": "alt"} }); err != nil || get(e.readEnv(), "API_BUILD") != "alt" {
		t.Fatalf("re-run: %v\n%s", err, e.log)
	}
	fc, _ := os.ReadFile(filepath.Join(e.dir, FrontCompose))
	if !strings.Contains(string(fc), "image: ${STOWAGE_IMAGE_API_ALT}") {
		t.Errorf("the override does not run the new choice:\n%s", fc)
	}
}

// choiceAt is examples/minimal at version with API_BUILD choosing api's image by the values
// given, the first its default, the others api-alt.
func choiceAt(t *testing.T, version string, values ...string) (*Release, string) {
	return testInstallerOf(t, version, 1, func(s *spec.Spec) {
		s.Images["api-alt"] = s.Images["api"]
		s.Inputs = append(s.Inputs, spec.Input{Key: "API_BUILD", Prompt: "build", Default: values[0]})
		if s.Services == nil {
			s.Services = map[string]spec.Service{}
		}
		c := &spec.ImageChoice{Input: "API_BUILD", Choices: map[string]spec.Choice{values[0]: {Image: "api"}}}
		for _, v := range values[1:] {
			c.Choices[v] = spec.Choice{Image: "api-alt"}
		}
		svc := s.Services["api"]
		svc.Image = c
		s.Services["api"] = svc
	}, func(m *release.Manifest) {
		m.Artifacts.Images["api-alt"], m.Artifacts.Configs["api-alt"], m.Artifacts.Manifests["api-alt"] = digest, config, manifest
	})
}

// An upgrade asks again an input whose recorded value chooses no image of the release (a
// non-interactive one takes its default), and the rollback takes the previous value back, which
// the previous release has a choice for.
func TestARollbackTakesBackAChoiceTheUpgradeAskedAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.docker.dump = "DUMP"
	e.schemaAt("5", nil, true)
	e.r, e.self = choiceAt(t, "1.0.0", "std", "gpu")
	if err := e.install(func(o *Options) { o.Set = map[string]string{"API_BUILD": "gpu"} }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	e.r, e.self = choiceAt(t, "2.0.0", "std", "cuda")
	if err := e.upgrade(nil); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if v := get(e.readEnv(), "API_BUILD"); v != "std" || !strings.Contains(e.log.String(), `warning: API_BUILD: the recorded value chooses no image of notes 2.0.0, so it is now "std": the image it chooses is the one the start runs`) {
		t.Errorf("upgraded with %q, want the release's default, said:\n%s", v, e.log)
	}
	if err := e.rollback(nil); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if v := get(e.readEnv(), "API_BUILD"); v != "gpu" || !strings.Contains(e.log.String(), "API_BUILD goes back to the value notes 1.0.0 ran with") {
		t.Errorf("rolled back with %q, want the previous release's value, said:\n%s", v, e.log)
	}
}

// On Kubernetes an upgrade takes a recorded value choosing no image of the release as an input it
// adds (its default, here), said, so the values never reuse the image replaced.
func TestK8sUpgradeAsksAgainAValueChoosingNoImage(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.release = e.at("1.1.0", 1, func(s *spec.Spec) {
		s.Images["api-alt"] = s.Images["api"]
		s.Inputs = append(s.Inputs, spec.Input{Key: "API_BUILD", Prompt: "build", Default: "std"})
		if s.Services == nil {
			s.Services = map[string]spec.Service{}
		}
		svc := s.Services["api"]
		svc.Image = &spec.ImageChoice{Input: "API_BUILD", Choices: map[string]spec.Choice{"std": {Image: "api"}, "cuda": {Image: "api-alt", GPU: true}}}
		s.Services["api"] = svc
	})
	e.runs("1.0.0", 1)
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p", "API_BUILD": "gpu"}, ours)
	if err := e.installer(func(o *Options) { o.DryRun = true }).K8sUpgrade(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if !strings.Contains(e.out.String(), "  API_BUILD=std\n") || !strings.Contains(e.log.String(), "note: API_BUILD: the recorded value chooses no image of notes 1.1.0: it is given, asked or defaulted again") {
		t.Errorf("out:\n%s\nlog:\n%s", e.out, e.log)
	}
}

// A k8s install reusing a kept Secret whose value chooses no image of the release is refused
// before helm runs, naming the input to give.
func TestK8sInstallRefusesAKeptValueChoosingNoImage(t *testing.T) {
	t.Parallel()
	e := newKubeEnv(t, spec.Provider{Name: "none"})
	e.release = e.at("1.0.0", 1, func(s *spec.Spec) {
		s.Images["api-alt"] = s.Images["api"]
		s.Inputs = append(s.Inputs, spec.Input{Key: "API_BUILD", Prompt: "build", Default: "std"})
		if s.Services == nil {
			s.Services = map[string]spec.Service{}
		}
		svc := s.Services["api"]
		svc.Image = &spec.ImageChoice{Input: "API_BUILD", Choices: map[string]spec.Choice{"std": {Image: "api"}, "gpu": {Image: "api-alt", GPU: true}}}
		s.Services["api"] = svc
	})
	e.stored(map[string]string{"ADMIN_EMAIL": "a@example.org", "SESSION_SECRET": "s", "POSTGRES_PASSWORD": "p", "API_BUILD": "tpu"}, ours)
	err := e.installer(nil).K8sInstall(context.Background())
	if r, ok := Refusal(err); !ok || r.Reason != `API_BUILD: "tpu" chooses no image of api (services.api.image.choices: gpu, std)` || r.Fix != "give it: --set API_BUILD=<gpu|std>" {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if e.f.ran("helm upgrade") != nil || e.f.ran("helm install") != nil {
		t.Error("helm ran")
	}
	if err := e.installer(func(o *Options) { o.Set = map[string]string{"API_BUILD": "gpu"} }).K8sInstall(context.Background()); err != nil {
		t.Fatalf("given: %v\n%s", err, e.log)
	}
}
