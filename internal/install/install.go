package install

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/backup"
	"github.com/norvexlabs/stowage/internal/chown"
	"github.com/norvexlabs/stowage/internal/flock"
	"github.com/norvexlabs/stowage/internal/front"
	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tune"
	"github.com/norvexlabs/stowage/internal/ui"
)

// Options is one run of the installer.
type Options struct {
	Dir     string         // the install directory, holding compose.yaml and .env
	Ports   map[string]int // --ports: a route's loopback port
	Address string         // the loopback address ports bind to; first install only
	IPv6    *bool          // --ipv6: IPv6 on the stack's network; nil keeps the recorded choice
	// TuneProfile is --tune-profile: the operator's tuning profile (TuneProfileVar), "release"
	// to follow the release's again; nil keeps the recorded choice.
	TuneProfile *string
	// Interfaces is --interface: the NIC of this host playing a host.interfaces role, by role
	// (InterfaceVar), on a host Stowage does not own; "" removes the record.
	Interfaces map[string]string
	// TLS is the front's TLS mode (--tls); empty decides it from the domains given, or asks.
	TLS     string
	Domains map[string]string // --domains: a route's domain, sugar for its domain input
	// Cert and Key are a byo certificate chain and its key, copied into the install.
	Cert, Key string
	// CA is the CA a byo certificate chains to (--ca), PEM, copied into the install for
	// front.publish_ca.
	CA string
	// ClientCA is the CA file, PEM, the client certificates of the routes with client_auth chain
	// to (--client-ca), copied into the install; "none" removes the install's.
	ClientCA string
	// ACMECA is the ACME directory, an https URL, the front's issuer uses instead of Let's
	// Encrypt's (--acme-ca), recorded as ACMECAVar; "none" removes the record. ACMECARoot is the
	// root, PEM, that directory's TLS chains to (--acme-ca-root), copied into the install
	// (ACMERootFile); "none" removes the install's.
	ACMECA, ACMECARoot string
	// HTTPPort and HTTPSPort are the host ports a TLS front publishes; 0 is 80 and 443.
	HTTPPort, HTTPSPort int
	Registry            string // --registry: the prefix images are pulled from (a mirror); first install only
	// Login is the Docker client's login the installer reads a mirror with, and on Kubernetes
	// gives the cluster a mirror's pull Secret from; nil is the Docker client's own (its config,
	// DOCKER_CONFIG, its credential helpers).
	Login authn.Keychain
	// RegistryLogin is the login file --registry-login-file gave (Docker's install, `k8s install`
	// and `k8s upgrade`): a Docker config holding one auths entry; nil for none.
	RegistryLogin []byte
	// RegistryCA is a PEM file of the CA the registry's certificate chains to (--registry-ca), a
	// mirror's own: the installer's reads trust it, and an install records it (RegistryCAFile).
	RegistryCA string
	Offline    bool // images are already loaded: no login, no pull
	// Unordered lets `upgrade --version` move to a version a `command` scheme would order
	// (unorderedTo), which an install cannot run: the operator checked the order.
	Unordered bool
	// Preloaded: the images are the ones an OS bundle preloads, named by digest
	// (release.PreloadTag); an install on the Kairos VM shape. It implies Offline.
	Preloaded bool
	// BootIDFile is where the kernel publishes this boot's id, which a VM install's journal
	// entries follow the boot.started of; empty is /proc/sys/kernel/random/boot_id. Cos is where
	// Kairos marks the system it booted (<mode>_mode, upgrade_failure); empty is /run/cos. The
	// host daemon and the health gate read both from their Options too: they are set in one place.
	BootIDFile, Cos string
	// OEM is Kairos's OEM partition, where a disk's first-boot reset and its log are; empty is
	// /oem.
	OEM string
	// Channel is the channel a VM install follows for its updates, recorded at the first install.
	Channel string
	// Settings is the settings file a VM's first install takes its values from (SettingsFile when
	// empty).
	Settings string
	// LockWait is how long a run waits for the install's lifecycle lock another run holds; 0
	// refuses at once. The VM's boot waits, so an operator's short run never fails it.
	LockWait time.Duration
	DryRun   bool // check and print what would be written, write nothing
	// StatusValues: status --json --values adds the recorded values a configuration gives again.
	StatusValues bool
	NoProvision  bool // start the stack without running the provision hook
	Yes          bool // reset-db: wipe without asking
	// NewBaseline lets reset-db wipe an install of a release that runs another schema baseline
	// than this installer's release, and install this one: the only way across a baseline.
	NewBaseline bool
	// Self is the running installer, kept in the install as <short>-stow; empty keeps none.
	Self string
	// SelfExe is the running executable itself (/proc/self/exe), copied in Self's place: the file
	// at Self's path may have been replaced since the run started. Empty copies Self.
	SelfExe string
	Set     map[string]string
	Answers map[string]string
	// Secrets is a decrypted SecretsFile (--secrets) a first install takes its secrets from.
	// NewSecrets: a VM's first install generates its secrets though its settings wait for
	// exported ones (--new-secrets).
	Secrets    []byte
	NewSecrets bool
	// Given is what --given or --kit gives (useGiven): its inputs join Answers, and givenTLS is the
	// PEM the TLS options read when they name it (readPEM).
	Given    *Given
	givenTLS *GivenTLS
	// modeFrom says what set TLS when no flag did, as a clause ("the VM's settings decide"); empty
	// when a flag did or nothing has. acmeRootPEM is the ACME root ACMECARoot names when it is
	// exportACMERoot: an export's (takeExportFront).
	modeFrom    string
	acmeRootPEM []byte
	// kitWork is the work factor a kit is sealed at; zero is kit.WorkFactor (a test's lower one).
	kitWork int
	// Prompt asks for an input nothing else gave; nil takes its default.
	Prompt Prompter

	Getenv  func(string) string
	Environ []string
	Out     io.Writer // results: URLs, the dry-run file
	// Machine is the verb's standard output under --json, where its Result alone goes (Out is the
	// log then); nil without --json. An installer run for this one (upgrade --version) prints its
	// own Result there.
	Machine io.Writer
	Log     io.Writer // progress, docker output
	// term is the terminal Log is styled on, nil when it is plain (runlog.go).
	term   *runTerm
	Docker Tool
	// SSH is ssh, which the vm verbs reach a VM with (link).
	SSH  Tool
	Rand io.Reader
	// Exec runs an installer as a child: the installers a run starts (upgrade --version and a
	// revision's, a rollback's start, the VM boot's boot-rollback and boot), on this terminal when
	// nil, and a kept installer's `--help` reading its own payload (readsItself), whose output is
	// discarded and its run bounded when nil.
	Exec func(ctx context.Context, exe string, args []string) error
	// handLock, while set, is the lock file the installer exec runs is handed (flock.Hand).
	handLock *os.File
	// childFiles, while set, are the descriptors the installer exec runs inherits from 3 on
	// (childLogin).
	childFiles []*os.File
	// K8s is a run of `k8s`.
	K8s K8sOptions
	// PortFree and UDPPortFree replace the TCP and UDP port probes in tests.
	PortFree    func(host string, port int) bool
	UDPPortFree func(host string, port int) bool
	// HostAddrs replaces the host's addresses (L4 routes are probed and bound on them) in tests.
	HostAddrs func() []string
	// FrontChain replaces, in tests, the handshake that reads the chain the front serves at addr
	// for sni (handshakeChain).
	FrontChain func(ctx context.Context, addr, sni string) []*x509.Certificate
	// PortHolders replaces the addresses a refusal names (read from /proc/net) in tests.
	PortHolders func(protocol string, port int) []string
	// Firewall is the directory the VM's firewall includes runtime rules from, where every start
	// opens the front's ports (openPorts); empty opens none. Host runs host programs (nft): Args[0]
	// is the program.
	Firewall string
	Host     Tool
	// HostsFile is the VM's host records (VMHostsFile), which its starts give the stack's
	// containers; empty gives none (a Docker host's are its operator's).
	HostsFile string
	// Systemd is where a Docker install's units are written; empty is /etc/systemd/system.
	Systemd string
	// Euid replaces the run's effective user, NetworkdDir the host's networkd directory,
	// GatewayRun /run and SysNet /sys/class/net (the host's links), in tests (a Docker host's
	// network declarations, gateway.go and gatewayinput.go).
	Euid        func() int
	NetworkdDir string
	GatewayRun  string
	SysNet      string
	// Hostname replaces os.Hostname in tests (host-key's known_hosts line).
	Hostname func() (string, error)
	// FlushConntrack replaces the flush of the host's connection-tracking table in tests.
	FlushConntrack func() error
	// DeleteConntrack replaces the deletion of the entries of the host's connection-tracking table
	// that match in tests.
	DeleteConntrack func(match func(ctEntry) bool) (int, error)
	// Roots are the host's trusted CAs a byo chain is checked against; nil is the system's.
	Roots func() (*x509.CertPool, error)
	// Tune is the host tune reads and changes (`tune`, the containers' network settings, the
	// hint after a start); nil tunes nothing.
	Tune *tune.System
	// TunedAtBoot: the host tunes itself at each boot (a VM), so `tune` only reports.
	TunedAtBoot bool
	// SourceAddr is the address this machine reaches dst from; nil asks the system's routes.
	// LookupIP resolves a host name; nil is the system's resolver.
	SourceAddr func(dst netip.Addr) (netip.Addr, error)
	LookupIP   func(host string) ([]netip.Addr, error)
	// PublicAddr is this machine's public address, as a server on the internet sees it; nil asks
	// publicAddrURL.
	PublicAddr func(ctx context.Context) (netip.Addr, error)
	// InstallerImage reads the installer image of this installer's release, by the digest the
	// release manifest in the registry at prefix records; nil reads it there (releaseInstallerImage).
	InstallerImage func(ctx context.Context, prefix string) (string, error)
	// Platform is the platform (os/arch) this installer runs on; "" is the running program's
	// (hostPlatform).
	Platform string
}

// hostPlatform is the running program's platform, os/arch.
func hostPlatform() string { return runtime.GOOS + "/" + runtime.GOARCH }

// platform is the platform this installer runs on (Options.Platform).
func (o *Options) platform() string { return cmp.Or(o.Platform, hostPlatform()) }

// cos is where Kairos marks the system it booted.
func (o *Options) cos() string { return cmp.Or(o.Cos, kairosCos) }

// oem is Kairos's OEM partition's mount point.
func (o *Options) oem() string { return cmp.Or(o.OEM, oemDir) }

// kairosCos is the directory Kairos marks its boot's mode in (active_mode, recovery_mode,
// live_mode…).
const kairosCos = "/run/cos"

// bootID is this boot's id, as the kernel publishes it; empty when it cannot be read.
func (o *Options) bootID() string { return readBootID(cmp.Or(o.BootIDFile, kernelBootID)) }

// Installer installs and manages one release on Docker.
type Installer struct {
	R *Release
	O Options
	// keptSpecs holds recordedSpec's reads of the kept installer, by release ("name version
	// revision"): each read, and its error logged, once per run (keptCache makes it).
	keptSpecs *sync.Map
	// k8sHeld is what the release's Secret and its secret files' one held when k8sRecorded read them.
	k8sHeld struct {
		env   map[string]bool
		files map[string]string
	}
	// hosts are the VM's host records once read (hostsRead): vmHosts.
	hosts     []string
	hostsRead bool
	// allowApplied is the mark (heldMark) of the L4 allowlists this start applied: markAllowHeld.
	allowApplied string
	// removeDir: this run created the install directory before writing the install, so a failure
	// before .env removes it again.
	removeDir bool
	// hookUsers are the users the hooks' images run as, by reference, once read (hookUser).
	hookUsers map[string]string
	// gateway is the gateway record once read (readGateway): one read per run.
	gateway *gatewayCache
	// tuned is the host's tune.System once its engine read: one `docker info` per run.
	tuned *tune.System
	// setsWarned is the release this run warned of the sets only the VM's app socket feeds
	// (warnSocketFed).
	setsWarned *Release
	// networks is the digest of the stack's networks this start runs (NetworksFile), once read;
	// prevNetworks the last start's that came up, as takeNetworks read it (prevNetworksErr when it
	// could not); networksMoved is set once this start may have changed the engine's networks.
	networks, prevNetworks string
	prevNetworksErr        error
	networksMoved          bool
	byo                    *byoCert          // --tls byo: the operator's certificate, checked
	newCert                *byoCert          // a re-run's byo certificate, written before the stack comes up again
	answered               map[string]string // the form's answers, kept when it goes back to the TLS mode
	// recorded are the values an upgrade keeps, which an added input's default may name.
	recorded map[string]string
	// endingWait: the start under way ends the install's wait for its data (endWaitStart), its
	// readiness judged and its front started whatever the marker says; unjudged: the start under way does not
	// judge the stack's readiness (up), nor a start-first service's new container (startFirst).
	endingWait, unjudged bool
	// derived are the inputs the last inputs() gave their default naming another input (DerivedVar).
	derived map[string]bool
	// again: this run is a re-run of an install.
	again bool
	// unnamed is an openPorts run's warnings of NIC roles the VM names no NIC for (roleNames).
	unnamed *unnamedRoles
	// lockHeld is the lock file of the install's lifecycle lock while this run holds it (lockRun).
	lockHeld *os.File
	// noLoginFile: the run is not an install's on this host — a `k8s`, `vm` or `mirror` verb — and
	// reads no login file (heldLogin); k8sLogin is the login a Kubernetes run's
	// --registry-login-file gave (k8sTakeLogin), nil for none; k8sPulls is, per prefix k8sLogins
	// took the logins of, the login the release's pull Secret holds from a run before (nil for
	// none), which the run's reads of that prefix wait for. k8sRun: the run is a `k8s` verb's
	// (checkTarget).
	noLoginFile bool
	k8sLogin    *registryLogin
	k8sPulls    map[string]*registryLogin
	k8sRun      bool
	// boot is the disk set `vm create` boots (bootDisks).
	boot bootDisk
	// dropped is what an upgrade drops: inputs and hook returns the release removed.
	dropped removed
	// upgraded: Upgrade moved the install to this release (not a no-op, not a dry run).
	upgraded bool
	// nothing: the verb found nothing to do (the install already runs the release), its --json
	// result; delegated: an installer it ran did the verb, and printed the result (runChild).
	nothing, delegated bool
	// crossing makes Upgrade cross a schema baseline, wiping the data (reset-db --new-baseline).
	crossing *crossing
	// givenNothing: the run takes no flag, input or answer of its own — the VM's upgrade, which its
	// daemon checks (upgradeCheck) and its boot runs (Upgrade), and the VM's crossing (reset-db
	// --new-baseline) — so a refusal's fix names none (flagFix), but an input's on vmGives.
	givenNothing bool
	// vmGives, on the VM's upgrade and crossing, is the command that gives the inputs the release
	// adds to the boot into it (--set, --set-file, --answers), which a refusal of one names.
	vmGives *vmGiving
	// seeding: the run is vm seed's, whose refusal of a secret input on its command line says a
	// seed carries none (seedRefusal), where vm create's names its own way, and whose --tls byo
	// awaits its certificate over SSH (awaitOverSSH).
	seeding bool
	// outputs is the provision hook's outputs file of a release another Stowage built, whose spec
	// is read for its wipe alone (wipeOf).
	outputs string
	// preloadErr: the VM's preload unit failed when this run waited for it (awaitPreload).
	preloadErr error
	// goOn names the inputs review's choice to go on; empty is the install's.
	goOn string
	// remote: the install is decided from afar, for a VM (`vm create`): neither loopback nor byo
	// is offered.
	remote bool
	// restored is the SecretsFile O.Secrets gives (useSecrets); nil when none.
	restored *SecretsFile
	// exportAnswers are the inputs the export's given section gave that no flag or answer of the
	// run held, and exportACME its ACME directory taken where no flag gave one: fitExport fits
	// both to the mode once it is decided; said holds the lines sayOnce said in this run.
	exportAnswers map[string]string
	exportACME    *ExportFront
	said          map[string]bool
	// kube: the run drives a Kubernetes release, whose secrets are the spec's and its secret inputs
	// on Kubernetes (secretKey).
	kube bool
	// givenCA: the registry's CA is --registry-ca alone, never one recorded in a directory — the
	// commands that keep no install (k8s, mirror, vm create).
	givenCA bool
}

// input is one value a first install records, and its check beyond the .env rule.
type input struct {
	spec.Input
	check  func(string) error
	domain bool // a route's domain: on a terminal, never taken from the environment unseen
}

const envName = ".env"

// envPrev is the .env the stack last came up with before a re-run changed it; changingFile marks
// a change whose stack has not come up yet; installingFile marks a first install whose stack has
// not come up and been provisioned yet (written before .env, removed when a run finishes it).
const (
	envPrev        = ".env.prev"
	changingFile   = ".stowage-changing"
	installingFile = ".stowage-installing"
	// restoreAwaitedFile marks an install made again by --secrets that awaits its data (written
	// before .env by madeAgainRecords): its release runs backups (a restore loads them), or its hook
	// was given the old install's provision values. While it is there the hook does not run
	// (provisionUp) and no backup is taken; restore, provision or reset-db removes it.
	restoreAwaitedFile = ".stowage-restore-awaited"
	// madeAgainFile records an install made by --secrets, from another install's export: written
	// before .env, so every install that took an export says so (status's made_again).
	madeAgainFile = ".stowage-made-again"
	// volumesSplitFile marks an install a restore left with its volumes not whole (a swap that
	// failed, or a database swap whose outcome was not read): nothing brings the stack up, and no
	// backup is taken, until a restore again finishes.
	volumesSplitFile = ".stowage-volumes-split"
)

func (in *Installer) path(name string) string { return filepath.Join(in.O.Dir, name) }

