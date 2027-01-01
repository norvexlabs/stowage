// Package spec parses stowage.yaml, the one file a project writes to declare what Stowage packages.
package spec

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/backup"
	"github.com/norvexlabs/stowage/internal/chown"
	"github.com/norvexlabs/stowage/internal/front"
)

// APIVersion is the only spec format this build reads.
const APIVersion = "stowage/v1"

// Spec mirrors stowage.yaml. Unknown keys are refused, so a typo is an error rather than a silent
// default.
type Spec struct {
	APIVersion string `yaml:"apiVersion"`
	Name       string `yaml:"name"`
	// ShortName names the installer, <ShortName>-stow; empty is Name.
	ShortName string             `yaml:"short_name"`
	Stowage   StowageReq         `yaml:"stowage"`
	Version   VersionSpec        `yaml:"version"`
	Changelog Provider           `yaml:"changelog"`
	Channels  map[string]Channel `yaml:"channels"`
	Registry  Registry           `yaml:"registry"`
	Signing   Signing            `yaml:"signing"`
	// Audit is the gate a signing release passes before a channel points at it: its SBOMs scanned,
	// a finding the policy refuses stopping the ship. The publisher's alone (RuntimeView drops it).
	Audit *Audit `yaml:"audit"`
	// Lint is what `lint` takes from the project beyond its checks: the warnings it weighed and
	// accepted. The publisher's alone (RuntimeView drops it).
	Lint   *Lint            `yaml:"lint"`
	Images map[string]Image `yaml:"images"`
	Stack  Stack            `yaml:"stack"`
	// Services are what the project asks for its compose services beyond their compose file, by
	// service.
	Services     map[string]Service `yaml:"services"`
	Front        Front              `yaml:"front"`
	L4           L4                 `yaml:"l4"`
	Health       Provider           `yaml:"health"`
	Database     *Database          `yaml:"database"`
	Data         Data               `yaml:"data"`
	Secrets      []Secret           `yaml:"secrets"`
	SafeDefaults map[string]string  `yaml:"safe_defaults"`
	Inputs       []Input            `yaml:"inputs"`
	Hooks        Hooks              `yaml:"hooks"`
	Backup       *Provider          `yaml:"backup"`
	Shapes       Shapes             `yaml:"shapes"`
	// Host is what the stack asks of the machine it runs on: kernel modules and packages.
	Host *Host `yaml:"host"`
	// Tune is how the hosts of the docker and kairos shapes are tuned for the stack's network.
	Tune *Tune `yaml:"tune"`
	// Extensions are the apps, published on the same registry prefix, whose endpoint an input
	// of this project takes.
	Extensions []Extension `yaml:"extensions"`
	// Endpoint names the route that is this project's endpoint when another project uses it as
	// an extension: its installer prints the route's URL after an install.
	Endpoint string `yaml:"endpoint"`
	// Handoffs are what this project issues to another install, sealed in a kit (`kit create`).
	Handoffs []Handoff `yaml:"handoffs"`
	// OpenTofu is the project's OpenTofu package: the root modules that deploy it, published with
	// the release. The publisher's alone (RuntimeView drops it).
	OpenTofu *OpenTofu `yaml:"opentofu"`
}

// OpenTofu is a directory of OpenTofu root modules, one per directory directly under Dir (child
// modules under Dir/modules), and the module packages vendored beside them: Modules maps a name,
// vendored at modules/<name>, to its OCI module package by digest (<host>/<repo>@sha256:…).
type OpenTofu struct {
	Dir     string            `yaml:"dir"`
	Modules map[string]string `yaml:"modules"`
}

// Handoff is a kit this project issues. Run is a one-shot container whose stdout carries the hook's
// KEY=VALUE lines: each key Gives lists, by the target's input names, or KIT_TLS_* for the target's
// front. Lint checks this side alone: it cannot see the target's spec.
type Handoff struct {
	Name string `yaml:"name"`
	// For is the project the kit is for; only its install takes it.
	For string `yaml:"for"`
	// Instance, when set, is the question naming the instance a kit is for; else --name, else the
	// handoff's name.
	Instance string       `yaml:"instance"`
	Ask      []HandoffAsk `yaml:"ask"`
	Run      HandoffStep  `yaml:"run"`
	Gives    []string     `yaml:"gives"`
	// Check proves a kit taken, by its exit status: 0 proven, 2 unknown, any other not proven.
	Check *HandoffStep `yaml:"check"`
}

// HandoffAsk is a question `kit create` asks, whose answer the run receives under Key.
type HandoffAsk struct {
	Key    string `yaml:"key"`
	Prompt string `yaml:"prompt"`
	Secret bool   `yaml:"secret"`
}

// HandoffStep is a one-shot container: an images key, its command, and the recorded keys it receives.
type HandoffStep struct {
	Image string   `yaml:"image"`
	Cmd   []string `yaml:"cmd"`
	Env   []string `yaml:"env"`
}

// The keys of a handoff's gives that are the target's front's TLS material, PEM as stowage-file:<base64>.
const (
	KitTLSCert     = "KIT_TLS_CERT"
	KitTLSKey      = "KIT_TLS_KEY"
	KitTLSCA       = "KIT_TLS_CA"
	KitTLSClientCA = "KIT_TLS_CLIENT_CA"
)

// Handoff finds a handoff by its name; nil when there is none.
func (s *Spec) Handoff(name string) *Handoff {
	for i := range s.Handoffs {
		if s.Handoffs[i].Name == name {
			return &s.Handoffs[i]
		}
	}
	return nil
}

// Asks reports whether h asks key.
func (h *Handoff) Asks(key string) bool {
	return slices.ContainsFunc(h.Ask, func(a HandoffAsk) bool { return a.Key == key })
}

// Extension is an app another project's install can point this one at: its installer is
// <prefix>/<Name>-installer, Input the optional input holding its endpoint (empty: off), KeyInput
// an optional secret input holding its credential.
type Extension struct {
	Name     string `yaml:"name"`
	Input    string `yaml:"input"`
	Prompt   string `yaml:"prompt"`
	KeyInput string `yaml:"key_input"`
}

type StowageReq struct {
	Requires string `yaml:"requires"`
}

// Audit is a release's vulnerability gate: FailOn is the lowest severity that stops a ship
// (negligible, low, medium, high, critical); FixableOnly (true when left out) counts only the
// findings a published version fixes; Allow is a file of the project's (sbom.ParseAllowances)
// accepting findings for a while.
type Audit struct {
	FailOn      string `yaml:"fail_on" json:"fail_on"`
	FixableOnly *bool  `yaml:"fixable_only" json:"fixable_only,omitempty"`
	Allow       string `yaml:"allow" json:"allow,omitempty"`
}

// Lint holds Accept, a file of the project's (lint.ParseAcceptances) accepting lint warnings for a
// while, each with its reason.
type Lint struct {
	Accept string `yaml:"accept" json:"accept,omitempty"`
}

// Fixable reports whether only fixable findings count (the default).
func (a *Audit) Fixable() bool { return a.FixableOnly == nil || *a.FixableOnly }

type VersionSpec struct {
	Source Provider `yaml:"source"`
	Scheme Provider `yaml:"scheme"`
}

type Channel struct {
	Tag     string `yaml:"tag"`
	Mutable bool   `yaml:"mutable"`
	Latest  bool   `yaml:"latest"`
}

type Registry struct {
	Prefix string   `yaml:"prefix"`
	Pull   Provider `yaml:"pull"`
	Push   Provider `yaml:"push"`
	// Delete is how the publisher deletes a manifest (an older disk set, a pruned release's):
	// oci, the distribution API (the default), or github, GitHub's packages API.
	Delete Provider `yaml:"delete"`
}

// Image is either built (Context + Dockerfile) or a pinned upstream reference (Ref).
type Image struct {
	Context    string            `yaml:"context"`
	Dockerfile string            `yaml:"dockerfile"`
	Target     string            `yaml:"target"`
	Args       map[string]string `yaml:"args"`
	// AddHosts are the names the build's steps resolve to fixed addresses, by name, each to every
	// address of its list in order (BuildKit's /etc/hosts is read-only to a step).
	AddHosts map[string][]string `yaml:"add_hosts"`
	// Network is the build steps' network: default (BuildKit's own), host or none.
	Network string `yaml:"network"`
	// Contexts are named build contexts, by name, each a directory relative to the project root
	// (`--build-context <name>=<dir>`): a source a stage reads (`COPY --from=<name>`, or a stage of
	// that name it replaces) that the main context does not hold. Each is sent less its own
	// `.dockerignore`, and enters the inputs digest so.
	Contexts map[string]string `yaml:"contexts"`
	Inputs   []string          `yaml:"inputs"`
	// Untracked are files the build reads that git does not record (a binary made elsewhere),
	// each a path of the project inside the build's context or a named one: each enters the
	// inputs digest by its SHA-256, a ship says each, and a hook ship copies each from the
	// working tree at commit time into its checkout.
	Untracked []Untracked `yaml:"untracked"`
	Ref       string      `yaml:"ref"`
}

// Untracked is a file of images.<key>.untracked: Path, relative to the project; Required refuses
// a ship while it is absent (an absent one is built without, said).
type Untracked struct {
	Path     string `yaml:"path"`
	Required bool   `yaml:"required"`
}

