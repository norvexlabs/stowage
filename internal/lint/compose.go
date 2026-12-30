package lint

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/docker/go-units"
	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/spec"
)

// VarRef is one interpolation in the compose file: `${NAME}`, `${NAME<op>word}` or `$NAME`.
type VarRef struct {
	Name string
	// HasDefault is set for `${VAR:-x}` / `${VAR-x}`: compose never fails on it unset.
	HasDefault bool
	// Op is ":-", "-", ":?", "?", ":+", "+" or ""; Default is the word after it, as written
	// (it may itself hold interpolations, which are reported as their own VarRefs).
	Op      string
	Default string
	Line    int
}

// Compose is what the linter needs from the project's compose file.
type Compose struct {
	TopLevel map[string]any
	Services map[string]Service
	Vars     []VarRef
}

// Service is the part of a compose service the linter reads.
type Service struct {
	Image    string   `yaml:"image"`
	Build    any      `yaml:"build"`
	Profiles []string `yaml:"profiles"`
	// Extends is `extends: base` or `extends: {service: base, file: …}`; after inherit, Profiles,
	// Ports, Volumes and Devices hold the base's too, and NetworkMode is the base's unless set.
	Extends     any    `yaml:"extends"`
	Ports       any    `yaml:"ports"`
	Volumes     any    `yaml:"volumes"`
	Devices     any    `yaml:"devices"`
	NetworkMode string `yaml:"network_mode"`
	Networks    any    `yaml:"networks"`
	// ContainerName, MacAddress, Healthcheck, Ipc and VolumesFrom are what an overlapping start reads
	// (services.<name>.update).
	ContainerName string `yaml:"container_name"`
	MacAddress    string `yaml:"mac_address"`
	// NetworksFrom is the extends base its networks come from when it declares none itself.
	NetworksFrom string `yaml:"-"`
	Ipc          string `yaml:"ipc"`
	// DependsOn is the long form's map (a service: its condition and restart); the short list
	// waits for nothing a one-shot writes.
	DependsOn   any `yaml:"depends_on"`
	VolumesFrom any `yaml:"volumes_from"`
	Links       any `yaml:"links"`
	ExtLinks    any `yaml:"external_links"`
	// OwnVolumesFrom, OwnLinks and OwnExtLinks are its own lists, before extends joins its base's.
	OwnVolumesFrom, OwnLinks, OwnExtLinks any `yaml:"-"`
	// Restart is its restart policy (no, always, on-failure[:N], unless-stopped), nil when unset.
	Restart     any `yaml:"restart"`
	Healthcheck *struct {
		Disable any `yaml:"disable"`
		Test    any `yaml:"test"`
	} `yaml:"healthcheck"`
	// Privileged, CapAdd and Pid are what the service is given of the host's powers.
	Privileged any    `yaml:"privileged"`
	CapAdd     any    `yaml:"cap_add"`
	Pid        string `yaml:"pid"`
	// User is the user its containers run as: UID, UID:GID or a name of the image's.
	User any `yaml:"user"`
	// MemLimit, MemReservation, Scale and Deploy are what the service sets of its memory and its
	// number of containers.
	MemLimit       any `yaml:"mem_limit"`
	MemReservation any `yaml:"mem_reservation"`
	Scale          any `yaml:"scale"`
	// Environment is the service's `environment:`, a map or a list of KEY=VALUE; after inherit,
	// its own over its `extends` base's, as compose merges them (mergeEnv: one map).
	Environment any `yaml:"environment"`
	// Logging is the service's `logging:` (driver, options); after inherit, merged with its
	// `extends` base's as compose merges it (mergeLogging).
	Logging any `yaml:"logging"`
	Deploy  struct {
		Replicas any `yaml:"replicas"`
		// RestartPolicy is Compose's other restart key, deploy.restart_policy.
		RestartPolicy any `yaml:"restart_policy"`
		Resources     struct {
			Limits struct {
				Memory any `yaml:"memory"`
			} `yaml:"limits"`
			Reservations struct {
				Memory any `yaml:"memory"`
			} `yaml:"reservations"`
		} `yaml:"resources"`
	} `yaml:"deploy"`
}

// MemFloor is the least memory limit each of the service's containers gets whatever its share:
// the largest of the limits and reservations it writes as a literal size (one from a variable
// only a run knows), and its number of containers (scale, deploy.replicas; 1 when unset or from a
// variable).
func (s Service) MemFloor() (floor spec.Bytes, containers int) {
	for _, v := range []any{s.MemLimit, s.MemReservation, s.Deploy.Resources.Limits.Memory, s.Deploy.Resources.Reservations.Memory} {
		if b, ok := composeSize(v); ok {
			floor = max(floor, b)
		}
	}
	containers = 1
	for _, v := range []any{s.Scale, s.Deploy.Replicas} {
		n, ok := v.(int)
		if q, isText := v.(string); isText {
			var err error
			n, err = strconv.Atoi(q)
			ok = err == nil
		}
		if ok {
			containers = max(containers, n)
		}
	}
	return floor, containers
}

