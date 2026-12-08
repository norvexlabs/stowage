// Package vsphere is what OpenTofu's vSphere provider (vmware/vsphere) cannot do about a VM: power
// it off and on. It speaks vCenter's REST API (the vSphere Automation API, /api, vCenter 7.0 Update 2
// or later), reading the same environment as that provider, so a root that sets it for the provider
// sets it for this too.
package vsphere

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The environment read, as vmware/vsphere reads it.
const (
	ServerVar   = "VSPHERE_SERVER"
	UserVar     = "VSPHERE_USER"
	PasswordVar = "VSPHERE_PASSWORD"
	InsecureVar = "VSPHERE_ALLOW_UNVERIFIED_SSL"
)

// sessionHeader carries the session's token on every call after the login.
const sessionHeader = "vmware-api-session-id"

// poll is how often a power state is read while waiting for it.
var poll = 2 * time.Second

// The VM's power states, as the API names them.
const (
	poweredOn  = "POWERED_ON"
	poweredOff = "POWERED_OFF"
	suspended  = "SUSPENDED"
)

// Client is a logged-in session with a vCenter's REST API.
type Client struct {
	base    *url.URL
	http    *http.Client
	session string
}

// ParseServer reads ServerVar: a host name or address, with a port or not, and nothing else (the
// provider adds the scheme and the path itself). The API is reached over HTTPS alone: the password
// travels in the login.
func ParseServer(s string) (*url.URL, error) {
	u, err := url.Parse("https://" + s)
	if err != nil || s == "" || strings.ContainsAny(s, "/?#@ ") || u.Hostname() == "" {
		return nil, fmt.Errorf("%s %q: the vCenter's host name or address, with its port or not (vcenter.example.com, 192.0.2.5:8443), no scheme or path", ServerVar, s)
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("%s %q: port %s is not one (1 to 65535)", ServerVar, s, p)
		}
	}
	return &url.URL{Scheme: "https", Host: u.Host}, nil
}

// Insecure reads InsecureVar as the provider does (a boolean, strconv's spellings), unset false.
func Insecure(v string) (bool, error) {
	if v == "" {
		return false, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s %q: true or false", InsecureVar, v)
	}
	return b, nil
}

// Settings is the vCenter getenv names and the account to log in with, checked: nothing is
// reached yet.
type Settings struct {
	base           *url.URL
	user, password string
	insecure       bool
}

// FromEnv reads Settings from the environment the provider reads.
func FromEnv(getenv func(string) string) (Settings, error) {
	base, err := ParseServer(getenv(ServerVar))
	if err != nil {
		return Settings{}, err
	}
	for _, k := range []string{UserVar, PasswordVar} {
		if getenv(k) == "" {
			return Settings{}, fmt.Errorf("%s is not set", k)
		}
	}
	insecure, err := Insecure(getenv(InsecureVar))
	if err != nil {
		return Settings{}, err
	}
	return Settings{base: base, user: getenv(UserVar), password: getenv(PasswordVar), insecure: insecure}, nil
}

// Login opens a session with s's vCenter.
func (s Settings) Login(ctx context.Context) (*Client, error) {
	tc := &tls.Config{}
	if s.insecure {
		tc.InsecureSkipVerify = true //nolint:gosec // the operator's choice, as the provider's
	}
	return Login(ctx, s.base, s.user, s.password, &http.Client{
		Transport: &http.Transport{TLSClientConfig: tc, Proxy: http.ProxyFromEnvironment},
		// The API answers these calls without a redirect: one followed would carry the session's
		// token to the host it names.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
}

// Login opens a session at base with user and password (HTTP basic, POST /api/session).
func Login(ctx context.Context, base *url.URL, user, password string, hc *http.Client) (*Client, error) {
	c := &Client{base: base, http: hc}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url("/api/session"), nil)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(user, password)
	var token string
	if err := c.send(req, http.StatusCreated, &token); err != nil {
		return nil, fmt.Errorf("logging in to %s as %s: %w", base.Host, user, err)
	}
	if token == "" {
		return nil, fmt.Errorf("logging in to %s as %s: no session token in the answer", base.Host, user)
	}
	c.session = token
	return c, nil
}

// Close ends the session (DELETE /api/session); a vCenter ends an idle one by itself, so a failure
// is not reported.
func (c *Client) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = c.call(ctx, http.MethodDelete, "/api/session", http.StatusNoContent, nil)
}

func (c *Client) url(path string) string { return c.base.String() + path }

// Error is an answer of the API's that is not the one asked for: its HTTP status, its error_type
// (NOT_FOUND, ALREADY_IN_DESIRED_STATE, SERVICE_UNAVAILABLE…) and its first message.
type Error struct {
	Status  int
	Type    string
	Message string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("HTTP %d", e.Status)
	if e.Type != "" {
		s += " " + e.Type
	}
	if e.Message != "" {
		s += ": " + e.Message
	}
	return s
}

