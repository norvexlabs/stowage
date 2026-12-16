package cli

import (
	"fmt"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/install"
	"github.com/norvexlabs/stowage/internal/ui"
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
			wait := ui.New(o.err, o.json).Spin("fetching the release's " + args[2] + " from the registry")
			res, err := install.Fetch(cmd.Context(), c, q, args[3])
			wait.Stop()
			if err != nil {
				return refusedExit(o, err)
			}
			if o.json {
				return o.emitJSON(res)
			}
			out := ui.New(o.out, false)
			fmt.Fprintln(o.out, out.Heading(fmt.Sprintf("%s %s (revision %d), channel %s", res.Name, res.Release.Version, res.Release.Revision, res.Channel)))
			out.Field(10, "opentofu", res.OpenTofu)
			out.Field(10, "unpacked", res.Dir)
			out.Field(10, "signed by", res.SignedBy)
			if res.Yanked {
				out.Field(10, "yanked", out.Warn(res.YankReason))
			}
			return nil
		},
	}
	releaseFlags(c, o, &q, &keys, &ca)
	return c
}
