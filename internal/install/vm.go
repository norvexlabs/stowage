package install

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/spec"
)

// The Kairos VM shape. The OS bundle carries <short>-stow with the release as the bundle carries it
// (release.Manifest.EncodeBundled) and preloads the release's images. On the VM that <short>-stow
// installs the release from the preloaded images, brings the install up at every boot — upgrading
// it after an A/B upgrade brought a newer OS, going back when the VM booted the release the last
// upgrade replaced — and runs the host daemon the VM verbs talk to.

// ChannelVar records the channel a VM install follows for its updates.
const ChannelVar = "STOWAGE_CHANNEL"

// VMDir is the install directory on the VM: on the persistent partition, which an A/B upgrade
// keeps.
func VMDir(name string) string { return "/usr/local/" + name }

// BundledCtl is where the OS bundle carries the installer of the project whose short name is short.
func BundledCtl(short string) string { return "/usr/sbin/" + providers.Ctl(short) }

// RunDir is the host daemon's runtime directory, and Socket its socket in it.
func RunDir(name string) string { return "/run/" + name }

// Socket is the host daemon's socket.
func Socket(name string) string { return filepath.Join(RunDir(name), "host.sock") }

// The host daemon's app socket, which the services shapes.kairos.host_api names reach through
// their mount of AppDir at HostAppMount. HostTokenVar is the container's own token, which .env holds
// under the service's variable (spec.HostTokenVar). In the .env of an install whose release is an
// earlier Stowage's, HostTokenVar is the one token every service it names holds, until the upgrade.
const (
	HostTokenVar  = "STOWAGE_HOST_TOKEN"
	HostSocketVar = "STOWAGE_HOST_SOCKET"
	HostAppMount  = "/run/stowage-host"
	appSocketName = "app.sock"
)

// AppDir is the directory of the host daemon's app socket, which the services named mount.
func AppDir(name string) string { return filepath.Join(RunDir(name), "app") }

// AppSocket is the host daemon's app socket.
func AppSocket(name string) string { return filepath.Join(AppDir(name), appSocketName) }

// hostAPI is the services given the app socket, and the host directory they mount.
type hostAPI struct {
	services []string
	dir      string
}

// hostAPI is what the stack of a VM install gives the app socket; nothing elsewhere.
func (in *Installer) hostAPI() hostAPI {
	k := in.R.Spec.Shapes.Kairos
	if !in.O.Preloaded || k == nil || len(k.HostAPI.Services()) == 0 {
		return hostAPI{}
	}
	return hostAPI{services: k.HostAPI.Services(), dir: AppDir(in.R.Spec.Name)}
}

// secrets are the secrets an install generates: the spec's, the backup key of a release that runs
// backups, and on a VM, the app socket's token of each service that reaches the host daemon.
func (in *Installer) secrets() []spec.Secret {
	return append(slices.Clone(in.R.Spec.Secrets), in.ownSecrets()...)
}

// ownSecrets are the secrets an install generates for Stowage's own use, none of the spec's.
func (in *Installer) ownSecrets() []spec.Secret {
	out := in.backupSecret()
	for _, svc := range in.hostAPI().services {
		out = append(out, spec.Secret{Key: spec.HostTokenVar(svc), Gen: "hex32"})
	}
	return out
}

// generateMissing sets in env each secret of list it does not hold, and marks it in secrets.
func (in *Installer) generateMissing(env *EnvFile, list []spec.Secret, secrets map[string]bool) error {
	for _, sec := range list {
		if _, ok := env.Get(sec.Key); ok {
			continue
		}
		v, err := generate(in.O.rand(), sec.Gen)
		if err != nil {
			return fmt.Errorf("secret %s: %w", sec.Key, err)
		}
		env.Set(sec.Key, v)
		secrets[sec.Key] = true
	}
	return nil
}

// retiredToken reports whether k, of the .env an upgrade starts from, is a token of the app socket
// this release gives no service: one it no longer names, or an earlier Stowage's single one.
func (in *Installer) retiredToken(k string) bool {
	return (k == HostTokenVar || strings.HasPrefix(k, spec.HostTokenVar(""))) && !in.secretKey(k)
}

// SettingsFile is where a VM's cloud-config writes the settings of its first install.
func SettingsFile(name string) string { return "/etc/" + name + "/install.yaml" }

// InstallNetworkFile is where a VM's cloud-config writes, at every boot, the network `vm create`
// gave it (a NetConfig), for the host daemon to answer. The override's state is NetworkFile.
func InstallNetworkFile(name string) string { return "/etc/" + name + "/install-network.yaml" }