// UntrackedFile resolves an images.<key>.untracked path: cleaned, and its absolute path. Refused:
// a path leaving the project, one with a symbolic link at any component (a copy or a digest would
// read another file than the build), and one naming anything but a regular file. ok is false when
// it does not exist.
func UntrackedFile(root, rel string) (clean, abs string, ok bool, err error) {
	if err := InsideRoot(rel); err != nil {
		return "", "", false, fmt.Errorf("%q %w", rel, err)
	}
	clean = path.Clean(filepath.ToSlash(rel))
	abs = Path(root, clean)
	cur := root
	parts := strings.Split(clean, "/")
	for i, c := range parts {
		cur = filepath.Join(cur, c)
		fi, err := os.Lstat(cur)
		switch {
		case errors.Is(err, os.ErrNotExist):
			return clean, abs, false, nil
		case err != nil:
			return "", "", false, fmt.Errorf("%s cannot be read: %v", clean, errors.Unwrap(err))
		case fi.Mode()&os.ModeSymlink != 0:
			return "", "", false, fmt.Errorf("%s: %s is a symbolic link: name the file itself", clean, strings.Join(parts[:i+1], "/"))
		case i == len(parts)-1 && !fi.Mode().IsRegular():
			return "", "", false, fmt.Errorf("%s is not a file", clean)
		}
	}
	return clean, abs, true, nil
}

// BuildNetworks are the networks an image's build steps may run on (images.<key>.network).
var BuildNetworks = []string{"default", "host", "none"}

// ReservedImageKeys are the image keys whose repository <prefix>/<name>-<key> Stowage publishes
// its own artifacts to (release manifests, sequence records, OS bundle, disks, installer, OpenTofu
// package, front, the VM's backup runner, the volume helper).
var ReservedImageKeys = []string{"release", "release-seq", "os", "disk", "installer", "opentofu", front.Key, backup.Key, chown.Key, "audit" /* sbom.Key */}

// Built reports whether Stowage builds this image (as opposed to pulling a pinned reference).
func (i Image) Built() bool { return i.Ref == "" }

type Stack struct {
	Compose string `yaml:"compose"`
}

// Service is what the project asks for one compose service beyond its compose file
// (services.<name>): what Stowage gives it from the host it runs on.
type Service struct {
	// Memory is its share of the host's RAM (Docker and the VM): the percent of it its memory
	// limit is, capped at the share's maximum, never below the limit its compose file sets.
	Memory *Share `yaml:"memory"`
	// CPUs are the whole cores it runs on alone, a count or a share of the host's, which the
	// install picks from the host's at each start.
	CPUs Cores `yaml:"cpus"`
	// IRQ is where the host's NICs' interrupts and receive steering go: off its cores (off, the
	// default) or on them too (on).
	IRQ string `yaml:"irq"`
	// Nftables is its nftables table, a file of the project holding one `table inet <service>`,
	// or one such file by each value of the input picking it.
	Nftables NftTable `yaml:"nftables"`
	// Sets fill its table's named sets from inputs, by set: each start writes the input's
	// elements into the set (emptied first), on every shape its table loads on.
	Sets map[string]string `yaml:"sets"`
	// Feeds are the services whose tables' sets it feeds (through the VM's app socket): a start
	// that loads one of those tables, which empties its sets, recreates it too.
	Feeds []string `yaml:"feeds"`
	// FlushConntrack flushes the host's connection-tracking table after a start loads its table
	// anew (its first load, another file, changed rules, a table absent; never for its sets
	// alone), so the connections an earlier table admitted meet the new one's rules.
	FlushConntrack bool `yaml:"flush_conntrack"`
	// Transparent are the host.interfaces roles its table steers traffic crossing the host to its
	// own sockets on (TPROXY): the VM's input chain accepts there what the kernel hands a
	// transparent socket.
	Transparent []string `yaml:"transparent"`
	// HostNetwork runs it on the host's network (Docker and the VM), as the VM runs an L4 route's
	// service: the stack reaches it by name at the host's gateway.
	HostNetwork bool `yaml:"host_network"`
	// Interface is the host.interfaces NIC it has an address of its own on, an ipvlan network
	// beside the stack's bridge, the address from AddressInput.
	Interface    string `yaml:"interface"`
	AddressInput string `yaml:"address_input"`
	// Update is how a start replaces its container: stop-first (the default), or start-first, the
	// new container healthy beside the old before the old one stops.
	Update string `yaml:"update"`
	// UpdateSocket is a directory, in the container, both containers of a start-first overlap
	// mount: where the old one hands its listening sockets to the new.
	UpdateSocket string `yaml:"update_socket"`
	// UpdateSignal is the signal a start-first overlap sends the old container once the new one
	// runs, before it waits for the new one's health: for a handoff the old process starts when
	// told to go.
	UpdateSignal string `yaml:"update_signal"`
	// UpdateReady is a file name the new container of an overlap writes in UpdateSocket once it
	// is ready to take the old one's sockets: the overlap sends UpdateSignal only then.
	UpdateReady string `yaml:"update_ready"`
	// UpdateDeclineStatus is the exit status by which the new container of an overlap declines
	// it: the start removes it and replaces the service stop-first. Nil: none declines.
	UpdateDeclineStatus *int `yaml:"update_decline_status"`
	// FrontHosts is what a service on the host's network reaches the front's domains at: the
	// loopback (FrontHostsLoopback, the default), Docker's host-gateway address, or what DNS answers.
	FrontHosts string `yaml:"front_hosts"`
	// Image is the image an input chooses for the service, among keys of images:, and whether
	// that choice asks for an NVIDIA GPU: an install runs and pulls the chosen one alone.
	Image *ImageChoice `yaml:"image"`
}

// The values of services.<name>.front_hosts.
const (
	FrontHostsLoopback = "loopback"
	FrontHostsGateway  = "host-gateway"
	FrontHostsNone     = "none"
)

// UpdateSignals are the signals services.<name>.update_signal may name: those a process can
// catch, Docker's names for them.
var UpdateSignals = []string{"SIGHUP", "SIGINT", "SIGQUIT", "SIGTERM", "SIGUSR1", "SIGUSR2", "SIGWINCH"}

// MaxDeclineStatus is the highest exit status services.<name>.update_decline_status may name: 125
// and above are the engine's (125), the shell's (126, 127) and a signal's (128 and up).
const MaxDeclineStatus = 124

// The orders of services.<name>.update.
const (
	UpdateStopFirst  = "stop-first"
	UpdateStartFirst = "start-first"
)

// The postures of services.<name>.irq.
const (
	IRQOff = "off"
	IRQOn  = "on"
)

// MemoryShares are the services' shares of the host's RAM, by service: none for one without.
func (s *Spec) MemoryShares() map[string]Share {
	out := map[string]Share{}
	for name, svc := range s.Services {
		if svc.Memory != nil {
			out[name] = *svc.Memory
		}
	}
	return out
}

// Tune names the tuning profile the stack's hosts take: "default" (Docker's path as fast as the
// host's network) or "network" (a host serving a heavy network load). Absent is "default".
type Tune struct {
	Profile string `yaml:"profile"`
}

// TuneProfile is the release's tuning profile's name: tune.profile, "default" when absent.
func (s *Spec) TuneProfile() string {
	if s.Tune == nil || s.Tune.Profile == "" {
		return "default"
	}
	return s.Tune.Profile
}

// MaxMemoryShares is the total of the shares: the rest of the RAM is the OS's, the engine's and
// Stowage's own.
const MaxMemoryShares = 90

// MinMemLimit is the least limit a share gives, and the least maximum it takes: a share of a small
// host must still start its service.
const MinMemLimit Bytes = 64 << 20

type Front struct {
	TLSModes      []string       `yaml:"tls_modes"`
	Routes        []Route        `yaml:"routes"`
	Portal        string         `yaml:"portal"`
	LoopbackPorts map[string]int `yaml:"loopback_ports"`
	// LoopbackEnv relaxes safe defaults in loopback mode (plain HTTP on this machine), e.g. a
	// secure-cookie flag; every key is a safe_defaults key.
	LoopbackEnv map[string]string `yaml:"loopback_env"`
	// PublishCA copies the CA the front's certificates chain to into a project volume.
	PublishCA *PublishCA `yaml:"publish_ca"`
	// HTTPPort and HTTPSPort are the host ports a TLS front publishes unless the install gives
	// others; 0 is 80 and 443.
	HTTPPort  int `yaml:"http_port"`
	HTTPSPort int `yaml:"https_port"`
	// Interfaces are the host.interfaces roles the front serves on, as an L4 route's are: the VM's
	// firewall, and a Docker host's once consented, hold its ports to them alone; none, every
	// interface.
	Interfaces []string `yaml:"interfaces"`
	// HSTSSubdomains is whether the front's HSTS header covers the names under each route's
	// (includeSubDomains); nil is true.
	HSTSSubdomains *bool `yaml:"hsts_subdomains"`
}

// HSTSIncludesSubdomains is whether the front's HSTS header carries includeSubDomains.
func (f Front) HSTSIncludesSubdomains() bool { return f.HSTSSubdomains == nil || *f.HSTSSubdomains }

// L4 is the stack's layer-4 routes: host ports published to a service as they are, TCP or UDP,
// beside the front and never through it.
type L4 struct {
	Routes []L4Route `yaml:"routes"`
}