// Install installs the release in O.Dir, or — when the directory already holds an install of the
// same release — finishes its setup (brings the stack up again). Nothing is written before every
// check passed.
func (in *Installer) Install(ctx context.Context) (err error) {
	var mutated bool
	defer afterChange(&mutated, &err)
	o := &in.O
	if o.Dir == "" {
		return errors.New("an install directory is required")
	}
	if err := checkDir(o.Dir); err != nil {
		return refuse("give --dir a directory name without one", "--dir %q: %w", o.Dir, err)
	}
	if err := in.R.checkFront(); err != nil {
		return err
	}
	if in.O.Preloaded {
		if err := bridgesFree(in.R.Spec, in.O.networkdDir(), in.O.Dir); err != nil {
			return err
		}
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return err
	}
	o.Dir = dir
	if _, err := os.Stat(in.path(envName)); err == nil {
		if err := in.foreignEnv(dir); err != nil {
			return err
		}
		if o.Secrets != nil {
			return refuse("leave out --secrets: a re-run keeps the install's secrets", "%s holds an install, which keeps its secrets: --secrets is for a first install (a machine made again)", dir)
		}
		return in.rerun(ctx)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if o.Secrets != nil {
		f, err := in.readSecrets(o.Secrets)
		if err != nil {
			return err
		}
		in.useSecrets(f)
		in.takeExportFront(f)
		if err := in.takeExportGiven(f, in.exportInputLeft(in.exportMode(f)), true, func(g *Given, flag string) error { return in.useGiven(g, flag, in.shape()) }); err != nil {
			return err
		}
		if err := in.byoWithoutCert(); err != nil {
			return err
		}
	}
	login, err := in.givenLogin()
	if err != nil {
		return err
	}

	if err := in.applyDomains(); err != nil {
		return err
	}
	if _, err := in.hook(); err != nil {
		return err
	}
	ca, err := in.registryCA()
	if err != nil {
		return err
	}
	clientCA, err := in.readClientCA()
	if err != nil {
		return err
	}
	acmeRoot, err := in.readACMECA()
	if err != nil {
		return err
	}
	// Everything is checked and decided first; nothing is pulled or written before. The host is
	// checked before anything is asked, so a refusal never comes after the operator answered a
	// form. With nothing to ask, every given input is checked before the host. Going back from the
	// form to the TLS mode checks the mode's ports again.
	if o.Prompt == nil {
		mode, _, err := in.mode(ctx, "")
		if err != nil {
			return err
		}
		in.fitExport(mode)
		if err := in.knownInputs(mode); err != nil {
			return err
		}
		if err := in.acmeVar(NewEnvFile(), mode); err != nil {
			return err
		}
		if _, err := in.inputs(ctx, in.inputList(mode), false); err != nil {
			return err
		}
	}
	if err := in.dirFree(dir); err != nil {
		return err
	}
	if err := in.checkDocker(ctx); err != nil {
		return err
	}
	var env *EnvFile
	var secrets map[string]bool
	var pub publish
	var mode string
	for {
		m, asked, err := in.mode(ctx, mode)
		if err != nil {
			return err
		}
		mode = m
		in.fitExport(mode)
		if err := in.knownInputs(mode); err != nil {
			return err
		}
		if pub, err = in.preflight(ctx, mode); err != nil {
			return err
		}
		env, secrets, err = in.decide(ctx, dir, mode, pub, asked)
		if errors.Is(err, ErrBack) {
			continue
		}
		if err != nil {
			return err
		}
		break
	}
	// Again after the form, which may have stayed open for a while.
	if err := in.dirFree(dir); err != nil {
		return err
	}
	if err := in.tlsFree(mode); err != nil {
		return err
	}
	if err := in.portsFree(pub); err != nil {
		return err
	}
	if err := in.l4Free(in.R.Spec.L4.Routes, func(k string) string { v, _ := env.Get(k); return v }, nil); err != nil {
		return err
	}
	in.recordInputKeys(env) // before a dry run prints it: what the run writes
	if o.DryRun {
		for _, k := range env.Keys() {
			v, _ := env.Get(k)
			fmt.Fprintf(o.Out, "%s=%s\n", k, in.shownValue(k, v, secrets))
		}
		in.loginDryRun(login)
		return nil
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		in.removeDir = true
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// Everything from here runs under the lock: another run may have installed here meanwhile,
	// and its files are its own. A refusal under it leaves the directory, empty but for the
	// lock's file, which the next install takes (dirFree).
	unlock, err := in.lockRun(ctx, env)
	if err != nil {
		return err
	}
	defer unlock()
	if err := in.dirFree(dir); err != nil {
		return err
	}
	mutated = true // the run writes the install from here
	// Until .env is written no install owns what this run wrote: a failure removes it.
	certWritten, caWritten, clientCAWritten, acmeRootWritten := false, false, false, false
	var records []string // madeAgainRecords' files this run wrote
	frontCAWritten := false
	unwritten := func(err error) error {
		switch {
		case in.removeDir:
			_ = os.RemoveAll(dir)
		default:
			if certWritten {
				_ = os.RemoveAll(in.path(TLSDir))
			}
			if caWritten {
				_ = os.Remove(in.path(RegistryCAFile))
			}
			if clientCAWritten {
				_ = os.RemoveAll(in.path(ClientCADir))
			}
			if acmeRootWritten {
				_ = os.RemoveAll(in.path(ACMERootDir))
			}
			_ = os.Remove(in.path(installingFile)) // written by this run, under its lock
			if frontCAWritten {
				_ = os.Remove(in.path(FrontCARestore))
				_ = os.Remove(in.path(FrontCANew))
			}
			for _, f := range records {
				_ = os.Remove(in.path(f))
			}
		}
		return err
	}
	var undoLogin func()
	if login != nil {
		// A login there before is replaced: a failure of the run before the images are fetched
		// with it puts it back (one this run wrote alone is removed), beside the directory the
		// failure may remove.
		var lerr error // not err: the deferred undo reads the run's
		if undoLogin, lerr = in.recordLogin(*login); lerr != nil {
			return unwritten(lerr)
		}
		defer func() { undoLoginOn(err, undoLogin, &in.O) }()
	}
	if err := in.fetchImages(ctx, env); err != nil {
		return unwritten(err)
	}
	undoLogin = nil // the images are fetched with it: kept
	in.recordInstaller(ctx, env)
	if err := in.writeCert(); err != nil { // it removes a tls/ it created; one it did not is not this run's
		return unwritten(err)
	}
	certWritten = in.byo != nil
	if clientCA != nil {
		// A file of that name there before is not this run's to remove.
		_, err := os.Lstat(in.path(ClientCADir))
		clientCAWritten = errors.Is(err, os.ErrNotExist)
	}
	if err := in.writeClientCA(clientCA, mode); err != nil {
		return unwritten(err)
	}
	// The export's root, given once the mode was decided (fitExport), after readACMECA.
	if acmeRoot == nil && o.ACMECARoot == exportACMERoot {
		if acmeRoot, err = clientCAs(o.acmeRootPEM); err != nil {
			return unwritten(fmt.Errorf("--secrets: front: acme_ca_root: %w", err))
		}
	}
	if acmeRoot != nil {
		// A file of that name there before is not this run's to remove.
		_, err := os.Lstat(in.path(ACMERootDir))
		acmeRootWritten = errors.Is(err, os.ErrNotExist)
		if err := in.writeACMERoot(acmeRoot, "", env); err != nil {
			return unwritten(err)
		}
	}
	if o.RegistryCA != "" {
		// A file of that name there before is not this run's to remove (it may be the CA given).
		_, err := os.Lstat(in.path(RegistryCAFile))
		caWritten = errors.Is(err, os.ErrNotExist)
		if err := writeAtomic(in.path(RegistryCAFile), bytes.NewReader(ca), 0o644, nil); err != nil {
			return unwritten(err)
		}
	}
	// .env first: once it exists the directory is this install's, and a re-run finishes it. The
	// marker before it: an install .env tells is not done until the stack came up, provisioned.
	// So is the record of a secrets export taken: the install that took it says so.
	if err := os.WriteFile(in.path(installingFile), nil, 0o600); err != nil {
		return unwritten(err)
	}
	// The records of an export taken and of the wait it begins, before .env: no install exists
	// without them, and they follow this first install alone.
	if records, err = in.madeAgainRecords(); err != nil {
		return unwritten(err)
	}
	// So is the front's local CA to place: a re-run, which makes none, places it.
	frontCAWritten = true
	if err := in.writeRestoredFrontCA(mode); err != nil {
		return unwritten(err)
	}
	if err := in.writeNewFrontCA("", mode); err != nil {
		return unwritten(err)
	}
	if err := in.writeEnv(env); err != nil {
		return unwritten(err)
	}
	o.logf("wrote %s", in.path(envName))
	if err := in.writeStack(env); err != nil {
		in.markInstall(err)
		return err
	}
	in.keepSelf()
	if err := in.start(ctx, env); err != nil {
		in.markInstall(err)
		return err
	}
	return nil
}

// publish is where the front listens on the host: in loopback mode each route's port on a loopback
// address, behind TLS ports "http" and "https" on every address.
type publish struct {
	addr  string
	ports map[string]int
	all   bool // probed on every address of the host, not only addr
	// unserved are the TLS front's ports (http, https) it records but nothing serves on in the
	// install's mode (frontServed): neither published nor checked.
	unserved map[string]bool
}

// frontServed reports which of the front's host ports, HTTP's and HTTPS's, something serves on in
// mode: both where the front serves a route behind TLS (its sites, and HTTP's redirect to them);
// HTTP alone in acme mode where it terminates TLS on L4 routes alone (Let's Encrypt's HTTP-01
// challenge for their certificates); neither in loopback mode or with no front route otherwise. It
// is the one rule of what the front opens: the VM's firewall opens, Docker publishes and an install
// checks free these alone, as an L4 route's port is opened while its service runs (l4Served).
func frontServed(f spec.Front, l4 []spec.L4Route, mode string) (http, https bool) {
	switch {
	case !f.Declared() || mode == Loopback:
		return false, false
	case len(f.Routes) > 0:
		return true, true
	}
	return mode == "acme" && slices.ContainsFunc(l4, spec.L4Route.Terminated), false
}

// l4Served reports whether something serves on an L4 route's port: the front, on a route it
// terminates TLS on (it listens there whatever its upstream); else the route's service, while its
// profiles are not all off (off), as Docker publishes a service's port only while it runs.
func l4Served(r spec.L4Route, off []string) bool {
	name, _, _ := strings.Cut(r.Upstream, ":")
	return r.Terminated() || !slices.Contains(off, name)
}

// frontServedPorts are the front's recorded host ports (get) something serves on in mode
// (frontServed), HTTP's then HTTPS's; none with no front or in loopback mode. A served one's value
// that is no TCP port is an error, the spec's port (frontPorts' rule) standing in for it; an
// unserved one's is never read.
func (in *Installer) frontServedPorts(mode string, get func(string) string) ([]int, error) {
	http, https := frontServed(in.R.Spec.Front, in.R.Spec.L4.Routes, mode)
	f := in.R.Spec.Front
	var out []int
	var errs []error
	for _, p := range []struct {
		served bool
		key    string
		spec   int
	}{{http, HTTPPortVar, cmp.Or(f.HTTPPort, 80)}, {https, HTTPSPortVar, cmp.Or(f.HTTPSPort, 443)}} {
		if !p.served {
			continue
		}
		v := get(p.key)
		n, ok := recordedPortOf(v)
		if !ok {
			errs = append(errs, fmt.Errorf("%s %q is not a TCP port", p.key, v))
			n = p.spec
		}
		out = append(out, n)
	}
	return out, errors.Join(errs...)
}

// unservedPorts are the TLS front's ports nothing serves on in mode (frontServed), for a publish's
// unserved.
func (in *Installer) unservedPorts(mode string) map[string]bool {
	http, https := frontServed(in.R.Spec.Front, in.R.Spec.L4.Routes, mode)
	out := map[string]bool{}
	if !http {
		out["http"] = true
	}
	if !https {
		out["https"] = true
	}
	return out
}

// preflight checks what the mode needs — its flags, a byo certificate, every port free — and
// returns where the front listens.
func (in *Installer) preflight(ctx context.Context, mode string) (publish, error) {
	o := &in.O
	if !in.R.Spec.HasFront() {
		return publish{}, in.l4Free(in.R.Spec.L4.Routes, in.given, nil)
	}
	if mode == Loopback {
		if o.HTTPPort != 0 || o.HTTPSPort != 0 {
			return publish{}, refusal("leave out --http-port and --https-port (loopback mode takes --ports)", errors.New("--http-port and --https-port are for TLS modes: loopback mode takes --ports"))
		}
	} else if len(o.Ports) > 0 || o.Address != "" {
		return publish{}, refusal("leave out --ports and --address (a TLS front takes --http-port and --https-port)", errors.New("--ports and --address are for loopback mode: a TLS front listens on --http-port and --https-port"))
	}
	in.byo = nil
	if err := in.tlsFree(mode); err != nil {
		return publish{}, err
	}
	if mode == "byo" {
		c, err := in.loadCert(ctx)
		if err != nil {
			return publish{}, err
		}
		in.byo = c
	}
	pub, err := in.publish(mode)
	if err != nil {
		return publish{}, err
	}
	if err := in.l4Clash(pub); err != nil {
		return publish{}, err
	}
	if err := in.portsFree(pub); err != nil {
		return publish{}, err
	}
	return pub, in.l4Free(in.R.Spec.L4.Routes, in.given, nil)
}

// given is the value --set, then --answers, gives the input key; empty when neither does.
func (in *Installer) given(key string) string {
	if v, ok := in.O.Set[key]; ok {
		return v
	}
	return in.O.Answers[key]
}

// l4Free refuses a port of routes a process of the host already holds, on any of its addresses or
// on the one a route is bound to (its bind input's value): a TCP port one listens on, a UDP port
// one is bound to. A route to a service on the host's network is probed where that service binds,
// over its protocol: the host's addresses and the loopback's. The addresses own says the stack holds
// the port on are not probed. The refusal names the addresses holding the port.
func (in *Installer) l4Free(routes []spec.L4Route, value func(string) string, own map[string]bool) error {
	if err := in.bindHere(routes, value); err != nil {
		return err
	}
	hosts := []string{"127.0.0.1", "::1"}
	for _, h := range in.O.hostAddrs() {
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	onHostNet := in.hostServices()
	var busy []string
	for _, r := range routes {
		free, on := in.O.portFree, hosts
		service, _, _ := strings.Cut(r.Upstream, ":")
		switch {
		case slices.Contains(onHostNet, service):
			// Published by no one: the service binds the addresses it chooses among the host's and
			// the loopback's, never the wildcard a local resolver's 127.0.0.53:53 keeps a bind from.
			if r.Protocol == "udp" {
				free = in.O.udpPortFree
			}
			// Nor the address the VM's own resolver has for itself.
			if in.O.Firewall != "" && !r.Terminated() {
				on = slices.DeleteFunc(slices.Clone(on), func(h string) bool { return h == kairos.ResolverAddr })
			}
		case r.Protocol == "udp":
			// Docker binds the wildcard, which a socket holding the port on any address
			// keeps from binding (a local resolver's 127.0.0.53:53).
			free, on = in.O.udpPortFree, []string{"0.0.0.0", "::"}
		}
		// A route bound to one address needs the port there alone: a socket holding it on every
		// address answers there too, over TCP, and keeps a bind to it from succeeding, over UDP.
		if a := bindAddr(r, value); a != "" {
			on = []string{a}
		}
		// An address the stack holds the port on already is its own (own, publishedPorts' keys).
		on = slices.DeleteFunc(slices.Clone(on), func(h string) bool { return heldOn(own, r, h) })
		if slices.ContainsFunc(on, func(h string) bool { return !free(h, r.Port) }) {
			b := fmt.Sprintf("%d (%s", r.Port, r.Name)
			if held := holdersOn(in.O.portHolders(r.Protocol, r.Port), on); len(held) > 0 {
				b += ", held on " + strings.Join(held, ", ")
			}
			busy = append(busy, b+")")
		}
	}
	if len(busy) > 0 {
		return refuse("free the ports, or bind the routes to another address (their bind input)", "port(s) %s already in use on this host: the project's L4 routes publish them", strings.Join(busy, ", "))
	}
	return nil
}

// l4Moved probes the port of each L4 route whose bind address the re-run's values (next) change,
// as a first install does, but where the stack holds it already.
func (in *Installer) l4Moved(ctx context.Context, env, next *EnvFile) error {
	was := func(k string) string { v, _ := env.Get(k); return v }
	now := func(k string) string { v, _ := next.Get(k); return v }
	var moved []spec.L4Route
	for _, r := range in.R.Spec.L4.Routes {
		if bindAddr(r, was) != bindAddr(r, now) || was(r.BindInput) != now(r.BindInput) {
			moved = append(moved, r)
		}
	}
	if len(moved) == 0 {
		return nil
	}
	out, err := in.Compose(ctx, env, nil, "ps", "--format", "json")
	if err != nil {
		return fmt.Errorf("compose ps: %w", err)
	}
	own, err := publishedPorts(out)
	if err != nil {
		return err
	}
	return in.l4Free(moved, now, own)
}

// holdersOn are the holders (portHolders) of a port a probe of the addresses on met: all of them
// when it probed a wildcard, which any of them keeps from binding; else those on a probed address
// or on every address.
func holdersOn(holders, on []string) []string {
	if slices.ContainsFunc(on, unspecified) {
		return holders
	}
	return slices.DeleteFunc(holders, func(h string) bool { return !slices.Contains(on, h) && !unspecified(h) })
}

// unspecified reports whether a is a wildcard address (0.0.0.0, ::).
func unspecified(a string) bool {
	ip, err := netip.ParseAddr(a)
	return err == nil && ip.IsUnspecified()
}

// heldOn reports whether own (publishedPorts' keys) holds r's port on host, an address of the host:
// there, or on every address.
// A wildcard is always probed: a socket holding the port on any address keeps Docker from binding
// it, and only the stack's own on that address is known. A route whose service runs on the
// host's network holds its port wherever it listens.
func heldOn(own map[string]bool, r spec.L4Route, host string) bool {
	if onHost(own, r) {
		return true
	}
	a, err := netip.ParseAddr(host)
	if err != nil || a.IsUnspecified() {
		return false
	}
	return own[fmt.Sprintf("%s/%d", r.Protocol, r.Port)] || own[fmt.Sprintf("%s/%s/%d", r.Protocol, a.Unmap(), r.Port)]
}

// hostKey is publishedPorts' key of a service running on the host's network.
func hostKey(service string) string { return "host:" + service }

// onHost reports whether r's service runs on the host's network (hostServices): it holds
// the route's port itself, on whatever address it listens on.
func onHost(own map[string]bool, r spec.L4Route) bool {
	service, _, _ := strings.Cut(r.Upstream, ":")
	return own[hostKey(service)]
}

// bindHere refuses an L4 route bound to an address this host does not have: Docker could not
// publish the port there.
func (in *Installer) bindHere(routes []spec.L4Route, value func(string) string) error {
	addrs := in.O.hostAddrs()
	if len(addrs) == 0 {
		return nil // the host's addresses are unknown: up says whether Docker can bind it
	}
	for _, r := range routes {
		a := bindAddr(r, value)
		if a == "" || hostHolds(addrs, a) {
			continue
		}
		return refuse("give "+r.BindInput+" an address of this host", "%s (%s, the L4 route %s's address) is not an address of this host", value(r.BindInput), r.BindInput, r.Name)
	}
	return nil
}

// hostHolds reports whether the host whose interfaces hold addrs answers on a: one of them, or an
// IPv4 loopback address when the host lists one (Linux answers on all of 127.0.0.0/8).
func hostHolds(addrs []string, a string) bool {
	want, err := netip.ParseAddr(a)
	if err != nil {
		return false
	}
	want = want.Unmap()
	return slices.ContainsFunc(addrs, func(h string) bool {
		b, err := netip.ParseAddr(h)
		if err != nil {
			return false
		}
		b = b.Unmap()
		return b == want || b.Is4() && b.IsLoopback() && want.Is4() && want.IsLoopback()
	})
}

func (in *Installer) publish(mode string) (publish, error) {
	if mode != Loopback {
		f := in.R.Spec.Front
		p, err := tlsPublish(cmp.Or(in.O.HTTPPort, f.HTTPPort, 80), cmp.Or(in.O.HTTPSPort, f.HTTPSPort, 443))
		if mode != "" { // vm create's: any TLS mode the VM's install may take
			p.unserved = in.unservedPorts(mode)
		}
		return p, err
	}
	addr, err := loopbackAddr(in.O.Address)
	if err != nil {
		return publish{}, err
	}
	ports, err := in.ports(in.R.Spec.Front.LoopbackPorts, in.O.Ports)
	return publish{addr: addr, ports: ports}, err
}

// tlsPublish is where a TLS front listens: Docker publishes on every address, so the ports are
// probed on each of this host's.
func tlsPublish(http, https int) (publish, error) {
	p := publish{addr: "127.0.0.1", all: true, ports: map[string]int{"http": http, "https": https}}
	for _, k := range []string{"http", "https"} {
		if v := p.ports[k]; v < 1 || v > 65535 {
			return publish{}, fmt.Errorf("--%s-port %d is not a TCP port", k, v)
		}
	}
	if http == https {
		return publish{}, fmt.Errorf("--http-port and --https-port are both %d", http)
	}
	// The front serves a moved HTTPS port in its container too, where 80 is its plain HTTP.
	if https == 80 {
		return publish{}, errors.New("--https-port 80: the front's plain HTTP port in its container; choose another")
	}
	return p, nil
}

// foreignEnv refuses a first install in dir, which holds a .env the installer did not write
// (readRecord): an install never replaces it, it goes in a directory of its own.
func (in *Installer) foreignEnv(dir string) error {
	_, err := readRecord(in.path(envName))
	if !isNotRecord(err) {
		return nil
	}
	return refuse(in.fixOn("give --dir a directory of the install's own (a new or empty one)", ""), "%s holds no install, and an install there would replace its .env: %w", dir, err)
}

// dirFree refuses a directory another run or project has taken: an install's .env, or a
// compose.yaml with none. Anything else is free: the lifecycle lock's file a refused first
// install left, in the directory it made, included.
func (in *Installer) dirFree(dir string) error {
	if err := in.foreignEnv(dir); err != nil {
		return err
	}
	if _, err := os.Stat(in.path(envName)); err == nil {
		return refuse("run the installer again: the run finishes that install", "%s now holds an install: run again to finish it", dir)
	}
	if _, err := os.Stat(in.path("compose.yaml")); err == nil {
		// The VM's install directory is its OS's: choosing another is no step of its verbs.
		return refuse(in.fixOn("choose another --dir", ""), "%s already holds a compose.yaml and no install of %s%s", dir, in.R.Spec.Name, in.fixOn(": choose another --dir", ""))
	}
	return nil
}

func (in *Installer) portsFree(p publish) error {
	var busy []string
	hosts := []string{p.addr}
	if p.addr == "127.0.0.1" {
		hosts = append(hosts, "::1") // localhost's other address, the one an IPv6 host tries first
	}
	if p.all {
		hosts = append(hosts, hostAddrs()...)
	}
	for _, k := range sortedKeys(p.ports) {
		if p.unserved[k] {
			continue
		}
		if slices.ContainsFunc(hosts, func(h string) bool { return !in.O.portFree(h, p.ports[k]) }) {
			busy = append(busy, fmt.Sprintf("%d (%s)", p.ports[k], k))
		}
	}
	if len(busy) == 0 {
		return nil
	}
	if p.all { // a TLS front
		return refuse(in.flagFix("choose free ports with --http-port and --https-port"), "port(s) %s already in use on this host%s", strings.Join(busy, ", "), in.flagFix(": choose others with --http-port and --https-port"))
	}
	return refuse(in.flagFix("choose free ports with --ports ROUTE=PORT"), "port(s) %s already in use on %s%s", strings.Join(busy, ", "), p.addr, in.flagFix(": choose others with --ports"))
}

// decide computes every value a first install records, and checks each can be recorded. It returns
// the file and which keys hold secrets.
func (in *Installer) decide(ctx context.Context, dir, mode string, pub publish, back bool) (*EnvFile, map[string]bool, error) {
	o, s := &in.O, in.R.Spec
	values, err := in.inputs(ctx, in.inputList(mode), back)
	if err != nil {
		return nil, nil, err
	}
	tls := mode != Loopback
	domains, err := in.routeDomains(mode, func(k string) string { return values[k] })
	if err != nil {
		return nil, nil, err
	}
	prefix := s.Registry.Prefix
	if o.Registry != "" {
		prefix = strings.TrimSuffix(o.Registry, "/")
	}
	env := NewEnvFile()
	env.Set("COMPOSE_PROJECT_NAME", projectName(s.Name, dir))
	env.Set("STOWAGE_NAME", s.Name)
	env.Set("STOWAGE_SHORT_NAME", s.Short())
	env.Set("STOWAGE_PROJECT_VERSION", in.R.Manifest.ProjectVersion)
	env.Set("STOWAGE_REVISION", strconv.Itoa(in.R.Manifest.Revision))
	env.Set("STOWAGE_REGISTRY", prefix)
	if s.HasFront() {
		env.Set("STOWAGE_TLS_MODE", mode)
	}
	// Always recorded, a service's port may bind to it; a TLS front publishes on every address, and
	// this one stays local.
	env.Set("STOWAGE_LOOPBACK_ADDRESS", cmp.Or(pub.addr, "127.0.0.1"))
	if o.Channel != "" {
		env.Set(ChannelVar, o.Channel)
	}
	in.frontVars(env, mode, pub, domains)
	if s.HasFront() {
		if err := in.acmeVar(env, mode); err != nil {
			return nil, nil, err
		}
	}
	in.tuneVar(env)
	if err := in.interfaceVars(env); err != nil {
		return nil, nil, err
	}
	in.acmeForward(nil, env)
	in.stowageImageVars(env, prefix)
	for _, k := range s.ImageNames() {
		env.Set(ImageVar(k), in.imageRef(prefix, k))
	}
	// Every safe default is recorded, so a shell export never relaxes one.
	for _, k := range sortedKeys(s.SafeDefaults) {
		v := s.SafeDefaults[k]
		if relaxed, ok := s.Front.LoopbackEnv[k]; ok && !tls {
			v = relaxed
		}
		env.Set(k, v)
	}
	secrets := map[string]bool{}
	for _, i := range in.inputList(mode) {
		if v, ok := values[i.Key]; ok {
			env.Set(i.Key, v)
			secrets[i.Key] = i.Secret
		}
	}
	recordDerived(env, in.derived)
	for _, sec := range in.secrets() {
		v := in.restoredSecret(sec.Key)
		if v == "" {
			if v, err = generate(o.rand(), sec.Gen); err != nil {
				return nil, nil, fmt.Errorf("secret %s: %w", sec.Key, err)
			}
		}
		env.Set(sec.Key, v)
		secrets[sec.Key] = true
	}
	// A rotation under way when the secrets were exported goes on from where it was.
	rotationVars(in.secrets(), func(k string) bool { _, ok := env.Get(k); return ok }, func(k, _ string) { env.Set(k, in.restoredSecret(k)); secrets[k] = true })
	acceptedVars(in.secrets(), func(k string) string { v, _ := env.Get(k); return v }, func(k, v string) { env.Set(k, v); secrets[k] = true })
	in.profilesVar(env)
	in.l4Vars(env)
	in.fileVars(env)
	return env, secrets, env.Check()
}

// rerun finishes the setup of an existing install of this release. What it was given — --set,
// --answers, --domains, the front's ports — changes what the install recorded first (changes):
// the changes are logged, the ports the install does not hold probed, then the stack is brought
// up again with them.
func (in *Installer) rerun(ctx context.Context) (err error) {
	var mutated bool
	defer afterChange(&mutated, &err)
	o := &in.O
	if given := slices.DeleteFunc(slices.Clone(firstInstallOnly), func(s firstInstallSetting) bool { return !s.given(o) }); len(given) > 0 {
		return firstInstallOnlyRefusal(given)
	}
	clientCA, err := in.readClientCA()
	if err != nil {
		return err
	}
	acmeRoot, err := in.readACMECA()
	if err != nil {
		return err
	}
	env, unlock, err := in.openLocked(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	wasACMECA, _ := env.Get(ACMECAVar)
	if err := in.sameRelease(ctx, env); err != nil {
		return err
	}
	// Before anything is recorded: nothing would come up to use it.
	if err := in.volumesSplit(); err != nil {
		return err
	}
	login, err := in.givenLogin()
	if err != nil {
		return err
	}
	in.again = true
	next, secrets, probe, err := in.changes(env)
	if err != nil {
		return err
	}
	if next != nil {
		if err := in.portsFree(probe); err != nil {
			return err
		}
	}
	if err := in.checkDocker(ctx); err != nil {
		return err
	}
	if next != nil {
		if err := in.l4Moved(ctx, env, next); err != nil {
			return err
		}
	}
	was, _ := env.Get("STOWAGE_TLS_MODE")
	mode := was
	if next != nil {
		mode, _ = next.Get("STOWAGE_TLS_MODE")
	}
	if mode == "byo" && in.newCert == nil {
		for _, f := range []string{"cert.pem", "key.pem"} {
			if _, err := os.Stat(filepath.Join(o.Dir, TLSDir, f)); err != nil {
				return fmt.Errorf("the install's certificate is missing: %w", err)
			}
		}
	}
	if next != nil {
		in.logChanges(env, next, secrets)
		in.acmeForward(env, next)
	}
	if o.DryRun {
		if next != nil {
			o.logf("%s holds this release: a run would record these changes and bring the stack up again", o.Dir)
		} else {
			o.logf("%s holds this release: a run would bring the stack up again", o.Dir)
		}
		in.loginDryRun(login)
		return nil
	}
	mutated = true // its marker, the images, the files: changes from here
	if unfinished, _, _ := in.firstInstall(); unfinished {
		// From here this run brings the stack up: it finishes the first install, or records why
		// not (a refusal or a dry run above leaves the marker as it was).
		in.markInstall(nil)
		defer func() {
			if err != nil {
				in.markInstall(err)
			}
		}()
	}
	var undoLogin func()
	if login != nil {
		var lerr error // not err: the deferred undo reads the run's
		if undoLogin, lerr = in.recordLogin(*login); lerr != nil {
			return lerr
		}
		defer func() { undoLoginOn(err, undoLogin, &in.O) }()
	}
	// The images the run's values run: a re-run choosing another image or turning a profile on
	// pulls it here, before anything it changes is recorded.
	if err := in.fetchImages(ctx, cmp.Or(next, env)); err != nil {
		return err
	}
	undoLogin = nil // the images are fetched with it: kept
	if err := in.writeNewCert(); err != nil {
		return err
	}
	if err := in.writeClientCA(clientCA, mode); err != nil {
		return err
	}
	if err := in.writeACMERoot(acmeRoot, wasACMECA, cmp.Or(next, env)); err != nil {
		return err
	}
	if err := in.writeNewFrontCA(was, mode); err != nil {
		return err
	}
	if next == nil {
		if err := in.writeStack(env); err != nil {
			return err
		}
		in.keepSelf()
		if err := in.cameUp(in.start(ctx, env)); err != nil {
			return err
		}
		in.leftByo(env)
		return nil
	}
	// .env.prev is the last .env that came up: a change that did not leaves it as it is, so a
	// secret input's old value — logged redacted — is never lost to a second try.
	if _, err := os.Stat(in.path(changingFile)); errors.Is(err, os.ErrNotExist) {
		if err := env.WriteFile(in.path(envPrev)); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if err := os.WriteFile(in.path(changingFile), nil, 0o600); err != nil {
		return err
	}
	in.recordInputKeys(next, env)
	if err := in.writeEnv(next); err != nil {
		return err
	}
	// No .env.prev under a change marker: the change before was an upgrade whose start did not
	// come up, and no values of this release ever did.
	before := fmt.Sprintf("%s holds the values the stack last came up with", in.path(envPrev))
	back := ": a re-run giving them goes back"
	switch {
	case !fileExists(in.path(envPrev)) && in.restoreAwaited():
		// The upgrade's start, while the install awaits its data, judged nothing: it came up
		// unjudged, or did not start.
		before = "no values of this release have come up judged yet: the install awaits its data, and the upgrade to it started its stack without judging it (or did not start it)"
		back = fmt.Sprintf(": what ends the wait judges them (%s); `%s rollback --dir %s` goes back to the release before, when it is kept", in.awaitedHint(), in.ctl(), o.Dir)
	case !fileExists(in.path(envPrev)):
		before = "no values of this release have come up yet (the upgrade to it did not)"
		back = fmt.Sprintf(": `%s rollback --dir %s` goes back to the release before, when it is kept", in.ctl(), o.Dir)
	}
	o.logf("recorded the changes in %s; %s", in.path(envName), before)
	recorded := func(err error) error {
		if err == nil {
			return nil
		}
		return fmt.Errorf("%w\nthe changes are recorded; %s%s", err, before, back)
	}
	if err := in.writeStack(next); err != nil {
		return recorded(err)
	}
	in.keepSelf()
	if err := in.cameUp(in.start(ctx, next)); err != nil {
		return recorded(err)
	}
	in.leftByo(next)
	return nil
}

// leftByo removes, once a re-run's stack came up outside byo, the certificate and key of the byo
// mode it left: the .env it replaced (.env.prev, kept while a change has not come up) recorded
// byo, so tls/ is the install's own.
func (in *Installer) leftByo(env *EnvFile) {
	if mode, _ := env.Get("STOWAGE_TLS_MODE"); mode == "byo" {
		return
	}
	prev, err := ReadEnvFile(in.path(envPrev))
	if err != nil {
		return
	}
	if mode, _ := prev.Get("STOWAGE_TLS_MODE"); mode != "byo" {
		return
	}
	if _, err := os.Stat(in.path(TLSDir)); err != nil {
		return
	}
	if err := os.RemoveAll(in.path(TLSDir)); err != nil {
		in.O.logf("%v: remove %s", err, in.path(TLSDir))
		return
	}
	in.O.logf("removed %s, which the front no longer reads", in.path(TLSDir))
}

// cameUp ends a re-run whose stack came up (err nil): the values it recorded are the ones
// .env.prev is taken from at the next change. While the install awaits its data no start judged
// the stack: the marker stays until the start that ends the wait (endWaitStart).
func (in *Installer) cameUp(err error) error {
	if err == nil && !in.restoreAwaited() {
		in.changeCameUp()
	}
	return err
}

// changeCameUp removes the change marker: the values .env records came up. A marker it cannot
// remove is only reported: the stack is up.
func (in *Installer) changeCameUp() {
	if err := os.Remove(in.path(changingFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		in.O.logf("%v: the next change keeps %s as it is", err, in.path(envPrev))
	}
}

// The first install's marker: empty while a run is under way (or after a reboot or a kill cut
// it: a re-run, or the VM's boot, finishes it); installFailed and why once a run failed, then
// stackUp when the stack had come up (the provision hook failed: `provision` finishes it).
const (
	installFailed = "failed: "
	stackUp       = "stack: up"
)

// provisionFailed is a provision hook's failure on a stack that came up.
type provisionFailed struct{ error }

func (e provisionFailed) Unwrap() error { return e.error }

// firstInstall reports whether the first install has not finished and, when the last run of it
// failed, why; up tells that its stack had come up.
func (in *Installer) firstInstall() (unfinished bool, failed string, up bool) {
	raw, err := os.ReadFile(in.path(installingFile))
	if err != nil {
		return false, "", false
	}
	first, rest, _ := strings.Cut(string(raw), "\n")
	return true, strings.TrimPrefix(first, installFailed), strings.TrimSpace(rest) == stackUp
}

// maxReason is the most bytes of an error a marker records.
const maxReason = 300

// reason is the first line of err, at most maxReason bytes, cut at a character's boundary.
func reason(err error) string {
	line, _, _ := strings.Cut(err.Error(), "\n")
	if len(line) <= maxReason {
		return line
	}
	cut := maxReason
	for cut > 0 && !utf8.RuneStart(line[cut]) {
		cut--
	}
	return line[:cut]
}

// markInstall records the first install's state in its marker: under way (err nil, or a run
// cancelled: a reboot or a stop), or failed and why. A marker it cannot write is only reported.
func (in *Installer) markInstall(err error) {
	body := ""
	if err != nil && !errors.Is(err, context.Canceled) {
		body = installFailed + reason(err) + "\n"
		if errors.As(err, new(provisionFailed)) {
			body += stackUp + "\n"
		}
	}
	if werr := writeAtomic(in.path(installingFile), strings.NewReader(body), 0o600, nil); werr != nil {
		in.O.logf("%v: status cannot tell how the first install went", werr)
	}
	if body != "" {
		in.installEvent(evInstallFailed, reason(err))
	}
}

// installEvent journals the end of a VM's first install run: finished, or failed and why.
func (in *Installer) installEvent(kind, why string) {
	if !in.O.Preloaded {
		return
	}
	m := in.R.Manifest
	rel := Version{m.ProjectVersion, m.Revision}
	j := &journal{dir: in.O.Dir, boot: bootRecord(&in.O, rel)}
	if _, err := j.append(Event{Kind: kind, Release: &rel, Reason: why}); err != nil {
		in.O.logf("the event journal: %v", err)
	}
}

// verbHint is `<short>-stow ARGS` as the operator runs it on this install: through sudo on the
// VM, with --dir on Docker.
func (in *Installer) verbHint(args string) string {
	if in.O.Preloaded {
		return fmt.Sprintf("sudo %s %s", in.R.Ctl(), args)
	}
	return fmt.Sprintf("%s %s --dir %s", in.ctl(), args, in.O.Dir)
}

// awaitedHint is how the operator gives an install made again its data, ctl the installer as run
// on the shape (with its trailing flags, as verbHint): on a release that runs backups, the old
// install's backup settings, then a restore of one of its backups, which its seal proves under the
// backup key the export gave; on one that does not, the data loaded by hand, then provision.
func awaitedHint(runsBackups bool, cmd func(args string) string) string {
	if runsBackups {
		return fmt.Sprintf("`%s` with the old install's destination, then `%s` loads a backup of it (with --unrecorded, unchecked, when the secrets file held no %s)",
			cmd("backup config"), cmd("restore OBJECT"), BackupKeyVar)
	}
	return fmt.Sprintf("load a backup of it by hand, then `%s`", cmd("provision"))
}

// awaitedHint is the package's awaitedHint for this install.
func (in *Installer) awaitedHint() string {
	return awaitedHint(providers.RunsBackups(in.R.Spec), in.verbHint)
}

// awaitingData refuses while the install awaits its data: made again by --secrets, not restored.
func (in *Installer) awaitingData() error {
	if !in.restoreAwaited() {
		return nil
	}
	return refuse(in.awaitedHint(), "%s was made again by --secrets and awaits its data: a backup of it now would store an empty machine", in.R.Spec.Name)
}

// restoreAwaited reports whether the install waits for its data before its provision hook runs.
func (in *Installer) restoreAwaited() bool { return fileExists(in.path(restoreAwaitedFile)) }

// frontWaits reports whether the stack starts without its front: the install awaits its data
// (restoreAwaited) and its backups hold the front's ACME account and certificates (frontACME).
// The restore that ends the wait puts them in the front's volume before the front first starts,
// so the front asks its ACME CA for none of those it had; a wait ended otherwise (provision,
// reset-db) starts the front as it ends.
func (in *Installer) frontWaits(env *EnvFile) bool {
	return in.restoreAwaited() && in.frontACME(env)
}

// endWait ends the wait of an install made again on the operator's word (provision), as a
// restore ends it: the marker goes first — a front that then runs is never held again, nor is
// its state overwritten by a later restore —, then the stack starts judged ready (endWaitStart) —
// a front the wait held with it, asking its CA for its certificates, as no restore brought them
// —, then run (the hook; nil: none) runs on it, and the change the unjudged starts left came up.
// A failure past the marker leaves an install no longer awaiting its data: its error names
// what runs again.
func (in *Installer) endWait(ctx context.Context, env *EnvFile, run func() error) error {
	held := in.frontWaits(env)
	if err := in.removeAwaited(); err != nil {
		return fmt.Errorf("%w: the install still awaits its data; remove it, then run provision again", err)
	}
	if held {
		in.O.logf("the wait for the install's data is over: starting the front, which waited for it, with the stack, judging its readiness")
	} else {
		in.O.logf("the wait for the install's data is over: starting the stack, judging its readiness")
	}
	if err := in.endWaitStart(ctx, env); err != nil {
		return fmt.Errorf("the wait for the install's data is over, but %w: `%s` starts the stack again and judges it, then `%s` provisions it", err, in.rerunHint(), in.verbHint("provision"))
	}
	if run != nil {
		if err := run(); err != nil {
			// The re-run, as after any re-run whose hook failed: its start and its hook end the
			// change the unjudged starts left (cameUp), which provision alone does not.
			return fmt.Errorf("%w\nthe wait for the install's data is over, the stack judged ready: `%s` starts it again and runs the hook", err, in.rerunHint())
		}
	}
	in.changeCameUp()
	return nil
}

// endWaitStart is the start that ends the install's wait for its data (restore, provision), its
// marker removed first: it judges the stack's readiness, and starts a front the wait held with it.
// The change the unjudged starts left is its caller's to end, once the hook ran too.
func (in *Installer) endWaitStart(ctx context.Context, env *EnvFile) error {
	in.endingWait = true
	defer func() { in.endingWait = false }()
	return in.up(ctx, env)
}

// rerunHint is the run of the installer that starts the stack again: `sudo <ctl> install` on the
// VM, the installer with --dir on Docker.
func (in *Installer) rerunHint() string {
	if in.O.Preloaded {
		return in.verbHint("install")
	}
	return fmt.Sprintf("%s --dir %s", in.ctl(), in.O.Dir)
}

// volumesSplit refuses while a restore left the volumes not whole.
// A mark that cannot be read counts as there.
func (in *Installer) volumesSplit() error {
	_, err := os.Lstat(in.path(volumesSplitFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return refuse("finish the restore (run it again, with --unrecorded if it had it), then run again", "a restore left %s's volumes half restored (%s): its services stay stopped until a restore again finishes", in.R.Spec.Name, in.path(volumesSplitFile))
}

// removeAwaited removes the restore-awaited marker: the data is in (a restore), or the stack
// came up judged and provisioned on the data the operator chose (provision). One it cannot remove
// is an error naming it.
func (in *Installer) removeAwaited() error {
	if err := os.Remove(in.path(restoreAwaitedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s could not be removed: %v", in.path(restoreAwaitedFile), err)
	}
	return nil
}

// installDone removes the first install's marker: its stack came up and the provision hook ran
// (or there is none, or --no-provision skipped it). A marker it cannot remove is only reported.
func (in *Installer) installDone() {
	err := os.Remove(in.path(installingFile))
	switch {
	case err == nil:
		in.installEvent(evInstallFinished, "")
	case !errors.Is(err, os.ErrNotExist):
		in.O.logf("%v: status reports the first install as not finished", err)
	}
}

// forgetChanges removes .env.prev and the change marker: an upgrade or a rollback switched the
// release, and values of another release are no way back.
func (in *Installer) forgetChanges() {
	for _, f := range []string{envPrev, changingFile} {
		if err := os.Remove(in.path(f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			in.O.logf("%v", err)
		}
	}
}

// copySelf keeps the running installer in the install as <short>-stow, the command that manages it.
func (in *Installer) copySelf() error {
	if in.O.Self == "" {
		return nil
	}
	dst := in.path(in.R.Ctl())
	if a, err := os.Stat(in.O.Self); err == nil {
		if b, err := os.Stat(dst); err == nil && os.SameFile(a, b) {
			return nil
		}
	}
	f, err := os.Open(cmp.Or(in.O.SelfExe, in.O.Self))
	if err != nil {
		return err
	}
	defer f.Close()
	// The copy must carry this run's release: it is what manages the install from now on.
	return writeAtomic(dst, f, 0o755, func(tmp string) error {
		files, err := payload.Read(tmp)
		if err != nil {
			return err
		}
		r, err := Load(files)
		if err != nil {
			return err
		}
		if m, want := r.Manifest, in.R.Manifest; m.Name != want.Name || m.ProjectVersion != want.ProjectVersion || m.Revision != want.Revision {
			return fmt.Errorf("%s carries %s %s (revision %d), not %s %s (revision %d)", in.O.Self, m.Name, m.ProjectVersion, m.Revision, want.Name, want.ProjectVersion, want.Revision)
		}
		return nil
	})
}

// keepSelf is copySelf for an install or a re-run: a failure is reported, not fatal — the
// stack starts, and an upgrade refuses until an installer is kept.
func (in *Installer) keepSelf() {
	if err := in.copySelf(); err != nil {
		in.O.logf("the installer could not be kept in the install (%v): an upgrade needs it, `%s --dir %s` keeps it", err, in.O.Self, in.O.Dir)
	}
}

// start brings the stack up, then runs the provision hook — idempotent, so a re-run runs it
// again — unless --no-provision. Its caller holds the lifecycle lock.
func (in *Installer) start(ctx context.Context, env *EnvFile) error {
	h, err := in.hook()
	if err != nil {
		return err
	}
	return in.startWith(ctx, env, h)
}

// startWith is start with h, the release's provision hook (nil: none), decoded by the caller.
func (in *Installer) startWith(ctx context.Context, env *EnvFile, h *providers.ProvisionHook) error {
	if err := in.up(ctx, env); err != nil {
		return err
	}
	if err := in.provisionUp(ctx, env, h); err != nil {
		return err
	}
	in.installDone()
	return nil
}

// provisionUp runs the provision hook h (nil: none) on the stack just brought up, unless
// --no-provision.
func (in *Installer) provisionUp(ctx context.Context, env *EnvFile, h *providers.ProvisionHook) error {
	if h == nil {
		return nil
	}
	// The wait first: with --no-provision too, an install made again is told how its data comes,
	// never to provision an empty database.
	if in.restoreAwaited() {
		in.O.logf("not provisioned: an install made again by --secrets awaits its data: %s", in.awaitedHint())
		return nil
	}
	if in.O.NoProvision {
		in.O.logf("not provisioned (--no-provision): `%s provision --dir %s` does it", in.ctl(), in.O.Dir)
		return nil
	}
	if err := in.runHook(ctx, env, h); err != nil {
		return provisionFailed{err}
	}
	return nil
}

// sameRelease refuses an install of another release: changing release is an upgrade. On Docker its
// fix runs the installer that moves or serves the install; on the VM, whose installer is its OS's,
// it has none.
func (in *Installer) sameRelease(ctx context.Context, env *EnvFile) error {
	m := in.R.Manifest
	name, v, rev, err := in.sameProject(env, m)
	if err != nil {
		return err
	}
	if isAt(m.ProjectVersion, m.Revision, v, rev) {
		return nil
	}
	if in.O.Preloaded { // the VM's installer is its OS's: no other is the operator's to run
		return refuse("", "%s runs %s %s (revision %s), and this OS's installer carries %s (revision %d)", in.O.Dir, name, v, rev, m.ProjectVersion, m.Revision)
	}
	if in.newer(v, rev) != nil {
		if _, err := in.keptInstaller(ctx, name, m.ProjectVersion, strconv.Itoa(m.Revision)); err == nil {
			return refuse(fmt.Sprintf("run the installer of %s %s with --dir %s", name, v, in.O.Dir), "%s runs %s %s (revision %s), and keeps this installer, of %s (revision %d): the upgrade stopped before keeping its own; run the installer of %s with --dir %s", in.O.Dir, name, v, rev, m.ProjectVersion, m.Revision, v, in.O.Dir)
		}
		return refuse(in.ctl()+" --dir "+in.O.Dir, "%s runs %s %s (revision %s), after this installer's %s (revision %d): run the installer it keeps, %s", in.O.Dir, name, v, rev, m.ProjectVersion, m.Revision, in.ctl())
	}
	return refuse(cmp.Or(in.O.Self, in.R.Ctl())+" upgrade --dir "+in.O.Dir, "%s runs %s %s (revision %s); this installer carries %s (revision %d): `%s upgrade --dir %s` moves it to this release", in.O.Dir, name, v, rev, m.ProjectVersion, m.Revision, cmp.Or(in.O.Self, in.R.Ctl()), in.O.Dir)
}

// writeStack writes the release's compose file and the front, which come from the payload and the
// recorded values and are rewritten on every run.
func (in *Installer) writeStack(env *EnvFile) error {
	return in.renderStack(env, in.O.Dir)
}

// renderStack writes the release's stack files for env into dir.
func (in *Installer) renderStack(env *EnvFile, dir string) error {
	f := in.R.Spec.Front
	mode, _ := env.Get("STOWAGE_TLS_MODE")
	get := func(k string) string { v, _ := env.Get(k); return v }
	// The client CA is read in a TLS mode by a front with a route asking for client certificates.
	// One that holds no CA certificate any more is none: its routes refuse everyone, and the
	// front still serves the others.
	var clientCA []byte
	if mode != Loopback {
		var err error
		if clientCA, err = in.heldClientCA(true); err != nil {
			return err
		}
	}
	// The ACME CA's root, read where the install records a CA in an ACME mode.
	var acme acmeIssuer
	acme.CA, _ = env.Get(ACMECAVar)
	acmeRoot, err := in.heldACMERoot(mode, acme.CA)
	if err != nil {
		return err
	}
	acme.Root = acmeRoot != nil
	logins, err := in.logins(f, get, dir)
	if err != nil {
		return err
	}
	var cf string
	switch {
	case !f.Declared():
		cf = "# Written by the installer: " + in.R.Spec.Name + " has no front, nothing is served over HTTP.\n"
	case mode == Loopback:
		cf = loopbackCaddyfile(f, in.R.Spec.L4.Routes, get, logins)
	default:
		domains := map[string]string{}
		for _, d := range in.R.Spec.RouteDomains() {
			domains[d.Route], _ = env.Get(d.Input)
		}
		acme.Email, _ = env.Get(ACMEEmailVar)
		httpsPort, _ := env.Get(HTTPSPortVar)
		cf = tlsCaddyfile(f, in.R.Spec.L4.Routes, mode, domains, acme, httpsPort, clientCA != nil, get, logins)
	}
	// The front's configuration: the Caddyfile, the client CA it reads, and in byo the files of
	// tls/ it reads.
	h := sha256.New()
	fmt.Fprintf(h, "Caddyfile %d\n%s", len(cf), cf)
	if clientCA != nil {
		fmt.Fprintf(h, "%s %d\n%s", ClientCAFile, len(clientCA), clientCA)
	}
	if acmeRoot != nil {
		fmt.Fprintf(h, "%s %d\n%s", ACMERootFile, len(acmeRoot), acmeRoot)
	}
	ca := ""
	switch mode {
	case "internal":
		ca = localRoot
	case "byo":
		for _, name := range []string{"cert.pem", "key.pem", "ca.pem"} {
			raw, err := os.ReadFile(in.path(filepath.Join(TLSDir, name)))
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%s %d\n%s", name, len(raw), raw)
			if name == "ca.pem" {
				ca = byoCA
			}
		}
	}
	fc, err := frontCompose(f, in.R.Spec.L4.Routes, get, mode, in.hostAPI(), "sha256:"+hex.EncodeToString(h.Sum(nil)), ca, strings.Contains(cf, noALPNMark), clientCA != nil, acmeRoot != nil, get(IPv6Var) == "true", in.hostServices(), in.allowV4Only(), in.frontV4Only(get), in.frontUser(), chosenServices(in.R.Spec.Chosen(get)))
	if err != nil {
		return err
	}
	// The content labels name the compose file's services: a new compose file starts without them,
	// until its start labels them (writeContent); the same one keeps them, so nothing started
	// before that start loses its label.
	data := map[string][]byte{"compose.yaml": in.R.Compose, FrontCompose: fc, Caddyfile: []byte(cf), ContentCompose: []byte(contentPlaceholder)}
	if old, err := os.ReadFile(filepath.Join(dir, "compose.yaml")); err == nil && bytes.Equal(old, in.R.Compose) {
		if _, err := os.Stat(filepath.Join(dir, ContentCompose)); err == nil {
			delete(data, ContentCompose)
		}
	}
	for _, name := range stackFiles {
		raw, ok := data[name]
		if !ok {
			continue
		}
		// A new file of its mode (stackFileMode), whatever the umask or the mode an earlier write
		// left, and never the old file rewritten in place (an open descriptor keeps reading it).
		if err := writeAtomic(filepath.Join(dir, name), bytes.NewReader(raw), stackFileMode(name), nil); err != nil {
			return err
		}
	}
	return nil
}

// Compose runs `docker compose` on the install, with the recorded values shadowing the shell's.
func (in *Installer) Compose(ctx context.Context, env *EnvFile, stream io.Writer, args ...string) ([]byte, error) {
	return in.O.Docker.Run(ctx, Cmd{Args: append(in.composeBase(), args...), Env: env.Environ(in.O.environ()), Stream: stream})
}

// composeBase is `docker compose` on the install's stack, plus the extra compose files. The content
// labels are named only when the file exists.
func (in *Installer) composeBase(extra ...string) []string {
	return in.composeFiles(true, extra...)
}

// composeFiles is composeBase, without ContentCompose unless content: the stack as the release
// and the front define it, before the installer adds to each service.
func (in *Installer) composeFiles(content bool, extra ...string) []string {
	base := []string{"compose", "--project-directory", in.O.Dir, "-f", in.path("compose.yaml"), "-f", in.path(FrontCompose)}
	if _, err := os.Stat(in.path(ContentCompose)); err == nil && content {
		base = append(base, "-f", in.path(ContentCompose))
	}
	for _, f := range extra {
		base = append(base, "-f", in.path(f))
	}
	return base
}

// up brings the stack up; once it came up, tls.prev/ (certDone) is no fallback any more. When it
// fails with one of the release's images gone from the engine since it was pulled (removed
// meanwhile: Compose then refuses to create its container), the images are pulled again and the
// stack started once more.
func (in *Installer) up(ctx context.Context, env *EnvFile) (err error) {
	if err := in.volumesSplit(); err != nil {
		return err
	}
	in.fileVars(env)
	if err := in.writeInputFiles(env); err != nil {
		return err
	}
	if err := in.takeNetworks(); err != nil {
		return err
	}
	// A start that fails having moved no network puts the record back: the engine runs the
	// networks it records.
	in.networksMoved = false
	defer func() {
		if err != nil && !in.networksMoved {
			in.keepNetworks()
		}
	}()
	in.O.logf("starting %s", in.R.Spec.Name)
	base, cleanup, err := in.pullEnviron(env)
	if err != nil {
		return err
	}
	defer cleanup()
	environ := env.Environ(base)
	m, err := in.model(ctx, environ)
	if err != nil {
		return err
	}
	// Before anything stops or starts: a held service the holds would not judge is refused.
	if err := in.heldNetworks(ctx, m, env); err != nil {
		return err
	}
	if err := in.ipv6Network(ctx, env); err != nil {
		return err
	}
	off, err := in.profilesOff(ctx, env)
	if err != nil {
		return err
	}
	// A start never lets Compose pull (`up --pull never`): an image pinned by digest the engine no
	// longer holds (pruned since) is pulled first, so what the start reads of it (EXPOSE) is there.
	gone, seen, err := in.goneOf(ctx, env)
	if err != nil {
		return err
	}
	if len(gone) > 0 {
		in.O.logf("%s left the engine: pulling again", strings.Join(gone, ", "))
		ims, err := in.stackImages(env)
		if err != nil {
			return err
		}
		if err := in.fetchList(ctx, env, ims, seen); err != nil {
			return err
		}
	}
	// The services' tables before the content: a table a start loads gives its service the label
	// that recreates it. Then the gateway's chains and files. Neither reads an image: a retry after
	// a pull applies them not again.
	get := func(k string) string { v, _ := env.Get(k); return v }
	if err := in.loadTables(ctx, get); err != nil {
		return err
	}
	if err := in.gatewayStart(ctx, get, m); err != nil {
		return err
	}
	// What the start adds to the services and opens in the firewall, written again after a pull
	// that brought back an image whose EXPOSE it reads.
	prepare := func() error {
		hn, err := in.hostNetwork(ctx, m, in.heldPorts(env))
		if err != nil {
			return err
		}
		hn.off = off
		if hn.bridges, err = in.forwardBridges(ctx, m); err != nil {
			return err
		}
		mode, _ := env.Get("STOWAGE_TLS_MODE")
		hn.domains = hostDomains(in.R.Spec.Front, mode, get)
		if err := in.writeContent(ctx, m, env, environ, hn); err != nil {
			return err
		}
		return in.openPorts(ctx, env, hn)
	}
	if err := prepare(); err != nil {
		return err
	}
	// Listed once: a retry finds the volumes its first try made, and they await their uid.
	names, uids, keep, err := in.newVolumes(ctx, m)
	if err != nil {
		return err
	}
	if err := in.writePending(append(slices.Clone(keep), names...)); err != nil {
		return err
	}
	// A front the install's wait for its data holds is made with the stack's containers when its
	// volumes are not there, readied, then left with no container (scaled to 0) until the wait ends.
	held := !in.endingWait && in.frontWaits(env)
	if held {
		in.O.logf("the front waits for the install's data: the restore puts the front's certificates back before it starts, so it asks its ACME CA for none it had")
	}
	// While the install awaits its data its stack is started, not waited for: a service whose
	// readiness hangs on that data would never be ready, and the restore that brings it runs only
	// after an install that succeeded. What ends the wait (restore, provision, reset-db) starts
	// the stack again once the marker is gone, and that start judges its readiness.
	judged := in.endingWait || !in.restoreAwaited()
	in.unjudged = !judged
	if !judged {
		in.O.logf("not waiting for the stack to be ready: it awaits its data, and what ends the wait judges its readiness: %s", in.awaitedHint())
	}
	run := func() error {
		// Which of the front's volumes are not there, before anything of this start makes one.
		dataMissing, caMissing, err := in.frontVolumesMissing(ctx, env, m)
		if err != nil {
			return err
		}
		missing := dataMissing || caMissing
		// The start-first services first: the stack's start then finds them as it runs them.
		if err := in.startFirst(ctx, environ, m, names); err != nil {
			return err
		}
		// From here the stack's start can make networks again.
		in.networksMoved = true
		// The containers are made first when a new volume is given its uid, or the front's
		// volumes are not there yet: each then holds what the image put in it.
		// The front's volumes readied before anything is made when they are there and no volume
		// awaits its uid, else after the stack's containers made them and the volumes are given.
		// A front stopped for its volume stays stopped when the start then fails, as a failed
		// start leaves its stack: the old front could not serve from the volume given to the new
		// user anyway, and the error names the fix.
		prep := func() error {
			stopped := false
			stop := func() error {
				if stopped {
					return nil
				}
				in.O.logf("stopping the front before giving its volume to its user")
				_, err := in.Compose(ctx, env, in.O.Log, "stop", FrontService)
				stopped = err == nil
				return err
			}
			return in.prepareFront(ctx, env, m, stop)
		}
		// Before, when nothing else is made or given (a volume given its uid afterwards would find
		// the front's step had changed what it judges).
		early := !missing && len(names) == 0
		if early {
			if err := prep(); err != nil {
				return err
			}
		}
		// Only the services mounting those volumes are made, with what they need of others (a
		// network namespace, volumes_from, depends_on: Compose makes those too): the rest of a
		// running stack runs on until the start below.
		made := volumeServices(m, names, missing)
		if !early && len(made) > 0 {
			args := append(append(in.composeBase(), "up", "--no-start", "--pull", "never"), made...)
			if _, err := in.O.Docker.Run(ctx, Cmd{Args: args, Env: environ, Stream: in.O.Log}); err != nil {
				return err
			}
		}
		if len(names) > 0 {
			given, err := in.ownVolumes(ctx, env, names, uids)
			if err != nil {
				return fmt.Errorf("%w: %s stays created, not started; a re-run of the install gives the volumes their uid and starts the stack", err, strings.Join(made, ", "))
			}
			if given {
				if err := in.writePending(keep); err != nil {
					return err
				}
			}
		}
		if !early {
			if err := prep(); err != nil {
				return err
			}
		}
		// The local CA --secrets gave, into the front's volume as its user, once the volume is its.
		if err := in.loadFrontCA(ctx, env); err != nil {
			return err
		}
		var out tailBuffer
		w := io.Writer(&out)
		if in.O.Log != nil {
			w = io.MultiWriter(in.O.Log, &out)
		}
		upArgs := append(in.composeBase(), "up", "--detach")
		if judged {
			upArgs = append(upArgs, "--wait")
		}
		upArgs = append(upArgs, "--remove-orphans", "--pull", "never")
		if held {
			upArgs = append(upArgs, "--scale", FrontService+"=0")
		}
		if _, err := in.O.Docker.Run(ctx, Cmd{Args: upArgs, Env: environ, Stream: w}); err != nil {
			if !judged {
				return err // no wait refused it: settle judges only a wait's refusal
			}
			return in.settle(ctx, env, out.Bytes(), err)
		}
		return nil
	}
	if err = run(); err != nil {
		if gone := in.goneImages(ctx, env); len(gone) > 0 {
			in.O.logf("%s left the engine as the stack started: pulling again", strings.Join(gone, ", "))
			if err = in.fetchImages(ctx, env); err == nil {
				if err = prepare(); err == nil {
					err = run()
				}
			}
		}
	}
	if err != nil {
		// A failed start-first container's error quotes its log, which compose's no longer has.
		what := "the stack did not become ready"
		if !judged {
			what = "the stack did not start"
		}
		if sf := (successorFailed{}); errors.As(err, &sf) {
			return fmt.Errorf("%s: %w", what, err)
		}
		return fmt.Errorf("%s: %w (see: docker compose --project-directory %s logs)", what, err, in.O.Dir)
	}
	// Only a start judged ready ends tls.prev/ (the certificate a failed start goes back to); a
	// change's marker is its caller's, once its hook ran too (cameUp, endWait, the restore).
	if judged {
		in.certDone()
	}

	if err := in.recordNetworks(); err != nil {
		in.O.logf("warning: recording the stack's networks: %v", err)
	}
	if err := in.markAllowHeld(); err != nil {
		in.O.logf("warning: marking the L4 routes' source allowlists held: %v: status says they are not", err)
	}
	if err := in.sweepInputFiles(env); err != nil {
		in.O.logf("warning: removing the files of the inputs' earlier values: %v", err)
	}
	ca := in.l4FactsOf(ctx, get)
	for _, r := range in.R.Spec.L4.Routes {
		if e := in.l4Exposure(r, get, off, ca); e != "" {
			in.O.logf("L4 route %s: %s/%d %s", r.Name, r.Protocol, r.Port, e)
		}
	}
	if held {
		// No front runs: none of its warnings, nor its URL.
		fmt.Fprintln(in.O.Out, runningLine(in.R.Spec.Name, in.R.Manifest.ProjectVersion, "")+"; the front waits for the restore, which brings its certificates back: its routes are not served until then")
		return nil
	}
	url := ""
	if in.R.Spec.HasFront() {
		in.warnIPv6Allowlists(get, in.frontGateway(ctx, environ))
		url = portalURL(in.R.Spec.Front, get)
	}
	fmt.Fprintln(in.O.Out, runningLine(in.R.Spec.Name, in.R.Manifest.ProjectVersion, url))
	return nil
}

// portalURL is the URL of the front's portal, "" for a front without one (L4 routes alone: the
// lines naming them are the way in).
func portalURL(f spec.Front, get func(string) string) string {
	if f.Portal == "" {
		return ""
	}
	return get(spec.URLVar(f.Portal))
}

// runningLine is how an install ends: the release running, and its portal's URL when it has one.
func runningLine(name, version, url string) string {
	if url == "" {
		return name + " " + version + " is running"
	}
	return name + " " + version + " is running: " + url
}

// settleUnit paces settle's polls of the stack; settlePolls bounds them. Tests shorten the unit.
var settleUnit = time.Second

const settlePolls = 300

// settle judges a stack `up --wait` refused because a container exited (out is what up printed):
// --wait fails once a one-shot service that no other service waits for exits, whatever its code.
// Up reached its wait only once it had made and started every container of this configuration,
// so any other refusal is returned as it is. The stack came up when every service runs — healthy
// when it has a healthcheck — or exited 0; settle waits while a healthcheck is starting, and
// otherwise returns upErr with what it saw. A container still created, or restarting, failed.
func (in *Installer) settle(ctx context.Context, env *EnvFile, out []byte, upErr error) error {
	if !waitExited(out) {
		return upErr
	}
	for n := 0; ; n++ {
		ps, err := in.Compose(ctx, env, nil, "ps", "--all", "--format", "json")
		if err != nil {
			return fmt.Errorf("%w: judging its services: %v", upErr, err)
		}
		list, err := parseServices(ps)
		if err != nil {
			return fmt.Errorf("%w: judging its services: %v", upErr, err)
		}
		starting, why := settled(list)
		switch {
		case why != "":
			return fmt.Errorf("%w: %s", upErr, why)
		case len(starting) == 0:
			in.O.logf("every service runs or exited 0: a one-shot service exiting stopped compose's wait")
			return nil
		case n >= settlePolls:
			return fmt.Errorf("%w: %s still starting", upErr, strings.Join(starting, ", "))
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: judging its services: %v", upErr, ctx.Err())
		case <-time.After(settleUnit):
		}
	}
}

// tailBuffer keeps the last 4 KiB written to it: the end of up's output, which settle reads.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if over := len(t.b) - 4<<10; over > 0 {
		t.b = append(t.b[:0], t.b[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) Bytes() []byte { return t.b }

// ansiRe is a terminal escape sequence compose may color or redraw its output with.
var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)

// waitExited reports whether up's output ends on its wait's refusal of a container that exited,
// `container <name> exited (<code>)`.
func waitExited(out []byte) bool {
	t := bytes.TrimSpace(ansiRe.ReplaceAll(out, nil))
	f := strings.Fields(string(t[bytes.LastIndexByte(t, '\n')+1:]))
	return len(f) == 4 && f[0] == "container" && f[2] == "exited" && exitedCodeRe.MatchString(f[3])
}

var exitedCodeRe = regexp.MustCompile(`^\([0-9]+\)$`)

// settled sorts the stack's services: those whose healthcheck is still starting, and why the
// stack failed (empty while none did): a service exited non-zero, unhealthy, or in any other
// state than running or exited; or no service at all.
func settled(list []Service) (starting []string, why string) {
	if len(list) == 0 {
		return nil, "no service of the stack runs"
	}
	slices.SortFunc(list, func(a, b Service) int { return strings.Compare(a.Service, b.Service) })
	for _, s := range list {
		switch {
		case s.State == "running" && (s.Health == "" || s.Health == "healthy"):
		case s.State == "running" && s.Health == "starting":
			starting = append(starting, s.Service)
		case s.State == "running":
			return nil, fmt.Sprintf("%s is %s", s.Service, s.Health)
		case s.State == "exited" && s.ExitCode == 0:
		case s.State == "exited":
			return nil, fmt.Sprintf("%s exited with code %d", s.Service, s.ExitCode)
		default:
			return nil, fmt.Sprintf("%s is %s", s.Service, s.State)
		}
	}
	return starting, ""
}

// ipv6Network stops the stack when IPv6 was turned on or off (--ipv6) since its default network
// was made, as its label records: a Compose that does not make a changed network again would
// keep it, so `up` makes it again. Volumes are kept.
func (in *Installer) ipv6Network(ctx context.Context, env *EnvFile) error {
	get := func(k string) string { v, _ := env.Get(k); return v }
	want := get(IPv6Var) == "true"
	out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"network", "ls", "--filter", "label=com.docker.compose.project=" + get("COMPOSE_PROJECT_NAME"), "--filter", "label=com.docker.compose.network=default", "--format", "{{.ID}} {{.Label \"" + IPv6Label + "\"}}"}})
	if err != nil {
		return fmt.Errorf("listing the stack's network: %w", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	id, made, _ := strings.Cut(line, " ")
	// No label is IPv6 off: a network the project or the daemon gave IPv6 by itself keeps it.
	if id == "" || (strings.TrimSpace(made) == "true") == want {
		return nil
	}
	in.O.logf("IPv6 turned %s: the stack stops, and its network is made again", map[bool]string{true: "on", false: "off"}[want])
	// Orphans too: a container left on the network would keep it.
	in.networksMoved = true
	if _, err := in.Compose(ctx, env, in.O.Log, "down", "--remove-orphans"); err != nil {
		return fmt.Errorf("stopping the stack to make its network again: %w", err)
	}
	return nil
}

// ProfilesVar is compose's own variable naming the profiles it starts.
const ProfilesVar = "COMPOSE_PROFILES"

// profilesVar records the compose profiles the inputs turn on: each input's profile while the
// input holds a value. It is recorded empty while none is on, so a shell's COMPOSE_PROFILES never
// starts one, and not at all for a release whose inputs turn none on.
func (in *Installer) profilesVar(env *EnvFile) {
	if len(in.R.Spec.Profiles()) == 0 {
		env.Delete(ProfilesVar)
		return
	}
	var on []string
	for _, i := range in.R.Spec.Inputs {
		if v, _ := env.Get(i.Key); i.Profile != "" && v != "" && !slices.Contains(on, i.Profile) {
			on = append(on, i.Profile)
		}
	}
	slices.Sort(on)
	env.Set(ProfilesVar, strings.Join(on, ","))
}

// profilesOff removes the containers of the services whose profiles are all off: `up` leaves a
// service of a profile turned off running, as it is still the project's. Each profile is named
// to compose for the removal, so it finds the services.
func (in *Installer) profilesOff(ctx context.Context, env *EnvFile) ([]string, error) {
	off, err := in.servicesOff(env)
	if err != nil || len(off) == 0 {
		return off, err
	}
	args := in.composeBase()
	for _, p := range in.R.Spec.Profiles() {
		args = append(args, "--profile", p)
	}
	args = append(append(args, "rm", "--stop", "--force"), off...)
	if _, err := in.O.Docker.Run(ctx, Cmd{Args: args, Env: env.Environ(in.O.environ())}); err != nil {
		return nil, fmt.Errorf("removing %s, whose profiles are off: %w", strings.Join(off, ", "), err)
	}
	return off, nil
}

// servicesOff are the compose services whose profiles are all off (ProfilesVar), sorted.
func (in *Installer) servicesOff(env *EnvFile) ([]string, error) {
	if len(in.R.Spec.Profiles()) == 0 {
		return nil, nil
	}
	profiles, err := lint.ServiceProfiles(in.R.Compose)
	if err != nil {
		return nil, err
	}
	v, _ := env.Get(ProfilesVar)
	on := strings.Split(v, ",")
	var off []string
	for _, name := range sortedKeys(profiles) {
		if !slices.ContainsFunc(profiles[name], func(p string) bool { return slices.Contains(on, p) }) {
			off = append(off, name)
		}
	}
	return off, nil
}

// l4Vars records each L4 route's endpoint the stack reads, <address>:<port> from its address
// input (bracketed when an IPv6 address), empty while that input is; a route without an address
// input has none.
func (in *Installer) l4Vars(env *EnvFile) {
	for _, r := range in.R.Spec.L4.Routes {
		if r.AddressInput == "" {
			continue
		}
		v := ""
		if a, _ := env.Get(r.AddressInput); a != "" {
			v = net.JoinHostPort(a, strconv.Itoa(r.Port))
		}
		env.Set(spec.L4Var(r.Name), v)
	}
}

// l4Clash refuses front ports one of the L4 routes publishes over TCP.
func (in *Installer) l4Clash(p publish) error {
	for _, r := range in.R.Spec.L4.Routes {
		for _, k := range sortedKeys(p.ports) {
			if r.Protocol == "tcp" && p.ports[k] == r.Port && !p.unserved[k] {
				flag := "--ports"
				if p.all {
					flag = "--" + k + "-port"
				}
				return refuse(in.flagFix("choose another port with "+flag), "the front's %s port %d is the L4 route %s's%s", k, r.Port, r.Name, in.flagFix(": choose another with "+flag))
			}
		}
	}
	return nil
}

// l4Upgrade checks the release's L4 routes against the install before an upgrade changes it: none
// on the front's recorded ports, and each on a port the stack publishes already or one free on the
// host.
func (in *Installer) l4Upgrade(ctx context.Context, env *EnvFile, mode string) error {
	// What the recorded ports hold now; one that is no port is upgradePorts' to refuse.
	pub := publish{all: mode != Loopback, ports: map[string]int{}, unserved: in.unservedPorts(mode)}
	keys := map[string]string{"http": HTTPPortVar, "https": HTTPSPortVar}
	if mode == Loopback {
		keys = map[string]string{}
		for _, r := range in.R.Spec.Front.Routes {
			keys[r.Name] = PortVar(r.Name)
		}
	}
	for k, v := range keys {
		s, _ := env.Get(v)
		if p, ok := recordedPortOf(s); ok {
			pub.ports[k] = p
		}
	}
	if err := in.l4Clash(pub); err != nil {
		// The front's port is changed by a re-run alone: the fix names it, not the flag the clash's.
		return refusal(in.fixOn(in.ctl()+" --dir "+in.O.Dir+" with another port for the front, then upgrade", ""), fmt.Errorf("%w: give it to a re-run of the installer the install runs, `%s --dir %s`, then upgrade", err, in.ctl(), in.O.Dir))
	}
	// The front's ports the release serves on: a port the running release served on already is
	// the install's; one it now serves first (its first route) must be free.
	var front publish
	if pub.all {
		front = publish{addr: "127.0.0.1", all: true, ports: map[string]int{}}
		for k, p := range pub.ports {
			if !pub.unserved[k] {
				front.ports[k] = p
			}
		}
	}
	if len(in.R.Spec.L4.Routes) == 0 && len(front.ports) == 0 {
		return nil
	}
	// A port the stack publishes already — an L4 route of the running release, the front's, or a
	// service's own ports: the release moves into one — is the install's own.
	out, err := in.Compose(ctx, env, nil, "ps", "--format", "json")
	if err != nil {
		return fmt.Errorf("compose ps: %w", err)
	}
	own, err := publishedPorts(out)
	if err != nil {
		return err
	}
	for k, p := range front.ports {
		if own[fmt.Sprintf("tcp/%d", p)] {
			delete(front.ports, k)
		}
	}
	if err := in.portsFree(front); err != nil {
		return refusal(in.fixOn(in.ctl()+" --dir "+in.O.Dir+" with other --http-port and --https-port, then upgrade", "free the ports the reason names"),
			fmt.Errorf("%w: %s %s serves the front's routes on them, which the running release left unpublished", err, in.R.Spec.Name, in.R.Manifest.ProjectVersion))
	}
	if len(in.R.Spec.L4.Routes) == 0 {
		return nil
	}
	// A bind address this run gives (--set, --answers) is the one the release will take.
	get := func(k string) string {
		if v, ok := in.O.Set[k]; ok {
			return v
		}
		if v, ok := in.O.Answers[k]; ok {
			return v
		}
		v, _ := env.Get(k)
		return v
	}
	// One advice for every route: what moves a route's port, or frees it.
	bindFix := func(err error) error {
		if err == nil {
			return nil
		}
		return refusal(in.fixOn("give the routes' bind inputs addresses of this host (a recorded one through a re-run of the installer the install runs, "+
			in.ctl()+" --dir "+in.O.Dir+" --set KEY=<address>, then upgrade; one this release adds with --set KEY=<address> on this upgrade), or free the ports the reason names",
			"free the ports the reason names"), err)
	}
	if err := bindFix(in.bindHere(in.R.Spec.L4.Routes, get)); err != nil {
		return err
	}
	var added []spec.L4Route
	for _, r := range in.R.Spec.L4.Routes {
		held := own[fmt.Sprintf("%s/%d", r.Protocol, r.Port)] || onHost(own, r)
		if a := bindAddr(r, get); a != "" {
			held = held || own[fmt.Sprintf("%s/%s/%d", r.Protocol, a, r.Port)]
		}
		if !held {
			added = append(added, r)
		}
	}
	return bindFix(in.l4Free(added, get, own))
}

// publishedPorts are the host ports, as protocol/port, the containers `compose ps --format json`
// lists publish on every address (protocol/address/port on one), and hostKey of each service on
// the host's network: one JSON array, or one object a line.
func publishedPorts(out []byte) (map[string]bool, error) {
	type row struct {
		Service    string
		Networks   string
		Publishers []struct {
			URL           string
			PublishedPort int
			Protocol      string
		}
	}
	var rows []row
	trimmed := bytes.TrimSpace(out)
	if bytes.HasPrefix(trimmed, []byte("[")) {
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return nil, fmt.Errorf("compose ps: %w", err)
		}
	} else {
		for line := range bytes.Lines(trimmed) {
			if len(bytes.TrimSpace(line)) == 0 {
				continue
			}
			var r row
			if err := json.Unmarshal(line, &r); err != nil {
				return nil, fmt.Errorf("compose ps: %w", err)
			}
			rows = append(rows, r)
		}
	}
	ports := map[string]bool{}
	for _, r := range rows {
		if r.Networks == "host" {
			ports[hostKey(r.Service)] = true
		}
		for _, p := range r.Publishers {
			switch a, err := netip.ParseAddr(p.URL); {
			case p.PublishedPort == 0 || err != nil:
			case a.IsUnspecified():
				ports[fmt.Sprintf("%s/%d", p.Protocol, p.PublishedPort)] = true
			default:
				// A port on one address holds it there alone: the others are still probed.
				ports[fmt.Sprintf("%s/%s/%d", p.Protocol, a.Unmap(), p.PublishedPort)] = true
			}
		}
	}
	return ports, nil
}

// bindAddr is the one address an L4 route is published on, in the form publishedPorts keys it;
// empty when on every address (no bind input, an empty one, or an unspecified address).
func bindAddr(r spec.L4Route, get func(string) string) string {
	if r.BindInput == "" {
		return ""
	}
	a, err := netip.ParseAddr(get(r.BindInput))
	if err != nil || a.IsUnspecified() {
		return ""
	}
	return a.Unmap().String()
}

// l4Exposure says where a Docker install's L4 route listens and who decides its sources: Docker
// publishes the port past the host's own firewall rules, so on every address it is open to
// whoever reaches the host; a service on the host's network listens on it itself, behind them,
// and its route's allowlist and interfaces hold in the install's input table (inputExposure).
// A route to a service off (its profiles all off) is served by no one. Otherwise empty on the VM,
// whose firewall applies the route's allowlist.
// ca is the install's client CA as the front reads it (heldClientCA, read once by the caller for
// all the routes' lines).
func (in *Installer) l4Exposure(r spec.L4Route, get func(string) string, off []string, ca l4Facts) string {
	name, _, _ := strings.Cut(r.Upstream, ":")
	where, open, hint := "on every address", ", open to whoever reaches this host", ""
	if slices.Contains(off, name) {
		return "not served: " + name + "'s profiles are off"
	}
	if r.Terminated() {
		return in.l4TLSExposure(r, get, ca)
	}
	switch a := bindAddr(r, get); {
	case in.O.Firewall != "":
		return ""
	case slices.Contains(in.composeHostNet(), name):
		// Docker translates no port to it, and the installer does not run it there itself.
		e := "on the addresses " + name + " binds on the host's network (its compose network_mode), behind this host's own firewall"
		if r.AllowInput != "" || len(r.Interfaces) > 0 {
			e += " alone: nothing holds the route's list or interfaces there (services." + name + ".host_network: true holds them once `" + in.R.Ctl() + " tune --apply` consents)"
		}
		return e
	case slices.Contains(in.inputNames(), r.Name):
		return in.inputExposure(r, name, ca)
	case slices.Contains(in.hostServices(), name):
		return "on the addresses " + name + " binds on the host's network, behind this host's own firewall"
	case a != "":
		where, open = "on "+a+" alone", ""
	case r.BindInput != "":
		hint = " (" + r.BindInput + " gives it one address)"
	}
	switch {
	case r.AllowInput != "" && in.gatewayConsented() && ca.allowHolds():
		if where == "on every address" {
			where = "on IPv4's every address"
		}
		return where + ", from the IPv4 sources " + r.AllowInput + " holds (the install's chain in DOCKER-USER, applied by each start as root)" + hint
	case r.AllowInput != "" && in.gatewayConsented():
		if open != "" {
			where = "open to whoever reaches this host"
		}
		return where + hint + ": " + r.AllowInput + "'s list is not held yet: a start as root applies it, on IPv4 alone (consented; `status` says what the last one did)"
	case r.AllowInput != "":
		return where + cmp.Or(open, ", open to whoever reaches it") + hint + ": " + r.AllowInput + "'s sources hold once `" + in.R.Ctl() + " tune --apply` consents"
	}
	return where + open + hint
}

// l4Facts are what the L4 routes' lines, and status's gateway line, read of the install once for
// them all: its client CA as heldClientCA reads it, or why it could not, its allowlists' state
// (allowOnce) and its input table's (inputOnce), each read once when a line asks (nil: they do
// not hold).
type l4Facts struct {
	certs []byte
	err   error
	allow func() (marked, holds bool)
	input func() (marked, holds bool)
}

// inputHolds reports whether the input table holds, as input reads it.
func (f l4Facts) inputHolds() bool {
	if f.input == nil {
		return false
	}
	_, holds := f.input()
	return holds
}

// allowHolds reports whether the allowlists hold, as allow reads it.
func (f l4Facts) allowHolds() bool {
	if f.allow == nil {
		return false
	}
	_, holds := f.allow()
	return holds
}

// l4FactsOf reads the l4Facts of the install, as get gives its values.
func (in *Installer) l4FactsOf(ctx context.Context, get func(string) string) l4Facts {
	c, err := in.heldClientCA(false)
	return l4Facts{c, err, in.allowOnce(ctx, get), in.inputOnce(ctx, get)}
}

// heldClientCA is the install's client CA (--client-ca) as the front reads it: its CA
// certificates, nil when no route asks for a client certificate or the install holds none. One
// that holds no CA certificate any more is none (logged when logIt): its routes refuse everyone,
// and the front still serves the others.
func (in *Installer) heldClientCA(logIt bool) ([]byte, error) {
	routes := clientAuthRoutes(in.R.Spec)
	if len(routes) == 0 {
		return nil, nil
	}
	raw, err := os.ReadFile(in.path(ClientCAFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	ca, err := clientCAs(raw)
	if err != nil {
		if logIt {
			in.O.logf("%s %v: %s refuse(s) everyone", in.path(ClientCAFile), err, strings.Join(routes, ", "))
		}
		return nil, nil
	}
	return ca, nil
}

// l4TLSExposure says where the front serves an L4 route it terminates TLS on, for which domain,
// and who decides its sources: the front, by the route's allowlist; on the VM the firewall opens
// the port to every source, and on Docker nothing filters it before the front. In loopback mode,
// plaintext on the loopback address alone.
func (in *Installer) l4TLSExposure(r spec.L4Route, get func(string) string, ca l4Facts) string {
	tls := get("STOWAGE_TLS_MODE") != Loopback
	domain := ""
	if tls {
		domain = get(r.TLS.DomainInput)
	}
	// A client CA that cannot be read is said so, as the front's next start fails on it.
	if r.TLS.ClientAuth && ca.err != nil {
		return "unknown: the client CA cannot be read: " + ca.err.Error()
	}
	// What the front closes to everyone is said so, never as served (l4Closed: the front's rule).
	if why := l4Closed(r, get, domain, ca.certs != nil, tls); why != "" {
		return "closed to every source: " + why
	}
	if !tls {
		return "on the loopback address alone, in the clear: TLS and the sources are the proxy's in front of this install"
	}
	from := ""
	if r.AllowInput != "" {
		from = ", from the sources " + r.AllowInput + " holds (the front closes any other)"
	}
	a, ifaces := bindAddr(r, get), ""
	if in.O.Firewall != "" && len(r.Interfaces) > 0 {
		ifaces = "the interfaces " + strings.Join(r.Interfaces, ", ")
	}
	where := "on every address"
	switch {
	case a != "" && ifaces != "":
		where = "on " + a + " alone, on " + ifaces
	case a != "":
		where = "on " + a + " alone"
	case ifaces != "":
		where = "on " + ifaces + " alone"
	}
	e := where + ", TLS by the front for " + domain
	if r.TLS.ClientAuth {
		e += " with a client certificate"
	}
	return e + from
}

// heldPorts are the ports the host holds on every address, which a peer of a service on the
// host's network cannot be published on beside them: SSH's, the TLS front's and the L4 routes'.
// A Docker host's own other listeners are its operator's: a peer's port one of them holds fails
// the start, naming it.
func (in *Installer) heldPorts(env *EnvFile) map[peerPort]bool {
	held := map[peerPort]bool{{22, "tcp"}: true}
	mode, _ := env.Get("STOWAGE_TLS_MODE")
	ports, _ := in.frontServedPorts(mode, func(k string) string { v, _ := env.Get(k); return v })
	for _, n := range ports {
		held[peerPort{n, "tcp"}] = true
	}
	for _, r := range in.R.Spec.L4.Routes {
		held[peerPort{r.Port, r.Protocol}] = true
	}
	return held
}

// FirewallConf is the VM's firewall ruleset, which flushes its own table only.
const FirewallConf = "/etc/nftables.conf"

// firewallLock takes the firewall's lock, dir/.firewall.lock (dir: O.Firewall, PortRules on the VM,
// in each of Stowage's processes that writes a file FirewallConf includes and loads it: the host
// daemon, ssh-boot, an install's start). A load reads every file the ruleset includes as it parses,
// and commits whole: each holds the lock from its files' writes to its load's end, so the last load
// is of the last files, never an older view committed over a newer one. The boot's own loads
// (nftables.service, the cloud-config's step) take no lock: the units that write after them are
// ordered after them. The lock is not taken twice in one process.
func firewallLock(ctx context.Context, dir string) (func(), error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("the firewall's lock: %w", err)
	}
	unlock, err := flock.Take(ctx, filepath.Join(dir, ".firewall.lock"), flock.Create, true, 100*time.Millisecond, nil)
	if err != nil {
		return nil, fmt.Errorf("the firewall's lock: %w", err)
	}
	return unlock, nil
}

// openPorts opens the install's host ports in the VM's firewall (O.Firewall): a TLS front's, the
// ports the stack's bridges reach the L4 routes' services on (hn), and every L4 route's in every
// mode, from the sources its allowlist holds, on its bind address alone when it has one; the
// front's and a route's on their host.interfaces roles' interfaces alone when they name some. The
// routes' services run on the host's network, so their traffic meets the input chain alone: one
// rule file of the install's own, O.Firewall/<name>-ports.nft, under /run, so a boot drops the
// routes' ports (input drops by default) until the install's start writes it. The roles'
// forwarding (forwardNft) goes to O.Firewall/forward/<name>-forward.nft, which the forward chain
// includes ahead of its drop, so a boot forwards nothing between the host's interfaces until the
// start writes it. The front's ports, which Docker translates to its container past the input
// chain, are held to its roles by <dir>/nftables.d/<name>-front.hold (frontHolds), which the
// hold chain ahead of the forward chain includes (a drop there is final), removed while none is
// held (an earlier release's bundle includes no *.hold: a rollback never loads it); the stack's
// named bridges' accepts (bridgeNft) go to the forward chain's <name>-bridges.nft; and
// <name>-l4.nft, where earlier releases kept their L4 allowlists, is removed.
// The front's ports are those something serves on (frontServed). The ruleset is loaded again when
// any file changed.
func (in *Installer) openPorts(ctx context.Context, env *EnvFile, hn hostNet) error {
	if in.O.Firewall == "" {
		return nil
	}
	// The VM's NICs read once, and each role without its NIC warned of once, for the whole run.
	in.unnamed = newUnnamedRoles()
	defer func() { in.unnamed = nil }()
	name := in.R.Spec.Name
	var input []byte
	mode, _ := env.Get("STOWAGE_TLS_MODE")
	served, err := in.frontServedPorts(mode, func(k string) string { v, _ := env.Get(k); return v })
	if err != nil {
		return err
	}
	if len(served) > 0 {
		var ports []string
		for _, n := range served {
			ports = append(ports, strconv.Itoa(n))
		}
		input = fmt.Appendf(input, "%stcp dport { %s } accept\n", in.iif(in.R.Spec.Front.Interfaces...), strings.Join(ports, ", "))
	}
	// The ports the stack's own services reach a target on, from its bridges.
	for _, proto := range []string{"tcp", "udp"} {
		var ports []string
		for _, p := range hn.bridged() {
			if p.Protocol == proto {
				ports = append(ports, strconv.Itoa(p.Port))
			}
		}
		if len(ports) > 0 {
			input = fmt.Appendf(input, "iifname \"br-*\" %s dport { %s } accept\n", proto, strings.Join(ports, ", "))
		}
	}
	get := func(k string) string { v, _ := env.Get(k); return v }
	var dns []byte
	for _, r := range in.R.Spec.L4.Routes {
		if !l4Served(r, hn.off) {
			continue // its service's profiles are off: nothing listens on its port
		}
		// A route with a bind address is reached on it alone, over its family alone.
		daddr, family := "", ""
		if a := bindAddr(r, get); a != "" {
			family = "ip"
			if !netip.MustParseAddr(a).Is4() {
				family = "ip6"
			}
			daddr = family + " daddr " + a + " "
		}
		// A route on its interfaces is reached on them alone.
		daddr = in.iif(r.Interfaces...) + daddr
		// What this route answers on port 53 to from, the chain dns leaves to it: the clients it
		// refuses ask the VM's own resolver.
		answers := func(from string) {
			if r.Port == 53 && len(in.R.Spec.Host.Bridges()) > 0 {
				dns = fmt.Appendf(dns, "%s%s dport 53 %sreturn\n", daddr, r.Protocol, from)
			}
		}
		// A route the front terminates TLS on is the front's port, whose sources the front
		// filters; in loopback mode it is published on the loopback address alone.
		if r.Terminated() {
			if mode, _ := env.Get("STOWAGE_TLS_MODE"); mode != Loopback {
				input = fmt.Appendf(input, "%stcp dport %d accept\n", daddr, r.Port)
			}
			continue
		}
		if r.AllowInput == "" {
			input = fmt.Appendf(input, "%s%s dport %d accept\n", daddr, r.Protocol, r.Port)
			answers("")
			continue
		}
		v, _ := env.Get(r.AllowInput)
		if err := checkSources(v); err != nil {
			return fmt.Errorf("%s: %w", r.AllowInput, err)
		}
		v4, v6 := familySources(v)
		for _, f := range []struct {
			match string
			set   []string
		}{{"ip", v4}, {"ip6", v6}} {
			if len(f.set) > 0 && (family == "" || family == f.match) {
				input = fmt.Appendf(input, "%s%s dport %d %s saddr { %s } accept\n", daddr, r.Protocol, r.Port, f.match, strings.Join(f.set, ", "))
				answers(fmt.Sprintf("%s saddr { %s } ", f.match, strings.Join(f.set, ", ")))
			}
		}
	}
	// What a service's table steers to its own transparent sockets (TPROXY), on the roles it names:
	// the packet keeps the destination it had, no address of this host's.
	for _, role := range in.transparentRoles(hn) {
		input = fmt.Appendf(input, "%smeta l4proto { tcp, udp } socket transparent 1 accept\n", in.iif(role))
	}
	if err := in.forwardRoles(ctx, get); err != nil {
		return err
	}
	// The forward chains' files: the roles' forwarding, the front's ports held to its roles (the
	// hold chain's), the stack's named bridges.
	files := []struct {
		path, what string
		rule, cur  []byte
		had        bool
	}{
		{path: filepath.Join(in.O.Firewall, name+"-ports.nft"), what: "ports", rule: input},
		{path: filepath.Join(in.O.Firewall, ForwardDir, name+"-forward.nft"), what: "forwarding between the host's interfaces",
			rule: forwardNft(in.R.Spec.Host, func(r string) string { return in.roleDevice(r, get) })},
		{path: filepath.Join(in.O.Firewall, DNSDir, name+"-dns.nft"), what: "own DNS service", rule: dns},
		// On the persistent partition, loaded from a boot on, before the install's start: the
		// front's holds, in the hold chain ahead of the forward chain (a drop there is final,
		// whatever the forward chain accepts), and the stack's named bridges' accepts in the
		// forward chain, so the containers Docker restarts on them are reached from the boot on.
		{path: filepath.Join(in.O.Dir, ForwardRules, name+"-front.hold"), what: "front's interfaces", rule: in.frontHolds(env, hn.bridges)},
		{path: filepath.Join(in.O.Dir, ForwardRules, name+"-bridges.nft"), what: "stack's named bridges", rule: bridgeNft(hn.bridges)},
		// Where earlier releases kept their L4 allowlists, and an earlier build the holds: removed.
		{path: filepath.Join(in.O.Dir, ForwardRules, name+"-l4.nft"), what: "L4 routes' allowlists"},
	}
	// The lock is taken only when a file changes: a start that changes nothing writes and loads
	// nothing (and needs no lock directory). Under it, each file is read again.
	stale := false
	for i := range files {
		f := files[i]
		rule := f.rule
		if rule != nil {
			rule = append(fmt.Appendf(nil, "# %s's %s, which every start of the install writes.\n", name, f.what), rule...)
		}
		// As the loop below judges a change: the file's bytes against the rule's.
		if cur, _ := os.ReadFile(f.path); !bytes.Equal(cur, rule) {
			stale = true
		}
	}
	if !stale {
		return nil
	}
	unlock, err := firewallLock(ctx, in.O.Firewall)
	if err != nil {
		return err
	}
	defer unlock()
	changed := false
	for i := range files {
		f := &files[i]
		if f.rule != nil {
			f.rule = append(fmt.Appendf(nil, "# %s's %s, which every start of the install writes.\n", name, f.what), f.rule...)
		}
		cur, err := os.ReadFile(f.path)
		f.cur, f.had = cur, err == nil
		if bytes.Equal(cur, f.rule) {
			continue
		}
		changed = true
		if f.rule == nil {
			err = os.Remove(f.path)
		} else if err = os.MkdirAll(filepath.Dir(f.path), 0o755); err == nil {
			err = writeAtomic(f.path, bytes.NewReader(f.rule), 0o644, nil)
		}
		if err != nil {
			return fmt.Errorf("the firewall's rules for the %s: %w", f.what, err)
		}
	}
	if !changed {
		return nil
	}
	if _, err := in.O.Host.Run(ctx, Cmd{Args: []string{"nft", "-f", FirewallConf}}); err != nil {
		// No file a failed load left in the run directory (ports, forwarding, DNS): the next start finds a change, and loads
		// again. The persistent partition's files go back to what they were, which the next boot
		// loads.
		_ = os.Remove(files[0].path)
		_ = os.Remove(files[1].path)
		_ = os.Remove(files[2].path)
		for _, f := range files[3:] {
			if f.had {
				_ = writeAtomic(f.path, bytes.NewReader(f.cur), 0o644, nil)
			} else {
				_ = os.Remove(f.path)
			}
		}
		return fmt.Errorf("loading the firewall with the install's ports: %w", err)
	}
	return nil
}

// frontHolds are the VM's hold chain's rules (a base chain ahead of the forward chain, whose drop is
// final) holding the ports Docker publishes the front on to the front's roles (front.interfaces;
// an L4 route the front terminates TLS on, to its own): every packet, in its original direction,
// of a connection to one of them (its original destination port, which Docker's DNAT translates to the
// front container's, so the input chain never sees it) forwarded to a container bridge (docker0,
// br-*, or one of the stack's named bridges: the stack's network; another translation to the port,
// a cluster's service address, is not judged)
// is dropped from any interface but those roles' (the stack's own containers reach the front by
// its routes' names, on their network); nil when none is held,
// or in loopback mode, where the front is on the loopback address alone.
func (in *Installer) frontHolds(env *EnvFile, bridges []string) []byte {
	if mode, _ := env.Get("STOWAGE_TLS_MODE"); !in.R.Spec.HasFront() || mode == Loopback {
		return nil
	}
	var rules []byte
	hold := func(ports []string, roles []string) {
		radios := in.radioNames()
		if len(roles)+len(radios) == 0 || len(ports) == 0 {
			return
		}
		// The input chain's rule (iif) warned of a role without its NIC already.
		names := in.roleNames(false, roles...)
		var from string
		switch {
		case len(roles) == 0: // every interface but the radios
			from = "iifname { " + strings.Join(radios, ", ") + " } "
		case len(names) == 0: // no role named: closed
		case len(names) == 1:
			from = "iifname != " + names[0] + " "
		default:
			from = "iifname != { " + strings.Join(names, ", ") + " } "
		}
		for _, out := range append([]string{"br-*", "docker0"}, bridges...) { // every bridge of the stack's
			rules = fmt.Appendf(rules, "meta l4proto tcp ct direction original ct status dnat ct original proto-dst { %s } oifname %q %sdrop\n",
				strings.Join(ports, ", "), out, from)
		}
	}
	var front []string
	mode, _ := env.Get("STOWAGE_TLS_MODE")
	ports, _ := in.frontServedPorts(mode, func(k string) string { v, _ := env.Get(k); return v })
	for _, n := range ports {
		front = append(front, strconv.Itoa(n))
	}
	hold(front, in.R.Spec.Front.Interfaces)
	for _, r := range in.R.Spec.L4.Routes {
		if r.Terminated() {
			hold([]string{strconv.Itoa(r.Port)}, r.Interfaces)
		}
	}
	return rules
}

// transparentRoles are the roles the services this start runs on the host's network (hn) intercept
// traffic on (services.<name>.transparent), sorted, each once: none for a service a profile turned
// off.
func (in *Installer) transparentRoles(hn hostNet) []string {
	var roles []string
	for name, svc := range in.R.Spec.Services {
		if hn.targets[name] {
			roles = append(roles, svc.Transparent...)
		}
	}
	slices.Sort(roles)
	return slices.Compact(roles)
}

// ipv6Proc is the kernel's IPv6 settings, absent where it runs without IPv6 (ipv6.disable=1).
var ipv6Proc = "/proc/sys/net/ipv6"

// ForwardChain is the iptables chain, jumped to from Docker's DOCKER-USER, that accepts what the
// VM forwards between host.interfaces roles (forwardRules) past Docker's FORWARD policy (DROP):
// one name, as a VM holds one install. Each command waits for the xtables lock (-w), so a
// check failing on Docker's hold never adds a second jump.
const ForwardChain = "STOWAGE-FORWARD"

// forwardPair is one role's traffic out of a role it forwards to, each by its device on this host.
type forwardPair struct{ in, out string }

// forwardPairs are the roles' forwarding (host.interfaces.<role>.forward), by role then as
// declared, each role by its device on this host (dev; "" leaves the pair out, and names the role
// in unmapped but for an optional one).
func forwardPairs(h *spec.Host, dev func(role string) string) (pairs []forwardPair, unmapped []string) {
	if h == nil {
		return nil, nil
	}
	for _, role := range sortedKeys(h.Interfaces) {
		// The frames between a bridge's own ports cross the host's forward chains too, where
		// Docker has the kernel filter bridges (br_netfilter).
		if d := dev(role); d != "" && h.Interfaces[role].Bridge() {
			pairs = append(pairs, forwardPair{d, d})
		}
		for _, out := range h.Interfaces[role].Forward {
			in, o := dev(role), dev(out)
			for r, d := range map[string]string{role: in, out: o} {
				// A bridge is the VM's: another host may have none.
				if d == "" && !h.Interfaces[r].Optional && !h.Interfaces[r].Bridge() && !slices.Contains(unmapped, r) {
					unmapped = append(unmapped, r)
				}
			}
			if in != "" && o != "" {
				pairs = append(pairs, forwardPair{in, o})
			}
		}
	}
	slices.Sort(unmapped)
	return pairs, unmapped
}

// forwardRules are chain's rules, as iptables-restore reads them: each role's traffic out of each
// role it forwards to (forwardPairs), and the replies back, nothing new into the role; nil when no
// pair is forwarded. The stack's own table judges what is forwarded.
func forwardRules(h *spec.Host, chain string, dev func(role string) string) (rules []byte, unmapped []string) {
	pairs, unmapped := forwardPairs(h, dev)
	if len(pairs) == 0 {
		return nil, unmapped
	}
	b := fmt.Appendf(nil, "*filter\n:%s - [0:0]\n", chain)
	for _, p := range pairs {
		b = fmt.Appendf(b, "-A %s -i %s -o %s -j ACCEPT\n", chain, p.in, p.out)
		b = fmt.Appendf(b, "-A %s -i %s -o %s -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT\n", chain, p.out, p.in)
	}
	return append(b, "COMMIT\n"...), unmapped
}

// bridgeNft are the VM's forward chain's rules leaving the stack's own named bridges (bridges) to
// Docker's chains, as the chain does docker0 and br-*; nil for none.
func bridgeNft(bridges []string) []byte {
	var b []byte
	for _, n := range bridges {
		b = fmt.Appendf(b, "iifname %q accept\noifname %q accept\n", n, n)
	}
	return b
}

// forwardNft are the VM's forward chain's rules for the roles' forwarding (forwardPairs), IPv4 and
// IPv6 alike: each pair's new traffic accepted, its replies by the chain's own conntrack rule; the
// chain drops what is forwarded between the host's interfaces otherwise. nil when none is.
func forwardNft(h *spec.Host, dev func(role string) string) []byte {
	pairs, _ := forwardPairs(h, dev)
	var b []byte
	for _, p := range pairs {
		b = fmt.Appendf(b, "iifname %q oifname %q accept\n", p.in, p.out)
	}
	return b
}

// forwards reports whether the release forwards between host.interfaces roles.
func forwards(h *spec.Host) bool {
	if h == nil {
		return false
	}
	for _, i := range h.Interfaces {
		if len(i.Forward) > 0 {
			return true
		}
	}
	return false
}

// roleDevice is a host.interfaces role's device on this host: a tun role's, the one its service
// opens (its device, else its own name); on the VM a NIC role's own name (the VM names its NICs by
// their roles); on a Docker host a NIC role's is the NIC --interface named, as given or recorded
// (get); "" when none is.
func (in *Installer) roleDevice(role string, get func(string) string) string {
	h := in.R.Spec.Host
	if h != nil && h.Interfaces[role].Kind == spec.InterfaceTUN {
		return h.Interfaces[role].DeviceName(role)
	}
	if in.O.Firewall != "" || h == nil {
		return role
	}
	// A recorded name is read back as a flag's is checked: it goes into the host's rules as root.
	if d := cmp.Or(in.O.Interfaces[role], get(InterfaceVar(role))); ifName.MatchString(d) {
		return d
	}
	return ""
}

// forwardRoles gives the install's forwarding chain (forwardChain) its rules (forwardRules), for
// IPv4 and IPv6, through applyChain: replaced at each start, in one transaction each that
// replaces the chain's rules alone, DOCKER-USER made to jump to it, recorded under /run
// (forwardRecord, which a boot empties as it does iptables's rules) and marked applied once every
// table took them; with no role forwarding, a recorded chain is removed, else iptables is left
// alone.
func (in *Installer) forwardRoles(ctx context.Context, get func(string) string) error {
	chain := in.forwardChain()
	rules, unmapped := in.forwardTables(get)
	for _, r := range unmapped {
		in.O.logf("warning: host.interfaces.%s: no NIC of this host plays it (`--interface %s=<NIC>` on a re-run names one): the forwarding through it is not applied", r, r)
	}
	const what = "the forwarding between the host's interfaces"
	// Its mark first: a mark from an earlier start says nothing of an engine that changed, and
	// is written only once every table took the rules.
	mark := appliedMark(in.forwardRecord())
	if err := os.Remove(mark); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("%s: %w", what, err)
	}
	if in.O.Firewall == "" && rules != nil {
		if err := in.dockerUserReached(ctx, what); err != nil {
			return err
		}
	}
	if err := in.applyChain(ctx, chain, in.forwardRecord(), rules, what, false); err != nil || rules == nil {
		return err
	}
	return writeAtomic(mark, bytes.NewReader(chainRecord(rules)), 0o644, nil)
}

// applyChain gives chain, which DOCKER-USER jumps to, its rules by table (iptables, ip6tables: a
// table's iptables-restore input; a table left out is left alone), in one transaction each that
// replaces the chain's rules alone, and makes sure DOCKER-USER jumps to it.
// record, under /run (which a boot empties as it does iptables's rules), holds what it applied: a
// start replaces them, so a chain flushed or edited meanwhile holds again (nothing checks its
// content otherwise). With no rules, a recorded chain is removed (dropChain), else iptables is
// left alone. what names the chain in an error.
func (in *Installer) applyChain(ctx context.Context, chain, record string, rules map[string][]byte, what string, boot bool) error {
	if rules == nil {
		if !fileExists(record) {
			return nil // nothing applied: iptables is left alone
		}
		return in.dropChain(ctx, chain, record)
	}
	host := in.O.host()
	tables := []string{"iptables", "ip6tables"}
	if _, err := os.Stat(ipv6Proc); err != nil {
		tables = tables[:1] // a kernel without IPv6: Docker keeps no ip6tables chain either
	}
	// The record goes first, as what the chain may hold: a start that fails here leaves it, so a
	// later one with no rules still removes the chain.
	if err := os.MkdirAll(filepath.Dir(record), 0o755); err != nil {
		return err
	}
	if err := writeAtomic(record, bytes.NewReader(chainRecord(rules)), 0o644, nil); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	for _, t := range tables {
		r := rules[t]
		if r == nil {
			continue // a table the rules leave alone
		}
		if _, err := host.Run(ctx, Cmd{Args: []string{t + "-restore", "-w", "--noflush"}, Stdin: bytes.NewReader(r)}); err != nil {
			return fmt.Errorf("%s (%s): %w", what, t, err)
		}
		jump := []string{"DOCKER-USER", "-j", chain}
		if _, err := host.Run(ctx, Cmd{Args: append([]string{t, "-w", "-C"}, jump...)}); err == nil {
			continue
		}
		// A boot runs before Docker: DOCKER-USER is made here, which Docker keeps, and its rules, as
		// it starts. After it, one missing is an engine that keeps none: an error.
		if boot {
			if _, err := host.Run(ctx, Cmd{Args: []string{t, "-w", "-n", "-L", "DOCKER-USER"}}); err != nil {
				if _, err := host.Run(ctx, Cmd{Args: []string{t, "-w", "-N", "DOCKER-USER"}}); err != nil {
					return fmt.Errorf("%s (%s's DOCKER-USER): %w", what, t, err)
				}
			}
		}
		if _, err := host.Run(ctx, Cmd{Args: append([]string{t, "-w", "-I"}, jump...)}); err != nil {
			return fmt.Errorf("%s (%s's DOCKER-USER): %w", what, t, err)
		}
	}
	return nil
}

// forwardTables are the forwarding chain's rules by table (forwardRules, the same for IPv4 and
// IPv6), nil for none, and the roles no device plays.
func (in *Installer) forwardTables(get func(string) string) (map[string][]byte, []string) {
	want, unmapped := forwardRules(in.R.Spec.Host, in.forwardChain(), func(r string) string { return in.roleDevice(r, get) })
	if want == nil {
		return nil, unmapped
	}
	return map[string][]byte{"iptables": want, "ip6tables": want}, unmapped
}

// forwardApplied reports whether the forwarding the release and get give is the one a start
// applied whole (forwardMarked) and DOCKER-USER still jumps to (chainJumped).
func (in *Installer) forwardApplied(ctx context.Context, get func(string) string) bool {
	rules, _ := in.forwardTables(get)
	return in.forwardMarked(get) && in.chainJumped(ctx, in.forwardChain(), rules)
}

// forwardMarked reports whether the forwarding the release and get give is the one a start
// applied whole (its applied mark), the pairs through a role no device plays left out.
func (in *Installer) forwardMarked(get func(string) string) bool {
	rules, _ := in.forwardTables(get)
	mark, err := os.ReadFile(appliedMark(in.forwardRecord()))
	return err == nil && rules != nil && bytes.Equal(mark, chainRecord(rules))
}

// appliedMark is where forwardRoles marks the forwarding's rules applied, every table having
// taken them: what status and tune read as in force.
func appliedMark(record string) string { return record + ".applied" }

// chainRecord is what applyChain records of rules: the iptables then the ip6tables ones, nil for
// none.
func chainRecord(rules map[string][]byte) []byte {
	if len(rules) == 0 {
		return nil
	}
	return append(slices.Clone(rules["iptables"]), rules["ip6tables"]...)
}

// iif is the firewall's match of a rule on the host.interfaces roles given, the interfaces' names
// (iifname { … } for more than one); none (or only empty ones) for every interface. It fails
// closed: a NIC role the VM's cloud-config names no NIC for (a VM made by a release that named
// none) keeps its match, which no interface meets, warned — a port meant for some interfaces is
// never opened on the others. A tun device is matched by its name (its device's) before its
// service opens it.
func (in *Installer) iif(roles ...string) string {
	names := in.roleNames(true, roles...)
	switch len(names) {
	case 0:
		if radios := in.radioNames(); len(radios) > 0 {
			return "iifname != { " + strings.Join(radios, ", ") + " } "
		}
		return ""
	case 1:
		return "iifname " + names[0] + " "
	}
	return "iifname { " + strings.Join(names, ", ") + " } "
}

// radioNames are the devices of the VM's radios (spec.RadioLinks), quoted for nft: what is open on every interface
// leaves them out, as the network each is on is whichever it joined; a port is opened on one by a
// list of interfaces that names it.
func (in *Installer) radioNames() []string {
	var names []string
	for _, role := range in.R.Spec.Host.RadioLinks() {
		names = append(names, strconv.Quote(role))
	}
	return names
}

// roleNames are the interfaces' names of the host.interfaces roles given, quoted for nft, as iif
// matches them, warning (warn) of a NIC role the VM names no NIC for, once an openPorts run (once
// a call outside one); none for no role or only empty ones.
func (in *Installer) roleNames(warn bool, roles ...string) []string {
	var names []string
	// Outside an openPorts run, this call's own warnings.
	u := in.unnamed
	if u == nil {
		u = newUnnamedRoles()
	}
	for _, role := range roles {
		if role == "" {
			continue
		}
		dev := role
		if h := in.R.Spec.Host; h != nil {
			dev = h.Interfaces[role].DeviceName(role)
			if i, ok := h.Interfaces[role]; warn && ok && i.NIC() && !i.Optional && !u.warned[role] && !roleNamed(role) {
				u.warned[role] = true
				in.unnamedRoleWarning(role, i.Primary, u.there)
			}
		}
		names = append(names, strconv.Quote(dev))
	}
	return names
}

// unnamedRoles are the warnings of NIC roles the VM names no NIC for: the VM's NICs (there, read
// at the first question) and the roles warned of already, each warned of once.
type unnamedRoles struct {
	there  vmNICs
	warned map[string]bool
}

func newUnnamedRoles() *unnamedRoles {
	return &unnamedRoles{there: nicsThere(sysNetDir, udevDataDir), warned: map[string]bool{}}
}

// unnamedRoleWarning warns that no NIC of the VM is named role, with what names one: for a
// secondary, or a primary the cloud-config names (by its MAC, or by its original name, pinned or
// not), the case it is in (unnamedRoleHint, as the host daemon's refusal tells it); for a primary
// it does not name, which `network attach` refuses and the cloud-config's network matches as it
// named it, a VM made by this release, the install's secrets, backup configuration and backup
// moved to it.
// there answers what the hint asks of the VM's NICs (nicsThere, read once per openPorts run).
func (in *Installer) unnamedRoleWarning(role string, primary bool, there vmNICs) {
	ctl := in.R.Ctl()
	named, err := seedNamed(in.R.Spec.Name, role)
	if err != nil {
		in.O.logf("warning: no NIC of this VM is named %s: its ports reach nothing: %v: restore it as the VM's cloud-config writes it (`sudo %s reboot` writes it again)", role, err, ctl)
		return
	}
	if primary && !named {
		in.O.logf("warning: no NIC of this VM is named %s, the primary (its cloud-config, from before its release named it, names none): its ports reach nothing; a VM made by this release names it: `sudo %s secrets export --recipient <age key>` and `sudo %s backup run` here, a new VM of this release made with those secrets (`vm create --secrets`, or `vm seed --await-secrets`), then there `sudo %s backup config` with this VM's destination and rclone config, and `sudo %s restore <backup>`", role, ctl, ctl, ctl, ctl)
		return
	}
	hint, err := unnamedRoleHint(networkdDir, in.R.Spec.Name, ctl, in.O.Dir, role, there)
	if r, refused := Refusal(err); refused {
		// A record the hint reads that does not decode: its refusal, with its fix.
		in.O.logf("warning: no NIC of this VM is named %s: its ports reach nothing: what names one is not known (%s): %s", role, r.Reason, r.Fix)
		return
	}
	if err != nil {
		in.O.logf("warning: no NIC of this VM is named %s: its ports reach nothing: what names one is not known (%v)", role, err)
		return
	}
	in.O.logf("warning: no NIC of this VM is named %s: its ports reach nothing: %s", role, hint)
}

// familySources splits an allowlist into its IPv4 and IPv6 prefixes, as the firewall's sets
// hold them, widest first: an address is its own /32 or /128 (an IPv4-mapped one IPv4's), a
// prefix's host bits are cleared, and one another holds is left out.
func familySources(v string) (v4, v6 []string) {
	var prefixes []netip.Prefix
	for _, s := range splitSources(v) {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			a, _ := netip.ParseAddr(s)
			p = netip.PrefixFrom(a, a.BitLen())
		}
		if a := p.Addr(); a.Is4In6() && p.Bits() >= 96 {
			p = netip.PrefixFrom(a.Unmap(), p.Bits()-96)
		}
		prefixes = append(prefixes, p.Masked())
	}
	// Widest first, so a prefix another holds is left out.
	slices.SortStableFunc(prefixes, func(a, b netip.Prefix) int { return a.Bits() - b.Bits() })
	var kept []netip.Prefix
	for _, p := range prefixes {
		if slices.ContainsFunc(kept, func(k netip.Prefix) bool { return k.Addr().Is4() == p.Addr().Is4() && k.Contains(p.Addr()) }) {
			continue
		}
		kept = append(kept, p)
	}
	for _, p := range kept {
		if p.Addr().Is4() {
			v4 = append(v4, p.String())
		} else {
			v6 = append(v6, p.String())
		}
	}
	return v4, v6
}

// PortRules is the VM's directory of the rules the firewall's input chain includes, under /run.
const PortRules = "/run/nftables.d"

// ForwardDir is the directory, under PortRules, of the rules the VM's forward chain includes
// for the roles' forwarding (forwardNft), which every start writes.
const ForwardDir = "forward"

// DNSDir is the directory, under PortRules, of the rules the VM's chain dns includes: what a
// service of the stack answers on port 53 to a bridge's clients, which every start writes.
const DNSDir = "dns"

// ForwardRules is the directory of the install (on the VM's persistent partition) holding the
// rules the firewall's forward chain includes.
const ForwardRules = "nftables.d"

// tunables prints each advanced input of the install's shape: its recorded value (a secret's
// redacted), or (not set) when none is: the compose file's default, or off for one the front
// reads.
func (in *Installer) tunables(env *EnvFile, tls bool) {
	pr := ui.New(in.O.Out, false)
	for _, i := range in.R.Spec.Inputs {
		if !i.Advanced || !applies(i, in.shape(), tls) {
			continue
		}
		v, ok := env.Get(i.Key)
		switch {
		case !ok:
			v = "(not set)"
		case i.Secret:
			v = redact(v)
		}
		pr.Field(9, "tunable", fmt.Sprintf("%s=%s", i.Key, v))
	}
}

// Status prints what the install runs and its services.
func (in *Installer) Status(ctx context.Context) error {
	env, err := in.open()
	if err != nil {
		return err
	}
	dir := in.O.Dir
	get := func(k string) string { v, _ := env.Get(k); return v }
	pr := ui.New(in.O.Out, false)
	fmt.Fprintln(in.O.Out, pr.Heading(fmt.Sprintf("%s %s (revision %s)", get("STOWAGE_NAME"), get("STOWAGE_PROJECT_VERSION"), get("STOWAGE_REVISION"))))
	pr.Field(9, "registry", get("STOWAGE_REGISTRY"))
	switch host, problem := in.heldLoginHost(); {
	case host != "":
		pr.Field(9, "login", fmt.Sprintf("held for %s", host))
	case problem != "":
		pr.Field(9, "login", fmt.Sprintf("unreadable: %s", problem))
	}
	p, by := in.tuneProfile(get)
	pr.Field(9, "tune", fmt.Sprintf("%s (%s)", p, by))
	// The allowlists' and the input table's states are read once, for the gateway line and the L4
	// routes' lines.
	ca := in.l4FactsOf(ctx, get)
	if g := in.gatewayStatus(ctx, get, &ca); g != "" {
		pr.Field(9, "gateway", g)
	}
	split := in.volumesSplit()
	switch unfinished, failed, _ := in.firstInstall(); {
	case split != nil:
		fmt.Fprintf(in.O.Out, "not running: %v (or a restore is running)\n", split)
	case failed != "":
		fmt.Fprintf(in.O.Out, "not finished: the first install failed (%s); a re-run of the installer with --dir %s finishes it\n", failed, dir)
	case unfinished:
		fmt.Fprintf(in.O.Out, "not finished: the first install runs, or was stopped; a re-run of the installer with --dir %s finishes it\n", dir)
	case in.restoreAwaited():
		fmt.Fprintf(in.O.Out, "awaiting its data: made again by --secrets: %s\n", in.awaitedHint())
	}
	// Whatever line the state above gives: the front is held while the install awaits its data.
	if in.frontWaits(env) {
		fmt.Fprintln(in.O.Out, "the front waits for the restore, which brings its certificates back (an `acme` or `dns-cloudflare` mode): its routes are not served until then")
	}
	for _, r := range in.R.Spec.Front.Routes {
		pr.Field(9, r.Name, get(spec.URLVar(r.Name)))
	}
	// Each L4 route: its protocol and host port, and the endpoint the stack reads when it has one.
	off, err := in.servicesOff(env)
	if err != nil {
		pr.Warning(fmt.Sprintf("the services whose profiles are off could not be read: %v", err))
	}
	for _, r := range in.R.Spec.L4.Routes {
		line := strings.TrimSpace(fmt.Sprintf("%s/%d %s", r.Protocol, r.Port, get(spec.L4Var(r.Name))))
		if e := in.l4Exposure(r, get, off, ca); e != "" {
			line += " · " + e
		}
		pr.Field(9, r.Name, line)
	}
	if url := in.dockerEndpoint(env); url != "" {
		pr.Field(9, "endpoint", url)
	}
	in.tunables(env, get("STOWAGE_TLS_MODE") != Loopback)
	if get("STOWAGE_TLS_MODE") == "byo" {
		st, err := certStatus(dir, time.Now(), in.renewHint())
		if err != nil {
			pr.Warning(fmt.Sprintf("the certificate could not be read: %v", err))
		}
		in.printCert(st)
	}
	for _, w := range in.caWarnings(ctx, in.R.Spec.Front.Routes, get("STOWAGE_TLS_MODE"), in.frontWaits(env), get) {
		pr.Warning(w)
	}
	if p := in.dockerPressure(ctx); p != nil {
		if p.Level == "unknown" {
			pr.Field(9, "pressure", fmt.Sprintf("unknown: the disk cannot be read (soft %d%%, hard %d%%)", p.SoftPct, p.HardPct))
		} else {
			pr.Field(9, "pressure", fmt.Sprintf("%s: %.1f%% used (soft %d%%, hard %d%%)", p.Level, p.UsedPct, p.SoftPct, p.HardPct))
		}
		if l := p.Last; l != nil {
			fmt.Fprintf(in.O.Out, "          last POST at %s (%s, %.1f%%): %s\n", l.At.Format(time.RFC3339), l.Level, l.UsedPct, l.Result)
		}
	}
	out, err := in.Compose(ctx, env, nil, "ps", "--all")
	if err != nil {
		return err
	}
	if _, err := in.O.Out.Write(out); err != nil {
		return err
	}
	// Compose's table says exited; the services down are told apart from one-shots that finished.
	list, err := in.stackServices(ctx, env, nil)
	if err != nil {
		pr.Warning(fmt.Sprintf("which services are down could not be read: %v", err))
		return nil
	}
	printDown(pr, list)
	return nil
}

// ports returns each route's loopback port: base's, with given (--ports) over it.
func (in *Installer) ports(base, given map[string]int) (map[string]int, error) {
	f := in.R.Spec.Front
	ports := maps.Clone(base)
	if ports == nil {
		ports = map[string]int{}
	}
	for k, v := range given {
		if !slices.ContainsFunc(f.Routes, func(r spec.Route) bool { return r.Name == k }) {
			return nil, fmt.Errorf("--ports: %q is no route (%s)", k, strings.Join(f.RouteNames(), ", "))
		}
		if v < 1 || v > 65535 {
			return nil, fmt.Errorf("--ports: %s=%d is not a TCP port", k, v)
		}
		ports[k] = v
	}
	seen := map[int]string{}
	for _, r := range f.Routes {
		p, ok := ports[r.Name]
		if !ok {
			return nil, fmt.Errorf("route %s has no port", r.Name)
		}
		if other, dup := seen[p]; dup {
			return nil, fmt.Errorf("--ports: %s and %s both use %d", other, r.Name, p)
		}
		seen[p] = r.Name
	}
	return ports, nil
}

// knownInputs refuses a --set or answers key that names no input of this run: a typo is an
// error, never a silently unused value.
func (in *Installer) knownInputs(mode string) error {
	used := map[string]bool{}
	for _, i := range in.inputList(mode) {
		used[i.Key] = true
	}
	var unknown []string
	for _, m := range []map[string]string{in.O.Set, in.O.Answers} {
		for k := range m {
			if !used[k] && !slices.Contains(unknown, k) {
				unknown = append(unknown, k)
			}
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		hint := ""
		if mode == Loopback && slices.ContainsFunc(unknown, in.R.Spec.IsDomainInput) {
			hint = "; a route's domain is one with --tls or --domains"
			if in.again {
				hint = "; this install is in loopback mode, which serves no domain"
			}
		}
		for _, k := range unknown {
			if i, ok := in.R.Spec.Input(k); ok && i.When != "" && !applies(i, in.shape(), mode != Loopback) {
				hint += fmt.Sprintf("; %s is asked in a %s mode alone, and this is %s", k, i.When, mode)
			}
		}
		return fmt.Errorf("no input of this install is named %s (inputs: %s%s)", strings.Join(unknown, ", "), strings.Join(sortedKeys(used), ", "), hint)
	}
	return nil
}

// inputList is every input a first install in this mode records: the front's, then the project's
// that apply to this install's shape in this mode. A project input holding a route's domain is
// checked as one, and one the front's configuration reads as its value (frontCheck).
func (in *Installer) inputList(mode string) []input {
	tls := mode != Loopback
	out := in.frontInputs(mode)
	for _, i := range in.R.Spec.Inputs {
		if !applies(i, in.shape(), tls) {
			continue
		}
		check := frontCheck(in.R.Spec.Front, i.Key)
		if slices.ContainsFunc(in.R.Spec.L4.Routes, func(r spec.L4Route) bool { return r.AddressInput == i.Key }) {
			check = lint.CheckL4Address
		}
		if slices.ContainsFunc(in.R.Spec.L4.Routes, func(r spec.L4Route) bool { return r.BindInput == i.Key }) {
			check = lint.CheckL4Bind
			// A consented Docker host holds an allowlisted route's list for IPv4 alone.
			if in.O.Firewall == "" && in.gatewayConsented() && slices.ContainsFunc(in.allowed(), func(r spec.L4Route) bool { return r.BindInput == i.Key }) {
				check = chainChecks(check, func(v string) error {
					if v6Bound(v) {
						return errors.New("an IPv6 address, and this Docker host holds the route's allowlist for IPv4 alone (tune --apply): an IPv4 address, or none")
					}
					return nil
				})
			}
		}
		if slices.ContainsFunc(in.R.Spec.L4.Routes, func(r spec.L4Route) bool { return r.AllowInput == i.Key }) {
			check = checkSources
		}
		if slices.ContainsFunc(in.R.Spec.Front.Routes, func(r spec.Route) bool { return r.BasicAuth != nil && r.BasicAuth.Secret == i.Key }) {
			check = checkLoginPassword
		}
		domain := tls && in.R.Spec.IsDomainInput(i.Key)
		if domain {
			check = in.domainCheck
		}
		if in.setInput(i.Key) {
			check = chainChecks(check, checkSetElements)
		}
		if pick := in.tablePick(i.Key); pick != nil {
			check = chainChecks(check, pick)
		}
		if pick := in.imagePick(i.Key); pick != nil {
			check = chainChecks(check, pick)
		}
		if i.File() {
			check = fileInputCheck(i)
		} else {
			check = chainChecks(check, textInputCheck)
		}
		out = append(out, input{i, check, domain})
	}
	return out
}

// shape is the deploy shape this install is: kairos on the VM, else docker.
func (in *Installer) shape() string {
	if in.O.Preloaded {
		return "kairos"
	}
	return "docker"
}

// applies reports whether an input is asked by an install of shape (docker or kairos) in this TLS
// mode.
func applies(i spec.Input, shape string, tls bool) bool {
	if len(i.Shapes) > 0 && !slices.Contains(i.Shapes, shape) {
		return false
	}
	return !(i.When == "tls" && !tls) && !(i.When == "loopback" && tls)
}

var refInDefault = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// inputs resolves each input of list: --set, then the environment, then the answers
// file, then — when a prompter is set — the operator's answer to one form over every input left,
// then the default (which may name an earlier input as ${KEY}). Every missing required input, then
// every value its check refuses, is reported at once. back lets the form's review go back to the
// TLS mode (ErrBack).
func (in *Installer) inputs(ctx context.Context, list []input, back bool) (map[string]string, error) {
	o := &in.O
	given := map[string]string{}
	var qs []Question
	for n, i := range list {
		v, ok := o.Set[i.Key]
		// An advanced input is never taken from the environment: it would be recorded unseen.
		if !ok && !i.Advanced && in.inputEnv(i.Key) != "" {
			v, ok = in.inputEnv(i.Key), true
			// On a terminal a route's domain from the environment is asked, as the default: what
			// the stack is published on is never taken from an exported variable unseen.
			if o.Prompt != nil && i.domain {
				list[n].Default, ok = v, false
				i = list[n]
			}
		}
		if !ok {
			v, ok = o.Answers[i.Key]
		}
		if ok {
			given[i.Key] = v
		} else if i.File() {
			// Asked as a path, which is no secret; recorded as the file's content below.
			check := func(path string) error {
				if path == "" {
					return nil
				}
				v, err := loadFileInput(path)
				if err != nil {
					return err
				}
				return i.check(v)
			}
			qs = append(qs, Question{Title: cmp.Or(i.Prompt, i.Key), Key: i.Key, Required: i.Required, Check: check})
		} else if !i.Advanced {
			qs = append(qs, Question{Title: cmp.Or(i.Prompt, i.Key), Key: i.Key, Required: i.Required, Secret: i.Secret, Check: envAnd(i.check)})
		}
	}
	// A given value its check refuses is reported before the form, which would discard the answers.
	var bad []string
	for _, i := range list {
		if v, ok := given[i.Key]; ok {
			if err := i.checkValue(v); err != nil {
				bad = append(bad, fmt.Sprintf("%s: %v", i.Key, err))
			}
		}
	}
	if len(bad) > 0 {
		return nil, in.valueRefusal(bad)
	}
	defaults := func(answers map[string]string) map[string]string {
		values, _ := in.resolve(list, given, answers)
		return values
	}
	var answers map[string]string
	if o.Prompt != nil && len(qs) > 0 {
		f := Form{Questions: qs, Defaults: defaults, Review: true, Answers: in.answered, Go: in.goOn}
		if back {
			f.Back = "how it is served"
		}
		var err error
		answers, err = o.Prompt.Ask(ctx, f)
		if errors.Is(err, ErrBack) {
			in.answered = answers
		}
		if err != nil {
			return nil, err
		}
		for _, i := range list {
			if path := answers[i.Key]; i.File() && path != "" {
				if answers[i.Key], err = loadFileInput(path); err != nil {
					return nil, fmt.Errorf("%s: %w", i.Key, err)
				}
			}
		}
	}
	values, missing := in.resolve(list, given, answers)
	// The inputs that take a default naming another input, given no value: recorded (DerivedVar),
	// so a re-run changing that other expands the default again.
	in.derived = map[string]bool{}
	for _, i := range list {
		_, isGiven := given[i.Key]
		if _, ok := values[i.Key]; ok && !isGiven && answers[i.Key] == "" && refInDefault.MatchString(i.Default) {
			in.derived[i.Key] = true
		}
	}
	if len(missing) > 0 {
		if g := in.vmGives; in.givenNothing && g != nil {
			// On the VM the boot takes what the upgrade or the crossing staged, and nothing else.
			if up := in.vmGivesWith("--set KEY=VALUE"); up != "" {
				fix := up + " (or --set-file KEY=PATH, --answers FILE) gives each to the boot into the release"
				return nil, refuse(fix, "missing required input(s) the release adds, which %s did not give: %s: %s", g.run, strings.Join(missing, "; "), fix)
			}
			return nil, refuse("", "missing required input(s) the release adds, which %s did not give: %s: %s", g.run, strings.Join(missing, "; "), g.none)
		}
		if in.givenNothing {
			return nil, refuse("", "missing required input(s) the release adds, which this run is given none of: %s", strings.Join(missing, "; "))
		}
		return nil, refuse("give each with --set KEY=VALUE, --set-file KEY=PATH or --answers", "missing required input(s), set by --set KEY=VALUE, the environment or --answers: %s", strings.Join(missing, "; "))
	}
	for _, i := range list {
		if i.check == nil {
			continue
		}
		if err := i.check(values[i.Key]); err != nil {
			bad = append(bad, fmt.Sprintf("%s: %v", i.Key, err))
		}
	}
	if len(bad) > 0 {
		return nil, in.valueRefusal(bad)
	}
	return values, nil
}

// checkValue checks a value given for i: its own check, then the .env rule.
func (i input) checkValue(v string) error {
	if i.check == nil {
		return spec.CheckEnvValue(v)
	}
	return envAnd(i.check)(v)
}

// envAnd is check, then the .env rule.
func envAnd(check func(string) error) func(string) error {
	if check == nil {
		return nil
	}
	return func(v string) error {
		if err := check(v); err != nil {
			return err
		}
		return spec.CheckEnvValue(v)
	}
}

// resolve takes, in input order, each given value, else a non-empty answer, else the default
// expanded over the values before it; an advanced input only when given. The form shows what it returns for an unanswered field, so
// the default it displays is the one recorded.
func (in *Installer) resolve(list []input, given, answers map[string]string) (map[string]string, []string) {
	values := map[string]string{}
	for k, v := range in.recorded {
		values[k] = v
	}
	var missing []string
	for _, i := range list {
		v, ok := given[i.Key]
		if !ok && i.Advanced {
			continue // recorded only when given: the compose file's default otherwise
		}
		if !ok {
			v = answers[i.Key]
		}
		if !ok && v == "" {
			v = expandDefault(i.Default, func(k string) string { return values[k] })
		}
		if v == "" && i.Required {
			what := i.Prompt
			if i.File() {
				what += fmt.Sprintf(": a file, --set-file %s=PATH", i.Key)
			}
			missing = append(missing, fmt.Sprintf("%s (%s)", i.Key, what))
			continue
		}
		values[i.Key] = v
	}
	return values, missing
}

// expandDefault is an input's default with each ${KEY} it names replaced by get's value of KEY.
func expandDefault(def string, get func(string) string) string {
	return refInDefault.ReplaceAllStringFunc(def, func(m string) string {
		return get(refInDefault.FindStringSubmatch(m)[1])
	})
}

// namedChanged reports whether next records another value than env for an input def names
// (${KEY}).
func namedChanged(def string, env, next *EnvFile) bool {
	for _, m := range refInDefault.FindAllStringSubmatch(def, -1) {
		a, _ := env.Get(m[1])
		b, _ := next.Get(m[1])
		if a != b {
			return true
		}
	}
	return false
}

// imageRef is where an image is taken from: pinned by digest; offline, by the release's tag,
// because `docker load` on the classic image store keeps tags but not registry digests — an
// offline install runs the images the operator loaded. A preloaded image keeps the name the OS
// bundle loaded it under, the project's own prefix, whatever registry (a mirror) the install
// reads its updates from.
func (in *Installer) imageRef(prefix, key string) string {
	if in.O.Preloaded {
		return fmt.Sprintf("%s/%s-%s:%s", in.R.Spec.Registry.Prefix, in.R.Spec.Name, key, release.PreloadTag(in.R.Manifest.Artifacts.Images[key]))
	}
	if in.O.Offline {
		return fmt.Sprintf("%s/%s-%s:%s", prefix, in.R.Spec.Name, key, in.R.Manifest.Tag)
	}
	return in.R.ImageRef(prefix, key)
}

// stowageImageVars records the references of the release's own images a start runs: the front's,
// for a project with one, and the volume helper's, for a release that carries it. Recorded, they
// keep the first install's way of reaching images (by digest, or loaded by tag) on every run.
func (in *Installer) stowageImageVars(env *EnvFile, prefix string) {
	for _, o := range ownImages {
		env.Delete(o.envVar)
	}
	for _, o := range in.R.ownImages() {
		env.Set(o.envVar, in.imageRef(prefix, o.key))
	}
}

// ownImage is one of the release's own images a start runs, which no service of the compose file
// names: its key in the release manifest, the .env variable recording its reference, and whether
// a release runs it.
type ownImage struct {
	key, envVar string
	runs        func(r *Release) bool
}

// ownImages are every image of Stowage's own a start may run: the front, for a project with one
// (a release of one carries it), and the volume helper, for a release that carries it. The
// variables they record (stowageImageVars), the images a start pulls and checks (stackImages) and
// those the VM's OS preloads (allPreloaded) are all read from this list.
var ownImages = []ownImage{
	{front.Key, FrontImageVar, func(r *Release) bool { return r.Spec.HasFront() }},
	{chown.Key, ChownImageVar, func(r *Release) bool { return r.Manifest.Artifacts.Images[chown.Key] != "" }},
}

// ownImages are the images of Stowage's own (ownImages) the release runs.
func (r *Release) ownImages() []ownImage {
	var out []ownImage
	for _, o := range ownImages {
		if o.runs(r) {
			out = append(out, o)
		}
	}
	return out
}

// checkDocker requires the Docker engine (≥ MinDockerIPv6 with --ipv6) and Compose ≥ MinCompose.
func (in *Installer) checkDocker(ctx context.Context) error {
	server, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"version", "--format", "{{.Server.Version}}"}})
	if err != nil {
		return fmt.Errorf("the Docker engine is not reachable: %w", err)
	}
	if on := in.O.IPv6; on != nil && *on && !in.O.DryRun {
		if v, ok := parseVersion(string(server)); !ok || older(v, MinDockerIPv6) {
			return fmt.Errorf("--ipv6: the Docker engine %s is too old: %d.%d or later gives a network IPv6 (a unique local subnet of its own) and forwards its published ports over IPv6", strings.TrimSpace(string(server)), MinDockerIPv6[0], MinDockerIPv6[1])
		}
		// The engine must make an IPv6 network before anything is written for one: a host
		// without IPv6, or without ip6tables, cannot.
		probe := "stowage-ipv6-check-" + strings.ToLower(rand.Text()[:8])
		if _, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"network", "create", "--ipv6", "--label", "io.stowage.probe=true", probe}}); err != nil {
			return fmt.Errorf("--ipv6: the Docker engine cannot make an IPv6 network here: %w", err)
		}
		if _, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"network", "rm", probe}}); err != nil {
			in.O.logf("removing the network %s: %v", probe, err)
		}
	}
	out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"compose", "version", "--short"}})
	if err != nil {
		return fmt.Errorf("the Docker Compose plugin is required (docker compose, not docker-compose): %w", err)
	}
	v, ok := parseVersion(string(out))
	if !ok || older(v, MinCompose) {
		return fmt.Errorf("the Docker Compose plugin %s is too old: %d.%d or later is required", strings.TrimSpace(string(out)), MinCompose[0], MinCompose[1])
	}
	return nil
}