// VMHostsFile is where a VM's cloud-config writes, at every boot, the host records `vm create
// --add-host` gave, as /etc/hosts lines ("IP NAME"), for its installs to give the stack's containers
// (vmHosts) and the host daemon to answer.
func VMHostsFile(name string) string { return "/etc/" + name + "/hosts" }

// Settings are a VM's first install as its cloud-config gives them: what `install` takes from its
// flags, but no secret — a secret input is given over SSH, by `sudo <short>-stow install`.
type Settings struct {
	Channel   string            `yaml:"channel,omitempty"`
	TLS       string            `yaml:"tls,omitempty"`
	HTTPPort  int               `yaml:"http_port,omitempty"`
	HTTPSPort int               `yaml:"https_port,omitempty"`
	Inputs    map[string]string `yaml:"inputs,omitempty"`
	// Registry is the prefix the install reads its updates from, a mirror (--registry); RegistryCA
	// is the file on the VM holding the CA its certificate chains to (VMRegistryCA).
	Registry   string `yaml:"registry,omitempty"`
	RegistryCA string `yaml:"registry_ca,omitempty"`
	// AwaitSecrets: the first install waits for what `vm create` gives over SSH: its secrets
	// (`install --secrets`), or, with AwaitGiven, its secret inputs and TLS material (`install
	// --given`).
	AwaitSecrets bool `yaml:"await_secrets,omitempty"`
	// AwaitGiven tells the second wait from the first, as `given` or `byo`, the mode the install then
	// takes unless told otherwise. It is a file beside the settings (AwaitGivenFile), not a key: a disk
	// of another release decodes the settings strictly before it takes this release's OS.
	AwaitGiven string `yaml:"-"`
	// IPv6 turns IPv6 on for the stack's network (`vm create --ipv6`, as `install --ipv6`).
	IPv6 bool `yaml:"ipv6,omitempty"`
	// TuneProfile is the operator's tuning profile (`vm create --tune-profile`, as `install
	// --tune-profile`); the boot takes it before the first install records it.
	TuneProfile string `yaml:"tune_profile,omitempty"`
	// Release is the release the first install runs when the VM boots another release's disk (a
	// release that published none boots its channel's disk set): the first boot writes its OS
	// bundle into the passive slot and reboots into it, then installs. Absent, the OS's release.
	Release *OSRelease `yaml:"release,omitempty"`
}

// OSRelease is a release by its version and revision, its tag, and its OS bundle's digest.
type OSRelease struct {
	Version  string `yaml:"version"`
	Revision int    `yaml:"revision"`
	Tag      string `yaml:"tag"`
	OS       string `yaml:"os"`
}

// osSwitchFile records, on the persistent partition beside the install directory, the release
// whose OS bundle the first boot wrote: a boot finding it, still on another OS, stops instead of
// writing it again.
func osSwitchFile(dir string) string { return filepath.Clean(dir) + ".os-switch" }

// osUpgradeFile records, on the persistent partition beside the install directory, the release
// whose OS an `upgrade` before the first install wrote: a boot on that release's OS makes the first
// install of it, not of the release the settings name.
func osUpgradeFile(dir string) string { return filepath.Clean(dir) + ".os-upgrade" }

// newBaselineFile records, on the persistent partition beside the install directory, the release
// whose OS a `reset-db --new-baseline` wrote: the boot on that release's OS wipes the install's
// data and installs it (Upgrade with crossing), until it did.
func newBaselineFile(dir string) string { return filepath.Clean(dir) + ".new-baseline" }

// crossingAsked reports whether a reset-db --new-baseline asked this OS's release to cross a schema
// baseline. A mark naming another release is removed: its OS is not the one booted (the write
// failed, or the health gate went back), so no later boot of that release acts on it unasked. One
// naming this release stays until the crossing is made (crossed): a boot whose crossing failed
// tries it again, as the operator cannot ask it again from this OS. removed tells whether a mark
// was removed.
func (in *Installer) crossingAsked() (asked, removed bool, err error) {
	mark, m := newBaselineFile(in.O.Dir), in.R.Manifest
	if asked, err := markNames(mark, m.ProjectVersion, m.Revision); asked || err != nil {
		return asked, false, err
	}
	switch err := os.Remove(mark); {
	case errors.Is(err, os.ErrNotExist):
		return false, false, nil
	case err != nil:
		in.O.logf("warning: removing %s: %v", mark, err)
		return false, false, nil
	}
	return false, true, nil
}

// releaseMark is how a mark beside the install directory names a release: by version and
// revision, which an OS bundle's installer carries as a published release does (it carries no
// tag).
func releaseMark(version string, revision int) string {
	return fmt.Sprintf("%s %d", version, revision)
}

