package install

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/norvexlabs/stowage/internal/testutil"

	"github.com/diskfs/go-diskfs/backend/file"
	"github.com/diskfs/go-diskfs/filesystem/iso9660"
	"github.com/google/go-containerregistry/pkg/name"
	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
)

// sshKey writes an ed25519 public key file and returns its path and line.
func sshKey(t *testing.T) (string, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	str := func(b []byte) []byte { return append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...) }
	blob := append(str([]byte("ssh-ed25519")), str(pub)...)
	line := "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob) + " ops@laptop"
	path := filepath.Join(t.TempDir(), "id_ed25519.pub")
	if err := os.WriteFile(path, []byte(line+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path, line
}

// vmCreate is a published release of examples/minimal whose disks of formats are in the registry,
// as `vm create` reads them; its run writes into out.
type vmCreate struct {
	*pubEnv
	out, key, keyLine string
	disks             map[string][]byte
}

func newVMCreate(t *testing.T, formats ...string) *vmCreate {
	t.Helper()
	return newVMCreatePulling(t, spec.Provider{Name: "none"}, formats...)
}

// newVMCreatePulling is newVMCreate with the pull account pull, none baked in.
func newVMCreatePulling(t *testing.T, pull spec.Provider, formats ...string) *vmCreate {
	t.Helper()
	p := published(t, pull, nil)
	v := &vmCreate{pubEnv: p, out: filepath.Join(t.TempDir(), "vm"), disks: map[string][]byte{}}
	v.key, v.keyLine = sshKey(t)
	c := registry.New(nil)
	repo, err := c.Repo(p.prefix + "/notes-disk")
	if err != nil {
		t.Fatal(err)
	}
	disks := map[string]string{}
	for _, f := range formats {
		data := []byte("a " + f + " disk")
		ann := map[string]string{release.DiskOSAnnotation: "23000"}
		switch f {
		case "netboot":
			data, ann[release.DiskStateAnnotation] = netbootTar(t, kairos.NetbootFiles...), "10500"
		case "iso":
			data, ann[release.DiskStateAnnotation], ann[release.DiskSeedAnnotation] = testInstallerISO(t), "10500", strconv.Itoa(testSeedRoom)
		}
		b := registry.Blob{MediaType: release.DiskMediaType(f), Data: data, Annotations: map[string]string{registry.TitleAnnotation: "notes-1.0.0." + f}}
		h, err := c.PutManifest(context.Background(), repo, registry.Manifest{ArtifactType: release.DiskArtifactType,
			Config: registry.Blob{MediaType: registry.EmptyMediaType, Data: []byte("{}")}, Layers: []registry.Blob{b},
			Annotations: ann}, nil)
		if err != nil {
			t.Fatal(err)
		}
		disks[f], v.disks[f] = h.String(), data
	}
	v.r.Manifest.Artifacts.Disks = disks
	v.r.Manifest.Artifacts.OS = "sha256:" + strings.Repeat("0", 64)
	return v
}

// create runs `vm create` with c (its key and out filled in when empty) and mod's options; with
// no prompter, the domains and the input the example requires are given unless mod gave them.
func (v *vmCreate) create(c VMCreate, mod func(*Options)) error {
	c.Out = cmpOr(c.Out, v.out)
	c.SSHKey = cmpOr(c.SSHKey, v.key)
	in := v.installer(func(o *Options) {
		// This machine's public address, which a cloud's VM takes SSH from: never asked of the network.
		o.PublicAddr = func(context.Context) (netip.Addr, error) { return netip.MustParseAddr("198.51.100.40"), nil }
		if mod != nil {
			mod(o)
		}
		if o.Prompt != nil {
			return
		}
		if o.Set == nil {
			o.Set = map[string]string{}
		}
		for k, val := range map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"} {
			if _, ok := o.Set[k]; !ok {
				o.Set[k] = val
			}
		}
	})
	return in.CreateVM(context.Background(), &c)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// readSeed reads the user-data and meta-data of the seed ISO at path, and its volume label.
func readSeed(t *testing.T, path string) (userData, metaData, label string) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) < seedVolumeSize+4 {
		t.Fatalf("seed ISO of %d bytes: %v", len(raw), err)
	}
	// The declared volume whole (whole sectors), then 150 sectors of zeros, or VMware's CD-ROM
	// cannot read it.
	size, vol := int64(len(raw)), int64(binary.LittleEndian.Uint32(raw[seedVolumeSize:]))*2048
	if vol%2048 != 0 || size != vol+150*2048 || strings.Trim(string(raw[vol:]), "\x00") != "" {
		t.Errorf("seed ISO of %d bytes, a volume of %d: want the volume then 150 sectors of zeros", size, vol)
	}
	fs, err := iso9660.Read(file.New(f, true), size, 0, seedSector)
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		r, err := fs.OpenFile("/"+name, os.O_RDONLY)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		b, _ := io.ReadAll(r)
		return string(b)
	}
	return read("user-data"), read("meta-data"), fs.Label()
}

// cloudSettings decodes the settings file a user-data writes.
func cloudSettings(t *testing.T, userData string) (Settings, cloudConfig) {
	t.Helper()
	var cc cloudConfig
	if err := yaml.Unmarshal([]byte(userData), &cc); err != nil {
		t.Fatal(err)
	}
	// The boot stage begins with the host name, the initramfs stage's again (the recovery system
	// keeps it): checked here, then dropped, so the tests read the stages after it.
	ini, boot := cc.Stages["initramfs"], cc.Stages["boot"]
	if len(ini) == 0 || len(boot) == 0 || ini[0].Hostname == "" || boot[0].Hostname != ini[0].Hostname ||
		boot[0].Name != "notes: the host name, the recovery system's too" || !strings.HasSuffix(boot[0].If, " && [ -f /run/cos/recovery_mode ]") ||
		len(boot[0].Files) != 0 || len(boot[0].Commands) != 0 || len(boot[0].Users) != 0 {
		t.Fatalf("the boot stage does not begin with the initramfs stage's host name, on the recovery system alone: %+v", cc.Stages)
	}
	// networkd's DHCP clients take a DUID of the NIC's MAC, written before networkd starts.
	if f := ini[0].Files; len(f) != 3 || f[0].Path != "/etc/systemd/networkd.conf.d/10-notes-duid.conf" ||
		f[0].Content != "[DHCPv4]\nDUIDType=link-layer\n\n[DHCPv6]\nDUIDType=link-layer\n" ||
		f[1].Path != "/etc/systemd/network/20-dhcp.network.d/10-notes-duid.conf" || f[1].Content != "[DHCPv4]\nClientIdentifier=duid\n" ||
		f[2].Path != "/etc/systemd/network/20-dhcp-legacy.network.d/10-notes-duid.conf" || f[2].Content != "[DHCPv4]\nClientIdentifier=duid\n" {
		t.Fatalf("the initramfs stage does not set the DHCP clients' DUID: %+v", f)
	}
	// yip makes a file's missing parent 0744, which only root can search: a service reading as its
	// own user (networkd) would skip the file without a word. Each file's directory is made 0755 in
	// its step, or is one the image ships, or one root alone reads.
	knownDirs := map[string]string{
		"/etc/systemd/network":             "the image's",
		"/etc/ssh/sshd_config.d":           "the image's",
		"/etc/issue.d":                     "the image's",
		"/usr/local/share/ca-certificates": "the image's",
		"/run":                             "the image's",
		"/etc/notes":                       "the install and its daemon, as root",
		"/etc/nftables.d":                  "nft, as root",
	}
	for stageName, steps := range cc.Stages {
		for _, s := range steps {
			for _, d := range s.Directories {
				if d.Permissions != 0o755 {
					t.Fatalf("%s step %q makes %s %o, not 0755: a service reading as its own user would skip what it holds", stageName, s.Name, d.Path, d.Permissions)
				}
			}
			for _, f := range s.Files {
				dir := path.Dir(f.Path)
				if _, ok := knownDirs[dir]; !ok && !slices.Contains(s.Directories, cloudDir{Path: dir, Permissions: 0o755}) {
					t.Fatalf("%s step %q writes %s, its directory neither made 0755 in the step nor one the image ships or root alone reads: %+v", stageName, s.Name, f.Path, s.Directories)
				}
			}
		}
	}
	cc.Stages["boot"] = boot[1:]
	var st Settings
	for _, s := range cc.Stages["boot"] {
		for _, f := range s.Files {
			if f.Path == "/etc/notes/install.yaml" {
				dec := yaml.NewDecoder(strings.NewReader(f.Content))
				dec.KnownFields(true)
				if err := dec.Decode(&st); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	return st, cc
}

func TestVMCreateWritesTheDiskTheSeedAndTheSteps(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2", "raw")
	err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	disk, _ := os.ReadFile(filepath.Join(v.out, "notes-1.0.0.qcow2"))
	if !bytes.Equal(disk, v.disks["qcow2"]) {
		t.Errorf("disk %q", disk)
	}
	if fi, err := os.Stat(filepath.Join(v.out, "notes-1-seed.iso")); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("seed: %v %v", fi, err)
	}
	ud, md, label := readSeed(t, filepath.Join(v.out, "notes-1-seed.iso"))
	if label != "cidata"+strings.Repeat(" ", 26) || md != "instance-id: notes-1\nlocal-hostname: notes-1\n" {
		t.Errorf("label %q, meta-data %q", label, md)
	}
	if !strings.HasPrefix(ud, "#cloud-config\n") {
		t.Errorf("user-data:\n%s", ud)
	}
	st, cc := cloudSettings(t, ud)
	want := Settings{Channel: "stable", TLS: "internal", Inputs: map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}}
	if st.Channel != want.Channel || st.TLS != want.TLS || !mapsEqual(st.Inputs, want.Inputs) {
		t.Errorf("settings %+v, want %+v", st, want)
	}
	boot := cc.Stages["boot"]
	u := boot[0].Users["ops"]
	if ini := cc.Stages["initramfs"]; len(ini) != 1 || ini[0].Hostname != "notes-1" || boot[0].Hostname != "" {
		t.Errorf("the host name is set in the initramfs stage, and in boot only by the recovery system's step cloudSettings checks: %+v", cc.Stages)
	}
	if !slices.Equal(u.Groups, []string{"admin"}) || u.Passwd != "!" || !slices.Equal(u.SSHAuthorizedKeys, []string{v.keyLine}) {
		t.Errorf("boot stage %+v", boot[0])
	}
	// IPv6 off: the console's connect line names the IPv4 address alone.
	if c := boot[0].Files[1]; c.Path != "/etc/issue.d/07-notes-connect.issue" || c.Content != "connect: ssh ops@\\4, then `notes-stow status`\n\n" {
		t.Errorf("connect line %+v", c)
	}
	// DHCP, IPv6 off: the network file says so, as networkd takes router advertisements by default.
	if len(boot) != 3 || boot[2].Files[0].Content != "[Match]\nName=en* eth*\n\n[Network]\nDHCP=ipv4\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n" {
		t.Errorf("DHCP's network: %+v", boot[2:])
	}
	// After the step that creates the user, in a step of its own.
	if len(boot[0].Commands) > 0 || !slices.Equal(boot[1].Commands, []string{"usermod -a -G admin ops"}) {
		t.Errorf("the administrator is not put in the admin group after the user is made: %+v", boot)
	}
	out := v.out
	for _, s := range []string{"On TrueNAS:", "1. Copy " + filepath.Join(out, "notes-1.0.0.qcow2"), filepath.Join(out, "notes-1-seed.iso") + " as its CD-ROM", "ssh ops@<address> notes-stow status"} {
		if !strings.Contains(v.out2(), s) {
			t.Errorf("no %q in:\n%s", s, v.out2())
		}
	}
}

// A hypervisor's VM of one NIC: no MAC to make it with, as the cloud-config names the NIC the VM
// has and its first boot pins it to its MAC; the steps list none.
func TestVMCreateListsNoMACForOneNIC(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	v.r.Spec.Host = &spec.Host{Interfaces: map[string]spec.HostInterface{"uplink": {Primary: true}}}
	err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	if strings.Contains(v.out2(), "Its NICs") || strings.Contains(v.out2(), "02:") {
		t.Errorf("a MAC listed for the one NIC:\n%s", v.out2())
	}
}

// Bare metal: one file, the installer ISO with the machine's seed as its /config.yaml, whose
// install block names the disk, sizes the state partition and puts the console on the screen, the
// machine powered off after; the installer's copy of the cloud-config kept as the first boot's,
// and every other stage skipped by the installer's live system. The disk must be named, and only
// there.
func TestVMCreateOnMetalWritesTheInstallerAndItsDisk(t *testing.T) {
	t.Parallel()
	set := func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
	}
	v := newVMCreate(t, "iso")
	if err := v.create(VMCreate{Platform: "metal", Hostname: "notes-1", User: "ops", Device: "/dev/disk/by-id/nvme-Samsung_SSD_990_S7"}, set); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	iso := filepath.Join(v.out, "notes-1-installer.iso")
	if fi, err := os.Stat(iso); err != nil || fi.Mode().Perm() != 0o644 || fi.Size() != int64(len(v.disks["iso"])) {
		t.Fatalf("installer: %v, %v", fi, err)
	}
	if left, _ := os.ReadDir(v.out); len(left) != 1 {
		t.Errorf("%s holds %v, want the installer alone", v.out, left)
	}
	config := isoFile(t, iso, "/config.yaml")
	ud := strings.TrimRight(string(config), "#\n") + "\n"
	if !bytes.Equal(config, kairos.PadSeed([]byte(ud), testSeedRoom)) {
		t.Fatalf("/config.yaml is not a cloud-config padded to the ISO's room: %q", config[:200])
	}
	_, cc := cloudSettings(t, ud)
	want := cloudInstall{Auto: true, Device: "/dev/disk/by-id/nvme-Samsung_SSD_990_S7", Poweroff: true, Partitions: &installPartitions{}, GrubOptions: &grubOptions{ExtraCmdline: "console=tty1"}}
	want.Partitions.State.Size = 10500
	if cc.Install == nil || cc.Install.Partitions == nil || cc.Install.GrubOptions == nil || *cc.Install.Partitions != *want.Partitions || *cc.Install.GrubOptions != *want.GrubOptions {
		t.Fatalf("install block %+v", cc.Install)
	}
	if got := *cc.Install; got.Auto != want.Auto || got.Device != want.Device || got.Poweroff != want.Poweroff || got.Reboot {
		t.Errorf("install block %+v", got)
	}
	if ai := cc.Stages["after-install-chroot"]; len(ai) != 1 || ai[0].If != "" || !slices.Equal(ai[0].Commands, []string{afterInstallMove}) {
		t.Errorf("after-install %+v", ai)
	}
	for _, at := range []string{"initramfs", "boot"} {
		for _, st := range cc.Stages[at] {
			if !strings.HasPrefix(st.If, notLive) {
				t.Errorf("%s step %q runs in the installer: if %q", at, st.Name, st.If)
			}
		}
	}
	for _, s := range []string{"Wrote " + iso + ", the installer with this machine's cloud-config.", "On Bare metal (amd64):", "1. Write " + iso + " to a USB stick", "the installer wipes the --device disk", "Take the stick out"} {
		if !strings.Contains(v.out2(), s) {
			t.Errorf("no %q in:\n%s", s, v.out2())
		}
	}
	if !strings.Contains(v.log.String(), "the installer wipes /dev/disk/by-id/nvme-Samsung_SSD_990_S7") && !strings.Contains(v.out2(), "the installer wipes /dev/disk/by-id/nvme-Samsung_SSD_990_S7") {
		t.Errorf("the confirmation names no disk:\n%s\n%s", v.log, v.out2())
	}
	for _, c := range []struct {
		vm   VMCreate
		want string
	}{
		{VMCreate{Platform: "metal", Hostname: "notes-2", User: "ops"}, "--device is required"},
		{VMCreate{Platform: "metal", Hostname: "notes-3", User: "ops", Device: "/dev/disk/../../etc/passwd"}, "--device \"/dev/disk/../../etc/passwd\""},
		{VMCreate{Platform: "metal", Hostname: "notes-4", User: "ops", Device: "sda"}, "--device \"sda\""},
		{VMCreate{Platform: "truenas", Hostname: "notes-5", User: "ops", Device: "/dev/sda"}, "--device is for a platform whose installer"},
	} {
		if err := newVMCreate(t, "iso", "qcow2").create(c.vm, set); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v, want %q", c.vm, err, c.want)
		}
	}
	if err := checkDevice("auto"); err != nil {
		t.Error(err)
	}
	// A disk image boots: no install block, no after-install step.
	raw, err := UserData("notes", "notes-stow", Machine{Hostname: "notes-1", User: "ops", SSHKey: v.keyLine}, Settings{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ud2 := string(raw); strings.Contains(ud2, "install:") || strings.Contains(ud2, "after-install") {
		t.Errorf("a VM's seed installs:\n%s", ud2)
	}
}

func (v *vmCreate) out2() string { return v.env.out.String() }

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, x := range a {
		if y, ok := b[k]; !ok || x != y {
			return false
		}
	}
	return true
}

