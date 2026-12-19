// Package kairos is the recipe of the Kairos VM shape's OS bundle — a Dockerfile and the files it
// adds, rendered for one project — and the builder of the bundle's disk images.
package kairos

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/template"
	"unicode"

	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tune"
)

//go:embed Dockerfile.tmpl
var dockerfile string

//go:embed all:files
var files embed.FS

// Params is what the recipe is rendered with.
type Params struct {
	Name string // the project's name: it names the paths and units the bundle adds
	Ctl  string // the installer's name: the bundle carries it as /usr/sbin/<Ctl>
	// Base is the distribution converted into Kairos, and KairosInit the kairos-init image that
	// converts it; both pinned by digest.
	Base, KairosInit string
	// OSVersion is the version the OS image carries: the release's version, without its channel.
	OSVersion string
	// Modules are host.modules: the bundle's modprobe and modules-load files, and the build's
	// checks of them.
	Modules map[string]spec.KernelModule
	// Packages are host.packages: installed after kairos-init's, a purged one included.
	Packages map[string]spec.HostPackage
	// Firmware are host.firmware: the build fails without each one.
	Firmware map[string]spec.HostPackage
	// Interfaces are host.interfaces: the image's networkd files of each role (interfaceFiles).
	Interfaces map[string]spec.HostInterface
	// Uplinks are host.uplinks: NetworkManager, its configuration and each role's profile
	// (uplinkFiles).
	Uplinks *spec.Uplinks
	// KernelArgs are host.kernel_args: the image's boot script adds them to the command line.
	KernelArgs map[string]spec.HostValue
}

// BackupSchedule is the scheduled backup's default calendar event, the bundle's timer's
// (Params.BackupSchedule renders it there) and the host daemon's default alike.
const BackupSchedule = "*-*-* 03:00:00 UTC"

// BackupRetry and BackupStartLimit are a scheduled backup unit's retries, its [Service]'s and its
// [Unit]'s: a run that fails (refused while another job runs, a destination that did not answer)
// is tried again 15 minutes later, at most 6 times in 3 hours, rather than wait for the next day.
// The bundle's unit (Params.BackupRetry, Params.BackupStartLimit) and a Docker install's take them.
const (
	BackupRetry      = "Restart=on-failure\nRestartSec=15min"
	BackupStartLimit = "StartLimitIntervalSec=3h\nStartLimitBurst=6"
)

// BackupSchedule renders BackupSchedule in the bundle's files.
func (Params) BackupSchedule() string { return BackupSchedule }

// JournalLimit renders tune.JournalLimit, docker.service's journald rate limit, in the bundle's
// drop-in (tune writes the same on a Docker host).
func (Params) JournalLimit() string { return strings.TrimSuffix(tune.JournalLimit, "\n") }

// BackupRetry renders BackupRetry in the bundle's files.
func (Params) BackupRetry() string { return BackupRetry }

// BackupStartLimit renders BackupStartLimit in the bundle's files.
func (Params) BackupStartLimit() string { return BackupStartLimit }

// Purged are the packages kairos-init installs that the bundle removes, before its init stage: no
// part of the bundle uses them, and each one is a service, a listener, a report to a vendor or a
// tool for storage the appliance does without. PurgedAfterInit go after it, as its init stage
// enables them unconditionally. The build fails when one is still there after the purges; one
// host.packages declares, and one a declared package depends on, is installed again after the
// init stage (so its initrd lacks it).
var (
	Purged = []string{
		"haveged", "lldpd", "mdadm", "nbd-client", "nfs-common", "open-iscsi", "os-prober", "packagekit",
		"rpcbind", "snmpd", "ubuntu-advantage-tools", "xauth", "xclip", "xdg-user-dirs", "zfsutils-linux",
	}
	PurgedAfterInit = []string{"fail2ban"}
)

// ownedPackages are the prefixes of the packages the bundle's own boot depends on: the kernel, the
// boot loader, the initrd's builder, the init system, the container runtime and Kairos. A project
// declaring one would change what boots or runs the stack.
var ownedPackages = []string{"cloud-init", "containerd", "docker", "dracut", "grub", "immucore", "kairos", "linux-generic", "linux-image", "linux-modules", "shim", "systemd", "udev"}

