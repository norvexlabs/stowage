package kairos

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/norvexlabs/stowage/internal/testutil"
	"hash/crc32"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/google/go-containerregistry/pkg/authn"

	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tune"
)

var params = Params{Name: "notes", Ctl: "notes-stow", Base: "ubuntu:26.04@sha256:" + strings.Repeat("a", 64),
	KairosInit: "quay.io/kairos/kairos-init:v4.9.3@sha256:" + strings.Repeat("b", 64), OSVersion: "1.2.0-r2"}

func TestDockerfileRendersTheParams(t *testing.T) {
	t.Parallel()
	df, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	s := string(df)
	for _, want := range []string{"FROM " + params.KairosInit + " AS kairos-init", "FROM " + params.Base + " AS image\n",
		"-s install -v 0.0.0\n", "-s init --skip-check --skip-step cisHardening,kairosRelease -v 0.0.0;", `-v "1.2.0-r2"; \`, "RUN rm -rf /usr/bin/pebble /var/lib/pebble \\\n", "nftables open-vm-tools qemu-guest-agent tzdata", "apt-cache show tzdata-legacy", "/usr/share/notes-preload/", "/etc/notes/os-version",
		"notes-preload.service", "chmod 0440 /etc/sudoers.d/10-notes", "notes-health.service", "notes-network.service", "notes-tune.service", "notes-tune-online.service", "notes-route6.service", "notes-tables.service", "notes-ssh.service", "ethtool",
		"mv /usr/share/notes/08_grub.yaml \"$f\"", "sha256sum -c -", "shapes.kairos.kairos_init: its", "grep -qx 'AllowTcpForwarding no' /etc/ssh/sshd_config.d/05-kairos-hardening.conf",
		"mv /etc/ssh/sshd_config.d/05-kairos-hardening.conf /usr/lib/notes/sshd_config.d/",
		"printf 'Include /usr/lib/notes/sshd_config.d/*.conf\\n' > /etc/ssh/sshd_config.d/00-notes-hardening.conf",
		"! test -e /etc/modprobe.d/cis-blocklist.conf", "umask[[:space:]]+0*27([^0-7]|$)' /etc/profile /etc/profile.d", "UMASK[[:space:]]+0*27", "sed -i '/^        net\\.core\\.rmem_max: 7500000$/d'",
		`|| fail "sshd's effective setting is`, "command -v grub2-editenv >/dev/null ||"} {
		if !strings.Contains(s, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	if strings.Contains(s, "{{") {
		t.Error("Dockerfile has an unrendered action")
	}
}

// Every value the build asserts of sshd -T is the one sshd reads from the image's drop-ins and
// kairos-init's: sshd keeps a keyword's first value, reading /etc/ssh/sshd_config.d by name, whose
// first file includes the image's /usr directory (its files by name, kairos-init's moved there).
func TestTheImagesSSHSettingsHoldOverKairosInits(t *testing.T) {
	t.Parallel()
	for _, ex := range []string{"minimal", "full"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "examples", ex, "stowage.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), "kairos_init: quay.io/kairos/kairos-init:"+KairosInitRelease+"@") {
			t.Errorf("examples/%s pins another kairos-init than %s", ex, KairosInitRelease)
		}
	}
	kairosInit, err := os.ReadFile("testdata/kairos-init-" + KairosInitRelease + "-sshd.conf")
	if err != nil {
		t.Fatalf("%v: put kairos-init %s's SSH drop-in there, as it writes it", err, KairosInitRelease)
	}
	ctx := t.TempDir()
	if err := WriteContext(ctx, params); err != nil {
		t.Fatal(err)
	}
	dir := func(d string, more map[string][]byte) map[string][]byte {
		out := maps.Clone(more)
		entries, err := os.ReadDir(filepath.Join(ctx, "files", d))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			raw, err := os.ReadFile(filepath.Join(ctx, "files", d, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			out[e.Name()] = raw
		}
		return out
	}
	usr := dir("usr/lib/notes/sshd_config.d", map[string][]byte{"05-kairos-hardening.conf": kairosInit})
	include := "Include /usr/lib/notes/sshd_config.d/*.conf"
	etc := map[string][]byte{"00-notes-hardening.conf": []byte(include + "\n")}
	df, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(df), "printf '"+include+"\\n' > /etc/ssh/sshd_config.d/00-notes-hardening.conf") {
		t.Fatal("the image no longer includes its /usr drop-ins first: this test reads them in an order sshd does not")
	}
	// The host keys' list, read last: after the seed's one-time key's drop-in (01-), which names
	// that key first so sshd serves it while it is there.
	if !strings.Contains(string(df), "printf 'Include /run/notes-sshd-hostkeys.conf\\n' > /etc/ssh/sshd_config.d/90-notes-hostkeys.conf") {
		t.Error("the image does not include the host keys' list after the seed's drop-in")
	}
	effective := map[string]string{}
	var read func(map[string][]byte)
	read = func(d map[string][]byte) {
		for _, name := range slices.Sorted(maps.Keys(d)) {
			for line := range strings.Lines(string(d[name])) {
				f := strings.Fields(line)
				switch {
				case len(f) == 0 || strings.HasPrefix(f[0], "#"):
				case strings.EqualFold(f[0], "Include"):
					read(usr)
				default:
					if kw := strings.ToLower(f[0]); effective[kw] == "" {
						effective[kw] = strings.ToLower(strings.Join(f[1:], " "))
					}
				}
			}
		}
	}
	read(etc)
	m := regexp.MustCompile(`for s in ((?:'[^']+'\s*)+);`).FindSubmatch(df)
	if m == nil {
		t.Fatal("the build's sshd -T loop (for s in '<keyword> <value>' …;) is not found")
	}
	asserted := regexp.MustCompile(`'([^']+)'`).FindAllSubmatch(m[1], -1)
	if !slices.ContainsFunc(asserted, func(a [][]byte) bool { return string(a[1]) == "permitrootlogin no" }) {
		t.Error("the build no longer asserts sshd refuses root's login")
	}
	for _, a := range asserted {
		kw, want, _ := strings.Cut(string(a[1]), " ")
		if got := effective[kw]; got != want {
			t.Errorf("the build asserts sshd's %s is %q, the drop-ins give %q", kw, want, got)
		}
	}
	// The build's check that sshd offers P-384 host keys and key exchange, run by a shell: it takes
	// the drop-ins' values and refuses a list without them.
	loop := regexp.MustCompile(`(?s)    for a in 'hostkeyalgorithms .*?done;`).Find(df)
	if loop == nil {
		t.Fatal("the build no longer asserts sshd offers P-384 host keys and key exchange")
	}
	check := func(hostKeys, kex string) string {
		k := t.TempDir()
		if err := os.WriteFile(filepath.Join(k, "effective"), []byte("hostkeyalgorithms "+hostKeys+"\nkexalgorithms "+kex+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", "-c", `fail() { echo "$*"; exit 1; }; k=`+k+"; "+string(loop)+" echo ok").CombinedOutput()
		if err != nil && !strings.Contains(string(out), "sshd does not offer") {
			t.Fatalf("%q %v", out, err)
		}
		return strings.TrimSpace(string(out))
	}
	if out := check(effective["hostkeyalgorithms"], effective["kexalgorithms"]); out != "ok" {
		t.Errorf("the build's check refuses the drop-ins' values: %s", out)
	}
	const hk, kx = "ssh-ed25519,ecdsa-sha2-nistp384,rsa-sha2-512", "mlkem768x25519-sha256,ecdh-sha2-nistp384"
	for _, c := range []struct{ hostKeys, kex, want string }{
		{"ecdsa-sha2-nistp384", "ecdh-sha2-nistp384", "ok"},
		{hk, kx, "ok"},
		{"ssh-ed25519,ecdsa-sha2-nistp256", kx, "sshd does not offer ecdsa-sha2-nistp384, which a CNSA client needs: its effective setting is 'hostkeyalgorithms ssh-ed25519,ecdsa-sha2-nistp256'"},
		{"ecdsa-sha2-nistp384-cert-v01@openssh.com", kx, "sshd does not offer ecdsa-sha2-nistp384"},
		{"xecdsa-sha2-nistp384", kx, "sshd does not offer ecdsa-sha2-nistp384"},
		{hk, "mlkem768x25519-sha256,ecdh-sha2-nistp256", "sshd does not offer ecdh-sha2-nistp384, which a CNSA client needs: its effective setting is 'kexalgorithms mlkem768x25519-sha256,ecdh-sha2-nistp256'"},
	} {
		if out := check(c.hostKeys, c.kex); !strings.HasPrefix(out, c.want) {
			t.Errorf("%s / %s: %s", c.hostKeys, c.kex, out)
		}
	}
}

func TestWriteContextNamesEveryFileAfterTheProject(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := WriteContext(dir, params); err != nil {
		t.Fatal(err)
	}
	var got []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		got = append(got, filepath.ToSlash(rel))
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(rel, placeholder) || strings.Contains(string(raw), "{{") {
			t.Errorf("%s is not rendered", rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		exec := strings.HasPrefix(rel, filepath.Join("files", "usr", "sbin"))
		if exec != (info.Mode().Perm() == 0o755) {
			t.Errorf("%s: mode %v", rel, info.Mode())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"files/usr/sbin/notes-preload", "files/usr/lib/systemd/system/notes-preload.service",
		"files/usr/lib/systemd/system/notes-expand.service", "files/system/oem/01_notes_expand.yaml", "files/etc/sudoers.d/10-notes"} {
		if !slices.Contains(got, want) {
			t.Errorf("context lacks %s (has %v)", want, got)
		}
	}
	// The first boot's reset: in the network stage (where auroraboot's /oem/01_reset.yaml runs it,
	// after this directory's), on that file's first boot alone, udev's queue drained between the
	// trigger and the reset, its output kept; its success recorded by the after-reset stage; a
	// reset from the command line (kairos-reset.service) waits for udev's queue too.
	raw, err := os.ReadFile(filepath.Join(dir, "files/system/oem/52_notes_reset_settle.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	type step struct {
		If       string   `yaml:"if"`
		Commands []string `yaml:"commands"`
		Files    []struct {
			Path, Content string
		} `yaml:"files"`
	}
	var reset struct {
		Stages map[string][]step `yaml:"stages"`
	}
	if err := yaml.Unmarshal(raw, &reset); err != nil {
		t.Fatalf("52_notes_reset_settle.yaml: %v", err)
	}
	one := func(stage string) step {
		if len(reset.Stages[stage]) != 1 {
			t.Fatalf("52_notes_reset_settle.yaml: stage %s: %+v", stage, reset.Stages)
		}
		return reset.Stages[stage][0]
	}
	if len(reset.Stages) != 3 {
		t.Errorf("52_notes_reset_settle.yaml: stages %+v", reset.Stages)
	}
	ns := one("network")
	if ns.If != "[ -f /run/cos/recovery_mode ] && [ ! -f /oem/.autoreset.skip ] && [ -f /oem/01_reset.yaml ]" || len(ns.Commands) != 1 {
		t.Errorf("the reset step: %+v", ns)
	} else {
		cmd := ns.Commands[0]
		at := func(s string) int {
			i := strings.Index(cmd, s)
			if i < 0 {
				t.Errorf("the reset step lacks %q:\n%s", s, cmd)
			}
			return i
		}
		order := []string{"udevadm trigger\n", "udevadm settle --timeout=120", "> /run/notes-first-reset\n", "log=/oem/.notes-first-reset.log\n", "(umask 077 && : > \"$log\") 2>/dev/null || log=/dev/null\n", "echo \"$settled; the reset runs\" >> \"$log\"\n",
			"kairos-agent --debug reset --unattended --reboot >> \"$log\" 2>&1\n", "rm -f /run/notes-first-reset\n", "[ \"$rc\" -eq 0 ] && exit 0\n", "[ -e \"$log\" ] && echo \"the reset failed (exit status $rc)\" >> \"$log\"\n", "exit 1\n"}
		if strings.HasPrefix(cmd, "umask") || strings.Contains(cmd, "\numask") {
			t.Errorf("the reset step sets its umask for the reset itself:\n%s", cmd)
		}
		for i := 1; i < len(order); i++ {
			if at(order[i-1]) >= at(order[i]) {
				t.Errorf("the reset step runs %q before %q:\n%s", order[i], order[i-1], cmd)
			}
		}
	}
	if ar := reset.Stages["after-reset"]; len(ar) != 2 || ar[0].If != "[ -f /run/notes-first-reset ]" || !slices.Equal(ar[0].Commands, []string{"cp /run/notes-first-reset /oem/.notes-first-reset"}) ||
		ar[1].If != "" || !slices.Equal(ar[1].Commands, []string{"rm -f /oem/.notes-first-reset.log"}) {
		t.Errorf("the after-reset steps: %+v", ar)
	}
	if ir := one("initramfs"); len(ir.Files) != 1 || ir.Files[0].Path != "/etc/systemd/system/kairos-reset.service.d/10-udev-settle.conf" ||
		!strings.Contains(ir.Files[0].Content, "ExecStartPre=-/usr/bin/udevadm settle --timeout=120\n") {
		t.Errorf("kairos-reset.service's settle: %+v", ir)
	}
	// The first boot's layout runs with udev's watch off on the disk holding COS_RECOVERY: a rule
	// of /run, applied by a change event, before /oem/01_reset.yaml's layout step (rootfs.before,
	// on that file's first boot alone); removed in rootfs.after; its record kept by the reset's.
	raw, err = os.ReadFile(filepath.Join(dir, "files/system/oem/51_notes_layout_nowatch.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var layout struct {
		Stages map[string][]step `yaml:"stages"`
	}
	if err := yaml.Unmarshal(raw, &layout); err != nil {
		t.Fatalf("51_notes_layout_nowatch.yaml: %v", err)
	}
	if lb, la := layout.Stages["rootfs.before"], layout.Stages["rootfs.after"]; len(layout.Stages) != 2 || len(lb) != 1 || len(la) != 1 ||
		lb[0].If != "[ -f /oem/01_reset.yaml ]" || len(lb[0].Commands) != 1 || la[0].If != "[ -f /run/notes-first-layout-disk ]" || len(la[0].Commands) != 1 {
		t.Errorf("51_notes_layout_nowatch.yaml: stages %+v", layout.Stages)
	} else {
		inOrder := func(what, cmd string, order []string) {
			from := 0
			for _, s := range order {
				i := strings.Index(cmd[from:], s)
				if i < 0 {
					t.Errorf("%s: %q missing or out of order:\n%s", what, s, cmd)
					return
				}
				from += i + len(s)
			}
		}
		// "watch off" is recorded only on the branch where every command turning it off succeeded.
		inOrder("the layout's watch off", lb[0].Commands[0], []string{"record=/run/notes-first-layout\n", "rule=/run/udev/rules.d/99-notes-first-layout.rules\n",
			"readlink -f /dev/disk/by-label/COS_RECOVERY", "blkid -L COS_RECOVERY",
			"if [ -z \"$part\" ]; then\n  echo \"udev's watch left on: no device holds COS_RECOVERY\" > \"$record\"\n  exit 0\nfi\n",
			`[ -e "/sys/class/block/${part##*/}/partition" ] && disk=$(readlink -f "/sys/class/block/${part##*/}/.." 2>/dev/null)`,
			`[ -e "/sys/class/block/$disk/partition" ]`, "is no partition of a disk with a node /dev/${disk:-?}\" > \"$record\"\n  exit 0\n",
			`echo "$disk" > /run/notes-first-layout-disk`, "if ! { mkdir -p /run/udev/rules.d &&\n",
			`KERNEL==\"$disk\", OPTIONS+=\"nowatch\"" > "$rule"; }; then`, "its rule could not be written",
			"elif ! udevadm control --reload; then\n", "udev did not reload its rules",
			"elif ! udevadm trigger --action=change \"/dev/$disk\"; then\n", "its change event could not be sent",
			"elif ! udevadm settle --timeout=60; then\n", "still busy after 60 s",
			"else\n  echo \"udev's watch off on /dev/$disk while the layout ran\" > \"$record\"\nfi\n"})
		if strings.Count(lb[0].Commands[0], "watch off") != 1 {
			t.Errorf("the layout's watch off is recorded on more than one branch:\n%s", lb[0].Commands[0])
		}
		inOrder("the layout's watch back on", la[0].Commands[0], []string{"disk=$(cat /run/notes-first-layout-disk)\n",
			"rm -f /run/udev/rules.d/99-notes-first-layout.rules /run/notes-first-layout-disk\n",
			"if ! udevadm control --reload; then\n", "udev did not reload its rules\" >> /run/notes-first-layout\n",
			"elif ! udevadm trigger --action=change \"/dev/$disk\"; then\n", "its change event could not be sent\" >> /run/notes-first-layout\n",
			"fi\nudevadm settle"})
		inOrder("the reset's record", reset.Stages["network"][0].Commands[0], []string{"> /run/notes-first-reset\n",
			"layout=$(cat /run/notes-first-layout 2>/dev/null)\n", `[ -n "$layout" ] || layout="no layout step's record on this boot"`,
			`echo "$layout" >> /run/notes-first-reset`, `echo "$layout" >> "$log"`, `echo "$settled; the reset runs" >> "$log"`})
	}
	unit, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-expand.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "run-stage notes.expand") {
		t.Errorf("expand unit = %s", unit)
	}
	gate, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-health.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(gate), "ExecStart=/usr/sbin/notes-stow health-gate") || !strings.Contains(string(gate), "After=notes.service") {
		t.Errorf("health unit = %s", gate)
	}
	// The network override is rendered before networkd starts.
	nw, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-network.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=/usr/sbin/notes-stow network-boot\n", "Before=network-pre.target systemd-networkd.service\n", "DefaultDependencies=no\n"} {
		if !strings.Contains(string(nw), want) {
			t.Errorf("network unit lacks %q:\n%s", want, nw)
		}
	}
	// The tuning runs before the network and Docker, after the kernel's own settings.
	tu, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-tune.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=/usr/sbin/notes-stow tune-boot\n", "Before=network-pre.target systemd-networkd.service docker.service\n", "systemd-sysctl.service", "DefaultDependencies=no\n"} {
		if !strings.Contains(string(tu), want) {
			t.Errorf("tune unit lacks %q:\n%s", want, tu)
		}
	}
	// Again once the network is up (its MTU), before Docker reads its file.
	tuo, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-tune-online.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=/usr/sbin/notes-stow tune-boot\n", "After=network-online.target notes-tune.service\n", "Before=docker.service\n"} {
		if !strings.Contains(string(tuo), want) {
			t.Errorf("tune-online unit lacks %q:\n%s", want, tuo)
		}
	}
	// The IPv6 default route waited for, once the network is up, before Docker starts.
	r6, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-route6.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=/usr/sbin/notes-stow route6-boot\n", "After=network-online.target cos-setup-boot.service\n", "Before=docker.service\n", "ConditionPathExists=!/run/cos/live_mode\n", "WantedBy=multi-user.target\n"} {
		if !strings.Contains(string(r6), want) {
			t.Errorf("route6 unit lacks %q:\n%s", want, r6)
		}
	}
	// The host daemon after the cloud-config's boot stage, whose load of the firewall takes no lock.
	hd, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-hostd.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hd), "After=docker.service cos-setup-boot.service\n") {
		t.Errorf("hostd unit not after the boot stage:\n%s", hd)
	}
	// SSH's recorded sources after the cloud-config's boot stage, which writes the seed's.
	sh, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-ssh.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=/usr/sbin/notes-stow ssh-boot\n", "After=nftables.service cos-setup-boot.service\n", "Before=notes-hostd.service\n", "ConditionPathExists=!/run/cos/live_mode\n", "ConditionPathExists=/usr/local/notes/ssh-allow.yaml\n", "Type=oneshot\n", "WantedBy=multi-user.target\n"} {
		if !strings.Contains(string(sh), want) {
			t.Errorf("ssh unit lacks %q:\n%s", want, sh)
		}
	}
	// The services' tables before Docker restores their containers, once the network is up.
	tb, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-tables.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"ExecStart=/usr/sbin/notes-stow tables-boot\n", "After=network-online.target nftables.service notes-tune-online.service\n", "Before=docker.service\n", "ConditionPathExists=!/run/cos/live_mode\n"} {
		if !strings.Contains(string(tb), want) {
			t.Errorf("tables unit lacks %q:\n%s", want, tb)
		}
	}
	// Azure's virtual function stays networkd's to leave alone, on Hyper-V alone.
	vf, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/network/00-notes-sriov.network"))
	if err != nil || !strings.Contains(string(vf), "Virtualization=microsoft\nDriver=mlx4_en mlx4_core mlx5_core mana\n") || !strings.Contains(string(vf), "Unmanaged=yes") {
		t.Errorf("the VF's network file: %v\n%s", err, vf)
	}
	// Docker's journald limit, from /usr/lib: tune writes the same on a Docker host.
	if jl, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/docker.service.d/20-notes-journal.conf")); err != nil || !strings.HasSuffix(string(jl), "\n"+tune.JournalLimit) {
		t.Errorf("docker's journal drop-in: %v\n%s", err, jl)
	}
	// The scheduled backup: the host daemon runs it, when one is configured.
	for unit, wants := range map[string][]string{
		"notes-backup.service": {"ExecStart=/usr/sbin/notes-stow backup run --if-configured\n", "Type=oneshot\n",
			"\nStartLimitIntervalSec=3h\nStartLimitBurst=6\n\n[Service]\n", "\nRestart=on-failure\nRestartSec=15min\n"},
		"notes-backup.timer": {"OnCalendar=*-*-* 03:00:00 UTC\n", "Persistent=true\n", "RandomizedDelaySec=15min\n"},
	} {
		raw, err := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system", unit))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(raw), want) {
				t.Errorf("%s lacks %q:\n%s", unit, want, raw)
			}
		}
	}
	// The host daemon starts the timer: nothing enables it.
	if df, _ := Dockerfile(params); strings.Contains(string(df), "notes-backup") {
		t.Error("the bundle enables the backup timer")
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "files/usr/lib/systemd/system/notes-backup.timer")); strings.Contains(string(raw), "[Install]") {
		t.Error("the backup timer has an [Install] section")
	}
	// Kairos's boot assessment with every step but the one that marks each boot good at once.
	grub, err := os.ReadFile(filepath.Join(dir, "files/usr/share/notes/08_grub.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Create upgrade failure sentinel", "enable_boot_assessment=yes", `set default="fallback"`,
		"save_env -f \"(${boot_assessment_blk})${boot_assessment}\" boot_assessment_tentative", "notes-stow health-gate", `if [ -z "${selected_entry}" -o "${selected_entry}" = "cos" ]; then`,
		"grub_boot_assessment\"\n        owner: 0\n        group: 0\n        permissions: 0600", "/tmp/mnt/STATE/boot_assessment set boot_assessment_tentative=\n"} {
		if !strings.Contains(string(grub), want) {
			t.Errorf("08_grub.yaml lacks %q", want)
		}
	}
	if strings.Contains(string(grub), "Remove GRUB sentinels") || strings.Contains(string(grub), "cos-state/boot_assessment set") {
		t.Error("08_grub.yaml still marks every boot good")
	}
	if st, err := os.Stat(filepath.Join(dir, PreloadDir)); err != nil || !st.IsDir() {
		t.Errorf("no preload directory: %v", err)
	}
}