func TestVMCreateKeepsADiskItFetchedAndNeverReplacesAnotherFile(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	c := VMCreate{Platform: "libvirt"}
	if err := v.create(c, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	// The seed, which a VM may have attached, is never replaced.
	if err := v.create(c, nil); err == nil || !strings.Contains(err.Error(), "notes-seed.iso exists") {
		t.Fatalf("seed replaced: %v", err)
	}
	_ = os.Remove(filepath.Join(v.out, "notes-seed.iso"))
	if err := v.create(c, nil); err != nil {
		t.Fatalf("again: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(v.out, "notes-1.0.0.qcow2")); err != nil || fi.Mode().Perm() != 0o644 {
		t.Errorf("disk: %v %v", fi, err)
	}
	blobs := 0
	for _, p := range v.paths {
		if strings.HasPrefix(p, "GET ") && strings.Contains(p, "/notes-disk/blobs/") {
			blobs++
		}
	}
	if blobs != 1 {
		t.Errorf("the disk was fetched %d times", blobs)
	}
	_ = os.Remove(filepath.Join(v.out, "notes-seed.iso"))
	_ = os.WriteFile(filepath.Join(v.out, "notes-1.0.0.qcow2"), []byte("mine"), 0o644)
	if err := v.create(c, nil); err == nil || !strings.Contains(err.Error(), "move it away") {
		t.Fatalf("err = %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(v.out, "notes-1.0.0.qcow2")); string(b) != "mine" {
		t.Error("the operator's file was replaced")
	}
}

func TestVMCreateOnACloudWritesTheUserDataFile(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "raw")
	if err := v.create(VMCreate{Platform: "aws", Hostname: "edge"}, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	ud, err := os.ReadFile(filepath.Join(v.out, "edge-user-data.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := cloudSettings(t, string(ud)); st.TLS != "acme" {
		t.Errorf("settings %+v", st)
	}
	if fi, _ := os.Stat(filepath.Join(v.out, "edge-user-data.yaml")); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v", fi.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(v.out, "notes-1.0.0.raw")); err != nil {
		t.Error(err)
	}
}

func TestACloudsVMTakesSSHFromThisMachinesPublicAddress(t *testing.T) {
	t.Parallel()
	rules := func(t *testing.T, c VMCreate, mod func(*Options)) (string, error) {
		v := newVMCreate(t, "raw")
		if err := v.create(c, mod); err != nil {
			return "", err
		}
		ud, err := os.ReadFile(filepath.Join(v.out, c.Hostname+"-user-data.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		_, cc := cloudSettings(t, string(ud))
		for _, s := range cc.Stages["boot"] {
			for _, f := range s.Files {
				if f.Path == SSHRules {
					return f.Content, nil
				}
			}
		}
		return "", nil
	}
	got, err := rules(t, VMCreate{Platform: "aws", Hostname: "edge"}, nil)
	if err != nil || !strings.Contains(got, "\nip saddr 198.51.100.40/32 tcp dport 22 accept\n") || strings.Count(got, "accept") != 1 {
		t.Errorf("rules %q, %v", got, err)
	}
	unknown := func(o *Options) {
		o.PublicAddr = func(context.Context) (netip.Addr, error) { return netip.Addr{}, errors.New("no route") }
	}
	if _, err := rules(t, VMCreate{Platform: "aws", Hostname: "edge"}, unknown); err == nil || !strings.Contains(err.Error(), "--ssh-allow: a cloud's VM answers on a public address") || !strings.Contains(err.Error(), "no route") {
		t.Errorf("err = %v", err)
	}
	// The sources given are SSH's, the address never asked; every source when told so.
	if got, err := rules(t, VMCreate{Platform: "aws", Hostname: "edge", SSHAllow: []string{"0.0.0.0/0", "::/0"}}, unknown); err != nil || got != "# SSH, from the sources `notes-stow vm create --ssh-allow` gave.\nip saddr 0.0.0.0/0 tcp dport 22 accept\nip6 saddr ::/0 tcp dport 22 accept\n" {
		t.Errorf("rules %q, %v", got, err)
	}
	// A hypervisor's VM is on the operator's network: every source, the address never asked.
	v := newVMCreate(t, "qcow2")
	if err := v.create(VMCreate{Platform: "proxmox"}, unknown); err != nil || !strings.Contains(v.log.String(), "SSH accepts every source") {
		t.Errorf("%v\n%s", err, v.log)
	}
}

func TestVMCreateWritesAStaticNetwork(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	c := VMCreate{Platform: "proxmox", IPv6: true, Network: "static", Address: "192.0.2.10/24", Gateway: "192.0.2.1", DNS: []string{"192.0.2.53", "2001:db8::53"}, TuneProfile: "network"}
	if err := v.create(c, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-seed.iso"))
	st, cc := cloudSettings(t, ud)
	if st.TuneProfile != "network" || !st.IPv6 {
		t.Errorf("the install's settings: %+v", st)
	}
	boot := cc.Stages["boot"]
	if len(boot) != 3 || boot[2].Files[0].Path != "/etc/systemd/network/05-notes-static.network" || !slices.Equal(boot[2].Commands, []string{"networkctl reload"}) {
		t.Fatalf("boot %+v", boot)
	}
	// The console's login screen tells how to connect: \4 is the IPv4 address, \6 the IPv6 one.
	if i := slices.IndexFunc(boot[0].Files, func(f cloudFile) bool { return f.Path == "/etc/issue.d/07-notes-connect.issue" }); i < 0 ||
		!regexp.MustCompile("^connect: ssh ([a-z]+)@\\\\4, then `notes-stow status`\n {9}or ssh [a-z]+@\\\\6\n\n$").MatchString(boot[0].Files[i].Content) {
		t.Errorf("no connect line in %+v", boot[0].Files)
	}
	if !strings.Contains(v.log.String(), "network: 192.0.2.10/24 via 192.0.2.1, automatic IPv6, DNS 192.0.2.53, 2001:db8::53\n") {
		t.Errorf("summary:\n%s", v.log)
	}
	// The DNS servers given replace the advertised ones too.
	want := "[Match]\nName=en* eth*\n\n[Network]\nAddress=192.0.2.10/24\nGateway=192.0.2.1\nDNS=192.0.2.53\nDNS=2001:db8::53\n\n[DHCPv4]\nUseDNS=no\n\n[DHCPv6]\nUseDNS=no\n\n[IPv6AcceptRA]\nUseDNS=no\n"
	if got := boot[2].Files[0].Content; got != want {
		t.Errorf("network file:\n%s", got)
	}
	// The same network as data, for the host daemon to answer.
	var rec NetConfig
	if f := boot[2].Files; len(f) != 2 || f[1].Path != "/etc/notes/install-network.yaml" || yaml.Unmarshal([]byte(f[1].Content), &rec) != nil ||
		!reflect.DeepEqual(rec, NetConfig{Mode: "static", Address: "192.0.2.10/24", Gateway: "192.0.2.1", IPv6: true, DNS: []string{"192.0.2.53", "2001:db8::53"}}) {
		t.Errorf("the install's network record: %+v", boot[2].Files)
	}
	// An IPv6 address beside a static IPv4 one, then beside DHCP.
	for _, c := range []struct {
		create      VMCreate
		unit, shown string
	}{
		{VMCreate{Platform: "proxmox", IPv6: true, Network: "static", Address: "192.0.2.10/24", Address6: "2001:db8::10/64", Gateway6: "fe80::1"},
			"[Network]\nAddress=192.0.2.10/24\nAddress=2001:db8::10/64\nGateway=fe80::1\n", "network: 192.0.2.10/24, 2001:db8::10/64 via fe80::1\n"},
		{VMCreate{Platform: "proxmox", IPv6: true, Address6: "2001:DB8::10/64"}, "[Network]\nDHCP=yes\nAddress=2001:db8::10/64\n\n[DHCPv6]\nWithoutRA=solicit\n", "network: DHCP, 2001:db8::10/64\n"},
		{VMCreate{Platform: "proxmox", IPv6: true}, "[Network]\nDHCP=yes\n\n[DHCPv6]\nWithoutRA=solicit\n", "network: DHCP, automatic IPv6\n"},
	} {
		v.log.Reset()
		v.out = t.TempDir()
		if err := v.create(c.create, nil); err != nil {
			t.Fatalf("%+v: %v\n%s", c.create, err, v.log)
		}
		ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-seed.iso"))
		st, cc := cloudSettings(t, ud)
		if !st.IPv6 {
			t.Errorf("%+v: the install's settings leave IPv6 off", c.create)
		}
		boot := cc.Stages["boot"]
		if got := boot[len(boot)-1].Files[0]; got.Path != "/etc/systemd/network/05-notes-static.network" || got.Content != "[Match]\nName=en* eth*\n\n"+c.unit {
			t.Errorf("%+v: %+v", c.create, got)
		}
		// DHCP is recorded too: the record is what tells it from a static install.
		var rec NetConfig
		if f := boot[len(boot)-1].Files; len(f) != 2 || yaml.Unmarshal([]byte(f[1].Content), &rec) != nil || rec.Mode != cmp.Or(c.create.Network, "dhcp") || !rec.IPv6 {
			t.Errorf("%+v: the install's network record: %+v", c.create, f)
		}
		if !strings.Contains(v.log.String(), c.shown) {
			t.Errorf("summary:\n%s", v.log)
		}
	}
	// An address alone: no gateway or DNS shown, nor written.
	v.log.Reset()
	v.out = filepath.Join(t.TempDir(), "alone")
	if err := v.create(VMCreate{Platform: "proxmox", Network: "static", Address: "192.0.2.10/24"}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(v.log.String(), "network: 192.0.2.10/24, no IPv6\n") {
		t.Errorf("summary:\n%s", v.log)
	}
}

func TestTheSecretsStepsBracketAnIPv6Address(t *testing.T) {
	t.Parallel()
	for addr, want := range map[string]string{
		"2001:db8::7":    "scp -p FILE ops@[2001:db8::7]:secrets.yaml, then ssh -t ops@2001:db8::7 'sudo",
		"192.0.2.7":      "scp -p FILE ops@192.0.2.7:secrets.yaml, then ssh -t ops@192.0.2.7 'sudo",
		"vm.lan":         "scp -p FILE ops@vm.lan:secrets.yaml, then ssh -t ops@vm.lan 'sudo",
		"<address>":      "scp -p FILE ops@<address>:secrets.yaml",
		"::ffff:1.2.3.4": "ops@[::ffff:1.2.3.4]:secrets.yaml",
	} {
		if got := secretsSteps("ops", addr, "notes-stow"); !strings.Contains(got, want) {
			t.Errorf("%s: %s", addr, got)
		}
	}
}

func TestIPv6BracketsAreAddedAndRemovedOnce(t *testing.T) {
	t.Parallel()
	for in, want := range map[string][2]string{ // bracketIPv6, unbracket
		"2001:db8::7":    {"[2001:db8::7]", "2001:db8::7"},
		"[2001:db8::7]":  {"[2001:db8::7]", "2001:db8::7"},
		"::ffff:1.2.3.4": {"[::ffff:1.2.3.4]", "::ffff:1.2.3.4"},
		"192.0.2.7":      {"192.0.2.7", "192.0.2.7"},
		"vm.lan":         {"vm.lan", "vm.lan"},
		"[vm.lan":        {"[vm.lan", "[vm.lan"},
		"vm.lan]":        {"vm.lan]", "vm.lan]"},
	} {
		if got := bracketIPv6(in); got != want[0] {
			t.Errorf("bracketIPv6(%q) = %q, want %q", in, got, want[0])
		}
		if got := unbracket(in); got != want[1] {
			t.Errorf("unbracket(%q) = %q, want %q", in, got, want[1])
		}
	}
	if got := urlHost("::1"); got != "[::1]" {
		t.Errorf("urlHost(::1) = %q", got)
	}
	if got := urlHost("127.0.0.1"); got != "localhost" {
		t.Errorf("urlHost(127.0.0.1) = %q", got)
	}
}

func TestVMCreateWritesTheSSHSourcesAndTheTimeZone(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	c := VMCreate{Platform: "proxmox", SSHAllow: []string{"192.0.2.9/24", " 2001:db8::1/64"}, Timezone: "Europe/Paris"}
	if err := v.create(c, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-seed.iso"))
	_, cc := cloudSettings(t, ud)
	boot := cc.Stages["boot"]
	if len(boot) != 6 {
		t.Fatalf("boot %+v", boot)
	}
	// The sources, masked, each by its family; then the ruleset loaded again, never restarted.
	want := "# SSH, from the sources `notes-stow vm create --ssh-allow` gave.\nip saddr 192.0.2.0/24 tcp dport 22 accept\nip6 saddr 2001:db8::/64 tcp dport 22 accept\n"
	if f := boot[2].Files; len(f) != 1 || f[0].Path != SSHRules || f[0].Content != want {
		t.Errorf("ssh rules %+v", f)
	}
	if !slices.Equal(boot[3].Commands, []string{"nft -f /etc/nftables.conf"}) {
		t.Errorf("reload %+v", boot[3])
	}
	if !slices.Equal(boot[4].Commands, []string{"if [ -f /usr/share/zoneinfo/Europe/Paris ]; then ln -sf /usr/share/zoneinfo/Europe/Paris /etc/localtime && echo Europe/Paris > /etc/timezone; else echo 'no time zone Europe/Paris on this OS: it stays UTC' >&2; fi"}) {
		t.Errorf("time zone %+v", boot[4])
	}
	if !strings.Contains(v.log.String(), "SSH from [192.0.2.0/24 2001:db8::/64]; time zone Europe/Paris") || strings.Contains(v.log.String(), "SSH accepts every source") {
		t.Errorf("summary:\n%s", v.log)
	}
	// Neither given: the bundle's open SSH rule and its UTC are kept, and the run warns.
	v.log.Reset()
	v.out = filepath.Join(t.TempDir(), "open")
	if err := v.create(VMCreate{Platform: "proxmox"}, nil); err != nil {
		t.Fatal(err)
	}
	ud, _, _ = readSeed(t, filepath.Join(v.out, "notes-seed.iso"))
	if _, cc = cloudSettings(t, ud); len(cc.Stages["boot"]) != 3 {
		t.Errorf("boot %+v", cc.Stages["boot"])
	}
	if !strings.Contains(v.log.String(), "SSH accepts every source: --ssh-allow CIDR") || !strings.Contains(v.log.String(), "SSH from every source; time zone UTC") {
		t.Errorf("summary:\n%s", v.log)
	}
}

// The plan names the L4 ports the VM opens, and from which sources, and the host devices the
// stack maps, which the VM must have.
func TestVMCreatePlanNamesTheL4PortsAndTheDevices(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	v.r.Spec.L4.Routes = []spec.L4Route{
		{Name: "db", Protocol: "tcp", Port: 15432, Upstream: "postgres:5432"},
		{Name: "feed", Protocol: "udp", Port: 17007, Upstream: "api:17007", AllowInput: "FEED_SOURCES"},
	}
	v.r.Compose = bytes.Replace(v.r.Compose, []byte("  web:\n"), []byte("  web:\n    devices: [\"/dev/ttyUSB0:/dev/ttyS0\"]\n"), 1)
	if err := v.create(VMCreate{Platform: "libvirt"}, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	for _, want := range []string{"  opens tcp/15432 (L4 route db) to every source\n", "  opens udp/17007 (L4 route feed) to the sources of FEED_SOURCES\n",
		"  the service web maps the host's /dev/ttyUSB0: the VM must have them\n"} {
		if !strings.Contains(v.log.String(), want) {
			t.Errorf("no %q in:\n%s", want, v.log)
		}
	}
}

func TestVMCreateWithSecretsWaitsForThemOverSSH(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	if err := v.create(VMCreate{Platform: "proxmox", Secrets: []byte("project: notes\nsecrets:\n  SESSION_SECRET: kept\n")}, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-seed.iso"))
	if st, _ := cloudSettings(t, ud); !st.AwaitSecrets || strings.Contains(ud, "kept") {
		t.Errorf("seed:\n%s", ud)
	}
	if !strings.Contains(v.out2(), "Its first install waits for its secrets") ||
		!strings.Contains(v.out2(), "@<address>:secrets.yaml, then ssh -t ") || !strings.Contains(v.out2(), "@<address> 'sudo notes-stow install --secrets secrets.yaml; rm secrets.yaml'") {
		t.Errorf("out:\n%s", v.out2())
	}
}

func TestVMCreateRefusals(t *testing.T) {
	t.Parallel()
	secret := func(s *spec.Spec) {
		s.Inputs = append(s.Inputs, spec.Input{Key: "API_KEY", Prompt: "API key", Secret: true, Required: true})
	}
	for _, c := range []struct {
		name    string
		formats []string
		mod     func(*spec.Spec)
		create  VMCreate
		opts    func(*Options)
		want    string
	}{
		{"no disk", nil, nil, VMCreate{Platform: "truenas"}, nil, "has no disk in"},
		{"no platform", []string{"qcow2"}, nil, VMCreate{}, nil, "--platform is required (truenas, proxmox, libvirt, scaleway)"},
		{"platform without its format", []string{"qcow2"}, nil, VMCreate{Platform: "aws"}, nil, "--platform aws: notes 1.0.0 offers truenas, proxmox, libvirt, scaleway"},
		{"unknown platform", []string{"ova"}, nil, VMCreate{Platform: "virtualbox"}, nil, "offers vmware"},
		{"bad host name", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Hostname: "Notes_1"}, nil, "--hostname: \"Notes_1\" is not a host name"},
		{"root", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", User: "root"}, nil, "root is the OS's own"},
		{"bad key", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", SSHKey: "/etc/hostname"}, nil, "not an SSH public key"},
		{"address with DHCP", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Address: "192.0.2.10/24"}, nil, "are for --network static"},
		{"static without address", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Network: "static"}, nil, "--address is required"},
		{"address without prefix", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Network: "static", Address: "192.0.2.10"}, nil, "with its prefix"},
		{"IPv6 address as IPv4's", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Network: "static", Address: "2001:db8::10/64"}, nil, `the VM's network: address "2001:db8::10" is not an IPv4 address`},
		{"network address", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Network: "static", Address: "192.0.2.0/24"}, nil, "network address of 192.0.2.0/24"},
		{"IPv6 gateway alone", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", IPv6: true, Gateway6: "fe80::1"}, nil, "gateway6 is for a static IPv6 address"},
		{"IPv4 as IPv6's", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", IPv6: true, Network: "static", Address: "192.0.2.10/24", Address6: "192.0.2.11/24"}, nil, "address6 \"192.0.2.11/24\" is not an IPv6 address"},
		{"IPv6 gateway outside", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", IPv6: true, Address6: "2001:db8::10/64", Gateway6: "2001:db9::1"}, nil, "gateway6 2001:db9::1 is outside 2001:db8::/64"},
		{"IPv6 address without --ipv6", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Network: "static", Address: "192.0.2.10/24", Address6: "2001:db8::10/64"}, nil, "--address6 and --gateway6 are for --ipv6"},
		{"IPv6 DNS without --ipv6", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Network: "static", Address: "192.0.2.10/24", DNS: []string{"2001:db8::53"}}, nil, "DNS server 2001:db8::53 is IPv6, which is off"},
		{"bad network", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Network: "bridge"}, nil, "--network bridge: dhcp, static or boot"},
		{"unknown tune profile", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", TuneProfile: "shared"}, nil, `--tune-profile: profile "shared": default or network`},
		{"ssh source without prefix", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", SSHAllow: []string{"192.0.2.0/24", "192.0.2.7"}}, nil, `--ssh-allow: "192.0.2.7" is not a source with its prefix`},
		{"time zone not a name", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Timezone: "../../etc/passwd"}, nil, "--timezone: \"../../etc/passwd\" is not a time zone name"},
		{"host record without =", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Hosts: []string{"peer.example.org"}}, nil, `--add-host "peer.example.org": NAME=IP`},
		{"host record of no name", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Hosts: []string{"=192.0.2.10"}}, nil, `--add-host "=192.0.2.10": "" is not a host name`},
		{"host record of an address", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Hosts: []string{"192.0.2.9=192.0.2.10"}}, nil, `"192.0.2.9" is not a host name`},
		{"host record of a name with a space", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Hosts: []string{"a b=192.0.2.10"}}, nil, `"a b" is not a host name`},
		{"host record not an address", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Hosts: []string{"peer=192.0.2"}}, nil, `"192.0.2" is not an IP address`},
		{"host record of a zone", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", IPv6: true, Hosts: []string{"peer=fe80::1%eth0"}}, nil, `"fe80::1%eth0" is not an IP address (without a zone)`},
		{"host record IPv6 without --ipv6", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Hosts: []string{"peer=2001:db8::10"}}, nil, "an IPv6 address, and neither the VM's link nor its stack has IPv6 without --ipv6 or --stack-ipv6"},
		{"host record IPv6 with the stack's IPv6 off", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", IPv6: false, StackIPv6: new(false), Hosts: []string{"peer=2001:db8::10"}}, nil, "without --ipv6 or --stack-ipv6"},
		// The stack's IPv6 alone gives the VM's link none: its addresses and resolver stay IPv4.
		{"IPv6 address with the stack's IPv6 alone", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", StackIPv6: new(true), Address6: "2001:db8::10/64"}, nil, "--address6 and --gateway6 are for --ipv6"},
		{"host record twice", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Hosts: []string{"peer=192.0.2.10", "peer=192.0.2.10"}}, nil, `--add-host "peer=192.0.2.10": given twice`},
		{"unknown time zone", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Timezone: "Mars/Olympus"}, nil, "--timezone: \"Mars/Olympus\" is not a time zone:"},
		{"Go's local zone", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Timezone: "Local"}, nil, "--timezone: \"Local\" is not a time zone name"},
		{"the database's own file", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Timezone: "localtime"}, nil, "--timezone: \"localtime\" is not a time zone name"},
		{"a leap-second zone", []string{"qcow2"}, nil, VMCreate{Platform: "truenas", Timezone: "right/Europe/Paris"}, nil, "--timezone: \"right/Europe/Paris\" is not a time zone name"},
		{"byo", []string{"qcow2"}, nil, VMCreate{Platform: "truenas"}, func(o *Options) { o.TLS = "byo" }, "--tls byo needs --cert FILE and --key FILE"},
		{"loopback", []string{"qcow2"}, nil, VMCreate{Platform: "truenas"}, func(o *Options) { o.TLS = "none" }, "nothing outside it reaches"},
		{"no mode for a VM", []string{"qcow2"}, func(s *spec.Spec) { s.Front.TLSModes = []string{"none", "byo"} }, VMCreate{Platform: "virtualbox", Hostname: "Bad_Name"}, nil, "offers no TLS mode a VM can be created with: none, byo (loopback is not reached from outside the VM, and byo's key never goes in its cloud-config): give --cert and --key"},
		{"secret input", []string{"qcow2"}, secret, VMCreate{Platform: "truenas"}, func(o *Options) { o.Set = map[string]string{"API_KEY": "k"} }, "API_KEY is a secret input"},
		{"unknown input", []string{"qcow2"}, nil, VMCreate{Platform: "truenas"}, func(o *Options) { o.Set = map[string]string{"NOPE": "k"} }, "no input of this install is named NOPE"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := newVMCreate(t, c.formats...)
			if c.mod != nil {
				c.mod(v.r.Spec)
			}
			if c.formats == nil {
				v.r.Manifest.Artifacts.Disks = nil
			}
			if err := v.create(c.create, c.opts); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if _, err := os.Stat(v.out); err == nil {
				t.Error("a refused run wrote", v.out)
			}
		})
	}
}

