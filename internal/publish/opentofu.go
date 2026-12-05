package publish

import (
	"context"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tofupkg"
)

// hasOpenTofu reports whether the project publishes an OpenTofu package: it declares opentofu.
func (p *Publisher) hasOpenTofu() bool { return p.Project.Spec.OpenTofu != nil }

func (p *Publisher) openTofuRepo() string {
	return p.Project.Spec.Registry.Prefix + "/" + p.imageName("opentofu")
}

// planOpenTofu plans the OpenTofu package under the release's tag: kept when the tag holds one of
// its inputs, re-tagged from a source release that recorded one, else built and pushed by digest.
// It is signed either way; no tag moves (moveTags does). immutable is the release published under
// the tag on an immutable channel (nil otherwise): it is never republished with another package.
func (p *Publisher) planOpenTofu(ctx context.Context, o ShipOptions, tag string, mutable bool, n graph.Node, sources []*Ref, immutable *Ref) (*artifact, error) {
	t, err := p.Registry.Tag(p.openTofuRepo(), tag)
	if err != nil {
		return nil, err
	}
	a := &artifact{what: "opentofu", tag: t, key: n.Inputs}
	var cands []string
	for _, src := range sources {
		cands = append(cands, src.Manifest.Artifacts.OpenTofu)
	}
	if err := p.planKept(ctx, a, mutable, cands); err != nil {
		return nil, err
	}
	if immutable != nil && (a.action == actBuild || a.digest != immutable.Manifest.Artifacts.OpenTofu) {
		had := immutable.Manifest.Artifacts.OpenTofu
		if had == "" {
			had = "none"
		}
		return nil, fmt.Errorf("opentofu: %s %s is published on the immutable channel %s with the package %s, and it would now differ; publish a new revision (--revision %d)",
			p.Project.Spec.Name, tag, o.Channel, had, o.Revision+1)
	}
	if a.action == actBuild {
		if o.NoBuild {
			return nil, fmt.Errorf("opentofu: no published package has these inputs (%s); the tree differs from the release being promoted", a.key)
		}
		if err := p.buildOpenTofu(ctx, a); err != nil {
			return nil, err
		}
	}
	d, err := p.Registry.Digest(p.openTofuRepo(), a.digest)
	if err != nil {
		return nil, err
	}
	if err := p.ensureSigned(ctx, d); err != nil {
		return nil, fmt.Errorf("opentofu: %w", err)
	}
	return a, nil
}

// buildOpenTofu makes the package — opentofu.dir's files, its roots checked, each module of
// opentofu.modules pulled by digest and vendored at modules/<name> — as one zip, and pushes it by
// digest as an OpenTofu module package annotated with its inputs.
func (p *Publisher) buildOpenTofu(ctx context.Context, a *artifact) error {
	files, err := p.openTofuFiles(ctx)
	if err != nil {
		return err
	}
	zip, err := tofupkg.Build(files)
	if err != nil {
		return fmt.Errorf("opentofu: %w", err)
	}
	repo, err := p.Registry.Repo(p.openTofuRepo())
	if err != nil {
		return err
	}
	h, err := p.Registry.PutManifest(ctx, repo, openTofuManifest(zip, p.imageName("opentofu")+".zip",
		map[string]string{registry.InputsAnnotation: a.key}), nil)
	if err != nil {
		return fmt.Errorf("opentofu: %w", err)
	}
	p.logf("opentofu: push %s", registry.Short(h.String()))
	a.action, a.from, a.digest = actRetag, repo.Digest(h.String()), h.String()
	return nil
}

