package install

import (
	"context"
	"errors"
	"fmt"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/tofupkg"
)

// Fetched is `stowage fetch … opentofu DIR --json`: the release resolved as `resolve` resolves it,
// and its OpenTofu package, by digest, unpacked in Dir.
type Fetched struct {
	Format  int     `json:"format"` // MachineFormat
	Name    string  `json:"name"`
	Release Version `json:"release"`
	Channel string  `json:"channel"`
	// OpenTofu is <prefix>/<name>-opentofu@sha256:…, the package the release manifest names.
	OpenTofu string `json:"opentofu"`
	// Dir is the directory it was unpacked in, as given.
	Dir string `json:"dir"`
	// SignedBy is the KeyID of the given key whose signature the release carries.
	SignedBy string `json:"signed_by"`
	Yanked   bool   `json:"yanked"`
	// YankReason is the yank's reason, for the text output; never in the JSON.
	YankReason string `json:"-"`
}

// FetchArtifacts are the artifacts `stowage fetch` fetches.
var FetchArtifacts = []string{"opentofu"}

// Fetch resolves the release q asks for as Resolve does (its refusals and failures), then reads
// the OpenTofu package its manifest names, by that digest — the signed manifest is what vouches
// for it — and unpacks it into dir, which must not exist yet (its parent must). It refuses
// (Refused) a release published without a package, and a dir Writable refuses; the package
// missing from the registry or not one is a failure.
func Fetch(ctx context.Context, c *registry.Client, q ResolveRequest, dir string) (*Fetched, error) {
	r, err := resolveRelease(ctx, c, q)
	if err != nil {
		return nil, err
	}
	m := r.p.m
	if m.Artifacts.OpenTofu == "" {
		return nil, refuse("choose a release of a project that declares opentofu, published by a Stowage that publishes it", "%s %s (revision %d, %s) was published without an OpenTofu package", r.name, m.ProjectVersion, m.Revision, m.Tag)
	}
	// Checked before anything is read: Extract checks again as it writes, dir made since refused.
	if err := tofupkg.Writable(dir); err != nil {
		return nil, notWritable(err)
	}
	// The key that signed, before anything the release names is read.
	by, err := r.signedBy(ctx, c, q.Keys)
	if err != nil {
		return nil, err
	}
	ref, err := c.Digest(r.prefix+"/"+r.name+openTofuSuffix, m.Artifacts.OpenTofu)
	if err != nil {
		return nil, err
	}
	zip, err := c.GetPackage(ctx, ref, tofupkg.ArtifactType, tofupkg.LayerMediaType, tofupkg.MaxSize)
	if err != nil {
		return nil, err
	}
	if zip == nil {
		return nil, fmt.Errorf("%s %s (revision %d, %s): its OpenTofu package %s is not in the registry", r.name, m.ProjectVersion, m.Revision, m.Tag, ref)
	}
	if err := tofupkg.Extract(zip, dir); err != nil {
		return nil, notWritable(fmt.Errorf("%s: %w", ref, err))
	}
	res := &Fetched{Format: MachineFormat, Name: r.name, Release: Version{m.ProjectVersion, m.Revision}, Channel: r.channel,
		OpenTofu: ref.String(), Dir: dir, SignedBy: by, Yanked: m.Yanked != nil}
	if m.Yanked != nil {
		res.YankReason = m.Yanked.Reason
	}
	return res, nil
}

// notWritable is err as a refusal with its fix when it is (or wraps) a directory Writable refuses;
// any other error as it is.
func notWritable(err error) error {
	if nw, ok := errors.AsType[*tofupkg.NotWritable](err); ok {
		return refuse(nw.Fix, "%s", nw.Reason)
	}
	return err
}