// linkTakers are the packages whose service, enabled by their install, configures every network
// interface it finds (connman's every Ethernet link, dhcpcd's unit runs on every interface): the
// bundle's links are networkd's, so host.packages names none, and the build fails when one comes
// in as another's dependency. Each maps to what to declare instead, if anything.
var linkTakers = map[string]string{"connman": "", "dhcpcd": "dhcpcd-base, which ships the client without its service"}

// TakesLinks reports whether name is a package whose service takes every link from networkd, and
// what to declare instead ("" when nothing does).
func TakesLinks(name string) (instead string, takes bool) {
	instead, takes = linkTakers[name]
	return instead, takes
}

// LinkTakers are linkTakers' names, sorted: those the build refuses after the project's packages.
func (Params) LinkTakers() []string { return slices.Sorted(maps.Keys(linkTakers)) }

// OwnedPackage reports whether name is a package of the bundle's own boot, which host.packages
// may not name, and the prefix it matched.
func OwnedPackage(name string) (string, bool) { return owned(ownedPackages, name) }

// owned reports the entry of list that name is, or starts with followed by - or ., if any.
func owned(list []string, name string) (string, bool) {
	for _, p := range list {
		if name == p || strings.HasPrefix(name, p+"-") || strings.HasPrefix(name, p+".") {
			return p, true
		}
	}
	return "", false
}

// ownedArgs are the kernel arguments of Kairos's own boot: the root, its image and how it is
// mounted, the boot loader's (BOOT_IMAGE, initrd), the initrd's (rd.*, rdinit, and dracut's network:
// ip, ifname, bond, vlan, …), Kairos's (cos.*, kairos.*, and the configuration keys its agent reads
// from the command line: config_url, install, stages, strict, debug, …), the consoles, the init
// system (init, systemd.*, udev.*), the security modules, the interfaces' names the network
// configuration follows, and what a panic does. The build also refuses one the boot script sets.
var ownedArgs = []string{
	"1", "2", "3", "4", "5", "BOOT_IMAGE", "S", "apparmor", "biosdevname", "bond", "bootdev", "bridge", "bundles",
	"cloud-init-paths", "config_url", "console", "cos", "debug", "eject-cd", "emergency", "enforcing", "env",
	"fail_on_bundles_errors", "fstab", "grub_options", "ifname", "immucore", "init", "initrd", "install", "ip",
	"k3s", "kairos", "lsm", "luks", "mount.usr", "mount.usrflags", "nameserver", "net.ifnames", "net.naming-scheme",
	"noresume", "options", "p2p", "panic", "rd", "rdinit", "rescue", "reset", "resume", "ro", "root", "roothash",
	"rootdelay", "rootflags", "rootfstype", "rootwait", "rw", "s", "security", "selinux", "single", "stages",
	"strict", "systemd", "team", "udev", "upgrade", "users", "usrhash", "vlan",
}

// heldPackages match the installed packages the boot and the stack run on (the kernel, the init
// system, the initrd's builder and what it carries, the boot loader, the container runtime): the
// project's packages are installed with them held, so the initrd the init stage built still
// matches the root it mounts.
const heldPackages = `^(linux-|systemd|libsystemd|udev|libudev|dracut|grub|shim|cryptsetup|libcryptsetup|lvm2|dmsetup|libdevmapper|multipath-tools|kmod|libkmod|docker-|containerd|openssh-|nftables|libnftables)`

// Held is heldPackages, the pattern the build's hold matches installed packages with.
func (Params) Held() string { return heldPackages }

// OwnedKernelArg reports whether name is a kernel argument of Kairos's own boot, which
// host.kernel_args may not name, and the name or prefix it matched: compared with _ read as -, as
// systemd and udev read their arguments; any name holding the fallback boot's marker.
func OwnedKernelArg(name string) (string, bool) {
	n := strings.ReplaceAll(name, "_", "-")
	if strings.Contains(n, FallbackMarker) {
		return "upgrade_failure", true
	}
	for _, a := range ownedArgs {
		if _, ok := owned([]string{strings.ReplaceAll(a, "_", "-")}, n); ok {
			return a, true
		}
	}
	return "", false
}

// FallbackMarker is what Kairos's boot finds on the command line of a boot that fell back to the
// passive system (upgrade_failure, with _ read as -): no argument of the project's may hold it.
const FallbackMarker = "upgrade-failure"

// MarksFallback reports whether a kernel argument's value holds the fallback boot's marker.
func MarksFallback(value string) bool {
	return strings.Contains(strings.ReplaceAll(value, "_", "-"), FallbackMarker)
}

