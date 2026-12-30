package install

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/spec"
)

// hashLabel is the label Compose gives a container: the digest of its service's configuration,
// which a start compares to recreate the container when it changed.
const hashLabel = "com.docker.compose.config-hash"

// NetworksFile records, in the install's directory, the digest of each of the stack's networks as
// the last start that came up ran them (a JSON object, by the network's key in the compose file):
// a start that makes or changes one removes the readers (ReaderLabel) and replaces stop-first the start-first services an overlap would
// have Compose make it again under (overlapNetworks).
const NetworksFile = ".stowage-networks"

// UpdateVolume is the volume a start-first service's update_socket directory mounts: one per
// service, both containers of an overlap mount it.
func UpdateVolume(service string) string { return "stowage-update-" + service }

// updateVolumeName is the engine's name of service's update volume in the compose project: what
// the content file names it (its `name:`) and what an overlap looks for in the old container.
func updateVolumeName(project, service string) string { return project + "_" + UpdateVolume(service) }

// startFirst replaces each start-first service (services.<name>.update) this start would
// recreate before the stack's start does: its new container starts beside the old one, which
// stops once the new is healthy. One the start changes is replaced by the stack's start,
// stop-first, when it runs with a fixed name or address, a port published from a network of its
// own (an L4 route's on Docker), in another's network namespace, with another service in its
// namespaces or mounting its volumes (joiner), or a volume that awaits its uid (fresh: the start
// gives it its uid once the containers are made), when a network its overlap would have Compose
// check differs from the last start's that came up (networksMovedFor), and while the start is
// unjudged (the install awaits its data: nothing judges the new container's health). It first reads
// the networks this start runs, for their record, and removes the readers when one changed.
func (in *Installer) startFirst(ctx context.Context, environ []string, m *composeModel, fresh []string) error {
	var names []string
	for _, name := range sortedKeys(in.R.Spec.Services) {
		if _, ok := m.Services[name]; ok && in.R.Spec.Services[name].Update == spec.UpdateStartFirst {
			names = append(names, name)
		}
	}
	run, err := in.runStack(m)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(run.networks)
	if err != nil {
		return err
	}
	in.networks = string(raw)
	// Before the first `up`: Compose stops the containers on a network it makes again, then fails,
	// the stack stopped, on a reader still there.
	if in.networksChanged(run, sortedKeys(run.networks)) != "" {
		if err := in.removeReaders(ctx, environLookup(environ)(projectVar), false); err != nil {
			return err
		}
	}
	if len(names) == 0 {
		return nil
	}
	eng, err := in.readEngine(ctx, environ, m, names)
	if err != nil {
		return err
	}
	for _, name := range dependencyOrder(m, names) {
		svc := run.services[name]
		why, join, networks := "", joiner(run.services, name, m.Name), in.networksMovedFor(m, run, name)
		switch {
		case in.unjudged:
			why = "the install awaits its data, and no start judges a new container's health before the wait ends"
		case networks != "":
			why = networks
		case svc.ContainerName != "":
			why = "its container has a fixed name"
		case svc.MacAddress != "" || fixedNet(svc.Networks):
			why = "its container has a fixed address"
		case strings.HasPrefix(svc.NetworkMode, "service:") || strings.HasPrefix(svc.NetworkMode, "container:"):
			why = "it runs in another's network namespace"
		case join != "":
			why = join + " joins its namespaces, mounts its volumes or links to it"
		case svc.NetworkMode != "host" && len(svc.Ports) > 0:
			why = "its ports are published from its own network"
		default:
			for _, v := range m.Services[name].Volumes {
				if v.Type == "volume" && slices.Contains(fresh, m.Volumes[v.Source].Name) {
					why = "a volume it mounts awaits its uid"
				}
			}
		}
		if err := in.overlap(ctx, eng, name, why); err != nil {
			return err
		}
	}
	return nil
}

// stackRun is the stack as the start runs it: the model with what the installer adds to it
// (ContentCompose), as Compose merges the two.
type stackRun struct {
	services map[string]runService
	// networks is the digest of each network's definition (mergedNetwork), by its key in the
	// compose file.
	networks map[string]string
}

// runStack is m with ContentCompose as this start wrote it: a setting of one value replaced, a
// list added to, the networks a service joins together, none on the host's network. It is read of
// the file, so no second `docker compose config` renders what the installer wrote itself.
func (in *Installer) runStack(m *composeModel) (stackRun, error) {
	var added struct {
		Services map[string]runService `json:"services"`
		Networks map[string]any        `json:"networks"`
	}
	raw, err := os.ReadFile(in.path(ContentCompose))
	if err != nil && !errors.Is(err, os.ErrNotExist) { // without one, composeBase names none
		return stackRun{}, err
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return stackRun{}, fmt.Errorf("%s: %w", ContentCompose, err)
	}
	// Through JSON: runService is read by the keys `docker compose config` gives.
	if raw, err = json.Marshal(doc); err == nil {
		err = json.Unmarshal(raw, &added)
	}
	if err != nil {
		return stackRun{}, fmt.Errorf("%s: %w", ContentCompose, err)
	}
	run := stackRun{services: map[string]runService{}, networks: map[string]string{}}
	for name, svc := range m.Services {
		s, a := svc.runService, added.Services[name]
		s.NetworkMode = cmp.Or(a.NetworkMode, svc.NetworkMode)
		s.ContainerName, s.MacAddress = cmp.Or(a.ContainerName, s.ContainerName), cmp.Or(a.MacAddress, s.MacAddress)
		s.Pid, s.Ipc = cmp.Or(a.Pid, s.Pid), cmp.Or(a.Ipc, s.Ipc)
		s.VolumesFrom = slices.Concat(s.VolumesFrom, a.VolumesFrom)
		s.Links = slices.Concat(s.Links, a.Links)
		s.ExternalLinks = slices.Concat(s.ExternalLinks, a.ExternalLinks)
		s.Ports = slices.Concat(s.Ports, a.Ports)
		s.Networks = map[string]*fixedAddress{}
		if s.NetworkMode != "host" {
			for n, v := range svc.Networks {
				s.Networks[n] = addressOf(v)
			}
			for n, v := range a.Networks {
				if v.fixed() || s.Networks[n] == nil {
					s.Networks[n] = v
				}
			}
		}
		run.services[name] = s
	}
	keys := map[string]bool{}
	for n := range m.Networks {
		keys[n] = true
	}
	for n := range added.Networks {
		keys[n] = true
	}
	for n := range keys {
		// Over a canonical encoding (keys sorted), so Compose's layout of its output is no change.
		canon, err := json.Marshal(mergedNetwork(m.Name, n, m.Networks[n].def, added.Networks[n]))
		if err != nil {
			return stackRun{}, err
		}
		sum := sha256.Sum256(canon)
		run.networks[n] = hex.EncodeToString(sum[:])
	}
	return run, nil
}

