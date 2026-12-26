package cli

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/install"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/ui"
)

// resolveCmd answers which installer a version's release names, its signature checked against the
// keys given, read from the registry alone: no project, no install.
func resolveCmd(o *options) *cobra.Command {
	var keys []string
	var q install.ResolveRequest
	var ca, after string
	c := &cobra.Command{
		Use:   "resolve <prefix>/<name>-installer <version>|latest --key FILE [--key FILE]… | resolve <prefix>/<name>-installer --after V --channel C --key FILE…",
		Short: "Resolve a release's version to its installer's digest, or list a channel's releases after a version, signatures checked against the keys given",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("after") {
				return resolveAfter(cmd, o, &q, keys, ca, after, args)
			}
			if len(args) != 2 {
				return fmt.Errorf("give a version (or %s), or --after V to list the releases after one", install.Latest)
			}
			c, err := releaseClient(cmd, o, "resolve", &q, keys, ca, args)
			if err != nil {
				return err
			}
			wait := o.log().Spin("resolving the release on the registry")
			res, err := install.Resolve(cmd.Context(), c, q)
			wait.Stop()
			if err != nil {
				return refusedExit(o, err)
			}
			if o.json {
				return o.emitJSON(res)
			}
			out := ui.New(o.out, false)
			fmt.Fprintln(o.out, out.Heading(fmt.Sprintf("%s %s (revision %d), channel %s", res.Name, res.Release.Version, res.Release.Revision, res.Channel)))
			out.Field(10, "installer", res.Installer)
			if res.OpenTofu != "" {
				out.Field(10, "opentofu", res.OpenTofu)
			}
			if res.StowageVersion != "" {
				out.Field(10, "stowage", res.StowageVersion)
			}
			out.Field(10, "signed by", res.SignedBy)
			if res.Yanked {
				out.Field(10, "yanked", out.Warn(res.YankReason))
			}
			if res.Changelog != "" {
				fmt.Fprintf(o.out, "\n%s\n", strings.TrimRight(res.Changelog, "\n"))
			}
			return nil
		},
	}
	releaseFlags(c, o, &q, &keys, &ca)
	c.Flags().StringVar(&after, "after", "", "list the releases of --channel after this version instead, in the release scheme's order (the version itself left out)")
	return c
}

// resolveAfter is `resolve --after V`: the releases of a channel after V, each signed by a key
// given; a version argument, --revision and --allow-yanked are refused with it (each version's
// latest signed revision is listed, a yanked one marked).
func resolveAfter(cmd *cobra.Command, o *options, q *install.ResolveRequest, keys []string, ca, after string, args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("--after %s lists the releases after it: give the installer repository alone, no version", after)
	}
	for _, f := range []string{"revision", "allow-yanked"} {
		if cmd.Flags().Changed(f) {
			return fmt.Errorf("--%s: --after lists each version's latest signed revision, a yanked one marked; remove it", f)
		}
	}
	if after == "" || after == install.Latest {
		return fmt.Errorf("--after %q: give the version the list starts after", after)
	}
	c, err := releaseClient(cmd, o, "resolve", q, keys, ca, []string{args[0], after})
	if err != nil {
		return err
	}
	wait := o.log().Spin("reading the channel's releases on the registry")
	list, err := install.ResolveAfter(cmd.Context(), c, *q)
	wait.Stop()
	if err != nil {
		return refusedExit(o, err)
	}
	if o.json {
		return o.emitJSON(list)
	}
	if len(list.Releases) == 0 {
		fmt.Fprintf(o.out, "%s: nothing after %s on %s\n", list.Name, list.After, list.Channel)
		return nil
	}
	for _, r := range list.Releases {
		mark := ""
		if r.Yanked {
			mark = "  " + ui.New(o.out, false).Warn("yanked")
		}
		fmt.Fprintf(o.out, "%s %s (revision %d)%s\n", list.Name, r.Version, r.Revision, mark)
	}
	return nil
}

