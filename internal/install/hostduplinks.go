package install

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/spec"
)

// The VM's uplinks (host.uplinks) and the mode they run in, which `uplinks auto|prefer|force` sets.
// The mode's record is on the persistent partition; the boot renders it before networkd and
// NetworkManager start (NetBoot), the daemon on each change. NetworkManager reads a mode's profiles
// from its directory under /run, where each takes the place of the image's; the primary's rank is
// in networkd's files (kairos.RankPrimary). A mode is recorded once it is applied: a daemon stopped
// midway finds profiles its record does not give, and renders the record's.
//
//	GET  /v1/uplinks   {mode, role, active, metered, uplinks, backup_waits}
//	POST /v1/uplinks   {mode, role}: auto, prefer or force

// nmRunDir is NetworkManager's directory of profiles kept until the reboot, and nmRunConfDir that of
// its configuration, whose files take the place of the image's of the same name.
const (
	nmRunDir     = "/run/NetworkManager/system-connections"
	nmRunConfDir = "/run/NetworkManager/conf.d"
)

// UplinksFile is the record of the uplinks' mode in the VM's install dir dir; absent, it is auto.
func UplinksFile(dir string) string { return filepath.Join(dir, "uplinks.yaml") }

// backupWaitsFile marks, in the install dir dir, a scheduled backup that waits for an uplink that is
// not metered.
func backupWaitsFile(dir string) string { return filepath.Join(dir, "backup-waits") }

// Uplinks is the daemon's answer on the VM's ways out.
type Uplinks struct {
	Message string `json:"message,omitempty"`
	kairos.UplinkMode
	// Active is the role whose IPv4 default route is in use; empty: none is.
	Active string `json:"active,omitempty"`
	// Metered: the active one is, so upgrades and backups to a destination wait.
	Metered bool `json:"metered"`
	// Uplinks are host.uplinks.order's, then the primary as the last resort when it is none of them.
	Uplinks []Uplink `json:"uplinks"`
	// BackupWaits: a scheduled backup waits for an uplink that is not metered.
	BackupWaits bool `json:"backup_waits,omitempty"`
	// Error is why the state is not known: the mode alone is then told.
	Error string `json:"error,omitempty"`
}

// The states of an uplink.
const (
	uplinkOnline     = "online"      // it reaches the check
	uplinkNoInternet = "no-internet" // up, but it does not reach the check
	uplinkUp         = "up"          // up, and not checked: the last resort
	uplinkConnecting = "connecting"
	uplinkDown       = "down"   // no cable, or no address
	uplinkOff        = "off"    // another is forced
	uplinkAbsent     = "absent" // no NIC is named so
	// uplinkUnnamed is a modem connected whose traffic goes by a device that is not its role's: it is
	// ranked and told metered as any, and the firewall masquerades nothing by it, nor opens the
	// ports of a role it names.
	uplinkUnnamed = "unnamed"
)

// Uplink is one way out of the VM.
type Uplink struct {
	Role      string   `json:"role"`
	State     string   `json:"state"`
	Metered   bool     `json:"metered"`
	Addresses []string `json:"addresses"`
	// LastResort: the primary, which host.uplinks.order does not list.
	LastResort bool `json:"last_resort,omitempty"`
}

// hasUplinks reports whether the daemon ranks the host's uplinks: a VM's, of a release with some.
func (h *Hostd) hasUplinks() bool { return !h.Docker && hasUplinks(h.R.Spec) }

// mode is the mode the uplinks run in.
func (h *Hostd) mode() kairos.UplinkMode {
	if m := h.uplinkMode.Load(); m != nil {
		return *m
	}
	return kairos.UplinkMode{Mode: kairos.UplinksAuto}
}

// primaryRank is the rank of the primary's default route now.
func (h *Hostd) primaryRank() kairos.PrimaryRank {
	return kairos.RankPrimary(h.R.Spec.Host, h.mode(), h.primaryDown.Load())
}

