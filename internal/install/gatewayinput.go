package install

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/version"
	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
)

// A consented Docker host holds the L4 routes whose upstream runs on the host's network
// (services.<name>.host_network) in an nftables table of the install's own, `table inet
// stowage-in-<8 hex>`: Docker translates no port to such a service, so DOCKER-USER never sees its
// clients, which meet the host's input hook alone. The table's one base chain hooks input at
// priority filter - 1, ahead of the host's own filter chains, with policy accept, drop rules and
// one accept of replies, which ends this chain alone: it narrows what reaches the route's port,
// and the host's own firewall still judges what it lets through (an accept in one base chain
// never overrides a drop in another). It is no jump
// from the host's chains, so a host firewall's reload (firewall-cmd --reload, ufw reload,
// iptables -F) leaves it; `nft flush ruleset` drops it until the next start (status says so).

// inputRoutes are the L4 routes a consented Docker host holds in its input table (inputScript):
// those whose upstream runs on the host's network (hostServices), with an allowlist (allow_input)
// or interfaces, but those the front terminates TLS on, whose sources and interfaces the front
// and the allow chain hold. None on the VM, whose firewall holds every route.
func (in *Installer) inputRoutes() []spec.L4Route {
	if in.O.Firewall != "" {
		return nil
	}
	var out []spec.L4Route
	onHost := in.hostServices()
	for _, r := range in.R.Spec.L4.Routes {
		name, _, _ := strings.Cut(r.Upstream, ":")
		if !r.Terminated() && slices.Contains(onHost, name) && (r.AllowInput != "" || len(r.Interfaces) > 0) {
			out = append(out, r)
		}
	}
	return out
}

