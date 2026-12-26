package cli

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/publish"
)

// partFlags are the flags of a command that takes other jobs' parts.
func (o *options) partFlags(c *cobra.Command) {
	c.Flags().Var((*partsDir)(&o.from), "parts", "a directory of parts other jobs made (stowage build, stowage inspect), one directory each")
	c.Flags().StringArrayVar(&o.expect, "expect", nil, "NODE=DIGEST a job printed for the part it made, NODE= for one that made none (repeatable; every part of --parts is named by one)")
}

// partsDir is --parts' value. An empty one (a variable unset in a script) is refused: without parts,
// ship runs the project's code in the job that signs.
type partsDir string

func (d *partsDir) String() string { return string(*d) }
func (d *partsDir) Type() string   { return "string" }
func (d *partsDir) Set(s string) error {
	if s == "" {
		return errors.New("it is empty, and names no directory of parts")
	}
	*d = partsDir(s)
	return nil
}

var partDigest = regexp.MustCompile(`^(sha256:[0-9a-f]{64})?$`)

// readParts opens --parts's parts, each the one --expect names; none without --parts.
func (o *options) readParts() error {
	if o.from == "" {
		if len(o.expect) > 0 {
			return errors.New("--expect names a part of --parts, which is not given")
		}
		return nil
	}
	want := map[string]string{}
	for _, e := range o.expect {
		n, d, ok := strings.Cut(e, "=")
		if !ok || n == "" || !partDigest.MatchString(d) {
			return fmt.Errorf("--expect %q is not NODE=sha256:<digest>, nor NODE= for a job that made no part", e)
		}
		if _, twice := want[n]; twice {
			return fmt.Errorf("--expect names %s twice", n)
		}
		want[n] = d
	}
	ps, err := publish.OpenParts(o.from, want, o.buildVersion)
	if err != nil {
		return fmt.Errorf("--parts: %w", err)
	}
	o.parts = ps
	return nil
}

// shipParts publishes the release other jobs built, running none of the project's code.
func (o *options) shipParts(ctx context.Context, disks bool) error {
	p, err := o.open()
	if err != nil {
		return err
	}
	if p.Spec.Version.Scheme.Name == "command" {
		return errCommandScheme
	}
	pub, err := o.publisher(ctx, p, writeAccess)
	if err != nil {
		return err
	}
	so, err := pub.UseParts(o.parts)
	if err != nil {
		return fmt.Errorf("--parts: %w", err)
	}
	so.Disks = disks || slices.ContainsFunc(o.expect, func(e string) bool {
		return strings.HasPrefix(e, publish.NodeDisk("")) && !strings.HasSuffix(e, "=")
	})
	if err := o.monthGuard(ctx, pub, p, so.Channel, so.Version); err != nil {
		return err
	}
	r, err := pub.Ship(ctx, so)
	return o.shipped(p, pub, r, err)
}

// promoteParts publishes on the channel to the release the part release names, running none of the
// project's code.
func (o *options) promoteParts(cmd *cobra.Command, to string) error {
	for _, f := range []string{"from", "revision"} {
		if cmd.Flags().Changed(f) {
			return fmt.Errorf("--%s: the part %s holds the channel and the revision to promote", f, publish.NodeRelease)
		}
	}
	p, err := o.open()
	if err != nil {
		return err
	}
	if p.Spec.Version.Scheme.Name == "command" {
		return errCommandScheme
	}
	if _, ok := p.Spec.Channels[to]; !ok {
		return fmt.Errorf("channel %q is not declared (%s)", to, strings.Join(p.Spec.ChannelNames(), ", "))
	}
	pub, err := o.publisher(cmd.Context(), p, writeAccess)
	if err != nil {
		return err
	}
	so, err := pub.UseParts(o.parts)
	if err != nil {
		return fmt.Errorf("--parts: %w", err)
	}
	r, err := pub.Promote(cmd.Context(), so.Version, so.Channel, to, so.Revision)
	o.log().Finish(err)
	return o.shipped(p, pub, r, err)
}

// errCommandScheme refuses to publish parts under a scheme that is the project's program.
var errCommandScheme = errors.New("version.scheme: command: the job that signs a release runs none of the project's code, and a scheme is asked as it publishes: use a built-in scheme, or publish in one job (without --parts)")

// partRun is the ship a job makes a part of: the project, its publisher and the options.
type partRun struct {
	channel, tag, out string
	revision          int
}

func (r *partRun) flags(o *options, c *cobra.Command) {
	c.Flags().StringVar(&r.out, "out", "", "the directory the parts are written in, one directory each")
	c.Flags().StringVar(&r.channel, "channel", "", "channel (default: the one that moves latest, else the first; with the part release, its own)")
	c.Flags().IntVar(&r.revision, "revision", 1, "package revision (with the part release, its own)")
	o.partFlags(c)
}

