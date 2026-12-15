package install

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
)

// netbootTar is a netboot disk of names, in that order, each holding "a <name>".
func netbootTar(t *testing.T, names ...string) []byte {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, n := range names {
		data := []byte("a " + n)
		if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(data)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A netbooted machine: the release's kernel, initrd and root filesystem out of the netboot disk
// (which goes), the machine's boot script reading them and its cloud-config at --base-url with
// the network the boot was given, and the mirror's CA in the installer's initrd. The seed installs
// on the disk and reboots, sizes the state partition as the disk set's build did, gives the
// installer's root the CA, and writes the boot's network as the installed system's.
func TestVMCreateMetalIPXEWritesTheFilesToServe(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "netboot", "qcow2")
	ca := caFile(t)
	set := func(o *Options) {
		o.TLS, o.Set, o.RegistryCA = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}, ca
	}
	if err := v.create(VMCreate{Platform: "metal-ipxe", Hostname: "notes-1", User: "ops", Device: "/dev/sda", Network: "boot", BaseURL: "https://boot.example.org/notes/"}, set); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	tok := netbootTokenOf(t, v.out, "notes-1")
	entries, _ := os.ReadDir(v.out)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := slices.Sorted(slices.Values([]string{"notes-1-ca.pem", "notes-1-" + tok + "-user-data.yaml", "notes-1-" + tok + ".ipxe", "notes-1.0.0-1-initrd", "notes-1.0.0-1-kernel", "notes-1.0.0-1.squashfs"})); !slices.Equal(names, want) {
		t.Fatalf("wrote %v, not %v", names, want)
	}
	for f, want := range map[string]string{"notes-1.0.0-1-kernel": "a kernel", "notes-1.0.0-1-initrd": "a initrd", "notes-1.0.0-1.squashfs": "a rootfs.squashfs"} {
		if got, _ := os.ReadFile(filepath.Join(v.out, f)); string(got) != want {
			t.Errorf("%s: %q", f, got)
		}
	}
	caPEM, _ := os.ReadFile(ca)
	if got, _ := os.ReadFile(filepath.Join(v.out, "notes-1-ca.pem")); !bytes.Equal(got, caPEM) {
		t.Errorf("CA %q", got)
	}
	script, _ := os.ReadFile(filepath.Join(v.out, "notes-1-"+tok+".ipxe"))
	for _, s := range []string{
		"#!ipxe\n",
		"kernel https://boot.example.org/notes/notes-1.0.0-1-kernel rd.overlay rd.live.overlay.overlayfs rd.neednet=1 ip=${netX/ip}::${netX/gateway}:${netX/netmask}:${hostname}:boot:none ifname=boot:${netX/mac} nameserver=${dns} rd.cos.disable root=live:https://boot.example.org/notes/notes-1.0.0-1.squashfs netboot install-mode kairos.config_url=https://boot.example.org/notes/notes-1-" + tok + "-user-data.yaml console=tty1\n",
		"initrd https://boot.example.org/notes/notes-1.0.0-1-initrd\n",
		"initrd https://boot.example.org/notes/notes-1-ca.pem /etc/ssl/certs/ca-certificates.crt mode=644\nboot\n",
	} {
		if !strings.Contains(string(script), s) {
			t.Errorf("no %q in the boot script:\n%s", s, script)
		}
	}
	ud, _ := os.ReadFile(filepath.Join(v.out, "notes-1-"+tok+"-user-data.yaml"))
	_, cc := cloudSettings(t, string(ud))
	if i := cc.Install; i == nil || !i.Auto || i.Device != "/dev/sda" || i.Poweroff || !i.Reboot || i.Partitions == nil || i.Partitions.State.Size != 10500 ||
		i.GrubOptions == nil || i.GrubOptions.ExtraCmdline != "console=tty1" {
		t.Errorf("install block %+v", cc.Install)
	}
	if rs := cc.Stages["rootfs"]; len(rs) != 1 || rs[0].If != "[ -e /run/cos/live_mode ] && [ ! -e /run/notes-netboot-ca.pem ]" ||
		len(rs[0].Files) != 1 || rs[0].Files[0].Content != string(caPEM) || !slices.Equal(rs[0].Commands, []string{"cat /run/notes-netboot-ca.pem >> /sysroot/etc/ssl/certs/ca-certificates.crt"}) {
		t.Errorf("rootfs stage %+v", rs)
	}
	if ai := cc.Stages["after-install-chroot"]; len(ai) != 1 || !slices.Equal(ai[0].Commands, []string{afterInstallMove,
		"/usr/sbin/notes-stow boot-network --match 'Name=en* eth*' --out /oem/94_notes-boot-network.yaml"}) {
		t.Errorf("after-install %+v", ai)
	}
	for _, st := range cc.Stages["boot"] {
		for _, f := range st.Files {
			if f.Path == "/etc/systemd/network/"+staticUnit("notes") || f.Path == InstallNetworkFile("notes") {
				t.Errorf("the seed writes the primary's network itself (%s): the boot's is the installer's", f.Path)
			}
		}
	}
	for _, s := range []string{"On Bare metal, booted from the network (iPXE, amd64):", "reboots into it"} {
		if !strings.Contains(v.out2(), s) {
			t.Errorf("no %q in:\n%s", s, v.out2())
		}
	}
	files := strings.Join([]string{filepath.Join(v.out, "notes-1-"+tok+".ipxe"), filepath.Join(v.out, "notes-1-"+tok+"-user-data.yaml"), filepath.Join(v.out, "notes-1-ca.pem"),
		filepath.Join(v.out, "notes-1.0.0-1-kernel"), filepath.Join(v.out, "notes-1.0.0-1-initrd"), filepath.Join(v.out, "notes-1.0.0-1.squashfs")}, ", ")
	if st, err := os.Stat(filepath.Join(v.out, "notes-1-"+tok+"-user-data.yaml")); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the seed's mode: %v %v", st, err)
	}
	for _, want := range []string{"Wrote " + files + ".", "remove the seed (https://boot.example.org/notes/notes-1-" + tok + "-user-data.yaml) from the site", "1. Serve these files alone at --base-url, over https, never the directory (a .given file beside them holds secrets): " + files + ".",
		"its iPXE chaining https://boot.example.org/notes/notes-1-" + tok + ".ipxe ("} {
		if !strings.Contains(v.out2(), want) {
			t.Errorf("no %q in:\n%s", want, v.out2())
		}
	}
	// The script and the CA are the machine's: a second run for it is refused, as for its seed,
	// whatever its token.
	if err := os.Remove(filepath.Join(v.out, "notes-1-ca.pem")); err != nil {
		t.Fatal(err)
	}
	if err := v.create(VMCreate{Platform: "metal-ipxe", Hostname: "notes-1", User: "ops", Device: "/dev/sda", BaseURL: "https://boot.example.org/notes"}, set); err == nil || !strings.Contains(err.Error(), "notes-1-"+tok+".ipxe exists") {
		t.Errorf("a second run: %v", err)
	}
}