// composeSize reads a size as Compose does (go-units' RAMInBytes): a whole number of bytes, or
// text such as 512m or 1.5GB.
func composeSize(v any) (spec.Bytes, bool) {
	switch n := v.(type) {
	case int:
		return spec.Bytes(n), n >= 0
	case string:
		b, err := units.RAMInBytes(n)
		return spec.Bytes(b), err == nil && b >= 0
	}
	return 0, false
}

// inherit fills each service's image, build, network mode, privileged, pid and memory settings
// from the service it extends, where it sets none, and joins its profiles, ports, volumes, devices
// and cap_add with the base's, as compose does. It refuses an extends compose would resolve outside this file (a
// file the release does not carry), a service the file does not declare, and a cycle.
func (c *Compose) inherit() map[string]error {
	errs := map[string]error{}
	base := map[string]string{}
	for name, svc := range c.Services {
		var from string
		switch e := svc.Extends.(type) {
		case nil:
			continue
		case string:
			from = e
		case map[string]any:
			if _, ok := e["file"]; ok {
				errs[name] = errors.New("file: names another compose file, which the release does not carry: extend a service of this file")
				continue
			}
			from, _ = e["service"].(string)
		}
		switch _, ok := c.Services[from]; {
		case from == "":
			errs[name] = errors.New("expected a service name, or {service: <name>}")
		case !ok:
			errs[name] = fmt.Errorf("extends %q, which is not a service of this file", from)
		default:
			base[name] = from
		}
	}
	// A loop is reported once, on its first service in name order.
	for _, name := range sortedKeys(base) {
		path := []string{name}
		for from := base[name]; from != ""; from = base[from] {
			if i := slices.Index(path, from); i >= 0 {
				loop := path[i:]
				first := slices.Index(loop, slices.Min(loop))
				loop = append(slices.Clone(loop[first:]), loop[:first]...)
				errs[loop[0]] = fmt.Errorf("extends loops: %s", strings.Join(append(loop, loop[0]), " → "))
				for _, n := range loop {
					delete(base, n) // nothing inherits around a loop
				}
				break
			}
			path = append(path, from)
		}
	}
	var resolve func(name string) Service
	resolve = func(name string) Service {
		svc := c.Services[name]
		svc.OwnVolumesFrom, svc.OwnLinks, svc.OwnExtLinks = svc.VolumesFrom, svc.Links, svc.ExtLinks
		from, ok := base[name]
		if !ok {
			return svc // nothing to inherit, or an error its own extends reports
		}
		b := resolve(from)
		if svc.Image == "" {
			svc.Image = b.Image
		}
		if svc.Build == nil {
			svc.Build = b.Build
		}
		if svc.NetworkMode == "" {
			svc.NetworkMode = b.NetworkMode
		}
		if svc.Privileged == nil {
			svc.Privileged = b.Privileged
		}
		if svc.Pid == "" {
			svc.Pid = b.Pid
		}
		if svc.User == nil {
			svc.User = b.User
		}
		if svc.ContainerName == "" {
			svc.ContainerName = b.ContainerName
		}
		// Compose merges a healthcheck key by key: the service's own over its base's.
		if b.Healthcheck != nil {
			h := *b.Healthcheck
			if own := svc.Healthcheck; own != nil {
				if own.Disable != nil {
					h.Disable = own.Disable
				}
				if own.Test != nil {
					h.Test = own.Test
				}
			}
			svc.Healthcheck = &h
		}
		if svc.Ipc == "" {
			svc.Ipc = b.Ipc
		}
		if svc.Restart == nil {
			svc.Restart = b.Restart
		}
		if svc.Deploy.RestartPolicy == nil {
			svc.Deploy.RestartPolicy = b.Deploy.RestartPolicy
		}
		if svc.MacAddress == "" {
			svc.MacAddress = b.MacAddress
		}
		if svc.Networks == nil && b.Networks != nil {
			svc.NetworksFrom = cmp.Or(b.NetworksFrom, from)
		}
		svc.Networks = mergeNetworks(svc.Networks, b.Networks)
		svc.VolumesFrom = joinList(svc.VolumesFrom, b.VolumesFrom)
		svc.Links = joinList(svc.Links, b.Links)
		svc.ExtLinks = joinList(svc.ExtLinks, b.ExtLinks)
		svc.CapAdd = joinList(svc.CapAdd, b.CapAdd)
		svc.Environment = mergeEnv(svc.Environment, b.Environment)
		svc.Logging = mergeLogging(svc.Logging, b.Logging)
		// The memory a share's maximum is checked against: each setting the service leaves unset.
		for _, f := range []struct{ own, base *any }{
			{&svc.MemLimit, &b.MemLimit}, {&svc.MemReservation, &b.MemReservation}, {&svc.Scale, &b.Scale},
			{&svc.Deploy.Replicas, &b.Deploy.Replicas}, {&svc.Deploy.Resources.Limits.Memory, &b.Deploy.Resources.Limits.Memory},
			{&svc.Deploy.Resources.Reservations.Memory, &b.Deploy.Resources.Reservations.Memory},
		} {
			if *f.own == nil {
				*f.own = *f.base
			}
		}
		// Compose joins the lists: the service's profiles, ports, volumes and devices are its own
		// and its base's.
		for _, p := range b.Profiles {
			if !slices.Contains(svc.Profiles, p) {
				svc.Profiles = append(slices.Clone(svc.Profiles), p)
			}
		}
		svc.Ports, svc.Volumes, svc.Devices = joinList(svc.Ports, b.Ports), joinList(svc.Volumes, b.Volumes), joinList(svc.Devices, b.Devices)
		return svc
	}
	out := map[string]Service{}
	for name := range c.Services {
		out[name] = resolve(name)
	}
	c.Services = out
	return errs
}

