package lint

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/testutil"
)

// Each rule of services.<name>.image fires on a mutation of examples/stateless, which declares a
// GPU choice and is clean (the positive control); the kairos rule on examples/full.
func TestEachImageChoiceRuleFires(t *testing.T) {
	t.Parallel()
	const choice = "image: { input: SERVER_DEVICE, choices: { cpu: { image: server }, gpu: { image: server-gpu, gpu: true } } }"
	const input = `{ key: SERVER_DEVICE, prompt: "What the server runs on (cpu, or gpu: an NVIDIA GPU)", default: cpu }`
	for _, c := range []struct{ name, file, old, new, want string }{
		{"input unknown", specFile, "input: SERVER_DEVICE,", "input: NO_SUCH,", "services.server.image.input: NO_SUCH is not an input"},
		{"input secret", specFile, input, `{ key: SERVER_DEVICE, prompt: "x", default: cpu, secret: true }`, "services.server.image.input: SERVER_DEVICE is secret"},
		{"input a file", specFile, input, `{ key: SERVER_DEVICE, prompt: "x", default: cpu, type: file }`, "services.server.image.input: SERVER_DEVICE holds a file (type: file): its recorded value is the file's content, never a value this key reads"},
		{"input advanced", specFile, input, `{ key: SERVER_DEVICE, prompt: "x", default: cpu, advanced: true }`, "SERVER_DEVICE is advanced, never asked nor recorded"},
		{"input no default", specFile, input, `{ key: SERVER_DEVICE, prompt: "x" }`, "SERVER_DEVICE has no default and is not required: an empty value chooses no image (one of cpu, gpu)"},
		{"default chooses none", specFile, input, `{ key: SERVER_DEVICE, prompt: "x", default: tpu }`, `SERVER_DEVICE's default "tpu" chooses no image (one of cpu, gpu)`},
		{"input not on kubernetes", specFile, input, `{ key: SERVER_DEVICE, prompt: "x", default: cpu, shapes: [docker] }`, "SERVER_DEVICE is not asked on Kubernetes, which runs the service"},
		{"value not a word", specFile, "gpu: { image: server-gpu", `"g pu": { image: server-gpu`, `services.server.image.choices.g pu: not a value an input chooses an image by`},
		{"image not a key", specFile, "gpu: { image: server-gpu,", "gpu: { image: server-tpu,", `services.server.image.choices.gpu.image: "server-tpu" is not a key of images:`},
		{"compose image none of the choices", "deploy/compose.yaml", "image: ${STOWAGE_IMAGE_SERVER}", "image: ${STOWAGE_IMAGE_SERVER_GPU_NONE}", "services.server.image: server's image in deploy/compose.yaml is \"${STOWAGE_IMAGE_SERVER_GPU_NONE}\", none of its choices': name one of ${STOWAGE_IMAGE_SERVER}, ${STOWAGE_IMAGE_SERVER_GPU}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := testutil.CopyExample(t, "stateless")
			testutil.Edit(t, root, c.file, c.old, c.new)
			errs := strings.Join(errorsOf(run(t, root)), "\n")
			if !strings.Contains(errs, c.want) {
				t.Fatalf("no %q in:\n%s", c.want, errs)
			}
		})
	}
	// The decoding refuses a malformed choice, naming its line.
	for _, c := range []struct{ name, file, old, new, want string }{
		{"choice key", specFile, "gpu: { image: server-gpu, gpu: true }", "gpu: { image: server-gpu, gpus: 1 }", "field gpus not found"},
		{"choice without image", specFile, "gpu: { image: server-gpu, gpu: true }", "gpu: { gpu: true }", "choices.gpu names no image"},
		{"no choices", specFile, choice, "image: { input: SERVER_DEVICE }", "names its input and an image by each of its values"},
		{"a scalar", specFile, choice, "image: server", "an image an input chooses: { input: KEY, choices:"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := testutil.CopyExample(t, "stateless")
			testutil.Edit(t, root, c.file, c.old, c.new)
			_, err := Run(root, filepath.Join(root, specFile), now)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
	t.Run("gpu on kairos", func(t *testing.T) {
		t.Parallel()
		root := testutil.CopyExample(t, "full")
		testutil.Edit(t, root, specFile, "api: { image: api } } }", "api: { image: api, gpu: true } } }")
		errs := strings.Join(errorsOf(run(t, root)), "\n")
		if want := "services.echo-check.image: a choice asks for a GPU, and the kairos shape runs the service"; !strings.Contains(errs, want) {
			t.Fatalf("no %q in:\n%s", want, errs)
		}
	})
}

// An image only a choice names is used, and its input read: neither is warned (the clean
// examples/stateless); without the choice, both are.
func TestImageChoiceUsesItsImageAndInput(t *testing.T) {
	t.Parallel()
	root := testutil.CopyExample(t, "stateless")
	testutil.Edit(t, root, specFile, "\nservices:\n  server: { image: { input: SERVER_DEVICE, choices: { cpu: { image: server }, gpu: { image: server-gpu, gpu: true } } } }", "")
	var all []string
	for _, f := range run(t, root).Findings {
		all = append(all, f.String())
	}
	got := strings.Join(all, "\n")
	for _, want := range []string{"images.server-gpu: used by no compose service and no hook", "SERVER_DEVICE is asked but read by no compose service and no hook"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in:\n%s", want, got)
		}
	}
}