// mergedNetwork is the definition of the network key of project as Compose runs it: def, as
// `docker compose config` renders it, with what the installer adds to it (added). A setting is the
// same whichever of the two gives it. What is not known to merge or to read as one thing is kept
// apart, both halves whole, so a change of either is a change: a missed one would let an overlap
// stop containers, a false one costs a stop-first replacement.
func mergedNetwork(project, key string, def, added any) any {
	d, okD := def.(map[string]any)
	a, okA := added.(map[string]any)
	if def != nil && !okD || added != nil && !okA {
		return []any{def, added}
	}
	net := maps.Clone(d)
	if net == nil {
		net = map[string]any{}
	}
	for k, v := range a {
		was, both := net[k]
		if !both {
			net[k] = v
			continue
		}
		switch k {
		case "driver_opts", "labels":
			x, okX := networkSettings(was)
			y, okY := networkSettings(v)
			if !okX || !okY {
				net[k] = []any{was, v}
				continue
			}
			maps.Copy(x, y)
			net[k] = x
		case "enable_ipv6", "driver", "name":
			net[k] = v // the later file's
		default:
			if o, ok := was.(map[string]any); was != nil && (!ok || len(o) > 0) {
				net[k] = []any{was, v}
			} else {
				net[k] = v
			}
		}
	}
	for _, k := range []string{"driver_opts", "labels", "ipam"} {
		v, ok := net[k]
		if !ok {
			continue
		}
		if k != "ipam" {
			if o, ok := networkSettings(v); ok {
				v = o
				net[k] = o
			}
		}
		if o, ok := v.(map[string]any); v == nil || ok && len(o) == 0 {
			delete(net, k) // rendered empty, or not at all: none
		}
	}
	// The name Compose gives a network that has none, which its rendering holds.
	if _, ok := net["name"]; !ok && project != "" && net["external"] == nil {
		net["name"] = project + "_" + key
	}
	return net
}

// networkSettings is a network's driver_opts or labels as Compose reads them, a mapping or a list
// of KEY=VALUE: each value its text. false for any other form, or a number whose text is not
// certain. The map is the caller's to change.
func networkSettings(v any) (map[string]any, bool) {
	out := map[string]any{}
	switch v := v.(type) {
	case nil:
	case map[string]any:
		for k, e := range v {
			switch e := e.(type) {
			case nil:
				out[k] = ""
			case string:
				out[k] = e
			case bool:
				out[k] = strconv.FormatBool(e)
			case float64:
				if e != math.Trunc(e) || math.Abs(e) >= 1<<53 {
					return nil, false
				}
				out[k] = strconv.FormatFloat(e, 'f', -1, 64)
			default:
				return nil, false
			}
		}
	case []any:
		for _, e := range v {
			t, ok := e.(string)
			if !ok {
				return nil, false
			}
			k, val, _ := strings.Cut(t, "=")
			out[k] = val
		}
	default:
		return nil, false
	}
	return out, true
}

// addressOf is what a service's entry of a network, as `docker compose config` renders it, fixes
// of its address.
func addressOf(v any) *fixedAddress {
	o, _ := v.(map[string]any)
	get := func(k string) string { s, _ := o[k].(string); return s }
	return &fixedAddress{IPv4: get("ipv4_address"), IPv6: get("ipv6_address"), MAC: get("mac_address")}
}

// overlapNetworks are the networks the overlap's `up` of service checks, and makes again when their
// definition changed, sorted: those service joins and those of the services it depends on, theirs
// included. `--no-deps` starts none of these, yet Compose keeps their networks in the project it
// brings up, and stops the containers on one it makes again.
func overlapNetworks(m *composeModel, run stackRun, service string) []string {
	joined := map[string]bool{}
	for _, name := range append(sortedKeys(dependencies(m, service)), service) {
		s := run.services[name]
		for n := range s.Networks {
			joined[n] = true
		}
		if len(s.Networks) == 0 && s.NetworkMode == "" {
			joined["default"] = true
		}
	}
	return sortedKeys(joined)
}

// networksMovedFor is why service cannot overlap for its networks (overlapNetworks), "" when each
// is as the last start that came up ran it.
func (in *Installer) networksMovedFor(m *composeModel, run stackRun, service string) string {
	return in.networksChanged(run, overlapNetworks(m, run, service))
}

// networksChanged is why Compose may make one of the networks keys again, "" when each is as the
// last start that came up ran it: what takeNetworks read (prevNetworks). A record that does not
// read as this start's own does, an earlier Stowage's of one digest among them, tells nothing of
// any network.
func (in *Installer) networksChanged(run stackRun, keys []string) string {
	if in.prevNetworksErr != nil {
		return fmt.Sprintf("the record of the stack's networks cannot be read (%v)", in.prevNetworksErr)
	}
	if in.prevNetworks == "" {
		return "no start that came up recorded the stack's networks"
	}
	var prev map[string]string
	if err := json.Unmarshal([]byte(in.prevNetworks), &prev); err != nil {
		return "the record of the stack's networks is not in this release's form"
	}
	for _, n := range keys {
		if d := run.networks[n]; d == "" || prev[n] != d {
			return "this start makes or changes the network " + n + ", which it or a service it depends on joins"
		}
	}
	return ""
}

