package cli

import (
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/install"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/sigverify"
)

// resolveCmd answers which installer a version's release names, its signature checked against the
// keys given, read from the registry alone: no project, no install.
func resolveCmd(o *options) *cobra.Command {
	var keys []string
	var q install.ResolveRequest
	var ca string
	c := &cobra.Command{
		Use:   "resolve <prefix>/<name>-installer <version> --key FILE [--key FILE]…",
		Short: "Resolve a release's version to its installer's digest, its signature checked against the keys given",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, f := range []string{"test-registry", "test-key", "test-public-key", "shapes", "test-push", "test-pull"} {
				if cmd.Flags().Changed(f) {
					return fmt.Errorf("--%s: resolve publishes nothing and trusts --key alone; remove it", f)
				}
			}
			if q.Revision < 0 || (cmd.Flags().Changed("revision") && q.Revision == 0) {
				return fmt.Errorf("--revision %d: a revision is 1 or more", q.Revision)
			}
			q.Installer, q.Version = args[0], args[1]
			_, _, err := install.SplitInstaller(q.Installer)
			if err != nil {
				return err
			}
			if q.Keys, err = resolveKeys(keys); err != nil {
				return err
			}
			opts := append(slices.Clip(o.registryOpts), registry.WithLog(o.err))
			if ca != "" {
				pem, err := registry.ReadCA(ca)
				if err != nil {
					return fmt.Errorf("--registry-ca: %w", err)
				}
				pool, err := registry.CertPool(pem)
				if err != nil {
					return fmt.Errorf("--registry-ca %s: %w", ca, err)
				}
				opts = append(opts, registry.WithRootCAs(pool))
			}
			login := o.login
			if login == nil {
				login = authn.DefaultKeychain
			}
			res, err := install.Resolve(cmd.Context(), registry.New(login, opts...), q)
			if r, ok := install.Refusal(err); ok {
				fmt.Fprintf(o.err, "stowage: %s\n", r.Reason)
				if r.Fix != "" {
					fmt.Fprintf(o.err, "stowage: to go on: %s\n", r.Fix)
				}
				return ExitError{Code: install.ExitRefused}
			}
			if err != nil {
				return err
			}
			if o.json {
				return o.emitJSON(res)
			}
			fmt.Fprintf(o.out, "%s %s (revision %d), channel %s\n", res.Name, res.Release.Version, res.Release.Revision, res.Channel)
			fmt.Fprintf(o.out, "installer  %s\n", res.Installer)
			if res.StowageVersion != "" {
				fmt.Fprintf(o.out, "stowage    %s\n", res.StowageVersion)
			}
			fmt.Fprintf(o.out, "signed by  %s\n", res.SignedBy)
			if res.Yanked {
				fmt.Fprintf(o.out, "yanked     %s\n", res.YankReason)
			}
			return nil
		},
	}
	c.Flags().StringArrayVar(&keys, "key", nil, "a public key (PEM file) the release must be signed by; repeat it for each key trusted (required)")
	c.Flags().StringVar(&q.Channel, "channel", "", "the channel (default: the one channel holding the version)")
	c.Flags().IntVar(&q.Revision, "revision", 0, "the package revision (default: the latest signed one)")
	c.Flags().StringVar(&ca, "registry-ca", "", "the CA the registry's certificate chains to, a PEM file, besides the system's")
	c.Flags().BoolVar(&q.AllowYanked, "allow-yanked", false, "resolve a yanked release too (yanked: true) instead of refusing it")
	c.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	_ = c.MarkFlagRequired("key")
	return c
}

// resolveKeys are the public keys in files, each named by its path, refused unless each is one.
func resolveKeys(files []string) (map[string][]byte, error) {
	if len(files) == 0 {
		return nil, errors.New("--key is required: the public key the project signs its releases with")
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
