package install

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/ui"
)

// uplinksCommand is `uplinks` and its modes, which ask the host daemon: the VM's ways out
// (host.uplinks), the one in use, and which comes first.
func uplinksCommand(c *hostClient, stdout io.Writer) *cobra.Command {
	var asJSON bool
	answer := func(ctx context.Context, method string, body any) error {
		var u Uplinks
		if err := c.do(ctx, method, "/v1/uplinks", body, &u); err != nil {
			return err
		}
		if asJSON {
			return printJSON(stdout, u)
		}
		return printUplinks(runPrinter(stdout), u)
	}
	show := &cobra.Command{
		Use:   "uplinks",
		Short: "The VM's uplinks (host.uplinks), the one in use, and the mode that ranks them",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return answer(cmd.Context(), http.MethodGet, nil)
		},
	}
	show.PersistentFlags().BoolVar(&asJSON, "json", false, "print the daemon's JSON answer")
	mode := func(mode, use, short string) *cobra.Command {
		args := cobra.ExactArgs(1)
		if mode == kairos.UplinksAuto {
			args = cobra.NoArgs
		}
		return &cobra.Command{Use: use, Short: short, Args: args, RunE: func(cmd *cobra.Command, args []string) error {
			return answer(cmd.Context(), http.MethodPost, kairos.UplinkMode{Mode: mode, Role: strings.Join(args, "")})
		}}
	}
	show.AddCommand(
		mode(kairos.UplinksAuto, "auto", "Use the first uplink of host.uplinks.order that reaches the check (the default)"),
		mode(kairos.UplinksPrefer, "prefer ROLE", "Use ROLE while it reaches the check, then the others in their order"),
		mode(kairos.UplinksForce, "force ROLE", "Use ROLE alone, even while it reaches nothing, until `uplinks auto` or `prefer`"))
	return show
}

func printUplinks(pr ui.Printer, u Uplinks) error {
	if u.Message != "" {
		fmt.Fprintln(pr.W, u.Message)
	}
	pr.Field(10, "mode", u.UplinkMode.String())
	pr.Field(10, "in use", uplinkInUse(u))
	if u.BackupWaits {
		pr.Field(10, "backup", "the scheduled one waits for an uplink that is not metered")
	}
	if u.Error != "" {
		return nil
	}
	rows := make([][]string, len(u.Uplinks))
	for i, l := range u.Uplinks {
		role, metered := l.Role, "-"
		if l.LastResort {
			role += " (last resort)"
		}
		if l.Metered {
			metered = "metered"
		}
		state := pr.Warn(l.State)
		switch l.State {
		case uplinkOnline:
			state = pr.OK(l.State)
		case uplinkUp, uplinkOff:
			state = pr.Dim(l.State)
		}
		rows[i] = []string{role, state, metered, cmp.Or(strings.Join(l.Addresses, ", "), "-")}
	}
	return pr.Table([]string{"UPLINK", "STATE", "METERED", "ADDRESSES"}, rows)
}

// uplinkInUse names the uplink in use, and what its being metered makes wait.
func uplinkInUse(u Uplinks) string {
	switch {
	case u.Error != "":
		return "unknown: " + u.Error
	case u.Active == "":
		return "none"
	case u.Metered:
		return u.Active + " (metered: upgrades, and backups to a destination, wait)"
	}
	return u.Active
}
