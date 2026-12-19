package install

import (
	"cmp"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/ui"
)

// lanCommand is `lan`, which asks the host daemon: the VM's bridges, what is plugged there and the
// addresses their clients hold. `network set --role` changes one.
func lanCommand(c *hostClient, stdout io.Writer) *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "lan",
		Short: "The VM's LANs (host.interfaces, kind bridge): their addresses, ports and DHCP clients; `network set --role` changes one",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var l LANs
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/lan", nil, &l); err != nil {
				return err
			}
			if asJSON {
				return printJSON(stdout, l)
			}
			return printLANs(runPrinter(stdout), l)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON answer")
	return cmd
}

func printLANs(pr ui.Printer, l LANs) error {
	for i, n := range l.LANs {
		if i > 0 {
			fmt.Fprintln(pr.W)
		}
		pr.Field(10, "lan", lanLine(n))
		ports := make([]string, len(n.Ports))
		for i, p := range n.Ports {
			ports[i] = p.Role + " " + p.State
		}
		pr.Field(10, "ports", strings.Join(ports, ", "))
		pr.Field(10, "dhcp", cmp.Or(n.DHCPPool, "none"))
		for _, r := range n.Reservations {
			pr.Field(10, "kept", r.Address+" for "+r.MAC)
		}
		if n.Clash != "" {
			pr.Field(10, "clash", pr.Warn("warning:")+" "+n.Clash)
		}
		if n.Error != "" {
			pr.Field(10, "error", n.Error)
		}
		if len(n.Leases) == 0 {
			continue
		}
		rows := make([][]string, len(n.Leases))
		for i, c := range n.Leases {
			rows[i] = []string{c.Address, c.MAC, cmp.Or(c.Hostname, "-"), c.Expires.UTC().Format("2006-01-02 15:04 UTC")}
		}
		if err := pr.Table([]string{"CLIENT", "MAC", "NAME", "UNTIL"}, rows); err != nil {
			return err
		}
	}
	return nil
}

// lanLine names a LAN and its addresses.
func lanLine(n LAN) string {
	return n.Role + " " + cmp.Or(strings.Join(n.Addresses, ", "), "no address")
}

// reservationsFlag reads --dhcp-reserve: MAC=ADDRESS each, or none alone, which drops them all; nil
// when it is not given.
func reservationsFlag(given []string) ([]kairos.Reservation, error) {
	if len(given) == 0 {
		return nil, nil
	}
	out := []kairos.Reservation{}
	if len(given) == 1 && given[0] == "none" {
		return out, nil
	}
	for _, g := range given {
		mac, address, ok := strings.Cut(g, "=")
		if !ok {
			return nil, fmt.Errorf("--dhcp-reserve %q: MAC=ADDRESS (02:00:00:00:00:01=192.168.77.10), or none alone to drop them all", g)
		}
		out = append(out, kairos.Reservation{MAC: mac, Address: address})
	}
	return out, nil
}