// runService is what startFirst reads of a service as the start runs it.
type runService struct {
	ContainerName string                   `json:"container_name"`
	MacAddress    string                   `json:"mac_address"`
	NetworkMode   string                   `json:"network_mode"`
	Pid           string                   `json:"pid"`
	Ipc           string                   `json:"ipc"`
	VolumesFrom   []string                 `json:"volumes_from"`
	Links         []string                 `json:"links"`
	ExternalLinks []string                 `json:"external_links"`
	Ports         []any                    `json:"ports"`
	Networks      map[string]*fixedAddress `json:"networks"`
}

// joiner is a service that joins service's namespaces (network_mode, pid or ipc
// service:<service>, or container: its container's name in project, <project>-<service>-<n> or
// its compatibility name with _) or
// mounts its volumes (volumes_from: <service>, service:<service> or its container, with :ro or :rw)
// or links to it (links: <service>[:alias], or external_links: its container[:alias]), "" when
// none: the overlap would remove them with its old container. A container of the engine
// that joins it is joinedContainer's to tell.
func joiner(services map[string]runService, service, project string) string {
	own := func(v string) bool {
		if v == "service:"+service {
			return true
		}
		if project == "" {
			return false
		}
		for _, sep := range []string{"-", "_"} { // Compose's name, and its compatibility one
			if n, ok := strings.CutPrefix(v, "container:"+project+sep+service+sep); ok && n != "" && strings.Trim(n, "0123456789") == "" {
				return true
			}
		}
		return false
	}
	for _, n := range sortedKeys(services) {
		if n == service {
			continue
		}
		o := services[n]
		if own(o.NetworkMode) || own(o.Pid) || own(o.Ipc) {
			return n
		}
		for _, v := range o.VolumesFrom {
			if v = lint.VolumesFromSource(v); v == service || own(v) {
				return n
			}
		}
		for _, v := range o.Links {
			if v == service || strings.HasPrefix(v, service+":") {
				return n
			}
		}
		for _, v := range o.ExternalLinks {
			if target, _, _ := strings.Cut(strings.TrimPrefix(v, "/"), ":"); own("container:" + target) {
				return n
			}
		}
	}
	return ""
}

// joinsFormat renders what a container of the engine joins, as joins reads it.
const joinsFormat = "{{.Id}}|{{.Name}}|{{.HostConfig.NetworkMode}}|{{.HostConfig.PidMode}}|{{.HostConfig.IpcMode}}|{{range .HostConfig.VolumesFrom}}{{.}},{{end}}|{{range .HostConfig.Links}}{{.}},{{end}}{{range .NetworkSettings.Networks}}{{range .Links}}{{.}},{{end}}{{end}}"

// joinedContainer is a container of the engine (running or not) that joins old's namespaces,
// mounts its volumes or links to it, as the engine records them (container:<ID>, its name, or a
// prefix of its ID no container is named), "" when none: the overlap would remove them with old. A
// container gone since the listing is none; any other that does not read fails the start.
func (e *engineRead) joinedContainer(ctx context.Context, old container) (string, error) {
	if err := e.list(ctx); err != nil {
		return "", err
	}
	if e.joins == nil {
		out, err := e.in.inspectHeld(ctx, joinsFormat, e.ids)
		if err != nil {
			return "", fmt.Errorf("reading the engine's containers: %w", err)
		}
		e.joins = [][]string{}
		for line := range strings.Lines(string(out)) {
			f := strings.Split(strings.TrimSpace(line), "|")
			if len(f) != 7 {
				return "", fmt.Errorf("reading the engine's containers: %q", line)
			}
			e.joins = append(e.joins, f)
		}
	}
	names := map[string]bool{}
	for _, f := range e.joins {
		names[strings.TrimPrefix(f[1], "/")] = true
	}
	name := strings.TrimPrefix(old.Name, "/")
	// As Docker resolves a reference: its ID, then a name, then a prefix of an ID.
	of := func(v string) bool {
		v = strings.TrimPrefix(lint.VolumesFromSource(v), "container:")
		return v != "" && (v == old.ID || v == name || !names[v] && strings.HasPrefix(old.ID, v))
	}
	for _, f := range e.joins {
		if f[0] == old.ID {
			continue
		}
		if slices.ContainsFunc(f[2:5], func(v string) bool { return strings.HasPrefix(v, "container:") && of(v) }) ||
			slices.ContainsFunc(list(f[5]), of) ||
			slices.ContainsFunc(list(f[6]), func(l string) bool { target, _, _ := strings.Cut(l, ":"); return of(strings.TrimPrefix(target, "/")) }) {
			return strings.TrimPrefix(f[1], "/"), nil
		}
	}
	return "", nil
}

// fixedNet reports whether a service fixes its address on any of its networks.
func fixedNet(nets map[string]*fixedAddress) bool {
	for _, a := range nets {
		if a.fixed() {
			return true
		}
	}
	return false
}

// fixedAddress is what a service fixes of its container on a network, which two containers cannot
// hold at once.
type fixedAddress struct {
	IPv4 string `json:"ipv4_address"`
	IPv6 string `json:"ipv6_address"`
	MAC  string `json:"mac_address"`
}

func (a *fixedAddress) fixed() bool { return a != nil && (a.IPv4 != "" || a.IPv6 != "" || a.MAC != "") }

// gone is the engine's answer on a container it no longer holds.
var gone = regexp.MustCompile(`(?i)no such (object|container)`)

// list is a list an inspect template renders as {{range}}{{.}},{{end}}.
func list(v string) []string { return strings.FieldsFunc(v, func(r rune) bool { return r == ',' }) }

// anonymous is the name the engine gives a volume no one named: a container's own, which only a
// recreate hands on to its next container.
var anonymous = regexp.MustCompile(`^[0-9a-f]{64}$`)

// container is what an overlap reads of a service's container.
type container struct {
	ID, Name, State, Exit, Health, Hash, Image string
	Volumes                                    []string
}

// serving reports whether c serves as its service runs it: running, healthy when it has a
// healthcheck; a one-shot (done: its dependents wait for it to complete) once it exited 0.
func (c container) serving(done bool) bool {
	if done {
		return c.State == "exited" && c.Exit == "0"
	}
	return c.State == "running" && (c.Health == "" || c.Health == "healthy")
}