// releaseFlags are the flags of the commands that pick a release from the registry alone
// (resolve, fetch).
func releaseFlags(c *cobra.Command, o *options, q *install.ResolveRequest, keys *[]string, ca *string) {
	c.Flags().StringArrayVar(keys, "key", nil, "what the release must be signed by: a public key (PEM file) or a release workflow's identity (JSON file); repeat it for each one trusted (required)")
	c.Flags().StringVar(&q.Channel, "channel", "", "the channel (default: the one channel holding the version; required with latest and --after)")
	c.Flags().IntVar(&q.Revision, "revision", 0, "the package revision (default: the latest signed one)")
	c.Flags().StringVar(ca, "registry-ca", "", "the CA the registry's certificate chains to, a PEM file, besides the system's")
	c.Flags().BoolVar(&q.AllowYanked, "allow-yanked", false, "take a yanked release too (yanked: true) instead of refusing it")
	c.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	_ = c.MarkFlagRequired("key")
}

// testReleaseFlags are the root's flags of a test release, which a command reading no project
// refuses.
var testReleaseFlags = []string{"test-registry", "test-key", "test-public-key", "shapes", "test-push", "test-pull"}

// releaseClient checks a release command's flags and its first two arguments (the installer
// repository and the version) into q, and returns the registry client it reads with: the Docker
// configuration's login, trusting --registry-ca besides the system's CAs.
func releaseClient(cmd *cobra.Command, o *options, verb string, q *install.ResolveRequest, keys []string, ca string, args []string) (*registry.Client, error) {
	for _, f := range testReleaseFlags {
		if cmd.Flags().Changed(f) {
			return nil, fmt.Errorf("--%s: %s publishes nothing and trusts --key alone; remove it", f, verb)
		}
	}
	if q.Revision < 0 || (cmd.Flags().Changed("revision") && q.Revision == 0) {
		return nil, fmt.Errorf("--revision %d: a revision is 1 or more", q.Revision)
	}
	q.Installer, q.Version = args[0], args[1]
	_, _, err := install.SplitInstaller(q.Installer)
	if err != nil {
		return nil, err
	}
	if q.Keys, err = resolveKeys(keys); err != nil {
		return nil, err
	}
	return o.loginClient(ca)
}

// loginClient is a registry client with the Docker configuration's login, trusting ca (a PEM
// file, --registry-ca) besides the system's CAs when given.
func (o *options) loginClient(ca string) (*registry.Client, error) {
	opts := append(slices.Clip(o.registryOpts), registry.WithLog(o.log()))
	if ca != "" {
		pem, err := registry.ReadCA(ca)
		if err != nil {
			return nil, fmt.Errorf("--registry-ca: %w", err)
		}
		pool, err := registry.CertPool(pem)
		if err != nil {
			return nil, fmt.Errorf("--registry-ca %s: %w", ca, err)
		}
		opts = append(opts, registry.WithRootCAs(pool))
	}
	login := o.login
	if login == nil {
		login = authn.DefaultKeychain
	}
	return registry.New(login, opts...), nil
}

// refusedExit prints a refusal (install.Refused) with its fix and exits with ExitRefused; any
// other error is returned as is.
func refusedExit(o *options, err error) error {
	r, ok := install.ExitRefusal(err)
	if !ok {
		return err
	}
	p := ui.New(o.err, o.json)
	p.ErrorLine("stowage:", r.Reason)
	if r.Fix != "" {
		fmt.Fprintf(o.err, "%s %s %s\n", p.Error("stowage:"), p.Heading("to go on:"), r.Fix)
	}
	return ExitError{Code: install.ExitRefused}
}

// resolveKeys are the public keys and workflow identities in files, each named by its path, refused
// unless each is one.
func resolveKeys(files []string) (map[string][]byte, error) {
	if len(files) == 0 {
		return nil, errors.New("--key is required: the public key the project signs its releases with, or its release workflow's identity")
	}
	pems := map[string][]byte{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("--key: %w", err)
		}
		pems[f] = b
	}
	if _, err := sigverify.New(pems); err != nil {
		return nil, fmt.Errorf("--key: %w", err)
	}
	return pems, nil
}