// mountsVolume reports whether a service's volumes: mount the named volume key, in the short
// syntax (key:/path[:mode]) or the long one ({type: volume, source: key}).
func mountsVolume(vols any, key string) bool {
	list, _ := vols.([]any)
	for _, m := range list {
		switch m := m.(type) {
		case string:
			if src, _, ok := strings.Cut(m, ":"); ok && src == key {
				return true
			}
		case map[string]any:
			if t, _ := m["type"].(string); (t == "" || t == "volume") && m["source"] == key {
				return true
			}
		}
	}
	return false
}

// dockerSockets are where a host's Docker engine listens: a container mounting one drives the
// engine, so holds the host.
var dockerSockets = []string{"/var/run/docker.sock", "/run/docker.sock"}

// systemBusSockets are where the host's D-Bus system bus listens: a container mounting one talks
// to systemd, NetworkManager and every service on the bus, as root with root's power.
var systemBusSockets = []string{"/var/run/dbus/system_bus_socket", "/run/dbus/system_bus_socket"}

// MountsDockerSocket is whether vols bind-mounts the host's Docker socket, or a directory
// holding it (/var/run, /run, /).
func MountsDockerSocket(vols any) bool { return mountsHostPath(vols, dockerSockets) }

// MountsSystemBus is whether vols bind-mounts the host's system bus socket, or a directory
// holding it (/run/dbus, /var/run/dbus, /run, /var/run, /).
func MountsSystemBus(vols any) bool { return mountsHostPath(vols, systemBusSockets) }

// mountsHostPath is whether vols bind-mounts one of paths, or a directory holding it.
func mountsHostPath(vols any, paths []string) bool {
	list, _ := vols.([]any)
	for _, m := range list {
		var src string
		switch m := m.(type) {
		case string:
			src = shortSource(m)
		case map[string]any:
			// A bind, or an entry without a type whose source is a path, as compose reads it.
			if t, _ := m["type"].(string); t == "bind" || t == "" {
				src, _ = m["source"].(string)
			}
		}
		if !strings.HasPrefix(src, "/") {
			continue // a named volume, or a path lint cannot read
		}
		src = path.Clean(src)
		// The path, or a directory holding it.
		if slices.ContainsFunc(paths, func(s string) bool { return s == src || strings.HasPrefix(s, strings.TrimSuffix(src, "/")+"/") }) {
			return true
		}
	}
	return false
}

// shortSource is the host source of a short-syntax volume, SOURCE:TARGET[:MODE]; a source
// ${VAR:-default} or ${VAR-default} reads as its default. Empty for a bare TARGET (an anonymous
// volume) or a source lint cannot read.
func shortSource(v string) string {
	if strings.HasPrefix(v, "${") {
		end := strings.Index(v, "}")
		if end < 0 || !strings.HasPrefix(v[end+1:], ":") {
			return ""
		}
		// A variable's name holds no '-': the first one starts its default (after ':' or not).
		_, def, ok := strings.Cut(v[2:end], "-")
		if !ok {
			return ""
		}
		return def
	}
	src, _, ok := strings.Cut(v, ":")
	if !ok {
		return ""
	}
	return src
}

// dockerDefaultCaps is the capability set Docker gives a container that names none (moby's
// oci/caps DefaultCapabilities), without the CAP_ prefix.
var dockerDefaultCaps = map[string]bool{
	"CHOWN": true, "DAC_OVERRIDE": true, "FSETID": true, "FOWNER": true, "MKNOD": true,
	"NET_RAW": true, "SETGID": true, "SETUID": true, "SETFCAP": true, "SETPCAP": true,
	"NET_BIND_SERVICE": true, "SYS_CHROOT": true, "KILL": true, "AUDIT_WRITE": true,
}