// containerFormat renders a container as containers reads it. A container without a healthcheck
// has no State.Health: read through index, which renders nothing for a key the inspected object
// lacks, where a field reference fails the template.
const containerFormat = "{{.Id}}|{{.Name}}|{{.State.Status}}|{{.State.ExitCode}}|{{with index .State \"Health\"}}{{.Status}}{{end}}|{{index .Config.Labels \"" + hashLabel + "\"}}|{{.Image}}|{{range .Mounts}}{{if eq .Type \"volume\"}}{{.Name}},{{end}}{{end}}"

// containers reads service's containers (`ps --all`) and what each runs.
func (in *Installer) containers(ctx context.Context, environ []string, service string) ([]container, error) {
	out, err := in.O.Docker.Run(ctx, Cmd{Args: append(in.composeBase(), "ps", "--all", "--quiet", service), Env: environ})
	if err != nil {
		return nil, fmt.Errorf("listing its containers: %w", err)
	}
	ids := strings.Fields(string(out))
	if len(ids) == 0 {
		return nil, nil
	}
	return in.inspectContainers(ctx, ids...)
}

// inspectContainers reads the containers ids (containerFormat).
func (in *Installer) inspectContainers(ctx context.Context, ids ...string) ([]container, error) {
	out, err := in.O.Docker.Run(ctx, Cmd{Args: append([]string{"inspect", "--type", "container", "--format", containerFormat}, ids...)})
	if err != nil {
		return nil, fmt.Errorf("reading its containers: %w", err)
	}
	return parseContainers(out)
}

// parseContainers reads what containerFormat rendered, a container a line.
func parseContainers(out []byte) ([]container, error) {
	var cs []container
	for line := range strings.Lines(string(out)) {
		f := strings.Split(strings.TrimSpace(line), "|")
		if len(f) != 8 {
			return nil, fmt.Errorf("reading its containers: %q", line)
		}
		cs = append(cs, container{ID: f[0], Name: f[1], State: f[2], Exit: f[3], Health: f[4], Hash: f[5], Image: f[6], Volumes: list(f[7])})
	}
	return cs, nil
}

// inspectHeld inspects the containers ids by format, a line each, but those the engine no longer
// holds: one removed since it was listed fails the whole inspection, which is run again without
// the ones its error names. Any other error is returned.
func (in *Installer) inspectHeld(ctx context.Context, format string, ids []string) ([]byte, error) {
	for len(ids) > 0 {
		out, err := in.O.Docker.Run(ctx, Cmd{Args: append([]string{"inspect", "--type", "container", "--format", format}, ids...)})
		if err == nil {
			return out, nil
		}
		var missing []string
		for line := range strings.Lines(err.Error()) {
			if gone.MatchString(line) {
				missing = append(missing, line)
			}
		}
		held := slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
			return slices.ContainsFunc(missing, func(line string) bool { return strings.Contains(line, id) })
		})
		if len(held) == len(ids) {
			return nil, err
		}
		ids = held
	}
	return nil, nil
}

// engineRead is what a start reads once for all its start-first services: the digest of each
// service's configuration and its image's ID, which nothing of the start changes, and a snapshot
// of the engine's containers. The snapshot serves until an overlap runs (stale): the overlap
// replaces a container others depend on, and waits as long as its app takes to be healthy, while
// a dependency can fail or a container join another's. The next service then takes a new one.
type engineRead struct {
	in       *Installer
	environ  []string
	m        *composeModel
	services map[string]bool   // the start-first services and those they depend on
	hashes   map[string]string // by service
	images   map[string]string // by reference; one the batch did not give is read alone (imageID)

	listed     bool
	ids        []string               // every container of the engine
	containers map[string][]container // by service, of services
	joins      [][]string             // joinsFormat's fields of ids, nil until read
}