// image is one image the stack runs, and the IDs a loaded copy of the release's image may have.
type image struct {
	ref string
	// ids: the image digest and the linux/amd64 manifest digest (containerd store), the
	// linux/amd64 config digest (classic store).
	ids []string
}

// pinned reports whether the reference names its content by digest; otherwise it is a tag the
// operator loaded (an offline install), whose content is checked against ids.
func (im image) pinned() bool { return strings.Contains(im.ref, "@sha256:") }

// stackImages lists the images the recorded file names that the install runs (runImages).
func (in *Installer) stackImages(env *EnvFile) ([]image, error) {
	a := in.R.Manifest.Artifacts
	run, err := in.runImages(func(k string) string { v, _ := env.Get(k); return v })
	if err != nil {
		return nil, err
	}
	var out []image
	for _, k := range run {
		ref, _ := env.Get(ImageVar(k))
		out = append(out, image{ref, []string{a.Images[k], a.Manifests[k], a.Configs[k]}})
	}
	// Stowage's own images the file records (the front, the volume helper, which a start runs to
	// give new volumes their uid).
	for _, o := range ownImages {
		if ref, ok := env.Get(o.envVar); ok {
			out = append(out, image{ref, []string{a.Images[o.key], a.Manifests[o.key], a.Configs[o.key]}})
		}
	}
	// The backup runner, which no service runs: a Docker install's backups run it (the VM's OS
	// bundle preloads it).
	if a.Images[backup.Key] != "" && !in.O.Preloaded {
		prefix, _ := env.Get("STOWAGE_REGISTRY")
		out = append(out, image{in.imageRef(prefix, backup.Key), []string{a.Images[backup.Key], a.Manifests[backup.Key], a.Configs[backup.Key]}})
	}
	return out, nil
}