// PurgeBeforeInit and PurgeAfterInit are the packages of Purged and PurgedAfterInit the build
// removes, a declared one included: it is installed again after the init stage.
func (Params) PurgeBeforeInit() []string { return Purged }
func (Params) PurgeAfterInit() []string  { return PurgedAfterInit }

// own are packages the bundle's boot and stack run on, which the build's last step finds
// installed: no step after theirs removes them.
var own = []string{"containerd.io", "docker-ce", "docker-compose-plugin", "dracut", "linux-image-generic", "nftables", "openssh-server", "systemd", "systemd-resolved", "systemd-sysv"}

// Own are the packages the build's last step finds installed, sorted.
func (Params) Own() []string { return own }

// unitDir is where the bundle's units are, in its tree and in the image: /usr/lib leaves with the
// image, where /etc/systemd is Kairos's persistent state (Dockerfile.tmpl).
const unitDir = "files/usr/lib/systemd/system"

// Units are the bundle's own units (files/usr/lib/systemd/system/NAME*), by their names in the
// image, sorted: 02_NAME_retire.yaml parks the copies earlier bundles left in /etc.
func (p Params) Units() []string {
	var out []string
	entries, _ := files.ReadDir(unitDir)
	for _, e := range entries {
		if !e.IsDir() && strings.HasPrefix(e.Name(), placeholder) {
			out = append(out, strings.Replace(e.Name(), placeholder, p.Name, 1))
		}
	}
	sort.Strings(out)
	return out
}

// Enabled are the units of Units that multi-user.target wants (their [Install] section): the
// image links them into /usr/lib's multi-user.target.wants.
func (p Params) Enabled() []string {
	var out []string
	for _, u := range p.Units() {
		raw, _ := files.ReadFile(unitDir + "/" + strings.Replace(u, p.Name, placeholder, 1))
		if strings.Contains(string(raw), "\n[Install]\nWantedBy=multi-user.target\n") {
			out = append(out, u)
		}
	}
	return out
}

// Absent are the purged packages the build fails on finding after its purges, sorted.
func (p Params) Absent() []string {
	out := append(p.undeclared(Purged), p.undeclared(PurgedAfterInit)...)
	sort.Strings(out)
	return out
}

func (p Params) undeclared(names []string) []string {
	var out []string
	for _, n := range names {
		if _, ok := p.Packages[n]; !ok {
			out = append(out, n)
		}
	}
	return out
}

// placeholder in a file's path is replaced by the project's name.
const placeholder = "NAME"

// KairosInitRelease is the kairos-init release whose 08_grub.yaml the bundle's boot assessment is
// derived from: the bundle's build refuses another (the Dockerfile names it too).
const KairosInitRelease = "v4.9.3"

// PreloadDir is the directory of the context the image archives go to, and CtlDir the one
// <short>-stow goes to.
const (
	PreloadDir = "preload"
	CtlDir     = "ctl"
)

// Dockerfile renders the bundle's Dockerfile.
func Dockerfile(p Params) ([]byte, error) {
	if err := p.check(); err != nil {
		return nil, err
	}
	return render("Dockerfile", dockerfile, p)
}

// WriteContext writes the files the Dockerfile copies into dir, an empty build context, and
// creates its PreloadDir and CtlDir.
func WriteContext(dir string, p Params) error {
	if err := p.check(); err != nil {
		return err
	}
	err := fs.WalkDir(files, "files", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		raw, err := files.ReadFile(name)
		if err != nil {
			return err
		}
		out, err := render(name, string(raw), p)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, filepath.FromSlash(strings.ReplaceAll(name, placeholder, p.Name)))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		return os.WriteFile(dst, out, mode(name))
	})
	if err != nil {
		return err
	}
	own, err := ownFiles(p)
	if err != nil {
		return err
	}
	for f, body := range own {
		dst := filepath.Join(dir, "files", filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, body, 0o644); err != nil {
			return err
		}
	}
	if err := os.Mkdir(filepath.Join(dir, PreloadDir), 0o755); err != nil {
		return err
	}
	return os.Mkdir(filepath.Join(dir, CtlDir), 0o755)
}

// networkDir is where the image's own networkd files go: the release's, read-only, so a rollback
// takes its own back (/etc is Kairos's persistent state, which no image's file is removed from).
const networkDir = "usr/lib/systemd/network"