// readEngine reads the digests of names' and their dependencies' services, before any snapshot:
// what the snapshot tells is then as fresh as it can be when an overlap follows.
func (in *Installer) readEngine(ctx context.Context, environ []string, m *composeModel, names []string) (*engineRead, error) {
	e := &engineRead{in: in, environ: environ, m: m, services: map[string]bool{}, hashes: map[string]string{}, images: map[string]string{}}
	for _, name := range names {
		e.services[name] = true
		for d := range dependencies(m, name) {
			e.services[d] = true
		}
	}
	out, err := in.O.Docker.Run(ctx, Cmd{Args: append(in.composeBase(), "config", "--hash", "*"), Env: environ})
	if err != nil {
		return nil, fmt.Errorf("the digests of the services' configurations: %w", err)
	}
	for line := range strings.Lines(string(out)) {
		if name, hash, ok := strings.Cut(strings.TrimSpace(line), " "); ok {
			e.hashes[name] = hash
		}
	}
	var refs []string
	for _, name := range sortedKeys(e.services) {
		if ref := m.Services[name].Image; ref != "" && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	if len(refs) == 0 {
		return e, nil
	}
	// One the engine does not hold fails the batch, and is an error only for a service that has a
	// container: each is then read as it is asked for.
	if out, err = in.O.Docker.Run(ctx, Cmd{Args: append([]string{"image", "inspect", "--format", "{{.Id}}"}, refs...)}); err == nil {
		if ids := strings.Fields(string(out)); len(ids) == len(refs) {
			for i, ref := range refs {
				e.images[ref] = ids[i]
			}
		}
	}
	return e, nil
}

// imageID is the ID of the image ref names.
func (e *engineRead) imageID(ctx context.Context, ref string) (string, error) {
	if id := e.images[ref]; id != "" {
		return id, nil
	}
	out, err := e.in.O.Docker.Run(ctx, Cmd{Args: []string{"image", "inspect", "--format", "{{.Id}}", ref}})
	if err != nil {
		return "", err
	}
	e.images[ref] = strings.TrimSpace(string(out))
	return e.images[ref], nil
}

// list takes the snapshot when there is none: the engine's containers, and what each of the
// services' runs, a container as `docker compose ps --all` gives it (its project, its service, a
// configuration's digest). One removed meanwhile is none.
func (e *engineRead) list(ctx context.Context) error {
	if e.listed {
		return nil
	}
	if e.m.Name == "" {
		return errNoProject // an empty name would match a container without the label
	}
	format := `{{.ID}}|{{if and (.Label "` + hashLabel + `") (eq (.Label "com.docker.compose.project") ` + strconv.Quote(e.m.Name) + `)}}{{.Label "com.docker.compose.service"}}{{end}}`
	out, err := e.in.O.Docker.Run(ctx, Cmd{Args: []string{"ps", "--all", "--no-trunc", "--format", format}})
	if err != nil {
		return fmt.Errorf("listing the engine's containers: %w", err)
	}
	var ids, own []string
	service := map[string]string{} // by container
	for line := range strings.Lines(string(out)) {
		if line = strings.TrimSpace(line); line == "" {
			continue // an engine without containers
		}
		id, name, ok := strings.Cut(line, "|")
		if !ok || id == "" {
			return fmt.Errorf("listing the engine's containers: %q", line)
		}
		ids = append(ids, id)
		if e.services[name] {
			own = append(own, id)
			service[id] = name
		}
	}
	if out, err = e.in.inspectHeld(ctx, containerFormat, own); err != nil {
		return fmt.Errorf("reading the stack's containers: %w", err)
	}
	cs, err := parseContainers(out)
	if err != nil {
		return err
	}
	e.ids, e.joins, e.containers = ids, nil, map[string][]container{}
	for _, c := range cs {
		e.containers[service[c.ID]] = append(e.containers[service[c.ID]], c)
	}
	e.listed = true
	return nil
}

// stale drops the snapshot: the next read takes a new one.
func (e *engineRead) stale() { e.listed = false }

// of are service's containers, and whether each runs it as this start does: its configuration's
// digest and its image. None is changed: the start makes them.
func (e *engineRead) of(ctx context.Context, service string) (cs []container, same bool, err error) {
	if err := e.list(ctx); err != nil {
		return nil, false, err
	}
	cs = e.containers[service]
	if len(cs) == 0 {
		return nil, false, nil
	}
	want := e.hashes[service]
	if want == "" {
		return nil, false, errors.New("its configuration's digest: docker compose config --hash gives none")
	}
	ref := e.m.Services[service].Image
	image, err := e.imageID(ctx, ref)
	if err != nil {
		return nil, false, fmt.Errorf("its image %s: %w", ref, err)
	}
	for _, c := range cs {
		if c.Hash != want || c.Image != image {
			return cs, false, nil
		}
	}
	return cs, true, nil
}

// dependencies are the services service depends on, theirs included, each true when every service
// of them that depends on it waits for it to complete (condition: service_completed_successfully):
// a one-shot, done once it exited 0.
func dependencies(m *composeModel, service string) map[string]bool {
	deps := map[string]bool{}
	var walk func(string)
	walk = func(s string) {
		for d, on := range m.Services[s].DependsOn {
			if _, ok := m.Services[d]; !ok || d == service {
				continue
			}
			cond, _ := on.(map[string]any)
			done := cond["condition"] == "service_completed_successfully"
			if prev, was := deps[d]; was {
				deps[d] = prev && done
				continue
			}
			deps[d] = done
			walk(d)
		}
	}
	walk(service)
	return deps
}

// dependencyOrder is names with each after the ones it depends on (dependencies), else in name
// order: a start-first service is overlapped once the start-first services it depends on are.
func dependencyOrder(m *composeModel, names []string) []string {
	var out []string
	done := map[string]bool{}
	var visit func(string)
	visit = func(n string) {
		if done[n] {
			return
		}
		done[n] = true
		for _, d := range sortedKeys(dependencies(m, n)) {
			if slices.Contains(names, d) {
				visit(d)
			}
		}
		out = append(out, n)
	}
	for _, n := range names {
		visit(n)
	}
	return out
}

// overlap replaces service's one container when it differs from what this start runs (its
// configuration's digest, or its image): the new container is started beside it (`up --wait
// --no-deps`: running, healthy when it has a healthcheck), then the old one stops, its
// stop_grace_period the drain, and is removed. A new container that does not become healthy is
// removed and the old one serves on: the start fails. The stack's start replaces it stop-first
// when the overlap cannot keep it serving or would start it against what this start changes:
// several containers, one not running or not healthy, an anonymous volume (which the new container
// would not get), a dependency the start makes, changes or finds not serving, or why startFirst
// gives.
func (in *Installer) overlap(ctx context.Context, eng *engineRead, service, why string) error {
	stopFirst := func(why string) error {
		in.O.logf("services.%s.update: %s, so this start replaces it stop-first", service, why)
		return nil
	}
	environ, m := eng.environ, eng.m
	cs, same, err := eng.of(ctx, service)
	if err != nil {
		return fmt.Errorf("services.%s: %w", service, err)
	}
	switch {
	case len(cs) == 0:
		return nil // none: the stack's start makes it
	case same:
		return nil // the stack's start leaves it as it is
	case why != "":
		return stopFirst(why)
	case len(cs) > 1:
		return stopFirst(fmt.Sprintf("it has %d containers", len(cs)))
	case cs[0].State != "running":
		return stopFirst("its container is not running")
	case !cs[0].serving(false):
		return stopFirst("its container is not healthy")
	}
	for _, v := range cs[0].Volumes {
		if anonymous.MatchString(v) {
			return stopFirst("it has an anonymous volume, which only a recreate keeps")
		}
	}
	deps := dependencies(m, service)
	for _, d := range sortedKeys(deps) {
		dcs, ok, err := eng.of(ctx, d)
		if err != nil {
			return fmt.Errorf("services.%s: %w", d, err)
		}
		for _, c := range dcs {
			ok = ok && c.serving(deps[d])
		}
		if !ok {
			return stopFirst("this start makes or changes its dependency " + d + ", or finds it not serving")
		}
	}
	if j, err := eng.joinedContainer(ctx, cs[0]); err != nil {
		return fmt.Errorf("services.%s: %w", service, err)
	} else if j != "" {
		return stopFirst("the container " + j + " joins its container's namespaces, mounts its volumes or links to it")
	}
	old := cs[0].ID
	eng.stale()
	if signalled, err := in.startBeside(ctx, environ, m.Name, service, old); err != nil {
		var before beforeUp
		switch {
		case errors.Is(err, errNoHandoff):
			return stopFirst("its old container does not mount the update_socket volume (no socket to hand over)")
		case errors.As(err, &before):
			// Nothing changed yet: the old container serves on, the start fails (a cancelled one
			// as cancelled).
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("services.%s: before its new container starts, which it does not: %w", service, before.err)
		}
		declined := errors.Is(err, errDeclined)
		serves := "which serves on"
		if signalled {
			serves = "which was sent " + in.R.Spec.Services[service].UpdateSignal + " (update_signal) and serves on as far as the app keeps serving after it"
		}
		failed := fmt.Errorf("services.%s: its new container did not become healthy beside the old one, %s: %w", service, serves, err)
		if declined {
			failed = fmt.Errorf("services.%s: its new container declined the overlap (exit status %d, update_decline_status), and the old one serves on", service, *in.R.Spec.Services[service].UpdateDeclineStatus)
		}
		now, lerr := in.containers(ctx, environ, service)
		if lerr != nil {
			return fmt.Errorf("%w (removing the new one: %v)", failed, lerr)
		}
		var lines []string
		removed := true
		news := slices.DeleteFunc(slices.Clone(now), func(c container) bool { return c.ID == old })
		for _, c := range news {
			// Its log goes with it: what it said before it failed is the error's.
			if !declined {
				if l := in.lastLines(ctx, c.ID, environ); l != "" {
					if len(news) > 1 {
						l = "  " + c.ID + ":\n" + l
					}
					lines = append(lines, l)
				}
			}
			if _, rerr := in.O.Docker.Run(ctx, Cmd{Args: []string{"rm", "--force", c.ID}}); rerr != nil {
				removed = false
				if declined {
					return fmt.Errorf("%w: removing the new container %s: %v", failed, c.ID, rerr)
				}
				in.O.logf("warning: services.%s: the failed new container %s stays: %v", service, c.ID, rerr)
			}
		}
		if declined {
			return stopFirst(fmt.Sprintf("its new container declined the overlap (exit status %d, update_decline_status)", *in.R.Spec.Services[service].UpdateDeclineStatus))
		}
		if len(lines) == 0 {
			return failed // nothing quoted: compose's logs are still where to look
		}
		if !removed {
			// One stays, its whole log in compose's: the start's pointer holds.
			return fmt.Errorf("%w; its last lines (docker logs --tail %d), a new container left (see the warning):\n%s", failed, successorLines, strings.Join(lines, "\n"))
		}
		return successorFailed{fmt.Errorf("%w; its last lines (docker logs --tail %d), the container removed:\n%s", failed, successorLines, strings.Join(lines, "\n"))}
	}
	if _, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"stop", old}}); err != nil {
		return fmt.Errorf("services.%s: stopping its old container: %w", service, err)
	}
	if _, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"rm", old}}); err != nil {
		return fmt.Errorf("services.%s: removing its old container: %w", service, err)
	}
	in.O.logf("services.%s: the new container is healthy, the old one stopped", service)
	return nil
}

