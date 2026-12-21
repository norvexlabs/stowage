package install

import (
	"fmt"
	"slices"
	"strings"

	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/spec"
)

// imagePick is the check of an input choosing services' images (services.<name>.image.input): its
// value one each such service has a choice for; nil for another input.
func (in *Installer) imagePick(key string) func(string) error {
	var check func(string) error
	for _, name := range sortedKeys(in.R.Spec.Services) {
		if c := in.R.Spec.Services[name].Image; c.Set() && c.Input == key {
			check = chainChecks(check, func(v string) error {
				if _, ok := c.Choices[v]; !ok {
					return fmt.Errorf("%q chooses no image of %s (services.%s.image.choices: %s)", v, name, name, strings.Join(c.Values(), ", "))
				}
				return nil
			})
		}
	}
	return check
}

// runImages are the keys of images: an install with the recorded values get returns runs, sorted:
// the image of each compose service of no profile or of a profile on (the chosen one where an
// input chooses it), and the hooks' and handoffs' images. An install pulls these alone; every
// key's ${STOWAGE_IMAGE_<KEY>} is still recorded, so a profile or a choice turned on later is
// pulled by the start that runs it. A recorded value choosing no image is refused (a release run
// with a value another release recorded: a rollback's, a hand edit's).
func (in *Installer) runImages(get func(string) string) ([]string, error) {
	s := in.R.Spec
	svcs, err := lint.ServiceImages(in.R.Compose, s.ImageNames())
	if err != nil {
		return nil, err
	}
	on := strings.Split(get(ProfilesVar), ",")
	chosen := s.Chosen(get)
	for _, name := range sortedKeys(s.Services) {
		if c := s.Services[name].Image; c.Set() {
			if _, ok := chosen[name]; !ok {
				return nil, fmt.Errorf("%s: %q chooses no image of %s (services.%s.image.choices: %s): a re-run of the install, `%s --set %s=<value>`, chooses one",
					c.Input, get(c.Input), name, name, strings.Join(c.Values(), ", "), in.rerunCmd(), c.Input)
			}
		}
	}
	out := slices.Clone(s.HookImages())
	for _, name := range sortedKeys(svcs) {
		si := svcs[name]
		if len(si.Profiles) > 0 && !slices.ContainsFunc(si.Profiles, func(p string) bool { return slices.Contains(on, p) }) {
			continue
		}
		k := si.Key
		if ch, ok := chosen[name]; ok {
			k = ch.Image
		}
		if k != "" && !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out, nil
}

// chosenServices are the compose override's entries for the services whose image an input
// chooses: the chosen image, and the NVIDIA device reservation for a choice asking for a GPU.
func chosenServices(chosen map[string]spec.Choice) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, name := range sortedKeys(chosen) {
		ch := chosen[name]
		svc := map[string]any{"image": "${" + ImageVar(ch.Image) + "}"}
		if ch.GPU {
			svc["deploy"] = map[string]any{"resources": map[string]any{"reservations": map[string]any{
				"devices": []any{map[string]any{"driver": "nvidia", "count": 1, "capabilities": []string{"gpu"}}},
			}}}
		}
		out[name] = svc
	}
	return out
}

// k8sChosen is the chart's stowage.services: by service whose image an input chooses, the chosen
// key of images: (resolved through stowage.images) and whether it asks for a GPU.
func k8sChosen(chosen map[string]spec.Choice) map[string]any {
	out := map[string]any{}
	for name, ch := range chosen {
		out[name] = map[string]any{"image": ch.Image, "gpu": ch.GPU}
	}
	return out
}

// picks reports whether input key picks a service's table or chooses its image: its value is the
// release's to judge, and a rollback takes back the one the previous release ran with.
func (in *Installer) picks(key string) bool {
	return in.tablePick(key) != nil || in.imagePick(key) != nil
}

// k8sChosenOrRefuse is what each service whose image an input chooses runs on Kubernetes, by the
// values env holds; a value choosing no image (one a kept Secret holds from another release) is
// refused before helm runs, naming the input to give.
func (in *Installer) k8sChosenOrRefuse(env map[string]string) (map[string]spec.Choice, error) {
	s := in.R.Spec
	chosen := s.Chosen(func(k string) string { return env[k] })
	for _, name := range sortedKeys(s.Services) {
		if c := s.Services[name].Image; c.Set() {
			if _, ok := chosen[name]; !ok {
				return nil, refuse(fmt.Sprintf("give it: --set %s=<%s>", c.Input, strings.Join(c.Values(), "|")),
					"%s: %q chooses no image of %s (services.%s.image.choices: %s)", c.Input, env[c.Input], name, name, strings.Join(c.Values(), ", "))
			}
		}
	}
	return chosen, nil
}