// composeHostNet are the services the release's compose file runs on the host's network by its
// own `network_mode: host` (one extending a service of the same file that does included), sorted,
// but those of services.<name>.host_network (hostServices): Docker translates no port to them, and
// the installer does not run them there itself, so neither DOCKER-USER nor the input table holds
// their routes' lists or interfaces (allowed, interfaced, inputRoutes leave them out; lint warns).
// A compose file that does not read gives none.
func (in *Installer) composeHostNet() []string {
	var f struct {
		Services map[string]struct {
			NetworkMode string `yaml:"network_mode"`
			Extends     any    `yaml:"extends"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(in.R.Compose, &f); err != nil {
		return nil
	}
	base := func(ext any) string {
		switch e := ext.(type) {
		case string:
			return e
		case map[string]any:
			if _, other := e["file"]; !other {
				s, _ := e["service"].(string)
				return s
			}
		}
		return ""
	}
	var out []string
	for name, svc := range f.Services {
		if in.R.Spec.Services[name].HostNetwork {
			continue
		}
		// Its own network_mode, else the one it extends (a chain bounded by the services' count).
		mode, ext := svc.NetworkMode, base(svc.Extends)
		for range len(f.Services) {
			if mode != "" || ext == "" {
				break
			}
			b, ok := f.Services[ext]
			if !ok {
				break
			}
			mode, ext = b.NetworkMode, base(b.Extends)
		}
		if mode == "host" {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// inputNames are the names of inputRoutes.
func (in *Installer) inputNames() []string {
	var names []string
	for _, r := range in.inputRoutes() {
		names = append(names, r.Name)
	}
	return names
}

// inputTable is the install's input table's name (inet family), after the install directory's
// digest as its chains are.
func (in *Installer) inputTable() string { return inputTableOf(in.gatewayDigest()) }

func inputTableOf(digest string) string { return "stowage-in-" + digest }

// inputRecord is the script inputHolds last loaded (under /run, which a boot empties as it does
// the kernel's ruleset); its applied mark (appliedMark) holds the script once nft took it whole.
func (in *Installer) inputRecord() string { return in.inputRecordOf(in.gatewayDigest()) }

// inputRecordOf is inputRecord of the install whose gateway digest is digest.
func (in *Installer) inputRecordOf(digest string) string {
	return filepath.Join(in.O.gatewayRun(), in.R.Spec.Name+"-gateway-"+digest+"-input.nft")
}

// inputJudged is what an input hold judges: a packet to an address of this host's — its own, or
// a broadcast or multicast one, which a socket bound to every address receives too — but none it
// is not the destination of (one a service's table steers to its own transparent socket, TPROXY,
// keeps its own unicast destination). A reply to a connection the host opened is accepted by the
// chain's first rule (inputReplies), so a packet conntrack does not track (a raw table's notrack)
// is judged as any other.
const inputJudged = `fib daddr type { local, broadcast, multicast }`

// inputReplies is the chain's first rule: a reply to a connection the host opened ends the chain
// (an accept in a base chain ends it alone: the host's own chains judge the packet still).
const inputReplies = "ct direction reply accept"

// inputExempt leaves alone, after inputJudged, what arrives on the loopback interface or a
// container bridge: docker0, and br-* (the name Docker gives a bridge it names itself) — the
// stack's own containers reach the service at the host's gateway, as the VM's br-* accept lets
// them; a link of this host's so named that is no bridge of Docker's is judged all the same
// (inputBridges.foreign).
const inputExempt = `iifname != "lo" iifname != "docker0" iifname != "br-*"`

// inputBridges are the links an input script leaves alone or judges beside inputExempt's names:
// named, the stack's own bridges a network names (com.docker.network.bridge.name: stackBridges,
// externalBridges), left alone; foreign, this host's links named as Docker names its bridges
// (br-*, docker0) that are no bridge of Docker's (a host bridge br-lan, a NIC --interface names
// br-ext), judged, as any other interface. Names are matched as strings, so a bridge Docker makes
// after the script is loaded is left alone as soon as it exists, which holds at boot, before Docker.
type inputBridges struct {
	named, foreign []string
}

// inputScript is the nft script that loads the input table named table whole, in one transaction
// (made if absent, deleted, then made again with its chain), replies first (inputReplies),
// then drops alone: for each route, a connection to its
// port (inputJudged, inputExempt and the stack's named bridges aside, the foreign links judged by
// rules of their own) is dropped when it arrives on no NIC of its interfaces' roles (dev gives a
// role's device; a role no device plays adds none, and a route none of whose roles has one drops
// every such connection: closed), and, for an allowlist (get reads its value), when its source is
// in none of the list's prefixes of its family — an empty list, or one with no prefix of a family,
// drops every source of that family. An allowlist that does not read (checkSources) is an error
// naming its route and input, given with the script of that list empty (every source dropped),
// which the caller loads all the same. Empty without routes.
func inputScript(table string, routes []spec.L4Route, get, dev func(string) string, br inputBridges) (string, error) {
	if len(routes) == 0 {
		return "", nil
	}
	quoted := func(names []string) string {
		var q []string
		for _, n := range names {
			q = append(q, strconv.Quote(n))
		}
		return strings.Join(q, ", ")
	}
	exempt := inputJudged + " " + inputExempt
	if len(br.named) > 0 {
		exempt += " iifname != { " + quoted(br.named) + " }"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# The input holds of the L4 routes on the host's network, loaded whole by each start.\ntable inet %s\ndelete table inet %s\ntable inet %s {\n\tchain input {\n\t\ttype filter hook input priority filter - 1; policy accept;\n\t\t%s\n", table, table, table, inputReplies)
	// rule writes a drop of what body matches: once beside the exempt links, once on the foreign.
	rule := func(body string) {
		fmt.Fprintf(&b, "\t\t%s %s\n", exempt, body)
		if len(br.foreign) > 0 {
			fmt.Fprintf(&b, "\t\t%s iifname { %s } %s\n", inputJudged, quoted(br.foreign), body)
		}
	}
	var errs []error
	for _, r := range routes {
		port := fmt.Sprintf("%s dport %d", r.Protocol, r.Port)
		if len(r.Interfaces) > 0 {
			var devs []string
			for _, role := range r.Interfaces {
				if d := dev(role); d != "" && !slices.Contains(devs, d) {
					devs = append(devs, d)
				}
			}
			if len(devs) == 0 {
				rule(port + " drop")
			} else {
				rule(port + " iifname != { " + quoted(devs) + " } drop")
			}
		}
		if r.AllowInput == "" {
			continue
		}
		var v4, v6 []string
		if v := get(r.AllowInput); checkSources(v) != nil {
			errs = append(errs, fmt.Errorf("l4 route %s: %s: %w", r.Name, r.AllowInput, checkSources(v)))
		} else {
			v4, v6 = familySources(v)
		}
		for _, f := range []struct {
			nfproto, family string
			set             []string
		}{{"ipv4", "ip", v4}, {"ipv6", "ip6", v6}} {
			if len(f.set) == 0 {
				rule(port + " meta nfproto " + f.nfproto + " drop")
			} else {
				rule(port + " " + f.family + " saddr != { " + strings.Join(f.set, ", ") + " } drop")
			}
		}
	}
	b.WriteString("\t}\n}\n")
	return b.String(), errors.Join(errs...)
}

// inputWant is the install's input script as the release and get give it (inputScript), each
// role by its device here, with the links br gives.
func (in *Installer) inputWant(get func(string) string, br inputBridges) (string, error) {
	return inputScript(in.inputTable(), in.inputRoutes(), get, func(role string) string { return in.roleDevice(role, get) }, br)
}

// inputMark is what inputHolds marks applied: the script as the release and get give it, without
// the links of the host (inputBridges), which status does not read; the script loaded is recorded
// whole (inputRecord).
func (in *Installer) inputMark(get func(string) string) (string, error) {
	return in.inputWant(get, inputBridges{})
}

// inputLinks are this host's links named as Docker names its bridges (br-*, docker0), sorted.
func (in *Installer) inputLinks() ([]string, error) {
	entries, err := os.ReadDir(cmp.Or(in.O.SysNet, sysNetDir))
	if err != nil {
		return nil, fmt.Errorf("this host's links: %w", err)
	}
	var out []string
	for _, e := range entries {
		if n := e.Name(); n == "docker0" || strings.HasPrefix(n, "br-") {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out, nil
}

// dockerBridges are the bridges of the engine's bridge networks, by name: the one a network names
// (com.docker.network.bridge.name: docker0 for the default one), else br-<its id's first 12
// digits>, as Docker names it. Each network is inspected alone: one removed since the listing
// (`No such network`, `not found`) is no bridge any more, and is left out.
func (in *Installer) dockerBridges(ctx context.Context) (map[string]bool, error) {
	raw, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"network", "ls", "--no-trunc", "--filter", "driver=bridge", "--format", "{{.ID}}"}})
	if err != nil {
		return nil, fmt.Errorf("the engine's bridge networks: %w", err)
	}
	out := map[string]bool{}
	for _, id := range strings.Fields(string(raw)) {
		raw, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"network", "inspect", "--format", "{{index .Options \"" + bridgeNameOpt + "\"}}", id}})
		switch {
		case err != nil && (strings.Contains(err.Error(), "No such network") || strings.Contains(err.Error(), "not found")):
			continue
		case err != nil:
			return nil, fmt.Errorf("the engine's bridge network %s: %w", id, err)
		}
		switch name := strings.TrimSpace(strings.ReplaceAll(string(raw), "<no value>", "")); {
		case name != "":
			out[name] = true
		case len(id) >= 12:
			out["br-"+id[:12]] = true
		}
	}
	return out, nil
}

// InputBridgesFile records, in a Docker install's directory, the stack's named bridges the last
// start's input table left alone (inputBridges.named), one per line: the boot, before Docker and
// its compose model, leaves them alone too.
const InputBridgesFile = ".stowage-input-bridges"

// roleDevices are the devices of every host.interfaces role on this host (roleDevice, get naming
// a NIC role's), sorted, each once; none without a role or a device.
func (in *Installer) roleDevices(get func(string) string) []string {
	var out []string
	if h := in.R.Spec.Host; h != nil {
		for _, role := range sortedKeys(h.Interfaces) {
			if d := in.roleDevice(role, get); d != "" {
				out = append(out, d)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// recordedBridges are the named bridges InputBridgesFile records, each a name namedBridge takes
// (another line is left out: it goes into the host's rules as root); none when it does not read.
func (in *Installer) recordedBridges() []string {
	raw, err := os.ReadFile(in.path(InputBridgesFile))
	if err != nil {
		return nil
	}
	var out []string
	for _, l := range strings.Fields(string(raw)) {
		if namedBridge(l) {
			out = append(out, l)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// inputBridgesNow are the links a start's input script leaves alone or judges (inputBridges): the
// stack's named bridges as m gives them (recorded in InputBridgesFile), and the br-* and docker0
// names that are none of the engine's bridges: this host's links, and every host.interfaces
// role's device so named, its link up now or not. At boot (m nil, before Docker), the named
// bridges are those the last start recorded, and every such link and role device is foreign: Docker has
// made none of its own yet, and the start after it judges them again. A start refuses an input
// route's role whose device (get naming it) the table would leave alone — the loopback, a named
// bridge of the stack's, a bridge of the engine's — as the route would be open through it.
func (in *Installer) inputBridgesNow(ctx context.Context, m *composeModel, get func(string) string) (inputBridges, error) {
	links, err := in.inputLinks()
	if err != nil {
		return inputBridges{}, err
	}
	// Named as Docker names its bridges: this host's links, and the roles' devices whether their
	// link exists now or not (one a hypervisor or networkd brings up later).
	candidates := slices.Clone(links)
	for _, d := range in.roleDevices(get) {
		if (d == "docker0" || strings.HasPrefix(d, "br-")) && !slices.Contains(candidates, d) {
			candidates = append(candidates, d)
		}
	}
	slices.Sort(candidates)
	if m == nil {
		return inputBridges{named: in.recordedBridges(), foreign: candidates}, nil
	}
	ext, err := in.externalBridges(ctx, m)
	if err != nil {
		return inputBridges{}, err
	}
	named := slices.Compact(slices.Sorted(slices.Values(append(stackBridges(m), ext...))))
	docker := map[string]bool{}
	if len(candidates) > 0 {
		if docker, err = in.dockerBridges(ctx); err != nil {
			return inputBridges{}, err
		}
	}
	var foreign []string
	for _, l := range candidates {
		if !docker[l] {
			foreign = append(foreign, l)
		}
	}
	for _, r := range in.inputRoutes() {
		for _, role := range r.Interfaces {
			d := in.roleDevice(role, get)
			what, fix := "", fmt.Sprintf("name another NIC for %s (`--interface %s=<NIC>` on a re-run)", role, role)
			switch {
			case d == "lo":
				what = "the loopback interface"
			case slices.Contains(named, d):
				what = "a bridge a network of the stack's names (" + bridgeNameOpt + ")"
				fix += ", or give the network's bridge another name"
			case docker[d] && (d == "docker0" || strings.HasPrefix(d, "br-")):
				what = "a bridge of the Docker engine's"
			default:
				continue
			}
			return inputBridges{}, refuse(fix,
				"l4 route %s: host.interfaces.%s's device %s is %s, whose traffic the input holds leave alone: the route would be open through it", r.Name, role, d, what)
		}
	}
	// Recorded for the boot: written when it changes, removed when there is none.
	if len(named) == 0 {
		if err := os.Remove(in.path(InputBridgesFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return inputBridges{}, err
		}
	} else if !slices.Equal(in.recordedBridges(), named) {
		if err := writeAtomic(in.path(InputBridgesFile), strings.NewReader(strings.Join(named, "\n")+"\n"), 0o644, nil); err != nil {
			return inputBridges{}, err
		}
	}
	return inputBridges{named: named, foreign: foreign}, nil
}

// inputHolds loads the install's input table (inputScript), at each start as root of a consented
// Docker host (m the stack's compose model, for its bridges) and at boot (m nil: before Docker,
// not checked against other installs, as the consent and each start were): its applied mark
// removed first, the script recorded (inputRecord), then loaded in one transaction (nft -f), and
// marked applied (inputMark) once nft took it with every list read. A list that does not read
// loads the script with every source of its route dropped and fails, unmarked; links that do not
// read fail it before anything is loaded. A release without such routes deletes a recorded table,
// else leaves nft alone.
func (in *Installer) inputHolds(ctx context.Context, get func(string) string, m *composeModel) error {
	const what = "the input holds of the L4 routes on the host's network"
	record := in.inputRecord()
	if err := os.Remove(appliedMark(record)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s: %w", what, err)
	}
	routes := in.inputRoutes()
	if len(routes) == 0 {
		return in.dropInput(ctx) // nft is run only when a table is recorded
	}
	if m != nil {
		if err := in.sharedInputPorts(record); err != nil {
			return err
		}
	}
	br, err := in.inputBridgesNow(ctx, m, get)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	// A role no NIC plays is warned of by allowSources (unheldRoles), and said by status.
	script, listErr := in.inputWant(get, br)
	mark, _ := in.inputMark(get)
	// The record first, as what the kernel may hold: a load that fails leaves it, so a later
	// start with no such route still deletes the table.
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if err := writeAtomic(record, strings.NewReader(script), 0o644, nil); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if _, err := in.O.host().Run(ctx, Cmd{Args: []string{"nft", "-f", record}}); err != nil {
		return errors.Join(listErr, fmt.Errorf("%s: nft refuses the table inet %s: %w", what, in.inputTable(), err))
	}
	if listErr != nil {
		return listErr // loaded closed: never marked
	}
	return writeAtomic(appliedMark(record), strings.NewReader(mark), 0o644, nil)
}

// inputHeldSince is the first Stowage whose installers hold a Docker host's input table.
const inputHeldSince = "0.55.0"

// inputBeforeHandover deletes the input table (dropInput) before a rollback hands the install to
// release m's own installer when m's Stowage predates the table (inputHeldSince; a version that
// does not read is taken so): that installer would leave it loaded, with the list it last held,
// neither replaced at its starts nor removed by its revert. The routes are then held as that
// release holds them: by the host's own firewall alone. Not as root nft is not run, and the table
// the record names is said, with the command that deletes it; a deletion that fails is said too,
// the rollback going on.
func (in *Installer) inputBeforeHandover(ctx context.Context, m *release.Manifest) {
	if in.O.Firewall != "" {
		return // the VM's firewall is the bundle's
	}
	if order, err := (version.SemVer{}).Compare(m.StowageVersion, inputHeldSince); err == nil && order >= 0 {
		return
	}
	// Without a record nothing is loaded (dropInput): nft is not run.
	record := in.inputRecord()
	if !fileExists(record) {
		return
	}
	stowage := cmp.Or(m.StowageVersion, "of no recorded version")
	fix := fmt.Sprintf("`sudo nft delete table inet %s; sudo rm -f %s %s %s` deletes it", in.inputTable(), record, appliedMark(record), in.path(InputBridgesFile))
	switch {
	case in.O.euid() != 0:
		in.O.logf("warning: %s %s's installer (Stowage %s) does not know the input table inet %s, which stays loaded with the list it last held: %s", m.Name, m.ProjectVersion, stowage, in.inputTable(), fix)
	default:
		if err := in.dropInput(ctx); err != nil {
			in.O.logf("warning: %s %s's installer (Stowage %s) does not know the input table inet %s, which could not be deleted (%v): %s", m.Name, m.ProjectVersion, stowage, in.inputTable(), err, fix)
		} else {
			in.O.logf("deleted the input table inet %s, which %s %s's installer (Stowage %s) does not know: its L4 routes on the host's network are behind this host's own firewall alone", in.inputTable(), m.Name, m.ProjectVersion, stowage)
		}
	}
}

// nftAbsent reports whether nft's error says the object it was asked of does not exist.
func nftAbsent(err error) bool {
	return err != nil && strings.Contains(err.Error(), "No such file or directory")
}

// dropInput deletes the install's input table, its applied mark first and its record once the
// kernel holds no such table (tune --revert, uninstall, a release without such routes, a rollback
// to a release whose Stowage does not know it): deleted, or answered absent. Any other answer of
// nft keeps the record, so the next try deletes it. Without a record nothing was loaded (a start
// or a boot records the table before it loads it): nft is not run, as a host without it has none.
// The stack's named bridges' record (InputBridgesFile) goes too.
func (in *Installer) dropInput(ctx context.Context) error {
	record := in.inputRecord()
	if err := os.Remove(appliedMark(record)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// The bridges' record is tried apart: one that does not go never keeps the table.
	var bridgesErr error
	if err := os.Remove(in.path(InputBridgesFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		bridgesErr = err
	}
	if !fileExists(record) {
		return bridgesErr
	}
	table := in.inputTable()
	if _, err := in.O.host().Run(ctx, Cmd{Args: []string{"nft", "delete", "table", "inet", table}}); err != nil && !nftAbsent(err) {
		return errors.Join(bridgesErr, fmt.Errorf("the input holds' table inet %s: %w", table, err))
	}
	if err := os.Remove(record); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.Join(bridgesErr, err)
	}
	return bridgesErr
}

// bootInput loads a consented Docker host's input table at boot (the kernel keeps no ruleset
// over a reboot), before Docker and the stack's services on the host's network start, from the
// install's recorded values: values that do not read drop every source of the routes' ports, and
// every connection to an interfaced route's (no NIC is named), until the start loads them.
// Nothing without the consent, as bootTables.
func (in *Installer) bootInput(ctx context.Context) error {
	if len(in.inputRoutes()) == 0 || !in.gatewayConsented() {
		return nil
	}
	get, readErr := in.installedEnv()
	if readErr == nil && !fileExists(in.path(envName)) {
		readErr = errors.New("the install records no values (.env)")
	}
	if readErr != nil {
		get = func(string) string { return "" }
	}
	err := in.inputHolds(ctx, get, nil)
	if readErr != nil {
		// Loaded closed, not as the values give it: never marked applied.
		if rmErr := os.Remove(appliedMark(in.inputRecord())); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
	}
	if err := errors.Join(readErr, err); err != nil {
		return fmt.Errorf("the input holds of the L4 routes on the host's network at boot (the install's start loads them): %w", err)
	}
	in.O.logf("loaded the input holds of the L4 routes %s, before their services start", strings.Join(in.inputNames(), ", "))
	return nil
}

// bootDocker is what a Docker host's tables' unit runs at boot (tables-boot): the services' tables
// and the allowlists (bootTables), and the input table (bootInput), each tried.
func (in *Installer) bootDocker(ctx context.Context) error {
	return errors.Join(in.bootTables(ctx), in.bootInput(ctx))
}

// dockerTablesBootCommand is the Docker installer's tables-boot (tablesBootCommand, the VM's as
// it is), running bootDocker once prepare readied in.
func dockerTablesBootCommand(in *Installer, prepare func() error) *cobra.Command {
	cmd := tablesBootCommand(nil)
	cmd.RunE = func(c *cobra.Command, _ []string) error {
		if err := prepare(); err != nil {
			return err
		}
		return in.bootDocker(c.Context())
	}
	return cmd
}

// inputState reports whether the input script the release and get give is the one a start
// loaded whole (its applied mark: marked), and whether it holds: as root, the kernel still holds
// the table (`nft flush ruleset`, a host firewall's restart that flushes the whole ruleset, drops
// it while the record and the mark under /run stay); not as root, nft does not read, and the mark
// is taken as it is.
func (in *Installer) inputState(ctx context.Context, get func(string) string) (marked, holds bool) {
	script, err := in.inputMark(get)
	if err != nil || script == "" {
		return false, false
	}
	mark, err := os.ReadFile(appliedMark(in.inputRecord()))
	if err != nil || string(mark) != script {
		return false, false
	}
	if in.O.euid() != 0 {
		return true, true
	}
	_, err = in.O.host().Run(ctx, Cmd{Args: []string{"nft", "list", "table", "inet", in.inputTable()}})
	return true, err == nil
}

// inputOnce is inputState, read once when first asked: status's lines share one read.
func (in *Installer) inputOnce(ctx context.Context, get func(string) string) func() (marked, holds bool) {
	return sync.OnceValues(func() (bool, bool) { return in.inputState(ctx, get) })
}

// inputGone is what status says of an input table a start loaded that the kernel no longer holds.
func inputGone(table string) string {
	return "not loaded (the table inet " + table + " is gone: the host's ruleset was flushed; the next start as root loads it again)"
}

// inputExposure says where an L4 route to a service on a Docker host's network listens, and what
// holds its sources and interfaces (an inputRoutes route): the install's input table, once the
// operator consented and a start as root loaded it (f), else nothing but the host's own firewall.
func (in *Installer) inputExposure(r spec.L4Route, name string, f l4Facts) string {
	where := "on the addresses " + name + " binds on the host's network"
	var held, guards []string
	if r.AllowInput != "" {
		held = append(held, "from the IPv4 and IPv6 sources "+r.AllowInput+" holds")
		guards = append(guards, r.AllowInput+"'s list")
	}
	if len(r.Interfaces) > 0 {
		held = append(held, "on the interfaces "+strings.Join(r.Interfaces, ", ")+" alone")
		guards = append(guards, "the interfaces "+strings.Join(r.Interfaces, ", "))
	}
	what := "the input holds of " + strings.Join(guards, " and ")
	switch {
	case in.gatewayConsented() && f.inputHolds():
		return where + ", " + strings.Join(held, ", ") + " (the install's nftables table in the input hook, applied by each start as root)"
	case in.gatewayConsented():
		return where + ", behind this host's own firewall alone: " + what + " are not in force yet: a start as root applies them (consented; `status` says what the last one did)"
	}
	return where + ", behind this host's own firewall alone: " + what + " are in force once `" + in.R.Ctl() + " tune --apply` consents"
}

// inputRecordName is an input record's file name (inputRecordOf): the project's name, the
// install's digest.
var inputRecordName = regexp.MustCompile(`^(.+)-gateway-([0-9a-f]{8})-input\.nft$`)

// inputPort matches a rule of an input script (inputScript): its protocol and port.
var inputPort = regexp.MustCompile(`(?m) (tcp|udp) dport (\d+) `)

// sharedInputPorts refuses this install's input routes sharing a port and protocol with another
// install's input holds on this host (their records in the runtime directory but own, this
// install's): either table drops what its own list does not hold, so the two lists would hold
// their intersection alone. A service on the host's network listens on every address it binds,
// so every such port is shared whatever the addresses. The consent and every start that loads the
// table check it.
func (in *Installer) sharedInputPorts(own string) error {
	routes := in.inputRoutes()
	if len(routes) == 0 {
		return nil
	}
	records, _ := filepath.Glob(filepath.Join(in.O.gatewayRun(), "*-gateway-*-input.nft"))
	for _, f := range records {
		if f == own {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("another install's input holds record: %w", err)
		}
		for _, m := range inputPort.FindAllStringSubmatch(string(raw), -1) {
			if i := slices.IndexFunc(routes, func(r spec.L4Route) bool { return r.Protocol == m[1] && strconv.Itoa(r.Port) == m[2] }); i >= 0 {
				fix := "give one of the two routes another port, or `tune --revert` in the other install's directory"
				if r := inputRecordName.FindStringSubmatch(filepath.Base(f)); r != nil {
					fix += fmt.Sprintf(" (`systemctl cat %s-gateway-%s.service` names it); that directory gone (its bridges' record with it), `sudo nft delete table inet %s; sudo rm -f %s %s` removes its table",
						r[1], r[2], inputTableOf(r[2]), f, appliedMark(f))
				}
				return refuse(fix, "l4 route %s: port %s/%s is also held by the install whose input holds %s records: two installs' input holds cannot share a port", routes[i].Name, m[2], m[1], f)
			}
		}
	}
	return nil
}
