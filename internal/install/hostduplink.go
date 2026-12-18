package install

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/norvexlabs/stowage/internal/kairos"
)

// NetworkManager ranks the uplinks it configures (host.uplinks) by whether each reaches the check.
// The primary NIC stays networkd's, wherever the order lists it: the host daemon checks it, by the
// same rule, and ranks its default route as NetworkManager would (kairos.RankPrimary), in the
// networkd files it renders. networkd replaces the route in place: the address and the
// connections open through it stay.

const (
	// uplinkEvery is the time between two checks of the primary, in Unit (NetworkManager's
	// interval); uplinkAgain after one that contradicts its rank, which uplinkChecks in a row change.
	uplinkEvery  = 30
	uplinkAgain  = 5
	uplinkChecks = 2
	// uplinkTimeout bounds one check, its name's resolution included.
	uplinkTimeout = 10 * time.Second
)

// onlineBody is how the body of an answer without a status header starts, as NetworkManager has it.
const onlineBody = "NetworkManager is online"

// uplinkWatch checks the primary NIC while it is one of the uplinks, and ranks it again once its
// rank is contradicted uplinkChecks times in a row. An error is logged once while it stays.
func (h *Hostd) uplinkWatch(ctx context.Context) {
	role := h.R.Spec.Host.PrimaryUplink()
	if role == "" {
		return
	}
	against, logged := 0, ""
	for {
		next := time.Duration(uplinkEvery)
		var err error
		// Off, another uplink forced: not in use, and the route to nowhere refuses the check.
		off := h.mode().Off(role)
		if !off {
			err = h.checkUplink(ctx, h.primaryNIC(ctx, role))
		}
		if ctx.Err() != nil {
			return
		}
		if down := err != nil; off || down == h.primaryDown.Load() {
			against = 0
		} else if against++; against < uplinkChecks {
			next = uplinkAgain
		} else if rerr := h.rankPrimary(ctx, down); rerr != nil {
			next = uplinkAgain
			if rerr.Error() != logged {
				logged = rerr.Error()
				h.O.logf("the uplink %s is not ranked again: %v", role, rerr)
			}
		} else {
			against, logged = 0, ""
			if down {
				h.O.logf("the uplink %s does not reach the check (%v): it comes after the uplinks that do", role, err)
			} else {
				h.O.logf("the uplink %s reaches the check: it has its place in host.uplinks.order again", role)
			}
		}
		t := time.NewTimer(next * h.unit())
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// primaryNIC is the link playing the primary's role: another name than role's on a VM whose seed
// does not name its NICs, or names them otherwise.
func (h *Hostd) primaryNIC(ctx context.Context, role string) string {
	rs, ls, err := h.routesAndLinks(ctx)
	if err != nil {
		return role
	}
	return cmp.Or(h.primaryLink(rs, ls), role)
}

// rankPrimary renders the primary's networkd files with the rank down gives it, and has networkd
// take them. On another error than errUnranked the rank is what it was, its files rendered again, so the next check
// tries anew.
func (h *Hostd) rankPrimary(ctx context.Context, down bool) error {
	h.netMu.Lock()
	defer h.netMu.Unlock()
	was := h.primaryDown.Swap(down)
	err := h.renderPrimary()
	if errors.Is(err, errUnranked) {
		return err // what the check found stays told: there is no rank to keep in step with it
	}
	if err == nil {
		if _, err = h.Host.Run(ctx, Cmd{Args: []string{"networkctl", "reload"}}); err != nil {
			err = fmt.Errorf("networkctl reload: %w", err)
		}
	}
	if err != nil {
		h.primaryDown.Store(was)
		return errors.Join(err, h.renderPrimary())
	}
	return nil
}

// errUnranked is a primary whose default route cannot be ranked.
var errUnranked = errors.New("the primary NIC's default route cannot be ranked, as its network is not recorded")

// renderPrimary renders the primary's networkd files as its record has them. Which NIC is the
// primary not known, or its record not read, the files stay as the boot left them.
func (h *Hostd) renderPrimary() error {
	f := h.netFiles()
	if f.matchErr != nil {
		return f.matchErr
	}
	st, err := f.read()
	if err != nil {
		return err
	}
	if err := f.render(st.Config); err != nil {
		return err
	}
	if file, _, _ := f.lastResort(); st.Config == nil && f.rank.Metric != 0 && !fileExists(file) {
		return fmt.Errorf("%w: `%s network set` gives it one", errUnranked, f.ctl)
	}
	return nil
}

// renderedDown reports whether the primary's networkd files rank it as one not reaching the check:
// what a daemon before this one found.
func (h *Hostd) renderedDown() bool {
	up, down := kairos.RankPrimary(h.R.Spec.Host, h.mode(), false), kairos.RankPrimary(h.R.Spec.Host, h.mode(), true)
	if up == down {
		return false // no uplink, or not in use: its files do not tell
	}
	f := h.netFiles()
	file, _, _ := f.lastResort()
	metric := fmt.Sprintf("Metric=%d\n", down.Metric)
	for _, p := range []string{f.overrideUnit(), file} {
		if raw, err := os.ReadFile(p); err == nil {
			return strings.Contains(string(raw), metric) // networkd takes the first
		}
	}
	return false
}

// checkUplink asks for host.uplinks.check through the link iface alone; nil when the page answers,
// an error when nothing does, or a captive portal in its place.
func (h *Hostd) checkUplink(ctx context.Context, iface string) error {
	ctx, cancel := context.WithTimeout(ctx, uplinkTimeout)
	defer cancel()
	raw := h.R.Spec.Host.Uplinks.CheckURL()
	if h.CheckUplink != nil {
		return h.CheckUplink(ctx, iface, raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	ip, err := h.resolveOn(ctx, iface, u.Hostname())
	if err != nil {
		return err
	}
	d := net.Dialer{Control: bindToDevice(iface)}
	return checkOnline(ctx, raw, func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
	})
}

// resolveOn is an IPv4 address of host, asked of iface's own DNS servers through it.
func (h *Hostd) resolveOn(ctx context.Context, iface, host string) (netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip, nil
	}
	out, err := h.Host.Run(ctx, Cmd{Args: []string{"resolvectl", "query", "--interface=" + iface, "-4", "--cache=no", "--legend=no", host}})
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%s does not resolve on %s: %w", host, iface, err)
	}
	for _, w := range strings.Fields(string(out)) {
		if ip, err := netip.ParseAddr(w); err == nil && ip.Is4() {
			return ip, nil
		}
	}
	return netip.Addr{}, fmt.Errorf("%s has no IPv4 address on %s", host, iface)
}

// checkOnline asks for page raw with dial, and judges the answer as NetworkManager does: its
// X-NetworkManager-Status header says online, whatever its status, or its body starts with
// onlineBody. Any other is a captive portal's.
func checkOnline(ctx context.Context, raw string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return err
	}
	c := http.Client{
		Transport:     &http.Transport{DialContext: dial, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if strings.EqualFold(res.Header.Get("X-NetworkManager-Status"), "online") {
		return nil
	}
	got, _ := bufio.NewReader(io.LimitReader(res.Body, int64(len(onlineBody)))).Peek(len(onlineBody))
	if string(got) == onlineBody {
		return nil
	}
	return fmt.Errorf("%s answered %s without NetworkManager's mark: a captive portal, or a page that is no connectivity check", raw, res.Status)
}