// vm create writes the files alone: it takes none of the flags that made a VM, and vm destroy and
// vm attach are gone.
func TestVMCreateMakesNoVM(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, flag := range []string{"--create", "--module", "--tofu-var", "--vm-name", "--pool", "--dataset", "--bridge", "--cpus", "--memory", "--disk", "--host", "--wait", "--kit"} {
		cmd := newCommand(e.r, e.self, io.Discard, io.Discard, K8sOptions{}, func(bool) Prompter { return nil })
		cmd.SetArgs([]string{"vm", "create", flag, "x"})
		if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown flag: "+flag) {
			t.Errorf("vm create %s: %v", flag, err)
		}
	}
	root := newCommand(e.r, e.self, io.Discard, io.Discard, K8sOptions{}, func(bool) Prompter { return nil })
	for _, verb := range []string{"destroy", "attach"} {
		if c, _, err := root.Find([]string{"vm", verb}); err == nil && c.Name() == verb {
			t.Errorf("vm %s is there", verb)
		}
	}
}

func TestVMCreateReadsNoInputFromTheEnvironment(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	if v.vars["ADMIN_EMAIL"] == "" {
		t.Fatal("the environment gives no ADMIN_EMAIL: nothing is shown")
	}
	in := v.installer(func(o *Options) { o.Domains = map[string]string{"app": "app.example.org", "api": "api.example.org"} })
	err := in.CreateVM(context.Background(), &VMCreate{Platform: "truenas", Out: v.out, SSHKey: v.key})
	if err == nil || !strings.Contains(err.Error(), "ADMIN_EMAIL") {
		t.Fatalf("err = %v", err)
	}
}