// overlapPoll is how often startBeside reads the new container's health.
var overlapPoll = 500 * time.Millisecond

// readyWait is how long startBeside waits for the new container to write its update_ready file.
var readyWait = 10 * time.Minute

// startBeside starts service's new container beside its old one (never with Compose's --wait) and
// returns once the new one serves: running, healthy when it has a healthcheck, read until then,
// or until it is unhealthy or no longer running (an error); one its restart policy restarts is
// read on until readyWait has passed (then an error). With update_signal, the old one is sent the
// signal once the new one runs (signalled) and, with update_ready, once it wrote that file in
// update_socket: one that differs from what the directory held before it started, read through
// the old container (within readyWait, else an error, the old one never signalled). A new
// container that ends, or restarts, with update_decline_status before the signal is errDeclined. Before the new container is made: with update_socket and update_signal,
// an old container that does not mount the update volume is errNoHandoff, and a read of where it
// does, or of its ready file, that fails is a beforeUp: the caller replaces the service stop-first
// on the one, and fails the start on the other, nothing to remove either way.
func (in *Installer) startBeside(ctx context.Context, environ []string, project, service, old string) (signalled bool, err error) {
	svc := in.R.Spec.Services[service]
	signal := svc.UpdateSignal
	// Never `--wait`: the loop below is the one judge of the new container, whatever its keys.
	up := append(in.composeBase(), "up", "--detach", "--no-deps", "--no-recreate", "--pull", "never", "--scale", service+"=2", service)
	// The ready file as the shared volume holds it before the new container starts (an earlier
	// overlap's, or none), read where the old container mounts the volume (an earlier release's
	// update_socket may be another directory): the new container's is one that differs.
	file := path.Join(svc.UpdateSocket, svc.UpdateReady)
	var before readyStamp
	var had bool
	if svc.UpdateSocket != "" && signal != "" {
		// The signal asks the old container to hand its sockets over in the volume: one that does
		// not mount it has none to hand.
		dir, mounted, err := in.updateMount(ctx, old, updateVolumeName(project, service))
		if err != nil {
			return false, beforeUp{fmt.Errorf("reading where its old container mounts its update_socket volume: %w", err)}
		}
		if !mounted {
			return false, errNoHandoff
		}
		if svc.UpdateReady != "" {
			at := path.Join(dir, svc.UpdateReady)
			if before, had, err = in.readyFile(ctx, old, at); err != nil {
				return false, beforeUp{fmt.Errorf("reading %s (update_ready) through its old container: %w", at, err)}
			}
		}
	}
	in.O.logf("services.%s: start-first: the new container starts beside the old one", service)
	if _, err := in.onNetworks(ctx, Cmd{Args: up, Env: environ, Stream: in.O.Log}); err != nil {
		return false, err
	}
	cs, err := in.containers(ctx, environ, service)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(cs, func(c container) bool { return c.ID != old })
	if i < 0 {
		return false, errors.New("no new container beside the old one")
	}
	c := cs[i]
	ready := svc.UpdateReady == ""
	var unread error
	deadline := time.Now().Add(readyWait)
	for {
		switch {
		case c.State == "restarting":
			// Its restart policy runs it again: a decline before the signal is one, else the
			// container is judged again until the deadline.
			if !signalled && declines(svc, c) {
				return false, errDeclined
			}
			if time.Now().After(deadline) {
				return signalled, fmt.Errorf("its new container %s keeps restarting (exit code %s) after %s", c.Name, c.Exit, readyWait)
			}
		case c.State != "running" && c.State != "created":
			if !signalled && declines(svc, c) {
				return false, errDeclined
			}
			return signalled, fmt.Errorf("its new container %s is %s (exit code %s)", c.Name, c.State, c.Exit)
		case c.Health == "unhealthy":
			return signalled, fmt.Errorf("its new container %s is unhealthy", c.Name)
		case c.State == "running" && signal != "" && !signalled:
			if !ready {
				now, there, err := in.readyFile(ctx, c.ID, file)
				unread, ready = err, there && (!had || now != before)
				if !ready {
					if time.Now().After(deadline) {
						msg := fmt.Sprintf("its new container %s did not write %s (update_ready) within %s: the directory must be writable by the container's user (a volume made before keeps its owner)", c.Name, file, readyWait)
						if unread != nil {
							msg += fmt.Sprintf(" (%v)", unread)
						}
						return false, errors.New(msg)
					}
					break // read again after a poll
				}
				in.O.logf("services.%s: the new container wrote %s (update_ready)", service, file)
			}
			if _, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"kill", "--signal", signal, old}}); err != nil {
				return false, fmt.Errorf("sending %s to its old container: %w", signal, err)
			}
			in.O.logf("services.%s: the new container runs: %s sent to the old one (update_signal)", service, signal)
			signalled = true
			continue // judged again as read: one without a healthcheck serves at once
		case c.serving(false):
			return signalled, nil
		}
		select {
		case <-ctx.Done():
			return signalled, ctx.Err()
		case <-time.After(overlapPoll):
		}
		now, err := in.inspectContainers(ctx, c.ID)
		if err != nil || len(now) != 1 {
			return signalled, cmp.Or(err, fmt.Errorf("its new container %s is gone", c.Name))
		}
		c = now[0]
	}
}