// openTofuFiles are the package's files: opentofu.dir's, its roots checked as lint checks them,
// and the modules vendored, each pulled by digest with the credentials the pinned upstream images
// are pulled with (the Docker configuration's).
func (p *Publisher) openTofuFiles(ctx context.Context) ([]tofupkg.File, error) {
	o := p.Project.Spec.OpenTofu
	clean, dir, err := spec.ContextDir(p.Project.Root, o.Dir)
	if err != nil {
		return nil, fmt.Errorf("opentofu.dir: %w", err)
	}
	files, err := tofupkg.Files(dir, slices.Sorted(maps.Keys(o.Modules)))
	if err != nil {
		return nil, fmt.Errorf("opentofu.dir: %w", err)
	}
	if errs := tofupkg.CheckRoots(clean, files, slices.Sorted(maps.Keys(o.Modules))); len(errs) > 0 {
		return nil, fmt.Errorf("opentofu.dir: %s: %w (stowage lint lists every one)", clean, errs[0])
	}
	for _, n := range slices.Sorted(maps.Keys(o.Modules)) {
		ref := o.Modules[n]
		if !tofupkg.ModuleRef.MatchString(ref) {
			return nil, fmt.Errorf("opentofu.modules.%s: %q is not an OCI module package by digest", n, ref)
		}
		repo, digest, _ := strings.Cut(ref, "@")
		d, err := p.Upstream.Digest(repo, digest)
		if err != nil {
			return nil, fmt.Errorf("opentofu.modules.%s: %w", n, err)
		}
		zip, err := p.Upstream.GetPackage(ctx, d, tofupkg.ArtifactType, tofupkg.LayerMediaType, tofupkg.MaxSize)
		if err != nil {
			return nil, fmt.Errorf("opentofu.modules.%s: %w", n, err)
		}
		if zip == nil {
			return nil, fmt.Errorf("opentofu.modules.%s: %s does not exist", n, ref)
		}
		mod, err := tofupkg.Unpack(zip)
		if err != nil {
			return nil, fmt.Errorf("opentofu.modules.%s: %s: %w", n, ref, err)
		}
		if files, err = tofupkg.Vendor(files, n, mod); err != nil {
			return nil, fmt.Errorf("opentofu.modules.%s: %w", n, err)
		}
		p.logf("opentofu: vendored %s at modules/%s", ref, n)
	}
	return files, nil
}

// openTofuManifest is an OpenTofu module package's manifest: an empty config and the zip as its
// one layer, titled so a tool pulling it by its layers' titles (oras) writes it as that file.
func openTofuManifest(zip []byte, title string, annotations map[string]string) registry.Manifest {
	return registry.Manifest{
		ArtifactType: tofupkg.ArtifactType,
		Config:       registry.Blob{MediaType: tofupkg.ConfigMediaType, Data: []byte("{}")},
		Layers: []registry.Blob{{MediaType: tofupkg.LayerMediaType, Data: zip,
			Annotations: map[string]string{registry.TitleAnnotation: title}}},
		Annotations: annotations,
	}
}

// ModulePush is what PushModule did: the package's reference by digest, and whether it pushed it
// (false: the tag already held this very package).
type ModulePush struct {
	Reference string `json:"reference"`
	Tag       string `json:"tag"`
	Pushed    bool   `json:"pushed"`
}

// PushModule packages dir as an OpenTofu module package, with the files and refusals of a
// project's package (tofupkg.Files), and pushes it under tag. A tag holding another package is
// refused, one holding this package left as it is. A registry has no compare-and-set: two pushes
// racing on a new tag both write it, the last kept.
func PushModule(ctx context.Context, reg *registry.Client, dir string, tag name.Tag) (ModulePush, error) {
	files, err := tofupkg.Files(dir, nil)
	if err != nil {
		return ModulePush{}, fmt.Errorf("%s: %w", dir, err)
	}
	if !slices.ContainsFunc(files, func(f tofupkg.File) bool {
		return strings.HasSuffix(f.Path, ".tf") || strings.HasSuffix(f.Path, ".tofu")
	}) {
		return ModulePush{}, fmt.Errorf("%s: no .tf or .tofu file; a module package holds OpenTofu modules", dir)
	}
	zip, err := tofupkg.Build(files)
	if err != nil {
		return ModulePush{}, fmt.Errorf("%s: %w", dir, err)
	}
	repo := tag.Context()
	m := openTofuManifest(zip, path.Base(repo.RepositoryStr())+".zip", nil)
	_, h, err := m.Body()
	if err != nil {
		return ModulePush{}, err
	}
	res := ModulePush{Reference: repo.Digest(h.String()).String(), Tag: tag.String()}
	held, err := reg.Head(ctx, tag)
	if err != nil {
		return ModulePush{}, err
	}
	if held != nil {
		if held.Digest != h {
			return ModulePush{}, fmt.Errorf("%s holds another package (%s), and a pushed tag never moves: push this one under a new tag", tag, held.Digest)
		}
		return res, nil
	}
	if _, err := reg.PutManifest(ctx, repo, m, &tag); err != nil {
		return ModulePush{}, err
	}
	res.Pushed = true
	return res, nil
}