// open reads what c's flags ask: the version, channel and revision are the part release's when it
// is given, else the tree's and the flags'.
func (r *partRun) open(c *cobra.Command, o *options, a access) (*project.Project, *publish.Publisher, publish.ShipOptions, error) {
	var so publish.ShipOptions
	fail := func(err error) (*project.Project, *publish.Publisher, publish.ShipOptions, error) {
		return nil, nil, so, err
	}
	if r.out == "" {
		return fail(errors.New("--out is required: the directory the parts are written in"))
	}
	if _, err := o.recipeCache(); err != nil {
		return fail(err)
	}
	if err := o.readParts(); err != nil {
		return fail(err)
	}
	given := o.parts.Node(publish.NodeRelease) != nil
	if given {
		if err := noReleaseFlags(c); err != nil {
			return fail(err)
		}
		p, err := o.open()
		if err != nil {
			return fail(err)
		}
		pub, err := o.publisher(c.Context(), p, a)
		if err != nil {
			return fail(err)
		}
		so, err = pub.UseRelease(o.parts)
		return p, pub, so, err
	}
	p, v, err := o.releaseVersion()
	if err != nil {
		return fail(err)
	}
	so = publish.ShipOptions{Version: v, Channel: r.channel, Revision: r.revision}
	if so.Channel == "" {
		so.Channel = defaultChannel(p.Spec.Channels, p.Spec.ChannelNames())
	}
	if c.Flags().Changed("tag") {
		if so.Revision, err = tagRevision(p, v, r.tag); err != nil {
			return fail(err)
		}
	}
	pub, err := o.publisher(c.Context(), p, a)
	return p, pub, so, err
}

// noReleaseFlags refuses the flags whose values the part release holds.
func noReleaseFlags(c *cobra.Command) error {
	for _, f := range []string{"channel", "revision", "tag"} {
		if c.Flags().Changed(f) {
			return fmt.Errorf("--%s: the part %s holds the channel and the revision: give them to `stowage build %s`", f, publish.NodeRelease, publish.NodeRelease)
		}
	}
	return nil
}

// tagRevision is the package revision version v is released at from the git tag tag; it refuses a tag
// no release of v is signed from.
func tagRevision(p *project.Project, v, tag string) (int, error) {
	id, err := providers.SigningIdentity(p.Spec.Signing)
	if err != nil {
		return 0, fmt.Errorf("signing: %w", err)
	}
	if id == nil {
		return 0, errors.New("--tag: signing's cosign-keyless names the form of the release tags, and it is not listed")
	}
	r, ok := id.Revision(v, tag)
	if !ok {
		return 0, fmt.Errorf("--tag: the tree is at version %s, released from the tag %s (or %s for its revision 2), not %q", v, id.GitTag(v, 1), id.GitTag(v, 2), tag)
	}
	return r, nil
}

func buildCmd(o *options) *cobra.Command {
	var r partRun
	c := &cobra.Command{
		Use:   "build NODE… --out DIR",
		Short: "Build parts of a release for another job to publish (ship --parts), writing nothing to the registry",
		Long: `Build parts of a release for another job to publish (ship --parts), writing nothing to the registry.

NODE is release (its version and changelog, once lint passes), image/<name>, os-bundle or
disk/<format>. Each part is a directory of DIR; what a node needs of another job's comes
with --parts and --expect. Standard output is a line per part, "NODE DIGEST": none for an
artifact the registry already holds.`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, nodes []string) error {
			release := slices.Contains(nodes, publish.NodeRelease)
			if cmd.Flags().Changed("tag") && !release {
				return fmt.Errorf("--tag is of `stowage build %s`", publish.NodeRelease)
			}
			if release {
				if err := o.lintGate(); err != nil {
					return err
				}
			}
			p, pub, so, err := r.open(cmd, o, buildAccess)
			if err != nil {
				return err
			}
			if release {
				if err := o.monthGuard(cmd.Context(), pub, p, so.Channel, so.Version); err != nil {
					return err
				}
			}
			made, err := pub.Build(cmd.Context(), so, nodes, r.out)
			o.log().Finish(err)
			if err != nil {
				return err
			}
			return publish.Made(o.out, made)
		},
	}
	r.flags(o, c)
	c.Flags().StringVar(&r.tag, "tag", "", "release: the git tag it is released from, refused unless it is this version's (signing's cosign-keyless); it gives the revision")
	c.MarkFlagsMutuallyExclusive("tag", "revision")
	return c
}

func inspectCmd(o *options) *cobra.Command {
	var r partRun
	c := &cobra.Command{
		Use:   "inspect --parts DIR --expect NODE=DIGEST… --out DIR",
		Short: "Make the SBOMs of a release's parts, and judge their Go programs, for another job to sign (ship --parts)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, pub, so, err := r.open(cmd, o, inspectAccess)
			if err != nil {
				return err
			}
			d, err := pub.Inspect(cmd.Context(), so, r.out)
			o.log().Finish(err)
			if err != nil {
				return err
			}
			return publish.Made(o.out, map[string]string{publish.NodeInspect: d})
		},
	}
	r.flags(o, c)
	return c
}