// The boot script takes the address given with static, and DHCP with dhcp; no CA, no CA's initrd.
func TestIPXEScriptNetworks(t *testing.T) {
	t.Parallel()
	n := netbootFiles("notes-1.0.0", "n1", "t")
	static := Machine{Hostname: "n1", Net: NetConfig{Mode: "static", Address: "192.0.2.10/26", Gateway: "192.0.2.1", DNS: []string{"192.0.2.53", "192.0.2.54"}}}
	s := ipxeScript("notes", "notes-stow", "https://b", n, static, false)
	if !strings.Contains(s, " ip=192.0.2.10::192.0.2.1:255.255.255.192:n1:boot:none ifname=boot:${netX/mac} nameserver=192.0.2.53 nameserver=192.0.2.54 rd.cos.disable ") || strings.Contains(s, "ca.pem") {
		t.Errorf("static:\n%s", s)
	}
	if s := ipxeScript("notes", "notes-stow", "https://b", n, Machine{Hostname: "n1", Net: NetConfig{Mode: "dhcp"}}, false); !strings.Contains(s, " ip=dhcp rd.cos.disable ") {
		t.Errorf("dhcp:\n%s", s)
	}
}

// --base-url is https, with no user, query, fragment or character the boot script or the kernel's
// command line would read otherwise; its trailing slash goes.
func TestCheckBaseURL(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ in, want, err string }{
		{"https://boot.example.org/notes/", "https://boot.example.org/notes", ""},
		{"https://192.0.2.5:8443", "https://192.0.2.5:8443", ""},
		{"http://boot.example.org", "", "https, not http"},
		{"ftp://boot.example.org", "", "an https URL"},
		{"https:///notes", "", "an https URL"},
		{"https://u:p@boot.example.org", "", "no user, query or fragment"},
		{"https://boot.example.org/?a=1", "", "no user, query or fragment"},
		{"https://boot.example.org/#x", "", "no user, query or fragment"},
		{"https://boot.example.org/a b", "", "no space"},
		{"https://boot.example.org/${x}", "", "no space"},
	} {
		got, err := checkBaseURL(c.in)
		if got != c.want || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %q %v, want %q %q", c.in, got, err, c.want, c.err)
		}
	}
}