// PrimaryUnits are the networkd files of the primary interface's addressing, in the order networkd
// takes them: the override `network set` makes, then the cloud-config's.
func PrimaryUnits(name string) []string {
	return []string{"01-" + name + "-override.network", "05-" + name + "-static.network"}
}

// InterfaceUnit is the networkd file of a role's: the cloud-config's addressing of a NIC, or the
// image's own file of a tun device, which a service opens and addresses.
func InterfaceUnit(name, role string) string { return "10-" + name + "-" + role + ".network" }

// InterfaceUnits are the networkd files of a secondary NIC's addressing, in the order networkd
// takes them: the override `network set --role` makes (rendered under /run, so a release that
// does not render it has none), then the cloud-config's or `network attach`'s.
func InterfaceUnits(name, role string) []string {
	return []string{"09-" + name + "-" + role + "-override.network", InterfaceUnit(name, role)}
}

// UnnamedUnit is the networkd file the cloud-config writes when the VM names its NICs by role:
// it leaves every NIC no role names (the kernel's en* and eth* names) unaddressed. It sorts after
// the roles' files and before Kairos's DHCP default, which would otherwise configure such a NIC.
func UnnamedUnit(name string) string { return "15-" + name + "-unnamed.network" }

// InterfaceLink is the udev .link file the cloud-config names a NIC role's NIC with (by its MAC).
func InterfaceLink(name, role string) string { return "10-" + name + "-" + role + ".link" }

// ownFiles are the image's files rendered from host.interfaces and host.uplinks, by path under its
// root.
func ownFiles(p Params) (map[string][]byte, error) {
	out, err := bridgeFiles(p)
	maps.Copy(out, interfaceFiles(p))
	maps.Copy(out, uplinkFiles(p))
	maps.Copy(out, resolverFiles(p))
	return out, err
}

// interfaceFiles are the image's networkd files of host.interfaces, by path under the image's root:
// each NIC's MTU and policy routing, a drop-in of the file its addressing comes from (the
// cloud-config's, at install, and the override's: the primary's two, a secondary's two); each tun device's whole file, which matches it by
// name once its service opens it, keeps the addresses the service gives it, and waits for no carrier.
func interfaceFiles(p Params) map[string][]byte {
	out := map[string][]byte{}
	for _, role := range slices.Sorted(maps.Keys(p.Interfaces)) {
		i := p.Interfaces[role]
		content := []byte(InterfaceNetwork(p.Name, role, i))
		switch {
		case i.Bridge():
			// bridgeFiles' own.
		case i.Kind != spec.InterfaceTUN && i.MTU == 0 && len(i.RoutingPolicyRules)+len(i.Routes) == 0:
			// A NIC that sets nothing of its own needs no drop-in.
		case i.Kind == spec.InterfaceTUN:
			out[networkDir+"/"+InterfaceUnit(p.Name, role)] = content
		case i.Primary:
			units := PrimaryUnits(p.Name)
			if p.Uplinks != nil {
				units = append(units, LastResortUnit(p.Name))
			}
			for _, u := range units {
				out[networkDir+"/"+u+".d/50-"+p.Name+".conf"] = content
			}
		default:
			for _, u := range InterfaceUnits(p.Name, role) {
				out[networkDir+"/"+u+".d/50-"+p.Name+".conf"] = content
			}
		}
	}
	return out
}

// InterfaceNetwork is a role's networkd settings as project name's file gives them: a tun device's
// whole file (it matches the device by name once its service opens it, keeps the addresses the
// service gives it, and waits for no carrier), a NIC's drop-in of its MTU and policy routing.
func InterfaceNetwork(name, role string, i spec.HostInterface) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s's interface %s (host.interfaces): %s\n", name, role, i.Reason)
	if i.Kind == spec.InterfaceTUN {
		fmt.Fprintf(&b, "[Match]\nName=%s\n\n[Network]\nLinkLocalAddressing=no\nIPv6AcceptRA=no\nKeepConfiguration=yes\nConfigureWithoutCarrier=yes\n\n[Link]\nRequiredForOnline=no\n", i.DeviceName(role))
		if i.MTU != 0 {
			fmt.Fprintf(&b, "MTUBytes=%d\n", i.MTU)
		}
	} else if i.MTU != 0 {
		fmt.Fprintf(&b, "[Link]\nMTUBytes=%d\n", i.MTU)
	}
	section := func(name string, entries []map[string]string) {
		for _, e := range entries {
			fmt.Fprintf(&b, "\n[%s]\n", name)
			for _, k := range slices.Sorted(maps.Keys(e)) {
				fmt.Fprintf(&b, "%s=%s\n", k, e[k])
			}
		}
	}
	section("RoutingPolicyRule", i.RoutingPolicyRules)
	section("Route", i.Routes)
	return b.String()
}