// errDeclined is startBeside's when the new container exits with its service's
// update_decline_status before the old one was signalled.
var errDeclined = errors.New("the new container declined the overlap")

// successorLines are the lines of a failed new container's log its error quotes, and
// successorBytes their most, the last kept.
const (
	successorLines = 20
	successorBytes = 4096
)

// successorFailed is a start-first service's failed new container, removed: its error quotes its
// log, which `docker compose logs` no longer shows.
type successorFailed struct{ err error }

func (s successorFailed) Error() string { return s.err.Error() }
func (s successorFailed) Unwrap() error { return s.err }

// minMasked is the shortest value maskSecrets hides: a shorter one would rewrite ordinary
// characters all through a log, and a value that short is no secret worth hiding.
const minMasked = 4

// maskSecrets is text with every value environ gives a secret of the install shown as
// <redacted>, the longest first: a secret input of the mode environ records (the front's own
// among them, such as the Cloudflare token: inputList), a generated secret and its rotation's
// variables. A container's or Compose's output quoted into an error never shows one.
func (in *Installer) maskSecrets(text string, environ []string) string {
	if len(environ) == 0 {
		return text // no value to hide
	}
	get := environLookup(environ)
	keys := map[string]bool{}
	for _, i := range in.inputList(get("STOWAGE_TLS_MODE")) {
		if i.Secret {
			keys[i.Key] = true
		}
	}
	for _, sec := range in.secrets() {
		keys[sec.Key] = true
		if sec.Rotation {
			keys[NextVar(sec.Key)], keys[PreviousVar(sec.Key)], keys[AcceptedVar(sec.Key)] = true, true, true
		}
	}
	var values []string
	for _, kv := range environ {
		if k, v, _ := strings.Cut(kv, "="); keys[k] && len(v) >= minMasked {
			values = append(values, v)
		}
	}
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, v := range values {
		text = strings.ReplaceAll(text, v, "<redacted>")
	}
	return text
}

// successorLogWait bounds the read of a failed new container's log.
var successorLogWait = 10 * time.Second

// lastLines are the last lines container id wrote (stdout and stderr, as docker logs merges them),
// each indented, at most successorBytes (cut at a line where one fits), a control character but a
// tab shown as ?, the install's secrets environ gives masked (maskSecrets); "" when there are none
// or the read fails (its stderr is docker's, not the container's).
func (in *Installer) lastLines(ctx context.Context, id string, environ []string) string {
	ctx, cancel := context.WithTimeout(ctx, successorLogWait)
	defer cancel()
	var b bytes.Buffer
	ret, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"logs", "--tail", strconv.Itoa(successorLines), id}, Stream: &b})
	if err != nil {
		return ""
	}
	out := bytes.TrimRight(append(ret, b.Bytes()...), "\r\n") // a Stream takes both streams; a tool may return them instead
	// Masked whole, before the cut below could keep a secret's tail alone.
	out = []byte(in.maskSecrets(string(out), environ))
	if n := len(out); n > successorBytes {
		atLine := out[n-successorBytes-1] == '\n'
		out = out[n-successorBytes:]
		if i := bytes.IndexByte(out, '\n'); !atLine && i >= 0 {
			out = out[i+1:]
		}
		for len(out) > 0 && !utf8.RuneStart(out[0]) {
			out = out[1:]
		}
	}
	text := strings.Map(func(r rune) rune {
		if r == '\r' {
			return -1
		}
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.In(r, unicode.Zl, unicode.Zp)) {
			return '?'
		}
		return r
	}, strings.ToValidUTF8(string(out), "?"))
	if strings.TrimSpace(text) == "" {
		return ""
	}
	return "  | " + strings.ReplaceAll(text, "\n", "\n  | ")
}

// declines tells whether c, a new container of an overlap of svc, ended declining it: exited
// with update_decline_status, or restarting after it (its restart policy's; the engine keeps the
// exit code until it runs again).
func declines(svc spec.Service, c container) bool {
	return svc.UpdateDeclineStatus != nil && (c.State == "exited" || c.State == "restarting") && c.Exit == strconv.Itoa(*svc.UpdateDeclineStatus)
}