// --network boot refuses --ipv6 (the boot gives the link its IPv4 address alone) but takes
// --stack-ipv6: the stack's unique local subnet needs nothing of the boot's network.
func TestVMCreateMetalIPXETakesTheStacksIPv6(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "netboot", "qcow2")
	set := func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	}
	if err := v.create(VMCreate{Platform: "metal-ipxe", Hostname: "notes-1", User: "ops", Device: "/dev/sda", Network: "boot", BaseURL: "https://boot.example.org/notes/", StackIPv6: new(true)}, set); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	ud, _ := os.ReadFile(filepath.Join(v.out, "notes-1-"+netbootTokenOf(t, v.out, "notes-1")+"-user-data.yaml"))
	if st, _ := cloudSettings(t, string(ud)); !st.IPv6 {
		t.Fatal("the install's settings leave the stack's IPv6 off")
	}
	if !strings.Contains(v.log.String(), "the stack's network: IPv6 too, the VM's link IPv4 alone (--stack-ipv6)") {
		t.Errorf("summary:\n%s", v.log)
	}
}

// What metal-ipxe takes alone, and what --network boot refuses.
func TestVMCreateMetalIPXERefusals(t *testing.T) {
	t.Parallel()
	set := func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	}
	ipxe := VMCreate{Platform: "metal-ipxe", Hostname: "n", User: "ops", Device: "/dev/sda", BaseURL: "https://b.example.org"}
	with := func(f func(*VMCreate)) VMCreate { c := ipxe; f(&c); return c }
	for _, c := range []struct {
		vm   VMCreate
		want string
	}{
		{with(func(c *VMCreate) { c.BaseURL = "" }), "--base-url is required"},
		{with(func(c *VMCreate) { c.BaseURL = "http://b.example.org" }), "https, not http"},
		{with(func(c *VMCreate) { c.Device = "" }), "--device is required"},
		{with(func(c *VMCreate) { c.Network, c.Address = "boot", "192.0.2.10/24" }), "with --network boot, the network boot gives them"},
		{with(func(c *VMCreate) { c.Network, c.IPv6 = "boot", true }), "--ipv6 with --network boot"},
		{VMCreate{Platform: "truenas", Hostname: "n", User: "ops", Network: "boot"}, "--network boot: the address a network boot was given, for --platform metal-ipxe alone"},
		{VMCreate{Platform: "truenas", Hostname: "n", User: "ops", BaseURL: "https://b.example.org"}, "--base-url is for a platform booted from the network (metal-ipxe), not truenas"},
	} {
		v := newVMCreate(t, "netboot", "qcow2")
		if err := v.create(c.vm, set); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.vm, err, c.want)
		}
		if _, err := os.Stat(v.out); err == nil {
			t.Errorf("%+v: a refused run wrote %s", c.vm, v.out)
		}
	}
}

// A netboot disk holds the three files in their order, and nothing else.
func TestExtractNetbootRefusesAnotherTar(t *testing.T) {
	t.Parallel()
	n := netbootFiles("b", "h", "t")
	for _, c := range []struct {
		names []string
		want  string
	}{
		{[]string{"kernel", "initrd"}, "rootfs.squashfs missing"},
		{[]string{"initrd", "kernel", "rootfs.squashfs"}, `file 1 is "initrd", not the file kernel`},
		{append(slices.Clone(kairos.NetbootFiles), "extra"), "holds more than kernel, initrd, rootfs.squashfs"},
	} {
		dir := t.TempDir()
		tarPath := filepath.Join(dir, "n.tar")
		if err := os.WriteFile(tarPath, netbootTar(t, c.names...), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := extractNetboot(tarPath, dir, n); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: %v, want %q", c.names, err, c.want)
		}
	}
}