// is reports whether err is the API's error of type t.
func is(err error, t string) bool {
	var e *Error
	return errors.As(err, &e) && e.Type == t
}

func (c *Client) call(ctx context.Context, method, path string, want int, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, c.url(path), nil)
	if err != nil {
		return err
	}
	req.Header.Set(sessionHeader, c.session)
	return c.send(req, want, out)
}

// maxBody bounds an answer read: the objects read here are small.
const maxBody = 1 << 20

func (c *Client) send(req *http.Request, want int, out any) error {
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL is the caller's to name
		}
		return fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, err)
	}
	if resp.StatusCode != want {
		e := &Error{Status: resp.StatusCode}
		var std struct {
			Type     string `json:"error_type"`
			Messages []struct {
				Default string `json:"default_message"`
			} `json:"messages"`
		}
		if json.Unmarshal(body, &std) == nil {
			e.Type = std.Type
			if len(std.Messages) > 0 {
				e.Message = std.Messages[0].Default
			}
		}
		return fmt.Errorf("%s %s: %w", req.Method, req.URL.Path, e)
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(bytes.NewReader(body)).Decode(out); err != nil {
		return fmt.Errorf("%s %s: the answer is not the API's: %w", req.Method, req.URL.Path, err)
	}
	return nil
}

// vmRe is a VM's managed object id, as vsphere_virtual_machine's moid gives it.
var vmRe = regexp.MustCompile(`^vm-[0-9]+$`)

// uuidRe is a BIOS UUID, as vsphere_virtual_machine's id gives it.
var uuidRe = regexp.MustCompile(`^[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}$`)

// CheckVM refuses a VM's moid or BIOS UUID that is not one.
func CheckVM(moid, uuid string) error {
	if !vmRe.MatchString(moid) {
		return fmt.Errorf("--vm %q: the VM's managed object id, vm-<number> (vsphere_virtual_machine's moid)", moid)
	}
	if !uuidRe.MatchString(uuid) {
		return fmt.Errorf("--uuid %q: the VM's BIOS UUID, 8-4-4-4-12 hexadecimal digits (vsphere_virtual_machine's id)", uuid)
	}
	return nil
}

// ErrGone is a VM its moid no longer names: removed, or its moid now another VM's.
var ErrGone = errors.New("no such VM")

// GoneError says which VM is gone and why.
type GoneError struct{ VM, UUID, Other string }

func (e *GoneError) Error() string {
	if e.Other != "" {
		return fmt.Sprintf("the VM %s is not the one of BIOS UUID %s (it is %s's): the VM was removed or registered again", e.VM, e.UUID, e.Other)
	}
	return fmt.Sprintf("the VM %s (BIOS UUID %s) is not on the vCenter", e.VM, e.UUID)
}

func (e *GoneError) Unwrap() error { return ErrGone }

// check reads moid's identity (GET /api/vcenter/vm/{vm}) and its power state: a VM whose BIOS UUID
// is not uuid is not the one meant, and is never acted on.
func (c *Client) check(ctx context.Context, moid, uuid string) (string, error) {
	var vm struct {
		Identity *struct {
			Name     string `json:"name"`
			BiosUUID string `json:"bios_uuid"`
		} `json:"identity"`
		Power string `json:"power_state"`
	}
	if err := c.call(ctx, http.MethodGet, "/api/vcenter/vm/"+moid, http.StatusOK, &vm); err != nil {
		if is(err, "NOT_FOUND") {
			return "", &GoneError{VM: moid, UUID: uuid}
		}
		return "", err
	}
	if vm.Identity == nil {
		return "", fmt.Errorf("the vCenter gives the VM %s no identity: it needs vCenter 7.0 Update 2 or later", moid)
	}
	if !strings.EqualFold(vm.Identity.BiosUUID, uuid) {
		return "", &GoneError{VM: moid, UUID: uuid, Other: vm.Identity.Name}
	}
	return vm.Power, nil
}

func (c *Client) power(ctx context.Context, moid string) (string, error) {
	var p struct {
		State string `json:"state"`
	}
	err := c.call(ctx, http.MethodGet, "/api/vcenter/vm/"+moid+"/power", http.StatusOK, &p)
	return p.State, err
}

// act posts a power action (start, stop): whether it changed the VM, as a VM already in the state
// asked (another client's change) is not an error.
func (c *Client) act(ctx context.Context, moid, action string) (bool, error) {
	err := c.call(ctx, http.MethodPost, "/api/vcenter/vm/"+moid+"/power?action="+action, http.StatusNoContent, nil)
	if is(err, "ALREADY_IN_DESIRED_STATE") {
		return false, nil
	}
	return err == nil, err
}