// markNames reports whether the mark at path names the release version at revision; an absent
// mark names none.
func markNames(path, version string, revision int) (bool, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(raw)) == releaseMark(version, revision), nil
}

// fellBackFromCrossing reports whether the install's release, version at revision, is one a
// reset-db --new-baseline crossed to from this OS's release: the boot into the crossed release
// fell back here, and the install keeps no release to go back to. A later OS is an upgrade.
func (in *Installer) fellBackFromCrossing(version, revision string) bool {
	raw, err := os.ReadFile(in.path(crossedFile))
	m := in.R.Manifest
	return err == nil && strings.TrimSpace(string(raw)) == fmt.Sprintf("%s %d %s %s", m.ProjectVersion, m.Revision, version, revision)
}

// crossingBoot reports whether the boot that runs now is the one a crossing was made in.
func (in *Installer) crossingBoot() bool {
	raw, err := os.ReadFile(in.path(crossingBootFile))
	return err == nil && sameBoot(strings.TrimSpace(string(raw)), in.O.bootID())
}

// crossed removes the mark of a crossing made.
func (in *Installer) crossed() error {
	if err := os.Remove(newBaselineFile(in.O.Dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// upgradedTo reports whether an upgrade before the first install wrote this OS's release: its mark
// names it. The mark lasts until that install is made (firstBoot, or the next boot finding an
// install), so a later first install follows the settings again.
func (in *Installer) upgradedTo() bool {
	m := in.R.Manifest
	ok, err := markNames(osUpgradeFile(in.O.Dir), m.ProjectVersion, m.Revision)
	if err != nil {
		in.O.logf("warning: %v", err)
	}
	return ok
}

// switchOS writes the OS bundle of the release the settings name into the passive slot and
// reboots into it; the boot after it makes the first install from that OS. A second boot still
// on another OS stops.
func (in *Installer) switchOS(ctx context.Context, st *Settings) error {
	o, m, t := &in.O, in.R.Manifest, st.Release
	if t.OS == "" || !strings.HasPrefix(t.OS, "sha256:") {
		return fmt.Errorf("%s: release.os %q is not a digest", cmp.Or(o.Settings, SettingsFile(in.R.Spec.Name)), t.OS)
	}
	mark := osSwitchFile(o.Dir)
	if done, err := markNames(mark, t.Version, t.Revision); err != nil {
		return err
	} else if done {
		return fmt.Errorf("this OS carries %s %s (revision %d) after %s's OS bundle was written and booted: the first install of %s %s stops (remove %s to write it again)",
			in.R.Spec.Name, m.ProjectVersion, m.Revision, t.Tag, in.R.Spec.Name, t.Version, mark)
	}
	if o.Host == nil {
		return errors.New("no host tool to write the OS bundle with")
	}
	prefix := cmp.Or(st.Registry, in.R.Spec.Registry.Prefix)
	src := fmt.Sprintf("%s/%s-os@%s", prefix, in.R.Spec.Name, t.OS)
	o.logf("this OS carries %s %s (revision %d); the first install runs %s (revision %d): writing its OS bundle %s, then rebooting into it",
		in.R.Spec.Name, m.ProjectVersion, m.Revision, t.Version, t.Revision, src)
	if err := writeAtomic(mark, strings.NewReader(releaseMark(t.Version, t.Revision)+"\n"), 0o600, nil); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	if err := writeOSBundle(ctx, in, o.Host, os.TempDir(), prefix, src, o.Log); err != nil {
		// Written again by the next boot.
		_ = os.Remove(mark)
		return err
	}
	o.logf("%s's OS is written: rebooting into it", t.Tag)
	if down, err := powerHost(ctx, o.Host, "reboot"); err != nil && !down {
		return err
	}
	return nil
}

// AwaitGivenFile is the file beside the settings at path holding Settings.AwaitGiven.
func AwaitGivenFile(path string) string { return path + ".given" }

// ReadSettings strictly decodes the settings file at path, and the file AwaitGiven comes from; nil
// when there is none.
func ReadSettings(path string) (*Settings, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var st Settings
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&st); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	mark, err := os.ReadFile(AwaitGivenFile(path))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	st.AwaitGiven = strings.TrimSpace(string(mark))
	return &st, nil
}

// applySettings takes the settings file's values where the run was given none: the flags, then
// --answers, win. A byo certificate or a secret input in it is refused: the cloud-config carries
// none.
func (in *Installer) applySettings(path string, st *Settings) error {
	o := &in.O
	if st.Channel != "" && !lint.ChannelName(st.Channel) {
		return fmt.Errorf("%s: channel %q is not a channel name", path, st.Channel)
	}
	switch {
	case !st.AwaitSecrets || o.NewSecrets:
	case st.AwaitGiven != "" && o.Given == nil:
		return fmt.Errorf("%s: the first install waits for the secret inputs and TLS material `vm create` gives over SSH: `sudo %s install --given FILE` gives them; the file lost, `--new-secrets` goes on without it, with the flags that give them again (--cert, --key, --ca, --client-ca, --answers)", path, in.R.Ctl())
	case st.AwaitGiven == "" && o.Secrets == nil:
		return fmt.Errorf("%s: the first install waits for its secrets (`vm create --secrets`): `sudo %s install --secrets FILE` gives them; without them it would generate new ones the backups do not match (--new-secrets does, the file lost)", path, in.R.Ctl())
	}
	// byo is named only beside a secrets export awaited, whose given section brings the certificate.
	if st.TLS == "byo" && !(st.AwaitSecrets && st.AwaitGiven == "") {
		return fmt.Errorf("%s: tls byo copies a certificate's private key: give it over SSH, with `sudo %s install --tls byo`", path, in.R.Ctl())
	}
	// Every mode's secrets: the mode is decided later, from the domains too.
	secret := map[string]bool{CloudflareTokenVar: true}
	for _, i := range in.R.Spec.Inputs {
		secret[i.Key] = secret[i.Key] || i.Secret
	}
	for _, k := range sortedKeys(st.Inputs) {
		if secret[k] {
			return fmt.Errorf("%s: %s is a secret input: give it over SSH, with `sudo %s install`", path, k, in.R.Ctl())
		}
	}
	o.Channel = cmp.Or(o.Channel, st.Channel)
	o.Registry, o.RegistryCA = cmp.Or(o.Registry, st.Registry), cmp.Or(o.RegistryCA, st.RegistryCA)
	// A certificate given decides the mode (byo), as without the file; so does a domain given
	// over the file's loopback mode. A domain over its HTTPS mode keeps that mode.
	domain := len(o.Domains) > 0
	for _, k := range in.domainKeys() {
		_, given := in.domainGiven(k)
		domain = domain || given
	}
	if o.Cert == "" && o.Key == "" && !(domain && st.TLS == Loopback) && o.TLS == "" && st.TLS != "" {
		o.TLS, o.modeFrom = st.TLS, "the VM's settings decide"
	}
	// A VM created to serve its own certificate never moves to another mode for lack of it.
	if st.AwaitGiven == "byo" && o.TLS == "" {
		o.TLS, o.modeFrom = "byo", "the VM's settings decide"
	}
	o.HTTPPort = cmp.Or(o.HTTPPort, st.HTTPPort)
	o.HTTPSPort = cmp.Or(o.HTTPSPort, st.HTTPSPort)
	if o.IPv6 == nil && st.IPv6 {
		o.IPv6 = &st.IPv6
	}
	if o.TuneProfile == nil && st.TuneProfile != "" {
		if err := (tuneProfileValue{&o.TuneProfile}).Set(st.TuneProfile); err != nil {
			return fmt.Errorf("%s: tune_profile %w", path, err)
		}
	}
	if len(st.Inputs) > 0 {
		answers := maps.Clone(st.Inputs)
		// Loopback chosen over the file serves no domain: the file's domains are not taken.
		if o.TLS == Loopback {
			for _, k := range in.domainKeys() {
				delete(answers, k)
			}
		}
		maps.Copy(answers, o.Answers)
		o.Answers = answers
	}
	return nil
}

// withSettings applies the settings file to a first install run by the operator, refusing it on an
// OS of another release than the one the settings name; an install that exists already keeps what
// it recorded.
func (in *Installer) withSettings() error {
	if _, err := os.Stat(in.path(envName)); err == nil {
		return nil
	}
	path := cmp.Or(in.O.Settings, SettingsFile(in.R.Spec.Name))
	st, err := ReadSettings(path)
	if err != nil || st == nil {
		return err
	}
	// One release decides the first install: the one the settings name, which the first boot
	// writes the OS of before it installs, unless an upgrade wrote this OS's since.
	if t := st.Release; t != nil && (t.Version != in.R.Manifest.ProjectVersion || t.Revision != in.R.Manifest.Revision) && !in.upgradedTo() {
		return fmt.Errorf("%s names %s %s (revision %d) as the first install, and this OS carries %s (revision %d): the boot writes that release's OS bundle and reboots into it (`journalctl -u %s` follows it); install once the VM runs it",
			path, in.R.Spec.Name, t.Version, t.Revision, in.R.Manifest.ProjectVersion, in.R.Manifest.Revision, in.R.Spec.Name+".service")
	}
	return in.applySettings(path, st)
}

// awaitPreload waits until the preload unit has loaded the release's images, which an install on
// the VM runs: an operator's `install` can come before the boot has loaded them (`vm create` names
// it as soon as the VM answers over SSH). `systemctl start` of the oneshot returns at once once it
// ran, waits for it while it runs, and runs it again when it failed. A host with no such unit (or
// no systemd) has no boot loading them, and nothing is waited for. The boot's own install never
// comes here: its unit is ordered after the preload unit.
//
// A preload that fails does not refuse by itself: it is logged and kept (preloadErr), and the
// install's check of the images (fetchImages) decides — every image loaded goes on, a missing one
// is refused naming the unit and its journal.
func (in *Installer) awaitPreload(ctx context.Context) error {
	unit := preloadUnit(in.R.Spec.Name)
	st, err := unitState(ctx, in.O.Host, unit)
	switch {
	case errors.Is(err, exec.ErrNotFound), err == nil && st == noBootUnit:
		return nil
	case err != nil && !in.systemdBooted(ctx):
		return nil // systemctl, but systemd is not the init system (a container): no boot loads them
	case err != nil:
		return err
	}
	if st == "failed" && in.allPreloaded(ctx) {
		in.O.logf("%s failed, but every image of the release is loaded: it is not run again (`journalctl -u %s` tells why it failed)", unit, unit)
		return nil
	}
	in.O.logf("waiting for %s (loading the release's images)…", unit)
	_, stop := in.O.wait("loading the release's images")
	_, err = in.O.Host.Run(ctx, Cmd{Args: []string{"systemctl", "start", unit}})
	stop()
	if err != nil {
		in.preloadErr = err
		in.O.logf("%s did not finish (%v): the install goes on if every image is loaded (`journalctl -u %s` tells why it failed)", unit, err, unit)
	}
	return nil
}

func preloadUnit(name string) string { return name + "-preload.service" }

// systemdBooted reports whether systemd runs the host (as sd_booted tells: /run/systemd/system is
// a directory).
func (in *Installer) systemdBooted(ctx context.Context) bool {
	_, err := in.O.Host.Run(ctx, Cmd{Args: []string{"test", "-d", "/run/systemd/system"}})
	return err == nil
}

// allPreloaded reports whether the engine holds every image of the release the OS preloads.
func (in *Installer) allPreloaded(ctx context.Context) bool {
	keys := in.R.Spec.ImageNames()
	for _, o := range in.R.ownImages() {
		keys = append(keys, o.key)
	}
	for _, k := range keys {
		if _, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"image", "inspect", "--format", "{{.Id}}", in.imageRef("", k)}}); err != nil {
			return false
		}
	}
	return true
}