func TestVMCreateTakesNoDomainFromTheEnvironment(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	v.vars["APP_DOMAIN"], v.vars["API_DOMAIN"] = "app.example.org", "api.example.org"
	in := v.installer(func(o *Options) { o.Set = map[string]string{"ADMIN_EMAIL": "a@example.org"} })
	err := in.CreateVM(context.Background(), &VMCreate{Platform: "truenas", Out: v.out, SSHKey: v.key})
	if err == nil || !strings.Contains(err.Error(), "give --domains") {
		t.Fatalf("err = %v", err)
	}
}

func TestVMCreateReadsTheDiskWithThePullTokenFromTheEnvironment(t *testing.T) {
	t.Parallel()
	pull := spec.Provider{Name: "token", Config: map[string]any{"user": "reader", "token_env": "NOTES_PULL_TOKEN"}}
	v := newVMCreatePulling(t, pull, "qcow2")
	v.vars["NOTES_PULL_TOKEN"] = "from-env"
	v.auth = nil
	if err := v.create(VMCreate{Platform: "truenas"}, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("reader:from-env"))
	if !slices.Contains(v.auth, want) {
		t.Errorf("auth %q, want %q", v.auth, want)
	}
}

func TestVMCreateListsTheSecretInputsGivenOverSSH(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	v.r.Spec.Inputs = append(v.r.Spec.Inputs, spec.Input{Key: "API_KEY", Prompt: "API key", Secret: true, Required: true})
	if err := v.create(VMCreate{Platform: "truenas", User: "ops"}, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	if !strings.Contains(v.out2(), "The install waits for API_KEY") || !strings.Contains(v.out2(), "ssh ops@<address> sudo notes-stow install") {
		t.Errorf("out:\n%s", v.out2())
	}
	ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-seed.iso"))
	if strings.Contains(ud, "API_KEY") {
		t.Errorf("the user-data names the secret:\n%s", ud)
	}
}

// An input whose default names another input, given no value, is left out of the settings: the
// VM's install expands it and records it as derived. One given keeps its value.
func TestVMCreateLeavesDerivedInputsToTheInstall(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	v.r.Spec.Inputs = append(v.r.Spec.Inputs, spec.Input{Key: "SMTP_HOST", Default: "smtp.${ADMIN_EMAIL}"}, spec.Input{Key: "REPLY_TO", Default: "${ADMIN_EMAIL}"})
	err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org", "REPLY_TO": "ops@example.org"}
	})
	if err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-1-seed.iso"))
	st, _ := cloudSettings(t, ud)
	if _, ok := st.Inputs["SMTP_HOST"]; ok || st.Inputs["REPLY_TO"] != "ops@example.org" || st.Inputs["ADMIN_EMAIL"] != "admin@example.org" {
		t.Errorf("settings' inputs %v", st.Inputs)
	}
}

func TestVMCreateAsksWhatNoFlagGave(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "ova")
	delete(v.vars, "ADMIN_EMAIL")
	p := &fakePrompter{answers: map[string]string{"--platform": "vmware", "--hostname": "asked", "--user": "", "--ssh-key": v.key,
		"--network": "dhcp", "--tls": "internal", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org", "ADMIN_EMAIL": "asked@example.org", "confirm": "yes"}}
	if err := v.create(VMCreate{SSHKey: "-"}, func(o *Options) { o.Prompt = p }); err == nil {
		t.Fatal("a key file \"-\" was taken")
	}
	// An answer the form let through is checked again.
	p.answers["--hostname"] = "Not_A_Host"
	if err := v.create(VMCreate{}, func(o *Options) { o.Prompt = p }); err == nil || !strings.Contains(err.Error(), "is not a host name") {
		t.Fatalf("err = %v", err)
	}
	p.answers["--hostname"] = "asked"
	p.forms = nil
	in := v.installer(func(o *Options) {
		o.Prompt = p
		o.Getenv = func(k string) string { return map[string]string{"USER": "dev"}[k] }
	})
	if err := in.CreateVM(context.Background(), &VMCreate{Out: v.out}); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	var asked []string
	for _, f := range p.forms {
		for _, q := range f.Questions {
			asked = append(asked, q.Key)
		}
	}
	if !slices.Equal(asked, []string{"--platform", "--hostname", "--user", "--ssh-key", "--network", "--tls", "APP_DOMAIN", "API_DOMAIN", "ADMIN_EMAIL", "confirm"}) {
		t.Errorf("asked %v", asked)
	}
	var modes []string
	for _, c := range p.forms[2].Questions[0].Choices {
		modes = append(modes, c.Value)
	}
	if !slices.Equal(modes, []string{"acme", "internal"}) {
		t.Errorf("modes offered %v: a VM is offered neither loopback nor byo", modes)
	}
	if f := p.forms[3]; !f.Review || f.Go != "Go on with these answers" {
		t.Errorf("the inputs form %+v", f)
	}
	ud, _, _ := readSeed(t, filepath.Join(v.out, "asked-seed.iso"))
	st, cc := cloudSettings(t, ud)
	if _, ok := cc.Stages["boot"][0].Users["dev"]; !ok || st.Inputs["ADMIN_EMAIL"] != "asked@example.org" {
		t.Errorf("users %v, settings %+v", cc.Stages["boot"][0].Users, st)
	}
	// Quitting at the confirmation writes nothing.
	q := &fakePrompter{answers: map[string]string{"--platform": "vmware", "--network": "dhcp", "--tls": "internal", "APP_DOMAIN": "a.example.org", "API_DOMAIN": "b.example.org", "ADMIN_EMAIL": "a@example.org", "confirm": "no"}}
	v.out = filepath.Join(t.TempDir(), "quit")
	if err := v.create(VMCreate{}, func(o *Options) { o.Prompt = q }); err != ErrAborted {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(v.out); err == nil {
		t.Error("quitting wrote", v.out)
	}
}

func TestAuthorizedKeyTakesOneKeyOfItsOwnType(t *testing.T) {
	t.Parallel()
	_, line := sshKey(t)
	f := strings.Fields(line)
	dir := t.TempDir()
	for name, c := range map[string]struct {
		content string
		ok      bool
	}{
		"key":           {line + "\n", true},
		"no comment":    {f[0] + " " + f[1], true},
		"two keys":      {line + "\n" + line, false},
		"type mismatch": {"ssh-rsa " + f[1], false},
		"unknown type":  {"ssh-dss " + f[1], false},
		"not base64":    {"ssh-ed25519 !!!", false},
		"short blob":    {"ssh-ed25519 AAAA", false},
		"type only":     {"ssh-ed25519", false},
		"private key":   {"-----BEGIN OPENSSH PRIVATE KEY-----", false},
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "-"))
		_ = os.WriteFile(p, []byte(c.content), 0o600)
		if _, err := authorizedKey(p); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHostAndUserNamesAtTheirBounds(t *testing.T) {
	t.Parallel()
	label := strings.Repeat("a", 63)
	for v, ok := range map[string]bool{"notes": true, "notes-1.lan": true, label: true, label + "a": false, "-notes": false, "notes-": false,
		"Notes": false, "no_tes": false, "": false, "a..b": false, strings.Repeat(label+".", 4)[:253]: true, strings.Repeat(label+".", 4)[:254]: false} {
		if err := checkHostname(v); (err == nil) != ok {
			t.Errorf("host %q: %v", v, err)
		}
	}
	user := "a" + strings.Repeat("b", 31)
	for v, ok := range map[string]bool{"ops": true, "ubuntu": true, "_ops": false, "systemd-x": false, "www-data": false, user: true, user + "c": false, "1ops": false, "Ops": false, "root": false, "admin": false, "kairos": false} {
		if err := checkUser(v); (err == nil) != ok {
			t.Errorf("user %q: %v", v, err)
		}
	}
}

// bootVia makes v's release one that published no disk: it records set as the disk set it boots,
// and the channel's pointer is release 0.9.0, published with v's disks by stowage by.
func bootVia(t *testing.T, v *vmCreate, set *release.BootDisks, by string) {
	t.Helper()
	ptr := *v.r.Manifest
	ptr.ProjectVersion, ptr.Tag, ptr.StowageVersion, ptr.ReleaseSeq = "0.9.0", "0.9.0", by, 1
	ptr.Artifacts.Images = maps.Clone(ptr.Artifacts.Images)
	v.putRelease(ptr.Channel, &ptr)
	v.r.Manifest.Artifacts.Disks, v.r.Manifest.Artifacts.BootDisks = nil, set
}

// A release that published no disk boots its channel's disk set: the one it records, else, gone,
// the pointer's; its first boot takes the release's OS bundle.
func TestVMCreateBootsTheChannelsDiskSet(t *testing.T) {
	t.Parallel()
	gone := &release.BootDisks{Release: "0.8.0", Stowage: "0.6.0", Disks: map[string]string{"qcow2": "sha256:" + strings.Repeat("e", 64)}}
	for _, c := range []struct {
		name string
		set  *release.BootDisks
	}{{"recorded", nil}, {"pointer's", gone}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := newVMCreate(t, "qcow2")
			set := c.set
			if set == nil {
				set = &release.BootDisks{Release: "0.9.0", Stowage: "0.6.0", Disks: maps.Clone(v.r.Manifest.Artifacts.Disks)}
			}
			bootVia(t, v, set, "0.6.0")
			err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS = "internal" })
			if err != nil {
				t.Fatalf("%v\n%s", err, v.log)
			}
			disk, _ := os.ReadFile(filepath.Join(v.out, "notes-1.0.0.qcow2")) // named by the disk's own title
			if !bytes.Equal(disk, v.disks["qcow2"]) {
				t.Fatalf("disk %q", disk)
			}
			ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-1-seed.iso"))
			st, _ := cloudSettings(t, ud)
			m := v.r.Manifest
			if r := st.Release; r == nil || *r != (OSRelease{m.ProjectVersion, m.Revision, m.Tag, m.Artifacts.OS}) {
				t.Fatalf("release %+v", r)
			}
		})
	}
}