// goneImages are the release's images pinned by digest the install runs that the engine does not
// hold (an offline install's, recorded by tag, are never pulled: none); none when the install's
// images cannot be listed, which the pull that follows reports.
func (in *Installer) goneImages(ctx context.Context, env *EnvFile) []string {
	gone, _, _ := in.goneOf(ctx, env)
	return gone
}

// goneOf is goneImages with what each image it inspected answered, which fetchList takes so it
// inspects none of them again.
func (in *Installer) goneOf(ctx context.Context, env *EnvFile) ([]string, map[string]inspected, error) {
	var gone []string
	seen := map[string]inspected{}
	ims, err := in.stackImages(env)
	if err != nil {
		return nil, nil, err
	}
	for _, im := range ims {
		if !im.pinned() {
			continue
		}
		seen[im.ref] = in.inspectImage(ctx, im.ref)
		if seen[im.ref].err != nil {
			gone = append(gone, im.ref)
		}
	}
	return gone, seen, nil
}

// inspected is an image's ID as the engine answered, or why it did not.
type inspected struct {
	id  string
	err error
}

// inspectImage asks the engine for the image ref's ID.
func (in *Installer) inspectImage(ctx context.Context, ref string) inspected {
	out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"image", "inspect", "--format", "{{.Id}}", ref}})
	return inspected{strings.TrimSpace(string(out)), err}
}