// vmInstallReady is what the VM's `install` checks and waits for before anything else: that the
// install directory (or the nearest directory above it that exists) is writable (by root on the
// VM; euid tells which the refusal names), then the preload unit; a dry run checks the directory
// too, waits for nothing and says what a run would.
func (in *Installer) vmInstallReady(ctx context.Context, euid int, writable func(dir string) bool) error {
	dir := in.O.Dir
	for {
		if _, err := os.Stat(dir); err == nil || filepath.Dir(dir) == dir {
			break
		}
		dir = filepath.Dir(dir)
	}
	switch {
	case writable(dir):
	case euid == 0:
		return fmt.Errorf("%s is not writable, by root either (a read-only filesystem?): the install cannot be written there", dir)
	default:
		return fmt.Errorf("%s is not writable by this user: the VM's install runs as root, `sudo %s install`", dir, in.R.Ctl())
	}
	if in.O.DryRun {
		unit := preloadUnit(in.R.Spec.Name)
		if st, err := unitState(ctx, in.O.Host, unit); err == nil && st != noBootUnit && (st != "failed" || !in.allPreloaded(ctx)) {
			in.O.logf("%s is writable; a run would first wait for %s to load the release's images", dir, unit)
		} else {
			in.O.logf("%s is writable; a run would wait for no preload unit", dir)
		}
		return nil
	}
	return in.awaitPreload(ctx)
}