// readUplinkMode is the mode recorded in the install dir dir for host's uplinks: auto without a
// record or uplinks, and, with an error saying why, for a record that does not read or names a role
// that is no uplink of this release.
func readUplinkMode(dir string, host *spec.Host) (kairos.UplinkMode, error) {
	auto := kairos.UplinkMode{Mode: kairos.UplinksAuto}
	if host == nil || host.Uplinks == nil {
		return auto, nil
	}
	raw, err := os.ReadFile(UplinksFile(dir))
	if errors.Is(err, os.ErrNotExist) {
		return auto, nil
	}
	m := auto
	if err == nil {
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		dec.KnownFields(true)
		if err = dec.Decode(&m); errors.Is(err, io.EOF) {
			err = errors.New("it is empty")
		}
	}
	if err == nil {
		err = m.Check(host)
	}
	if err != nil {
		return auto, fmt.Errorf("%s: %w: the uplinks run in auto", UplinksFile(dir), err)
	}
	return m, nil
}

// writeUplinkMode records m; auto is no record.
func (h *Hostd) writeUplinkMode(m kairos.UplinkMode) error {
	file := UplinksFile(h.O.Dir)
	if m.Mode == kairos.UplinksAuto {
		if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	raw, err := yaml.Marshal(m)
	if err != nil {
		return err
	}
	head := fmt.Sprintf("# The mode of %s's uplinks, which `%s uplinks` changes: auto while this file is absent.\n", h.R.Spec.Name, h.R.Ctl())
	return writePrivate(file, append([]byte(head), raw...))
}

// uplinkProfileFile is the profile of role in NetworkManager's directory dir.
func uplinkProfileFile(dir, name, role string) string {
	return filepath.Join(dir, kairos.UplinkProfile(name, role)+".nmconnection")
}

// uplinksChanged are the wired uplinks NetworkManager configures whose profile in dir is not the one
// mode m gives, sorted.
func uplinksChanged(dir, name string, host *spec.Host, m kairos.UplinkMode) []string {
	want := kairos.ModeProfiles(name, host, m)
	var out []string
	for _, role := range (kairos.Params{Interfaces: host.Interfaces, Uplinks: host.Uplinks}).WiredUplinks() {
		if got, _ := os.ReadFile(uplinkProfileFile(dir, name, role)); !bytes.Equal(got, want[role]) {
			out = append(out, role)
		}
	}
	slices.Sort(out)
	return out
}

// renderUplinkProfiles writes into dir the profiles mode m changes, and removes those it leaves as
// the image has them.
func renderUplinkProfiles(dir, name string, host *spec.Host, m kairos.UplinkMode) error {
	if host == nil || host.Uplinks == nil {
		return nil
	}
	want := kairos.ModeProfiles(name, host, m)
	var errs []error
	for _, role := range uplinksChanged(dir, name, host, m) {
		file := uplinkProfileFile(dir, name, role)
		if want[role] == nil {
			errs = append(errs, os.Remove(file))
			continue
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		// NetworkManager ignores a profile others may read.
		errs = append(errs, writePrivate(file, want[role]))
	}
	return errors.Join(errs...)
}

// renderRadioRanks writes into dir the radios' ranks under mode m, or removes them where they are the
// image's, and reports whether it changed them.
func renderRadioRanks(dir, name string, host *spec.Host, m kairos.UplinkMode) (bool, error) {
	if host == nil || host.Uplinks == nil {
		return false, nil
	}
	want := kairos.RadioRanks(name, host, m)
	if bytes.Equal(want, kairos.RadioRanks(name, host, kairos.UplinkMode{Mode: kairos.UplinksAuto})) {
		want = nil
	}
	file := filepath.Join(dir, kairos.RadioRankConf(name))
	if got, err := os.ReadFile(file); bytes.Equal(got, want) && (err == nil) == (want != nil) {
		return false, nil
	}
	if want == nil {
		return true, os.Remove(file)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	return true, writeAtomic(file, bytes.NewReader(want), 0o644, nil)
}

// uplinksResume reads the mode recorded, as the daemon starts, and gives NetworkManager its profiles
// where they differ; the primary's files are netResume's. netMu is held.
func (h *Hostd) uplinksResume() {
	if !h.hasUplinks() {
		return
	}
	m, err := readUplinkMode(h.O.Dir, h.R.Spec.Host)
	if err != nil {
		h.O.logf("%v", err)
	}
	h.uplinkMode.Store(&m)
	h.primaryDown.Store(h.renderedDown())
	if err := h.netFiles().keepInstall(); err != nil {
		h.O.logf("the next boot does not rank the primary NIC's default route before this daemon starts: %v", err)
	}
	if err := h.applyProfiles(h.ctx, m); err != nil {
		h.O.logf("the uplinks' mode %s is not applied again: %v", m, err)
	}
}

// setUplinkMode runs the uplinks in mode m, as asked on by's socket, and records it; on an error the mode before it is back.
func (h *Hostd) setUplinkMode(m kairos.UplinkMode, by string) error {
	h.netMu.Lock()
	defer h.netMu.Unlock()
	if m.Mode != kairos.UplinksAuto {
		// The settings a window would go back to may not be ranked: they are settled first.
		f := h.netFiles()
		st, err := f.read()
		if err == nil {
			err = h.noPending(f, st)
		}
		if err != nil {
			return err
		}
	}
	was := h.mode()
	err := h.applyUplinkMode(m)
	if err == nil {
		err = h.writeUplinkMode(m)
	}
	if err == nil {
		if was != m {
			h.change(Event{Kind: evUplinksChanged, Action: changeSet, Reason: m.String(), Via: by}, true, nil)
		}
		return nil
	}
	if back := h.applyUplinkMode(was); back != nil {
		return fmt.Errorf("%w; going back to %s failed too: %v", err, was, back)
	}
	return fmt.Errorf("%w: the uplinks run in %s again", err, was)
}

// applyUplinkMode applies m: the primary's rank first, so no traffic takes it while the uplinks
// change. It runs on the daemon's context: a client the change itself cuts off does not stop it.
func (h *Hostd) applyUplinkMode(m kairos.UplinkMode) error {
	h.uplinkMode.Store(&m)
	if err := h.renderPrimary(); errors.Is(err, errUnranked) && m.Mode == kairos.UplinksAuto {
		h.O.logf("%v", err) // auto is always there to go back to
	} else if err != nil {
		return err
	}
	if _, err := h.Host.Run(h.ctx, Cmd{Args: []string{"networkctl", "reload"}}); err != nil {
		return fmt.Errorf("networkctl reload: %w", err)
	}
	return h.applyProfiles(h.ctx, m)
}

// applyProfiles renders the profiles of mode m and has NetworkManager take each one that changed. An
// uplink up takes its metric in place; one m keeps out of use is disconnected, and one back in use
// connects, at once or when its cable is in.
func (h *Hostd) applyProfiles(ctx context.Context, m kairos.UplinkMode) error {
	return errors.Join(h.applyRadios(ctx, m), h.applyWired(ctx, m))
}

func (h *Hostd) applyWired(ctx context.Context, m kairos.UplinkMode) error {
	name, host, dir := h.R.Spec.Name, h.R.Spec.Host, cmp.Or(h.RunNM, nmRunDir)
	changed := uplinksChanged(dir, name, host, m)
	if len(changed) == 0 {
		return nil
	}
	if err := renderUplinkProfiles(dir, name, host, m); err != nil {
		return err
	}
	nmcli := func(args ...string) error {
		_, err := h.Host.Run(ctx, Cmd{Args: append([]string{"nmcli"}, args...)})
		return err
	}
	if err := nmcli("connection", "reload"); err != nil {
		return fmt.Errorf("nmcli connection reload: %w", err)
	}
	for _, role := range changed {
		if m.Off(role) {
			_ = nmcli("device", "disconnect", role) // refused when it is not connected: checked below
			continue
		}
		if nmcli("device", "reapply", role) == nil {
			continue
		}
		// Not connected. Neither command waits for it: without its NIC or its cable it fails, and
		// NetworkManager connects it once it has them.
		_ = nmcli("device", "set", role, "autoconnect", "yes")
		_ = nmcli("--wait", "0", "connection", "up", "id", kairos.UplinkProfile(name, role))
	}
	links, err := h.nmLinks(ctx)
	if err != nil {
		return err
	}
	for _, role := range changed {
		if l := links[role]; m.Off(role) && l.state() != uplinkDown {
			return fmt.Errorf("NetworkManager keeps %s connected", role)
		}
	}
	return nil
}

// applyRadios gives NetworkManager the radios' ranks under m, for the connections to come, and ranks
// those that are up.
func (h *Hostd) applyRadios(ctx context.Context, m kairos.UplinkMode) error {
	host := h.R.Spec.Host
	if len(host.Radios()) == 0 {
		return nil
	}
	changed, err := renderRadioRanks(cmp.Or(h.RunNMConf, nmRunConfDir), h.R.Spec.Name, host, m)
	if err != nil {
		return err
	}
	if changed {
		if _, err := h.Host.Run(ctx, Cmd{Args: []string{"nmcli", "general", "reload", "conf"}}); err != nil {
			return fmt.Errorf("nmcli general reload conf: %w", err)
		}
	}
	return h.rankRadios(ctx, m)
}

// rankRadios gives the default route of each radio that is up its rank under m: NetworkManager reads
// the configuration's as it connects one alone, and a metric of the app's own profile comes before
// it. It changes the connection in place, never the profile. One that goes meanwhile is no error.
func (h *Hostd) rankRadios(ctx context.Context, m kairos.UplinkMode) error {
	routes, err := h.defaultRoutes(ctx, "-4")
	if err != nil {
		return err
	}
	host := h.R.Spec.Host
	var links map[string]nmLink
	if h.hasModem() { // its traffic's device is NetworkManager's to tell
		if links, err = h.nmLinks(ctx); err != nil {
			return err
		}
	}
	unranked := func(dev string, want int) bool {
		return slices.ContainsFunc(routes, func(r ipRoute) bool { return r.Dev == dev && !kairos.Ranks(r.Metric, want) })
	}
	var errs []error
	for _, role := range host.Radios() {
		want := m.RadioMetric(host, role)
		if links == nil {
			if !unranked(role, want) {
				continue
			}
			if links, err = h.nmLinks(ctx); err != nil {
				return err
			}
		}
		for _, l := range connected(links, role, host.Interfaces[role]) {
			if !unranked(l.device(role), want) {
				continue
			}
			_, err := h.Host.Run(ctx, Cmd{Args: []string{"nmcli", "device", "modify", l.dev, "ipv4.route-metric", strconv.Itoa(want)}})
			if err == nil {
				continue
			}
			if now, left := h.nmLinks(ctx); left != nil || now[l.dev].num == 100 {
				errs = append(errs, fmt.Errorf("nmcli device modify %s: %w", l.dev, err))
			}
		}
	}
	return errors.Join(errs...)
}

// connected are the links of the radio role i that are up: every modem's, as NetworkManager connects
// any the app asks it to.
func connected(links map[string]nmLink, role string, i spec.HostInterface) []nmLink {
	var out []nmLink
	for _, name := range slices.Sorted(maps.Keys(links)) {
		if l := links[name]; l.num == 100 && name == l.dev && (l.gsm && i.Kind == spec.InterfaceWWAN || name == role && !l.gsm) {
			out = append(out, l)
		}
	}
	return out
}

// radioWatch keeps the radios at their ranks: the app that connects one may give its profile a metric.
// An error is logged once while it stays. It leaves a look to the next while the mode changes.
func (h *Hostd) radioWatch(ctx context.Context) {
	if !h.hasUplinks() || len(h.R.Spec.Host.Radios()) == 0 {
		return
	}
	logged := ""
	for {
		if h.netMu.TryLock() {
			err := h.rankRadios(ctx, h.mode())
			h.netMu.Unlock()
			if ctx.Err() != nil {
				return
			}
			switch {
			case err == nil:
				logged = ""
			case err.Error() != logged:
				logged = err.Error()
				h.O.logf("the radios may not be ranked as host.uplinks.order has them: %v", err)
			}
		}
		t := time.NewTimer(resolverEvery * h.unit())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// nmLink is a NIC as NetworkManager tells it.
type nmLink struct {
	dev       string // its name there: a modem's is its control port
	gsm       bool   // a modem
	iface     string // the device its traffic goes by, once connected
	num       int    // its device state
	reach     int    // what it reaches: 4 is the check
	metered   bool
	addresses []string
}

// state is l's, of the NIC it is there for: NetworkManager's numbers, 100 connected, 40 to 99 on
// its way there (or back down, 110).
func (l nmLink) state() string {
	switch {
	case l.num == 100 && l.reach == 4:
		return uplinkOnline
	case l.num == 100:
		return uplinkNoInternet
	case l.num >= 40 && l.num < 100:
		return uplinkConnecting
	}
	return uplinkDown
}

// device is the device the traffic of l, role's, goes by: a connected modem's is the one
// NetworkManager tells, any other's is named after its role.
func (l nmLink) device(role string) string {
	if l.gsm && l.num == 100 && l.iface != "" {
		return l.iface
	}
	return role
}

// hasModem reports whether one of the uplinks is a modem.
func (h *Hostd) hasModem() bool {
	host := h.R.Spec.Host
	return slices.ContainsFunc(host.Radios(), func(role string) bool { return host.Interfaces[role].Kind == spec.InterfaceWWAN })
}

// nmLinks are the NICs NetworkManager knows, by name; the modem's, by its role too: the one
// connected, else the first.
func (h *Hostd) nmLinks(ctx context.Context) (map[string]nmLink, error) {
	out, err := h.Host.Run(ctx, Cmd{Args: []string{"nmcli", "-t", "-f", "GENERAL.DEVICE,GENERAL.TYPE,GENERAL.STATE,GENERAL.METERED,GENERAL.IP4-CONNECTIVITY,GENERAL.IP-IFACE,IP4.ADDRESS", "device", "show"}})
	if err != nil {
		return nil, fmt.Errorf("nmcli device show: %w", err)
	}
	links := parseNMLinks(string(out))
	for _, role := range h.R.Spec.Host.Radios() {
		if h.R.Spec.Host.Interfaces[role].Kind != spec.InterfaceWWAN {
			continue
		}
		delete(links, role) // its network device, if NetworkManager lists it beside the modem
		metered := false
		for _, dev := range slices.Sorted(maps.Keys(links)) {
			l := links[dev]
			if have, ok := links[role]; l.gsm && (!ok || have.num != 100 && l.num == 100) {
				links[role] = l
			}
			metered = metered || l.gsm && l.num == 100 && l.metered
		}
		if l, ok := links[role]; ok {
			l.metered = l.metered || metered // whichever of several the traffic goes by
			links[role] = l
		}
	}
	return links, nil
}

// parseNMLinks reads `nmcli -t device show`: a KEY:value a line, a NIC's lines from its
// GENERAL.DEVICE to the next.
func parseNMLinks(out string) map[string]nmLink {
	links := map[string]nmLink{}
	dev := ""
	for line := range strings.Lines(out) {
		key, v, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		if key == "GENERAL.DEVICE" {
			dev = v
			links[dev] = nmLink{dev: v}
			continue
		}
		l, ok := links[dev]
		if !ok {
			continue
		}
		word, _, _ := strings.Cut(v, " ") // "100 (connected)", "yes (guessed)"
		switch {
		case key == "GENERAL.STATE":
			l.num, _ = strconv.Atoi(word)
		case key == "GENERAL.TYPE":
			l.gsm = v == "gsm" // whatever it speaks: its "modem" is a type of the configuration's alone
		case key == "GENERAL.IP-IFACE":
			l.iface = v
		case key == "GENERAL.METERED":
			l.metered = word == "yes"
		case key == "GENERAL.IP4-CONNECTIVITY":
			l.reach, _ = strconv.Atoi(word)
		case strings.HasPrefix(key, "IP4.ADDRESS["):
			l.addresses = append(l.addresses, v)
		}
		links[dev] = l
	}
	return links
}

// uplinksNow is the state of the VM's uplinks; what cannot be read is its Error.
func (h *Hostd) uplinksNow(ctx context.Context) Uplinks {
	u := Uplinks{UplinkMode: h.mode(), Uplinks: []Uplink{}, BackupWaits: fileExists(backupWaitsFile(h.O.Dir))}
	routes, ls, err := h.routesAndLinks(ctx)
	var nm map[string]nmLink
	if err == nil {
		nm, err = h.nmLinks(ctx)
	}
	if err != nil {
		u.Error = err.Error()
		return u
	}
	host := h.R.Spec.Host
	primary := h.primaryLink(routes, ls)
	dev := h.waysOut(primary, nm)
	for _, role := range host.Uplinks.Order {
		if role == host.PrimaryUplink() {
			u.Uplinks = append(u.Uplinks, h.primaryUplink(role, primary, routes, ls))
			continue
		}
		l, there := nm[role]
		up := Uplink{Role: role, State: l.state(), Metered: l.metered, Addresses: append([]string{}, l.addresses...)}
		switch {
		case u.Off(role):
			up.State = uplinkOff
		case !there:
			up.State = uplinkAbsent
		case l.gsm && l.num == 100 && l.iface != role:
			up.State = uplinkUnnamed
		}
		u.Uplinks = append(u.Uplinks, up)
	}
	if host.PrimaryUplink() == "" {
		last := h.primaryUplink(h.lastResortRole(primary), primary, routes, ls)
		last.LastResort = true
		u.Uplinks = append(u.Uplinks, last)
	}
	u.Active = dev[linkInUse(routes, dev)]
	for _, up := range u.Uplinks {
		u.Metered = u.Metered || up.Role == u.Active && up.Metered
	}
	return u
}

// lastResortRole is the role of a primary, on link, that is none of the uplinks.
func (h *Hostd) lastResortRole(link string) string {
	_, role := secondaryNICs(h.R.Spec)
	return cmp.Or(role, link, "primary")
}

// waysOut are the roles of the uplinks and of the primary, on the link primary, by their links; nm
// tells a modem's.
func (h *Hostd) waysOut(primary string, nm map[string]nmLink) map[string]string {
	host := h.R.Spec.Host
	dev := map[string]string{}
	for _, role := range host.Uplinks.Order {
		if role != host.PrimaryUplink() {
			up := connected(nm, role, host.Interfaces[role])
			for _, l := range up {
				dev[l.device(role)] = role
			}
			if len(up) == 0 {
				dev[role] = role
			}
		}
	}
	role := cmp.Or(host.PrimaryUplink(), h.lastResortRole(primary))
	dev[cmp.Or(primary, role)] = role
	return dev
}

// linkInUse is the link of dev the first of the default routes leaves by: one to nowhere ends the
// list, and a service's own (a VPN's) leaves through the next.
func linkInUse(routes []ipRoute, dev map[string]string) string {
	for _, r := range routes {
		if r.Type == "unreachable" {
			break
		}
		if _, ok := dev[r.Dev]; ok {
			return r.Dev
		}
	}
	return ""
}

const (
	// everyName is the domain that has systemd-resolved ask a link's DNS servers, and no other
	// link's, for every name no other link claims.
	everyName = "~."
	// resolverEvery is the time between two looks at the uplink in use, in Unit.
	resolverEvery = 5
)

// resolverWatch keeps systemd-resolved asking the DNS servers of the uplink in use: of itself it
// asks one or another link's, a captive portal's too. An error is logged once while it stays.
func (h *Hostd) resolverWatch(ctx context.Context) {
	if !h.hasUplinks() {
		return
	}
	logged := ""
	for {
		link, dev, err := h.resolverLink(ctx)
		if err == nil {
			// Read again at each look: NetworkManager and networkd write a link's domains anew.
			err = h.steerResolver(ctx, link, dev)
		}
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil:
			logged = ""
		case err.Error() != logged:
			logged = err.Error()
			h.O.logf("the DNS servers asked may be another uplink's: %v", err)
		}
		t := time.NewTimer(resolverEvery * h.unit())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// resolverLink is the link whose DNS servers are to be asked: the one in use, or the one forced
// whether it is or not; and every way out, by its link.
func (h *Hostd) resolverLink(ctx context.Context) (string, map[string]string, error) {
	routes, ls, err := h.routesAndLinks(ctx)
	if err != nil {
		return "", nil, err
	}
	var nm map[string]nmLink
	if h.hasModem() {
		nm, _ = h.nmLinks(ctx) // unread, a modem's link is its role's
	}
	dev := h.waysOut(h.primaryLink(routes, ls), nm)
	if m := h.mode(); m.Mode == kairos.UplinksForce {
		forced := maps.Clone(dev)
		maps.DeleteFunc(forced, func(_, role string) bool { return role != m.Role })
		if link := linkInUse(routes, forced); link != "" {
			return link, dev, nil
		}
		if links := slices.Sorted(maps.Keys(forced)); len(links) > 0 {
			return links[0], dev, nil
		}
	}
	return linkInUse(routes, dev), dev, nil
}

// steerResolver gives everyName to link alone among the links of dev, each keeping the other
// domains it has. A link of none of them that has it (a VPN's) asks for every name itself: none
// does then.
func (h *Hostd) steerResolver(ctx context.Context, link string, dev map[string]string) error {
	out, err := h.Host.Run(ctx, Cmd{Args: []string{"resolvectl", "domain"}})
	if err != nil {
		return fmt.Errorf("resolvectl domain: %w", err)
	}
	domains, _ := resolvectlLinks(string(out))
	for l, ds := range domains {
		if _, ours := dev[l]; !ours && slices.Contains(ds, everyName) {
			link = ""
		}
	}
	for _, l := range slices.Sorted(maps.Keys(domains)) {
		ds := domains[l]
		if _, ours := dev[l]; !ours || slices.Contains(ds, everyName) == (l == link) {
			continue
		}
		if l == link {
			ds = append(ds, everyName)
		} else {
			ds = slices.DeleteFunc(ds, func(d string) bool { return d == everyName })
		}
		if len(ds) == 0 {
			ds = []string{""} // none
		}
		if _, err := h.Host.Run(ctx, Cmd{Args: append([]string{"resolvectl", "domain", l}, ds...)}); err != nil {
			return fmt.Errorf("resolvectl domain %s: %w", l, err)
		}
	}
	return nil
}

// primaryUplink is the primary, on link, as the uplink role: what the daemon's own check found.
func (h *Hostd) primaryUplink(role, link string, routes []ipRoute, ls []ipLink) Uplink {
	u := Uplink{Role: role, State: uplinkAbsent, Addresses: []string{}}
	for _, l := range ls {
		if l.Name == link {
			u.State, u.Addresses = uplinkDown, append(u.Addresses, l.global()...)
		}
	}
	switch {
	case h.mode().Off(role):
		u.State = uplinkOff
	case u.State == uplinkAbsent || len(gatewaysOn(routes, link)) == 0:
	case h.R.Spec.Host.PrimaryUplink() == "":
		u.State = uplinkUp
	case h.primaryDown.Load():
		u.State = uplinkNoInternet
	default:
		u.State = uplinkOnline
	}
	return u
}

// noUplinks refuses an uplinks route where the daemon has none.
func (h *Hostd) noUplinks() error {
	if h.hasUplinks() {
		return nil
	}
	return refuseAs(http.StatusConflict, "", "%s has no uplinks: its release declares no host.uplinks, which a VM alone runs", h.R.Spec.Name)
}

func (h *Hostd) uplinks(w http.ResponseWriter, r *http.Request) {
	if err := h.noUplinks(); err != nil {
		replyErr(w, err)
		return
	}
	reply(w, http.StatusOK, h.uplinksNow(r.Context()))
}

func (h *Hostd) setUplinks(w http.ResponseWriter, r *http.Request) {
	if err := h.noUplinks(); err != nil {
		replyErr(w, err)
		return
	}
	var m kairos.UplinkMode
	if err := decodeBody(r, &m); err != nil {
		replyErr(w, err)
		return
	}
	if err := m.Check(h.R.Spec.Host); err != nil {
		replyErr(w, refuseRequest(err))
		return
	}
	if err := h.setUplinkMode(m, via(r)); err != nil {
		replyErr(w, err)
		return
	}
	u := h.uplinksNow(r.Context())
	switch m.Mode {
	case kairos.UplinksAuto:
		u.Message = "the uplinks follow host.uplinks.order"
	case kairos.UplinksPrefer:
		u.Message = fmt.Sprintf("%s comes first while it reaches the check", m.Role)
	case kairos.UplinksForce:
		u.Message = fmt.Sprintf("%s alone is used, even while it reaches nothing, until `%s uplinks auto` (or prefer)", m.Role, h.R.Ctl())
	}
	h.O.logf("the uplinks run in %s", m)
	reply(w, http.StatusOK, u)
}

// notMetered refuses what (a run of verb) while the uplink in use is metered: not now. A state that
// cannot be read refuses nothing.
func (h *Hostd) notMetered(ctx context.Context, what, verb string) error {
	if !h.hasUplinks() {
		return nil
	}
	u := h.uplinksNow(ctx)
	if u.Error != "" {
		h.O.logf("whether the uplink in use is metered is not known: %s", u.Error)
	}
	if !u.Metered {
		return nil
	}
	return notNowErr{fail(http.StatusConflict, "the uplink in use, %s, is metered: the %s waits for one that is not", u.Active, what),
		fmt.Sprintf("run again once another uplink is in use (`%s uplinks` tells), or add --metered: `%s %s --metered`", h.R.Ctl(), h.R.Ctl(), verb)}
}

// meteredOperators refuses the app an override of the wait.
func meteredOperators(verb string) error {
	return refuseAs(http.StatusForbidden, "", "metered is the operator's: %s --metered over SSH", verb)
}

// backupWaits marks the timer's backup as waiting, as why says; its run is then skipped, and made
// by backupWaitWatch.
func (h *Hostd) backupWaits(why error) error {
	if err := writePrivate(backupWaitsFile(h.O.Dir), []byte(time.Now().UTC().Format(time.RFC3339)+"\n")); err != nil {
		return fmt.Errorf("%w; that it waits cannot be recorded: %v", why, err)
	}
	return skippable(why, "")
}

// backupWaitOver ends the wait of a scheduled backup, one having started.
func (h *Hostd) backupWaitOver() {
	if err := os.Remove(backupWaitsFile(h.O.Dir)); err != nil && !errors.Is(err, os.ErrNotExist) {
		h.O.logf("the scheduled backup's wait: %v", err)
	}
}

// backupWaitWatch runs the scheduled backup that waits once an uplink that is not metered is in use.
func (h *Hostd) backupWaitWatch(ctx context.Context) {
	if !h.hasUplinks() {
		return
	}
	for {
		if fileExists(backupWaitsFile(h.O.Dir)) {
			if u := h.uplinksNow(ctx); u.Error == "" && u.Active != "" && !u.Metered {
				// Over before the run, which marks it again if it must: a run that fails is the
				// timer's to repeat, not this watch's.
				h.backupWaitOver()
				if _, err := h.Host.Run(ctx, Cmd{Args: []string{"systemctl", "start", "--no-block", h.R.Spec.Name + "-backup.service"}}); err != nil {
					h.O.logf("the scheduled backup that waited does not start: %v", err)
				} else {
					h.O.logf("the uplink %s is not metered: the scheduled backup that waited runs", u.Active)
				}
			}
		}
		t := time.NewTimer(uplinkEvery * h.unit())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}