// capsBeyondDefaults is what of a cap_add list the container holds beyond Docker's defaults,
// joined with ", ": cap_drop only takes away, so the powers past the defaults are the cap_add
// entries Docker does not give anyway (named as Docker reads them: any case, CAP_ prefix or none),
// each once, in the spelling it first has.
// ALL, an entry a run fills in (${VAR}) and a value that is no list are kept as written: only a
// run knows what they hold.
func capsBeyondDefaults(v any) string {
	list, ok := v.([]any)
	if !ok {
		if v == nil {
			return ""
		}
		return fmt.Sprint(v)
	}
	var caps []string
	seen := map[string]bool{}
	for _, c := range list {
		name := fmt.Sprint(c)
		switch c {
		case nil:
			name = "null"
		case "":
			name = `""`
		}
		key := strings.TrimPrefix(strings.ToUpper(name), "CAP_")
		if dockerDefaultCaps[key] || seen[key] {
			continue
		}
		seen[key] = true
		caps = append(caps, name)
	}
	return strings.Join(caps, ", ")
}

// joinList is a service's list joined with its base's; one that is no list is kept as an entry,
// which no reader takes for a valid one.
func joinList(own, base any) any {
	o, ownList := own.([]any)
	b, baseList := base.([]any)
	switch {
	case own == nil:
		return base
	case ownList && baseList:
		return append(slices.Clone(o), b...)
	case base != nil:
		return []any{own, base}
	}
	return own
}

// VolumesFromSource returns the container or service a volumes_from value names, without its
// access mode (:ro or :rw).
func VolumesFromSource(v string) string {
	return strings.TrimSuffix(strings.TrimSuffix(v, ":ro"), ":rw")
}

