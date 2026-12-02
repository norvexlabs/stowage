package install

import (
	"archive/tar"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	mathbits "math/bits"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/kairos"
)

// checkBaseURL checks --base-url, the URL a netbooted machine reads its files from: https, a host,
// no user, query nor fragment. It returns it without a trailing slash.
func checkBaseURL(v string) (string, error) {
	u, err := url.Parse(v)
	switch {
	case err != nil:
		return "", fmt.Errorf("--base-url %q: %w", v, err)
	case u.Scheme == "http":
		return "", fmt.Errorf("--base-url %s: https, not http: the installer's root filesystem and the cloud-config come from it, and over http anyone on the path could replace them (serve the files over https: a certificate of a public CA, or with --registry-ca one of that CA, which the boot script gives the installer as its one CA)", v)
	case u.Scheme != "https" || u.Host == "" || u.Opaque != "":
		return "", fmt.Errorf("--base-url %q: an https URL (https://boot.example.com/notes)", v)
	case u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.ForceQuery:
		return "", fmt.Errorf("--base-url %s: no user, query or fragment: the files' names are appended to it", v)
	case strings.ContainsAny(v, " \t\n\"'$;\\"):
		return "", fmt.Errorf("--base-url %q: no space, quote, '$', ';' or backslash: it is written into the boot script and the kernel's command line", v)
	}
	return strings.TrimRight(v, "/"), nil
}

// netbootNames are the files a netbooted machine reads, as vm create writes them beside its boot
// script: the release's kernel, initrd and root filesystem (named from base, shared by every
// machine of the release), its boot script, its cloud-config and, with a CA, the CA. The script's
// and the cloud-config's names carry token: the cloud-config holds the one-time SSH host key, so
// its URL is not one anyone can guess.
type netbootNames struct {
	Kernel, Initrd, Rootfs string
	Script, Seed, CA       string
}

func netbootFiles(base, host, token string) netbootNames {
	return netbootNames{Kernel: base + "-kernel", Initrd: base + "-initrd", Rootfs: base + ".squashfs",
		Script: host + "-" + token + ".ipxe", Seed: host + "-" + token + "-user-data.yaml", CA: host + "-ca.pem"}
}

// netbootScripts are the boot scripts of host in dir, whatever their token: <host>-<token>.ipxe;
// none when dir does not exist. A dir that cannot be listed (read: os.ReadDir) is an error: the
// scripts are not known.
func netbootScripts(dir, host string, read func(string) ([]os.DirEntry, error)) ([]string, error) {
	entries, err := read(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("--out: %w", err)
	}
	re := regexp.MustCompile("^" + regexp.QuoteMeta(host) + "-[0-9a-f]{16}\\.ipxe$")
	var out []string
	for _, e := range entries {
		if re.MatchString(e.Name()) {
			out = append(out, filepath.Join(dir, e.Name()))
		}
	}
	return out, nil
}

// netbootToken is a netbooted machine's files' random token: 16 hex digits.
func netbootToken() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// initrdCA is where the boot script puts the CA in the installer's initrd: its trust store, which
// it replaces (the initrd reads <base-url>'s files alone).
const initrdCA = "/etc/ssl/certs/ca-certificates.crt"