// mode is a file's mode in the image: the scripts under usr/sbin run.
func mode(name string) os.FileMode {
	if path.Dir(name) == "files/usr/sbin" {
		return 0o755
	}
	return 0o644
}

// check refuses Params a template would render into empty paths: missingkey=error does not see
// an empty field.
func (p Params) check() error {
	if p.Name == "" || p.Ctl == "" {
		return fmt.Errorf("kairos: the project's name and its installer's are required (%q, %q)", p.Name, p.Ctl)
	}
	// What lint checks, again: the modules and packages are written into the build's shell and
	// modprobe's files.
	for name, m := range p.Modules {
		if !spec.ModuleName.MatchString(name) || strings.ContainsFunc(m.Reason, unicode.IsControl) {
			return fmt.Errorf("host.modules.%s: not a module's name, or a reason of more than one line (`stowage lint`)", name)
		}
		for o, v := range m.Options {
			if !spec.ModuleOption.MatchString(o) || !spec.ModuleValue.MatchString(v) {
				return fmt.Errorf("host.modules.%s.options: %q=%q (`stowage lint`)", name, o, v)
			}
		}
	}
	for name := range p.Packages {
		_, takes := TakesLinks(name)
		if _, owned := OwnedPackage(name); owned || takes || !spec.PackageName.MatchString(name) {
			return fmt.Errorf("host.packages.%s: not a package's name, one of the bundle's own, or one taking its links (`stowage lint`)", name)
		}
	}
	for role, i := range p.Interfaces {
		valid := spec.InterfaceName.MatchString(role) && !strings.ContainsFunc(i.Reason, unicode.IsControl) && (i.Device == "" || spec.ValidTunDevice(i.Device))
		for _, entries := range [][]map[string]string{i.RoutingPolicyRules, i.Routes} {
			for _, e := range entries {
				for key, v := range e {
					valid = valid && (slices.Contains(spec.RoutingPolicyRuleKeys, key) || slices.Contains(spec.RouteKeys, key)) && spec.RoutingValue.MatchString(v)
				}
			}
		}
		if !valid {
			return fmt.Errorf("host.interfaces.%s: not an interface's name, a reason of one line, or networkd's settings (`stowage lint`)", role)
		}
	}
	if u := p.Uplinks; u != nil {
		for _, role := range u.Order {
			if i, ok := p.Interfaces[role]; !ok || !i.NIC() && !i.Radio() {
				return fmt.Errorf("host.uplinks.order: %q: neither a NIC role nor a radio (`stowage lint`)", role)
			}
		}
		if a := u.App; (a != nil) != (len(p.Radios()) > 0) || a != nil && (a.UID < spec.MinAppUID || a.UID > spec.MaxAppUID) {
			return errors.New("host.uplinks.app: not the service and the uid driving the radios (`stowage lint`)")
		}
		if len(p.ManagedUplinks()) == 0 {
			return errors.New("host.uplinks.order: no NIC beside the primary (`stowage lint`)")
		}
		if err := spec.ValidUplinkCheck(u.CheckURL()); err != nil {
			return fmt.Errorf("host.uplinks.check: %q: %w (`stowage lint`)", u.Check, err)
		}
	}
	for path, f := range p.Firmware {
		if len(path) > 200 || !spec.FirmwarePath.MatchString(path) || strings.ContainsFunc(f.Reason, unicode.IsControl) {
			return fmt.Errorf("host.firmware.%s: not a firmware file's path, or a reason of more than one line (`stowage lint`)", path)
		}
	}
	for name, a := range p.KernelArgs {
		if _, owned := OwnedKernelArg(name); owned || MarksFallback(a.Value) || !spec.KernelArgName.MatchString(name) || a.Value != "" && !spec.KernelArgValue.MatchString(a.Value) {
			return fmt.Errorf("host.kernel_args.%s: not a kernel argument's name or value, or one of Kairos's own (`stowage lint`)", name)
		}
	}
	return nil
}