// The network a netboot was given, read from the kernel's command line, is the installed system's,
// as --network static writes it; anything but one static IPv4 ip= is refused.
func TestBootNetworkReadsTheKernelsCommandLine(t *testing.T) {
	t.Parallel()
	c, err := bootNetwork("BOOT_IMAGE=x ip=192.0.2.10::192.0.2.1:255.255.255.0:n1:boot:none ifname=boot:52:54:00:aa:bb:cc nameserver=192.0.2.53 nameserver= console=tty1")
	if err != nil || c.Mode != "static" || c.Address != "192.0.2.10/24" || c.Gateway != "192.0.2.1" || !slices.Equal(c.DNS, []string{"192.0.2.53"}) {
		t.Fatalf("%+v %v", c, err)
	}
	oem, err := bootNetworkOEMContent("notes", "notes-stow", "Name=uplink", c)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"#cloud-config\n", "path: /etc/systemd/network/" + staticUnit("notes"), "Name=uplink\n", "Address=192.0.2.10/24\n", "DNS=192.0.2.53\n", "path: " + InstallNetworkFile("notes"), "if: '" + notLive + "'"} {
		if !strings.Contains(string(oem), s) {
			t.Errorf("no %q in:\n%s", s, oem)
		}
	}
	for _, c := range []struct{ cmdline, want string }{
		{"console=tty1", "no static ip="},
		{"ip=dhcp", "no static ip="},
		{"ip=192.0.2.10::192.0.2.1:255.255.255.0:n1:boot:dhcp", "no static ip="},
		{"ip=a ip=b", "more than one ip="},
		{"ip=2001:db8::1::::n1:boot:none", "no static ip="},
		{"ip=n1::192.0.2.1:255.255.255.0:n1:boot:none", "is not an IPv4 address"},
		{"ip=192.0.2.10::192.0.2.1:255.0.255.0:n1:boot:none", "is not a prefix's"},
		{"ip=192.0.2.10::192.0.2.1:24:n1:boot:none", "is not an IPv4 netmask"},
		{"ip=192.0.2.0::192.0.2.1:255.255.255.0:n1:boot:none", "network address"},
	} {
		if _, err := bootNetwork(c.cmdline); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.cmdline, err, c.want)
		}
	}
}