// PublishesBeyondLoopback reports whether a service's ports: publish one past this host: any
// entry not bound to a loopback address or to ${STOWAGE_LOOPBACK_ADDRESS} (a bare port is
// published on every address; an entry it cannot read counts as published).
func PublishesBeyondLoopback(ports any) bool {
	list, ok := ports.([]any)
	if !ok {
		return ports != nil
	}
	loopback := func(host string) bool {
		// The variable, which is always recorded: a default or an error word never applies, an
		// alternate value (:+, +) would.
		if host == "${STOWAGE_LOOPBACK_ADDRESS}" || host == "$STOWAGE_LOOPBACK_ADDRESS" {
			return true
		}
		for _, op := range []string{":-", "-", ":?", "?"} {
			if strings.HasPrefix(host, "${STOWAGE_LOOPBACK_ADDRESS"+op) && strings.HasSuffix(host, "}") {
				return true
			}
		}
		a, err := netip.ParseAddr(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
		return err == nil && a.IsLoopback()
	}
	for _, p := range list {
		switch p := p.(type) {
		case string:
			var host string
			if rest, ok := strings.CutPrefix(p, "["); ok {
				if h, ports, closed := strings.Cut(rest, "]"); closed {
					if f := portFields(ports); len(f) == 3 && f[0] == "" {
						host = h
					}
				}
			} else if parts := portFields(p); len(parts) >= 3 {
				host = strings.Join(parts[:len(parts)-2], ":") // a bare IPv6 address holds colons too
			}
			if !loopback(host) {
				return true
			}
		case map[string]any:
			host, _ := p["host_ip"].(string)
			if !loopback(host) {
				return true
			}
		default:
			return true
		}
	}
	return false
}

// CheckL4Address accepts what an L4 route's endpoint is made from: nothing, an IP address (no
// zone), or a lowercase host name whose last label is not all digits (192.168.1 is no address) —
// never a port or a scheme, which the endpoint adds or lacks.
func CheckL4Address(v string) error {
	if v == "" {
		return nil
	}
	if a, err := netip.ParseAddr(v); err == nil {
		if a.Zone() != "" {
			return fmt.Errorf("%q: an address clients dial carries no zone", v)
		}
		return nil
	}
	if !hostName(v) {
		return fmt.Errorf("%q is not a host name or an IP address (lowercase, no port: like data.example.com or 192.0.2.7)", v)
	}
	return nil
}

// hostName reports whether v is a lowercase host name whose last label is not all digits.
func hostName(v string) bool {
	labels := strings.Split(v, ".")
	return len(v) <= 253 && strings.Trim(labels[len(labels)-1], "0123456789") != "" && !slices.ContainsFunc(labels, func(l string) bool { return !hostLabel.MatchString(l) })
}

// CheckL4Bind accepts the host address an L4 route's port is published on: nothing (every
// address) or an IP address of the host, without a zone.
func CheckL4Bind(v string) error {
	if v == "" {
		return nil
	}
	a, err := netip.ParseAddr(v)
	if err != nil || a.Zone() != "" {
		return fmt.Errorf("%q is not an IP address without a zone (like 192.0.2.7 or 2001:db8::7)", v)
	}
	return nil
}

// hostLabel is a label of a lowercase DNS name.
var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// portFields splits a short-syntax port entry at its colons, leaving those inside a ${…}
// interpolation (`${PORT:-5432}`) in their field.
func portFields(p string) []string {
	var fields []string
	depth, start := 0, 0
	for i := 0; i < len(p); i++ {
		switch {
		case strings.HasPrefix(p[i:], "${"):
			depth++
			i++
		case p[i] == '}' && depth > 0:
			depth--
		case p[i] == ':' && depth == 0:
			fields = append(fields, p[start:i])
			start = i + 1
		}
	}
	return append(fields, p[start:])
}

// ParseCompose reads a compose file and collects every interpolation in its keys and scalar
// values — the strings compose interpolates. Comments are not values, so they are never read; a
// `#` inside a block scalar is text, so it is.
func ParseCompose(path string) (*Compose, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parseCompose(raw, path)
}

// mergeLogging is a service's logging over its extends base's, as compose merges them: the base's
// when it sets none; its own alone when it names another driver; else the base's options with its
// own over them, the driver either one names.
func mergeLogging(own, base any) any {
	o, ok1 := own.(map[string]any)
	b, ok2 := base.(map[string]any)
	switch {
	case own == nil:
		return base
	case !ok1 || !ok2:
		return own
	}
	od, _ := o["driver"].(string)
	bd, _ := b["driver"].(string)
	if od != "" && bd != "" && od != bd {
		return own
	}
	out := map[string]any{}
	if d := cmp.Or(od, bd); d != "" {
		out["driver"] = d
	}
	opts := map[string]any{}
	for _, m := range []any{b["options"], o["options"]} {
		if m, ok := m.(map[string]any); ok {
			maps.Copy(opts, m)
		}
	}
	if len(opts) > 0 {
		out["options"] = opts
	}
	return out
}

// ServiceProfiles are the profiles of each service of a compose file that has some, inherited
// through extends as compose does.
func ServiceProfiles(raw []byte) (map[string][]string, error) {
	c, err := parseCompose(raw, "compose.yaml")
	if err != nil {
		return nil, err
	}
	if errs := c.inherit(); len(errs) > 0 {
		name := sortedKeys(errs)[0]
		return nil, fmt.Errorf("compose.yaml: services.%s.extends: %w", name, errs[name])
	}
	p := map[string][]string{}
	for name, svc := range c.Services {
		if len(svc.Profiles) > 0 {
			p[name] = svc.Profiles
		}
	}
	return p, nil
}

// ServiceImage is what an install reads of a compose service to know whether it pulls its
// image: the key of images: its ${STOWAGE_IMAGE_<KEY>} names ("" for any other image) and its
// profiles, inherited through extends.
type ServiceImage struct {
	Key      string
	Profiles []string
}

// ServiceImages maps each service of a compose file to its image's key and its profiles; keys are
// the release's images: keys.
func ServiceImages(raw []byte, keys []string) (map[string]ServiceImage, error) {
	c, err := parseCompose(raw, "compose.yaml")
	if err != nil {
		return nil, err
	}
	if errs := c.inherit(); len(errs) > 0 {
		name := sortedKeys(errs)[0]
		return nil, fmt.Errorf("compose.yaml: services.%s.extends: %w", name, errs[name])
	}
	vars := map[string]string{}
	for _, k := range keys {
		vars[ImageVar(k)] = k
	}
	out := map[string]ServiceImage{}
	for name, svc := range c.Services {
		si := ServiceImage{Profiles: svc.Profiles}
		if m := imageVarRe.FindStringSubmatch(svc.Image); m != nil {
			si.Key = vars[m[1]]
		}
		out[name] = si
	}
	return out, nil
}

// ServiceDevices maps each service of a compose file mapping host devices (devices:, its own and
// those it extends) to their host paths, in the order it lists them.
func ServiceDevices(raw []byte) (map[string][]string, error) {
	c, err := parseCompose(raw, "compose.yaml")
	if err != nil {
		return nil, err
	}
	if errs := c.inherit(); len(errs) > 0 {
		name := sortedKeys(errs)[0]
		return nil, fmt.Errorf("compose.yaml: services.%s.extends: %w", name, errs[name])
	}
	out := map[string][]string{}
	for name, svc := range c.Services {
		list, _ := svc.Devices.([]any)
		for _, d := range list {
			var host string
			switch d := d.(type) {
			case string:
				host, _, _ = strings.Cut(d, ":")
			case map[string]any:
				host, _ = d["source"].(string)
			}
			if host != "" {
				out[name] = append(out[name], host)
			}
		}
	}
	return out, nil
}

// ServiceReads reports whether the compose service reads key: in its environment (envReads: by
// name, or interpolated in a value, its `extends` base's included), or interpolated anywhere else
// in its definition or its bases' (its command, a volume's source, what an alias or a merge key
// brings), or in a top-level `secrets:` or `configs:` entry one of them names — ${KEY}, or, for a
// secret delivered as a file, the variable holding its path, ${STOWAGE_SECRET_FILE_KEY} — and
// reads every key through an `env_file`, whose content no lint sees.
func ServiceReads(raw []byte, service, key string) (bool, error) {
	c, err := parseCompose(raw, "compose.yaml")
	if err != nil {
		return false, err
	}
	if errs := c.inherit(); len(errs) > 0 {
		name := sortedKeys(errs)[0]
		return false, fmt.Errorf("compose.yaml: services.%s.extends: %w", name, errs[name])
	}
	svc, ok := c.Services[service]
	if !ok {
		return false, nil
	}
	if envReads(svc.Environment, key) {
		return true, nil
	}
	// The file as compose reads it, its aliases and merge keys resolved.
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return false, fmt.Errorf("compose.yaml: %w", err)
	}
	names := []string{key, spec.SecretFileVar(key)}
	var mentions func(v any) bool
	mentions = func(v any) bool {
		switch v := v.(type) {
		case string:
			refs, _ := Interpolations(v) // parseCompose read every scalar already
			return slices.ContainsFunc(refs, func(r VarRef) bool { return slices.Contains(names, r.Name) })
		case map[string]any:
			for k, x := range v {
				if mentions(k) || mentions(x) {
					return true
				}
			}
		case map[any]any: // a mapping whose keys are not all strings
			for k, x := range v {
				if mentions(k) || mentions(x) {
					return true
				}
			}
		case []any:
			return slices.ContainsFunc(v, mentions)
		}
		return false
	}
	services, _ := doc["services"].(map[string]any)
	// The service, then each base it extends (inherit refused a loop and an unknown one), with the
	// top-level secrets and configs each one names (their `file:` and the rest).
	for name := service; name != ""; {
		svc, ok := services[name].(map[string]any)
		if !ok {
			break
		}
		// An env_file gives the service whatever the file holds: the install's .env, every key.
		if svc["env_file"] != nil || mentions(svc) {
			return true, nil
		}
		for _, kind := range []string{"secrets", "configs"} {
			top, _ := doc[kind].(map[string]any)
			refs, _ := svc[kind].([]any)
			for _, r := range refs {
				src, _ := r.(string)
				if m, ok := r.(map[string]any); ok {
					src, _ = m["source"].(string)
				}
				// `environment: NAME` takes the value of the variable NAME, uninterpolated.
				entry, _ := top[src].(map[string]any)
				if from, _ := entry["environment"].(string); mentions(top[src]) || slices.Contains(names, from) {
					return true, nil
				}
			}
		}
		switch e := c.Services[name].Extends.(type) {
		case string:
			name = e
		case map[string]any:
			name, _ = e["service"].(string)
		default:
			name = ""
		}
	}
	return false, nil
}