func TestRecipesFollowTheirSources(t *testing.T) {
	b, d := BundleRecipe(), DiskRecipe()
	for _, c := range []struct {
		name string
		v    *string
		os   bool
	}{{"Dockerfile", &dockerfile, true}, {"disktools", &disktools, false}, {"ovf", &ovf, false}} {
		saved := *c.v
		*c.v += "\n# changed"
		nb, nd := BundleRecipe(), DiskRecipe()
		*c.v = saved
		if (nb != b) != c.os || (nd != d) == c.os {
			t.Errorf("%s: bundle changed %v, disks changed %v", c.name, nb != b, nd != d)
		}
	}
}

func TestDockerConfigCarriesTheAccount(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		auth authn.AuthConfig
		want map[string]string
	}{
		{authn.AuthConfig{Username: "pub", Password: "s3cret"}, map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte("pub:s3cret"))}},
		{authn.AuthConfig{Auth: "abc"}, map[string]string{"auth": "abc"}},
		{authn.AuthConfig{IdentityToken: "tok", RegistryToken: "reg"}, map[string]string{"identitytoken": "tok", "registrytoken": "reg"}},
		{authn.AuthConfig{}, nil},
	} {
		p := filepath.Join(t.TempDir(), "config.json")
		if err := writeDockerConfig(p, "registry.example.org", c.auth); err != nil {
			t.Fatal(err)
		}
		if st, _ := os.Stat(p); st.Mode().Perm() != 0o600 {
			t.Errorf("mode %v", st.Mode())
		}
		raw, _ := os.ReadFile(p)
		var got struct {
			Auths map[string]map[string]string `json:"auths"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if !maps.Equal(got.Auths["registry.example.org"], c.want) || (c.want == nil && len(got.Auths) != 0) {
			t.Errorf("%+v: config = %s", c.auth, raw)
		}
	}
}

func TestOVAIsTheDescriptorThenTheDisk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vmdk := filepath.Join(dir, "notes-1.0.0-disk1.vmdk")
	if err := os.WriteFile(vmdk, []byte("disk bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	ova := filepath.Join(dir, "notes-1.0.0.ova")
	if err := writeOVA(ova, "notes-1.0.0", vmdk, OVADiskBytes); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(ova)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(f)
	var names []string
	var desc, disk []byte
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		b, _ := io.ReadAll(tr)
		if len(names) == 1 {
			desc = b
		} else {
			disk = b
		}
	}
	if !slices.Equal(names, []string{"notes-1.0.0.ovf", "notes-1.0.0-disk1.vmdk"}) {
		t.Fatalf("entries = %v", names)
	}
	for _, want := range []string{`ovf:href="notes-1.0.0-disk1.vmdk"`, `ovf:size="10"`, `ovf:capacity="68719476736"`, "<Name>notes-1.0.0</Name>", `vmw:value="efi"`} {
		if !strings.Contains(string(desc), want) {
			t.Errorf("descriptor lacks %s", want)
		}
	}
	if string(disk) != "disk bytes" {
		t.Errorf("disk = %q", disk)
	}
	if err := writeOVA(ova, "notes-1.0.0", vmdk, OVADiskBytes); err == nil {
		t.Error("an existing OVA was overwritten")
	}
}

// fakeDocker is a docker CLI that plays auroraboot (writing the disk its flag names into the
// state volume, or nothing when NO_DISK names the flag) and runs the disk scripts with a fake
// qemu-img that writes its last argument; a run is a create, which does the work and prints its
// id, then a start, which hangs on the auroraboot container under FAKE_HANG. Every call is logged.
const fakeDocker = `#!/bin/sh
echo "$*" >> "$FAKE_LOG"
loopid=1111111111111111111111111111111111111111111111111111111111111111
case "$*" in
"create --name stowage-disks-loop "*)
	if [ -n "$FAKE_BUSY" ] && [ ! -e "$FAKE_BUSY" ]; then
		echo 'Error response from daemon: Conflict. The container name "/stowage-disks-loop" is already in use by container "0123". You have to remove (or rename) that container to be able to reuse that name.' >&2
		exit 125
	fi
	echo "$loopid" > "$FAKE_LOG.run" ;;
"start --attach $loopid")
	[ -z "$FAKE_HANG" ] || exec sleep 30
	exit 0 ;;
"start --attach "*) exit 0 ;;
"container inspect --format {{.Id}} {{.State.Status}} stowage-disks-loop")
	h=holder1; [ -z "$FAKE_HOLDER_EACH" ] || h=holder$(date +%s%N)
	echo "$h ${FAKE_STATE:-running}"; exit 0 ;;
"rm --force "*) exit 0 ;;
esac
# A create does the run's work at once, then prints its id; the start that follows only waits.
vol() { echo "$1" | sed -n "s|.*--volume \([^ ]*\):/$2[ :].*|\1|p"; }
act() {
case "$*" in
*"--entrypoint chown"*|buildx*) ;;
*auroraboot*" build-iso "*)
	[ -z "$NO_ISO" ] || return 0
	state=$(vol "$*" state)
	name=$(echo "$*" | sed -n 's/.*--override-name \([^ ]*\) .*/\1/p')
	cp "$(vol "$*" iso-config.yaml)" "$state/$name.iso" ;;
*auroraboot*" netboot /in.iso /state kairos")
	state=$(vol "$*" state)
	grep -q . "$(vol "$*" in.iso)" || exit 1
	for f in kairos-kernel kairos-initrd kairos.squashfs; do [ "$f" = "$NO_NETBOOT" ] || echo "$f of $(head -c 40 "$(vol "$*" in.iso)")" > "$state/$f"; done ;;
*auroraboot*)
	state=$(vol "$*" state)
	for a; do last=$a; done
	case "$last" in "$NO_DISK=true") return 0 ;; esac
	case "$last" in
	disk.efi=true) echo "$*" | grep -o 'disk.state_size=[0-9]*' >> "$FAKE_LOG.state"
		raw=$FAKE_RAW; [ -z "$FAKE_RAW2" ] || [ ! -e "$state/../.second" ] || raw=$FAKE_RAW2; touch "$state/../.second"
		cp "$raw" "$state/kairos-x.raw"; [ -z "$RAW_SIZE" ] || truncate -s "$RAW_SIZE" "$state/kairos-x.raw" ;;
	esac ;;
*stowage-disktools*)
	work=$(vol "$*" work)
	for a; do last=$a; done
	(cd "$work" && PATH="$FAKE_BIN:$PATH" sh -c "$last") || exit 1 ;;
*) echo "unexpected docker $*" >&2; exit 1 ;;
esac
}
act "$@"
case "$1:$3" in
create:stowage-disks-loop) echo "$loopid" ;;
create:*) echo 2222222222222222222222222222222222222222222222222222222222222222 ;;
esac
`

// fakeQemu writes its last argument; a vpc one from a raw disk of FAKE_VHD_SIZE bytes is a fixed
// VHD of that size (its footer FAKE_VHD_FOOTER), unless BAD_VHD is set.
const fakeQemu = `#!/bin/sh
for a; do prev=$last; last=$a; done
case "$*:$BAD_VHD:$(stat -c %s "$prev" 2>/dev/null)" in
*vpc*::"$FAKE_VHD_SIZE")
	truncate -s "$FAKE_VHD_SIZE" "$last"
	cat "$FAKE_VHD_FOOTER" >> "$last" ;;