func render(name, text string, data any) ([]byte, error) {
	t, err := template.New(name).Option("missingkey=error").Parse(text)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, data); err != nil {
		return nil, fmt.Errorf("render %s: %w", name, err)
	}
	return b.Bytes(), nil
}

// BundleRecipe is a digest of what the bundle is built from before rendering: its Dockerfile and
// files. A change to either changes the bundle ship builds.
func BundleRecipe() string {
	var names []string
	_ = fs.WalkDir(files, "files", func(name string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, name)
		}
		return err
	})
	sort.Strings(names)
	// The bundle records its unpacked size (publish's RootfsAnnotation), which its disks need: a
	// bundle built before it did is rebuilt.
	kv := []string{"Dockerfile", dockerfile, "records", "rootfs-mib"}
	for _, n := range names {
		raw, _ := files.ReadFile(n)
		kv = append(kv, n, fmt.Sprintf("%o:%s", mode(n), raw))
	}
	return sum(append(kv, rendered()...)...)
}

// rendered are the values of Params' constant methods, which the Dockerfile and the files render:
// a change to one changes the bundle, as a change to a template does. Every such method is here
// (TestEveryRenderedConstantIsInTheRecipe); those reading the project (Units, Enabled, Absent, ManagedUplinks, WiredUplinks, Radios, RadioLinks, Manages, OnlineWait, Bridges, BridgeOuts)
// follow the files and the project, which their node's inputs hold.
func rendered() []string {
	var p Params
	out := []string{
		"BackupSchedule", p.BackupSchedule(), "JournalLimit", p.JournalLimit(), "BackupRetry", p.BackupRetry(),
		"BackupStartLimit", p.BackupStartLimit(), "Held", p.Held(), "PurgeBeforeInit", strings.Join(p.PurgeBeforeInit(), " "),
		"PurgeAfterInit", strings.Join(p.PurgeAfterInit(), " "), "Own", strings.Join(p.Own(), " "),
		"LinkTakers", strings.Join(p.LinkTakers(), " "), "Resolver", p.Resolver(), "RadioUser", p.RadioUser(),
	}
	// The files rendered from host.interfaces and host.uplinks, for a project of each kind of role.
	p = Params{Name: "name", Uplinks: &spec.Uplinks{Order: []string{"lan", "wan", "air", "cell"}, App: &spec.UplinksApp{}}, Interfaces: map[string]spec.HostInterface{
		"lan": {Primary: true, MTU: 1500}, "wan": {}, "air": {Kind: spec.InterfaceWiFi}, "cell": {Kind: spec.InterfaceWWAN}, "tun0": {Kind: spec.InterfaceTUN, MTU: 1500},
		"home": {Kind: spec.InterfaceBridge, Members: []string{"port"}, Address: "10.0.0.1/24", DHCP: &spec.DHCP{Pool: "10.0.0.2-10.0.0.9"}}, "port": {},
		"edge": {RoutingPolicyRules: []map[string]string{{"Table": "1"}}, Routes: []map[string]string{{"Table": "1"}}}}}
	own, _ := ownFiles(p)
	for _, f := range slices.Sorted(maps.Keys(own)) {
		out = append(out, f, string(own[f]))
	}
	out = append(out, "Installed", strings.Join(slices.Sorted(maps.Keys(p.Installed())), " "))
	for _, u := range slices.Sorted(maps.Keys(p.RadioUnits())) {
		out = append(out, u, p.RadioUnits()[u])
	}
	return out
}

// DiskRecipe is a digest of what the disk images are made with: the pinned auroraboot, the
// qemu-img image's recipe and the OVA descriptor.
func DiskRecipe() string {
	return sum("auroraboot", Auroraboot, "flags", strings.Join(auroraFlags, " "), "sizing", sizing, "disktools", disktools, "ovf", ovf,
		"qcow2", qcow2Cmd, "ova", ovaScript, "vhd", vhdScript, "gce", gceScript, "iso", isoConfig, "iso-slot", fmt.Sprint(SeedSlot), "iso-pad", string(PadSeed(nil, 200)), "netboot", strings.Join(netbootArgs, " "), "netboot-files", fmt.Sprint(NetbootFiles, netbootFrom), "ustar", fmt.Sprint(ustarLimit))
}

func sum(kv ...string) string {
	h := sha256.New()
	for _, s := range kv {
		fmt.Fprintf(h, "%d:%s", len(s), s)
	}
	return fmt.Sprintf("sha256:%x", h.Sum(nil))
}