// mergeEnv is a service's environment over its base's, as compose merges them: one mapping, each
// variable the service sets its own, the others its base's (a list entry KEY=VALUE as KEY: VALUE,
// a bare KEY as KEY: null). Either alone is returned as it is.
func mergeEnv(own, base any) any {
	if base == nil {
		return own
	}
	if own == nil {
		return base
	}
	out := map[string]any{}
	for _, e := range []any{base, own} {
		switch e := e.(type) {
		case map[string]any:
			maps.Copy(out, e)
		case []any:
			for _, x := range e {
				entry, isText := x.(string)
				if !isText {
					continue // compose refuses a list entry that is no KEY or KEY=VALUE
				}
				k, v, ok := strings.Cut(entry, "=")
				if ok {
					out[k] = v
				} else {
					out[k] = nil
				}
			}
		}
	}
	return out
}

func parseCompose(raw []byte, path string) (*Compose, error) {
	c := &Compose{}
	var root yaml.Node
	if err := yaml.Unmarshal(raw, &root); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := root.Decode(&c.TopLevel); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var doc struct {
		Services map[string]Service `yaml:"services"`
	}
	if err := root.Decode(&doc); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Services = doc.Services
	var walk func(n *yaml.Node) error
	walk = func(n *yaml.Node) error {
		if n.Kind == yaml.ScalarNode {
			refs, err := Interpolations(n.Value)
			if err != nil {
				return fmt.Errorf("%s:%d: %w", path, n.Line, err)
			}
			for _, r := range refs {
				r.Line = n.Line
				c.Vars = append(c.Vars, r)
			}
		}
		for _, ch := range n.Content {
			if err := walk(ch); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(&root); err != nil {
		return nil, err
	}
	return c, nil
}

func isNameStart(b byte) bool { return b == '_' || b >= 'A' && b <= 'Z' || b >= 'a' && b <= 'z' }
func isNameChar(b byte) bool  { return isNameStart(b) || b >= '0' && b <= '9' }

// Interpolations parses compose interpolation in s: `$$` is a literal dollar, `$NAME` and
// `${NAME}` substitute, `${NAME<op>word}` substitutes with a modifier (`:-`, `-`, `:?`, `?`, `:+`,
// `+`), and the word may nest further interpolations. An unterminated or malformed `${` is an
// error, as compose refuses it too.
func Interpolations(s string) ([]VarRef, error) {
	var out []VarRef
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 >= len(s) {
			continue
		}
		switch next := s[i+1]; {
		case next == '$':
			i++
		case isNameStart(next):
			j := i + 1
			for j < len(s) && isNameChar(s[j]) {
				j++
			}
			out = append(out, VarRef{Name: s[i+1 : j]})
			i = j - 1
		case next == '{':
			end, err := closingBrace(s, i+2)
			if err != nil {
				return nil, err
			}
			ref, nested, err := braced(s[i+2 : end])
			if err != nil {
				return nil, err
			}
			out = append(out, ref)
			out = append(out, nested...)
			i = end
		}
	}
	return out, nil
}

// wholly names the variables whose value s may be as it stands: s is one interpolation and nothing
// beside it, of that variable, or of another whose word is (`${A:-${B}}` names both). None for one
// that does not parse, which the file's load refuses.
func wholly(s string) []string {
	if len(s) < 2 || s[0] != '$' {
		return nil
	}
	body := s[1:]
	if body[0] == '{' {
		end, err := closingBrace(s, 2)
		if err != nil || end != len(s)-1 {
			return nil
		}
		body = s[2:end]
	} else if strings.ContainsFunc(body, func(r rune) bool { return r > 127 || !isNameChar(byte(r)) }) {
		return nil // text after the name
	}
	ref, _, err := braced(body)
	if err != nil {
		return nil
	}
	switch ref.Op {
	case ":-", "-":
		return append([]string{ref.Name}, wholly(ref.Default)...)
	case ":+", "+":
		return wholly(ref.Default)
	}
	return []string{ref.Name}
}

// Expand is s as compose interpolates it, get giving a variable's value and whether it is set (an
// unset one is empty). What compose would refuse is an error: a malformed interpolation, a lone
// dollar, a required variable (`:?`, `?`) without a value.
func Expand(s string, get func(string) (string, bool)) (string, error) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' {
			b.WriteByte(s[i])
			continue
		}
		switch {
		case i+1 < len(s) && s[i+1] == '$':
			b.WriteByte('$')
			i++
		case i+1 < len(s) && isNameStart(s[i+1]):
			j := i + 1
			for j < len(s) && isNameChar(s[j]) {
				j++
			}
			v, _ := get(s[i+1 : j])
			b.WriteString(v)
			i = j - 1
		case i+1 < len(s) && s[i+1] == '{':
			end, err := closingBrace(s, i+2)
			if err != nil {
				return "", err
			}
			ref, _, err := braced(s[i+2 : end])
			if err != nil {
				return "", err
			}
			v, set := get(ref.Name)
			if strings.HasPrefix(ref.Op, ":") {
				set = v != ""
			}
			switch strings.TrimPrefix(ref.Op, ":") {
			case "?":
				if !set {
					return "", fmt.Errorf("%s has no value in %q", ref.Name, s)
				}
			case "-":
				if !set {
					if v, err = Expand(ref.Default, get); err != nil {
						return "", err
					}
				}
			case "+":
				v = ""
				if set {
					if v, err = Expand(ref.Default, get); err != nil {
						return "", err
					}
				}
			}
			b.WriteString(v)
			i = end
		default:
			return "", fmt.Errorf("a lone $ in %q", s)
		}
	}
	return b.String(), nil
}