// dirWritable reports whether a file can be created in dir (created and removed at once).
func dirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".stowage-probe-*")
	if err != nil {
		return false
	}
	f.Close()
	return os.Remove(f.Name()) == nil
}

// waiting lists the secret inputs a first install needs that nothing gives: the boot cannot ask
// them, so the install waits for `sudo <short>-stow install`. A key that names no input is refused
// first.
func (in *Installer) waiting(ctx context.Context) ([]string, error) {
	o := &in.O
	mode, _, err := in.mode(ctx, "")
	if err != nil {
		return nil, err
	}
	if err := in.knownInputs(mode); err != nil {
		return nil, err
	}
	var out []string
	for _, i := range in.inputList(mode) {
		_, set := o.Set[i.Key]
		_, answered := o.Answers[i.Key]
		if i.Secret && i.Required && i.Default == "" && !set && !answered && in.inputEnv(i.Key) == "" {
			out = append(out, i.Key)
		}
	}
	return out, nil
}

// firstBoot makes the VM's first install from the settings file at path, when its cloud-config
// wrote one; without it, or while a secret input is missing, the VM waits for `sudo <short>-stow
// install`.
func (in *Installer) firstBoot(ctx context.Context, path string) error {
	o, ctl, m := &in.O, in.R.Ctl(), in.R.Manifest
	// The OS an upgrade before the first install wrote is, from its first boot, the OS a first
	// boot came to, as switchOS's is: the passive system holds no install, and the health gate
	// reads the switch's mark (switchedHere), which outlives the install. The upgrade's own mark
	// stays until the install is made.
	if in.upgradedTo() {
		if err := writeAtomic(osSwitchFile(o.Dir), strings.NewReader(releaseMark(m.ProjectVersion, m.Revision)+"\n"), 0o600, nil); err != nil {
			return err
		}
	}
	st, err := ReadSettings(path)
	if err != nil {
		return err
	}
	if st == nil {
		o.logf("%s holds no install yet, and no cloud-config gave %s: `sudo %s install` makes one", o.Dir, path, ctl)
		return nil
	}
	if t := st.Release; t != nil && (t.Version != in.R.Manifest.ProjectVersion || t.Revision != in.R.Manifest.Revision) {
		if !in.upgradedTo() {
			return in.switchOS(ctx, st)
		}
		o.logf("%s names %s; `upgrade` wrote this OS's %s (revision %d) since: the first install runs it", path, t.Tag, m.ProjectVersion, m.Revision)
	}
	if st.AwaitSecrets {
		if st.AwaitGiven != "" {
			o.logf("the first install waits for the secret inputs and TLS material the cloud-config never carries: `sudo %s install --given FILE` gives them", ctl)
			return nil
		}
		o.logf("the first install waits for its secrets, which the cloud-config never carries: `sudo %s install --secrets FILE` gives them", ctl)
		return nil
	}
	if err := in.applySettings(path, st); err != nil {
		return err
	}
	missing, err := in.waiting(ctx)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		o.logf("the first install needs %s, which the cloud-config never carries: `sudo %s install` asks for it", strings.Join(missing, ", "), ctl)
		return nil
	}
	o.logf("installing %s %s with the settings in %s", in.R.Spec.Name, in.R.Manifest.ProjectVersion, path)
	if err := in.Install(ctx); err != nil {
		return err
	}
	// Made: the mark says nothing of a later first install (the install removed), which follows
	// the settings.
	if err := os.Remove(osUpgradeFile(o.Dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		o.logf("warning: removing %s: %v", osUpgradeFile(o.Dir), err)
	}
	return nil
}