// L4Route publishes the host port Port, over Protocol, to Upstream (service:port).
// AddressInput names the input holding the host name or address clients dial, which the stack
// reads as the route's endpoint (L4Var). AllowInput names the input holding the source addresses
// (CIDRs) the VM's firewall lets reach the port: empty refuses every one. BindInput names the
// advanced input holding the host address the port is published on: empty is every address.
type L4Route struct {
	Name         string `yaml:"name"`
	Protocol     string `yaml:"protocol"`
	Port         int    `yaml:"port"`
	Upstream     string `yaml:"upstream"`
	AddressInput string `yaml:"address_input"`
	AllowInput   string `yaml:"allow_input"`
	BindInput    string `yaml:"bind_input"`
	// Interfaces are the host.interfaces roles the route listens on, which the VM's firewall opens
	// its port on alone (one rule, iifname { … }); none, every interface.
	Interfaces []string `yaml:"interfaces"`
	// TLS, when set, has the front terminate TLS on the route's port (a TCP route's alone), with
	// the certificate its TLS mode gives the domain, and forward the plaintext stream to Upstream.
	TLS *L4TLS `yaml:"tls"`
}

// L4TLS is an L4 route's TLS termination by the front: DomainInput names the input holding the
// domain its certificate covers, which the install asks as a front route's; ClientAuth requires
// a client certificate the install's client CA issued, as a front route's client_auth does.
type L4TLS struct {
	DomainInput string `yaml:"domain_input"`
	ClientAuth  bool   `yaml:"client_auth"`
	// ALPN are the protocols the upstream speaks, which the front selects when a client offers
	// one (refusing a client offering only others, but one offering http/1.1 to a list holding
	// h2, which Go lets through with none); none, the front selects no protocol.
	ALPN []string `yaml:"alpn"`
}

// NoALPNMark is the protocol the front's configuration names for "no ALPN protocol", which no
// route may declare.
const NoALPNMark = "stowage-no-alpn"

// Terminated reports whether the front terminates TLS on r: its port is the front's, its upstream
// reached by the front.
func (r L4Route) Terminated() bool { return r.TLS != nil }

// FrontL4Port is the port the front's container listens on for the L4 route of index i among the
// spec's, when it terminates its TLS: a range of its own, apart from 80, 443 and the loopback
// routes', whatever host port publishes it.
func FrontL4Port(i int) int { return 20000 + i }

// FrontL4Inside reports whether the front listens in its container, in a TLS mode, on the port the
// clients of the L4 route i of l4 dial, beside the route's own (FrontL4Port): not on one it holds
// there already (80, 443, the public HTTPS port its sites answer on, another route's own).
func FrontL4Inside(l4 []L4Route, i int, public string) bool {
	p := l4[i].Port
	if p == 80 || p == 443 || strconv.Itoa(p) == public {
		return false
	}
	for j, r := range l4 {
		if r.Terminated() && p == FrontL4Port(j) {
			return false
		}
	}
	return true
}

// PublicHTTPSPort is the HTTPS port the front's clients reach in a TLS mode, its host port being
// hostPort: that port, but with acme 443, which a moved host port sits behind a forward of —
// unless an L4 route holds TCP 443 (L4HoldsHTTPS): the front's is then its host port.
func PublicHTTPSPort(l4 []L4Route, mode, hostPort string) string {
	if mode == "acme" && !L4HoldsHTTPS(l4) {
		return "443"
	}
	return hostPort
}

// L4HoldsHTTPS reports whether an L4 route holds the host's TCP port 443, where a certificate
// authority's TLS-ALPN challenge then reaches that route's service, never the front.
func L4HoldsHTTPS(l4 []L4Route) bool {
	return slices.ContainsFunc(l4, func(r L4Route) bool { return r.Protocol == "tcp" && r.Port == 443 })
}

// FrontNames are the domains that name the front on the stack's network in a TLS mode, sorted, each
// once, get giving an input's value and public the HTTPS port clients reach: its routes', and those
// of the L4 routes it terminates TLS on that it answers at the ports their clients dial
// (FrontL4Inside). An L4 domain with a port it does not answer inside is left to the name's own
// address, which has it: a route's the front cannot listen on, or one passed through to its
// service, whose clients are given the domain as its address.
func FrontNames(f Front, l4 []L4Route, public string, get func(string) string) []string {
	var names []string
	for _, r := range f.Routes {
		if d := get(r.DomainInput); d != "" && !slices.Contains(names, d) {
			names = append(names, d)
		}
	}
	elsewhere := map[string]bool{}
	for i, r := range l4 {
		switch {
		case !r.Terminated():
			elsewhere[get(r.AddressInput)] = true
		case !FrontL4Inside(l4, i, public):
			elsewhere[get(r.TLS.DomainInput)] = true
		}
	}
	for _, r := range l4 {
		if !r.Terminated() {
			continue
		}
		if d := get(r.TLS.DomainInput); d != "" && !elsewhere[d] && !slices.Contains(names, d) {
			names = append(names, d)
		}
	}
	slices.Sort(names)
	return names
}

// RouteDomain is a route served on a domain and the input holding it.
type RouteDomain struct{ Route, Input string }

// RouteDomains are the routes the front serves on a domain, each with its domain input, in the
// spec's order: the front's routes, then the L4 routes it terminates TLS on. Whatever reads,
// asks, checks or hands on a route's domain reads this list.
func (s *Spec) RouteDomains() []RouteDomain {
	var out []RouteDomain
	for _, r := range s.Front.Routes {
		out = append(out, RouteDomain{r.Name, r.DomainInput})
	}
	for _, r := range s.L4.Routes {
		if r.Terminated() {
			out = append(out, RouteDomain{r.Name, r.TLS.DomainInput})
		}
	}
	return out
}

// DomainGroups are the domain inputs, in the order of their first route, and the routes each one
// serves (RouteDomains): what asks a domain and what refuses one name the same routes.
func (s *Spec) DomainGroups() (keys []string, routes map[string][]string) {
	routes = map[string][]string{}
	for _, d := range s.RouteDomains() {
		if routes[d.Input] == nil {
			keys = append(keys, d.Input)
		}
		routes[d.Input] = append(routes[d.Input], d.Route)
	}
	return keys, routes
}

// IsDomainInput reports whether key holds a route's domain (RouteDomains).
func (s *Spec) IsDomainInput(key string) bool {
	return slices.ContainsFunc(s.RouteDomains(), func(d RouteDomain) bool { return d.Input == key })
}

// L4Var is the variable carrying an L4 route's endpoint, <address>:<port>.
func L4Var(route string) string {
	return "STOWAGE_L4_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(route))
}

// PublishCA names the project volume the front copies its CA into, as ca.crt: the local CA's
// root in the internal mode, the one given with --ca in byo; none in the other modes.
type PublishCA struct {
	Volume string `yaml:"volume"`
}

// CheckEnvValue refuses a value an install's .env cannot hold literally: it is written
// single-quoted, which compose reads without expansion, so a quote, a line break, a NUL or a
// trailing backslash (read as escaping the closing quote) would change it.
func CheckEnvValue(v string) error {
	if len(v) > MaxEnvValue {
		return fmt.Errorf("a value is at most %d bytes", MaxEnvValue)
	}
	if strings.ContainsAny(v, "'\n\r\x00") {
		return errors.New("a value cannot hold a single quote or a line break")
	}
	if strings.HasSuffix(v, "\\") {
		return errors.New("a value cannot end with a backslash")
	}
	return nil
}

// MaxEnvValue bounds a recorded value: a process's environment takes no longer one (Linux's
// MAX_ARG_STRLEN is 128 KiB for the whole KEY=value string).
const MaxEnvValue = 64 << 10

// URLVar is the variable carrying a route's public URL: https://<domain>[:<port>][<path>] behind
// TLS, http://<address>:<port>[<path>] in loopback mode.
func URLVar(route string) string {
	return "STOWAGE_URL_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(route))
}

type Route struct {
	Name        string `yaml:"name"`
	DomainInput string `yaml:"domain_input"`
	// Path is the prefix the route serves on its domain (/idp: /idp and what is under it), kept in
	// the request the upstream gets; empty, every path another route of the domain does not.
	Path         string   `yaml:"path"`
	Upstream     string   `yaml:"upstream"`
	StripHeaders []string `yaml:"strip_headers"`
	// ForwardAuth asks an authentication service before proxying.
	ForwardAuth *ForwardAuth `yaml:"forward_auth"`
	// AllowInput names the input holding the source addresses (CIDRs) the route serves; the
	// front refuses any other, and everyone while it is empty.
	AllowInput string `yaml:"allow_input"`
	// ClientAuth makes the front require a client certificate the install's client CA issued
	// (--client-ca) on the route: without one given, and in loopback mode, it refuses everyone.
	ClientAuth bool `yaml:"client_auth"`
	// BasicAuth makes the front ask for a user and its password before proxying.
	BasicAuth *BasicAuth `yaml:"basic_auth"`
}

// BasicAuth is a route's login: the user's name, and the key of the spec secret or secret input
// holding its password. The front refuses everyone while that value is empty.
type BasicAuth struct {
	User   string `yaml:"user"`
	Secret string `yaml:"secret"`
}

// ForwardAuth is a route's authentication service, and the headers of its answer passed on to the
// upstream. The service is the stack's own (Service, <service>:<port>, always asked) or the one
// whose address the input AddressInput names holds: while that is empty the route is served
// unasked, or refuses everyone when Required. It is asked at URI, the publisher's, or at the value
// of the input URIInput names; / with neither.
type ForwardAuth struct {
	Service      string   `yaml:"service"`
	AddressInput string   `yaml:"address_input"`
	Required     bool     `yaml:"required"`
	URI          string   `yaml:"uri"`
	URIInput     string   `yaml:"uri_input"`
	CopyHeaders  []string `yaml:"copy_headers"`
}