// ipxeScript is a machine's iPXE boot script: the release's installer booted from base, which
// installs the OS on the machine's disk with the cloud-config at base (kairos.config_url), on the
// network m.Net names — from iPXE's own settings of the NIC it boots from with the boot mode
// (static from then on), the address given with static, DHCP with dhcp. ca: the boot gives the
// installer's initrd the CA (n.CA) as its trust store.
func ipxeScript(name, ctl, base string, n netbootNames, m Machine, ca bool) string {
	var ip string
	switch {
	case m.BootNet:
		ip = "ip=${netX/ip}::${netX/gateway}:${netX/netmask}:${hostname}:boot:none ifname=boot:${netX/mac} nameserver=${dns}"
	case m.Net.Mode == "static":
		p, _ := netip.ParsePrefix(m.Net.Address)
		var mask [4]byte
		binary.BigEndian.PutUint32(mask[:], ^uint32(0)<<(32-p.Bits()))
		ip = fmt.Sprintf("ip=%s::%s:%s:%s:boot:none ifname=boot:${netX/mac}", p.Addr(), m.Net.Gateway, netip.AddrFrom4(mask), m.Hostname)
		for _, d := range m.Net.DNS {
			ip += " nameserver=" + d
		}
	default:
		ip = "ip=dhcp"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#!ipxe\n# %s's machine %s, written by `%s vm create`: it installs the OS on its disk, then reboots into it.\n", name, m.Hostname, ctl)
	fmt.Fprintf(&b, "kernel %s/%s rd.overlay rd.live.overlay.overlayfs rd.neednet=1 %s rd.cos.disable root=live:%s/%s netboot install-mode kairos.config_url=%s/%s console=tty1\n",
		base, n.Kernel, ip, base, n.Rootfs, base, n.Seed)
	fmt.Fprintf(&b, "initrd %s/%s\n", base, n.Initrd)
	if ca {
		fmt.Fprintf(&b, "initrd %s/%s %s mode=644\n", base, n.CA, initrdCA)
	}
	b.WriteString("boot\n")
	return b.String()
}

// extractNetboot writes the netboot disk's files (kairos.NetbootFiles, in its tar in that order)
// into dir as n names them, each replaced whole; the tar holds nothing else.
func extractNetboot(tarPath, dir string, n netbootNames) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	dst := map[string]string{"kernel": n.Kernel, "initrd": n.Initrd, "rootfs.squashfs": n.Rootfs}
	tr := tar.NewReader(f)
	for i, want := range kairos.NetbootFiles {
		h, err := tr.Next()
		if err != nil {
			return fmt.Errorf("the netboot disk: %s missing: %w", want, err)
		}
		if h.Name != want || h.Typeflag != tar.TypeReg {
			return fmt.Errorf("the netboot disk: file %d is %q, not the file %s", i+1, h.Name, want)
		}
		if err := writeAtomic(filepath.Join(dir, dst[want]), io.LimitReader(tr, h.Size), 0o644, nil); err != nil {
			return err
		}
	}
	if _, err := tr.Next(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("the netboot disk holds more than %s", strings.Join(kairos.NetbootFiles, ", "))
	}
	return nil
}

// netbootCAStage is the seed's step giving the netbooted installer's root the CA ca, in its rootfs
// stage: immucore runs it in the initrd, whose trust store the boot script gave the CA, before it
// fetches the cloud-config again in the installer's root (its initramfs stage, chrooted) and
// kairos-agent's install reads it there once more; the installed system's own boots trust it from
// the seed's boot stage (VMRegistryCA). On a live boot alone.
func netbootCAStage(name string, ca []byte) []stage {
	tmp := "/run/" + name + "-netboot-ca.pem"
	return []stage{{
		Name:  name + ": the CA for the installer's root",
		If:    "[ -e /run/cos/live_mode ] && [ ! -e " + tmp + " ]",
		Files: []cloudFile{{Path: tmp, Permissions: 0o644, Content: string(ca)}},
		// The file is the mark: a second run of the stage appends nothing.
		Commands: []string{"cat " + tmp + " >> /sysroot" + initrdCA},
	}}
}

// BootNetworkOEM is the cloud-config the netbooted installer writes into the installed system's
// OEM partition with `vm create --network boot`: the network the boot was given, as --network
// static writes it (the primary's networkd file, matching match, and the install's network as
// data), 94_ sorting before the seed's own (95_userdata), whose network step reloads networkd.
func BootNetworkOEM(name string) string { return "/oem/94_" + name + "-boot-network.yaml" }

// bootNetwork reads the network a netboot was given from its kernel command line: dracut's
// ip=<address>::<gateway>:<netmask>:<host>:<device>:none, once, and its nameserver= servers.
func bootNetwork(cmdline string) (NetConfig, error) {
	var ip []string
	var dns []string
	for _, f := range strings.Fields(cmdline) {
		switch {
		case strings.HasPrefix(f, "ip="):
			if ip != nil {
				return NetConfig{}, errors.New("the kernel's command line has more than one ip=")
			}
			ip = strings.Split(strings.TrimPrefix(f, "ip="), ":")
		case strings.HasPrefix(f, "nameserver="):
			if d := strings.TrimPrefix(f, "nameserver="); d != "" {
				dns = append(dns, d)
			}
		}
	}
	if len(ip) < 7 || ip[6] != "none" {
		return NetConfig{}, fmt.Errorf("the kernel's command line has no static ip=<address>::<gateway>:<netmask>:<host>:<device>:none (it has %q)", strings.Join(ip, ":"))
	}
	a, err := netip.ParseAddr(ip[0])
	if err != nil || !a.Is4() {
		return NetConfig{}, fmt.Errorf("ip=: address %q is not an IPv4 address", ip[0])
	}
	mask, err := netip.ParseAddr(ip[3])
	if err != nil || !mask.Is4() {
		return NetConfig{}, fmt.Errorf("ip=: netmask %q is not an IPv4 netmask", ip[3])
	}
	m4 := mask.As4()
	m := binary.BigEndian.Uint32(m4[:])
	bits := mathbits.OnesCount32(m)
	if m != ^uint32(0)<<(32-bits) {
		return NetConfig{}, fmt.Errorf("ip=: netmask %s is not a prefix's", mask)
	}
	return validNet(NetConfig{Mode: "static", Address: netip.PrefixFrom(a, bits).String(), Gateway: ip[2], DNS: dns})
}

