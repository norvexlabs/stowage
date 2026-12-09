package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/install"
)

// capabilitiesCmd prints what this stowage command offers a program that runs it without a
// project, by name: the program tests a name and never compares Stowage versions.
func capabilitiesCmd(o *options) *cobra.Command {
	c := &cobra.Command{
		Use:   "capabilities",
		Short: "Name what this stowage offers a program running it (a deploy tool), so it tests a name, not a version",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			caps := install.CommandCapabilities(o.buildVersion)
			if o.json {
				return o.emitJSON(caps)
			}
			for _, n := range caps.Capabilities {
				fmt.Fprintln(o.out, n)
			}
			return nil
		},
	}
	c.Flags().BoolVar(&o.json, "json", false, "machine-readable output")
	return c
}