var authURIRe = regexp.MustCompile(`^/[A-Za-z0-9._~!$&()*+,;=:@%/?-]*$`)

// CheckAuthURI accepts the path (and query) an authentication service is asked at, or none.
func CheckAuthURI(v string) error {
	if v != "" && !authURIRe.MatchString(v) {
		return fmt.Errorf("%q is not a path, /…", v)
	}
	return nil
}

// Dials are the services' ports the front connects to for its routes, each <service>:<port>, in
// the routes' order: their upstreams and the stack's own authentication services.
func (f Front) Dials() []string {
	var out []string
	for _, r := range f.Routes {
		out = append(out, r.Upstream)
		if r.ForwardAuth != nil && r.ForwardAuth.Service != "" {
			out = append(out, r.ForwardAuth.Service)
		}
	}
	return out
}

// DB is the project's database, the zero Database when it declares none (HasDatabase).
func (s *Spec) DB() Database {
	if s.Database == nil {
		return Database{}
	}
	return *s.Database
}

// Input is the input named key, and whether there is one.
func (s *Spec) Input(key string) (Input, bool) {
	if i := slices.IndexFunc(s.Inputs, func(i Input) bool { return i.Key == key }); i >= 0 {
		return s.Inputs[i], true
	}
	return Input{}, false
}

// RouteNames are the names of the front's routes, in their order.
func (f Front) RouteNames() []string {
	var n []string
	for _, r := range f.Routes {
		n = append(n, r.Name)
	}
	return n
}

// Declared reports whether the front section has anything in it: an absent or empty one is no
// front.
func (f Front) Declared() bool { return !reflect.ValueOf(f).IsZero() }

// HasDatabase reports whether the project declares a database.
func (s *Spec) HasDatabase() bool { return s.Database != nil }

type Database struct {
	Engine       string   `yaml:"engine"`
	Service      string   `yaml:"service"`
	Name         string   `yaml:"name"`
	Roles        Roles    `yaml:"roles"`
	SchemaCompat Provider `yaml:"schema_compat"`
}

type Roles struct {
	Migrate string `yaml:"migrate"`
	App     string `yaml:"app"`
}

type Data struct {
	Volumes map[string]Volume `yaml:"volumes"`
	Reset   []string          `yaml:"reset"`
}

type Volume struct {
	// UID is the user a volume is given when its root belongs to another (Docker and the VM);
	// nil leaves it as Docker makes it.
	UID         *int `yaml:"uid"`
	KeepOnReset bool `yaml:"keep_on_reset"`
}

type Secret struct {
	Key string `yaml:"key"`
	Gen string `yaml:"gen"`
	// Rotation lets `secrets rotate` replace the value in three passes, through KEY_NEXT and
	// KEY_PREVIOUS.
	Rotation bool `yaml:"rotation"`
	// FinishCheck says, by its exit status, whether the rotation may end: 0 when nothing the data
	// keeps needs KEY_PREVIOUS any more; any other status keeps it. Only with Rotation.
	FinishCheck *HandoffStep `yaml:"finish_check"`
	// Replace lets `secrets rotate` replace the value in one pass, nothing of the old one kept: the
	// publisher's word that nothing the data keeps is made with it (a session key, a token).
	Replace bool `yaml:"replace"`
	// Settable lets `secrets set` record a value the operator chooses in place of the generated one.
	Settable bool `yaml:"settable"`
	// AsFile delivers the value as a file a service mounts (${STOWAGE_SECRET_FILE_<KEY>}), never
	// as a variable a service's environment can read.
	AsFile bool `yaml:"as_file"`
}

type Input struct {
	Key      string   `yaml:"key"`
	Prompt   string   `yaml:"prompt"`
	Default  string   `yaml:"default"`
	Required bool     `yaml:"required"`
	Optional bool     `yaml:"optional"`
	Secret   bool     `yaml:"secret"`
	When     string   `yaml:"when"`
	Shapes   []string `yaml:"shapes"`
	// Advanced makes the input a tunable: never asked, recorded only when given, the compose
	// file's default otherwise (a file input's file is then empty).
	Advanced bool `yaml:"advanced"`
	// Profile names the compose profile the input turns on while it holds a value: the services
	// of that profile run only then.
	Profile string `yaml:"profile"`
	// Type is what the input holds: empty for text, InputFile for a file's content, InputPEM for
	// PEM blocks. A file input records its content in one line, its prefix and base64.
	Type string `yaml:"type"`
	// AsFile delivers a secret input's value as a file a service mounts, as Secret.AsFile.
	AsFile bool `yaml:"as_file"`
}

// The types of an input holding a file.
const (
	InputFile = "file"
	InputPEM  = "pem"
)

// MaxInputFile bounds a file input's content: its recorded form fits MaxEnvValue.
const MaxInputFile = 48000

// FileVarPrefix starts the variable holding a file input's path.
const FileVarPrefix = "STOWAGE_INPUT_FILE_"

// File is whether the input holds a file.
func (i Input) File() bool { return i.Type == InputFile || i.Type == InputPEM }

// FileVar is the variable holding the path of the file input key.
func FileVar(key string) string { return FileVarPrefix + key }

// SecretFileVarPrefix starts the variable holding the path of a secret delivered as a file.
const SecretFileVarPrefix = "STOWAGE_SECRET_FILE_"

// SecretFileVar is the variable holding the path of the file the secret key is delivered as.
func SecretFileVar(key string) string { return SecretFileVarPrefix + key }

// MTUOpt is the bridge driver's option holding a network's MTU.
const MTUOpt = "com.docker.network.driver.mtu"

// neutralNetworkOpts are the bridge driver's options that leave how clients reach a container as
// it is: Docker translates its published ports to it whatever they say.
var neutralNetworkOpts = map[string]bool{
	MTUOpt:                                 true,
	"com.docker.network.bridge.enable_icc": true,
	"com.docker.network.bridge.enable_ip_masquerade": true,
	"com.docker.network.bridge.host_binding_ipv4":    true,
	"com.docker.network.container_iface_prefix":      true,
	"com.docker.network.enable_ipv4":                 true,
	"com.docker.network.enable_ipv6":                 true,
}

// UnheldNetwork is why a network of driver and driver options opts cannot carry a port held to
// interfaces, "" when it can: the holds judge what Docker translates (DNAT) and forwards to a bridge
// it makes and names itself, so the network is a bridge with no option but the neutral ones (its
// MTU, inter-container traffic, masquerading, the default binding address, the families):
// another driver, a bridge it is told to use, a routed gateway, trusted host interfaces each let
// clients reach the container past them. Fail closed: an option this does not know refuses.
func UnheldNetwork(driver string, opts map[string]string) string {
	if driver != "" && driver != "bridge" {
		return "is of the " + driver + " driver"
	}
	for _, k := range slices.Sorted(maps.Keys(opts)) {
		if !neutralNetworkOpts[k] {
			return "sets " + k + " " + opts[k]
		}
	}
	return ""
}

// Declares reports whether key is one of the spec's secrets or inputs.
func (s *Spec) Declares(key string) bool {
	if _, ok := s.Input(key); ok {
		return true
	}
	return slices.ContainsFunc(s.Secrets, func(sec Secret) bool { return sec.Key == key })
}

// AsFile reports whether key is a secret or a secret input delivered as a file (as_file: true).
func (s *Spec) AsFile(key string) bool {
	if i, ok := s.Input(key); ok {
		return i.Secret && i.AsFile
	}
	return slices.ContainsFunc(s.Secrets, func(sec Secret) bool { return sec.Key == key && sec.AsFile })
}

// AsFileKeys are the keys delivered as files, in the spec's order: its secrets', then its inputs'.
func (s *Spec) AsFileKeys() []string {
	var keys []string
	for _, sec := range s.Secrets {
		if sec.AsFile {
			keys = append(keys, sec.Key)
		}
	}
	for _, i := range s.Inputs {
		if i.Secret && i.AsFile {
			keys = append(keys, i.Key)
		}
	}
	return keys
}

// Profiles are the compose profiles the inputs turn on, sorted, each once.
func (s *Spec) Profiles() []string {
	var p []string
	for _, i := range s.Inputs {
		if i.Profile != "" && !slices.Contains(p, i.Profile) {
			p = append(p, i.Profile)
		}
	}
	slices.Sort(p)
	return p
}

// OnKubernetes reports whether the input is recorded on the kubernetes shape: its shapes allow it,
// and it is asked in no front mode (a front is the Docker shape's).
func (i Input) OnKubernetes() bool {
	return (len(i.Shapes) == 0 || slices.Contains(i.Shapes, "kubernetes")) && i.When == ""
}

type Hooks struct {
	Provision   *Provider    `yaml:"provision"`
	Maintenance *Maintenance `yaml:"maintenance"`
}

type Maintenance struct {
	DiskPressure *DiskPressure `yaml:"disk_pressure"`
}

type DiskPressure struct {
	SoftPct    int    `yaml:"soft_pct"`
	HardPct    int    `yaml:"hard_pct"`
	Post       string `yaml:"post"`
	AuthSecret string `yaml:"auth_secret"`
}

type Shapes struct {
	Docker     *DockerShape `yaml:"docker"`
	Kubernetes *K8sShape    `yaml:"kubernetes"`
	Kairos     *KairosShape `yaml:"kairos"`
}