// bootNetworkOEMContent is BootNetworkOEM's cloud-config for the network c, its primary matched by
// match (a [Match] setting).
func bootNetworkOEMContent(name, ctl, match string, c NetConfig) ([]byte, error) {
	netYAML, err := yaml.Marshal(c)
	if err != nil {
		return nil, err
	}
	cc := cloudConfig{Stages: map[string][]stage{"boot": {{
		Name: name + ": the network the netboot was given",
		If:   notLive,
		Files: []cloudFile{
			{Path: "/etc/systemd/network/" + staticUnit(name), Permissions: 0o644, Content: "[Match]\n" + match + "\n\n" + networkSections(c)},
			{Path: InstallNetworkFile(name), Permissions: 0o644, Content: string(netYAML)},
		},
	}}}}
	out, err := yaml.Marshal(cc)
	if err != nil {
		return nil, err
	}
	return append(fmt.Appendf(nil, "#cloud-config\n# %s: the network `%s vm create --network boot` took from the netboot.\n", name, ctl), out...), nil
}

// bootNetworkCmd is the hidden verb the netbooted installer runs after the install, in the
// installed system's root: it writes BootNetworkOEM.
const bootNetworkCmd = "boot-network"

// bootNetworkCommand is bootNetworkCmd over the release r: the network of the kernel's command
// line (--cmdline, /proc/cmdline), the primary matched by --match.
func bootNetworkCommand(r *Release) *cobra.Command {
	var cmdline, match, out string
	cmd := &cobra.Command{
		Use:    bootNetworkCmd,
		Short:  "Write the network the netboot was given as the installed system's (run after a netboot's install)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(*cobra.Command, []string) error {
			raw, err := os.ReadFile(cmdline)
			if err != nil {
				return err
			}
			c, err := bootNetwork(string(raw))
			if err != nil {
				return err
			}
			b, err := bootNetworkOEMContent(r.Spec.Name, r.Ctl(), match, c)
			if err != nil {
				return err
			}
			return writeAtomic(out, strings.NewReader(string(b)), 0o600, nil)
		},
	}
	cmd.Flags().StringVar(&cmdline, "cmdline", "/proc/cmdline", "the kernel's command line")
	cmd.Flags().StringVar(&match, "match", everyNIC, "the primary's [Match] setting")
	cmd.Flags().StringVar(&out, "out", "", "the file written")
	_ = cmd.MarkFlagRequired("out")
	return cmd
}

// bootNetworkStep is the seed's after-install command writing BootNetworkOEM.
func bootNetworkStep(name, ctl, match string) string {
	return "/usr/sbin/" + ctl + " " + bootNetworkCmd + " --match " + shellQuote(match) + " --out " + BootNetworkOEM(name)
}

// writeNetboot writes a netbooted machine's files in out from the netboot disk downloaded as
// disk (in a directory of the run's, which the caller removes): the release's kernel, initrd and root filesystem, the machine's boot
// script reading them at base, and with a CA (ca, the mirror's) the CA the script gives the
// installer. It returns the boot script's path.
func (in *Installer) writeNetboot(disk, out, base string, n netbootNames, m Machine, ca []byte) (string, error) {
	if err := extractNetboot(disk, out, n); err != nil {
		return "", err
	}
	// The script last: a CA written without it is the machine's file a re-run refuses, which
	// names it.
	if ca != nil {
		if err := writeAtomic(filepath.Join(out, n.CA), strings.NewReader(string(ca)), 0o644, nil); err != nil {
			return "", err
		}
	}
	script := filepath.Join(out, n.Script)
	return script, writeAtomic(script, strings.NewReader(ipxeScript(in.R.Spec.Name, in.R.Ctl(), base, n, m, ca != nil)), 0o644, nil)
}