// guestPower is moid's guest's power state (RUNNING, SHUTTING_DOWN, NOT_RUNNING when VMware Tools
// do not run…) and whether it takes a shutdown now.
func (c *Client) guestPower(ctx context.Context, moid string) (string, bool, error) {
	var g struct {
		State string `json:"state"`
		Ready bool   `json:"operations_ready"`
	}
	err := c.call(ctx, http.MethodGet, "/api/vcenter/vm/"+moid+"/guest/power", http.StatusOK, &g)
	return g.State, g.State == "RUNNING" && g.Ready, err
}

// sleep waits poll, never past end (zero: no end), or until ctx is done (its error).
func sleep(ctx context.Context, end time.Time) error {
	d := poll
	if !end.IsZero() {
		d = min(d, time.Until(end))
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(max(d, 0)):
		return nil
	}
}

// State is the power state of a VM, as `vm vsphere power` reports it.
func State(api string) string {
	switch api {
	case poweredOn:
		return "on"
	case poweredOff:
		return "off"
	case suspended:
		return "suspended"
	}
	return strings.ToLower(api)
}

// Read is moid's power state, the VM checked to be uuid's.
func (c *Client) Read(ctx context.Context, moid, uuid string) (string, error) {
	s, err := c.check(ctx, moid, uuid)
	return State(s), err
}

// Off powers moid off, its guest given shutdownWait to shut down: once VMware Tools take it, the
// guest is asked to shut down (once, and never once shutdownWait ran out); a guest shutting down
// already, or whose Tools are not up yet (a guest still booting), is waited for. A VM still on when
// shutdownWait runs out — its guest never took the shutdown, or did not end it — and a suspended
// one (no guest runs to shut down) are forced off when force, else refused. A VM off already is
// left, at any step. It reports whether this run forced it off.
func (c *Client) Off(ctx context.Context, moid, uuid string, shutdownWait time.Duration, force bool, log io.Writer) (bool, error) {
	s, err := c.check(ctx, moid, uuid)
	if err != nil || s == poweredOff {
		return false, err
	}
	hard := func(why string) (bool, error) {
		if s, err := c.power(ctx, moid); err != nil || s == poweredOff {
			return false, err
		}
		if !force {
			return false, fmt.Errorf("the VM %s %s: power it off in vSphere, or run again without --force=false", moid, why)
		}
		forced, err := c.act(ctx, moid, "stop")
		if err != nil {
			return false, err
		}
		if forced {
			fmt.Fprintf(log, "the VM %s %s: powered it off\n", moid, why)
		}
		// The API's stop answers once the VM is off: nothing more is read, which could fail and
		// lose that this run forced it.
		return forced, nil
	}
	if s == suspended {
		return hard("is suspended (its guest cannot shut down)")
	}
	end := time.Now().Add(shutdownWait)
	asked := false
	guest := ""
	for {
		s, err := c.power(ctx, moid)
		if err != nil || s == poweredOff {
			return false, err
		}
		if s == suspended {
			return hard("is suspended (its guest cannot shut down)")
		}
		var ready bool
		if guest, ready, err = c.guestPower(ctx, moid); err != nil {
			return false, err
		}
		if guest == "SHUTTING_DOWN" { // asked by this run, or by an earlier one cut off
			asked = true
		}
		if !time.Now().Before(end) {
			break
		}
		if ready && !asked {
			err := c.call(ctx, http.MethodPost, "/api/vcenter/vm/"+moid+"/guest/power?action=shutdown", http.StatusNoContent, nil)
			switch {
			case err == nil:
				asked = true
				continue // read at once: a guest quick to shut down is not slept on
			// Tools stopped, the VM off or busy meanwhile: read again at the next pass.
			case is(err, "SERVICE_UNAVAILABLE"), is(err, "NOT_ALLOWED_IN_CURRENT_STATE"), is(err, "RESOURCE_BUSY"):
			default:
				return false, err
			}
		}
		if err := sleep(ctx, end); err != nil {
			return false, err
		}
	}
	if !asked {
		return hard(fmt.Sprintf("was not asked to shut its guest down within %s (guest %s)", shutdownWait, guest))
	}
	return hard(fmt.Sprintf("is not off within %s, its guest's shutdown asked", shutdownWait))
}

// On powers moid on (a suspended VM resumes); a VM on already is left.
func (c *Client) On(ctx context.Context, moid, uuid string) error {
	s, err := c.check(ctx, moid, uuid)
	if err != nil || s == poweredOn {
		return err
	}
	if _, err := c.act(ctx, moid, "start"); err != nil {
		return err
	}
	return nil // the API's start answers once the VM is on
}