// Names are the shapes the project has: docker, kubernetes, kairos, in that order.
func (s Shapes) Names() []string {
	var out []string
	if s.Docker != nil {
		out = append(out, "docker")
	}
	if s.Kubernetes != nil {
		out = append(out, "kubernetes")
	}
	if s.Kairos != nil {
		out = append(out, "kairos")
	}
	return out
}

type DockerShape struct{}

type K8sShape struct {
	Chart         string   `yaml:"chart"`
	PostgresModes []string `yaml:"postgres_modes"`
	// Schema lets `k8s upgrade` record the database's schema and `k8s rollback` check it: the
	// sql schema-compat queries run with psql in a pod of Image, with the environment of the
	// container of the workload running database.schema_compat's reads_newer_image, connecting
	// to the URL the variable URLEnv holds there.
	Schema *K8sSchema `yaml:"schema"`
	// Unserved are the front routes and L4 routes the chart does not serve on Kubernetes, Guarded
	// those it serves whose guards (an L4 route's allow_input) the chart, its ingress or the
	// operator's enforces there: lint warns of neither. Both
	// are the publisher's: no view an artifact carries keeps them (RuntimeView), and omitempty keeps
	// the view's encoding, and so the artifacts' digests, what it is without them.
	Unserved []string `yaml:"unserved" json:",omitempty"`
	Guarded  []string `yaml:"guarded" json:",omitempty"`
}

// K8sSchema is shapes.kubernetes.schema.
type K8sSchema struct {
	URLEnv string `yaml:"url_env"`
	Image  string `yaml:"image"`
}

// DiskFormats are the kairos shape's disk image formats, in the order they are made.
var DiskFormats = []string{"raw", "qcow2", "ova", "vhd", "gce", "iso", "netboot"}

// CloudFormat is the disk format each cloud of cloud_publish imports: AWS a raw disk, Azure a
// fixed VHD, Google Cloud a disk.raw in a tar.gz, Scaleway a qcow2 (a Block Storage snapshot's
// import).
var CloudFormat = map[string]string{"aws": "raw", "azure": "vhd", "gcp": "gce", "scaleway": "qcow2"}

type KairosShape struct {
	Base         string      `yaml:"base"`
	KairosInit   string      `yaml:"kairos_init"`
	DiskFormats  []string    `yaml:"disk_formats"`
	CloudPublish []string    `yaml:"cloud_publish"`
	HealthGate   *HealthGate `yaml:"health_gate"`
	// HostAPI is the compose services given the host daemon's app socket on the VM, and its routes
	// each may call.
	HostAPI HostAPI `yaml:"host_api"`
	// Size is the VM's least and recommended size, which `vm create` sizes a VM from.
	Size *VMSize `yaml:"size"`
	// Disks is whether every ship publishes the disks (DisksAlways) or only one asked to
	// (DisksOptIn, the default). The publisher's alone: RuntimeView drops it, so no artifact
	// carries it and no inputs digest reads it.
	Disks string `yaml:"disks" json:",omitempty"`
}

// The values of shapes.kairos.disks.
const (
	DisksAlways = "always"
	DisksOptIn  = "opt-in"
)

// AlwaysDisks reports whether every ship publishes the shape's disks (disks: always).
func (k *KairosShape) AlwaysDisks() bool { return k != nil && k.Disks == DisksAlways }

// Host is what the stack asks of the machine it runs on, whatever the shape: written where Stowage
// owns the host (the kairos shape's OS bundle and its boot); elsewhere `tune` reports its modules,
// packages and kernel arguments as advice, and its settings and power posture as its profile's,
// which `tune --apply` writes when the operator runs it.
type Host struct {
	// Modules are the kernel modules the host loads, blocks or gives options, by name.
	Modules map[string]KernelModule `yaml:"modules"`
	// Packages are the distribution's packages the host has beyond the OS bundle's own, by name.
	Packages map[string]HostPackage `yaml:"packages"`
	// Firmware are the files the host's drivers load, by their path under /lib/firmware.
	Firmware map[string]HostPackage `yaml:"firmware"`
	// Interfaces are the host's network interfaces by role, the role their name: the NICs on each
	// side of the stack and the devices its services open.
	Interfaces map[string]HostInterface `yaml:"interfaces"`
	// Uplinks are the NIC roles the VM reaches the outside through, one at a time.
	Uplinks *Uplinks `yaml:"uplinks"`
	// KernelArgs are the kernel's command-line parameters the host boots with, by name.
	KernelArgs map[string]HostValue `yaml:"kernel_args"`
	// Sysctls are kernel settings beyond those a tune profile sets, by key.
	Sysctls map[string]HostValue `yaml:"sysctls"`
	// Power is the CPUs' posture: performance (their full speed) or platform (the host's own, the
	// default).
	Power string `yaml:"power"`
}

// Uplinks are the VM's ways out, the first of Order that reaches Check carrying the traffic: NIC
// roles and radios NetworkManager configures, but the primary, which stays networkd's wherever it is listed.
type Uplinks struct {
	// Order are the roles, the preferred first.
	Order []string `yaml:"order"`
	// Check is the http URL each uplink is judged by; empty, UplinkCheck.
	Check string `yaml:"check"`
	// App is the service that gives the radios (kind wifi, wwan) their connections.
	App *UplinksApp `yaml:"app"`
}

// UplinksApp is the service of the stack that drives NetworkManager over the host's system bus:
// the one that knows the radios' networks and secrets.
type UplinksApp struct {
	Service string `yaml:"service"`
	// UID is the user its container runs as (its compose user), which the OS bundle has a user of
	// its own for: the bus refuses one the host does not know, and polkit allows it by name.
	UID int `yaml:"uid"`
}

// MinAppUID and MaxAppUID bound UplinksApp.UID: past the distribution's users and those it adds,
// and before systemd's own ranges.
const (
	MinAppUID = 10000
	MaxAppUID = 59999
)

// UplinkCheck is the URL an uplink is judged by when the project declares none: Canonical's, the
// one Ubuntu's own NetworkManager check asks.
const UplinkCheck = "http://connectivity-check.ubuntu.com/"

// CheckURL is the URL the uplinks are judged by.
func (u Uplinks) CheckURL() string { return cmp.Or(u.Check, UplinkCheck) }

// ValidUplinkCheck refuses a check that is not a plain http URL: a captive portal answers in the
// page's place, which https would show as an unreachable one. It goes into NetworkManager's
// configuration and the OS bundle's build as it is, so it holds printable ASCII alone, without a
// space, a quote or a backslash, and no user.
func ValidUplinkCheck(raw string) error {
	for _, c := range []byte(raw) {
		if c <= ' ' || c > '~' || strings.IndexByte("'\"`\\", c) >= 0 {
			return errors.New("a space, a quote, a backslash or a character beyond printable ASCII")
		}
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return errors.New("not a URL")
	case u.Scheme != "http" || u.Hostname() == "":
		return errors.New("an http:// URL with a host (over https, a captive portal looks like no network)")
	case strings.Contains(u.Host, "["):
		return errors.New("an uplink carries IPv4 alone: a name, or an IPv4 address")
	case u.User != nil || u.Fragment != "":
		return errors.New("a URL without a user or a fragment")
	}
	return nil
}

// PrimaryUplink is the primary NIC's role when it is one of host.uplinks; "" when it is not.
func (h *Host) PrimaryUplink() string {
	if h == nil || h.Uplinks == nil {
		return ""
	}
	for _, role := range h.Uplinks.Order {
		if h.Interfaces[role].Primary {
			return role
		}
	}
	return ""
}

// IsUplink reports whether role is one of host.uplinks.
func (h *Host) IsUplink(role string) bool {
	return h != nil && h.Uplinks != nil && slices.Contains(h.Uplinks.Order, role)
}

// HostInterface is one of host.interfaces: a NIC the host has (kind nic, the default), named by its
// role from its MAC address where the install knows it, a device a service of the stack opens
// (kind tun), which only the routing and the firewall name, a radio (kind wifi, wwan), which is
// an uplink alone, or a bridge over some of its NICs (kind bridge), its LAN; its MTU, and its policy routing in
// networkd's own terms, each entry a [RoutingPolicyRule] or [Route] section's settings.
type HostInterface struct {
	Kind string `yaml:"kind"`
	// Primary is the interface of the default route, which the install's own addressing (vm
	// create's --network, network set) is.
	Primary bool `yaml:"primary"`
	// Optional: a NIC some machines of the project have alone. Absent, it is no difference
	// (tune) and logs nothing (the start); vm create makes it only when --interface names it.
	Optional bool `yaml:"optional"`
	// Device is a tun role's device as its service names it, where that is not the role's name.
	Device string `yaml:"device"`
	// Members are the NIC roles a bridge role joins, Address its own address with its prefix, and
	// DHCP the server of what is plugged there; none, it hands out no address.
	Members            []string            `yaml:"members"`
	Address            string              `yaml:"address"`
	DHCP               *DHCP               `yaml:"dhcp"`
	MTU                int                 `yaml:"mtu"`
	RoutingPolicyRules []map[string]string `yaml:"routing_policy_rules"`
	Routes             []map[string]string `yaml:"routes"`
	// Forward are the roles the host forwards this role's traffic out of (and their replies back),
	// past Docker's FORWARD policy: the stack's own table judges it.
	Forward []string `yaml:"forward"`
	// Ethtool is a NIC's settings in ethtool's own terms, over the tune profile's.
	Ethtool *Ethtool `yaml:"ethtool"`
	Reason  string   `yaml:"reason"`
}

