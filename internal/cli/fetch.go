package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/install"
)

// fetchCmd unpacks an artifact of a version's release, its signature checked against the keys
// given, read from the registry alone: no project, no install.
func fetchCmd(o *options) *cobra.Command {
	var keys []string
	var q install.ResolveRequest
	var ca string
	c := &cobra.Command{
		Use:   "fetch <prefix>/<name>-installer <version>|latest opentofu DIR --key FILE [--key FILE]…",
		Short: "Unpack a release's OpenTofu package into DIR, the release's signature checked against the keys given",
		Args:  cobra.ExactArgs(4),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !slices.Contains(install.FetchArtifacts, args[2]) {
				return fmt.Errorf("%q: fetch fetches %s", args[2], strings.Join(install.FetchArtifacts, ", "))
			}
			c, err := releaseClient(cmd, o, "fetch", &q, keys, ca, args)
			if err != nil {
				return err
			}
			res, err := install.Fetch(cmd.Context(), c, q, args[3])
			if err != nil {
				return refusedExit(o, err)
			}
			if o.json {
				return o.emitJSON(res)
			}
			fmt.Fprintf(o.out, "%s %s (revision %d), channel %s\n", res.Name, res.Release.Version, res.Release.Revision, res.Channel)
			fmt.Fprintf(o.out, "opentofu   %s\n", res.OpenTofu)
			fmt.Fprintf(o.out, "unpacked   %s\n", res.Dir)
			fmt.Fprintf(o.out, "signed by  %s\n", res.SignedBy)
			if res.Yanked {
				fmt.Fprintf(o.out, "yanked     %s\n", res.YankReason)
			}
			return nil
		},
	}
	releaseFlags(c, o, &q, &keys, &ca)
	return c
}