// vm seed gives a netbooted machine's files by name, its boot script and the CA, as vm create
// writes them; --disk-dir writes the release's kernel, initrd and root filesystem, not the disk.
func TestVMSeedMetalIPXE(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "netboot", "qcow2")
	ca, dir := caFile(t), t.TempDir()
	in := v.installer(func(o *Options) {
		o.TLS, o.RegistryCA = "internal", ca
		o.Set = map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	})
	s, err := in.SeedVM(context.Background(), &VMCreate{Platform: "metal-ipxe", Hostname: "notes-1", User: "ops", SSHKey: v.key, Device: "auto", BaseURL: "https://b.example.org/n/"}, SeedOptions{DiskDir: dir})
	if err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	n := s.Netboot
	caPEM, _ := os.ReadFile(ca)
	if n == nil {
		t.Fatal("no netboot")
	}
	tok := strings.TrimSuffix(strings.TrimPrefix(n.ScriptName, "notes-1-"), ".ipxe")
	if n.BaseURL != "https://b.example.org/n" || !tokenRE.MatchString(tok) || n.ConfigURL != "https://b.example.org/n/notes-1-"+tok+"-user-data.yaml" ||
		n.UserDataName != "notes-1-"+tok+"-user-data.yaml" || n.KernelName != "notes-1.0.0-1-kernel" || n.CAName != "notes-1-ca.pem" || n.CAPEM != string(caPEM) || s.DiskFile != nil {
		t.Fatalf("%+v %+v", n, s.DiskFile)
	}
	want := ipxeScript("notes", "notes-stow", "https://b.example.org/n", netbootFiles("notes-1.0.0-1", "notes-1", tok), Machine{Hostname: "notes-1", Net: NetConfig{Mode: "dhcp"}}, true)
	if n.BootScript != want {
		t.Errorf("boot script\n%s\nnot\n%s", n.BootScript, want)
	}
	for name, content := range map[string]string{n.KernelName: "a kernel", n.InitrdName: "a initrd", n.RootfsName: "a rootfs.squashfs"} {
		if got, _ := os.ReadFile(n.Files[name]); n.Files[name] != filepath.Join(dir, name) || string(got) != content {
			t.Errorf("%s: %s %q", name, n.Files[name], got)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 3 {
		t.Errorf("--disk-dir holds %v", entries)
	}
	if s.Disk["metal-ipxe"].Format != "netboot" {
		t.Errorf("disks %+v", s.Disk)
	}
}

// A netboot's files that cannot be written leave none of the machine's own (its seed, script, CA):
// the run again, once the cause is gone, is not refused.
func TestVMCreateMetalIPXEFailsBeforeTheSeed(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "netboot")
	set := func(o *Options) {
		o.TLS, o.Set, o.RegistryCA = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}, caFile(t)
	}
	block := filepath.Join(v.out, "notes-1.0.0-1-kernel", "x")
	if err := os.MkdirAll(block, 0o755); err != nil {
		t.Fatal(err)
	}
	c := VMCreate{Platform: "metal-ipxe", Hostname: "notes-1", User: "ops", Device: "/dev/sda", BaseURL: "https://b.example.org"}
	if err := v.create(c, set); err == nil {
		t.Fatal("a kernel that cannot be written")
	}
	if left, _ := filepath.Glob(filepath.Join(v.out, "notes-1-*")); len(left) != 0 {
		t.Errorf("%v written by a failed run", left)
	}
	if err := os.RemoveAll(filepath.Dir(block)); err != nil {
		t.Fatal(err)
	}
	if err := v.create(c, set); err != nil {
		t.Fatalf("the run again: %v", err)
	}
}

// A netboot disk without its state partition's size boots no netbooted machine, told why.
func TestVMCreateMetalIPXENeedsTheStateSize(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	c := registry.New(nil)
	repo, err := c.Repo(v.prefix + "/notes-disk")
	if err != nil {
		t.Fatal(err)
	}
	b := registry.Blob{MediaType: release.DiskMediaType("netboot"), Data: netbootTar(t, kairos.NetbootFiles...), Annotations: map[string]string{registry.TitleAnnotation: "notes-1.0.0.netboot"}}
	h, err := c.PutManifest(context.Background(), repo, registry.Manifest{ArtifactType: release.DiskArtifactType,
		Config: registry.Blob{MediaType: registry.EmptyMediaType, Data: []byte("{}")}, Layers: []registry.Blob{b},
		Annotations: map[string]string{release.DiskOSAnnotation: "23000"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.r.Manifest.Artifacts.Disks["netboot"] = h.String()
	err = v.create(VMCreate{Platform: "metal-ipxe", Hostname: "n", User: "ops", Device: "/dev/sda", BaseURL: "https://b.example.org"}, nil)
	if err == nil || !strings.Contains(err.Error(), `records no state partition's size in MiB (dev.stowage.disk.state-mib "")`) {
		t.Errorf("%v", err)
	}
}

// vm seed --disk-only answers whether a VM of the platform can be made from the registry, reading
// no machine setting (metal's --device, metal-ipxe's --base-url): a program's check before it
// destroys one. A platform the registry holds no disk for is refused, as vm seed refuses it.
func TestVMSeedDiskOnly(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "netboot", "iso")
	run := func(platform string) (string, error) {
		var out, errb bytes.Buffer
		o := v.installer(nil).O
		o.Out, o.Log = &out, &errb
		in := &Installer{R: v.r}
		var sets, setFiles, domains []string
		var answers string
		var noInput, accessible, takesTLS bool
		c := vmCreateCommand(in, &o, func() error { in.O = o; return nil }, func(bool) Prompter { return nil }, &sets, &setFiles, &domains, &answers, &noInput, &accessible, &takesTLS)
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		c.SetArgs([]string{"seed", "--json", "--disk-only", "--platform", platform, "--ssh-key", v.key})
		err := c.Execute()
		return out.String(), err
	}
	for p, format := range map[string]string{"metal": "iso", "metal-ipxe": "netboot"} {
		out, err := run(p)
		var d VMDiskSet
		if err != nil || json.Unmarshal([]byte(out), &d) != nil || d.Format != MachineFormat || d.Platform != p || d.Disk[p].Format != format || d.AppGiB == 0 || strings.Contains(out, "user_data") {
			t.Errorf("%s: %v %s", p, err, out)
		}
	}
	out, err := run("truenas")
	if r := oneStatusRefused(t, out); !isRefused(err) || !strings.Contains(r.Refused.Reason, "--platform truenas") {
		t.Errorf("no disk: %v %+v", err, r)
	}
}

// A netbooted server is no cloud: it takes the release's NICs, each by its MAC, and its SSH is not
// limited to this machine's public address (none is looked up).
func TestVMSeedMetalIPXEIsAServer(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "netboot")
	v.r.Spec.Host = &spec.Host{Interfaces: map[string]spec.HostInterface{"uplink": {Primary: true}, "edge": {}}}
	in := v.installer(func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
		o.PublicAddr = func(context.Context) (netip.Addr, error) { return netip.Addr{}, errors.New("looked up") }
	})
	s, err := in.SeedVM(context.Background(), &VMCreate{Platform: "metal-ipxe", Hostname: "notes-1", User: "ops", SSHKey: v.key, Device: "auto", BaseURL: "https://b.example.org",
		Network: "boot", Interfaces: []string{"uplink=mac=02:00:00:00:00:0a", "edge=dhcp,mac=02:00:00:00:00:0b"}}, SeedOptions{})
	if err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	if len(s.Interfaces) != 2 || len(s.Firewall.SSHSources) != 2 {
		t.Errorf("%+v %+v", s.Interfaces, s.Firewall)
	}
}