// DeviceName is the device that plays role: a tun role's Device when it names one, else the role's
// own name (the VM names its NICs by their roles).
func (i HostInterface) DeviceName(role string) string {
	if i.Kind == InterfaceTUN && i.Device != "" {
		return i.Device
	}
	return role
}

// NIC reports whether i is a wired NIC (kind nic), which the machine attaches and names by its MAC.
func (i HostInterface) NIC() bool { return i.Kind == "" || i.Kind == InterfaceNIC }

// Radio reports whether i is a radio (kind wifi or wwan), which the OS bundle names by its type.
func (i HostInterface) Radio() bool { return i.Kind == InterfaceWiFi || i.Kind == InterfaceWWAN }

// Radios are the radio roles of host.interfaces, sorted.
func (h *Host) Radios() []string {
	if h == nil {
		return nil
	}
	var out []string
	for _, role := range slices.Sorted(maps.Keys(h.Interfaces)) {
		if h.Interfaces[role].Radio() {
			out = append(out, role)
		}
	}
	return out
}

// ModemLinks are the names, as nft matches them, of the devices a modem's traffic may go by when it is
// not the one named after its role: a dialled one, a multiplexed one, a second modem's.
var ModemLinks = []string{"ccmni*", "mbimmux*", "mhi_*", "ppp*", "qmapmux*", "qmimux*", "rmnet*", "ww*"}

// ModemLink reports the entry of ModemLinks dev is closed as beside a modem, if any.
func ModemLink(dev string) (string, bool) {
	for _, p := range ModemLinks {
		if strings.HasPrefix(dev, strings.TrimSuffix(p, "*")) {
			return p, true
		}
	}
	return "", false
}

// RadioLinks are the devices of h's radios, as nft matches them: each role's, and a modem's others.
func (h *Host) RadioLinks() []string {
	out := h.Radios()
	if slices.ContainsFunc(out, func(role string) bool { return h.Interfaces[role].Kind == InterfaceWWAN }) {
		out = append(out, ModemLinks...)
	}
	return out
}

// TunDevice is a tun device's name as a service gives it: the kernel's rule (1 to 15 bytes),
// narrowed to letters, digits and _ . -, starting with a letter or digit, as it goes into
// networkd's files, the firewall's rules and iptables's arguments (never an option there).
var TunDevice = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,14}$`)

// ValidTunDevice reports whether name is a tun device's name (TunDevice).
func ValidTunDevice(name string) bool {
	return TunDevice.MatchString(name)
}

// NICRoles counts host.interfaces' roles on an Ethernet link (kind nic, an optional one included, and
// wifi): those that answer ARP.
func (h *Host) NICRoles() int {
	n := 0
	for _, i := range h.Interfaces {
		if i.NIC() || i.Kind == InterfaceWiFi {
			n++
		}
	}
	return n
}

// ARPSettings are the kernel ARP settings a VM of more than one NIC role is given on all, by
// name, at their values: each NIC answers ARP for its own addresses alone (arp_ignore), and asks
// with its own (arp_announce).
var ARPSettings = map[string]int{"arp_announce": 2, "arp_ignore": 1}

// ARPKey is the ARP setting name's key on all.
func ARPKey(name string) string { return "net.ipv4.conf.all." + name }

// ARPRange are the values the kernel takes for each ARP setting of a net.ipv4.conf.<dev> key.
var ARPRange = map[string][]int{"arp_announce": {0, 1, 2}, "arp_ignore": {0, 1, 2, 3, 8}}

// CheckARP refuses an ARP setting's value out of its ARPRange; a name ARPRange does not hold is
// no ARP setting and passes.
func CheckARP(name, value string) error {
	r, ok := ARPRange[name]
	if !ok {
		return nil
	}
	if v, err := strconv.Atoi(value); err == nil && slices.Contains(r, v) {
		return nil
	}
	w := make([]string, len(r))
	for i, v := range r {
		w[i] = strconv.Itoa(v)
	}
	return fmt.Errorf("%s is %s or %s", name, strings.Join(w[:len(w)-1], ", "), w[len(w)-1])
}

// Ethtool is one of host.interfaces' NIC settings: its channels (combined queues: max or a
// count), its rings (rx, tx: max or a count), its features by name (on or off, each set where the
// driver lets it be changed), and its Energy-Efficient Ethernet (on or off).
type Ethtool struct {
	Channels *struct {
		Combined string `yaml:"combined"`
	} `yaml:"channels"`
	Rings *struct {
		RX string `yaml:"rx"`
		TX string `yaml:"tx"`
	} `yaml:"rings"`
	Features map[string]string `yaml:"features"`
	EEE      string            `yaml:"eee"`
}

// NftSet is a named set a table declares.
var NftSet = regexp.MustCompile(`(?:^|[\s;{}])set\s+([A-Za-z_][A-Za-z0-9_./-]*)\s*\{`)

// NftSets are the named sets the table text declares, in order: as nft lexes it, a comment (# to
// the line's end, outside a string) and a quoted string's content are none of its words.
func NftSets(text string) []string {
	var b strings.Builder
	for i := 0; i < len(text); i++ {
		switch c := text[i]; c {
		case '"':
			j := strings.IndexByte(text[i+1:], '"')
			if j < 0 {
				i = len(text)
				continue
			}
			b.WriteString(" ")
			i += j + 1
		case '#':
			j := strings.IndexByte(text[i:], '\n')
			if j < 0 {
				i = len(text)
				continue
			}
			i += j - 1
		default:
			b.WriteByte(c)
		}
	}
	var out []string
	for _, m := range NftSet.FindAllStringSubmatch(b.String(), -1) {
		out = append(out, m[1])
	}
	return out
}

// MaxSetElements is the most elements one input fills a set with (services.<name>.sets), and one
// request of the app socket adds or deletes.
const MaxSetElements = 1024

// LiteralElement reports whether e is an element nft takes without resolving a name: each part
// (" . " apart) an IP address, a prefix, a port (0 to 65535) or a range a-b of two addresses of one
// family or two ports, a no greater than b. A host or service name would be resolved as nft takes
// it: at boot before the network, by the host daemon over DNS.
func LiteralElement(e string) bool {
	for _, part := range strings.Split(e, " . ") {
		if a, err := netip.ParseAddr(part); err == nil && a.Zone() == "" {
			continue
		}
		if _, err := netip.ParsePrefix(part); err == nil {
			continue
		}
		if _, ok := elementPort(part); ok {
			continue
		}
		lo, hi, ok := strings.Cut(part, "-")
		if !ok {
			return false
		}
		if a, err := netip.ParseAddr(lo); err == nil {
			b, err := netip.ParseAddr(hi)
			if err != nil || a.Zone() != "" || b.Zone() != "" || a.Is4() != b.Is4() || a.Compare(b) > 0 {
				return false
			}
			continue
		}
		a, okA := elementPort(lo)
		b, okB := elementPort(hi)
		if !okA || !okB || a > b {
			return false
		}
	}
	return true
}

// elementPort reads a port of a set's element: 0 to 65535, written without a sign or a leading 0.
func elementPort(v string) (int, bool) {
	n, err := strconv.Atoi(v)
	return n, err == nil && n >= 0 && n <= 65535 && strconv.Itoa(n) == v
}

// SetElements are the elements an input's value fills a set with: comma-separated, each trimmed,
// none for a blank value. An element that is not a literal one (LiteralElement), and more than
// MaxSetElements, are errors.
func SetElements(v string) ([]string, error) {
	var out []string
	for _, e := range strings.Split(v, ",") {
		e = strings.TrimSpace(e)
		if e == "" {
			continue
		}
		if !LiteralElement(e) {
			return nil, fmt.Errorf("element %q: an address, a prefix, a port or a range, or their concatenation (a . b), written as such (no host or service name)", e)
		}
		out = append(out, e)
	}
	if len(out) > MaxSetElements {
		return nil, fmt.Errorf("%d elements: at most %d", len(out), MaxSetElements)
	}
	return out, nil
}

// NftTableName is a service's nftables table's name, the service's: a letter, then letters, digits
// and _ - . (what both a compose service's name and nft's identifier take, nft's / left out: the
// installer names a file after it).
var NftTableName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]*$`)

// nftKeywords are words nft reads as its own where a table's name goes (each nft 1.1.6 refuses
// there, from its scanner, and those older releases refuse): a service of one has no table of
// its own.
var nftKeywords = []string{
	"accept", "add", "ah", "all", "and", "arp", "auto-merge", "bridge", "cgroup", "chain", "comment", "comp",
	"constant", "continue", "counter", "cpu", "create", "ct", "day", "dccp", "define", "delete", "describe",
	"destroy", "device", "devices", "dnat", "drop", "dst", "dup", "dynamic", "ecn", "element", "elements", "eq",
	"esp", "ether", "exists", "expires", "export", "exthdr", "fib", "filter", "flags", "flow", "flowtable",
	"flush", "frag", "fwd", "gc-interval", "ge", "geneve", "get", "goto", "gre", "gretap", "gt", "handle",
	"hash", "hbh", "hook", "hour", "ibriport", "ibrname", "icmp", "icmpv6", "igmp", "iif", "iifgroup",
	"iifname", "iiftype", "import", "include", "index", "inet", "insert", "interval", "ip", "ip6", "ipsec",
	"jhash", "jump", "last", "le", "limit", "list", "log", "lshift", "lt", "map", "mark", "masquerade", "meta",
	"meter", "mh", "missing", "monitor", "nat", "ne", "netdev", "nftrace", "not", "notrack", "numgen",
	"obriport", "obrname", "offload", "oif", "oifgroup", "oifname", "oiftype", "or", "osf", "pkttype", "policy",
	"position", "priority", "queue", "quota", "random", "redefine", "redirect", "reject", "rename", "replace",
	"reset", "return", "route", "rshift", "rt", "rt0", "rt2", "rtclassid", "rule", "ruleset", "sctp", "secmark",
	"set", "size", "skgid", "skuid", "snat", "socket", "srh", "symhash", "synproxy", "table", "tcp", "th",
	"time", "timeout", "tproxy", "tunnel", "type", "typeof", "udp", "udplite", "undefine", "update", "vlan",
	"vmap", "vni", "vxlan", "xor", "xt"}