// A mirror holding the release's raw disk alone and the channel's set in ova: the release boots
// its own set, never another release's — aws its raw disk; vmware, whose format the mirror lacks
// of it, and gcp are refused naming their missing format.
func TestVMCreateBootsTheReleasesOwnSet(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ platform, disk, err string }{
		{"vmware", "", "--platform vmware: the ova disk sha256:eeeeeeeeeeee is not in"},
		{"aws", "notes-1.0.0.raw", ""},
		{"gcp", "", "--platform gcp: the gce disk sha256:eeeeeeeeeeee is not in"},
	} {
		t.Run(c.platform, func(t *testing.T) {
			t.Parallel()
			v := newVMCreate(t, "raw", "ova")
			ptr := *v.r.Manifest
			ptr.ProjectVersion, ptr.Tag, ptr.StowageVersion, ptr.ReleaseSeq = "0.9.0", "0.9.0", "0.6.0", 1
			ptr.Artifacts.Images = maps.Clone(ptr.Artifacts.Images)
			ptr.Artifacts.Disks = map[string]string{"ova": v.r.Manifest.Artifacts.Disks["ova"]}
			v.putRelease(ptr.Channel, &ptr)
			gone := "sha256:" + strings.Repeat("e", 64)
			v.r.Manifest.Artifacts.Disks = map[string]string{"raw": v.r.Manifest.Artifacts.Disks["raw"], "ova": gone, "gce": gone}
			err := v.create(VMCreate{Platform: c.platform, Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS = "internal" })
			if c.err != "" {
				if err == nil || !strings.Contains(err.Error(), c.err) {
					t.Fatalf("got %v, want %q", err, c.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, v.log)
			}
			if _, err := os.Stat(filepath.Join(v.out, c.disk)); err != nil {
				t.Fatalf("%v\n%s", err, v.log)
			}
		})
	}
}

// A release's own disk: the first boot installs from its OS, no release named.
func TestVMCreateOfItsOwnDiskNamesNoRelease(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	if err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS = "internal" }); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-1-seed.iso"))
	if st, _ := cloudSettings(t, ud); st.Release != nil {
		t.Fatalf("release %+v", st.Release)
	}
}

// A disk set an older stowage published, whose first boot cannot take another release, is
// refused; so is a release whose channel holds no disk.
func TestVMCreateRefusesADiskSetThatCannotSwitch(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	bootVia(t, v, &release.BootDisks{Release: "0.9.0", Stowage: "0.5.0", Disks: maps.Clone(v.r.Manifest.Artifacts.Disks)}, "0.5.0")
	err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS = "internal" })
	if err == nil || !strings.Contains(err.Error(), `published by stowage "0.5.0", whose first boot cannot take another release's OS`) {
		t.Fatalf("got %v", err)
	}
	if _, err := os.Stat(v.out); err == nil {
		t.Error("a refused run wrote", v.out)
	}
}

// What the VM's first install would refuse of the front is refused before any file is written.
func TestVMCreateRefusesTheFrontsPortsAndDomainsFirst(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS = "internal"; o.HTTPPort, o.HTTPSPort = 8080, 80 })
	if err == nil || !strings.Contains(err.Error(), "--https-port 80") {
		t.Fatalf("https on 80: %v", err)
	}
	err = v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"APP_DOMAIN": "x.example.com", "API_DOMAIN": "x.example.com"}
	})
	if err == nil || !strings.Contains(err.Error(), "app and api both serve the domain x.example.com") {
		t.Fatalf("one domain for two routes: %v", err)
	}
	if err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS, o.HTTPPort = "internal", 22 }); err == nil || !strings.Contains(err.Error(), "--http-port 22 is the VM's SSH") {
		t.Fatalf("the SSH port: %v", err)
	}
	v.r.Spec.L4.Routes = []spec.L4Route{{Name: "data", Protocol: "tcp", Port: 7443, Upstream: "api:7443"}}
	err = v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS, o.HTTPSPort = "internal", 7443 })
	if err == nil || !strings.Contains(err.Error(), "7443 is the L4 route data's") {
		t.Fatalf("an L4 route's port: %v", err)
	}
	if _, err := os.Stat(v.out); err == nil {
		t.Error("a refused run wrote", v.out)
	}
}

// With neither the release's disks nor the pointer's there, the channel's disk set record
// gives the set.
func TestVMCreateBootsTheChannelsDiskSetRecord(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	disks := maps.Clone(v.r.Manifest.Artifacts.Disks)
	gone := &release.BootDisks{Release: "0.8.0", Stowage: "0.6.0", Disks: map[string]string{"qcow2": "sha256:" + strings.Repeat("e", 64)}}
	bootVia(t, v, gone, "0.6.0")
	// The pointer boots the same gone set.
	ptr := *v.r.Manifest
	ptr.Artifacts.Images = maps.Clone(ptr.Artifacts.Images)
	v.putRelease(ptr.Channel, &ptr)
	data, _ := json.Marshal(release.DiskSet{Channel: ptr.Channel, Release: "0.9.0", Stowage: "0.6.0", Disks: disks})
	c := registry.New(nil)
	tag, _ := c.Tag(v.prefix+"/notes-disk", release.DiskSetTag(ptr.Channel))
	if _, err := c.PutArtifact(context.Background(), tag, registry.Artifact{Type: release.DiskSetMediaType, Data: data}); err != nil {
		t.Fatal(err)
	}
	if err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS = "internal" }); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	if !strings.Contains(v.log.String(), "disk of 0.9.0") {
		t.Errorf("log %s", v.log)
	}
}

// A publisher moving the channel's record between its read and its signature's check: the record
// the tag then names is read; one no trusted key signs, the tag unmoved, is refused.
func TestADiskSetReplacedWhileReadIsReadAgain(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	ctx, c, s := context.Background(), registry.New(nil), testutil.NewKeySigner(t)
	trust, err := trusted("test", map[string][]byte{"a.pub": s.PEM})
	if err != nil {
		t.Fatal(err)
	}
	put := func(rel string, signed bool) name.Tag {
		t.Helper()
		data, _ := json.Marshal(release.DiskSet{Channel: "stable", Release: rel, Stowage: "0.6.0", Disks: v.r.Manifest.Artifacts.Disks})
		tag, _ := c.Tag(v.prefix+"/notes-disk", release.DiskSetTag("stable"))
		h, err := c.PutArtifact(ctx, tag, registry.Artifact{Type: release.DiskSetMediaType, Data: data})
		if err != nil {
			t.Fatal(err)
		}
		if signed {
			s.Sign(t, tag.Context().Digest(h.String()))
		}
		return tag
	}
	tag := put("0.8.0", false) // its signature went with the publisher's cleanup
	if _, _, err := diskSetRecord(ctx, c, tag, trust); err == nil || !strings.Contains(err.Error(), "is not signed by a key this installer trusts") {
		t.Fatalf("an unsigned record: %v", err)
	}
	var moved atomic.Bool
	v.onGet = func(path string) {
		if strings.Contains(path, "/notes-disk/manifests/sha256-") && moved.CompareAndSwap(false, true) {
			put("0.9.0", true)
		}
	}
	a, _, err := diskSetRecord(ctx, c, tag, trust)
	if err != nil || a == nil || !strings.Contains(string(a.Data), "0.9.0") || !moved.Load() {
		t.Fatalf("moved %v: %v %v", moved.Load(), a, err)
	}
}