// fetchImages makes every image the recorded file names present. One pinned by digest that is
// present is the right one, and only the missing ones are pulled. One recorded by tag (an offline
// install) is never pulled — a tag can move — and must be the release's own image: its ID is one
// the release manifest records. Which applies is decided by what was recorded at the first
// install, not by this run's flags.
func (in *Installer) fetchImages(ctx context.Context, env *EnvFile) error {
	ims, err := in.stackImages(env)
	if err != nil {
		return err
	}
	return in.fetchList(ctx, env, ims, nil)
}

// recordedImages are the images env records by digest (the front's, the volume helper's and each
// of the stack's): what a release whose spec this installer does not read runs, as its record
// tells it. None for a record by tag (an offline install's: loaded, never pulled).
func recordedImages(env *EnvFile) []image {
	var out []image
	for _, k := range env.Keys() {
		if v, _ := env.Get(k); (k == FrontImageVar || k == ChownImageVar || strings.HasPrefix(k, "STOWAGE_IMAGE_")) && strings.Contains(v, "@sha256:") {
			out = append(out, image{ref: v})
		}
	}
	return out
}

// fetchList is fetchImages of the images list, env recording the registry they come from; seen
// is what the engine answered already for some of them (goneOf), never asked again.
func (in *Installer) fetchList(ctx context.Context, env *EnvFile, list []image, seen map[string]inspected) error {
	var missing, unloaded, wrong []string
	for _, im := range list {
		got, ok := seen[im.ref]
		if !ok {
			got = in.inspectImage(ctx, im.ref)
		}
		id, err := got.id, got.err
		switch {
		case err != nil && im.pinned():
			missing = append(missing, im.ref)
		case err != nil:
			unloaded = append(unloaded, im.ref)
		case !im.pinned() && !slices.Contains(im.ids, id):
			wrong = append(wrong, fmt.Sprintf("%s is %s, not the release's image", im.ref, id))
		}
	}
	if len(wrong) > 0 {
		return fmt.Errorf("a loaded image is not the one this release ships:\n  %s", strings.Join(wrong, "\n  "))
	}
	if len(unloaded) > 0 && in.O.Preloaded {
		unit := preloadUnit(in.R.Spec.Name)
		failed := ""
		if in.preloadErr != nil {
			failed = fmt.Sprintf(" — it failed (%v) —", in.preloadErr)
		}
		return fmt.Errorf("these images are not loaded, which %s loads from the OS%s (`journalctl -u %s` tells why it did not):\n  %s", unit, failed, unit, strings.Join(unloaded, "\n  "))
	}
	if len(unloaded) > 0 {
		return fmt.Errorf("these images are not loaded (an offline install: docker load them first):\n  %s", strings.Join(unloaded, "\n  "))
	}
	if len(missing) == 0 {
		return nil
	}
	if in.O.Offline {
		return fmt.Errorf("--offline: these images are not loaded (docker load them first):\n  %s", strings.Join(missing, "\n  "))
	}
	prefix, _ := env.Get("STOWAGE_REGISTRY")
	if err := in.dockerCA(prefix); err != nil {
		return err
	}
	cfg, cleanup, err := in.pullConfig(prefix)
	if err != nil {
		return err
	}
	defer cleanup()
	for _, r := range missing {
		in.O.logf("pulling %s", r)
		log, stop := in.O.wait("pulling " + imageName(r))
		_, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"pull", "--quiet", r}, Env: cfg, Stream: log})
		stop()
		if err != nil {
			return fmt.Errorf("%w\nnothing was written; for an install without registry access, load the images and use --offline", err)
		}
	}
	return nil
}