// NftKeyword reports whether name is one nft reads as its own (nftKeywords): its keywords are
// lower-case, and nft's identifiers case-sensitive.
func NftKeyword(name string) bool { return slices.Contains(nftKeywords, name) }

// EthtoolFeature is a feature's name as ethtool -k lists it.
var EthtoolFeature = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// The kinds of host.interfaces: a wired NIC, a device a service opens, a Wi-Fi client, a modem's
// network device, a bridge.
const (
	InterfaceNIC  = "nic"
	InterfaceTUN  = "tun"
	InterfaceWiFi = "wifi"
	InterfaceWWAN = "wwan"
	// InterfaceBridge is a bridge of the host's own over NIC roles: the box's LAN.
	InterfaceBridge = "bridge"
)

// ReservedInterface reports the reserved form name has, if any: a prefix of
// ReservedInterfacePrefixes ("en…"), or a template of ReservedInterfaceTemplates followed by a digit
// or a _, as its driver or service goes on (usb0, mbimmux0.1, rmnet_data0), reported "usb<n>"; a
// word the template starts (canary, pppoe) is none. Except are the prefixes not to match.
func ReservedInterface(name string, except ...string) (string, bool) {
	for _, p := range ReservedInterfacePrefixes {
		if !slices.Contains(except, p) && strings.HasPrefix(name, p) {
			return p + "…", true
		}
	}
	for _, t := range ReservedInterfaceTemplates {
		if n, ok := strings.CutPrefix(name, t); ok && n != "" && (n[0] == '_' || n[0] >= '0' && n[0] <= '9') {
			return t + "<n>", true
		}
	}
	return "", false
}

// ReservedInterfaceForms are the reserved forms, as ReservedInterface reports them.
func ReservedInterfaceForms() string {
	var forms []string
	for _, p := range ReservedInterfacePrefixes {
		forms = append(forms, p+"…")
	}
	for _, t := range ReservedInterfaceTemplates {
		forms = append(forms, t+"<n>")
	}
	return strings.Join(forms, ", ")
}

// InterfaceName is a role's name, the interface's: a kernel's interface name of lower-case letters
// and digits; ReservedInterfacePrefixes start the names the kernel, udev and Docker give, and
// ReservedInterfaceTemplates are the names a driver or a service making links on its own (pppd,
// ModemManager) gives followed by a number (usb0, can1): a role takes neither. A name only an
// administrator chooses (wg0, vlan10) is not one: a tun role's device may be wg0.
var (
	InterfaceName              = regexp.MustCompile(`^[a-z][a-z0-9]{0,14}$`)
	ReservedInterfacePrefixes  = []string{"lo", "en", "eth", "wl", "ww", "ib", "docker", "br", "veth", "virbr", "tun", "tap", "sit", "gre", "ip6", "dummy", "bond"}
	ReservedInterfaceTemplates = []string{"usb", "ppp", "rmnet", "qmimux", "qmapmux", "mbimmux", "ifb", "can", "slcan", "wpan", "bnep", "ccmni", "erspan", "ip_vti"}
	// RoutingPolicyRuleKeys and RouteKeys are the networkd settings a routing entry may give.
	RoutingPolicyRuleKeys = []string{"DestinationPort", "Family", "FirewallMark", "From", "IPProtocol", "IncomingInterface", "Invert", "OutgoingInterface", "Priority", "SourcePort", "SuppressPrefixLength", "Table", "To", "Type"}
	RouteKeys             = []string{"Destination", "Gateway", "GatewayOnLink", "MTUBytes", "Metric", "PreferredSource", "Protocol", "Scope", "Source", "Table", "Type"}
	// RoutingValue is what a routing setting's value may hold: an address, a prefix, a mark and
	// its mask, a port range, a word.
	RoutingValue = regexp.MustCompile(`^[A-Za-z0-9_.:/,+-]{1,64}$`)
)

// HostPackage is one of host.packages or host.firmware: why the stack needs it.
type HostPackage struct {
	Reason string `yaml:"reason"`
}

// HostValue is one of host.kernel_args or host.sysctls: its value (a kernel argument's may be
// empty: a flag), and why.
type HostValue struct {
	Value  string `yaml:"value"`
	Reason string `yaml:"reason"`
}

// KernelModule is one of host.modules: what the host does with the module, and why.
type KernelModule struct {
	Load  bool `yaml:"load"`
	Block bool `yaml:"block"`
	// Options are the module's parameters, by name.
	Options map[string]string `yaml:"options"`
	Reason  string            `yaml:"reason"`
}

// ModuleName, ModuleOption and ModuleValue are what a kernel module's name, a parameter's name
// and its value may hold: they are written into modprobe's files and the bundle's build.
var (
	ModuleName   = regexp.MustCompile(`^[a-z0-9_]{1,56}$`)
	ModuleOption = regexp.MustCompile(`^[A-Za-z0-9_]{1,64}$`)
	ModuleValue  = regexp.MustCompile(`^[A-Za-z0-9_.,:/+-]{1,256}$`)
)

// PackageName is what a Debian package's name may hold (Debian policy 5.6.1): it is written into
// the bundle's build.
var PackageName = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]{1,63}$`)

// FirmwarePath is a firmware file's path under /lib/firmware, as a driver asks for it: names of
// letters, digits and _ . + -, none starting with a dot, one / apart, at most 200 (no "..", no
// leading /). A file there compressed (.zst, .xz) is the same file.
var FirmwarePath = regexp.MustCompile(`^[A-Za-z0-9_+-][A-Za-z0-9_.+-]*(/[A-Za-z0-9_+-][A-Za-z0-9_.+-]*){0,15}$`)

// KernelArgName and KernelArgValue are what a kernel argument's name and value may hold, and
// SysctlKey and SysctlValue a kernel setting's: written into the boot loader's script, sysctl's
// file and /proc/sys, so no space but a sysctl value's single ones, no quote, no $ and no path.
var (
	KernelArgName  = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,63}$`)
	KernelArgValue = regexp.MustCompile(`^[A-Za-z0-9_.,:/+@-]{1,128}$`)
	SysctlKey      = regexp.MustCompile(`^[a-z0-9_]+(\.[a-z0-9_-]+){1,8}$`)
	SysctlValue    = regexp.MustCompile(`^[A-Za-z0-9_.,:/+-]+( [A-Za-z0-9_.,:/+-]+){0,7}$`)
)

// Formats are the shape's disk formats, those cloud_publish's clouds import included, in the
// order they are made (DiskFormats'), whatever the order the spec lists them in.
func (k *KairosShape) Formats() []string {
	var out []string
	for _, f := range DiskFormats {
		if slices.Contains(k.DiskFormats, f) || slices.ContainsFunc(k.CloudPublish, func(c string) bool { return CloudFormat[c] == f }) {
			out = append(out, f)
		}
	}
	return out
}

type HealthGate struct {
	DeadlineS           int `yaml:"deadline_s"`
	DeadlineAfterResetS int `yaml:"deadline_after_reset_s"`
	PollS               int `yaml:"poll_s"`
}

// DefaultHealthGate is the health gate of a spec that sets none.
var DefaultHealthGate = HealthGate{DeadlineS: 600, DeadlineAfterResetS: 1800, PollS: 30}

// Gate is the shape's health gate: health_gate, or DefaultHealthGate.
func (k *KairosShape) Gate() HealthGate {
	if k == nil || k.HealthGate == nil {
		return DefaultHealthGate
	}
	return *k.HealthGate
}

// Load reads and strictly decodes a spec file. It checks the format version and nothing else;
// semantic checks are the linter's.
func Load(path string) (*Spec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw)
}

// Parse strictly decodes spec bytes.
func Parse(raw []byte) (*Spec, error) {
	var probe struct {
		APIVersion string `yaml:"apiVersion"`
	}
	if err := yaml.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("stowage.yaml: %w", err)
	}
	if probe.APIVersion != APIVersion {
		if probe.APIVersion == "" {
			return nil, errors.New("stowage.yaml: apiVersion is missing (expected " + APIVersion + ")")
		}
		return nil, fmt.Errorf("stowage.yaml: apiVersion %q is not supported by this stowage (it reads %s) — upgrade stowage", probe.APIVersion, APIVersion)
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	var s Spec
	if err := dec.Decode(&s); err != nil {
		return nil, fmt.Errorf("stowage.yaml: %w", err)
	}
	if err := emptyKeys(raw); err != nil {
		return nil, err
	}
	return &s, nil
}