// A publisher deleting the disks of the record it just replaced: the record the tag now names boots.
func TestADiskSetWhoseDisksGoWhileReadIsReadAgain(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	disks := maps.Clone(v.r.Manifest.Artifacts.Disks)
	gone := "sha256:" + strings.Repeat("e", 64)
	v.r.Manifest.Artifacts.Disks = nil
	c := registry.New(nil)
	tag, _ := c.Tag(v.prefix+"/notes-disk", release.DiskSetTag(v.r.Manifest.Channel))
	put := func(rel string, disks map[string]string) {
		t.Helper()
		data, _ := json.Marshal(release.DiskSet{Channel: v.r.Manifest.Channel, Release: rel, Stowage: "0.6.0", Disks: disks})
		if _, err := c.PutArtifact(context.Background(), tag, registry.Artifact{Type: release.DiskSetMediaType, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	put("0.8.0", map[string]string{"qcow2": gone})
	walk := func() (*diskWalk, error) {
		return v.installer(nil).walkDisks(context.Background(), c, v.prefix, func(*diskWalk) bool { return false })
	}
	if w, err := walk(); err != nil || len(w.sets) != 0 || !isRefused(w.end) {
		t.Fatalf("a record whose disks are gone, the tag unmoved: %+v %v", w, err)
	}
	var moved atomic.Bool
	v.onGet = func(path string) {
		if strings.HasSuffix(path, "/notes-disk/manifests/"+gone) && moved.CompareAndSwap(false, true) {
			put("0.9.0", disks)
		}
	}
	w, err := walk()
	if err != nil || len(w.sets) != 1 || w.sets[0].release != "0.9.0" {
		t.Fatalf("%+v %v", w, err)
	}
	// One of two disks gone is a record being replaced too; a mirror's, the tag unmoved, is kept.
	put("0.8.0", map[string]string{"ova": gone, "qcow2": disks["qcow2"]})
	if w, err := walk(); err != nil || len(w.sets) != 1 || w.sets[0].release != "0.8.0" {
		t.Fatalf("a set in part: %+v %v", w, err)
	}
	moved.Store(false)
	put("0.8.0", map[string]string{"ova": gone, "qcow2": disks["qcow2"]})
	if w, err := walk(); err != nil || len(w.sets) != 1 || w.sets[0].release != "0.9.0" {
		t.Fatalf("a set in part, replaced: %+v %v", w, err)
	}
}

// A user-data ending on a sector boundary: go-diskfs then writes a sector of zeros past its
// volume, which the seed's padding replaces.
func TestSeedISOOfWholeSectors(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 2048, 4096, 2047, 2049} {
		path := filepath.Join(t.TempDir(), "seed.iso")
		ud := strings.Repeat("x", n)
		if err := WriteSeedISO(path, []byte(ud), []byte("instance-id: x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got, _, label := readSeed(t, path); got != ud || strings.TrimSpace(label) != SeedVolume {
			t.Errorf("user-data of %d bytes read back as %d, label %q", n, len(got), label)
		}
	}
}

// A disk set that does not say what Kairos takes of a disk boots no VM: vm create cannot size it.
func TestADiskWithoutItsOSSizeIsRefused(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	c := registry.New(nil)
	repo, err := c.Repo(v.prefix + "/notes-disk")
	if err != nil {
		t.Fatal(err)
	}
	b := registry.Blob{MediaType: release.DiskMediaType("qcow2"), Data: []byte("an older disk"), Annotations: map[string]string{registry.TitleAnnotation: "notes-1.0.0.qcow2"}}
	h, err := c.PutManifest(context.Background(), repo, registry.Manifest{ArtifactType: release.DiskArtifactType,
		Config: registry.Blob{MediaType: registry.EmptyMediaType, Data: []byte("{}")}, Layers: []registry.Blob{b}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	v.r.Manifest.Artifacts.Disks = map[string]string{"qcow2": h.String()}
	if err := v.create(VMCreate{Platform: "proxmox"}, nil); err == nil || !strings.Contains(err.Error(), "records no dev.stowage.disk.os-mib: published by an earlier Stowage") {
		t.Errorf("%v", err)
	}
	// One disk of the set without it: a platform that takes the other format boots it, one that
	// takes only that format is told why.
	w := newVMCreate(t, "raw")
	wrepo, err := c.Repo(w.prefix + "/notes-disk")
	if err != nil {
		t.Fatal(err)
	}
	if h, err = c.PutManifest(context.Background(), wrepo, registry.Manifest{ArtifactType: release.DiskArtifactType,
		Config: registry.Blob{MediaType: registry.EmptyMediaType, Data: []byte("{}")}, Layers: []registry.Blob{b}}, nil); err != nil {
		t.Fatal(err)
	}
	w.r.Manifest.Artifacts.Disks["ova"] = h.String()
	if err := w.create(VMCreate{Platform: "aws"}, nil); err != nil {
		t.Fatalf("the raw disk of a set whose ova records no size: %v", err)
	}
	if err := w.create(VMCreate{Platform: "vmware", Out: t.TempDir()}, nil); err == nil || !strings.Contains(err.Error(), "--platform vmware: the ova disk") || !strings.Contains(err.Error(), "published by an earlier Stowage") {
		t.Errorf("a platform whose format records no size: %v", err)
	}
	if h, err = c.PutManifest(context.Background(), wrepo, registry.Manifest{ArtifactType: release.DiskArtifactType,
		Config: registry.Blob{MediaType: registry.EmptyMediaType, Data: []byte("{}")}, Layers: []registry.Blob{b},
		Annotations: map[string]string{release.DiskOSAnnotation: "0"}}, nil); err != nil {
		t.Fatal(err)
	}
	w.r.Manifest.Artifacts.Disks["ova"] = h.String()
	if err := w.create(VMCreate{Platform: "vmware", Out: t.TempDir()}, nil); err == nil || !strings.Contains(err.Error(), `records dev.stowage.disk.os-mib "0"`) || !strings.Contains(err.Error(), "not as Stowage publishes it") {
		t.Errorf("a platform whose format records 0: %v", err)
	}
}

// A mirror exported with some of a release's disk formats boots the platforms that take one of
// them; a platform that takes only another is told which format the registry lacks.
func TestVMCreateBootsTheFormatsAMirrorCarries(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	v.r.Manifest.Artifacts.Disks["raw"] = "sha256:" + strings.Repeat("e", 64)
	if err := v.create(VMCreate{Platform: "aws", Out: t.TempDir()}, nil); err == nil || !strings.Contains(err.Error(), "--platform aws: the raw disk sha256:eeeeeeeeeeee is not in "+v.prefix) || !isRefused(err) {
		t.Errorf("a platform whose format is not there: %v", err)
	}
	if err := v.create(VMCreate{Platform: "truenas", Hostname: "notes-1", User: "ops"}, func(o *Options) { o.TLS = "internal" }); err != nil {
		t.Fatalf("the format there: %v\n%s", err, v.log)
	}
}

func TestOSMiBIsBounded(t *testing.T) {
	t.Parallel()
	for s, want := range map[string]bool{"1": true, "0": false, "-1": false, "16777216": true, "16777217": false, "1e3": false, "": false, "9223372036854775808": false} {
		if _, ok := osMiBOf(s); ok != want {
			t.Errorf("%q: %v", s, ok)
		}
	}
}

// The release's NICs on a machine: a secondary's addressing (none by default), MACs generated on
// a hypervisor for more than one NIC, required on metal, none on a cloud of one NIC; refusals
// name the flag.
func TestMachineInterfacesFromTheFlags(t *testing.T) {
	t.Parallel()
	s := &spec.Spec{Name: "atlas", Host: &spec.Host{Interfaces: map[string]spec.HostInterface{
		"uplink": {Primary: true}, "edge": {}, "vpn0": {Kind: spec.InterfaceTUN},
	}}}
	plat := func(key string) Platform {
		for _, p := range Platforms {
			if p.Key == key {
				return p
			}
		}
		t.Fatalf("no platform %s", key)
		return Platform{}
	}
	got, err := machineInterfaces(s, []string{"edge=static,address=192.0.2.9/24,attach=br1"}, plat("truenas"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Role != "edge" || got[0].Attach != "br1" || got[0].Mode != IfaceStatic || got[0].Address != "192.0.2.9/24" ||
		got[1].Role != "uplink" || !got[1].Primary || got[1].Mode != IfaceNone {
		t.Errorf("truenas: %+v", got)
	}
	for _, i := range got {
		if !macAddr.MatchString(i.MAC) || !strings.HasPrefix(i.MAC, "02:") || !unicastMAC(i.MAC) {
			t.Errorf("generated MAC %s", i.MAC)
		}
	}
	if got[0].MAC == got[1].MAC {
		t.Errorf("two NICs of one MAC %s", got[0].MAC)
	}
	// Generated afresh on each run: two VMs of one host name never share one.
	again, _ := machineInterfaces(s, nil, plat("truenas"))
	if again[0].MAC == got[0].MAC {
		t.Errorf("the same MAC on two runs: %s", got[0].MAC)
	}
	for mac, uni := range map[string]bool{"02:00:00:00:00:01": true, "0c:00:00:00:00:01": true, "1a:00:00:00:00:01": true, "0b:00:00:00:00:01": false, "0f:00:00:00:00:01": false, "01:00:5e:00:00:01": false, "00:00:00:00:00:00": false} {
		if unicastMAC(mac) != uni {
			t.Errorf("unicastMAC(%s) = %v", mac, !uni)
		}
	}
	got, err = machineInterfaces(s, []string{"uplink=mac=02:00:00:00:00:0A", "edge=dhcp,mac=02:00:00:00:00:0b"}, plat("metal"))
	if err != nil || got[0].MAC != "02:00:00:00:00:0b" || got[0].Mode != IfaceDHCP || got[1].MAC != "02:00:00:00:00:0a" {
		t.Errorf("metal: %+v %v", got, err)
	}
	for _, c := range []struct {
		given []string
		plat  string
		want  string
	}{
		{nil, "metal", "--interface edge=mac=…: a server names each NIC"},
		{[]string{"edge=mac=0b:00:00:00:00:01"}, "truenas", "is not a unicast MAC address"},
		{[]string{"uplink=mac=02:00:00:00:00:01", "edge=mac=02:00:00:00:00:01"}, "metal", "have the MAC 02:00:00:00:00:01"},
		{nil, "gcp", "names its VMs' NICs itself, one here: atlas requires 2 (host.interfaces: edge, uplink): a hypervisor's"},
		{[]string{"edge=mac=02:00:00:00:00:0b"}, "gcp", "names its VMs' NICs itself, one here: atlas requires 2 (host.interfaces: edge, uplink): a hypervisor's"},
		{[]string{"vpn0=dhcp"}, "truenas", `"vpn0" is not one of atlas's NICs (edge, uplink)`},
		{[]string{"uplink=dhcp"}, "truenas", "the primary NIC's addressing is --network's"},
		{[]string{"edge=static"}, "truenas", "the static mode's address is required"},
		{[]string{"edge=dhcp,address=192.0.2.9/24"}, "truenas", "address= is the static mode's"},
		{[]string{"edge=static,address=2001:db8::1/64"}, "truenas", "is not an IPv4 address with its prefix"},
		{[]string{"edge=mac=03:00:00:00:00:01"}, "truenas", "is not a unicast MAC address"},
		{[]string{"edge=attach=br1"}, "metal", `"attach=br1": dhcp, static or none`},
		{[]string{"edge=dhcp", "edge=none"}, "truenas", "given twice"},
		{[]string{"edge=bogus"}, "truenas", `"bogus": dhcp, static or none`},
	} {
		if _, err := machineInterfaces(s, c.given, plat(c.plat)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v on %s: %v, want %q", c.given, c.plat, err, c.want)
		}
	}
	// An uplink is NetworkManager's to address; the primary, listed or not, is --network's.
	up := &spec.Spec{Name: "atlas", Host: &spec.Host{Interfaces: map[string]spec.HostInterface{"uplink": {Primary: true}, "lte": {}}, Uplinks: &spec.Uplinks{Order: []string{"uplink", "lte"}}}}
	got, err = machineInterfaces(up, []string{"lte=mac=02:00:00:00:00:0c,attach=br1"}, plat("truenas"))
	if err != nil || len(got) != 2 || !got[0].Uplink || got[0].MAC != "02:00:00:00:00:0c" || got[0].Attach != "br1" || got[0].Mode != IfaceNone || got[1].Uplink {
		t.Errorf("an uplink: %+v %v", got, err)
	}
	for _, g := range []string{"lte=dhcp", "lte=none,attach=br1", "lte=static,address=192.0.2.9/24", "lte=mac=02:00:00:00:00:0c,address=192.0.2.9/24"} {
		if _, err := machineInterfaces(up, []string{g}, plat("truenas")); err == nil || !strings.Contains(err.Error(), "lte is an uplink (host.uplinks)") {
			t.Errorf("%s: %v", g, err)
		}
	}
	// An optional NIC: made only when --interface names it, so a cloud takes the release without it.
	opt := &spec.Spec{Name: "atlas", Host: &spec.Host{Interfaces: map[string]spec.HostInterface{"uplink": {Primary: true}, "lan": {Optional: true}}}}
	if got, err := machineInterfaces(opt, nil, plat("truenas")); err != nil || len(got) != 1 || got[0].Role != "uplink" || got[0].MAC != "" {
		t.Errorf("an optional NIC not asked: %+v %v", got, err)
	}
	if got, err := machineInterfaces(opt, nil, plat("gcp")); err != nil || len(got) != 1 {
		t.Errorf("a cloud, an optional NIC not asked: %+v %v", got, err)
	}
	if got, err := machineInterfaces(opt, []string{"lan=dhcp"}, plat("truenas")); err != nil || len(got) != 2 || got[0].Role != "lan" || got[0].Mode != IfaceDHCP || got[0].MAC == "" {
		t.Errorf("an optional NIC asked: %+v %v", got, err)
	}
	if _, err := machineInterfaces(opt, []string{"lan=dhcp"}, plat("gcp")); err == nil || !strings.Contains(err.Error(), "--interface lan: Google Cloud names its VMs' NICs itself, one here: leave the optional lan out") {
		t.Errorf("a cloud, an optional NIC asked: %v", err)
	}
	// A server without a MAC: the refusal names the optional NIC --interface takes too.
	if _, err := machineInterfaces(opt, nil, plat("metal")); err == nil || !strings.Contains(err.Error(), "names (uplink) by its MAC, as it may have more ports than those; the optional lan too, when given: --interface lan=mac=…") {
		t.Errorf("a server, an optional NIC not asked: %v", err)
	}
	// Two NICs beside the optional: the release is refused whatever --interface asks, before the flags.
	opt.Host.Interfaces["edge"] = spec.HostInterface{}
	for _, given := range [][]string{nil, {"lan=dhcp"}, {"edge=mac=02:00:00:00:00:0b"}} {
		if _, err := machineInterfaces(opt, given, plat("gcp")); err == nil || !strings.Contains(err.Error(), "names its VMs' NICs itself, one here: atlas requires 2 (host.interfaces: edge, uplink)") {
			t.Errorf("a cloud, two NICs and an optional, %v: %v", given, err)
		}
	}
	one := &spec.Spec{Name: "atlas", Host: &spec.Host{Interfaces: map[string]spec.HostInterface{"uplink": {Primary: true}}}}
	if got, err := machineInterfaces(one, nil, plat("gcp")); err != nil || len(got) != 1 || got[0].MAC != "" {
		t.Errorf("a cloud's one NIC: %+v %v", got, err)
	}
	if _, err := machineInterfaces(one, []string{"uplink=mac=02:00:00:00:00:0a"}, plat("gcp")); err == nil || !strings.Contains(err.Error(), "gives its VMs' NICs their MACs") {
		t.Errorf("a cloud's MAC: %v", err)
	}
	if _, err := machineInterfaces(one, nil, plat("metal")); err == nil || !strings.Contains(err.Error(), "a server names each NIC") {
		t.Errorf("a server's one NIC without its MAC: %v", err)
	}
	// A hypervisor's machine of one NIC: named from the NIC it has, which its first boot pins, so
	// no MAC is generated; one given is taken.
	for _, p := range []string{"truenas", "proxmox", "libvirt", "vmware", "hyperv"} {
		if got, err := machineInterfaces(one, nil, plat(p)); err != nil || len(got) != 1 || got[0].MAC != "" {
			t.Errorf("%s's one NIC: %+v %v", p, got, err)
		}
	}
	if got, err := machineInterfaces(one, []string{"uplink=mac=02:00:00:00:00:0C"}, plat("truenas")); err != nil || len(got) != 1 || got[0].MAC != "02:00:00:00:00:0c" {
		t.Errorf("a hypervisor's one NIC, its MAC given: %+v %v", got, err)
	}
	if _, err := machineInterfaces(&spec.Spec{Name: "notes"}, []string{"edge=dhcp"}, plat("truenas")); err == nil || !strings.Contains(err.Error(), "declares no NIC") {
		t.Errorf("no interfaces: %v", err)
	}
}

// The seed names each NIC by its role before the booted system's udev does (by MAC, or the only
// NIC's original name, pinned to its MAC), renames one named before, and addresses each: the primary as the machine's
// network, a secondary never the default route's, the DNS servers' nor the host name's.
func TestTheSeedNamesAndAddressesTheNICs(t *testing.T) {
	t.Parallel()
	m := Machine{Hostname: "h1", User: "ops", SSHKey: "ssh-ed25519 AAAA k", Net: NetConfig{Mode: "dhcp"}, Interfaces: []MachineInterface{
		{Role: "edge", MAC: "02:00:00:00:00:0b", Mode: IfaceDHCP},
		{Role: "uplink", MAC: "02:00:00:00:00:0a", Primary: true},
	}}
	raw, err := UserData("atlas", "at-stow", m, Settings{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var cc cloudConfig
	if err := yaml.Unmarshal(raw, &cc); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "pinned") {
		t.Errorf("NICs named by their MACs pinned:\n%s", raw)
	}
	files := map[string]string{}
	var cmds []string
	for _, at := range []string{"initramfs", "boot"} {
		for _, st := range cc.Stages[at] {
			for _, f := range st.Files {
				files[at+":"+f.Path] = f.Content
			}
			cmds = append(cmds, st.Commands...)
		}
	}
	for path, want := range map[string]string{
		"initramfs:/etc/systemd/network/10-atlas-uplink.link": "[Match]\nMACAddress=02:00:00:00:00:0a\n\n[Link]\nName=uplink\n",
		"initramfs:/etc/systemd/network/10-atlas-edge.link":   "[Match]\nMACAddress=02:00:00:00:00:0b\n\n[Link]\nName=edge\n",
		"boot:/etc/systemd/network/05-atlas-static.network":   "[Match]\nName=uplink\n\n[Network]\nDHCP=ipv4\n",
		"boot:/etc/systemd/network/10-atlas-edge.network":     "[Match]\nName=edge\n\n[Network]\nDHCP=ipv4\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n\n[DHCPv4]\nUseGateway=no\nUseRoutes=no\nUseDNS=no\nSendHostname=no\n\n[Link]\nRequiredForOnline=no\n",
		// A NIC no role names is left up and unaddressed, its master kept, by a file sorting after
		// the roles' and before Kairos's 20-dhcp.network (staged, moved into place below).
		"boot:/etc/systemd/network/15-atlas-unnamed.network.staged": "`at-stow network` lists it, `at-stow network attach` names it.\n[Match]\nName=en* eth*\nKind=!*\n\n[Link]\nRequiredForOnline=no\n\n[Network]\nKeepMaster=yes\nDHCP=no\nLinkLocalAddressing=no\nIPv6AcceptRA=no\n",
	} {
		if !strings.Contains(files[path], want) {
			t.Errorf("%s:\n%s\nwant it to hold\n%s", path, files[path], want)
		}
	}
	if !slices.ContainsFunc(cmds, func(c string) bool {
		return strings.Contains(c, `[ "$(mac "$d")" = 02:00:00:00:00:0b ] && ! twin "$d"`) && strings.Contains(c, `ip link set dev "$i" name edge`)
	}) {
		t.Errorf("no rename of edge in %q", cmds)
	}
	// The NICs no role names are left unaddressed only while the primary's NIC is named, decided
	// once, after the renames and before the network's reload; else their files go, and DHCP
	// configures each.
	var order []string
	var decide stage
	for _, st := range cc.Stages["boot"] {
		order = append(order, st.Name)
		if st.Name == "atlas: the NICs no role names left unaddressed while uplink is named" {
			decide = st
		}
	}
	if len(decide.Files) != 2 || decide.Files[1].Path != "/etc/issue.d/07-atlas-unnamed.issue.staged" ||
		!strings.Contains(decide.Files[1].Content, "NICs no role names carry no address: `at-stow network` lists any by its MAC") || len(decide.Commands) != 1 {
		t.Errorf("%+v", decide)
	}
	renamed, decided, reload := slices.Index(order, "atlas: the interfaces named by their roles"),
		slices.Index(order, "atlas: the NICs no role names left unaddressed while uplink is named"), slices.Index(order, "atlas: the network")
	if renamed < 0 || decided <= renamed || reload <= decided {
		t.Errorf("boot stages out of order: %q", order)
	}
	// The decision, run: the primary there moves both into place; absent, it removes them (an
	// earlier boot's too) and says so.
	for _, named := range []bool{true, false} {
		sys, networkd, issued := t.TempDir(), t.TempDir(), t.TempDir()
		if named {
			if err := os.Mkdir(filepath.Join(sys, "uplink"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		// An earlier boot's files, and this boot's staged ones.
		for _, f := range []string{filepath.Join(networkd, "15-atlas-unnamed.network"), filepath.Join(issued, "07-atlas-unnamed.issue")} {
			for _, p := range []string{f, f + ".staged"} {
				if err := os.WriteFile(p, []byte(filepath.Ext(p)), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		script := strings.ReplaceAll(bootPaths(t, decide.Commands[0], "", networkd, sys, t.TempDir()), "/etc/issue.d/", issued+"/")
		reloads := filepath.Join(t.TempDir(), "reloads")
		// agetty's reload records the files there as it runs: after the decision.
		script = strings.NewReplacer("udevadm settle", "true", "sleep 1", "true",
			"agetty --reload", "ls "+networkd+" "+issued+" >>"+reloads+"; echo reload >>"+reloads).Replace(script)
		stderr, ok := runSh(t, script)
		if got, _ := os.ReadFile(reloads); strings.Count(string(got), "reload\n") != 1 || strings.Contains(string(got), ".staged") {
			t.Errorf("named %t: agetty reloads once, after the files moved:\n%s", named, got)
		}
		unit, uerr := os.ReadFile(filepath.Join(networkd, "15-atlas-unnamed.network"))
		issue, ierr := os.ReadFile(filepath.Join(issued, "07-atlas-unnamed.issue"))
		_, serr := os.Stat(filepath.Join(networkd, "15-atlas-unnamed.network.staged"))
		_, sierr := os.Stat(filepath.Join(issued, "07-atlas-unnamed.issue.staged"))
		staged := errors.Is(serr, os.ErrNotExist) && errors.Is(sierr, os.ErrNotExist) // none left
		switch {
		case !ok:
			t.Errorf("named %t: %s", named, stderr)
		case named && (uerr != nil || string(unit) != ".staged" || ierr != nil || string(issue) != ".staged" || !staged || stderr != ""):
			t.Errorf("named: %q %v %q %v %v %v %q", unit, uerr, issue, ierr, serr, sierr, stderr)
		case !named && (!errors.Is(uerr, os.ErrNotExist) || !errors.Is(ierr, os.ErrNotExist) || !staged ||
			stderr != "atlas: no NIC is named uplink: none is left unaddressed, and DHCP configures each\n"):
			t.Errorf("not named: %v %v %v %v %q", uerr, ierr, serr, sierr, stderr)
		}
	}
	one := m
	one.Interfaces = []MachineInterface{{Role: "uplink", Primary: true}}
	raw, _ = UserData("atlas", "at-stow", one, Settings{}, nil)
	if !strings.Contains(string(raw), "OriginalName=en* eth*") || !strings.Contains(string(raw), "Driver=!mlx4_en mlx5_core mana") || !strings.Contains(string(raw), "ip -o route show default") {
		t.Errorf("one NIC without its MAC:\n%s", raw)
	}
	// Its first boot pins it to its MAC, once renamed: a step after the renames'.
	if r, p := strings.Index(string(raw), "the interfaces named by their roles"), strings.Index(string(raw), "the interface named by its original name pinned to its MAC"); r < 0 || p < r || !strings.Contains(string(raw), pinnedOEM("atlas", "uplink")) {
		t.Errorf("one NIC not pinned after its rename:\n%s", raw)
	}
	none := m
	none.Interfaces = nil
	raw, _ = UserData("atlas", "at-stow", none, Settings{}, nil)
	if strings.Contains(string(raw), ".link") || !strings.Contains(string(raw), "Name=en* eth*") || strings.Contains(string(raw), "unnamed.network") {
		t.Errorf("no interfaces (every NIC the primary's, none left unaddressed):\n%s", raw)
	}
}

// The command `vm create --secrets` runs on the VM, run by a shell against stand-ins: a start of
// the boot unit the boot cancels is tried once more after the boot's jobs, a unit that failed is
// not run again, and the install runs only once a start succeeded.
func TestTheSecretsInstallRetriesACanceledStartOnce(t *testing.T) {
	t.Parallel()
	const start, wait, failed, install = "start notes.service\n", "is-system-running --wait\n", "is-failed --quiet notes.service\n", "install --secrets - --no-input\n"
	for _, c := range []struct {
		fails  int
		failed bool // the unit failed for real
		want   string
		ok     bool
	}{
		{0, false, start + install, true},
		{1, false, start + wait + failed + start + install, true},
		{2, false, start + wait + failed + start, false},
		{1, true, start + wait + failed, false},
	} {
		dir := t.TempDir()
		log := filepath.Join(dir, "log")
		scripts := map[string]string{
			"sudo": "#!/bin/sh\nexec \"$@\"\n",
			// Each start fails while the count file holds a start to fail; is-failed answers the
			// failed file's presence.
			"systemctl": "#!/bin/sh\necho \"$*\" >>" + log + "\ncase $1 in\nis-failed) [ -e " + dir + "/failed ]; exit $? ;;\nstart) ;;\n*) echo running; exit 0 ;;\nesac\n" +
				"n=$(cat " + dir + "/fails)\n[ \"$n\" -gt 0 ] || exit 0\necho $((n-1)) >" + dir + "/fails\necho 'Job for notes.service canceled.' >&2\nexit 1\n",
			"notes-stow": "#!/bin/sh\necho \"$*\" >>" + log + "\n",
		}
		if c.failed {
			scripts["failed"] = ""
		}
		for n, body := range scripts {
			if err := testutil.WriteExecutable(filepath.Join(dir, n), []byte(body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "fails"), []byte(strconv.Itoa(c.fails)), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", strings.Join(firstInstallOverSSH("notes", "notes-stow", "--secrets"), " "))
		cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		if got, _ := os.ReadFile(log); string(got) != c.want || (err == nil) != c.ok {
			t.Errorf("%d failed starts, failed unit %v: %v %s\nran:\n%s\nwant:\n%s", c.fails, c.failed, err, out, got, c.want)
		}
	}
}

// --add-host's records: written as data and into /etc/hosts at every boot, replacing an earlier
// boot's, and named by the plan; at most maxHosts, an IPv6 one with --ipv6.
func TestVMCreateWritesTheHostRecords(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	c := VMCreate{Platform: "proxmox", SSHAllow: []string{"192.0.2.0/24"}, IPv6: true, Hosts: []string{"peer.example.org=192.0.2.10", "admin.example.org=2001:db8::10"}}
	if err := v.create(c, nil); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-seed.iso"))
	_, cc := cloudSettings(t, ud)
	i := slices.IndexFunc(cc.Stages["boot"], func(s stage) bool { return s.Name == "notes: the host records" })
	if i < 0 || len(cc.Stages["boot"]) < i+2 {
		t.Fatalf("boot %+v", cc.Stages["boot"])
	}
	if f := cc.Stages["boot"][i].Files; len(f) != 1 || f[0].Path != VMHostsFile("notes") || f[0].Content != "192.0.2.10 peer.example.org\n2001:db8::10 admin.example.org\n" {
		t.Errorf("records %+v", f)
	}
	if cmd := cc.Stages["boot"][i+1].Commands; !slices.Equal(cmd, []string{"sed -i '/ # notes: vm create --add-host$/d' /etc/hosts && sed 's/$/ # notes: vm create --add-host/' /etc/notes/hosts >> /etc/hosts"}) {
		t.Errorf("/etc/hosts %q", cmd)
	}
	if !strings.Contains(v.log.String(), "host records: 192.0.2.10 peer.example.org, 2001:db8::10 admin.example.org") {
		t.Errorf("summary:\n%s", v.log)
	}
	many := make([]string, maxHosts+1)
	for i := range many {
		many[i] = fmt.Sprintf("h%d=192.0.2.%d", i, i)
	}
	if _, err := parseHosts(many[:maxHosts], false); err != nil {
		t.Errorf("%d records: %v", maxHosts, err)
	}
	if _, err := parseHosts(many, false); err == nil || !strings.Contains(err.Error(), "at most 64") {
		t.Errorf("%d records: %v", maxHosts+1, err)
	}
}

// The form offers the platforms of every disk set the release may boot, not only the first one's:
// the channel's pointer holding a qcow2 disk and its disk set record an ova one, VMware is offered
// and its choice boots the record's set.
func TestVMCreateOffersEveryUsableSetsPlatforms(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2", "ova")
	all := maps.Clone(v.r.Manifest.Artifacts.Disks)
	v.r.Manifest.Artifacts.Disks = map[string]string{"qcow2": all["qcow2"]}
	gone := &release.BootDisks{Release: "0.8.0", Stowage: "0.6.0", Disks: map[string]string{"qcow2": "sha256:" + strings.Repeat("e", 64)}}
	bootVia(t, v, gone, "0.6.0") // the pointer's release boots its own qcow2 disk
	data, _ := json.Marshal(release.DiskSet{Channel: v.r.Manifest.Channel, Release: "0.9.0", Stowage: "0.6.0", Disks: map[string]string{"ova": all["ova"]}})
	c := registry.New(nil)
	tag, _ := c.Tag(v.prefix+"/notes-disk", release.DiskSetTag(v.r.Manifest.Channel))
	if _, err := c.PutArtifact(context.Background(), tag, registry.Artifact{Type: release.DiskSetMediaType, Data: data}); err != nil {
		t.Fatal(err)
	}
	p := &fakePrompter{answers: map[string]string{"--platform": "vmware", "--hostname": "asked", "--user": "ops", "--ssh-key": v.key,
		"--network": "dhcp", "--tls": "internal", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org", "ADMIN_EMAIL": "a@example.org", "confirm": "yes"}}
	if err := v.create(VMCreate{}, func(o *Options) { o.Prompt = p }); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	var offered []string
	for _, ch := range p.forms[0].Questions[0].Choices {
		offered = append(offered, ch.Value)
	}
	if !slices.Equal(offered, []string{"truenas", "proxmox", "libvirt", "vmware", "scaleway"}) {
		t.Errorf("offered %v", offered)
	}
	if _, err := os.Stat(filepath.Join(v.out, "notes-1.0.0.ova")); err != nil {
		t.Errorf("the record's ova disk: %v", err)
	}
	// One walk of the sets serves the question and the platform's lookup: the record is read once.
	v.mu.Lock()
	defer v.mu.Unlock()
	if n := len(slices.DeleteFunc(slices.Clone(v.paths), func(p string) bool {
		return !strings.HasPrefix(p, "GET ") || !strings.HasSuffix(p, "/notes-disk/manifests/"+release.DiskSetTag(v.r.Manifest.Channel))
	})); n != 1 {
		t.Errorf("the disk set record read %d times:\n%s", n, strings.Join(v.paths, "\n"))
	}
}

// The platform question never fails where an explicit --platform succeeds: a disk set record that
// cannot be read ends the question's walk, which offers the platforms of the sets read before it
// and notes why; the chosen platform's lookup is then --platform's — the record's error for a
// platform no set read holds. With no set read before it, the record's error is the question's.
func TestVMCreatePlatformQuestionStopsAtAnUnreadableSource(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T, pointer bool) *vmCreate {
		v := newVMCreate(t, "qcow2", "ova")
		all := maps.Clone(v.r.Manifest.Artifacts.Disks)
		v.r.Manifest.Artifacts.Disks = map[string]string{"qcow2": all["qcow2"]}
		if pointer {
			gone := &release.BootDisks{Release: "0.8.0", Stowage: "0.6.0", Disks: map[string]string{"qcow2": "sha256:" + strings.Repeat("e", 64)}}
			bootVia(t, v, gone, "0.6.0")
		} else {
			v.r.Manifest.Artifacts.Disks = nil
		}
		c := registry.New(nil)
		tag, _ := c.Tag(v.prefix+"/notes-disk", release.DiskSetTag(v.r.Manifest.Channel))
		if _, err := c.PutArtifact(context.Background(), tag, registry.Artifact{Type: release.DiskSetMediaType, Data: []byte("{not json")}); err != nil {
			t.Fatal(err)
		}
		return v
	}
	answers := func(platform string) *fakePrompter {
		return &fakePrompter{answers: map[string]string{"--platform": platform, "--hostname": "asked", "--user": "ops", "--ssh-key": "",
			"--network": "dhcp", "--tls": "internal", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org", "ADMIN_EMAIL": "a@example.org", "confirm": "yes"}}
	}
	v := setup(t, true)
	p := answers("truenas")
	p.answers["--ssh-key"] = v.key
	if err := v.create(VMCreate{}, func(o *Options) { o.Prompt = p }); err != nil {
		t.Fatalf("%v\n%s", err, v.log)
	}
	var offered []string
	for _, ch := range p.forms[0].Questions[0].Choices {
		offered = append(offered, ch.Value)
	}
	if !slices.Equal(offered, []string{"truenas", "proxmox", "libvirt", "scaleway"}) ||
		!strings.Contains(v.log.String(), "note: the platforms offered are those of the disk sets read before one that could not be: "+v.prefix+"/notes-disk:set-stable: invalid character") {
		t.Errorf("offered %v\n%s", offered, v.log)
	}
	// A platform no set read holds: the lookup is --platform's, failing on the record as it does.
	v = setup(t, true)
	p = answers("vmware")
	p.answers["--ssh-key"] = v.key
	asked := v.create(VMCreate{}, func(o *Options) { o.Prompt = p })
	v = setup(t, true)
	given := v.create(VMCreate{Platform: "vmware"}, nil)
	at := func(err error) string { _, e, _ := strings.Cut(fmt.Sprint(err), "/notes-disk:"); return e } // each env its own registry
	if asked == nil || given == nil || at(asked) != at(given) || !strings.Contains(at(given), "set-stable: invalid character") {
		t.Errorf("asked: %v\ngiven: %v", asked, given)
	}
	// No set read before the record: the question fails with its error.
	v = setup(t, false)
	p = answers("truenas")
	if err := v.create(VMCreate{}, func(o *Options) { o.Prompt = p }); err == nil || !strings.Contains(err.Error(), "invalid character") || len(p.forms) != 0 {
		t.Errorf("%v, %d forms", err, len(p.forms))
	}
}

// The NICs no role names' file that cannot move into place is said, and the banner still moves.
// (Root writes a read-only directory: the case needs another user.)
func TestTheUnnamedNICsFileThatDoesNotMoveIsSaid(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes a read-only directory")
	}
	sys, networkd, issued := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(sys, "uplink"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(networkd, "15-atlas-unnamed.network.staged"), filepath.Join(issued, "07-atlas-unnamed.issue.staged")} {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(networkd, 0o555); err != nil { // a directory
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(networkd, 0o755) }) // a directory
	cmd := unnamedStages("atlas", "at-stow", "uplink")[0].Commands[0]
	script := strings.ReplaceAll(bootPaths(t, cmd, "", networkd, sys, t.TempDir()), "/etc/issue.d/", issued+"/")
	script = strings.NewReplacer("udevadm settle", "true", "sleep 1", "true", "agetty --reload", "true").Replace(script)
	stderr, ok := runSh(t, script)
	if _, err := os.Stat(filepath.Join(issued, "07-atlas-unnamed.issue")); !ok || err != nil ||
		!strings.Contains(stderr, "atlas: "+networkd+"/15-atlas-unnamed.network did not move into place: the DHCP default of Kairos configures the NICs no role names") {
		t.Errorf("%t %v %q", ok, err, stderr)
	}
}

// The installer's cloud-configs (9<index>_custom.yaml, zero-padded to the widest index) move into
// 95_userdata in their order, the first as userdata.yaml; none fails the stage, unless a run
// before moved them (a second run, as a netboot's install makes, finds them in place).
func TestAfterInstallMoveTakesTheInstallersCloudConfigs(t *testing.T) {
	t.Parallel()
	if strings.Count(afterInstallMove, "/oem/") != 5 {
		t.Fatalf("afterInstallMove names /oem/ otherwise than this test replaces: %s", afterInstallMove)
	}
	for _, c := range []struct {
		have, want []string
		first      string
		fails      bool
	}{
		{have: []string{"90_custom.yaml"}, want: []string{"userdata.yaml"}, first: "90_custom.yaml"},
		{have: []string{"99_custom.yaml", "91_custom.yaml", "90_custom.yaml"}, want: []string{"91_custom.yaml", "99_custom.yaml", "userdata.yaml"}, first: "90_custom.yaml"},
		{have: []string{"910_custom.yaml", "900_custom.yaml", "901_custom.yaml"}, want: []string{"901_custom.yaml", "910_custom.yaml", "userdata.yaml"}, first: "900_custom.yaml"},
		{have: []string{"9x_custom.yaml", "90_custom.yaml"}, want: []string{"userdata.yaml"}, first: "90_custom.yaml"},
		{have: []string{"9x_custom.yaml"}, fails: true},
		{fails: true},
		{have: []string{"95_userdata/userdata.yaml"}, want: []string{"userdata.yaml"}, first: "95_userdata/userdata.yaml"},
	} {
		oem := t.TempDir()
		for _, f := range c.have {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(oem, f)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(oem, f), []byte(f), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out, err := exec.Command("sh", "-c", strings.ReplaceAll(afterInstallMove, "/oem/", oem+"/")).CombinedOutput()
		if (err != nil) != c.fails {
			t.Errorf("%v: %v: %s", c.have, err, out)
			continue
		}
		entries, _ := os.ReadDir(filepath.Join(oem, "95_userdata"))
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%v: 95_userdata holds %v, not %v", c.have, got, c.want)
		}
		if raw, _ := os.ReadFile(filepath.Join(oem, "95_userdata", "userdata.yaml")); !c.fails && string(raw) != c.first {
			t.Errorf("%v: userdata.yaml is %q, not %s", c.have, raw, c.first)
		}
	}
}

// The default SSH key: id_ecdsa.pub only when it is P-384 (a P-256 one passed over, named with the
// command that makes a P-384 key), else id_ed25519.pub, else id_rsa.pub; none in an empty home.
func TestTheDefaultSSHKeyIsAP384OneFirst(t *testing.T) {
	t.Parallel()
	const (
		p384    = "ecdsa-sha2-nistp384 " + testP384Blob + " ops\n"
		p256    = "ecdsa-sha2-nistp256 " + testP256Blob + " ops\n"
		ed25519 = "ssh-ed25519 " + testHostKeyBlob + " ops\n"
	)
	for _, c := range []struct {
		name   string
		files  map[string]string
		want   string
		passed string // what the note says, "" for none
	}{
		{"P-384 first", map[string]string{"id_ecdsa.pub": p384, "id_ed25519.pub": ed25519}, "id_ecdsa.pub", ""},
		{"P-256 passed over", map[string]string{"id_ecdsa.pub": p256, "id_ed25519.pub": ed25519, "id_rsa.pub": "x"}, "id_ed25519.pub", "id_ecdsa.pub is not a P-384 key, so it is not the default SSH key: `ssh-keygen -t ecdsa -b 384` makes one"},
		{"no key in it", map[string]string{"id_ecdsa.pub": "x\n", "id_rsa.pub": "x"}, "id_rsa.pub", "id_ecdsa.pub is not the default SSH key: " + "PATH is not an SSH public key"},
		{"P-256 alone", map[string]string{"id_ecdsa.pub": p256}, "", "is not a P-384 key"},
		{"ed25519", map[string]string{"id_ed25519.pub": ed25519}, "id_ed25519.pub", ""},
		{"none", nil, "", ""},
	} {
		home := t.TempDir()
		if err := os.Mkdir(filepath.Join(home, ".ssh"), 0o700); err != nil {
			t.Fatal(err)
		}
		for n, content := range c.files {
			if err := os.WriteFile(filepath.Join(home, ".ssh", n), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		path, passed := defaultKey(home)
		want := ""
		if c.want != "" {
			want = filepath.Join(home, ".ssh", c.want)
		}
		note := strings.ReplaceAll(c.passed, "PATH", filepath.Join(home, ".ssh", "id_ecdsa.pub"))
		if path != want || (passed != "") != (c.passed != "") || !strings.Contains(passed, note) {
			t.Errorf("%s: %q %q", c.name, path, passed)
		}
	}
	if p, n := defaultKey(""); p != "" || n != "" {
		t.Errorf("no home: %q %q", p, n)
	}
}

// --stack-ipv6 sets the stack's IPv6 (the install's settings) apart from the VM link's (its
// network record): alone, the stack's only; =false with --ipv6, the link's only; unset, --ipv6's
// for both. The summary says when they differ.
func TestVMCreateStackIPv6(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name        string
		create      VMCreate
		stack, link bool
		shown       string
	}{
		// An overlay peer's IPv6 address is a host record the stack resolves.
		{"the stack's alone", VMCreate{Platform: "proxmox", StackIPv6: new(true), Hosts: []string{"peer=fd7a:115c:a1e0::5"}}, true, false, "  the stack's network: IPv6 too, the VM's link IPv4 alone (--stack-ipv6)\n"},
		{"the link's alone", VMCreate{Platform: "proxmox", IPv6: true, StackIPv6: new(false)}, false, true, "  the stack's network: IPv4 alone, the VM's link IPv6 too (--stack-ipv6=false)\n"},
		{"both", VMCreate{Platform: "proxmox", IPv6: true}, true, true, ""},
		{"both, said", VMCreate{Platform: "proxmox", IPv6: true, StackIPv6: new(true)}, true, true, ""},
		{"neither", VMCreate{Platform: "proxmox"}, false, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			v := newVMCreate(t, "qcow2")
			if err := v.create(c.create, nil); err != nil {
				t.Fatalf("%v\n%s", err, v.log)
			}
			ud, _, _ := readSeed(t, filepath.Join(v.out, "notes-seed.iso"))
			st, cc := cloudSettings(t, ud)
			if st.IPv6 != c.stack {
				t.Errorf("the install's settings: ipv6 %v, want %v", st.IPv6, c.stack)
			}
			// The link's IPv6 is its network record's, written when it has one.
			link := false
			for _, stage := range cc.Stages["boot"] {
				for _, f := range stage.Files {
					var rec NetConfig
					if strings.HasSuffix(f.Path, "/install-network.yaml") && yaml.Unmarshal([]byte(f.Content), &rec) == nil {
						link = rec.IPv6
					}
				}
			}
			if link != c.link {
				t.Errorf("the VM's link: ipv6 %v, want %v", link, c.link)
			}
			for _, line := range []string{"the stack's network: IPv6 too", "the stack's network: IPv4 alone"} {
				if strings.Contains(v.log.String(), line) != (c.shown != "" && strings.Contains(c.shown, line)) {
					t.Errorf("summary (want %q):\n%s", c.shown, v.log)
				}
			}
		})
	}
}
