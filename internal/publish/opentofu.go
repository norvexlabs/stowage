package publish

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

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
	h, err := p.Registry.PutManifest(ctx, repo, registry.Manifest{
		ArtifactType: tofupkg.ArtifactType,
		Config:       registry.Blob{MediaType: tofupkg.ConfigMediaType, Data: []byte("{}")},
		// Titled, so a tool pulling it by its layers' titles (oras) writes it as a file.
		Layers: []registry.Blob{{MediaType: tofupkg.LayerMediaType, Data: zip,
			Annotations: map[string]string{registry.TitleAnnotation: p.imageName("opentofu") + ".zip"}}},
		Annotations: map[string]string{registry.InputsAnnotation: a.key},
	}, nil)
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
