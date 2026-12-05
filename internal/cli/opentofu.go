package cli

import (
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/publish"
)

// openTofuCmd groups the OpenTofu module packages made outside a project's release.
func openTofuCmd(o *options) *cobra.Command {
	root := &cobra.Command{Use: "opentofu", Short: "OpenTofu module packages outside a project's release"}
	var ca string
	push := &cobra.Command{
		Use:   "push DIR <host>/<repository>:<tag>",
		Short: "Package DIR as an OpenTofu module package and push it under the tag; prints its reference by digest",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, f := range testReleaseFlags {
				if cmd.Flags().Changed(f) {
					return fmt.Errorf("--%s: opentofu push reads no project; remove it", f)
				}
			}
			tag, err := moduleTag(args[1])
			if err != nil {
				return err
			}
			reg, err := o.loginClient(ca)
			if err != nil {
				return err
			}
			res, err := publish.PushModule(cmd.Context(), reg, args[0], tag)
			if err != nil {
				return err
			}
			if o.json {
				return o.emitJSON(res)
			}
			verb := "pushed"
			if !res.Pushed {
				verb = "already held by the tag"
			}
			fmt.Fprintf(o.err, "%s: %s\n", res.Tag, verb)
			fmt.Fprintln(o.out, res.Reference)
			return nil
		},
	}
	push.Flags().StringVar(&ca, "registry-ca", "", "the CA the registry's certificate chains to, a PEM file, besides the system's")
	push.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	root.AddCommand(push)
	return root
}

// moduleTag reads <host>/<repository>:<tag>, its tag written out (strict validation): a package is
// pushed under a tag named, never latest by default, and never by digest (what push answers).
func moduleTag(ref string) (name.Tag, error) {
	t, err := name.NewTag(ref, name.StrictValidation)
	if err != nil {
		return name.Tag{}, fmt.Errorf("%q: want <host>/<repository>:<tag>: %w", ref, err)
	}
	return t, nil
}