// pullEnviron is the environment `compose up` and the provision hook's run take: the one
// fetchImages pulls with, so an image gone since it ran (pruned meanwhile) is pulled again with
// the pull account, not anonymously. An offline install pulls nothing.
func (in *Installer) pullEnviron(env *EnvFile) ([]string, func(), error) {
	if in.O.Offline {
		return in.O.environ(), func() {}, nil
	}
	prefix, _ := env.Get("STOWAGE_REGISTRY")
	cfg, cleanup, err := in.pullConfig(prefix)
	if err != nil {
		return nil, nil, err
	}
	if cfg == nil {
		return in.O.environ(), cleanup, nil
	}
	return cfg, cleanup, nil
}

// pullConfig returns the environment the pulls run with. When the reads of prefix take an account
// (pullAccount: the pull account's password from the environment, the install's login held, the
// account baked into the installer) that is a private Docker
// config holding the account — written by the
// installer, never by `docker login`, so nothing reaches the operator's own config or credential
// store, and removed afterwards — which keeps the operator's current context (its contexts are
// linked in), so the pulls reach the daemon `compose up` uses. Otherwise it is nil: the
// installer's own environment and the Docker client's own login.
func (in *Installer) pullConfig(prefix string) ([]string, func(), error) {
	none := func() {}
	user, token, err := in.pullAccount(prefix)
	if err != nil || token == "" {
		return nil, none, err
	}
	repo, err := name.NewRepository(prefix)
	if err != nil {
		return nil, none, err
	}
	own := in.O.getenv("DOCKER_CONFIG")
	if own == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, none, err
		}
		own = filepath.Join(home, ".docker")
	}
	extra := map[string]any{}
	if raw, err := os.ReadFile(filepath.Join(own, "config.json")); err == nil {
		var mine struct {
			CurrentContext string `json:"currentContext"`
		}
		if json.Unmarshal(raw, &mine) == nil && mine.CurrentContext != "" {
			extra["currentContext"] = mine.CurrentContext
		}
	}
	// Inside the install directory, not the system temporary one: a confined docker CLI (the
	// Ubuntu snap) has a private /tmp, and would pull without the account. A directory this run
	// creates is removed again if the install stops here.
	created := false
	if _, err := os.Stat(in.O.Dir); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(in.O.Dir, 0o755); err != nil {
			return nil, none, err
		}
		created = true
	}
	dir, err := os.MkdirTemp(in.O.Dir, ".stowage-pull-")
	if err != nil {
		return nil, none, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	if created {
		in.removeDir = true
	}
	if err := registry.WriteDockerConfig(dir, repo.Registry, &authn.AuthConfig{Username: user, Password: token}, extra); err != nil {
		cleanup()
		return nil, none, err
	}
	if _, err := os.Stat(filepath.Join(own, "contexts")); err == nil {
		if err := os.Symlink(filepath.Join(own, "contexts"), filepath.Join(dir, "contexts")); err != nil {
			cleanup()
			return nil, none, err
		}
	}
	var env []string
	for _, kv := range in.O.environ() {
		if !strings.HasPrefix(kv, "DOCKER_CONFIG=") {
			env = append(env, kv)
		}
	}
	return append(env, "DOCKER_CONFIG="+dir), cleanup, nil
}