*) echo converted > "$last" ;;
esac
`

// vhdFooter is a fixed VHD's footer for a disk of size bytes, as checkVHD reads one.
func vhdFooter(size int64) []byte {
	f := make([]byte, 512)
	copy(f, "conectix")
	binary.BigEndian.PutUint64(f[40:], uint64(size))
	binary.BigEndian.PutUint64(f[48:], uint64(size))
	binary.BigEndian.PutUint32(f[60:], 2)
	var sum uint32
	for i, c := range f {
		if i < 64 || i >= 68 {
			sum += uint32(c)
		}
	}
	binary.BigEndian.PutUint32(f[64:], ^sum)
	return f
}

func fakeBuilder(t *testing.T) (*DiskBuilder, string) {
	bin := t.TempDir()
	for name, body := range map[string]string{"docker": fakeDocker, "qemu-img": fakeQemu, "sgdisk": "#!/bin/sh\n"} {
		if err := testutil.WriteExecutable(filepath.Join(bin, name), []byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	log := filepath.Join(t.TempDir(), "log")
	t.Setenv("FAKE_LOG", log)
	// A raw disk with a recovery partition of 200 MiB (sparse), and the VHD footer of its size,
	// which the disk scripts' fake qemu-img writes.
	raw := filepath.Join(t.TempDir(), "gpt.raw")
	writeGPT(t, raw, 200)
	st, err := os.Stat(raw)
	if err != nil {
		t.Fatal(err)
	}
	// The VHD script grows the raw disk to a whole MiB first.
	vhd := (st.Size() + 1<<20 - 1) &^ (1<<20 - 1)
	footer := filepath.Join(t.TempDir(), "footer")
	if err := os.WriteFile(footer, vhdFooter(vhd), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_RAW", raw)
	t.Setenv("FAKE_VHD_SIZE", strconv.FormatInt(vhd, 10))
	t.Setenv("FAKE_VHD_FOOTER", footer)
	t.Setenv("FAKE_BIN", bin)
	saved := OnDisk
	OnDisk = func(string) error { return nil }
	t.Cleanup(func() { OnDisk = saved })
	return &DiskBuilder{Docker: filepath.Join(bin, "docker"), WorkDir: t.TempDir(), Stderr: io.Discard}, log
}

// auroraboot can exit 0 without writing its disk: that is a failure, and nothing is left behind.
func TestDiskBuilderRefusesAMissingDisk(t *testing.T) {
	b, _ := fakeBuilder(t)
	t.Setenv("NO_DISK", "disk.efi")
	_, cleanup, err := b.Build(context.Background(), DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500,
		Formats: []string{"qcow2", "vhd"}, Base: "notes-1.0.0"})
	if err == nil || !strings.Contains(err.Error(), "auroraboot disk.efi: expected one *.raw file in its output, found 0") {
		t.Fatalf("Build = %v", err)
	}
	cleanup()
	if left, _ := os.ReadDir(b.WorkDir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// build-iso can exit 0 without writing its ISO: that is a failure, and nothing is left behind.
func TestDiskBuilderRefusesAMissingISO(t *testing.T) {
	b, _ := fakeBuilder(t)
	t.Setenv("NO_ISO", "1")
	_, cleanup, err := b.Build(context.Background(), DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500,
		Formats: []string{"iso"}, Base: "notes-1.0.0"})
	if err == nil || !strings.Contains(err.Error(), "auroraboot build-iso:") {
		t.Fatalf("Build = %v", err)
	}
	cleanup()
	if left, _ := os.ReadDir(b.WorkDir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// The netboot disk is a tar of the installer's kernel, initrd and root filesystem, taken out of its
// ISO in that order; the ISO is kept only when asked for. A file auroraboot does not write fails
// the build, and nothing is left behind.
func TestNetbootIsTheInstallersFiles(t *testing.T) {
	b, log := fakeBuilder(t)
	req := DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500, Base: "notes-1.0.0"}
	for _, formats := range [][]string{{"netboot"}, {"iso", "netboot"}} {
		req.Formats = formats
		made, cleanup, err := b.Build(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		if _, iso := made.Files["iso"]; iso != slices.Contains(formats, "iso") || len(made.Files) != len(formats) || made.StateMiB != StateMiB(3500) {
			t.Errorf("%v: %v state %d", formats, made.Files, made.StateMiB)
		}
		f, err := os.Open(made.Files["netboot"])
		if err != nil {
			t.Fatal(err)
		}
		tr := tar.NewReader(f)
		var names []string
		for {
			h, err := tr.Next()
			if err != nil {
				break
			}
			c, _ := io.ReadAll(tr)
			names = append(names, h.Name)
			if !strings.Contains(string(c), "of #cloud-config") || h.Mode != 0o644 || !h.ModTime.IsZero() && h.ModTime.Unix() != 0 {
				t.Errorf("%s: %q %o %v", h.Name, c, h.Mode, h.ModTime)
			}
		}
		_ = f.Close()
		if !slices.Equal(names, NetbootFiles) {
			t.Errorf("tar %v", names)
		}
		// auroraboot alone makes them: no qemu-img image is built.
		if calls, _ := os.ReadFile(log); strings.Contains(string(calls), "buildx") {
			t.Errorf("%v: the disk tools were built:\n%s", formats, calls)
		}
		cleanup()
	}
	t.Setenv("NO_NETBOOT", "kairos-initrd")
	req.Formats = []string{"netboot"}
	_, cleanup, err := b.Build(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "auroraboot netboot: kairos-initrd:") {
		t.Fatalf("Build = %v", err)
	}
	cleanup()
	if left, _ := os.ReadDir(b.WorkDir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// A VHD that Azure would not import fails the build, and nothing is left behind.
func TestDiskBuilderRefusesABadVHD(t *testing.T) {
	b, _ := fakeBuilder(t)
	t.Setenv("BAD_VHD", "1")
	_, cleanup, err := b.Build(context.Background(), DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500,
		Formats: []string{"vhd"}, Base: "notes-1.0.0"})
	if err == nil || !strings.Contains(err.Error(), "notes-1.0.0.vhd: 10 bytes, no VHD footer") {
		t.Fatalf("Build = %v", err)
	}
	cleanup()
	if left, _ := os.ReadDir(b.WorkDir); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestDiskBuilderRefusesBadRequests(t *testing.T) {
	b, _ := fakeBuilder(t)
	for _, c := range []struct {
		r    DiskRequest
		want string
	}{
		{DiskRequest{Formats: []string{"vmdk"}, Base: "notes-1.0.0"}, `unknown disk format "vmdk"`},
		{DiskRequest{Formats: []string{"raw"}, Base: "notes 1.0.0; rm -rf /"}, `disk name "notes 1.0.0; rm -rf /"`},
		{DiskRequest{Formats: []string{"raw"}, Base: "-rf"}, `disk name "-rf"`},
	} {
		if _, _, err := b.Build(context.Background(), c.r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c.r, err)
		}
	}
	OnDisk = refuseRAM
	if _, err := os.Stat("/dev/shm"); err == nil {
		b.WorkDir = "/dev/shm"
		if _, _, err := b.Build(context.Background(), DiskRequest{Formats: []string{"raw"}, Base: "n"}); err == nil || !errors.Is(err, errRAM) {
			t.Errorf("a work directory in memory: %v", err)
		}
	}
}

// The OVA's disk declares OVADiskBytes, or Kairos's partitions (the raw disk and the state) and the
// app's least space beyond them when that is more.
func TestOVANeverShrinksTheDisk(t *testing.T) {
	b, _ := fakeBuilder(t)
	t.Setenv("RAW_SIZE", fmt.Sprint(int64(OVADiskBytes)+(1<<30)))
	made, cleanup, err := b.Build(context.Background(), DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500,
		Formats: []string{"ova"}, Base: "notes-1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	raw, _ := os.ReadFile(made.Files["ova"])
	files := map[string]string{}
	tr := tar.NewReader(strings.NewReader(string(raw)))
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		c, _ := io.ReadAll(tr)
		files[h.Name] = string(c)
	}
	// The raw disk of 65 GiB, Kairos's partitions (it and the state) and the app's least beyond.
	capacity := (int64(OVADiskBytes+1<<30)>>20 + StateMiB(3500) + ovaAppMiB) << 20
	if want := fmt.Sprintf(`ovf:capacity="%d"`, capacity); !strings.Contains(files["notes-1.0.0.ovf"], want) {
		t.Errorf("descriptor lacks %s:\n%s", want, files["notes-1.0.0.ovf"])
	}
}

// A disk too large for USTAR is written with GNU's size extension.
func TestOVAOverUSTARsLimit(t *testing.T) {
	saved := ustarMax
	ustarMax = 4
	t.Cleanup(func() { ustarMax = saved })
	dir := t.TempDir()
	vmdk := filepath.Join(dir, "n-disk1.vmdk")
	if err := os.WriteFile(vmdk, []byte("disk bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeOVA(filepath.Join(dir, "n.ova"), "n", vmdk, OVADiskBytes); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(filepath.Join(dir, "n.ova"))
	defer f.Close()
	tr := tar.NewReader(f)
	formats := []tar.Format{}
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		formats = append(formats, h.Format)
	}
	if len(formats) != 2 || formats[0]&tar.FormatUSTAR == 0 || formats[1]&tar.FormatGNU == 0 {
		t.Errorf("formats = %v", formats)
	}
}

// Every format has a file extension.
func TestEveryFormatHasAnExtension(t *testing.T) {
	t.Parallel()
	for _, f := range spec.DiskFormats {
		if Ext[f] == "" {
			t.Errorf("format %s has no extension", f)
		}
	}
	if len(Ext) != len(spec.DiskFormats) {
		t.Errorf("Ext names formats spec does not: %v", Ext)
	}
}

func TestDockerHubConfigKey(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "config.json")
	if err := writeDockerConfig(p, "index.docker.io", authn.AuthConfig{Username: "u", Password: "p"}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(p)
	if !strings.Contains(string(raw), `"https://index.docker.io/v1/"`) {
		t.Errorf("config = %s", raw)
	}
}

func TestDiskRecipeCoversAuroraboot(t *testing.T) {
	d := DiskRecipe()
	saved := auroraFlags
	auroraFlags = append([]string{"another=true"}, saved...)
	t.Cleanup(func() { auroraFlags = saved })
	if DiskRecipe() == d {
		t.Error("auroraboot's flags are not in the disk recipe")
	}
}

// An empty field renders an empty path (missingkey=error sees only a missing key): refused.
func TestParamsWithoutTheInstallerAreRefused(t *testing.T) {
	p := params
	p.Ctl = ""
	if _, err := Dockerfile(p); err == nil {
		t.Fatal("Dockerfile rendered without the installer's name")
	}
	if err := WriteContext(t.TempDir(), p); err == nil {
		t.Fatal("WriteContext wrote without the installer's name")
	}
}

// The state partition holds three system images and a quarter more; first estimated from the
// bundle, an image half again its unpacked size.
func TestTheStateIsSizedFromTheImages(t *testing.T) {
	t.Parallel()
	// Images of 3700 MiB: 3 * 3700 * 5/4 + 100.
	if got := stateFor(3700); got != 13975 {
		t.Errorf("state %d", got)
	}
	// A bundle of 3500 MiB: an image estimated at 3500 * 3/2 + 200.
	if got := StateMiB(3500); got != stateFor(5450) {
		t.Errorf("first state %d", got)
	}
	if stateFor(3701) <= stateFor(3700) {
		t.Error("not monotonic")
	}
}

// The project's modules reach modprobe's and modules-load's files in the image's /usr, and the
// build checks them; without any, the build has no such step.
func TestTheProjectsModulesAreInTheBundle(t *testing.T) {
	t.Parallel()
	p := params
	p.Modules = map[string]spec.KernelModule{
		"irdma":   {Block: true, Reason: "the port's queues"},
		"tcp_bbr": {Load: true, Reason: "the service's congestion control"},
		"ice":     {Load: true, Options: map[string]string{"b": "1", "a": "x,y"}, Reason: "the NIC's settings"},
	}
	dir := t.TempDir()
	if err := WriteContext(dir, p); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join(dir, "files", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if got, want := read("usr/lib/modprobe.d/50-notes.conf"), "# notes's kernel modules (host.modules): those blocked, and their options. In the image's\n# /usr, not /etc, which Kairos keeps across upgrades and rollbacks.\n# the NIC's settings\noptions ice a=x,y b=1\n# the port's queues\nblacklist irdma\ninstall irdma /bin/false\n"; got != want {
		t.Errorf("modprobe.d:\n%s\nwant\n%s", got, want)
	}
	if got, want := read("usr/lib/modules-load.d/50-notes.conf"), "# notes's kernel modules (host.modules) loaded at boot.\n# the NIC's settings\nice\n# the service's congestion control\ntcp_bbr\n"; got != want {
		t.Errorf("modules-load.d:\n%s\nwant\n%s", got, want)
	}
	df, err := Dockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(df)
	for _, want := range []string{
		"        modinfo -k \"$v\" ice >/dev/null || {", "grep -qx a || {", "grep -qx b || {",
		"[ \"$(modinfo -k \"$v\" -F filename irdma 2>/dev/null)\" != \"(builtin)\" ]", "[ \"$(modinfo -k \"$v\" -F filename ice 2>/dev/null)\" != \"(builtin)\" ]",
		"grep -qxF 'install irdma /bin/false'", "grep -qxF 'options ice a=x,y b=1'", "cat-config modules-load.d | grep -qx 'tcp_bbr'",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	if strings.Contains(s, "modinfo -k \"$v\" irdma >/dev/null") || !strings.Contains(s, "-F filename tcp_bbr 2>/dev/null)\" != \"(builtin)\"") {
		t.Error("a blocked module need not exist; a loaded one may not be built in")
	}
	if plain, _ := Dockerfile(params); strings.Contains(string(plain), "host.modules") {
		t.Error("a bundle without modules checks them")
	}
	for _, bad := range []map[string]spec.KernelModule{
		{"a b": {Load: true, Reason: "r"}},
		{"ice": {Load: true, Reason: "two\nlines"}},
		{"ice": {Options: map[string]string{"a": "x y"}, Reason: "r"}},
		{"ice": {Options: map[string]string{"a'": "x"}, Reason: "r"}},
	} {
		p.Modules = bad
		if _, err := Dockerfile(p); err == nil {
			t.Errorf("rendered %v", bad)
		}
	}
}

// kairos-init's own check runs before its init stage, which then skips it: the build accepts the
// one finding the purge makes on purpose (mount.nfs), and fails on any other or on the check's error.
func TestTheInitStageIsCheckedFirst(t *testing.T) {
	t.Parallel()
	raw, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	from := strings.Index(s, `RUN set -e; fail() { echo "os bundle: $*" >&2; exit 1; }; \`+"\n"+`    rc=0; out="$(/kairos-init check`)
	init := `/kairos-init -s init --skip-check --skip-step cisHardening,kairosRelease -v 0.0.0;`
	to := strings.Index(s, init)
	// kairos-init's init stage runs twice: here, and in the release step alone.
	if from < 0 || to < from || strings.Count(s, init) != 1 || strings.Count(s, "/kairos-init -s init") != 2 {
		t.Fatal("kairos-init's init stage, which skips its check, does not follow the check alone")
	}
	snippet := strings.TrimPrefix(s[from:to+len(init)], "RUN ")
	snippet = strings.ReplaceAll(snippet, "\\\n", "\n")
	dir := t.TempDir()
	fake := filepath.Join(dir, "kairos-init")
	// The fake prints $OUT and exits $RC for the check, and records the init stage it is asked for.
	if err := testutil.WriteExecutable(fake, []byte("#!/bin/sh\nif [ \"$1\" = check ]; then printf '%b' \"$OUT\"; exit \"$RC\"; fi\necho \"$*\" > \"$INIT\"\n")); err != nil {
		t.Fatal(err)
	}
	snippet = strings.ReplaceAll(snippet, "/kairos-init", fake)
	nfs := "  fail  mount.nfs is missing (NFS)\\n"
	for _, c := range []struct {
		name, out, rc string
		ok            bool
	}{
		{"clean", "  ok    systemd\\n", "0", true},
		{"nfs alone", "  ok    systemd\\n" + nfs, "1", true},
		{"nfs and another", nfs + "  fail  grub is missing\\n", "1", false},
		{"another alone", "  fail  grub is missing\\n", "1", false},
		{"exit 1 without a finding", "  ok    systemd\\n", "1", false},
		{"nfs, exit 2", nfs, "2", false},
		{"a finding, exit 0", nfs, "0", false},
	} {
		marker := filepath.Join(dir, strings.ReplaceAll(c.name, " ", "-"))
		cmd := exec.Command("sh", "-c", snippet)
		cmd.Env = append(os.Environ(), "OUT="+c.out, "RC="+c.rc, "INIT="+marker)
		out, err := cmd.CombinedOutput()
		_, ran := os.Stat(marker)
		switch {
		case c.ok && (err != nil || ran != nil):
			t.Errorf("%s: refused (%v): %s", c.name, err, out)
		case !c.ok && (err == nil || ran == nil):
			t.Errorf("%s: the init stage ran", c.name)
		case !c.ok && !strings.Contains(string(out), "os bundle: shapes.kairos.kairos_init: its check refuses this system (exit "+c.rc+")") ||
			!c.ok && !strings.Contains(string(out), ": use kairos-init v4.9.3"):
			t.Errorf("%s: the refusal does not name the key and its fix: %s", c.name, out)
		}
	}
}