// keysNotEmpty are the keys a spec may leave out but never write with nothing under them (null, {}
// or [], which decode as the key left out or nothing); each with what to write under it.
var keysNotEmpty = []struct {
	path []string
	fix  string
}{
	{[]string{"services"}, "name a service"},
	{[]string{"tune"}, "give its profile"},
	{[]string{"opentofu"}, "give its dir"},
	{[]string{"opentofu", "modules"}, "name a module"},
	{[]string{"shapes", "kairos", "size"}, "give min, recommended or both"},
	{[]string{"shapes", "kairos", "size", "min"}, "give cpus, memory or disk"},
	{[]string{"shapes", "kairos", "size", "recommended"}, "give cpus, memory or disk"},
	{[]string{"shapes", "kubernetes", "unserved"}, "list the front routes the chart does not serve"},
	{[]string{"shapes", "kubernetes", "guarded"}, "list the front routes whose guards the chart's ingress or the operator's enforces"},
}

// emptyKeys refuses a key of keysNotEmpty written with nothing under it, naming its line.
func emptyKeys(raw []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil || len(doc.Content) == 0 {
		return nil // the strict decode has judged the document
	}
	for _, k := range keysNotEmpty {
		n, line := deref(doc.Content[0]), 0
		for _, key := range k.path {
			n, line = mappingValue(n, key, 0)
		}
		if n != nil && (n.Tag == "!!null" || n.Kind == yaml.MappingNode && !hasEntries(n, 0) || n.Kind == yaml.SequenceNode && len(n.Content) == 0) {
			return fmt.Errorf("stowage.yaml:%d: %s is written with nothing under it: %s, or remove %s", line, strings.Join(k.path, "."), k.fix, k.path[len(k.path)-1])
		}
	}
	return nil
}

// maxMergeDepth bounds the merge keys (<<) followed into one another.
const maxMergeDepth = 16

// deref is the node an alias names, as decoding reads it; any other node itself.
func deref(n *yaml.Node) *yaml.Node {
	for i := 0; n != nil && n.Kind == yaml.AliasNode && i < maxMergeDepth; i++ {
		n = n.Alias
	}
	return n
}

// merged are the mappings a mapping's merge key (<<) names, one or a list, aliases followed.
func merged(n *yaml.Node) []*yaml.Node {
	var out []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value != "<<" || n.Content[i].Tag != "!!merge" && n.Content[i].Tag != "" {
			continue
		}
		v := deref(n.Content[i+1])
		if v != nil && v.Kind == yaml.SequenceNode {
			for _, e := range v.Content {
				out = append(out, deref(e))
			}
		} else {
			out = append(out, v)
		}
	}
	return out
}

// mappingValue is the value of key in mapping n as decoding reads it (its own key first, then the
// mappings it merges), aliases followed, with the line of the key; nil when n holds no such key.
func mappingValue(n *yaml.Node, key string, depth int) (*yaml.Node, int) {
	if n == nil || n.Kind != yaml.MappingNode || depth > maxMergeDepth {
		return nil, 0
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == key && n.Content[i].Tag != "!!merge" {
			return deref(n.Content[i+1]), n.Content[i].Line
		}
	}
	for _, m := range merged(n) {
		if v, line := mappingValue(m, key, depth+1); v != nil {
			return v, line
		}
	}
	return nil, 0
}

// hasEntries reports whether mapping n holds a key as decoding reads it: its own, or one a mapping
// it merges holds.
func hasEntries(n *yaml.Node, depth int) bool {
	if n == nil || n.Kind != yaml.MappingNode || depth > maxMergeDepth {
		return false
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Tag != "!!merge" {
			return true
		}
	}
	return slices.ContainsFunc(merged(n), func(m *yaml.Node) bool { return hasEntries(m, depth+1) })
}

// Requires reads stowage.requires alone from spec bytes, leniently, so a Stowage the project does
// not accept can refuse before a key it does not know stops the strict decode. It is "" when the
// key is absent or the bytes do not decode (Parse reports that).
func Requires(raw []byte) string {
	var probe struct {
		Stowage struct {
			Requires string `yaml:"requires"`
		} `yaml:"stowage"`
	}
	_ = yaml.Unmarshal(raw, &probe)
	return probe.Stowage.Requires
}

// InsideRoot refuses a spec path that is absolute or climbs out of the project root.
func InsideRoot(p string) error {
	if p == "" {
		return errors.New("empty path")
	}
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
		return errors.New("must be relative to the project root")
	}
	c := filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
	if c == ".." || strings.HasPrefix(c, "../") {
		return errors.New("leaves the project root")
	}
	return nil
}

// ProjectPath resolves a spec path that must name something inside the project.
func ProjectPath(root, rel string) (string, error) {
	if err := InsideRoot(rel); err != nil {
		return "", fmt.Errorf("%q %w", rel, err)
	}
	return Path(root, rel), nil
}

// Path joins a spec-relative path to the project root. It does not check the path: callers that
// read or hash what it names use ProjectPath, or a path InsideRoot already accepted.
func Path(root, rel string) string {
	return filepath.Join(root, filepath.FromSlash(rel))
}

// ContextDir resolves a named build context's path (images.<key>.contexts): the path cleaned —
// `dir`, `dir/` and `./dir` are one directory — and the absolute directory it names. Refused: a
// path leaving the project, one with a symbolic link at any of its components (the inputs digest
// walks the path and follows no link, while BuildKit sends whatever a link points to, so a link
// would be an input the digest never reads, or one outside the project), and one that is not a
// directory. The one check lint, the inputs digest and the build all make.
func ContextDir(root, rel string) (clean, dir string, err error) {
	if err := InsideRoot(rel); err != nil {
		return "", "", fmt.Errorf("%q %w", rel, err)
	}
	clean = path.Clean(filepath.ToSlash(rel))
	dir = Path(root, clean)
	// Each failure is said of the spec's path, never of the host's absolute one.
	// A *PathError is unwrapped to its cause, which leaves its absolute path out; an error that
	// wraps nothing (ENOTDIR at a middle component, a link loop) names no path, and is kept.
	cause := func(err error) error {
		if u := errors.Unwrap(err); u != nil {
			return u
		}
		return err
	}
	unreadable := func(err error) error {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s does not exist", clean)
		}
		return fmt.Errorf("%s cannot be read: %v", clean, cause(err))
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", "", fmt.Errorf("the project root cannot be read: %v", cause(err))
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", unreadable(err)
	}
	if resolved != filepath.Join(realRoot, filepath.FromSlash(clean)) {
		return "", "", fmt.Errorf("%s goes through a symbolic link: name the directory it points to, inside the project", clean)
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return "", "", unreadable(err)
	}
	if !fi.IsDir() {
		return "", "", fmt.Errorf("%s is not a directory", clean)
	}
	return clean, dir, nil
}

// ImageNames returns the image keys in a stable order.
func (s *Spec) ImageNames() []string {
	return sortedKeys(s.Images)
}

// ChannelNames returns the channel names in a stable order.
func (s *Spec) ChannelNames() []string {
	return sortedKeys(s.Channels)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// NamePattern is the form of a project's name and short_name: 2–40 lowercase letters, digits or
// '-', starting with a letter. Both name files and repositories, so neither may name a path.
var NamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,38}[a-z0-9]$`)

// Short is the name the installer is named after: short_name, else name.
func (s *Spec) Short() string { return cmp.Or(s.ShortName, s.Name) }

// HasFront reports whether the project has a front (Front.Declared). Without one, nothing is
// served over HTTP and its L4 routes are the stack's only way in.
func (s *Spec) HasFront() bool { return s.Front.Declared() }

// Signs reports whether the project signs its releases: a signing provider other than none.
func (s *Spec) Signs() bool {
	return slices.ContainsFunc(s.Signing, func(p Provider) bool { return p.Name != "none" })
}

// RuntimeView is the part of the spec that reaches an install: the spec without the fields only
// the publisher reads (version and changelog providers, channels, push credentials, the signing
// key, the audit gate, the lint acceptances, the delete provider, the kairos shape's disks policy, the kubernetes shape's
// answers to lint). Artifacts embed this view, so their inputs digests hash it and nothing else: fixing push
// credentials or a channel template must not change what a release contains.
func (s *Spec) RuntimeView() Spec {
	v := *s
	v.Version = VersionSpec{}
	v.Audit = nil
	v.Lint = nil
	v.OpenTofu = nil
	v.Changelog = Provider{}
	v.Channels = nil
	v.Registry.Push = Provider{}
	v.Registry.Delete = Provider{}
	v.Signing = nil
	for _, p := range s.Signing {
		pub := Provider{Name: p.Name}
		if keys, ok := p.Config["public_keys"]; ok {
			pub.Config = map[string]any{"public_keys": keys}
		}
		if p.Name == CosignKeyless {
			pub.Config = p.Config // the identity installs trust, whole: it holds no secret
		}
		v.Signing = append(v.Signing, pub)
	}
	if k := s.Shapes.Kairos; k != nil {
		c := *k
		c.Disks = ""
		v.Shapes.Kairos = &c
	}
	if k := s.Shapes.Kubernetes; k != nil {
		c := *k
		c.Unserved, c.Guarded = nil, nil
		v.Shapes.Kubernetes = &c
	}
	return v
}

// BundleView is the runtime view the Kairos OS bundle carries: without the disk formats, the cloud
// targets and the VM's size, which are read where a VM is made and never on it, so adding a format
// builds only its disk.
func (s *Spec) BundleView() Spec {
	v := s.RuntimeView()
	if k := v.Shapes.Kairos; k != nil {
		c := *k
		c.DiskFormats, c.CloudPublish, c.Size = nil, nil, nil
		v.Shapes.Kairos = &c
	}
	return v
}