// pullAccount is the account the install reads the registry at prefix with. On the release's own
// registry: the password TOKEN_ENV gives this run, else the login the install holds for its host
// (heldLogin), else the account baked into the installer. On a mirror: the login held for its
// host (loginFor), never the pull account. The token is empty for public images, a mirror the
// operator logs in to (no login held for it) or a password nothing gives.
func (in *Installer) pullAccount(prefix string) (user, token string, err error) {
	if prefix != in.R.Spec.Registry.Prefix {
		return in.loginFor(prefix)
	}
	p := in.R.Spec.Registry.Pull
	var c providers.TokenConfig
	if p.Name == "token" {
		if c, err = providers.Token(p); err != nil {
			return "", "", fmt.Errorf("registry.pull: %w", err)
		}
		if token := in.O.getenv(c.TokenEnv); token != "" {
			return c.User, token, nil
		}
	}
	if user, token, err := in.loginFor(prefix); err != nil || token != "" {
		return user, token, err
	}
	if p.Name != "token" {
		return "", "", nil
	}
	user = c.User
	if in.R.Pull != nil {
		user, token = in.R.Pull.User, in.R.Pull.Password
	}
	if token == "" {
		in.O.logf("%s is not set: reading the registry with the Docker client's own login", c.TokenEnv)
	}
	return user, token, nil
}