// closingBrace finds the '}' closing a `${` whose body starts at from, counting nested `${`.
func closingBrace(s string, from int) (int, error) {
	depth := 0
	for j := from; j < len(s); j++ {
		switch {
		case s[j] == '$' && j+1 < len(s) && s[j+1] == '$':
			j++
		case s[j] == '$' && j+1 < len(s) && s[j+1] == '{':
			depth++
			j++
		case s[j] == '}':
			if depth == 0 {
				return j, nil
			}
			depth--
		}
	}
	return 0, fmt.Errorf("unterminated ${ in %q", s)
}

func braced(body string) (VarRef, []VarRef, error) {
	if body == "" || !isNameStart(body[0]) {
		return VarRef{}, nil, fmt.Errorf("invalid interpolation ${%s}", body)
	}
	j := 0
	for j < len(body) && isNameChar(body[j]) {
		j++
	}
	ref := VarRef{Name: body[:j]}
	rest := body[j:]
	if rest == "" {
		return ref, nil, nil
	}
	for _, op := range []string{":-", ":?", ":+", "-", "?", "+"} {
		if strings.HasPrefix(rest, op) {
			ref.Op, ref.Default = op, rest[len(op):]
			ref.HasDefault = op == ":-" || op == "-"
			nested, err := Interpolations(ref.Default)
			if err != nil {
				return VarRef{}, nil, err
			}
			return ref, nested, nil
		}
	}
	return VarRef{}, nil, fmt.Errorf("invalid interpolation ${%s}", body)
}

