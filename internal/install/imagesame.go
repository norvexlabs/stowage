package install

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// startConfig is how an image starts. The engine's config is read whole: a field the image leaves
// out is absent there, which a template naming it refuses.
type startConfig struct {
	Entrypoint  []string
	Cmd         []string
	Env         []string
	WorkingDir  string
	User        string
	StopSignal  string
	Healthcheck *v1.HealthConfig
}

// started is what an image runs: its layers (an engine checks each against its diff ID) and how
// it starts. It names an image whichever store holds it: an archive a classic image store saved
// gets, once loaded in a containerd one, a manifest no registry published, whose digest is its ID.
type started struct {
	ID     string // the engine's; "" for a config's
	Layers []string
	Config startConfig
}

// startedOf is what the image whose config is cf runs.
func startedOf(cf *v1.ConfigFile) started {
	c := cf.Config
	s := started{Config: startConfig{c.Entrypoint, c.Cmd, c.Env, c.WorkingDir, c.User, c.StopSignal, c.Healthcheck}}
	for _, d := range cf.RootFS.DiffIDs {
		s.Layers = append(s.Layers, d.String())
	}
	return s
}

// sameLayers and sameStart compare two images, their IDs aside. An image without a layer is none.
func (s started) sameLayers(o started) bool {
	return len(s.Layers) > 0 && slices.Equal(s.Layers, o.Layers)
}

func (s started) sameStart(o started) bool {
	a, b := s.Config, o.Config
	return slices.Equal(a.Entrypoint, b.Entrypoint) && slices.Equal(a.Cmd, b.Cmd) && slices.Equal(a.Env, b.Env) &&
		a.WorkingDir == b.WorkingDir && a.User == b.User && a.StopSignal == b.StopSignal && reflect.DeepEqual(a.Healthcheck, b.Healthcheck)
}

// inspectStarted asks the engine what the image ref runs.
func (in *Installer) inspectStarted(ctx context.Context, ref string) (started, error) {
	var s started
	out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"image", "inspect", "--format",
		`{"ID":{{json .Id}},"Layers":{{json .RootFS.Layers}},"Config":{{json .Config}}}`, ref}})
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return s, fmt.Errorf("docker image inspect %s: %w", ref, err)
	}
	return s, nil
}

// sameImage reports whether the image im names in the engine, whose ID is none the release
// records, is the release's all the same: it runs what the config the release's manifest names
// runs. False without that config (im.config).
func (in *Installer) sameImage(ctx context.Context, im image) (bool, error) {
	if len(im.config) == 0 {
		return false, nil
	}
	cf, err := v1.ParseConfigFile(bytes.NewReader(im.config))
	if err != nil {
		return false, err
	}
	have, err := in.inspectStarted(ctx, im.ref)
	if err != nil {
		return false, err
	}
	want := startedOf(cf)
	return have.sameLayers(want) && have.sameStart(want), nil
}