// Two releases of one project render the same recipe up to its tail, the steps after the last
// check: kairos-init's init stage (its initrd) and every step before it are the same from one
// release to the next, so STOWAGE_RECIPE_CACHE=day serves them from the build cache. The tail
// writes the version, then copies the release's images and the installer.
func TestAReleaseChangesTheRecipesTailAlone(t *testing.T) {
	t.Parallel()
	a, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	next := params
	next.OSVersion = "1.3.0"
	b, err := Dockerfile(next)
	if err != nil {
		t.Fatal(err)
	}
	s := string(a)
	diff := 0
	for diff < min(len(a), len(b)) && a[diff] == b[diff] {
		diff++
	}
	release := strings.Index(s, "\nRUN set -e; fail() { echo \"shapes.kairos.kairos_init: $*: use kairos-init v4.9.3\" >&2; exit 1; }; \\\n    r=/etc/kairos/kairos-init-init-stage.yaml;")
	last := strings.Index(s, "\nRUN set -e; command -v grub2-editenv")
	if release < 0 || last < 0 || last > release {
		t.Fatal("the recipe has no release step after its last check")
	}
	// The header comment names the project, not the version.
	if diff < release {
		t.Errorf("two releases' recipes differ before the release step, at %q", s[max(diff-80, 0):diff+20])
	}
	preload, ctl := strings.Index(s, "COPY preload/ /usr/share/notes-preload/"), strings.Index(s, "COPY --chmod=0755 ctl/notes-stow /usr/sbin/notes-stow")
	if preload < release || ctl < release || strings.Count(s, "COPY preload/") != 1 || strings.Count(s, "ctl/notes-stow") != 1 {
		t.Error("the release's images or the installer are copied before the release step")
	}
	// The build context the steps before it copy (files/) is the same too.
	ctx := func(p Params) map[string]string {
		dir := t.TempDir()
		if err := WriteContext(dir, p); err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(path)
			out[strings.TrimPrefix(path, dir)] = string(raw)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if one, two := ctx(params), ctx(next); !maps.Equal(one, two) || len(one) == 0 {
		t.Error("two releases write different build contexts: a file renders the version")
	}
}

// The release step writes the version with kairos-init's kairosRelease step alone (in kairos-init's
// own semver form), keeps the init stage's record of its stages under its own name, and fails, naming
// kairos_init, when the init stage wrote kairos-release or no record, when the run resolves another
// stage, or when it writes no version.
func TestTheReleaseStepWritesTheVersion(t *testing.T) {
	t.Parallel()
	calver := params
	calver.OSVersion = "2026.01.3"
	raw, err := Dockerfile(calver)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	from := strings.Index(s, "RUN set -e; fail() { echo \"shapes.kairos.kairos_init: $*: use kairos-init v4.9.3\" >&2; exit 1; }; \\\n    r=/etc/kairos/kairos-init-init-stage.yaml;")
	end := strings.Index(s[max(from, 0):], "\n\n")
	if from < 0 || end < 0 {
		t.Fatal("no release step")
	}
	snippet := strings.ReplaceAll(strings.TrimPrefix(s[from:from+end], "RUN "), "\\\n", " ")
	release := "  init:\n    - name: Write kairos-release\n      environment:\n        KAIROS_VERSION: v2026.1.3\n"
	ok := `KAIROS_VERSION="v2026.1.3"`
	for _, c := range []struct {
		name, written, record, refusal string
		noInitRecord, noRecord, early  bool
	}{
		{name: "kairos-init's semver", written: ok, record: release},
		{name: "a pre-release of it", written: `KAIROS_VERSION="v2026.1.3-rc.1"`, record: release},
		{name: "no version", written: `KAIROS_RELEASE="v2026.1.3"`, record: release, refusal: "its kairosRelease step wrote no KAIROS_VERSION in "},
		{name: "the placeholder", written: `KAIROS_VERSION="v0.0.0"`, record: release, refusal: "its kairosRelease step wrote KAIROS_VERSION v0.0.0 in "},
		{name: "another version", written: `KAIROS_VERSION="v2026.1.30"`, record: release, refusal: "its kairosRelease step wrote KAIROS_VERSION v2026.1.30 in "},
		{name: "another step", written: ok, record: release + "    - commands:\n        - depmod -a\n      name: Run depmod\n", refusal: "the run writing the version resolved more than its kairosRelease step: 2 steps (Write kairos-release,Run depmod)"},
		{name: "an unnamed step", written: ok, record: release + "    - commands:\n        - depmod -a\n", refusal: "the run writing the version resolved more than its kairosRelease step: 2 steps (Write kairos-release)"},
		{name: "another step alone", written: ok, record: "  init:\n    - name: Run depmod\n", refusal: "the run writing the version resolved more than its kairosRelease step: 1 steps (Run depmod)"},
		{name: "no step", written: ok, record: "  init: []\n", refusal: "the run writing the version resolved no step"},
		{name: "no record of the run", written: ok, noRecord: true, refusal: "the run writing the version wrote no record ("},
		{name: "no init record", written: ok, record: release, noInitRecord: true, refusal: "its init stage wrote no "},
		{name: "written by the init stage", written: ok, record: release, early: true, refusal: "its init stage wrote /etc/kairos-release, which its kairosRelease step alone writes"},
	} {
		root := t.TempDir()
		fake := filepath.Join(root, "kairos-init")
		// The fake records its arguments and writes kairos-release and its own record, as kairos-init does.
		if err := testutil.WriteExecutable(fake, []byte("#!/bin/sh\necho \"$*\" > \"$ROOT/args\"\nprintf '%s\\n' \"$WRITTEN\" > \"$ROOT/etc/kairos-release\"\n[ -n \"$NORECORD\" ] || printf '%b' \"$RECORD\" > \"$ROOT/etc/kairos/kairos-init-init-stage.yaml\"\n")); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{"etc/kairos", "etc/notes"} {
			if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if !c.noInitRecord {
			if err := os.WriteFile(filepath.Join(root, "etc/kairos/kairos-init-init-stage.yaml"), []byte("init\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if c.early {
			if err := os.WriteFile(filepath.Join(root, "etc/kairos-release"), []byte("KAIROS_VERSION=\"v0.0.0\"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		run := strings.ReplaceAll(snippet, "/etc/", root+"/etc/")
		run = strings.ReplaceAll(strings.ReplaceAll(run, " /kairos-init -s", " "+fake+" -s"), "rm /kairos-init;", "rm "+fake+";")
		cmd := exec.Command("sh", "-c", run)
		norecord := ""
		if c.noRecord {
			norecord = "1"
		}
		cmd.Env = append(os.Environ(), "ROOT="+root, "WRITTEN="+c.written, "RECORD="+strings.ReplaceAll(c.record, "\n", "\\n"), "NORECORD="+norecord)
		out, err := cmd.CombinedOutput()
		if c.refusal != "" {
			refusal := strings.ReplaceAll(c.refusal, "/etc/", root+"/etc/")
			if err == nil || !strings.HasPrefix(string(out), "shapes.kairos.kairos_init: "+refusal) || !strings.Contains(string(out), ": use kairos-init v4.9.3") {
				t.Errorf("%s: not refused with %q: %v %s", c.name, c.refusal, err, out)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v: %s", c.name, err, out)
		}
		args, _ := os.ReadFile(filepath.Join(root, "args"))
		if string(args) != "-s init --skip-check --skip-step kernel,initramfsConfigs,initrd,services,sshHardening,workarounds,cleanup,cisHardening -v 2026.01.3\n" {
			t.Errorf("%s: kairos-init ran with %q, not its kairosRelease step alone", c.name, args)
		}
		for f, want := range map[string]string{"etc/notes/os-version": "2026.01.3\n", "etc/kairos/kairos-init-init-stage.yaml": "init\n", "etc/kairos/kairos-init-release-stage.yaml": c.record} {
			if got, _ := os.ReadFile(filepath.Join(root, f)); string(got) != want {
				t.Errorf("%s: /%s holds %q, not %q", c.name, f, got, want)
			}
		}
		if _, err := os.Stat(fake); err == nil {
			t.Errorf("%s: kairos-init is left in the image", c.name)
		}
	}
}

// The purge removes what kairos-init installs and the bundle does without, fail2ban after the init
// stage that enables it; the project's packages are installed after it, a purged one kept, and the
// build's last step fails on any purged one but those. A package of the bundle's own is refused.
func TestThePurgeKeepsTheProjectsPackages(t *testing.T) {
	t.Parallel()
	before := func(s, step string) string { i := strings.Index(s, step); return s[:max(i, 0)] }
	plain, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	s := string(plain)
	init := "/kairos-init -s init"
	if !strings.Contains(before(s, init), "${Package}\\n' haveged lldpd ") || !strings.Contains(before(s, init), " rpcbind snmpd ") {
		t.Error("the purge does not run before the init stage")
	}
	if strings.Contains(before(s, init), "fail2ban") || !strings.Contains(s, "${Package}\\n' fail2ban 2>/dev/null") {
		t.Error("fail2ban is not purged after the init stage")
	}
	if strings.Contains(s, "--no-remove $want") || !strings.Contains(s, "for p in fail2ban haveged lldpd ") {
		t.Error("a bundle without packages installs one, or checks no purged one")
	}
	p := params
	p.Packages = map[string]spec.HostPackage{"tcpdump": {Reason: "capture"}, "nfs-common": {Reason: "an NFS mount"}, "fail2ban": {Reason: "r"}}
	df, err := Dockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	s = string(df)
	for _, want := range []string{
		"printf '%s\\n' fail2ban nfs-common tcpdump | grep -vxF -f \"$t/installed\"", "apt-get install -y --no-install-recommends --no-remove $want;",
		"held=\"$(grep -E '" + heldPackages + "' \"$t/installed\" | grep -vxF -f \"$t/held\" || true)\"", "[ -z \"$new\" ] || { echo \"host.packages bring packages of the boot's own: $new\"",
		"for p in containerd.io docker-ce docker-compose-plugin dracut linux-image-generic nftables openssh-server systemd systemd-resolved systemd-sysv; do",
		"dpkg-query -W -f='${db:Status-Abbrev}' tcpdump 2>/dev/null | grep -q '^ii' || { echo \"host.packages.tcpdump: not installed\"",
		" nbd-client open-iscsi ", "for u in apt-daily.timer apt-daily-upgrade.timer motd-news.timer; do ln -sf /dev/null",
		"for p in connman dhcpcd; do \\\n        if ! grep -qxF \"$p\" \"$t/installed\" && dpkg-query -W -f='${db:Status-Abbrev}' \"$p\" 2>/dev/null | grep -q '^i'; then echo \"host.packages bring $p, whose service configures every network interface",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	// A purged package one of the project's depends on comes back with it: the purges are checked
	// before the project's packages are installed.
	if i, j := strings.Index(s, "for p in haveged lldpd "), strings.Index(s, "install -y --no-install-recommends --no-remove $want"); i < 0 || j < i {
		t.Errorf("the purged packages are checked at %d, the project's installed at %d", i, j)
	}
	// A declared purged package is purged with the others, then installed again with the project's.
	if !strings.Contains(s, " nbd-client nfs-common open-iscsi ") || !strings.Contains(s, "${Package}\\n' fail2ban 2>/dev/null") || strings.Contains(s, "for p in fail2ban") || strings.Contains(s, " nfs-common open-iscsi os-prober packagekit rpcbind snmpd ubuntu-advantage-tools xauth xclip xdg-user-dirs zfsutils-linux; do") {
		t.Error("a declared package is not purged, or is checked absent")
	}
	if got := p.Absent(); slices.Contains(got, "nfs-common") || !slices.Contains(got, "rpcbind") || !slices.IsSorted(got) {
		t.Errorf("absent: %v", got)
	}
	// A package whose service takes every link is checked after the project's are installed, so one
	// a declared package brings fails the build; a bundle without packages installs none.
	if i, j := strings.Index(s, "install -y --no-install-recommends --no-remove $want"), strings.Index(s, "for p in connman dhcpcd; do"); i < 0 || j < i {
		t.Errorf("the project's packages are installed at %d, the link takers checked at %d", i, j)
	}
	if strings.Contains(string(plain), "for p in connman") {
		t.Error("a bundle without packages checks the link takers")
	}
	for _, bad := range []string{"systemd-boot", "linux-image-generic", "docker-ce", "grub", "-y", "a b", "x", "connman", "dhcpcd"} {
		p.Packages = map[string]spec.HostPackage{bad: {Reason: "r"}}
		if _, err := Dockerfile(p); err == nil {
			t.Errorf("rendered %q", bad)
		}
	}
	for _, ok := range []string{"systemdx", "grubby2", "linux-tools-generic"} {
		if _, owned := OwnedPackage(ok); owned {
			t.Errorf("%s is refused", ok)
		}
	}
	for _, ok := range []string{"dhcpcd-base", "connman-gtk", "network-manager"} {
		if _, takes := TakesLinks(ok); takes {
			t.Errorf("%s is refused as taking every link", ok)
		}
	}
}

// The project's packages and the cloud NICs' modules share one fetch of the archive's indexes:
// the lists the packages' install fetched stay for the modules' download, which fetches them
// only when nothing did before it.
func TestTheArchivesIndexesAreFetchedOnce(t *testing.T) {
	t.Parallel()
	p := params
	p.Packages = map[string]spec.HostPackage{"tcpdump": {Reason: "capture"}}
	df, err := Dockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	s := string(df)
	i, j := strings.Index(s, "--no-remove $want"), strings.Index(s, "apt-get download")
	if i < 0 || j < i {
		t.Fatalf("the packages' install at %d, the modules' download at %d", i, j)
	}
	between := s[i:j]
	if strings.Contains(between, "/var/lib/apt/lists") || strings.Contains(between, "\nRUN ") {
		t.Errorf("the indexes are dropped between the packages' install and the modules' download:\n%s", between)
	}
	if strings.Count(between, "apt-get update") != 1 || !strings.Contains(between, `[ -n "$fetched" ] || { apt-get update; fetched=1; }`) {
		t.Errorf("the modules' download fetches the indexes again:\n%s", between)
	}
	if !strings.Contains(s, "apt-get update; fetched=1; apt-get install -y --no-install-recommends --no-remove $want") {
		t.Error("the packages' fetch is not recorded")
	}
}

// The project's firmware files are checked in the bundle, each as it is or compressed; without
// any, no step. A path that is not one under /lib/firmware is refused.
func TestTheBuildChecksTheProjectsFirmware(t *testing.T) {
	t.Parallel()
	plain, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "host.firmware") {
		t.Error("a bundle without firmware checks one")
	}
	p := params
	p.Firmware = map[string]spec.HostPackage{"intel/ice/ddp/ice.pkg": {Reason: "the E810"}, "rtl_nic/rtl8125b-2.fw": {Reason: "r"}}
	df, err := Dockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"for f in intel/ice/ddp/ice.pkg rtl_nic/rtl8125b-2.fw; do",
		`[ -f "/lib/firmware/$f" ] || [ -f "/lib/firmware/$f.zst" ] || [ -f "/lib/firmware/$f.xz" ] ||`,
		`echo "host.firmware.$f: the OS bundle has no /lib/firmware/$f (nor .zst, .xz)`,
	} {
		if !strings.Contains(string(df), want) {
			t.Errorf("Dockerfile lacks %q", want)
		}
	}
	for _, bad := range []string{"/intel/ice.pkg", "../etc/shadow", "intel/../x", ".hidden", "a b", "a;b", "intel//ice", "x$y", strings.Repeat("a", 201)} {
		p.Firmware = map[string]spec.HostPackage{bad: {Reason: "r"}}
		if _, err := Dockerfile(p); err == nil {
			t.Errorf("rendered %q", bad)
		}
	}
	p.Firmware = map[string]spec.HostPackage{"ok.bin": {Reason: "two\nlines"}}
	if _, err := Dockerfile(p); err == nil {
		t.Error("rendered a reason of two lines")
	}
}

// The project's kernel arguments end the image's boot script, sorted, on every system but the
// recovery one; without any, the script is left as kairos-init writes it. Kairos's own are refused.
func TestTheProjectsKernelArgsEndTheBootScript(t *testing.T) {
	t.Parallel()
	plain, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "host.kernel_args") {
		t.Error("a bundle without kernel arguments adds some")
	}
	p := params
	p.KernelArgs = map[string]spec.HostValue{"nosmt": {Reason: "r"}, "iommu": {Value: "pt", Reason: "r"}}
	df, err := Dockerfile(p)
	if err != nil {
		t.Fatal(err)
	}
	if want := `grep -qE '[" ]nosmt(=|[" ])' || { echo "host.kernel_args.nosmt: Kairos's boot sets it`; !strings.Contains(string(df), want) {
		t.Errorf("Dockerfile lacks %s", want)
	}
	if want := `printf '%s\n' 'if test "${label}" != "COS_SYSTEM"; then if [ -z "$recoverylabel" ]; then set kernelcmd="$kernelcmd iommu=pt nosmt"; fi; fi' >> "$f"`; !strings.Contains(string(df), want) {
		t.Errorf("Dockerfile lacks %s", want)
	}
	for name, v := range map[string]string{"root": "/dev/sda", "rd.shell": "1", "cos-img": "", "console": "ttyS1", "systemd.unit": "emergency.target", "rdinit": "/bin/sh", "ro": "", "rootflags": "x", "net.ifnames": "0", "net.naming-scheme": "v240", "config_url": "http://x", "install.device": "/dev/sdb", "ip": "dhcp", "lsm": "x", "BOOT_IMAGE": "x", "upgrade_failure": "", "my_upgrade-failure": "", "net.naming_scheme": "v238", "rescue": "", "1": "", "mount.usr": "x", "nosmt": "a,upgrade_failure", "a b": "", "iommu": "pt'", "x": "$(id)"} {
		p.KernelArgs = map[string]spec.HostValue{name: {Value: v, Reason: "r"}}
		if _, err := Dockerfile(p); err == nil {
			t.Errorf("rendered %s=%s", name, v)
		}
	}
	for _, ok := range []string{"rootkit", "consoleblank", "initcall_debug", "rdinit2", "robust", "net.core"} {
		if _, owned := OwnedKernelArg(ok); owned {
			t.Errorf("%s is refused", ok)
		}
	}
}

// The bundle's build and its 08_grub.yaml name the release lint holds the project to.
func TestTheBundleNamesItsKairosInitRelease(t *testing.T) {
	t.Parallel()
	grub, err := files.ReadFile("files/usr/share/NAME/08_grub.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dockerfile, "use kairos-init "+KairosInitRelease+"\"") || !strings.Contains(string(grub), "(kairos-init "+KairosInitRelease+")") {
		t.Errorf("the Dockerfile or 08_grub.yaml names another release than %s", KairosInitRelease)
	}
}

// The first boot's reset step (files/system/oem/52_NAME_reset_settle.yaml) relies on how the
// pinned releases run it, read in their source, copied in testdata: auroraboot's first-boot
// config (its /oem file, the sentinels its reset step tests, its trigger then its reset in the
// network stage, the file removed after the reset) and Kairos's run order (/system/oem's files
// before /oem's, the after-reset stage before the reboot). Another release of either is refused
// until its source is read again and copied there.
func TestTheFirstBootResetStepMatchesItsReleases(t *testing.T) {
	t.Parallel()
	tag, _, _ := strings.Cut(strings.TrimPrefix(Auroraboot, "quay.io/kairos/auroraboot:"), "@")
	ab, err := os.ReadFile("testdata/auroraboot-" + tag + "-rawDiskFirstBoot.go.txt")
	if err != nil {
		t.Fatalf("%v: read auroraboot %s's pkg/ops/rawDiskFirstBoot.go, check 52_NAME_reset_settle.yaml against it, and copy it there", err, tag)
	}
	for _, want := range []string{
		`resetCloudInitFile = "01_reset.yaml"`, `oemMountDir         = "/oem/"`, `autoresetSkipFile   = "/oem/.autoreset.skip"`,
		`recoveryModeSentry  = "/run/cos/recovery_mode"`, `stageNetwork         = "network"`, `stageAfterReset      = "after-reset"`,
		"Commands: []string{udevadmTriggerCmd},\n\t\t\t\t},\n\t\t\t\t{\n\t\t\t\t\tName:     \"Run auto reset\",\n\t\t\t\t\tCommands: []string{autoresetCmd},",
		`If:       ` + "`" + `[ -f "` + "` + recoveryModeSentry + `" + `" ] && [ ! -f "` + "` + autoresetSkipFile + `" + `" ]` + "`",
		`Commands: []string{"rm " + oemMountDir + resetCloudInitFile},`,
		"stageRootfsBefore: {{\n\t\t\t\tName: \"Add state partition\",\n\t\t\t\tLayout: yipSchema.Layout{\n\t\t\t\t\tDevice: &yipSchema.Device{Label: sdkConstants.RecoveryLabel},",
		`stageRootfsBefore    = "rootfs.before"`,
	} {
		if !strings.Contains(string(ab), want) {
			t.Errorf("auroraboot %s's first-boot config no longer holds %q: check 52_NAME_reset_settle.yaml against it", tag, want)
		}
	}
	k, err := os.ReadFile("testdata/kairos-" + KairosInitRelease + "-stages.txt")
	if err != nil {
		t.Fatalf("%v: read Kairos %s's agent (GetCloudInitPaths, runstage, the reset's end, the reboot) and yip's executor, check 52_NAME_reset_settle.yaml against them, and copy them there", err, KairosInitRelease)
	}
	for _, want := range []string{
		`return []string{"/system/oem", "/oem/", "/usr/local/cloud-config/"}`,
		"err = cfg.CloudInitRunner.Run(s, cloudInitPaths...)",
		"for _, source := range args {\n\t\tif err := e.runStage(stage, source, fs, console); err != nil {",
		"err = r.resetHook(cnst.AfterResetHook, false)",
		"\treturn Hook(r.cfg, hook)\n",
		`SH("reboot")`,
		// The rootfs stage, which runs auroraboot's layout and the image's step before it: immucore,
		// in the initramfs, /system and /oem linked to /sysroot's, each part from /system/oem first.
		"## immucore/internal/constants/constants.go\nfunc GetCloudInitPaths() []string {\n\treturn []string{\"/system/oem\", \"/oem/\", \"/usr/local/cloud-config/\"}",
		"for _, s := range []string{stageBefore, stage, stageAfter} {\n\t\terr = yip.Run(s, vfs.OSFS, c, existingPaths(constants.GetCloudInitPaths())...)",
		`err = os.Symlink("/sysroot/system", "/system")`, `err = os.Symlink("/sysroot/oem", "/oem")`,
		"_ = internalUtils.RunStage(\"rootfs\")",
	} {
		if !strings.Contains(string(k), want) {
			t.Errorf("Kairos %s no longer holds %q: check 52_NAME_reset_settle.yaml against it", KairosInitRelease, want)
		}
	}
	// No Kairos network step runs after the image's on that boot: its reset's reboot would race it.
	_, files, ok := strings.Cut(string(k), "## kairos-init/pkg/bundled/cloudconfigs: the files with a network or network.* stage (installed in /system/oem)\n")
	if !ok || strings.TrimSpace(files) == "" {
		t.Errorf("Kairos %s's testdata lists no file with a network stage", KairosInitRelease)
	}
	for _, l := range strings.Split(strings.TrimSpace(files), "\n") {
		if f, _, _ := strings.Cut(l, " "); f >= "52_" {
			t.Errorf("Kairos %s's %s has a network stage after 52_NAME_reset_settle.yaml's: its steps race the reset's reboot", KairosInitRelease, f)
		}
	}
	// The step tests what auroraboot's does, and the file it leaves.
	raw, err := os.ReadFile("files/system/oem/52_NAME_reset_settle.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "if: '[ -f /run/cos/recovery_mode ] && [ ! -f /oem/.autoreset.skip ] && [ -f /oem/01_reset.yaml ]'\n") {
		t.Errorf("52_NAME_reset_settle.yaml's network step tests other than auroraboot's: %s", raw)
	}
}

// kairosInitFile is kairos-init's file of that name, as its release writes it (testdata).
func kairosInitFile(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "kairos-init-"+KairosInitRelease, name))
	if err != nil {
		t.Fatalf("%v: copy kairos-init %s's %s there, as it writes it", err, KairosInitRelease, name)
	}
	return raw
}

// persistentPaths are kairos-init's PERSISTENT_STATE_PATHS (00_rootfs.yaml): what every boot fills
// from its image without deleting or overwriting a newer file.
func persistentPaths(t *testing.T) []string {
	t.Helper()
	var out []string
	blocks := 0
	in := false
	for l := range strings.Lines(string(kairosInitFile(t, "00_rootfs.yaml"))) {
		f := strings.TrimSpace(l)
		switch {
		case f == "PERSISTENT_STATE_PATHS: >-":
			blocks++
			in = true
		case in && strings.HasPrefix(f, "/"):
			out = append(out, f)
		default:
			in = false
		}
	}
	if blocks != 1 || !slices.Contains(out, "/etc/systemd") || !slices.Contains(out, "/etc/ssh") {
		t.Fatalf("kairos-init %s's 00_rootfs.yaml: %d PERSISTENT_STATE_PATHS blocks, %v", KairosInitRelease, blocks, out)
	}
	return out
}

// Nothing the bundle ships is under Kairos's persistent state paths, where it would outlive its
// release (rollback included): its files tree holds none, and its Dockerfile writes there only
// the alias, the masks and the two SSH Includes, the same in every release.
func TestTheBundlePutsNothingInKairossPersistentState(t *testing.T) {
	t.Parallel()
	paths := persistentPaths(t)
	under := func(p string) bool {
		return slices.ContainsFunc(paths, func(d string) bool { return p == d || strings.HasPrefix(p, d+"/") })
	}
	ctx := t.TempDir()
	if err := WriteContext(ctx, params); err != nil {
		t.Fatal(err)
	}
	n := 0
	err := filepath.WalkDir(filepath.Join(ctx, "files"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		n++
		if rel, _ := filepath.Rel(filepath.Join(ctx, "files"), p); under("/" + filepath.ToSlash(rel)) {
			t.Errorf("the bundle ships /%s, under Kairos's persistent state", rel)
		}
		return nil
	})
	if err != nil || n == 0 {
		t.Fatalf("walk: %v, %d files", err, n)
	}
	df, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	allowed := []string{"/etc/systemd/system/vmtoolsd.service", "/etc/systemd/system/multipathd.service", "/etc/systemd/system/$u",
		"/etc/ssh/sshd_config.d/05-kairos-hardening.conf", "/etc/ssh/sshd_config.d/00-notes-hardening.conf",
		"/etc/ssh/sshd_config.d/90-notes-hostkeys.conf", "/etc/systemd/system/\"$u\"", "/etc/systemd/system.control/\"$u\"", "/etc/ssh", "/etc/systemd", "/etc/modprobe.d/cis-blocklist.conf"}
	for _, m := range regexp.MustCompile(`/(?:etc|home|opt|root|var)/[^\s;'|)]*`).FindAll(df, -1) {
		p := strings.TrimRight(string(m), ",.:")
		if under(p) && !slices.Contains(allowed, p) {
			t.Errorf("the Dockerfile names %s, under Kairos's persistent state", p)
		}
	}
	if !strings.Contains(string(df), "for u in notes-expand.service notes-health.service notes-hostd.service notes-network.service notes-preload.service notes-route6.service notes-ssh.service notes-sshd-hostkeys.service notes-tables.service notes-tune-online.service notes-tune.service notes.service docker.service nftables.service; do \\\n           ln -sf /usr/lib/systemd/system/$u $w/$u; done") {
		t.Errorf("the Dockerfile does not enable the bundle's units from /usr/lib:\n%s", df)
	}
}

// The bundle's own units: every unit file of its tree, those with an [Install] section enabled.
func TestTheBundlesUnitsAreItsTreesUnits(t *testing.T) {
	t.Parallel()
	units := params.Units()
	if len(units) != 14 || !slices.Contains(units, "notes.service") || !slices.Contains(units, "notes-backup.timer") {
		t.Errorf("units: %v", units)
	}
	enabled := params.Enabled()
	if len(enabled) != 12 || slices.Contains(enabled, "notes-backup.timer") || slices.Contains(enabled, "notes-backup.service") || !slices.Contains(enabled, "notes.service") {
		t.Errorf("enabled: %v", enabled)
	}
}

// The step parking what earlier bundles left in the persistent /etc, run on a root: exactly their
// files go, under their own paths, and a second run finds nothing.
func TestTheRetireStepParksEarlierBundlesFiles(t *testing.T) {
	t.Parallel()
	ctx := t.TempDir()
	if err := WriteContext(ctx, params); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(ctx, "files/system/oem/02_notes_retire.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Stages map[string][]struct {
			Name               string   `yaml:"name"`
			OnlyServiceManager string   `yaml:"only_service_manager"`
			Commands           []string `yaml:"commands"`
		} `yaml:"stages"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Stages) != 1 || len(doc.Stages["initramfs"]) != 1 || len(doc.Stages["initramfs"][0].Commands) != 1 || doc.Stages["initramfs"][0].OnlyServiceManager != "systemd" {
		t.Fatalf("02_notes_retire.yaml: %+v", doc)
	}
	script := doc.Stages["initramfs"][0].Commands[0]
	if strings.Count(script, "cd / || exit 1\n") != 1 {
		t.Fatalf("the step does not start at /:\n%s", script)
	}
	run := func(root string) (string, error) {
		cmd := exec.Command("sh", "-c", strings.Replace(script, "cd / || exit 1\n", "cd '"+root+"' || exit 1\n", 1))
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	root := t.TempDir()
	write := func(p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(p, target string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(root, filepath.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	wants := "etc/systemd/system/multi-user.target.wants/"
	parked := []string{"etc/systemd/system/notes.service", "etc/systemd/system/notes-backup.timer", "etc/systemd/system/notes-tune.service",
		"etc/systemd/system/ssh.service.d/10-notes-live.conf", "etc/systemd/system/ssh.socket.d/10-notes-live.conf",
		"etc/systemd/network/00-notes-sriov.network", "etc/ssh/sshd_config.d/10-notes.conf", "etc/systemd/system/docker.service.d/after-nftables.conf"}
	for _, p := range parked {
		write(p, "x\n")
	}
	write("etc/systemd/system/docker.service.d/after-nftables.conf", "[Unit]\nAfter=nftables.service\nWants=nftables.service\n")
	link(wants+"notes.service", "/etc/systemd/system/notes.service")
	link(wants+"notes-tune.service", "/etc/systemd/system/notes-tune.service")
	parked = append(parked, wants+"notes.service", wants+"notes-tune.service")
	// What is not an earlier bundle's stays: another's unit, a link elsewhere, a mask, an alias,
	// a drop-in of other content, an operator's mask of a unit of the bundle, the SSH Include and
	// the seed's key.
	kept := []string{"etc/systemd/system/notes-gateway-0123abcd.service", "etc/systemd/system/docker.service.d/override.conf",
		"etc/ssh/sshd_config.d/00-notes-hardening.conf", "etc/ssh/sshd_config.d/01-notes-seed-host-key.conf", "etc/systemd/network/10-notes-uplink.network"}
	for _, p := range kept {
		write(p, "x\n")
	}
	for p, target := range map[string]string{wants + "docker.service": "/lib/systemd/system/docker.service", wants + "notes-health.service": "/usr/lib/systemd/system/notes-health.service",
		"etc/systemd/system/apt-daily.timer": "/dev/null", "etc/systemd/system/vmtoolsd.service": "/usr/lib/systemd/system/open-vm-tools.service",
		"etc/systemd/system/notes-ssh.service": "/dev/null"} {
		link(p, target)
		kept = append(kept, p)
	}
	out, err := run(root)
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, p := range parked {
		if _, err := os.Lstat(filepath.Join(root, p)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is not parked: %v", p, err)
		}
		if _, err := os.Lstat(filepath.Join(root, "etc/systemd/notes-retired", p)); err != nil {
			t.Errorf("%s is not in the parked files: %v", p, err)
		}
		if !strings.Contains(out, " /"+p) {
			t.Errorf("the step does not say it parked /%s: %s", p, out)
		}
	}
	for _, p := range kept {
		if _, err := os.Lstat(filepath.Join(root, p)); err != nil {
			t.Errorf("%s is parked", p)
		}
	}
	if l, _ := os.Readlink(filepath.Join(root, "etc/systemd/notes-retired", wants, "notes.service")); l != "/etc/systemd/system/notes.service" {
		t.Errorf("the parked link points at %q", l)
	}
	if out, err := run(root); err != nil || out != "" {
		t.Errorf("a second run: %v: %q", err, out)
	}
	// Docker's drop-in of another content is not the earlier bundle's.
	write("etc/systemd/system/docker.service.d/after-nftables.conf", "[Unit]\nAfter=nftables.service\n")
	if out, err := run(root); err != nil || out != "" {
		t.Errorf("another after-nftables.conf: %v: %q", err, out)
	}
	// A copy parked before is never replaced: the same one again goes, another (an operator's,
	// say) is parked beside it, numbered, and a third after it.
	retired := filepath.Join(root, "etc/systemd/notes-retired/etc/systemd/system")
	for i, content := range []string{"x\n", "operator's\n", "third\n"} {
		write("etc/systemd/system/notes.service", content)
		if out, err := run(root); err != nil || out != "parked in /etc/systemd/notes-retired: /etc/systemd/system/notes.service\n" {
			t.Errorf("parking notes.service again (%d): %v: %q", i, err, out)
		}
	}
	for name, want := range map[string]string{"notes.service": "x\n", "notes.service.1": "operator's\n", "notes.service.2": "third\n"} {
		if raw, err := os.ReadFile(filepath.Join(retired, name)); err != nil || string(raw) != want {
			t.Errorf("parked %s: %q, %v", name, raw, err)
		}
	}
	// The same as a numbered copy goes too; a link the same as the one parked goes, another
	// link is parked beside it.
	write("etc/systemd/system/notes.service", "operator's\n")
	link(wants+"notes.service", "/etc/systemd/system/notes.service")
	if out, err := run(root); err != nil || out != "parked in /etc/systemd/notes-retired: /"+wants+"notes.service /etc/systemd/system/notes.service\n" {
		t.Errorf("parking copies parked before: %v: %q", err, out)
	}
	if _, err := os.Lstat(filepath.Join(root, wants, "notes.service")); err == nil {
		t.Error("the same link was not removed")
	}
	for _, name := range []string{"notes.service.3", "multi-user.target.wants/notes.service.1"} {
		if _, err := os.Lstat(filepath.Join(retired, name)); err == nil {
			t.Errorf("the same copy was parked twice: %s", name)
		}
	}
	// A file it cannot park fails the step, naming it; the others are parked.
	write("etc/systemd/system/notes-route6.service", "x\n")
	write("etc/ssh/sshd_config.d/10-notes.conf", "x\n")
	if err := os.RemoveAll(filepath.Join(root, "etc/systemd/notes-retired/etc/ssh")); err != nil {
		t.Fatal(err)
	}
	write("etc/systemd/notes-retired/etc/ssh", "a file where the parked copies' directory goes")
	out, err = run(root)
	if err == nil || !strings.Contains(out, "could not park in /etc/systemd/notes-retired: /etc/ssh/sshd_config.d/10-notes.conf\n") ||
		!strings.Contains(out, "parked in /etc/systemd/notes-retired: /etc/systemd/system/notes-route6.service\n") {
		t.Errorf("a file it cannot park: %v: %s", err, out)
	}
}

// Each kairos-init file the build checks by its sum is testdata's copy, and each copy is checked.
func TestTheBuildPinsKairosInitsFiles(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(filepath.Join("testdata", "kairos-init-"+KairosInitRelease))
	if err != nil {
		t.Fatal(err)
	}
	pins := regexp.MustCompile(`\b[0-9a-f]{64}:(/[^ ;]+)`).FindAllStringSubmatch(dockerfile, -1)
	if len(pins) != len(entries) || len(pins) == 0 {
		t.Fatalf("the Dockerfile pins %d files, testdata holds %d", len(pins), len(entries))
	}
	for _, e := range entries {
		dir := "/system/oem/"
		if strings.HasSuffix(e.Name(), ".cfg") {
			dir = "/etc/cos/"
		}
		want := fmt.Sprintf("%x:%s%s", sha256.Sum256(kairosInitFile(t, e.Name())), dir, e.Name())
		if !strings.Contains(dockerfile, want) {
			t.Errorf("the Dockerfile does not pin %s", want)
		}
	}
	// After kairos-init's stages, before a step edits one of them (each names it f=<path>): the
	// step holding the first pin.
	at := strings.Index(dockerfile, pins[0][0])
	if at < 0 || !strings.Contains(dockerfile[at:], "sha256sum -c --status") {
		t.Fatal("the Dockerfile checks no sum of kairos-init's files (sha256sum -c --status)")
	}
	run := strings.LastIndex(dockerfile[:at], "RUN ")
	if i := strings.Index(dockerfile, "/kairos-init -s init"); i < 0 || run < 0 || i > run {
		t.Fatal("the sums are not checked in a step after kairos-init's init stage")
	}
	var before strings.Builder
	for l := range strings.Lines(dockerfile[:run]) {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			before.WriteString(l)
		}
	}
	for _, p := range pins {
		// Its directory and its name alike: a step reaching it by a cd, a glob or a variable
		// names one of them.
		if dir, base := path.Split(p[1]); strings.Contains(before.String(), strings.TrimSuffix(dir, "/")) || strings.Contains(before.String(), base) {
			t.Errorf("a step names %s or its directory before its sum is checked", p[1])
		}
		if _, err := files.Open("files" + p[1]); err == nil {
			t.Errorf("the bundle's files ship %s, which kairos-init writes", p[1])
		}
	}
}

// writeGPT writes a raw disk holding a GPT with a recovery partition of mib, as auroraboot writes
// one, which sizes the state partition; the file spans its partitions (sparse).
func writeGPT(t *testing.T, path string, mib int64) {
	t.Helper()
	writeGPTSectors(t, path, 2048, 64<<11, mib<<11, (2048+(128+mib)<<11+34)*512) // and the backup GPT
}

// patchGPT writes b at off in the raw disk at path, in place (the file stays sparse), and sets
// the GPT's CRC32s to what it then holds; rawPatch leaves them.
func patchGPT(t *testing.T, path string, off int64, b []byte) {
	t.Helper()
	rawPatch(t, path, off, b)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	hdr := make([]byte, 512)
	if _, err := f.ReadAt(hdr, 512); err != nil {
		t.Fatal(err)
	}
	// The entries' CRC when the header names entries the fixture can read.
	lba, n, size := binary.LittleEndian.Uint64(hdr[72:]), binary.LittleEndian.Uint32(hdr[80:]), binary.LittleEndian.Uint32(hdr[84:])
	if lba < 1<<20 && n <= 1<<12 && size <= 1<<12 {
		entries := make([]byte, n*size)
		if _, err := f.ReadAt(entries, int64(lba)*512); err == nil {
			binary.LittleEndian.PutUint32(hdr[88:], crc32.ChecksumIEEE(entries))
		}
	}
	clear(hdr[16:20])
	hsize := min(binary.LittleEndian.Uint32(hdr[12:]), 512)
	binary.LittleEndian.PutUint32(hdr[16:], crc32.ChecksumIEEE(hdr[:hsize]))
	if _, err := f.WriteAt(hdr, 512); err != nil {
		t.Fatal(err)
	}
}

// rawPatch writes b at off in the raw disk at path, in place.
func rawPatch(t *testing.T, path string, off int64, b []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(b, off); err != nil {
		t.Fatal(err)
	}
}

// writeGPTSectors writes a raw disk of size bytes, its GPT's EFI and OEM partitions of boot sectors
// each, from LBA start, and its recovery partition of recovery sectors after them.
func writeGPTSectors(t *testing.T, path string, start, boot, recovery, size int64) {
	t.Helper()
	b := make([]byte, 512*3)
	copy(b[512:], "EFI PART")
	binary.LittleEndian.PutUint32(b[512+12:], 92)                  // the header's size
	binary.LittleEndian.PutUint64(b[512+40:], 34)                  // the first usable LBA
	binary.LittleEndian.PutUint64(b[512+48:], uint64(size/512-34)) // the last, before the backup GPT
	binary.LittleEndian.PutUint64(b[512+72:], 2)                   // the entries at LBA 2
	binary.LittleEndian.PutUint32(b[512+80:], 4)                   // four of them
	binary.LittleEndian.PutUint32(b[512+84:], 128)                 // of 128 bytes
	put := func(i int, first, sectors int64, name string) {
		e := b[1024+i*128:]
		e[0] = 1 // a type: not an empty entry
		binary.LittleEndian.PutUint64(e[32:], uint64(first))
		binary.LittleEndian.PutUint64(e[40:], uint64(first+sectors-1))
		for j, c := range name {
			e[56+2*j] = byte(c)
		}
	}
	put(0, start, boot, "efi")
	put(1, start+boot, boot, "oem")
	put(2, start+2*boot, recovery, "recovery")
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	patchGPT(t, path, 512, []byte("EFI PART")) // the CRC32s
}

// The recovery partition auroraboot made sizes the state one: a first estimate too small makes the
// raw disk again, once, with the state its images call for; the disks record what Kairos takes.
func TestTheStateFollowsTheRecoveryImage(t *testing.T) {
	b, log := fakeBuilder(t)
	big := filepath.Join(t.TempDir(), "big.raw")
	writeGPT(t, big, 20000) // images of (20000 - 150) / 2: more than the first estimate
	t.Setenv("FAKE_RAW", big)
	d, cleanup, err := b.Build(context.Background(), DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500, Formats: []string{"raw"}, Base: "notes-1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	got, _ := os.ReadFile(log + ".state")
	// Images of (20000 - 150) / 2 = 9925 MiB: 3 * 9925 * 5/4, rounded up, and 100.
	want := fmt.Sprintf("disk.state_size=%d\ndisk.state_size=%d\n", StateMiB(3500), 37319)
	rawMiB := (int64(2048+(128+20000)<<11+34)*512 + 1<<20 - 1) >> 20
	if string(got) != want {
		t.Errorf("auroraboot runs:\n%s\nwant\n%s", got, want)
	}
	if d.OSMiB != rawMiB+37319 { // the raw disk, which spans its partitions, and the state
		t.Errorf("os %d MiB", d.OSMiB)
	}
	// A first estimate large enough makes it once.
	small := filepath.Join(t.TempDir(), "small.raw")
	writeGPT(t, small, 1000)
	t.Setenv("FAKE_RAW", small)
	_ = os.Remove(log + ".state")
	d, cleanup2, err := b.Build(context.Background(), DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500, Formats: []string{"raw"}, Base: "notes-1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup2()
	if got, _ := os.ReadFile(log + ".state"); string(got) != fmt.Sprintf("disk.state_size=%d\n", StateMiB(3500)) || d.OSMiB != 1+128+1000+1+StateMiB(3500) { // the raw disk, its backup GPT a MiB more rounded up
		t.Errorf("one run: %s, os %d", got, d.OSMiB)
	}
}

// A second run whose recovery partition grew again is refused: no third run.
func TestTheStateIsCheckedAgainAfterItsRebuild(t *testing.T) {
	b, _ := fakeBuilder(t)
	first, second := filepath.Join(t.TempDir(), "1.raw"), filepath.Join(t.TempDir(), "2.raw")
	writeGPT(t, first, 20000)
	writeGPT(t, second, 30000)
	t.Setenv("FAKE_RAW", first)
	t.Setenv("FAKE_RAW2", second)
	_, cleanup, err := b.Build(context.Background(), DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500, Formats: []string{"raw"}, Base: "notes-1.0.0"})
	cleanup()
	if err == nil || !strings.Contains(err.Error(), "made the recovery partition larger again (30000 MiB)") {
		t.Errorf("%v", err)
	}
}

func TestRawLayoutRefusesWhatIsNoGPT(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "x.raw")
	if err := os.WriteFile(p, make([]byte, 4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rawLayout(p); err == nil || !strings.Contains(err.Error(), "no GPT") {
		t.Errorf("%v", err)
	}
	refused := func(what, want string, patch func()) {
		t.Helper()
		writeGPT(t, p, 1000)
		if patch != nil {
			patch()
		}
		if _, _, err := rawLayout(p); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", what, err)
		}
	}
	u64 := func(v uint64) []byte { b := make([]byte, 8); binary.LittleEndian.PutUint64(b, v); return b }
	// The entries' LBA: 2 is the GPT's; 1 and past the disk are not.
	writeGPT(t, p, 1000)
	if _, _, err := rawLayout(p); err != nil {
		t.Errorf("valid: %v", err)
	}
	refused("entries at LBA 1", "entries at LBA 1", func() { patchGPT(t, p, 512+72, u64(1)) })
	refused("entries past the disk", "not within", func() { patchGPT(t, p, 512+72, u64(1<<55)) })
	refused("entries wrapping past 2^64", "not within", func() { patchGPT(t, p, 512+72, u64(^uint64(0))) })
	refused("usable LBAs wrapping past 2^64", "usable LBAs", func() { patchGPT(t, p, 512+48, u64(^uint64(0)-1)) })
	refused("a header's CRC32 not its content's", "header's CRC32", func() { rawPatch(t, p, 512+16, []byte{1}) })
	refused("an entry changed under its CRC32", "entries' CRC32", func() { rawPatch(t, p, 1024+2*128+33, []byte{1}) })
	refused("a header of 91 bytes", "a GPT header of 91 bytes", func() { patchGPT(t, p, 512+12, []byte{91}) })
	refused("a header of 513 bytes", "a GPT header of 513 bytes", func() { patchGPT(t, p, 512+12, []byte{1, 2}) })
	writeGPT(t, p, 1000)
	patchGPT(t, p, 512+12, []byte{0, 2}) // 512 bytes: the CRC32 over all of them
	if rec, _, err := rawLayout(p); err != nil || rec != 1000 {
		t.Errorf("a header of 512 bytes: %d %v", rec, err)
	}
	// A GPT naming no recovery partition: another is never taken for it.
	refused("unnamed", "no partition named recovery", func() { patchGPT(t, p, 1024+2*128+56, make([]byte, 16)) })
	// The recovery partition within the usable LBAs: at the last one, then one past it, then over the GPT.
	last := uint64(2048 + 1128<<11)
	writeGPT(t, p, 1000)
	patchGPT(t, p, 1024+2*128+40, u64(last))
	if _, _, err := rawLayout(p); err != nil {
		t.Errorf("at the last usable LBA: %v", err)
	}
	refused("past the usable LBAs", "is not within its usable LBAs", func() { patchGPT(t, p, 1024+2*128+40, u64(last+1)) })
	refused("over the GPT", "is not within its usable LBAs", func() { patchGPT(t, p, 1024+2*128+32, u64(2)) })
	// The usable LBAs: after the primary entries (LBA 2, one sector), before the backup ones and
	// header (the disk's last two sectors here); each just within, then just past.
	sectors := uint64(2048 + 1128<<11 + 34)
	for _, c := range []struct {
		off   int64
		v     uint64
		valid bool
	}{
		{512 + 40, 3, true}, {512 + 40, 2, false},
		{512 + 48, sectors - 3, true}, {512 + 48, sectors - 2, false},
	} {
		writeGPT(t, p, 1000)
		patchGPT(t, p, c.off, u64(c.v))
		if _, _, err := rawLayout(p); (err == nil) != c.valid {
			t.Errorf("header byte %d = %d: %v", c.off, c.v, err)
		}
	}
	// The entries' count and size, each bound on both sides.
	u32 := func(v uint32) []byte { b := make([]byte, 4); binary.LittleEndian.PutUint32(b, v); return b }
	for _, c := range []struct {
		off   int64
		v     uint32
		valid bool
	}{
		{512 + 80, 1, true}, {512 + 80, 0, false}, {512 + 80, 1024, true}, {512 + 80, 1025, false},
		{512 + 84, 128, true}, {512 + 84, 127, false}, {512 + 84, 4096, true}, {512 + 84, 4097, false},
	} {
		writeGPT(t, p, 1000)
		patchGPT(t, p, c.off, u32(c.v))
		_, _, err := rawLayout(p)
		if gotValid := err == nil || !strings.Contains(err.Error(), "entries of"); gotValid != c.valid {
			t.Errorf("header byte %d = %d: %v", c.off, c.v, err)
		}
	}
	// An entry of a zero type GUID is unused; a name past ASCII is no "recovery".
	refused("a zero type GUID", "no partition named recovery", func() { patchGPT(t, p, 1024+2*128, make([]byte, 16)) })
	refused("a name past ASCII", "no partition named recovery", func() { patchGPT(t, p, 1024+2*128+56+1, []byte{1}) })
	// Two named recovery.
	refused("two", "two partitions named recovery", func() {
		b := make([]byte, 128)
		f, _ := os.Open(p)
		_, _ = f.ReadAt(b, 1024+2*128)
		f.Close()
		patchGPT(t, p, 1024+3*128, b)
	})
	// One too small to hold an image: 150 MiB and one, then 150.
	for mib, ok := range map[int64]bool{recoveryExtraMiB + 1: true, recoveryExtraMiB: false} {
		writeGPT(t, p, mib)
		if _, _, err := rawLayout(p); (err == nil) != ok {
			t.Errorf("a recovery partition of %d MiB: %v", mib, err)
		}
	}
}

// The recovery partition is the one named so, though another be larger.
func TestRawLayoutTakesTheRecoveryByName(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "x.raw")
	writeGPTSectors(t, p, 2048, 64<<11, 200<<11, 2000<<20) // a recovery partition of 200 MiB
	// A larger partition beside it (1000 MiB), named otherwise.
	e := make([]byte, 128)
	e[0] = 1
	binary.LittleEndian.PutUint64(e[32:], 400<<11)
	binary.LittleEndian.PutUint64(e[40:], 1400<<11-1)
	copy(e[56:], "s\x00t\x00a\x00t\x00e\x00")
	patchGPT(t, p, 1024+3*128, e)
	if rec, _, err := rawLayout(p); err != nil || rec != 200 {
		t.Errorf("recovery %d MiB, %v", rec, err)
	}
}

// Each NIC's own settings are a drop-in of the files its addressing comes from (two each: the
// override's and the cloud-config's),
// a NIC setting nothing has none, and a tun device's file is the image's whole: it matches the
// device its service opens, keeps its addresses and waits for no carrier.
func TestInterfacesAreTheImagesNetworkdFiles(t *testing.T) {
	t.Parallel()
	p := params
	p.Interfaces = map[string]spec.HostInterface{
		"uplink": {Primary: true, MTU: 9000, Reason: "the default route"},
		"edge": {MTU: 1500, RoutingPolicyRules: []map[string]string{{"FirewallMark": "0x1", "Table": "100"}},
			Routes: []map[string]string{{"Type": "local", "Destination": "0.0.0.0/0", "Table": "100"}}, Reason: "the probes"},
		"mgmt": {Reason: "nothing of its own"},
		"vpn0": {Kind: spec.InterfaceTUN, Routes: []map[string]string{{"Destination": "10.99.0.0/24"}}, Reason: "the peers"},
	}
	got := interfaceFiles(p)
	edge := "# notes's interface edge (host.interfaces): the probes\n[Link]\nMTUBytes=1500\n" +
		"\n[RoutingPolicyRule]\nFirewallMark=0x1\nTable=100\n\n[Route]\nDestination=0.0.0.0/0\nTable=100\nType=local\n"
	want := map[string]string{
		"usr/lib/systemd/network/01-notes-override.network.d/50-notes.conf":      "# notes's interface uplink (host.interfaces): the default route\n[Link]\nMTUBytes=9000\n",
		"usr/lib/systemd/network/05-notes-static.network.d/50-notes.conf":        "# notes's interface uplink (host.interfaces): the default route\n[Link]\nMTUBytes=9000\n",
		"usr/lib/systemd/network/09-notes-edge-override.network.d/50-notes.conf": edge,
		"usr/lib/systemd/network/10-notes-edge.network.d/50-notes.conf":          edge,
		"usr/lib/systemd/network/10-notes-vpn0.network": "# notes's interface vpn0 (host.interfaces): the peers\n[Match]\nName=vpn0\n\n[Network]\nLinkLocalAddressing=no\nIPv6AcceptRA=no\nKeepConfiguration=yes\nConfigureWithoutCarrier=yes\n\n[Link]\nRequiredForOnline=no\n" +
			"\n[Route]\nDestination=10.99.0.0/24\n",
	}
	if len(got) != len(want) {
		t.Errorf("files: %v", slices.Sorted(maps.Keys(got)))
	}
	for f, w := range want {
		if string(got[f]) != w {
			t.Errorf("%s:\n%s\nwant\n%s", f, got[f], w)
		}
	}
	dir := t.TempDir()
	if err := WriteContext(dir, p); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "files", "usr/lib/systemd/network/10-notes-vpn0.network")); err != nil || !strings.HasPrefix(string(b), "# notes's interface vpn0") {
		t.Errorf("the context lacks the tun device's file: %v", err)
	}
	for _, bad := range []map[string]string{{"Table": "100\nPostUp=x"}, {"ExecStart": "x"}} {
		p.Interfaces = map[string]spec.HostInterface{"edge": {RoutingPolicyRules: []map[string]string{bad}, Reason: "r"}}
		if _, err := Dockerfile(p); err == nil {
			t.Errorf("rendered %v", bad)
		}
	}
	p.Interfaces = map[string]spec.HostInterface{"Edge": {Reason: "r"}}
	if _, err := Dockerfile(p); err == nil {
		t.Error("rendered a role that is no interface's name")
	}
	// A tun role naming its device matches that device.
	p.Interfaces = map[string]spec.HostInterface{"vpn0": {Kind: spec.InterfaceTUN, Device: "ovl-0-0", Reason: "r"}}
	if f := string(interfaceFiles(p)["usr/lib/systemd/network/10-notes-vpn0.network"]); !strings.Contains(f, "[Match]\nName=ovl-0-0\n") {
		t.Errorf("the tun's file:\n%s", f)
	}
	p.Interfaces = map[string]spec.HostInterface{"vpn0": {Kind: spec.InterfaceTUN, Device: "a\nb", Reason: "r"}}
	if _, err := Dockerfile(p); err == nil {
		t.Error("rendered a device that is no device's name")
	}
}

// A run is a create, which a cancel does not cut, then a start: a cancel removes the container by
// the id its create printed — during the start, or during the create (the daemon made it all the
// same; it is never started) — and no listing of containers is needed. A run that ends on its own
// removes nothing.
func TestACancelledBuildRemovesItsContainer(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	fake := filepath.Join(dir, "docker")
	id := strings.Repeat("a", 64)
	// create waits for the file "go" when "slow" exists, then prints its id; start hangs.
	body := `#!/bin/sh
echo "$*" >> ` + log + `
case $1 in
create) touch ` + dir + `/created; while [ -e ` + dir + `/slow ] && [ ! -e ` + dir + `/go ]; do sleep 0.01; done; echo ` + id + ` ;;
start) exec sleep 30 ;;
esac
`
	if err := testutil.WriteExecutable(fake, []byte(body)); err != nil {
		t.Fatal(err)
	}
	b := &DiskBuilder{Docker: fake}
	cancelWhen := func(started bool, then func()) error {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- b.docker(ctx, "run", "--rm", "img") }()
		for _, err := os.Stat(filepath.Join(dir, "created")); err != nil; _, err = os.Stat(filepath.Join(dir, "created")) {
			time.Sleep(time.Millisecond)
		}
		if started { // cancelled once the start hangs
			for raw, _ := os.ReadFile(log); !strings.Contains(string(raw), "start --attach "+id); raw, _ = os.ReadFile(log) {
				time.Sleep(time.Millisecond)
			}
		}
		cancel()
		then()
		return <-done
	}
	if err := cancelWhen(true, func() {}); !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "may still run") {
		t.Fatalf("cancelled during the start: %v", err)
	}
	raw, _ := os.ReadFile(log)
	if !strings.HasPrefix(string(raw), "create --name "+containerPrefix+"-") || !strings.HasSuffix(string(raw), "start --attach "+id+"\nrm --force "+id+"\n") || strings.Contains(string(raw), "ps ") {
		t.Errorf("ran %q", raw)
	}
	// Cancelled while the create runs: it finishes, its container is removed, never started.
	for _, f := range []string{log, filepath.Join(dir, "created")} {
		_ = os.Remove(f)
	}
	if err := os.WriteFile(filepath.Join(dir, "slow"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// The create is let go a moment after the cancel: one the cancel cut would be gone by then.
	if err := cancelWhen(false, func() { time.Sleep(20 * time.Millisecond); _ = os.WriteFile(filepath.Join(dir, "go"), nil, 0o644) }); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled during the create: %v", err)
	}
	raw, _ = os.ReadFile(log)
	if strings.Contains(string(raw), "start ") || !strings.HasSuffix(string(raw), "rm --force "+id+"\n") {
		t.Errorf("ran %q", raw)
	}
	// A run that ends on its own removes nothing.
	ok := filepath.Join(dir, "ok")
	if err := testutil.WriteExecutable(ok, []byte("#!/bin/sh\necho \"$*\" >> "+log+".ok\n[ $1 != create ] || echo "+id+"\n")); err != nil {
		t.Fatal(err)
	}
	if err := (&DiskBuilder{Docker: ok}).docker(context.Background(), "run", "--rm", "img"); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(log + ".ok"); strings.Count(string(raw), "\n") != 2 || strings.Contains(string(raw), "\nrm ") {
		t.Errorf("ran %q", raw)
	}
}

// A create that fails otherwise than on its name may have made the container: it is removed when
// the container of its name carries this create's label (inspected first), never another
// build's of the same name. One refused for its name is another's, never removed. The create runs
// in a session of its own, which the terminal's interrupt does not reach.
func TestAFailedCreateRemovesItsContainerByName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	fake := filepath.Join(dir, "docker")
	id := strings.Repeat("b", 64)
	// create records its label (or another's, with "other"), then fails; inspect prints it.
	body := `#!/bin/sh
echo "$*" >> ` + log + `
case $1 in
create) cut -d' ' -f6 /proc/$$/stat > ` + dir + `/sid; [ -e ` + dir + `/conflict ] && { echo 'Error response from daemon: Conflict. The container name "/x" is already in use by container "y".' >&2; exit 1; }
  if [ -e ` + dir + `/other ]; then echo another > ` + dir + `/label; else echo "$5" | cut -d= -f2 > ` + dir + `/label; fi
  echo 'killed' >&2; exit 137 ;;
container) echo "` + id + ` $(cat ` + dir + `/label)" ;;
esac
`
	if err := testutil.WriteExecutable(fake, []byte(body)); err != nil {
		t.Fatal(err)
	}
	b := &DiskBuilder{Docker: fake}
	err := b.docker(context.Background(), "run", "--rm", "img")
	raw, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if err == nil || len(lines) != 3 || !strings.HasPrefix(lines[0], "create --name "+containerPrefix+"-") || !strings.Contains(lines[0], " --label "+runLabel+"=") ||
		!strings.HasPrefix(lines[1], "container inspect ") || lines[2] != "rm --force "+id {
		t.Errorf("%v: ran %q", err, raw)
	}
	if sid, _ := os.ReadFile(filepath.Join(dir, "sid")); strings.TrimSpace(string(sid)) == fmt.Sprint(mustSid(t)) {
		t.Errorf("the create runs in this session (%s)", sid)
	}
	// Another build's container of the name (loopName's): inspected, left.
	for _, f := range []string{"other", "conflict"} {
		_ = os.Remove(log)
		if err := os.WriteFile(filepath.Join(dir, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		err := b.dockerNamed(context.Background(), loopName, "run", "--rm", "img")
		if raw, _ := os.ReadFile(log); err == nil || strings.Contains(string(raw), "\nrm --force") {
			t.Errorf("%s: %v, removed another's container: %q", f, err, raw)
		}
		if f == "conflict" && !errors.Is(err, errNameInUse) {
			t.Errorf("conflict: %v", err)
		}
	}
}

// mustSid is this process's session id.
func mustSid(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skip("no /proc")
	}
	// The fields after the command's closing parenthesis: state, ppid, pgrp, session.
	f := strings.Fields(string(raw[strings.LastIndexByte(string(raw), ')')+1:]))
	n, _ := strconv.Atoi(f[3])
	return n
}

// A disk build waits while another build's auroraboot holds the host's one name (whatever process
// or namespace runs it), says so once over several tries, naming the container and its fix, and
// gives up with its context without removing that container; once the name is free it builds.
func TestDiskBuilderWaitsForAnotherBuildsContainer(t *testing.T) {
	b, log := fakeBuilder(t)
	b.loopPoll = time.Millisecond
	free := filepath.Join(t.TempDir(), "free")
	t.Setenv("FAKE_BUSY", free)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { // cancelled once three tries met the name taken
		for ctx.Err() == nil {
			if raw, _ := os.ReadFile(log); strings.Count(string(raw), "create --name stowage-disks-loop ") >= 3 {
				cancel()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	var said bytes.Buffer
	b.Stderr = &said
	req := DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500, Formats: []string{"raw"}, Base: "notes-1.0.0"}
	_, cleanup, err := b.Build(ctx, req)
	cleanup()
	if !errors.Is(err, context.Canceled) { // cancelled between tries, or during one
		t.Fatalf("Build while the name is held = %v", err)
	}
	if n := strings.Count(said.String(), "waiting for another disk build on this host: its container stowage-disks-loop holds the name (running; `docker rm --force stowage-disks-loop` if its build is gone)"); n != 1 {
		t.Errorf("said %d times: %q", n, said.String())
	}
	if strings.Contains(said.String(), "is already in use by container") || strings.Contains(said.String(), "docker run --help") {
		t.Errorf("the daemon's refusal reached the operator at each try: %q", said.String())
	}
	if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "rm --force") {
		t.Errorf("removed another build's container:\n%s", raw)
	}
	if err := os.WriteFile(free, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	b.Stderr = io.Discard
	_, cleanup, err = b.Build(context.Background(), req)
	defer cleanup()
	if err != nil {
		t.Fatalf("Build once the name is free = %v", err)
	}
}

// A holder of the name that no longer runs (exited, dead, or made and never started past the
// bound) is refused at once, naming its removal: no build will free the name.
func TestDiskBuilderRefusesAStaleHolderOfTheName(t *testing.T) {
	for _, state := range []string{"exited", "dead", "created", "removing", "paused"} {
		want := "is " + state + " and holds the name every disk build takes: `docker rm --force stowage-disks-loop`, then run again"
		b, _ := fakeBuilder(t)
		b.loopPoll, b.loopStale = time.Millisecond, 5*time.Millisecond
		t.Setenv("FAKE_BUSY", filepath.Join(t.TempDir(), "never"))
		t.Setenv("FAKE_STATE", state)
		req := DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500, Formats: []string{"raw"}, Base: "notes-1.0.0"}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, cleanup, err := b.Build(ctx, req)
		cleanup()
		cancel()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", state, err)
		}
	}
}

// A build cancelled while its auroraboot runs removes its own container, by the id its create
// printed: never another build's that took the name since.
func TestDiskBuilderCancelledRemovesItsOwnContainer(t *testing.T) {
	b, log := fakeBuilder(t)
	t.Setenv("FAKE_HANG", "1")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for ctx.Err() == nil {
			if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "start --attach 1111") {
				cancel()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	req := DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500, Formats: []string{"raw"}, Base: "notes-1.0.0"}
	_, cleanup, err := b.Build(ctx, req)
	cleanup()
	cancel()
	if err == nil {
		t.Fatal("a cancelled build succeeded")
	}
	raw, _ := os.ReadFile(log)
	if !strings.Contains(string(raw), "rm --force "+strings.Repeat("1", 64)) || strings.Contains(string(raw), "rm --force stowage-disks-loop") {
		t.Errorf("removed:\n%s", raw)
	}
}

// The docker CLI's refusal of a name is found wherever it comes, after a long image pull too, and
// kept from the operator; a line of the container's own holding the same words is shown.
func TestConflictLinesFindsTheCLIsRefusal(t *testing.T) {
	t.Parallel()
	var shown bytes.Buffer
	c := &conflictLines{w: &shown}
	pull := strings.Repeat("a1b2c3d4e5f6: Downloading [=====>     ]  12.3MB/45.6MB\n", 200) // past any head buffer
	for _, chunk := range []string{pull, "auroraboot: name x is already in use by container y\n", "docker: Error response from daemon: Conf", "lict. The container name \"/stowage-disks-loop\" is already in use by container \"0123\".\n", "See 'docker run --help'.\n"} {
		if _, err := c.Write([]byte(chunk)); err != nil {
			t.Fatal(err)
		}
	}
	c.flush()
	if !c.conflict {
		t.Error("the refusal after a long pull was not found")
	}
	if strings.Contains(shown.String(), "Error response from daemon: Conflict") || !strings.HasSuffix(shown.String(), "auroraboot: name x is already in use by container y\n") {
		t.Errorf("shown %q", shown.String()[len(shown.String())-200:])
	}
	// None: no conflict.
	c = &conflictLines{}
	_, _ = c.Write([]byte("pulling\nok\n"))
	if c.flush(); c.conflict {
		t.Error("a conflict found in none")
	}
}

// Different holders of the name one after another, each seen not running once, never add up to
// a stale one: the bound is one container's. A carriage-return progress line reaches the operator
// as it comes.
func TestDiskBuilderStaleIsOneContainers(t *testing.T) {
	b, _ := fakeBuilder(t)
	b.loopPoll, b.loopStale = time.Millisecond, 5*time.Millisecond
	free := filepath.Join(t.TempDir(), "free")
	t.Setenv("FAKE_BUSY", free)
	t.Setenv("FAKE_STATE", "created")
	t.Setenv("FAKE_HOLDER_EACH", "1") // a new holder at each look
	go func() { time.Sleep(50 * time.Millisecond); _ = os.WriteFile(free, nil, 0o600) }()
	req := DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500, Formats: []string{"raw"}, Base: "notes-1.0.0"}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, cleanup, err := b.Build(ctx, req)
	defer cleanup()
	if err != nil {
		t.Fatalf("holders one after another refused as one stale: %v", err)
	}
	var shown bytes.Buffer
	c := &conflictLines{w: &shown}
	_, _ = c.Write([]byte("40%\r"))
	if shown.String() != "40%\r" {
		t.Errorf("a progress redraw held back: %q", shown.String())
	}
}

// The step growing the persistent partition runs when it is the disk's last partition (yip grows
// that one) and the disk has more than 16 MiB after it.
func TestTheExpandStepGrowsTheLastPartitionAlone(t *testing.T) {
	t.Parallel()
	var doc struct {
		Stages map[string][]struct {
			If string `yaml:"if"`
		} `yaml:"stages"`
	}
	tmpl, err := files.ReadFile("files/system/oem/01_NAME_expand.yaml")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := render("expand", string(tmpl), params)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	steps := doc.Stages["notes.expand"]
	if len(steps) != 2 || strings.Count(steps[0].If, "/sys/") != 5 || strings.Count(steps[0].If, "blkid -L COS_PERSISTENT") != 1 {
		t.Fatalf("the expand step: %+v", steps)
	}
	for _, c := range []struct {
		name  string
		parts map[string][2]int // start, size
		total int
		grows bool
	}{
		{"last, space after", map[string][2]int{"vda1": {2048, 1000}, "vda4": {10000, 5000}}, 100000, true},
		{"last, 16 MiB after", map[string][2]int{"vda1": {2048, 1000}, "vda4": {10000, 5000}}, 15000 + 32768, false},
		{"last, more than 16 MiB after", map[string][2]int{"vda1": {2048, 1000}, "vda4": {10000, 5000}}, 15000 + 32769, true},
		{"another after", map[string][2]int{"vda4": {10000, 5000}, "vda5": {15000, 1000}}, 100000, false},
	} {
		sys := t.TempDir()
		write := func(p, v string) {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(sys, p)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(sys, p), []byte(v+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		write("block/vda/size", strconv.Itoa(c.total))
		for p, v := range c.parts {
			write("block/vda/"+p+"/start", strconv.Itoa(v[0]))
			write("block/vda/"+p+"/size", strconv.Itoa(v[1]))
		}
		if err := os.MkdirAll(filepath.Join(sys, "class/block"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(sys, "block/vda/vda4"), filepath.Join(sys, "class/block/vda4")); err != nil {
			t.Fatal(err)
		}
		script := strings.ReplaceAll(strings.Replace(steps[0].If, "blkid -L COS_PERSISTENT", "echo /dev/vda4", 1), "/sys/", sys+"/")
		err := exec.Command("sh", "-c", script).Run()
		if (err == nil) != c.grows {
			t.Errorf("%s: grows %v (%v)", c.name, err == nil, err)
		}
	}
}

// What the OS bundle relies on in the pinned releases, read in their source, copied in testdata:
// every boot fills the persistent paths without deleting or overwriting a newer file (rsync -u,
// no --delete), Kairos parks only unit symlinks to nothing (so the bundle parks its own files:
// 02_NAME_retire.yaml, in the initramfs stage, which runs chrooted in the system's root once the
// persistent paths are mounted, before systemd starts), kairos-init links grub2-editenv, yip grows a labelled partition only when
// it is the disk's last, and auroraboot sizes the recovery partition as disks.go computes it.
// Another release is refused until its source is read again and copied there.
func TestTheBundleMatchesItsReleasesContracts(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/kairos-" + KairosInitRelease + "-contracts.txt")
	if err != nil {
		t.Fatalf("%v: read Kairos %s's immucore, agent, kairos-init, yip's layout and auroraboot's sizing, check the bundle against them, and copy them there", err, KairosInitRelease)
	}
	tag, _, _ := strings.Cut(strings.TrimPrefix(Auroraboot, "quay.io/kairos/auroraboot:"), "@")
	for _, want := range []string{
		`_, err := CommandWithPath(fmt.Sprintf("rsync -aquAX %s %s", src, dst))`,
		"const staleUnitDir = \"etc/systemd/kairos-stale-units\"\n\tfor _, entry := range entries {\n\t\tname := entry.Name()\n\t\tif entry.Type()&os.ModeSymlink == 0 {\n\t\t\tcontinue",
		`If: "test -f /usr/bin/grub-editenv && ! test -e /usr/bin/grub2-editenv",`,
		"\"ln -s /usr/bin/grub-editenv /usr/bin/grub2-editenv\",",
		"## yip v1.27.1 pkg/plugins/layout.go", "} else if !isLast {", "skipping expansion: it would grow the last partition instead\", label, dev.Device)\n\t\t\t\treturn nil",
		"## auroraboot " + tag + " pkg/ops/rawDiskGeneration.go", "return uint(sourceSize + 200), nil", "return recoveryImageSize*2 + 150",
		"s.QuarantineStaleUnitsDagStep(g, herd.WithWeakDeps(cnst.OpMountBind))",
		"herd.WithWeakDeps(cnst.OpMountBaseOverlay, cnst.OpKcryptUnlock, cnst.OpMountOEM, cnst.OpMountBind, cnst.OpMountBind, cnst.OpCustomMounts, cnst.OpOverlayMount, cnst.OpQuarantineStaleUnits),",
		"data, err := bundled.EmbeddedConfigs.ReadFile(filepath.Join(\"cloudconfigs\", file.Name()))", "err = os.WriteFile(outputPath, data, 0644)",
		"Path:        \"/etc/cos/grub.cfg\",\n\t\t\t\t\tPermissions: 0644,\n\t\t\t\t\tOwner:       0,\n\t\t\t\t\tGroup:       0,\n\t\t\t\t\tContent:     bundled.GrubCfg,",
		"Content:     bundled.BootArgsCfg,",
		"\t\t\t\tchroot := internalUtils.NewChroot(s.Rootdir)\n\t\t\t\treturn chroot.RunCallback(func() error {\n\t\t\t\t\t_ = internalUtils.RunStage(\"initramfs\")",
	} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("the releases no longer hold %q: check the bundle against them", want)
		}
	}
	if imageExtraMiB != 200 || recoveryExtraMiB != 150 {
		t.Errorf("disks.go sizes the recovery partition otherwise than auroraboot %s", tag)
	}
}

// The datasource edit, run on kairos-init's own list: Scaleway's provider added last, Equinix
// Metal's gone; a list it does not read as expected fails the build.
func TestTheDatasourceEditOnKairosInitsList(t *testing.T) {
	t.Parallel()
	raw, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	df := string(raw)
	const head = "RUN set -e; f=/system/oem/00_datasource.yaml; \\\n"
	i := strings.Index(df, head)
	if i < 0 {
		t.Fatal("no datasource edit")
	}
	run := df[i+len("RUN "):]
	run = run[:strings.Index(run, "\n\n")]
	orig, err := os.ReadFile("testdata/kairos-init-" + KairosInitRelease + "/00_datasource.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, from, to string
		fails          bool
	}{
		{name: "kairos-init's"},
		{name: "scaleway there", from: `"maas"]`, to: `"maas", "scaleway"]`, fails: true},
		{name: "no packet", from: `"packet", `, to: "", fails: true},
		{name: "two lists", from: "providers:", to: "providers: []\n        providers:", fails: true},
	} {
		f := filepath.Join(t.TempDir(), "00_datasource.yaml")
		data := strings.Replace(string(orig), c.from, c.to, 1)
		if c.from != "" && data == string(orig) {
			t.Fatalf("%s: %q not in the list", c.name, c.from)
		}
		if err := os.WriteFile(f, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", "-c", strings.Replace(run, "f=/system/oem/00_datasource.yaml", "f="+f, 1)).CombinedOutput()
		if (err != nil) != c.fails {
			t.Errorf("%s: %v %s", c.name, err, out)
			continue
		}
		got, _ := os.ReadFile(f)
		if !c.fails && (!strings.Contains(string(got), `"config-drive", "maas", "scaleway"]`) || strings.Contains(string(got), "packet") || !strings.Contains(string(got), `"hetzner", "vultr"`)) {
			t.Errorf("the list after the edit:\n%s", got)
		}
	}
}

// The installer ISO embeds its config as SeedSlot bytes: the state size and the screen's console,
// then comment lines alone, which hold no template delimiter of auroraboot's.
func TestISOConfigIsTheSeedsRoom(t *testing.T) {
	b, _ := fakeBuilder(t)
	made, cleanup, err := b.Build(context.Background(), DiskRequest{Source: "r/notes-os@sha256:" + strings.Repeat("c", 64), Registry: "r", RootfsMiB: 3500,
		Formats: []string{"iso"}, Base: "notes-1.0.0"})
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	got, err := os.ReadFile(made.Files["iso"]) // the fake build-iso's ISO is its config
	if err != nil {
		t.Fatal(err)
	}
	head := fmt.Sprintf(isoConfig, StateMiB(3500))
	if len(got) != SeedSlot || !strings.HasPrefix(string(got), head) || strings.Trim(string(got[len(head):]), "#\n") != "" || strings.Contains(string(got), "[[[") {
		t.Errorf("the ISO's config, %d bytes, begins %q", len(got), got[:min(len(got), 200)])
	}
	if SeedSlot >= 2<<20 {
		t.Errorf("SeedSlot %d: Kairos's collector skips a file of 2 MiB", SeedSlot)
	}
}

// The host keys' script, run by a shell against a directory standing in for /etc/ssh and /run, with
// the real ssh-keygen: a P-384 key made once and kept, its public half made again from it when lost;
// the list names the keys there alone, the system's first; a key that cannot be made fails the
// script, the list written all the same.
func TestTheHostKeysScriptMakesAP384KeyOnceAndListsTheKeys(t *testing.T) {
	t.Parallel()
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("no ssh-keygen")
	}
	ctx := t.TempDir()
	if err := WriteContext(ctx, params); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(ctx, "files/usr/sbin/notes-sshd-hostkeys"))
	if err != nil {
		t.Fatal(err)
	}
	// failing makes no key but reads one (the real ssh-keygen's -y); broken does nothing at all.
	failing, broken := t.TempDir(), t.TempDir()
	if err := testutil.WriteExecutable(filepath.Join(failing, "ssh-keygen"), []byte("#!/bin/sh\ncase \" $* \" in *\" -t \"*) exit 1;; esac\nexec "+keygen+" \"$@\"\n")); err != nil {
		t.Fatal(err)
	}
	if err := testutil.WriteExecutable(filepath.Join(broken, "ssh-keygen"), []byte("#!/bin/sh\nexit 1\n")); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	etc, run := filepath.Join(root, "etc/ssh"), filepath.Join(root, "run")
	script := strings.ReplaceAll(strings.ReplaceAll(string(raw), "/etc/ssh", etc), "/run/notes-sshd-hostkeys.conf", filepath.Join(run, "notes-sshd-hostkeys.conf"))
	key := filepath.Join(etc, "ssh_host_ecdsa384_key")
	shWith := func(bin string) (string, error) {
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	sh := func(keygenFails bool) (string, error) {
		if keygenFails {
			return shWith(failing)
		}
		return shWith(filepath.Dir(keygen))
	}
	list := func() string {
		b, err := os.ReadFile(filepath.Join(run, "notes-sshd-hostkeys.conf"))
		if err != nil {
			t.Fatal(err)
		}
		var keys []string
		for line := range strings.Lines(string(b)) {
			if !strings.HasPrefix(line, "#") {
				keys = append(keys, strings.TrimPrefix(strings.TrimSpace(line), "HostKey "+etc+"/"))
			}
		}
		return strings.Join(keys, " ")
	}
	leftovers := func() {
		if m, _ := filepath.Glob(filepath.Join(etc, "*.new*")); len(m) > 0 {
			t.Errorf("left %v", m)
		}
		if m, _ := filepath.Glob(filepath.Join(run, "*.new")); len(m) > 0 {
			t.Errorf("left %v", m)
		}
	}
	for _, d := range []string{etc, run} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// No key at all, and none can be made: the script fails, the list names none (sshd's defaults).
	if out, err := sh(true); err == nil || !strings.Contains(out, "could not make the P-384 host key") || list() != "" {
		t.Errorf("none: %q %v, list %q", out, err, list())
	}
	leftovers()
	// The system's own keys: listed only once ssh-keygen reads them (sshd would log one it cannot
	// load), so one that holds no key is left out.
	own := func(name string) {
		if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", filepath.Join(etc, name)).CombinedOutput(); err != nil {
			t.Fatalf("%s: %s %v", name, out, err)
		}
	}
	own("ssh_host_ed25519_key")
	own("ssh_host_rsa_key")
	if err := os.WriteFile(filepath.Join(etc, "ssh_host_ecdsa_key"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A crash's leftovers are no key.
	for _, k := range []string{"ssh_host_ecdsa384_key.new", "ssh_host_ecdsa384_key.new.pub"} {
		if err := os.WriteFile(filepath.Join(etc, k), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := sh(false); err != nil || list() != "ssh_host_ecdsa384_key ssh_host_ed25519_key ssh_host_rsa_key" {
		t.Fatalf("made: %q %v, list %q", out, err, list())
	}
	leftovers()
	fp, err := exec.Command(keygen, "-l", "-f", key+".pub").Output()
	if err != nil || !strings.HasPrefix(string(fp), "384 SHA256:") || !strings.HasSuffix(strings.TrimSpace(string(fp)), "(ECDSA)") {
		t.Fatalf("not a P-384 key: %q %v", fp, err)
	}
	if st, err := os.Stat(key); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("the private key: %v %v", st, err)
	}
	private, _ := os.ReadFile(key)
	// Run again, or its public half lost: the same key; a P-256 key there is never listed.
	if err := os.Remove(key + ".pub"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(etc, "ssh_host_ecdsa_key")); err != nil {
		t.Fatal(err)
	}
	own("ssh_host_ecdsa_key")
	for range 2 {
		if out, err := sh(false); err != nil || list() != "ssh_host_ecdsa384_key ssh_host_ed25519_key ssh_host_rsa_key" {
			t.Errorf("again: %q %v, list %q", out, err, list())
		}
		again, _ := os.ReadFile(key)
		fp2, err := exec.Command(keygen, "-l", "-f", key+".pub").Output()
		if !bytes.Equal(again, private) || err != nil || string(fp2) != string(fp) {
			t.Errorf("the key changed: %q %q %v", fp, fp2, err)
		}
	}
	leftovers()
	// A public half of another key (a run cut short before) is written again from the key.
	if err := os.WriteFile(key+".pub", []byte("ecdsa-sha2-nistp384 AAAAother\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := sh(false); err != nil {
		t.Errorf("stale: %q %v", out, err)
	}
	if fp2, err := exec.Command(keygen, "-l", "-f", key+".pub").Output(); err != nil || string(fp2) != string(fp) {
		t.Errorf("the stale public half stays: %q %v", fp2, err)
	}
	// A key that exists is never made again, even when ssh-keygen cannot make one.
	if out, err := sh(true); err != nil || list() != "ssh_host_ecdsa384_key ssh_host_ed25519_key ssh_host_rsa_key" {
		t.Errorf("kept: %q %v, list %q", out, err, list())
	}
	// ssh-keygen cannot run at all: no key is read, so none is listed (sshd's defaults), the key
	// kept, and the script fails.
	if out, err := shWith(broken); err == nil || !strings.Contains(out, "cannot be read") || list() != "" {
		t.Errorf("broken: %q %v, list %q", out, err, list())
	}
	if again, _ := os.ReadFile(key); !bytes.Equal(again, private) {
		t.Error("the key changed")
	}
	// A key sshd could not load is neither listed nor replaced.
	if err := os.WriteFile(key, []byte("not a key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := sh(false); err == nil || list() != "ssh_host_ed25519_key ssh_host_rsa_key" {
		t.Errorf("unreadable: %q %v, list %q", out, err, list())
	}
	if again, _ := os.ReadFile(key); string(again) != "not a key\n" {
		t.Error("an unreadable key was replaced")
	}
	leftovers()
	// The key gone, and none can be made: the others listed, the script failing.
	if err := os.Remove(key); err != nil {
		t.Fatal(err)
	}
	if out, err := sh(true); err == nil || list() != "ssh_host_ed25519_key ssh_host_rsa_key" {
		t.Errorf("not made: %q %v, list %q", out, err, list())
	}
	leftovers()
}

// What the bundle puts in the initrd: every file a dracut drop-in of its tree installs is in the
// tree, and the build checks the initrd it built carries it. The system image's check is left to
// immucore, by conditions naming the labels Kairos's entries boot, and the build checks the
// initrd carries immucore.
func TestTheBuildChecksWhatTheInitrdCarries(t *testing.T) {
	t.Parallel()
	ctx := t.TempDir()
	if err := WriteContext(ctx, params); err != nil {
		t.Fatal(err)
	}
	confs, err := filepath.Glob(filepath.Join(ctx, "files", "etc", "dracut.conf.d", "*.conf"))
	if err != nil || len(confs) == 0 {
		t.Fatalf("no dracut drop-in: %v", err)
	}
	var items []string
	for _, c := range confs {
		raw, err := os.ReadFile(c)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(raw)) {
			if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
				continue
			}
			m := regexp.MustCompile(`^install_items\+=" ([^"]+) "\n$`).FindStringSubmatch(line)
			if m == nil {
				t.Errorf("%s: %q is not an install_items line this test reads", filepath.Base(c), line)
				continue
			}
			for _, f := range strings.Fields(m[1]) {
				if _, err := os.Stat(filepath.Join(ctx, "files", f)); err != nil {
					t.Errorf("%s installs %s, which the bundle's tree does not hold", filepath.Base(c), f)
				}
				items = append(items, strings.TrimPrefix(f, "/"))
			}
		}
	}
	const dropIn = "usr/lib/systemd/system/systemd-fsck-root.service.d/50-notes-immucore.conf"
	if !slices.Contains(items, dropIn) {
		t.Fatalf("the initrd no longer carries the root check's drop-in: %v", items)
	}
	raw, err := os.ReadFile(filepath.Join(ctx, "files", dropIn))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(raw), "\n[Unit]\nConditionKernelCommandLine=!root=LABEL=COS_ACTIVE\nConditionKernelCommandLine=!root=LABEL=COS_PASSIVE\n") {
		t.Errorf("the drop-in does not leave the system image's check to immucore:\n%s", raw)
	}
	// The labels the drop-in names are those Kairos's boot entries other than the recovery's give
	// root= (its pinned grub.cfg and bootargs.cfg).
	grub, err := os.ReadFile("testdata/kairos-init-" + KairosInitRelease + "/grub.cfg")
	if err != nil {
		t.Fatal(err)
	}
	bootargs, err := os.ReadFile("testdata/kairos-init-" + KairosInitRelease + "/bootargs.cfg")
	if err != nil {
		t.Fatal(err)
	}
	var labels []string
	for _, m := range regexp.MustCompile(`(?m)^\s*set label=(\S+)$`).FindAllSubmatch(grub, -1) {
		if l := string(m[1]); l != "COS_SYSTEM" && !slices.Contains(labels, l) {
			labels = append(labels, l)
		}
	}
	if !slices.Equal(labels, []string{"COS_ACTIVE", "COS_PASSIVE"}) || !strings.Contains(string(bootargs), `set baseRootCmd="root=LABEL=$label cos-img/filename=$img"`) {
		t.Errorf("Kairos's entries boot root=LABEL= with %v: the drop-in names COS_ACTIVE and COS_PASSIVE", labels)
	}
	const immucore = "usr/bin/immucore"

	// The build's check, run by a shell over a fake lsinitrd listing the initrd's files.
	df, err := Dockerfile(params)
	if err != nil {
		t.Fatal(err)
	}
	run := regexp.MustCompile(`(?s)\nRUN (set -e; fail\(\) \{ echo "os bundle: \$\*" >&2; exit 1; \}; \\\n    \[ -f /boot/initrd \].*?rm /tmp/initrd\.lst)\n`).FindSubmatch(df)
	if run == nil {
		t.Fatal("the build's check of the initrd is not found")
	}
	dir := t.TempDir()
	initrd, list := filepath.Join(dir, "initrd"), filepath.Join(dir, "list")
	if err := os.WriteFile(initrd, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := testutil.WriteExecutable(filepath.Join(dir, "lsinitrd"), []byte("#!/bin/sh\n"+
		"if [ \"$1\" = -f ]; then echo \"ln -s /run/systemd/network/${HOOK:-zzzz-dracut-default}.network\"; exit 0; fi\ncat \""+list+"\"\n")); err != nil {
		t.Fatal(err)
	}
	script := strings.NewReplacer("/boot/initrd", initrd, "/tmp/initrd.lst", filepath.Join(dir, "lst")).Replace(string(run[1]))
	want := append([]string{"usr/lib/dracut/dracut-default.network", "var/lib/dracut/hooks/cmdline/99-networkd-config.sh", immucore}, items...)
	check := func(files []string, env ...string) string {
		var b strings.Builder
		for _, f := range files {
			fmt.Fprintf(&b, "-rw-r--r--   1 root     root          100 Dec  4 11:58 %s\n", f)
		}
		if err := os.WriteFile(list, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", script+"; echo ok")
		cmd.Env = append(os.Environ(), append(env, "PATH="+dir+":"+os.Getenv("PATH"))...)
		out, _ := cmd.CombinedOutput()
		return strings.TrimSpace(string(out))
	}
	if out := check(want); out != "ok" {
		t.Errorf("the build refuses an initrd carrying everything: %s", out)
	}
	for _, f := range want {
		out := check(slices.DeleteFunc(slices.Clone(want), func(g string) bool { return g == f }))
		if !strings.HasPrefix(out, "os bundle: the initrd does not carry "+f+":") {
			t.Errorf("without %s: %s", f, out)
		}
	}
	if out := check(want, "HOOK=10-dracut-default"); !strings.HasPrefix(out, "os bundle: the initrd's network hook no longer installs its default network as zzzz-dracut-default.network") {
		t.Errorf("a hook installing another network: %s", out)
	}
	if out := check(append(slices.DeleteFunc(slices.Clone(want), func(g string) bool { return g == immucore }), immucore+"d -> kairos")); !strings.HasPrefix(out, "os bundle: the initrd does not carry "+immucore+":") {
		t.Errorf("immucore under another name: %s", out)
	}
	if out := check(append(slices.Clone(want), "etc/kairos-release")); out != "os bundle: shapes.kairos.kairos_init: the initrd carries etc/kairos-release, whose version the release step writes after it: use kairos-init v4.9.3" {
		t.Errorf("an initrd carrying the version's file: %s", out)
	}
}

// The steps of the bundle's final stage that install Kairos and Docker from the archives — the
// long ones — read nothing of the project but its base and kairos-init pins: two projects pinning
// the same ones share their cached layers (a publisher's STOWAGE_RECIPE_CACHE=day). Each project's
// own steps come after them.
func TestBundleSharesItsInstallStepsAcrossProjects(t *testing.T) {
	t.Parallel()
	base, init := "ubuntu:26.04@sha256:"+strings.Repeat("a", 64), "quay.io/kairos/kairos-init:v4.9.3@sha256:"+strings.Repeat("b", 64)
	one, err := Dockerfile(Params{Name: "notes", Ctl: "notes-stow", Base: base, KairosInit: init, OSVersion: "1.2.0"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := Dockerfile(Params{Name: "atlas", Ctl: "at-stow", Base: base, KairosInit: init, OSVersion: "3.0.0",
		Packages: map[string]spec.HostPackage{"tcpdump": {Reason: "capture"}}, Modules: map[string]spec.KernelModule{"wireguard": {Reason: "vpn"}},
		KernelArgs: map[string]spec.HostValue{"mitigations": {Value: "auto", Reason: "r"}}})
	if err != nil {
		t.Fatal(err)
	}
	// The instructions, as BuildKit keys them: comments aside, continuations joined.
	steps := func(df []byte) []string {
		var out []string
		cur := ""
		for _, l := range strings.Split(string(df), "\n") {
			if t := strings.TrimSpace(l); cur == "" && (t == "" || strings.HasPrefix(t, "#")) {
				continue
			}
			cur += l + "\n"
			if !strings.HasSuffix(strings.TrimRight(l, " \t"), "\\") {
				out = append(out, cur)
				cur = ""
			}
		}
		return out
	}
	a, b := steps(one), steps(other)
	shared := 0
	for shared < len(a) && shared < len(b) && a[shared] == b[shared] {
		shared++
	}
	common := strings.Join(a[:shared], "")
	for _, step := range []string{"AS image\n", "apt-get install -y --no-install-recommends", "/kairos-init -s install", "docker-ce docker-ce-cli containerd.io docker-compose-plugin"} {
		if !strings.Contains(common, step) {
			t.Errorf("%q is not among the steps two projects share; the first that differs:\n%s", step, a[min(shared, len(a)-1)])
		}
	}
}

func TestEveryRenderedConstantIsInTheRecipe(t *testing.T) {
	t.Parallel()
	got := rendered()
	ty := reflect.TypeOf(Params{})
	for i := range ty.NumMethod() {
		m := ty.Method(i)
		if slices.Contains([]string{"Units", "Enabled", "Absent", "ManagedUplinks", "WiredUplinks", "Radios", "RadioLinks", "Manages", "OnlineWait", "Bridges", "BridgeOuts"}, m.Name) {
			continue // the project's: its node's inputs
		}
		if m.Type.NumIn() != 1 || m.Type.NumOut() != 1 {
			continue
		}
		var v string
		switch out := m.Func.Call([]reflect.Value{reflect.ValueOf(Params{})})[0].Interface().(type) {
		case string:
			v = out
		case []string:
			v = strings.Join(out, " ")
		default:
			continue
		}
		if i := slices.Index(got, m.Name); i < 0 || i%2 != 0 || got[i+1] != v {
			t.Errorf("Params.%s renders %q, which the bundle's recipe does not hold", m.Name, v)
		}
	}
}