// Boot brings the VM's install up with the release this OS carries. With no install yet it makes
// the first one from the settings file the cloud-config wrote (firstBoot).
//
// An upgrade or a rollback a reboot stopped is finished first, by the install's own installer
// (see finishStopped). Then an install of this release comes up as a re-run of the install does.
// An install of the release the last upgrade replaced means the VM booted that release again (the
// A/B fallback): the install's own installer — the newer release's, which knows the newer schema —
// goes back, refusing as `rollback` does. An install that went back from this release stays as it
// is, brought up by its own installer (no upgrade loop). Any other install is upgraded to this
// release, after its own installer brought its stack up so the upgrade can dump the database.
// The install's own installer is run only when it carries the release the install runs, so a run
// never takes the same branch again.
func (in *Installer) Boot(ctx context.Context) (err error) {
	// A boot may change the install from its first step (a first boot's, an upgrade's, a
	// rollback's): a refusal it raises is a failure. touched: a step before boot-rollback removed
	// a mark (a removal that found none changed nothing).
	mutated, touched := true, false
	defer afterChange(&mutated, &err)
	defer in.dropStagedInputs()
	o := &in.O
	if _, err := os.Stat(filepath.Join(o.Dir, envName)); errors.Is(err, os.ErrNotExist) {
		return in.firstBoot(ctx, cmp.Or(o.Settings, SettingsFile(in.R.Spec.Name)))
	}
	// An install exists: the mark of an upgrade before it says nothing of a later first install.
	switch err := os.Remove(osUpgradeFile(o.Dir)); {
	case err == nil:
		touched = true
	case !errors.Is(err, os.ErrNotExist):
		o.logf("warning: removing %s: %v", osUpgradeFile(o.Dir), err)
	}
	// A mark of another release goes whichever way the boot goes.
	asked, removed, err := in.crossingAsked()
	if err != nil {
		return err
	}
	touched = touched || removed
	if asked {
		// This boot makes the crossing, or finishes one a reboot stopped: the health gate, after it,
		// judges it by its own deadline.
		if err := writeAtomic(in.path(crossingBootFile), strings.NewReader(o.bootID()+"\n"), 0o600, nil); err != nil {
			o.logf("warning: %v: the health gate judges this boot, which crosses a schema baseline, by deadline_s", err)
		}
	}
	env, err := in.open()
	if err != nil {
		return err
	}
	m := in.R.Manifest
	name, cur, rev, err := in.sameProject(env, m)
	if err != nil {
		return err
	}
	if in.prevIs(cur, rev) {
		if env, err = in.finishStopped(ctx); err != nil {
			return err
		}
		_, cur, rev = runs(env)
	}
	if isAt(m.ProjectVersion, m.Revision, cur, rev) {
		// The crossing switched .env: made, its start brought up again here, its mark's removal
		// failing or not.
		var cerr error
		if asked {
			cerr = in.crossed()
		}
		return errors.Join(cerr, in.Install(ctx))
	}
	kept, err := in.keptInstaller(ctx, name, cur, rev)
	if err != nil {
		return err
	}
	switch {
	case asked:
		o.logf("the install runs %s %s (revision %s); this OS carries %s (revision %d), which reset-db --new-baseline asked: wiping the data and installing it", name, cur, rev, m.ProjectVersion, m.Revision)
		// What the old release wipes is read under the upgrade's lock (upgradeRefusals).
		in.crossing = &crossing{version: cur, revision: rev}
		// What the reset-db gave for this release's boot is given to it, as Docker's crossing takes
		// --set; a refusal names the reset-db of the OS the VM goes back to that crosses again.
		var channel string
		if o.Set, channel, err = in.stagedInputs(); err != nil {
			return err
		}
		in.vmGives = bootGives(kept, verbNewBaseline, verbNewBaseline, crossedInputsSince, upgradeArgs(channel, m.ProjectVersion, needsUnordered(m, cur)),
			"upgrade it first to a release of its own schema baseline built with Stowage "+crossedInputsSince+" or later, then cross from there")
		if err := in.Upgrade(ctx); err != nil {
			return err
		}
		return in.crossed()
	case in.prevIs(m.ProjectVersion, strconv.Itoa(m.Revision)):
		o.logf("this OS carries %s %s (revision %d), which the install's last upgrade replaced: going back to it", name, m.ProjectVersion, m.Revision)
		err := o.exec(ctx, in.ctl(), []string{bootRollbackCmd, "--dir", o.Dir})
		// Its refusal (exit 3: its rollback check said no before it changed anything) is the
		// boot's when no step before it changed anything either (touched); else a failure. A
		// stopped run finished above leaves no previous release kept, so it never comes here.
		if code, ok := errors.AsType[ExitCode](err); ok && code == ExitRefused && !touched {
			mutated = false
			return err
		}
		return childFailed(in.ctl(), err)
	case in.leftByRollback(m.ProjectVersion, m.Revision):
		o.logf("the install went back from %s %s (revision %d), which this OS carries: it stays on %s (revision %s); upgrade to a later release, or remove %s to try this one again",
			name, m.ProjectVersion, m.Revision, cur, rev, in.path(FailedDir))
		return childFailed(in.ctl(), o.exec(ctx, in.ctl(), []string{bootCmd, "--dir", o.Dir}))
	}
	// An install of a later release with none kept to go back to: a crossing's (reset-db
	// --new-baseline), whose boot fell back to this OS. Only that release's OS runs it.
	if in.fellBackFromCrossing(cur, rev) {
		args, channel := osAgain(env, cur)
		return fmt.Errorf("the install runs %s %s (revision %s), after this OS's %s (revision %d), and keeps no release to go back to (a reset-db --new-baseline crossed to it): `%s %s`%s writes its OS again",
			name, cur, rev, m.ProjectVersion, m.Revision, in.R.Ctl(), args, channel)
	}
	o.logf("the install runs %s %s (revision %s); this OS carries %s (revision %d): upgrading", name, cur, rev, m.ProjectVersion, m.Revision)
	if err := childFailed(in.ctl(), o.exec(ctx, in.ctl(), []string{bootCmd, "--dir", o.Dir})); err != nil {
		return fmt.Errorf("bringing %s %s up before the upgrade: %w", name, cur, err)
	}
	// What the upgrade gave for this release's boot is given to it, as Docker's upgrade takes --set.
	var channel string
	if o.Set, channel, err = in.stagedInputs(); err != nil {
		return err
	}
	// A refusal names, in its reason (printed alone here), the upgrade the OS the VM goes back to
	// runs that reaches this release again, on the channel it was asked on.
	in.vmGives = bootGives(kept, "the upgrade", "upgrade", stagedInputsSince, upgradeArgs(channel, m.ProjectVersion, needsUnordered(m, cur)),
		"upgrade it first to a release built with Stowage "+stagedInputsSince+" or later that requires none")
	return in.Upgrade(ctx)
}

