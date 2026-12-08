package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/vsphere"
)

// VSpherePower is `vm vsphere power --json`: the VM's power state once the run is done (`on`,
// `off`, `suspended`; `absent` when its moid no longer names it, read alone), and whether the run
// forced it off.
type VSpherePower struct {
	Format     int    `json:"format"` // MachineFormat
	VM         string `json:"vm"`
	UUID       string `json:"uuid"`
	PowerState string `json:"power_state"`
	Forced     bool   `json:"forced"`
}

// offMargin is what an off's --timeout keeps beyond its --shutdown-timeout: the login, the VM's
// check and the forced power-off after the guest's shutdown ran out of time.
const offMargin = time.Minute

// vsphereCommand is `vm vsphere`: what OpenTofu's vSphere provider (vmware/vsphere) cannot do about
// a VM, power it off and on, reading vCenter's address, account and certificate check from the
// environment the provider reads.
func vsphereCommand(getenv func(string) string) *cobra.Command {
	t := &cobra.Command{
		Use: "vsphere",
		Short: fmt.Sprintf("The vSphere step an OpenTofu root runs where its provider has none: power a VM off or on (%s, %s, %s; %s)",
			vsphere.ServerVar, vsphere.UserVar, vsphere.PasswordVar, vsphere.InsecureVar),
		Args: cobra.NoArgs,
	}
	var (
		moid, uuid         string
		shutdownWait, wait time.Duration
		force, asJSON      bool
	)
	p := &cobra.Command{
		Use:   "power [on|off]",
		Short: "Read the VM's power state, or power it on or off: off by its guest's shutdown, forced after --shutdown-timeout; the VM's moid checked to be its BIOS UUID's",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			want := ""
			if len(args) == 1 {
				want = args[0]
			}
			if want != "" && want != "on" && want != "off" {
				return refuse("", "power %q: on or off, or nothing to read the state", want)
			}
			if err := vsphere.CheckVM(moid, uuid); err != nil {
				return refusal("", err)
			}
			if wait <= 0 || shutdownWait <= 0 {
				return refuse("", "--timeout %s, --shutdown-timeout %s: durations past 0", wait, shutdownWait)
			}
			if want == "off" && wait-offMargin < shutdownWait { // never a sum, which could overflow
				return refuse(fmt.Sprintf("give a --timeout of %s or more", shutdownWait+offMargin), "--timeout %s is not %s longer than --shutdown-timeout %s: the run could end before the VM is forced off", wait, offMargin, shutdownWait)
			}
			settings, err := vsphere.FromEnv(getenv)
			if err != nil {
				return refusal("", err)
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), wait)
			defer cancel()
			cutOff := func(err error) error {
				if ctx.Err() == context.DeadlineExceeded {
					return fmt.Errorf("%w (--timeout %s ran out: run it again, with a longer --timeout)", err, wait)
				}
				return err
			}
			api, err := settings.Login(ctx)
			if err != nil {
				return cutOff(err)
			}
			defer api.Close()
			out := VSpherePower{Format: MachineFormat, VM: moid, UUID: uuid}
			out.PowerState, out.Forced, err = vspherePower(ctx, api, want, moid, uuid, shutdownWait, force, cmd.ErrOrStderr())
			if err != nil {
				return cutOff(err)
			}
			if asJSON {
				return printJSON(cmd.OutOrStdout(), out)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", moid, out.PowerState)
			return err
		},
	}
	p.Flags().StringVar(&moid, "vm", "", "the VM's managed object id (vsphere_virtual_machine's moid, vm-<number>)")
	p.Flags().StringVar(&uuid, "uuid", "", "the VM's BIOS UUID (vsphere_virtual_machine's id): a VM its moid names with another is never acted on")
	p.Flags().DurationVar(&shutdownWait, "shutdown-timeout", 5*time.Minute, "off: how long the guest's shutdown may take before the VM is forced off")
	p.Flags().BoolVar(&force, "force", true, "off: force the VM off when its guest's shutdown runs out of time, VMware Tools do not run, or it is suspended (false: refuse instead)")
	p.Flags().DurationVar(&wait, "timeout", 10*time.Minute, "how long the run may take, the API's answers and the power change included")
	p.Flags().BoolVar(&asJSON, "json", false, "print one JSON object (the machine interface)")
	t.AddCommand(p)
	return t
}

// vspherePower runs want ("" reads) on the VM: its state once done, and whether it was forced off.
// A VM its moid no longer names reads as absent; on or off refuse it.
func vspherePower(ctx context.Context, api *vsphere.Client, want, moid, uuid string, shutdownWait time.Duration, force bool, log io.Writer) (string, bool, error) {
	var forced bool
	var err error
	switch want {
	case "on":
		err = api.On(ctx, moid, uuid)
	case "off":
		forced, err = api.Off(ctx, moid, uuid, shutdownWait, force, log)
	default:
		s, err := api.Read(ctx, moid, uuid)
		if errors.Is(err, vsphere.ErrGone) {
			return "absent", false, nil
		}
		return s, false, err
	}
	if errors.Is(err, vsphere.ErrGone) {
		return "", false, refusal("make the VM again, or give --vm the moid the vCenter now gives the VM of this BIOS UUID (OpenTofu reads it again at a refresh)", err)
	}
	// Done: the state asked, as read by the action's wait (no second read, which could fail and
	// lose `forced`).
	return want, forced, err
}