// tokenRE is a netbooted machine's files' token.
var tokenRE = regexp.MustCompile(`^[0-9a-f]{16}$`)

// netbootTokenOf is the token of host's boot script in dir, the one there.
func netbootTokenOf(t *testing.T, dir, host string) string {
	t.Helper()
	scripts, _ := filepath.Glob(filepath.Join(dir, host+"-*.ipxe"))
	if len(scripts) != 1 {
		t.Fatalf("boot scripts %v", scripts)
	}
	tok := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(scripts[0]), host+"-"), ".ipxe")
	if !tokenRE.MatchString(tok) {
		t.Fatalf("token %q", tok)
	}
	return tok
}

// A machine's boot scripts are its host name's alone, whatever their token: another host whose
// name begins with it (web-01 beside web) is not taken for it.
func TestNetbootScriptsAreTheHostsAlone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, f := range []string{"web-01-0123456789abcdef.ipxe", "web-0123456789abcdef-user-data.yaml", "web-x.ipxe", "web-0123456789ABCDEF.ipxe"} {
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := netbootScripts(dir, "web", os.ReadDir); len(got) != 0 || err != nil {
		t.Errorf("web's scripts: %v %v", got, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "web-fedcba9876543210.ipxe"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := netbootScripts(dir, "web", os.ReadDir); !slices.Equal(got, []string{filepath.Join(dir, "web-fedcba9876543210.ipxe")}) || err != nil {
		t.Errorf("web's scripts: %v %v", got, err)
	}
	// None in a directory not made yet; a directory that cannot be listed refuses: they are not known.
	if got, err := netbootScripts(filepath.Join(dir, "new"), "web", os.ReadDir); got != nil || err != nil {
		t.Errorf("a new directory: %v %v", got, err)
	}
	unlisted := func(string) ([]os.DirEntry, error) { return nil, fs.ErrPermission }
	if _, err := netbootScripts(dir, "web", unlisted); err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("a directory that cannot be listed: %v", err)
	}
}

// Every platform's step reads as written: its operands taken by indexed verbs, none reported as
// extra (a step naming none, metal's last, is printed as it is).
func TestEachStepPrintsNoExtra(t *testing.T) {
	t.Parallel()
	for _, p := range Platforms {
		for _, s := range p.Steps {
			if out := stepText(s, "/d", "/s", 3, "https://b/x.ipxe", "/a, /b", "https://b/s.yaml"); strings.Contains(out, "%!") {
				t.Errorf("%s: %s", p.Key, out)
			}
		}
	}
}