// bootGives is the command (verb with args, which run names in a reason) of the OS the VM goes
// back to — kept's, the release the install runs — that gives the boot into this release the
// inputs it adds: none when Stowage since did not build that OS yet (its verb gives no input),
// way then saying how to go on.
func bootGives(kept *keptRelease, run, verb, since, args, way string) *vmGiving {
	g := &vmGiving{run: run, cmd: verb + args, since: since}
	built := ""
	if kept != nil && kept.Manifest != nil {
		built = kept.Manifest.StowageVersion
	}
	if !stagedInputsBy(built, StowageVersion, since) {
		g.none = fmt.Sprintf("the OS the VM goes back to was built with Stowage %s, whose %s gives no input: %s", cmp.Or(built, "of no recorded version"), verb, way)
	}
	return g
}

// finishStopped finishes an upgrade or a rollback a reboot stopped, which PrevDir recording the
// release the install runs gives away: an upgrade that kept the running release but did not
// switch .env yet, or a rollback that switched .env but did not finish. In both the install's own
// installer — the older release's after the first, the newer's after the second — finishes it as
// `rollback` finishes a stopped one: the kept installer back, PrevDir removed, the stack up.
func (in *Installer) finishStopped(ctx context.Context) (*EnvFile, error) {
	o := &in.O
	o.logf("finishing the upgrade or rollback a reboot stopped")
	if err := childFailed(in.ctl(), o.exec(ctx, in.ctl(), []string{bootRollbackCmd, "--dir", o.Dir})); err != nil {
		return nil, fmt.Errorf("finishing the upgrade or rollback a reboot stopped: %w", err)
	}
	env, err := in.open()
	if err != nil {
		return nil, err
	}
	_, cur, rev := runs(env)
	if in.prevIs(cur, rev) {
		return nil, fmt.Errorf("%s still records the release the install runs after %s finished", in.path(PrevDir), in.ctl())
	}
	return env, nil
}