// NeedsValue reports whether compose needs the variable set: `${X}` and `$X` would run with an empty
// value and `${X:?msg}` / `${X?msg}` fail; `${X:-v}`, `${X-v}`, `${X:+v}` and `${X+v}` are defined for
// an unset X.
func (v VarRef) NeedsValue() bool { return v.Op == "" || v.Op == ":?" || v.Op == "?" }

// ImageVar is the variable Stowage sets to an image's pinned reference (`<prefix>/<name>-<key>@
// sha256:…`); compose names its images only through these.
func ImageVar(key string) string {
	return "STOWAGE_IMAGE_" + strings.ToUpper(strings.ReplaceAll(key, "-", "_"))
}

// ProvidedVars are the variables Stowage itself sets on every shape, besides the image variables.
var ProvidedVars = map[string]string{
	"STOWAGE_NAME":             "the project name",
	"STOWAGE_PROJECT_VERSION":  "the running project version",
	"STOWAGE_REVISION":         "the running package revision",
	"STOWAGE_LOOPBACK_ADDRESS": "a loopback address, 127.x or ::1 (in loopback mode, the one the front's ports bind to)",
	"STOWAGE_IPV6":             "true with --ipv6: IPv6 on the stack's network",
	"STOWAGE_TLS_MODE":         "how the front serves: none (loopback), acme, dns-cloudflare, byo or internal (never set without a front)",
}

// mergeNetworks is a service's networks merged with its extends base's, as Compose merges them:
// by network, the service's settings of one over its base's, key by key; a list names networks
// without settings.
func mergeNetworks(own, base any) any {
	if base == nil {
		return own
	}
	if own == nil {
		return base
	}
	asMap := func(v any) (map[string]any, bool) {
		out := map[string]any{}
		switch t := v.(type) {
		case map[string]any:
			for k, c := range t {
				out[k] = c
			}
		case []any:
			for _, n := range t {
				name, ok := n.(string)
				if !ok {
					return nil, false
				}
				out[name] = nil
			}
		default:
			return nil, false
		}
		return out, true
	}
	out, okB := asMap(base)
	ownMap, okO := asMap(own)
	if !okB || !okO {
		return own // a shape this does not read: the service's own, as before extends
	}
	for n, c := range ownMap {
		b, _ := out[n].(map[string]any)
		o, _ := c.(map[string]any)
		merged := map[string]any{}
		for k, v := range b {
			merged[k] = v
		}
		for k, v := range o {
			merged[k] = v
		}
		out[n] = merged
	}
	return out
}

// composeBool is a boolean key as Compose casts it: the YAML boolean, or a string of true, yes, y
// or on (false, no, n, off), whatever their case. known is false for any other string: an
// interpolation only a run resolves, or one Compose refuses. Absent is a known false.
func composeBool(v any) (b, known bool) {
	switch t := v.(type) {
	case nil:
		return false, true
	case bool:
		return t, true
	case string:
		switch strings.ToLower(t) {
		case "true", "yes", "y", "on":
			return true, true
		case "false", "no", "n", "off":
			return false, true
		}
	}
	return false, false
}

// OwnedVolume checks that name is a top-level volume of the compose file that Compose creates and
// owns: declared, not `external` (anything but a known false is taken as external), and with no
// `name:` Compose interpolates (`$$` is an escaped `$`) nor one that is not a string. It returns
// the volume's `name:` as Compose reads it, empty when it gives none.
func (c *Compose) OwnedVolume(name string) (string, error) {
	vols, _ := c.TopLevel["volumes"].(map[string]any)
	if !hasKey(vols, name) {
		return "", fmt.Errorf("%q is no volume of the compose file", name)
	}
	decl, _ := vols[name].(map[string]any)
	if ext, known := composeBool(decl["external"]); ext || !known {
		return "", fmt.Errorf("%q is an external volume, which Compose does not own", name)
	}
	raw, given := decl["name"]
	literal, ok := raw.(string)
	switch {
	case given && raw != nil && !ok:
		return "", fmt.Errorf("%q's name: %v is not a string: quote it", name, raw)
	case strings.Contains(strings.ReplaceAll(literal, "$$", ""), "$"):
		return "", fmt.Errorf("%q is named %q, which Compose interpolates", name, literal)
	}
	// $$ is Compose's escaped $.
	return strings.ReplaceAll(literal, "$$", "$"), nil
}

// OwnedVolumes is OwnedVolume for each of names in the compose file raw, mapping each to its
// literal `name:`.
func OwnedVolumes(raw []byte, names []string) (map[string]string, error) {
	c, err := parseCompose(raw, "compose.yaml")
	if err != nil {
		return nil, err
	}
	named := map[string]string{}
	for _, v := range names {
		if named[v], err = c.OwnedVolume(v); err != nil {
			return nil, err
		}
	}
	return named, nil
}