// projectName names an install's compose project after its directory: two installs in two
// directories with the same name stay two projects.
func projectName(name, dir string) string {
	base := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '-'
	}, filepath.Base(dir))
	base = strings.Trim(base, "-")
	if len(base) > 32 {
		base = strings.TrimRight(base[:32], "-")
	}
	return fmt.Sprintf("%s-%s-%08x", name, base, crc32.ChecksumIEEE([]byte(dir)))
}

// loopbackAddr returns the loopback address ports bind to (compose's port syntax takes an IP,
// an IPv6 one bare): 127.0.0.1 by default and for "localhost", 127.x.x.x or ::1. Any other address
// would serve sign-in over plain HTTP to the network.
func loopbackAddr(a string) (string, error) {
	if a == "" || a == "localhost" {
		return "127.0.0.1", nil
	}
	ip, err := netip.ParseAddr(a)
	if err != nil || ip.Zone() != "" || !ip.Unmap().IsLoopback() {
		return "", fmt.Errorf("address %s is not a loopback address (127.x.x.x, ::1): without TLS, the stack would serve sign-in over plain HTTP to the network", a)
	}
	if peerNet.Contains(ip.Unmap()) {
		return "", fmt.Errorf("address %s is in %s, the addresses the services on the host's network reach their dependencies at: choose another", a, peerNet)
	}
	return ip.Unmap().String(), nil
}

func urlHost(a string) string {
	if a == "127.0.0.1" {
		return "localhost"
	}
	return bracketIPv6(a)
}

// bracketIPv6 returns an IPv6 address in brackets, as a URL, scp or a host:port writes it, and any
// other host as given.
func bracketIPv6(h string) string {
	if a, err := netip.ParseAddr(h); err == nil && a.Is6() {
		return "[" + h + "]"
	}
	return h
}

// unbracket returns an address written in brackets ([::1]) without them, and any other host as
// given.
func unbracket(h string) string {
	if inner, ok := strings.CutPrefix(h, "["); ok {
		if inner, ok := strings.CutSuffix(inner, "]"); ok {
			return inner
		}
	}
	return h
}

const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// generate makes a secret with one of providers.SecretGenerators.
func generate(r io.Reader, gen string) (string, error) {
	bytesOf := func(n int) ([]byte, error) {
		b := make([]byte, n)
		_, err := io.ReadFull(r, b)
		return b, err
	}
	pass := func(n int) (string, error) {
		var s strings.Builder
		for range n {
			i, err := rand.Int(r, big.NewInt(int64(len(alnum))))
			if err != nil {
				return "", err
			}
			s.WriteByte(alnum[i.Int64()])
		}
		return s.String(), nil
	}
	switch gen {
	case "hex32", "hex16":
		b, err := bytesOf(map[string]int{"hex32": 32, "hex16": 16}[gen])
		return hex.EncodeToString(b), err
	case "b64-32":
		b, err := bytesOf(32)
		return base64.RawURLEncoding.EncodeToString(b), err
	case "pass18":
		return pass(18)
	case "pass32":
		return pass(32)
	}
	return "", fmt.Errorf("unknown generator %q", gen)
}

func (o *Options) rand() io.Reader {
	if o.Rand != nil {
		return o.Rand
	}
	return rand.Reader
}

// inputEnv is an input's value in the environment; none for a VM created from afar, which the
// operator's environment says nothing about.
func (in *Installer) inputEnv(k string) string {
	if v := in.restoredSecret(k); v != "" {
		return v
	}
	if in.remote {
		return ""
	}
	// A file input is a file given by name: never a variable that happens to be exported.
	if i, ok := in.R.Spec.Input(k); ok && i.File() {
		return ""
	}
	return in.O.getenv(k)
}

func (o *Options) getenv(k string) string {
	if o.Getenv == nil {
		return os.Getenv(k)
	}
	return o.Getenv(k)
}

// sourceAddr is the address this machine reaches dst from: the route's, read by a UDP socket's
// connect, which sends nothing.
func (o *Options) sourceAddr(dst netip.Addr) (netip.Addr, error) {
	if o.SourceAddr != nil {
		return o.SourceAddr(dst)
	}
	c, err := net.Dial("udp", netip.AddrPortFrom(dst, 22).String())
	if err != nil {
		return netip.Addr{}, err
	}
	defer c.Close()
	ap, err := netip.ParseAddrPort(c.LocalAddr().String())
	return ap.Addr(), err
}

// lookupIP resolves host to its addresses.
func (o *Options) lookupIP(host string) ([]netip.Addr, error) {
	if o.LookupIP != nil {
		return o.LookupIP(host)
	}
	return net.DefaultResolver.LookupNetIP(context.Background(), "ip", host)
}

// publicAddrURL answers, in plain text, the address its client comes from.
const publicAddrURL = "https://checkip.amazonaws.com"

// publicAddr is this machine's public address: the one publicAddrURL saw it come from.
func (o *Options) publicAddr(ctx context.Context) (netip.Addr, error) {
	if o.PublicAddr != nil {
		return o.PublicAddr(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, publicAddrURL, nil)
	if err != nil {
		return netip.Addr{}, err
	}
	// Straight, never through a proxy: the address asked for is the one this machine's SSH leaves from.
	resp, err := (&http.Client{Transport: &http.Transport{Proxy: nil}}).Do(req)
	if err != nil {
		return netip.Addr{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return netip.Addr{}, fmt.Errorf("%s: %s", publicAddrURL, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return netip.Addr{}, err
	}
	a, err := netip.ParseAddr(strings.TrimSpace(string(b)))
	a = a.Unmap()
	if err != nil || !a.IsGlobalUnicast() || a.IsPrivate() {
		return netip.Addr{}, fmt.Errorf("%s answered %q, not a public address", publicAddrURL, b)
	}
	return a, nil
}

func (o *Options) environ() []string {
	if o.Environ == nil {
		return os.Environ()
	}
	return o.Environ
}

func (o *Options) portFree(host string, port int) bool {
	if o.PortFree != nil {
		return o.PortFree(host, port)
	}
	return portFree(host, port)
}

// hostAddrs are the host's addresses (HostAddrs in tests).
func (o *Options) hostAddrs() []string {
	if o.HostAddrs != nil {
		return o.HostAddrs()
	}
	return hostAddrs()
}

// portHolders are the addresses a socket of the host holds protocol's port on (PortHolders in
// tests).
func (o *Options) portHolders(protocol string, port int) []string {
	if o.PortHolders != nil {
		return o.PortHolders(protocol, port)
	}
	return portHolders("/proc/net", protocol, port)
}

// host is the tool running host programs (Host in tests).
func (o *Options) host() Tool {
	if o.Host != nil {
		return o.Host
	}
	return HostTool{}
}

// flushConntrack flushes the host's connection-tracking table (FlushConntrack in tests).
func (o *Options) flushConntrack() error {
	if o.FlushConntrack != nil {
		return o.FlushConntrack()
	}
	return flushConntrack()
}

// euid is the run's effective user (Euid in tests).
func (o *Options) euid() int {
	if o.Euid != nil {
		return o.Euid()
	}
	return os.Geteuid()
}

// networkdDir is where a Docker host's networkd files are written (NetworkdDir in tests).
func (o *Options) networkdDir() string { return cmp.Or(o.NetworkdDir, networkdDir) }

// gatewayRun is where a Docker install's forwarding record is kept (GatewayRun in tests): /run.
func (o *Options) gatewayRun() string { return cmp.Or(o.GatewayRun, "/run") }

// systemd is where a Docker install's units are written.
func (o *Options) systemd() string { return cmp.Or(o.Systemd, systemdDir) }

func (o *Options) udpPortFree(host string, port int) bool {
	if o.UDPPortFree != nil {
		return o.UDPPortFree(host, port)
	}
	return udpPortFree(host, port)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
