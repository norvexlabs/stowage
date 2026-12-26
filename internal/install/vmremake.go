package install

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sigverify"
)

// RemakeDiskSet answers `vm seed --disk-only` on the VM itself: the disk set a VM of the release this
// OS carries boots on platform, which a destroy asks before the VM goes. The OS's own manifest names
// no disk (they are made of the OS), so the release is read from the registry: the mirror given
// (--registry), else the one the install reads. What a VM is made with beside its disk (the app's
// space, the disk's whole size, a cloud's image) is the operator's installer's to say: the spec an OS
// carries leaves it out (Spec.BundleView).
func (in *Installer) RemakeDiskSet(ctx context.Context, platform string) (*VMDiskSet, error) {
	env, err := ReadEnvFile(in.path(envName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, in.noInstall(in.O.Dir)
	}
	if err != nil {
		return nil, err
	}
	channel, _ := env.Get(ChannelVar)
	recorded, _ := env.Get("STOWAGE_REGISTRY")
	prefix := strings.TrimSuffix(cmp.Or(in.O.Registry, recorded, in.R.Spec.Registry.Prefix), "/")
	c, err := in.registryClient(prefix)
	if err != nil {
		return nil, err
	}
	m, unread, err := in.publishedSelf(ctx, c, prefix, channel)
	// known is err, a refusal ("none is there") only when every manifest that may say otherwise was
	// read: else a plain error, "not known".
	known := func(err error) error {
		_, refused := ExitRefusal(err)
		switch {
		case refused && unread != nil:
			return fmt.Errorf("%v; and a release of %s could not be read: %v", err, prefix, unread)
		case errors.As(err, new(*release.NeedsError)):
			return fmt.Errorf("%v", err)
		}
		return err
	}
	if err != nil {
		return nil, known(err)
	}
	r := *in.R
	r.Manifest = m
	published := &Installer{R: &r, O: in.O}
	published.O.Registry = prefix
	if ca := in.path(RegistryCAFile); published.O.RegistryCA == "" && fileExists(ca) {
		published.O.RegistryCA = ca // a seed reads the CA given alone (givenCA)
	}
	d, err := published.SeedDiskSet(ctx, platform)
	if err != nil {
		return nil, known(err)
	}
	d.AppGiB = 0
	for k, disk := range d.Disk {
		disk.DiskGiB, disk.CloudImage = 0, ""
		d.Disk[k] = disk
	}
	return d, nil
}

// publishedSelf is the release this OS carries as the registry at prefix holds it, signed by a key
// the OS trusts: on channel, the one the install follows, else on another (an install may follow a
// channel its release was not published on). A yanked one is taken: a yank keeps the disks. A manifest
// this Stowage cannot read is passed over; unless the channel followed holds the OS's release, it may be
// that release, rewritten by a later Stowage's yank: unread is then its error.
func (in *Installer) publishedSelf(ctx context.Context, c *registry.Client, prefix, channel string) (m *release.Manifest, unread error, err error) {
	name, own := in.R.Spec.Name, in.R.Manifest
	trust, err := trusted("the OS's "+in.R.Ctl(), in.R.Keys)
	if err != nil {
		return nil, nil, err
	}
	read, err := readReleases(ctx, c, prefix, name, "", func(err error) bool {
		return errors.As(err, new(foreignManifest)) || errors.As(err, new(*release.NeedsError))
	})
	if err != nil {
		return nil, nil, err
	}
	on := map[string]bool{}
	for i, m := range read.ms {
		unread, read.errs[i] = cmp.Or(unread, read.errs[i]), nil // passed over
		// Under its own tag alone, as pick counts it: a pointer or a held mark is no publication.
		if m != nil && m.Tag == read.tags[i] && m.Name == name && m.Revision == own.Revision && isVersion(m, own.ProjectVersion) {
			on[m.Channel] = true
		}
	}
	channels := slices.Sorted(maps.Keys(on))
	if on[channel] {
		unread = nil
		channels = append([]string{channel}, channels...)
	}
	refused := refuse("give --registry a registry that holds it", "%s %s (revision %d), the release this OS carries, is not in %s", name, own.ProjectVersion, own.Revision, read.repo)
	for i, ch := range channels {
		p, err := read.pick(ctx, c, name, ch, own.ProjectVersion, own.Revision, trust, installTrustee, in.O.logf)
		if err == nil {
			return p.m, unread, nil
		}
		if !errors.Is(err, sigverify.ErrUnsigned) {
			return nil, nil, err
		}
		if i == 0 {
			refused = err
		}
	}
	return nil, unread, refused
}

// remakeCommand is the VM's own `vm seed --json --disk-only`, the operator's command of that name.
func remakeCommand(in *Installer, prepare func() error, mirror *string, stdout io.Writer) *cobra.Command {
	vm := &cobra.Command{
		Use:   "vm",
		Short: "Whether this VM can be made again from the registry",
		Args:  cobra.NoArgs,
	}
	var platform string
	var diskOnly, asJSON bool
	seed := &cobra.Command{
		Use:   "seed",
		Short: "Print the disk set a VM of --platform of this release boots, as the registry holds it (as root)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			d, err := func() (*VMDiskSet, error) {
				if err := prepare(); err != nil {
					return nil, err
				}
				in.O.Out = in.O.Log
				return in.RemakeDiskSet(cmd.Context(), platform)
			}()
			if err != nil {
				return printStatusRefused(stdout, err)
			}
			return printJSON(stdout, d)
		},
	}
	f := seed.Flags()
	f.StringVar(&platform, "platform", "", "the platform the VM runs on, as `vm seed --platform` names it")
	f.StringVar(mirror, "registry", "", "a registry prefix to read, a mirror (default: the install's)")
	f.BoolVar(&diskOnly, "disk-only", false, "print the disk set alone (required: the operator's installer writes a seed)")
	f.BoolVar(&asJSON, "json", false, "print it as one JSON object (required: it is for a program)")
	for _, r := range []string{"platform", "disk-only", "json"} {
		_ = seed.MarkFlagRequired(r)
	}
	vm.AddCommand(seed)
	return vm
}