// BootRollback is the install's own installer going back at boot (boot-rollback): the database
// is brought up first, its first change, so the rollback check reads the schema the newer release
// left; a refusal after it is a failure. A database that does not come up fails the run: going
// back unchecked could leave a release on a schema it cannot read. Finishing a stopped run brings
// nothing up first, and its refusals stay refusals.
func (in *Installer) BootRollback(ctx context.Context) (err error) {
	// Starting the database is its first change: a refusal after it is a failure.
	var mutated bool
	defer afterChange(&mutated, &err)
	env, err := in.open()
	if err != nil {
		return err
	}
	if err := in.checkDocker(ctx); err != nil {
		return err
	}
	if _, cur, rev := runs(env); in.prevIs(cur, rev) {
		return in.rollback(ctx, true)
	}
	if svc := in.R.Spec.DB().Service; svc != "" {
		mutated = true
		if _, err := in.onNetworks(ctx, Cmd{Args: append(in.composeBase(), "up", "--detach", "--wait", svc), Env: env.Environ(in.O.environ()), Stream: in.O.Log}); err != nil {
			return fmt.Errorf("the database did not come up, so going back cannot be checked: %w", err)
		}
	}
	return in.rollback(ctx, true)
}

// leftByRollback reports whether the release the install's last rollback left, kept in FailedDir,
// is version at revision: booting it again must not upgrade to it again.
func (in *Installer) leftByRollback(version string, revision int) bool {
	env, err := ReadEnvFile(filepath.Join(in.path(FailedDir), envName))
	if err != nil {
		return false
	}
	_, v, rev := runs(env)
	return isAt(version, revision, v, rev)
}

// prevIs reports whether the release kept in PrevDir is version at revision.
func (in *Installer) prevIs(version, revision string) bool {
	st, err := in.readPrevState()
	return err == nil && st != nil && isAt(st.ProjectVersion, st.Revision, version, revision)
}