// errNoHandoff is startBeside's when, with update_signal, the old container does not mount the
// service's update_socket volume: it has no socket to hand over, nor a ready file to tell an
// earlier one by.
var errNoHandoff = errors.New("its old container does not mount the update_socket volume")

// beforeUp is an error of startBeside's before the new container is made: the old one serves on,
// and there is nothing to remove.
type beforeUp struct{ err error }

func (b beforeUp) Error() string { return b.err.Error() }
func (b beforeUp) Unwrap() error { return b.err }

// updateMount is where the container id mounts the volume of that name (the service's update
// volume as Compose names it, <project>_<UpdateVolume>); mounted false when it does not.
func (in *Installer) updateMount(ctx context.Context, id, volume string) (dir string, mounted bool, err error) {
	out, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"inspect", "--type", "container", "--format", "{{json .Mounts}}", id}})
	if err != nil {
		return "", false, err
	}
	var mounts []struct {
		Type, Name, Destination string
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &mounts); err != nil {
		return "", false, fmt.Errorf("its mounts: %w", err)
	}
	for _, mt := range mounts {
		if mt.Type == "volume" && mt.Name == volume {
			return mt.Destination, true, nil
		}
	}
	return "", false, nil
}

// readyStamp is what tells one ready file from another: its time as the engine's archive keeps it
// (whole seconds), its size and the digest of its content.
type readyStamp struct {
	mod  time.Time
	size int64
	sum  [sha256.Size]byte
}

// readyFile reads file in the container id through its directory's archive (`docker cp`, which
// needs nothing in the image): its stamp, there false when the archive does not list it.
func (in *Installer) readyFile(ctx context.Context, id, file string) (st readyStamp, there bool, err error) {
	// The directory's archive, which lists the file when it is there: a missing file is told by
	// the archive, never by an engine's wording of a failed copy. The engine's archive leaves the
	// sockets out, so it holds the ready file and what else the app writes there, bounded.
	dir := path.Dir(file)
	b := &boundedBuffer{max: maxReadyFile + 64<<10}
	ret, err := in.O.Docker.Run(ctx, Cmd{Args: []string{"cp", id + ":" + dir, "-"}, Stdout: b})
	if b.over || len(ret) > b.max {
		return readyStamp{}, false, fmt.Errorf("update_ready %s, with what %s holds beside it, is over %d bytes in the container: the directory holds the sockets handed over and a small file the new container writes", file, dir, maxReadyFile)
	}
	if err != nil {
		return readyStamp{}, false, err
	}
	name := path.Join(path.Base(dir), path.Base(file))
	r := tar.NewReader(bytes.NewReader(append(ret, b.buf.Bytes()...))) // a tool may return stdout instead
	for {
		h, err := r.Next()
		if err == io.EOF {
			return readyStamp{}, false, nil
		}
		if err != nil {
			return readyStamp{}, false, fmt.Errorf("reading %s: %w", dir, err)
		}
		if path.Clean(h.Name) != name {
			continue
		}
		if h.Typeflag != tar.TypeReg {
			what := "not a regular file"
			switch h.Typeflag {
			case tar.TypeDir:
				what = "a directory"
			case tar.TypeSymlink:
				what = "a symbolic link"
			}
			return readyStamp{}, false, fmt.Errorf("update_ready %s is %s in the container: it must be a regular file the new container writes", file, what)
		}
		if h.Size > maxReadyFile {
			return readyStamp{}, false, fmt.Errorf("update_ready %s is over %d bytes in the container: it must be a small file the new container writes", file, maxReadyFile)
		}
		d := sha256.New()
		if _, err := io.Copy(d, r); err != nil {
			return readyStamp{}, false, fmt.Errorf("reading %s: %w", file, err)
		}
		st = readyStamp{mod: h.ModTime.UTC(), size: h.Size}
		copy(st.sum[:], d.Sum(nil))
		return st, true, nil
	}
}

// maxReadyFile bounds an update_ready file readyFile reads.
const maxReadyFile = 1 << 20

// boundedBuffer holds at most max bytes written to it; a write past them fails (over), which
// stops the command writing.
type boundedBuffer struct {
	buf  bytes.Buffer
	max  int
	over bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		b.over = true
		return 0, errors.New("over the bound")
	}
	return b.buf.Write(p)
}

// takeNetworks reads the networks' record into the start (prevNetworks, prevNetworksErr when it
// cannot be read) and removes it, before the start changes anything: only a start that comes up
// writes it again (recordNetworks), or one that fails having moved no network puts it back
// (keepNetworks). One it cannot remove fails the start there.
func (in *Installer) takeNetworks() error {
	in.prevNetworks, in.prevNetworksErr = "", nil
	raw, err := os.ReadFile(in.path(NetworksFile))
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil
	case err != nil:
		in.prevNetworksErr = err
	default:
		in.prevNetworks = strings.TrimSpace(string(raw))
	}
	if err := os.Remove(in.path(NetworksFile)); err != nil {
		var pe *os.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return fmt.Errorf("%s, the record of the stack's networks, cannot be removed (%v): remove it, or a start that fails would leave it for a later one to trust", in.path(NetworksFile), err)
	}
	return nil
}

// keepNetworks puts back the record takeNetworks read, when the start changed no network.
func (in *Installer) keepNetworks() {
	if in.prevNetworks == "" {
		return
	}
	if err := writeAtomic(in.path(NetworksFile), strings.NewReader(in.prevNetworks+"\n"), 0o644, nil); err != nil {
		in.O.logf("warning: the record of the stack's networks is gone (%v): the next start replaces its start-first services stop-first", err)
	}
}

// recordNetworks records the digests of the networks the start that came up ran (NetworksFile);
// takeNetworks removed the last one, so a write that fails leaves none.
func (in *Installer) recordNetworks() error {
	if in.networks == "" {
		return nil
	}
	return writeAtomic(in.path(NetworksFile), strings.NewReader(in.networks+"\n"), 0o644, nil)
}
