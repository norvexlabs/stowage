package install

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/kairos"
	"github.com/norvexlabs/stowage/internal/spec"
)

// stackAnswers makes e's stack answer as running services, api at 10.1.2.3 on its network, and at
// 10.9.9.9 on an internal one whose name sorts first.
func stackAnswers(e *env, ps string) {
	e.docker.answer = func(a string) ([]byte, bool, error) {
		switch {
		case strings.HasSuffix(a, "ps --all --format json"):
			return []byte(ps), true, nil
		case strings.HasSuffix(a, "ps --quiet api"):
			return []byte("c0ffee\n"), true, nil
		case a == "inspect --format {{json .NetworkSettings.Networks}} c0ffee":
			return []byte(`{"z_other":{"IPAddress":"","NetworkID":"n3"},"notes_default":{"IPAddress":"10.1.2.3","NetworkID":"n2"},"notes_db":{"IPAddress":"10.9.9.9","NetworkID":"n1"}}` + "\n"), true, nil
		case a == "network inspect --format {{.Internal}} n1 n2":
			return []byte("true\nfalse\n"), true, nil
		case strings.Contains(a, " logs "):
			return []byte("a line\n"), true, nil
		}
		return nil, false, nil
	}
}

const healthyStack = `{"Service":"api","State":"running","Health":"","Image":"a"}
{"Service":"postgres","State":"running","Health":"healthy","Image":"p"}
{"Service":"migrate","State":"exited","Health":"","Image":"a","ExitCode":0}
`

// prober is the stack's health endpoint: it answers status and body, and records the addresses
// dialed.
type prober struct {
	mu     sync.Mutex
	status int
	body   string
	dialed []string
	asked  int
}

func (p *prober) client(t *testing.T) *http.Client {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.asked++
		if r.URL.Path != "/healthz/ready" && r.URL.Path != "/ready" {
			w.WriteHeader(404)
			return
		}
		w.WriteHeader(p.status)
		fmt.Fprint(w, p.body)
	}))
	t.Cleanup(srv.Close)
	return &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		p.mu.Lock()
		p.dialed = append(p.dialed, addr)
		p.mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
	}}}
}

// gateEnv is a VM install of 1.0.0 booted as mode, the boot assessment holding vars, a passive
// system kept when passive.
type gateEnv struct {
	*env
	host  *fakeHost
	probe *prober
	gate  *Gate
}

func newGate(t *testing.T, mode string, vars map[string]string, passive bool) *gateEnv {
	t.Helper()
	e := vmEnv(t, "1.0.0")
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	stackAnswers(e, healthyStack)
	cos, state := t.TempDir(), t.TempDir()
	if mode != "" {
		if err := os.WriteFile(filepath.Join(cos, mode+"_mode"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var kv []string
	for k, v := range vars {
		kv = append(kv, k+"="+v)
	}
	if err := editEnv(filepath.Join(state, assessFile), kv); err != nil {
		t.Fatal(err)
	}
	if passive {
		if err := os.MkdirAll(filepath.Join(state, "cOS"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(state, passiveImage), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g := &gateEnv{env: e, host: &fakeHost{}, probe: &prober{status: 200, body: `{"status":"ready"}`}}
	g.gate = &Gate{In: e.installer(func(o *Options) { vm(o); o.Cos = cos }), Host: g.host, Probe: g.probe.client(t), State: state, Unit: time.Microsecond,
		Now: func() time.Time { return time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC) }}
	return g
}

func (g *gateEnv) vars() map[string]string {
	g.t.Helper()
	v, err := assessment{dir: g.gate.State}.read()
	if err != nil {
		g.t.Fatal(err)
	}
	return v
}

func (g *gateEnv) rebooted() bool {
	return strings.Contains(fmt.Sprint(g.host.calls()), "systemctl reboot")
}

var onTrial = map[string]string{assessEnable: "yes", assessTentative: "yes"}

func TestTheGateMarksAHealthyBootOnTrialGood(t *testing.T) {
	t.Parallel()
	g := newGate(t, "active", onTrial, true)
	if err := g.gate.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v := g.vars(); v[assessEnable] != "" || v[assessTentative] != "" {
		t.Errorf("the boot is not marked good: %v", v)
	}
	if g.rebooted() {
		t.Error("rebooted")
	}
	// Asked at api's address on the stack's network, on the provider's port.
	if fmt.Sprint(g.probe.dialed) != "[10.1.2.3:8000]" {
		t.Errorf("dialed %v", g.probe.dialed)
	}
	if !strings.Contains(g.log.String(), "the upgrade is kept") {
		t.Errorf("log: %s", g.log)
	}
	// The partition is written read-write, then read-only again.
	var mounts []string
	for _, c := range g.host.calls() {
		if c[0] == "mount" {
			mounts = append(mounts, c[2])
		}
	}
	if fmt.Sprint(mounts) != "[remount,rw remount,ro]" {
		t.Errorf("mounts %v", mounts)
	}
}

// A first boot that took a newer release's OS runs it on trial, its install waiting for what
// `vm create` gives over SSH: the gate clears the marks, or the next boot falls back to the older OS.
func TestAGateWithNoInstallClearsATrialOnly(t *testing.T) {
	t.Parallel()
	always := map[string]string{assessAlways: "yes", assessTentative: "yes"}
	this := "release:\n  version: 1.0.0\n  revision: 1\n  tag: 1.0.0-1\n  os: sha256:0\n"
	for name, c := range map[string]struct {
		mode, mark, settings, boot string
		vars                       map[string]string
		editErr                    error
		cleared                    bool
		want                       string // in the error, or else in the log
	}{
		"switched, on trial":              {mode: "active", mark: "1.0.0 1", settings: this, vars: onTrial, cleared: true, want: "is marked good"},
		"switched, always on trial":       {mode: "active", mark: "1.0.0 1", settings: this, vars: always, cleared: true, want: "is marked good"},
		"not switched, on trial":          {mode: "active", settings: this, vars: onTrial, want: "nothing to judge"},
		"switched to another, on trial":   {mode: "active", mark: "3.0.0 1", settings: this, vars: onTrial, want: "nothing to judge"},
		"a mark of another release":       {mode: "active", mark: "0.9.0 1", settings: "release:\n  version: 0.9.0\n  revision: 1\n  tag: 0.9.0-1\n  os: sha256:0\n", vars: onTrial, want: "nothing to judge"},
		"a mark of another revision":      {mode: "active", mark: "1.0.0 2", settings: this, vars: onTrial, want: "nothing to judge"},
		"an empty mark":                   {mode: "active", mark: " ", settings: this, vars: onTrial, want: "nothing to judge"},
		"a mark naming a tag":             {mode: "active", mark: "1.0.0-1", settings: this, vars: onTrial, want: "nothing to judge"},
		"an upgrade's, no settings":       {mode: "active", mark: "1.0.0 1", vars: onTrial, cleared: true, want: "is marked good"},
		"switched, not on trial":          {mode: "active", mark: "1.0.0 1", settings: this, vars: map[string]string{assessEnable: "yes"}, want: "nothing to judge"},
		"switched, passive":               {mode: "passive", mark: "1.0.0 1", settings: this, vars: onTrial, want: "nothing to judge"},
		"switched, on trial, boot failed": {mode: "active", mark: "1.0.0 1", settings: this, vars: onTrial, boot: "failed", cleared: true, want: "is marked good"},
		"switched, on trial, edit fails":  {mode: "active", mark: "1.0.0 1", settings: this, vars: onTrial, editErr: errors.New("read-only"), want: "switched to good failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := vmEnv(t, "1.0.0")
			e.r.Manifest.Tag = "" // an OS bundle's installer carries no tag
			if c.mark != "" {
				if err := os.WriteFile(osSwitchFile(e.dir), []byte(c.mark+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			path := filepath.Join(t.TempDir(), "install.yaml")
			if c.settings != "" {
				if err := os.WriteFile(path, []byte(c.settings), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cos, state := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(cos, c.mode+"_mode"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			var kv []string
			for k, v := range c.vars {
				kv = append(kv, k+"="+v)
			}
			if err := editEnv(filepath.Join(state, assessFile), kv); err != nil {
				t.Fatal(err)
			}
			host := &fakeHost{boot: c.boot, editErr: c.editErr}
			g := &Gate{In: e.installer(func(o *Options) { vm(o); o.Cos = cos; o.Settings = path }), Host: host, State: state, Unit: time.Microsecond}
			err := g.Run(context.Background())
			failing := c.editErr != nil
			switch {
			case failing && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Errorf("err %v, want %q", err, c.want)
			case !failing && err != nil:
				t.Fatal(err)
			case !failing && !strings.Contains(e.log.String(), c.want):
				t.Errorf("log %s, want %q", e.log, c.want)
			}
			v, rerr := assessment{dir: state}.read()
			if rerr != nil {
				t.Fatal(rerr)
			}
			if cleared := v[assessEnable] == "" && v[assessTentative] == ""; cleared != c.cleared {
				t.Errorf("cleared %v, want %v: %v", cleared, c.cleared, v)
			}
			if strings.Contains(fmt.Sprint(host.calls()), "reboot") {
				t.Error("rebooted")
			}
			// The verdict says nothing was judged, or that marking the switched OS good failed.
			verdict, trial := verdictNotInstalled, c.cleared
			if failing {
				verdict, trial = verdictWentBack, true
			}
			if j := ofKind(held(t, e.dir), evBootJudged); len(j) != 1 || j[0].Verdict != verdict || j[0].OnTrial == nil || *j[0].OnTrial != trial || j[0].Reboots == nil || *j[0].Reboots {
				t.Errorf("verdict %+v, want %s on trial %v", j, verdict, trial)
			}
		})
	}
}

// The first install of the OS a first boot switched to, unhealthy on trial: the passive system,
// the OS it switched from, holds no install, so the gate keeps this one.
func TestAGateKeepsTheOSAFirstBootSwitchedTo(t *testing.T) {
	t.Parallel()
	for name, upgraded := range map[string]bool{"before an upgrade": false, "after an upgrade": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGate(t, "active", onTrial, true)
			g.probe.status = 503
			g.gate.In.R.Manifest.Tag = "" // an OS bundle's installer carries no tag
			if err := os.WriteFile(osSwitchFile(g.dir), []byte("1.0.0 1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			g.gate.In.O.Settings = filepath.Join(t.TempDir(), "install.yaml")
			if err := os.WriteFile(g.gate.In.O.Settings, []byte("release:\n  version: 1.0.0\n  revision: 1\n  tag: 1.0.0-1\n  os: sha256:0\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if upgraded { // a previous release kept: the passive system holds it
				if err := os.MkdirAll(filepath.Join(g.dir, PrevDir), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(g.dir, PrevDir, prevState), []byte("{}"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			err := g.gate.Run(context.Background())
			kept := err != nil && strings.Contains(err.Error(), "holds no release to go back to")
			if kept == upgraded || g.rebooted() != upgraded {
				t.Fatalf("kept %v, rebooted %v, want kept %v: %v", kept, g.rebooted(), !upgraded, err)
			}
			if v := g.vars(); (v[assessTentative] == "") == upgraded {
				t.Errorf("the marks: %v", v)
			}
		})
	}
}

func TestAnUnhealthyBootOnTrialKeepsDiagnosticsAndFallsBack(t *testing.T) {
	t.Parallel()
	g := newGate(t, "active", onTrial, true)
	g.probe.status = 503
	err := g.gate.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "api:8000/healthz/ready answered 503, not 200") {
		t.Fatalf("%v", err)
	}
	if !g.rebooted() {
		t.Error("no reboot into the passive system")
	}
	if v := g.vars(); v[assessEnable] != "yes" || v[assessTentative] != "yes" {
		t.Errorf("the assessment changed: %v", v)
	}
	dir := filepath.Join(g.dir, FailedBootsDir, "000001-1.0.0-r1")
	if !strings.Contains(err.Error(), dir) {
		t.Errorf("the error does not name %s: %v", dir, err)
	}
	for _, f := range []string{failedBootFile, "boot.log", "ps.json", "logs-api.txt", "logs-postgres.txt", "logs-migrate.txt"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Error(err)
		}
	}
	fb := lastFailedBoot(g.dir)
	if fb == nil || fb.Release != (Version{"1.0.0", 1}) || !strings.Contains(fb.Reason, "answered 503") || fb.Dir != dir {
		t.Errorf("%+v", fb)
	}
}

func TestAGateOnTrialKeepsTheSystemWhenGoingBackIsRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		barriers []string
		kept     bool
	}{
		"a barrier":     {[]string{"7 (drop x)"}, true},
		"going back ok": {nil, false},
	} {
		e, d, host := upgradedVM(t)
		stackAnswers(e, healthyStack)
		e.schemaAt("7", c.barriers, true)
		if err := editEnv(filepath.Join(d.State, assessFile), []string{assessEnable + "=yes", assessTentative + "=yes"}); err != nil {
			t.Fatal(err)
		}
		p := &prober{status: 503}
		g := &Gate{In: e.installer(vm), Host: host, Probe: p.client(t), State: d.State, Unit: time.Microsecond}
		err := g.Run(context.Background())
		v, _ := assessment{dir: d.State}.read()
		fb := lastFailedBoot(e.dir)
		if fb == nil {
			t.Fatalf("%s: no diagnostics", name)
		}
		var st Status
		call(t, d.Handler(), "GET", "/v1/status", nil, &st)
		if !c.kept {
			if !strings.Contains(fmt.Sprint(host.calls()), "systemctl reboot") || fb.Kept != "" || st.FailedBoot.Kept != "" {
				t.Errorf("%s: no fallback: %v, kept %q", name, err, fb.Kept)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), "this system is kept, as going back is refused: refusing: the database carries 7 (drop x)") {
			t.Errorf("%s: %v", name, err)
		}
		if strings.Contains(fmt.Sprint(host.calls()), "systemctl reboot") {
			t.Errorf("%s: rebooted into a release that cannot start", name)
		}
		// Marked as a good boot: the next boot keeps this system too.
		if v[assessEnable] != "" || v[assessTentative] != "" {
			t.Errorf("%s: the boot is not marked kept: %v", name, v)
		}
		if !strings.Contains(fb.Kept, "the database carries 7 (drop x)") || st.FailedBoot == nil || st.FailedBoot.Kept != fb.Kept {
			t.Errorf("%s: kept %q, status %+v", name, fb.Kept, st.FailedBoot)
		}
		// The install is left as it ran: the dry rollback changed nothing.
		if _, err := os.Stat(filepath.Join(e.dir, PrevDir, prevState)); err != nil {
			t.Errorf("%s: the previous release is gone: %v", name, err)
		}
	}
}

func TestTheGateFallsBackOnlyFromABootOnTrial(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		mode    string
		vars    map[string]string
		passive bool
		want    string
	}{
		// GRUB's side of the assessment did not mark the attempt: a reboot would boot this again.
		"not marked":     {"active", map[string]string{assessEnable: "yes"}, true, "not healthy"},
		"no upgrade":     {"active", nil, true, "not healthy"},
		"passive":        {"passive", onTrial, true, "not healthy"},
		"recovery":       {"recovery", onTrial, true, "not healthy"},
		"no passive":     {"active", onTrial, false, "no passive system to go back to"},
		"always enabled": {"active", map[string]string{assessAlways: "yes", assessTentative: "yes"}, true, ""},
	} {
		g := newGate(t, c.mode, c.vars, c.passive)
		g.probe.status = 503
		err := g.gate.Run(context.Background())
		if err == nil {
			t.Fatalf("%s: healthy", name)
		}
		if c.want == "" {
			if !g.rebooted() {
				t.Errorf("%s: no reboot", name)
			}
			continue
		}
		if g.rebooted() || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: rebooted %v, %v", name, g.rebooted(), err)
		}
		if lastFailedBoot(g.dir) == nil {
			t.Errorf("%s: no diagnostics", name)
		}
	}
}

func TestAHealthyBootOffTrialChangesNothing(t *testing.T) {
	t.Parallel()
	g := newGate(t, "passive", onTrial, true)
	if err := g.gate.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v := g.vars(); v[assessEnable] != "yes" || v[assessTentative] != "yes" {
		t.Errorf("the fallback's assessment changed: %v", v)
	}
	if len(g.host.calls()) > 0 {
		t.Errorf("ran %v", g.host.calls())
	}
}

// The boot that crosses a schema baseline has deadline_after_reset_s to be healthy; any other,
// deadline_s.
func TestTheCrossingsBootHasItsOwnDeadline(t *testing.T) {
	t.Parallel()
	for _, crossed := range []string{"boot-1", "boot-0"} {
		g := newGate(t, "active", onTrial, true)
		g.gate.In.R.Spec.Shapes.Kairos = &spec.KairosShape{HealthGate: &spec.HealthGate{DeadlineS: 1, DeadlineAfterResetS: 10_000_000, PollS: 1}}
		g.gate.In.O.BootIDFile = filepath.Join(t.TempDir(), "boot_id")
		for p, id := range map[string]string{g.gate.In.O.BootIDFile: "boot-1", filepath.Join(g.dir, crossingBootFile): crossed} {
			if err := os.WriteFile(p, []byte(id+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		g.probe.status = 503
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			for ctx.Err() == nil { // healthy long past deadline_s
				time.Sleep(time.Millisecond)
				g.probe.mu.Lock()
				if g.probe.asked >= 20 {
					g.probe.status = 200
				}
				g.probe.mu.Unlock()
			}
		}()
		err := g.gate.Run(ctx)
		cancel()
		if own := crossed == "boot-1"; (err == nil) != own || g.rebooted() == own || strings.Contains(g.log.String(), "this boot crosses a schema baseline") != own {
			t.Errorf("the crossing's boot %v: %v\n%s", own, err, g.log)
		}
	}
}

func TestTheGateWaitsUntilTheDeadline(t *testing.T) {
	t.Parallel()
	g := newGate(t, "active", onTrial, true)
	g.gate.In.R.Spec.Shapes.Kairos = &spec.KairosShape{HealthGate: &spec.HealthGate{DeadlineS: 10_000_000, DeadlineAfterResetS: 10_000_000, PollS: 1}}
	g.probe.status = 503
	go func() {
		// Healthy once the gate asked twice.
		for {
			time.Sleep(time.Millisecond)
			g.probe.mu.Lock()
			if g.probe.asked >= 2 {
				g.probe.status = 200
				g.probe.mu.Unlock()
				return
			}
			g.probe.mu.Unlock()
		}
	}()
	if err := g.gate.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if g.rebooted() || g.vars()[assessTentative] != "" {
		t.Error("not marked good")
	}
	if !strings.Contains(g.log.String(), "not healthy yet") {
		t.Errorf("log: %s", g.log)
	}
}

func TestAFailedBootFailsTheGateAtOnce(t *testing.T) {
	t.Parallel()
	g := newGate(t, "active", onTrial, true)
	g.gate.Unit = time.Hour // waiting would never end
	g.host.boot = "failed"
	err := g.gate.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "notes.service failed (its journal, in the failed boot's diagnostics as boot.log, tells why)") || !g.rebooted() {
		t.Fatalf("%v, rebooted %v", err, g.rebooted())
	}
}

// The boot's own error, the last its installer printed, is the gate's reason, kept with the
// failed boot's diagnostics.
func TestAFailedBootsErrorIsTheGatesReason(t *testing.T) {
	t.Parallel()
	g := newGate(t, "active", onTrial, true)
	g.host.boot = "failed"
	g.host.journal = "the install runs notes 1.0.0 (revision 1); this OS carries 2.0.0 (revision 1): upgrading\nerror: an earlier error\nnotes 1.0.0 is running\nerror: missing required input(s) the release adds, which the upgrade did not give: SMTP_HOST\n"
	const want = "notes.service failed: missing required input(s) the release adds, which the upgrade did not give: SMTP_HOST"
	if err := g.gate.Run(context.Background()); err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%v", err)
	}
	dirs, _ := filepath.Glob(filepath.Join(g.dir, FailedBootsDir, "*", failedBootFile))
	if len(dirs) != 1 || !strings.Contains(read(t, dirs[0]), want) {
		t.Errorf("diagnostics %v", dirs)
	}
}

// The unit's own error is read from its installer's lines: a multi-line one whole; the error of
// an installer it ran that exited beside the run's; none when the journal does not end on one.
func TestABootFailureIsTheErrorTheInstallerEndedOn(t *testing.T) {
	t.Parallel()
	const generic = "notes.service failed (its journal, in the failed boot's diagnostics as boot.log, tells why)"
	for name, c := range map[string]struct{ journal, want string }{
		"multi-line": {"upgrading\nerror: route docs on port 8080\nthe boot into 2.0.0-1 would refuse it\n", "notes.service failed: route docs on port 8080 the boot into 2.0.0-1 would refuse it"},
		"a child's":  {"error: port 443 is taken\nerror: bringing notes 1.0.0 up before the upgrade: /usr/local/notes/notes-stow exited with status 1\n", "notes.service failed: bringing notes 1.0.0 up before the upgrade: /usr/local/notes/notes-stow exited with status 1 (port 443 is taken)"},
		"a multi-line child's": {"error: route docs on port 8080\nthe boot into 2.0.0-1 would refuse it\nerror: bringing notes 1.0.0 up before the upgrade: /x/notes-stow exited with status 3\n",
			"notes.service failed: bringing notes 1.0.0 up before the upgrade: /x/notes-stow exited with status 3 (route docs on port 8080 the boot into 2.0.0-1 would refuse it)"},
		// A warning the run prints after the child's error is no part of it.
		"a warning after": {"error: port 443 is taken\nnote: X: kept\nwarning: removing /x: denied\nerror: bringing notes 1.0.0 up before the upgrade: /x/notes-stow exited with status 1\n",
			"notes.service failed: bringing notes 1.0.0 up before the upgrade: /x/notes-stow exited with status 1 (port 443 is taken)"},
		// A child that printed no error of its own gets none from further back.
		"a silent child": {"error: an earlier run's\n" + strings.Repeat("waiting\n", bootErrorLines) + "panic: x\nerror: bringing notes 1.0.0 up before the upgrade: /x/notes-stow exited with status 2\n",
			"notes.service failed: bringing notes 1.0.0 up before the upgrade: /x/notes-stow exited with status 2"},
		"killed": {"error: a hook's retry\n" + strings.Repeat("waiting for the database\n", bootErrorLines), generic},
		// The bound's other side: an error with the lines it goes on with, all in reach.
		"in reach": {"error: a long one\n" + strings.Repeat("on\n", bootErrorLines-1), "notes.service failed: a long one" + strings.Repeat(" on", bootErrorLines-1)},
		"none":     {"the boot's journal\n", generic},
	} {
		h := &fakeHost{journal: c.journal}
		if got := bootFailure(context.Background(), h, "notes.service", "notes-stow"); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
		if calls := fmt.Sprint(h.calls()); !strings.Contains(calls, "--identifier notes-stow") {
			t.Errorf("%s: read %s", name, calls)
		}
	}
}

func TestTheGateJudgesTheOSsRelease(t *testing.T) {
	t.Parallel()
	g := newGate(t, "active", onTrial, true)
	g.gate.In.R, _ = bundledInstaller(t, "2.0.0", 1, nil)
	err := g.gate.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "the install runs 1.0.0 (revision 1), not 2.0.0 (revision 1)") {
		t.Fatalf("%v", err)
	}
}

func TestNoInstallNothingToJudge(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	host := &fakeHost{}
	if err := (&Gate{In: e.installer(vm), Host: host, State: t.TempDir()}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(host.calls()) > 0 {
		t.Errorf("ran %v", host.calls())
	}
}

func TestMarkingGoodFailsLoudly(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*fakeHost){
		"editenv": func(h *fakeHost) { h.editErr = errors.New("no space") },
		"remount": func(h *fakeHost) { h.remountErr = errors.New("busy") },
	} {
		g := newGate(t, "active", onTrial, true)
		set(g.host)
		err := g.gate.Run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "the next boot would fall back") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestReadyJudgesEveryService(t *testing.T) {
	t.Parallel()
	for ps, want := range map[string]string{
		healthyStack: "",
		`{"Service":"api","State":"running","Health":"unhealthy","Image":"a"}`: "api is unhealthy",
		`{"Service":"api","State":"running","Health":"starting","Image":"a"}`:  "api is starting",
		`{"Service":"api","State":"restarting","Health":"","Image":"a"}`:       "api is restarting",
		`{"Service":"api","State":"created","Health":"","Image":"a"}`:          "api is created",
		`{"Service":"web","State":"exited","Health":"","Image":"w","ExitCode":1}` + "\n" +
			`{"Service":"api","State":"running","Health":"","Image":"a"}`: "web exited with code 1",
		"": "no service of the stack runs",
	} {
		g := newGate(t, "", nil, false)
		stackAnswers(g.env, ps)
		err := g.gate.In.ready(context.Background(), g.readEnv(), g.gate.Probe, nil)
		if want == "" {
			if err != nil {
				t.Errorf("%q: %v", ps, err)
			}
			continue
		}
		if err == nil || err.Error() != want {
			t.Errorf("%q: %v, want %q", ps, err, want)
		}
	}
}

func TestTheHTTPJSONProbeComparesFields(t *testing.T) {
	t.Parallel()
	jsonHealth := func(s *spec.Spec) {
		s.Health = spec.Provider{Name: "http-json", Config: map[string]any{"service": "api", "port": 9090, "path": "/ready",
			"expect": map[string]any{"status": "ready", "workers": 2}}}
	}
	for body, want := range map[string]string{
		`{"status":"ready","workers":2,"other":true}`: "",
		`{"status":"ready","workers":2.0}`:            "",
		`{"status":"starting","workers":2}`:           `api:9090/ready answered status: "starting", not "ready"`,
		`{"status":"ready"}`:                          "api:9090/ready answered workers: nothing, not 2",
		`[1]`:                                         "did not answer a JSON object",
		strings.Repeat(" ", maxProbeAnswer+1) + "{}":  "more than",
	} {
		g := newGate(t, "", nil, false)
		g.gate.In.R, _ = bundledInstaller(t, "1.0.0", 1, jsonHealth)
		g.probe.body = body
		err := g.gate.In.ready(context.Background(), g.readEnv(), g.gate.Probe, nil)
		if want == "" {
			if err != nil {
				t.Errorf("%.40s: %v", body, err)
			}
			continue
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%.40s: %v, want %q", body, err, want)
		}
	}
	g := newGate(t, "", nil, false)
	g.gate.In.R, _ = bundledInstaller(t, "1.0.0", 1, jsonHealth)
	g.probe.status = 500
	if err := g.gate.In.ready(context.Background(), g.readEnv(), g.gate.Probe, nil); err == nil || !strings.Contains(err.Error(), "answered 500") {
		t.Errorf("500: %v", err)
	}
}

func TestTheProbeNeedsAnAddress(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ id, nets, internal, want string }{
		"no container":  {"", "", "", "api has no container"},
		"no address":    {"c0ffee", `{"n":{"IPAddress":"","NetworkID":"i"}}`, "", "api has no address on a network"},
		"not an ip":     {"c0ffee", `{"n":{"IPAddress":"x","NetworkID":"i"}}`, "", "api has no address on a network"},
		"internal only": {"c0ffee", `{"b":{"IPAddress":"10.0.0.2","NetworkID":"i2"},"a":{"IPAddress":"10.0.0.1","NetworkID":"i1"}}`, "true\ntrue\n", "api is only on internal networks (a, b), which the host does not reach"},
		"short answer":  {"c0ffee", `{"a":{"IPAddress":"10.0.0.1","NetworkID":"i1"}}`, "", "inspecting api's networks: 0 answers for 1 networks"},
	} {
		g := newGate(t, "", nil, false)
		g.docker.answer = func(a string) ([]byte, bool, error) {
			switch {
			case strings.HasSuffix(a, "ps --all --format json"):
				return []byte(healthyStack), true, nil
			case strings.HasSuffix(a, "ps --quiet api"):
				return []byte(c.id), true, nil
			case strings.HasPrefix(a, "inspect "):
				return []byte(c.nets), true, nil
			case strings.HasPrefix(a, "network inspect "):
				return []byte(c.internal), true, nil
			}
			return nil, false, nil
		}
		if err := g.gate.In.ready(context.Background(), g.readEnv(), g.gate.Probe, nil); err == nil || err.Error() != c.want {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestTheProbeTakesAnIPv6AddressWithoutIPv4(t *testing.T) {
	t.Parallel()
	for nets, want := range map[string]string{
		`{"n":{"IPAddress":"","GlobalIPv6Address":"fd00:db8::5","NetworkID":"i"}}`:                                                          "fd00:db8::5",
		`{"n":{"IPAddress":"10.0.0.5","GlobalIPv6Address":"fd00:db8::5","NetworkID":"i"}}`:                                                  "10.0.0.5",
		`{"a":{"IPAddress":"","GlobalIPv6Address":"","NetworkID":"i0"},"n":{"IPAddress":"","GlobalIPv6Address":"fd00::7","NetworkID":"i"}}`: "fd00::7",
		// On the host's network: the loopback.
		`{"host":{"IPAddress":"","GlobalIPv6Address":"","NetworkID":"h"}}`: "127.0.0.1",
	} {
		g := newGate(t, "", nil, false)
		g.docker.answer = func(a string) ([]byte, bool, error) {
			switch {
			case strings.HasSuffix(a, "ps --quiet api"):
				return []byte("c0ffee"), true, nil
			case strings.HasPrefix(a, "inspect "):
				return []byte(nets), true, nil
			case strings.HasPrefix(a, "network inspect "):
				return []byte("false\n"), true, nil
			}
			return nil, false, nil
		}
		if got, err := g.gate.In.address(context.Background(), g.readEnv(), "api"); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", nets, got, err, want)
		}
	}
}

func TestTheHealthCommandAnswersReady(t *testing.T) {
	t.Parallel()
	cmdHealth := func(s *spec.Spec) {
		s.Health = spec.Provider{Name: "command", Config: map[string]any{"image": "api", "cmd": []any{"notes-api", "ready"}, "env": []any{}}}
	}
	for name, c := range map[string]struct {
		out  string
		err  error
		want string
	}{
		"ready":     {`{"ready": true}`, nil, ""},
		"not ready": {`{"ready": false, "reason": "migrating"}`, nil, "the health command answers not ready: migrating"},
		"no reason": {`{"ready": false}`, nil, "not ready: no reason given"},
		"no ready":  {`{}`, nil, "carries no ready"},
		"no answer": {"", exitCode(2), "the health command has no answer"},
		"fails":     {"", exitCode(1), "the health command: health.ready: exit status 1"},
	} {
		g := newGate(t, "", nil, false)
		g.gate.In.R, _ = bundledInstaller(t, "1.0.0", 1, cmdHealth)
		var asked []any
		g.docker.health = func(req map[string]any) (string, error) {
			asked = append(asked, req["op"])
			return c.out, c.err
		}
		err := g.gate.In.ready(context.Background(), g.readEnv(), nil, nil)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
		if fmt.Sprint(asked) != "[health.ready]" {
			t.Errorf("%s: asked %v", name, asked)
		}
		// Each call's compose file is its own, and removed after.
		if left, _ := filepath.Glob(filepath.Join(g.dir, ".stowage-health-*.yaml")); len(left) > 0 {
			t.Errorf("%s: left %v", name, left)
		}
	}
}

// A health check's container carries the boot it ran in; the gate removes those an earlier boot
// left (a reboot interrupted them), never this boot's, which a running check may own, and none
// when this boot's id does not read.
func TestTheGateRemovesTheHealthContainersOfEarlierBoots(t *testing.T) {
	t.Parallel()
	g := newGate(t, "", nil, false)
	id := filepath.Join(t.TempDir(), "boot_id")
	if err := os.WriteFile(id, []byte("boot2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g.gate.In.O.BootIDFile = id
	var mu sync.Mutex
	var removed []string
	var file string
	healthy := g.docker.answer
	g.docker.answer = func(a string) ([]byte, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case a == "ps --all --filter label="+HealthBootLabel+" --format {{.ID}} {{.Label \""+HealthBootLabel+"\"}}":
			return []byte("aaa boot1\nbbb boot2\nccc \n"), true, nil
		case strings.HasPrefix(a, "rm --force "):
			removed = append(removed, strings.TrimPrefix(a, "rm --force "))
			return nil, true, nil
		case strings.HasSuffix(a, " "+HealthService):
			left, _ := filepath.Glob(filepath.Join(g.dir, ".stowage-health-*_boot2.yaml"))
			if len(left) == 1 {
				raw, _ := os.ReadFile(left[0])
				file = string(raw)
			}
		}
		return healthy(a)
	}
	if err := g.gate.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(removed) != "[aaa ccc]" {
		t.Errorf("removed %v", removed)
	}
	// The check's own container is labelled with this boot, and as a reader.
	g.gate.In.R, _ = bundledInstaller(t, "1.0.0", 1, func(s *spec.Spec) {
		s.Health = spec.Provider{Name: "command", Config: map[string]any{"image": "api", "cmd": []any{"notes-api", "ready"}, "env": []any{}}}
	})
	g.docker.health = func(map[string]any) (string, error) { return `{"ready": true}`, nil }
	if err := g.gate.In.ready(context.Background(), g.readEnv(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(file, HealthBootLabel+": boot2") || !strings.Contains(file, ReaderLabel+": ") {
		t.Errorf("the check's compose file:\n%s", file)
	}
	removed = nil
	g.gate.In.O.BootIDFile = filepath.Join(t.TempDir(), "absent")
	if err := g.gate.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(removed) > 0 {
		t.Errorf("removed with no boot id: %v", removed)
	}
}

// A health command whose container a lifecycle run killed judged nothing: the gate asks once more
// where that was its last poll, and the daemon answers the next request with a new check. A
// command killed each time is not ready.
func TestAKilledHealthCommandIsNoVerdict(t *testing.T) {
	t.Parallel()
	for _, always := range []bool{false, true} {
		g := newGate(t, "", nil, false)
		g.r, _ = bundledInstaller(t, "1.0.0", 1, func(s *spec.Spec) {
			s.Health = spec.Provider{Name: "command", Config: map[string]any{"image": "api", "cmd": []any{"notes-api", "ready"}, "env": []any{}}}
			s.Shapes.Kairos.HealthGate = &spec.HealthGate{DeadlineS: 1, DeadlineAfterResetS: 1, PollS: 1}
		})
		g.gate.In.R = g.r
		g.gate.Unit = time.Nanosecond // the first poll is the last
		asked := 0
		g.docker.health = func(map[string]any) (string, error) {
			if asked++; always && asked < 9 || asked == 1 { // a gate that asked for ever would end
				return "", exitCode(137)
			}
			return `{"ready": true}`, nil
		}
		if err := g.gate.Run(context.Background()); (err != nil) != always || asked != 2 {
			t.Errorf("killed always %v: %v, asked %d", always, err, asked)
		}
		asked = 0
		h := daemon(g.env, &fakeHost{}).Handler()
		var got [2]Health
		for i := range got {
			call(t, h, "GET", "/v1/health", nil, &got[i])
		}
		if got[0].Ready || !strings.Contains(got[0].Reason, "its container was killed") || got[1].Ready == always || asked != 2 {
			t.Errorf("killed always %v: the daemon answered %+v, asked %d", always, got, asked)
		}
	}
}

// deadlines records, for each engine call, whether its context carried a deadline.
type deadlines struct {
	Tool
	mu   sync.Mutex
	seen map[string]bool
}

func (d *deadlines) Run(ctx context.Context, c Cmd) ([]byte, error) {
	_, has := ctx.Deadline()
	d.mu.Lock()
	d.seen[strings.Join(c.Args, " ")] = has
	d.mu.Unlock()
	return d.Tool.Run(ctx, c)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The http probe bounds its request alone by probeTimeout: the service's address is looked up
// under the caller's context, so an engine slow to answer (a loaded first boot) is waited for as
// the gate's poll does, never judged as a service that does not answer.
func TestTheProbeBoundsTheRequestAlone(t *testing.T) {
	t.Parallel()
	g := newGate(t, "", nil, false)
	d := &deadlines{Tool: g.gate.In.O.Docker, seen: map[string]bool{}}
	g.gate.In.O.Docker = d
	client := *g.gate.Probe
	inner := client.Transport
	var bounded atomic.Bool
	client.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		_, has := r.Context().Deadline()
		bounded.Store(has)
		return inner.RoundTrip(r)
	})
	if err := g.gate.In.probeHTTP(context.Background(), g.readEnv(), &client); err != nil {
		t.Fatal(err)
	}
	if !bounded.Load() {
		t.Error("the request is not bounded")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	looked := 0
	for call, has := range d.seen {
		if strings.Contains(call, "ps --quiet api") || strings.HasPrefix(call, "inspect ") || strings.HasPrefix(call, "network inspect ") {
			looked++
			if has {
				t.Errorf("the lookup %q runs under the request's bound", call)
			}
		}
	}
	if looked != 3 {
		t.Errorf("looked up with %v", d.seen)
	}
}

// The diagnostics keep the services as the failed judgement listed them, without listing them
// again; a judgement that did not list them (its boot unit failed first) has them listed then.
func TestTheDiagnosticsKeepTheJudgementsServices(t *testing.T) {
	t.Parallel()
	g := newGate(t, "", nil, false)
	healthy := g.docker.answer
	var listed atomic.Int32
	g.docker.answer = func(a string) ([]byte, bool, error) {
		if strings.HasSuffix(a, "ps --all --format json") {
			listed.Add(1)
		}
		return healthy(a)
	}
	judged := `{"Service":"api","State":"exited","ExitCode":1,"Image":"a"}` + "\n"
	g.gate.ps = []byte(judged)
	dir, err := g.gate.keep(context.Background(), errors.New("api exited 1"), "")
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "ps.json")); string(raw) != judged || listed.Load() != 0 || !fileExists(filepath.Join(dir, "logs-api.txt")) || fileExists(filepath.Join(dir, "logs-postgres.txt")) {
		t.Fatalf("ps.json %q, listed %d times", raw, listed.Load())
	}
	g.gate.ps = nil
	if dir, err = g.gate.keep(context.Background(), errors.New("the boot failed"), ""); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(dir, "ps.json")); string(raw) != healthyStack || listed.Load() != 1 {
		t.Fatalf("ps.json %q, listed %d times", raw, listed.Load())
	}
}

// The diagnostics are numbered in the order the gate keeps them, whatever the clock says (here it
// goes back), and the last keepFailedBoots are kept: a directory of no number counts as the oldest.
func TestOnlyTheLastFailedBootsAreKept(t *testing.T) {
	t.Parallel()
	g := newGate(t, "", nil, false)
	g.probe.status = 503
	unnumbered := filepath.Join(g.dir, FailedBootsDir, "20261010T120000Z-1.0.0-r1")
	if err := os.MkdirAll(unnumbered, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range keepFailedBoots + 1 {
		g.gate.Now = func() time.Time { return time.Date(2026, 10, 10, 12, 0, 59-i, 0, time.UTC) }
		if err := g.gate.Run(context.Background()); err == nil {
			t.Fatal("healthy")
		}
	}
	entries, err := os.ReadDir(filepath.Join(g.dir, FailedBootsDir))
	if err != nil {
		t.Fatal(err)
	}
	var kept []string
	for _, e := range entries {
		kept = append(kept, e.Name())
	}
	if fmt.Sprint(kept) != "[000002-1.0.0-r1 000003-1.0.0-r1 000004-1.0.0-r1 000005-1.0.0-r1 000006-1.0.0-r1]" {
		t.Errorf("kept %v", kept)
	}
	fb := lastFailedBoot(g.dir)
	if fb == nil || !strings.HasSuffix(fb.Dir, "000006-1.0.0-r1") || fb.At != time.Date(2026, 10, 10, 12, 0, 54, 0, time.UTC) {
		t.Errorf("last %+v", fb)
	}
}

// The gate reads its boot's record until a read succeeds, then keeps it for its run: a boot's id
// does not change.
func TestTheGateReadsItsBootOnceItCan(t *testing.T) {
	t.Parallel()
	e := installedVM(t)
	id := filepath.Join(t.TempDir(), "boot_id")
	g := &Gate{In: e.installer(func(o *Options) { vm(o); o.BootIDFile = id })}
	write := func(s string) {
		if err := os.WriteFile(id, []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	g.judged(false, verdictHealthy, "", "", false) // no id yet
	write("boot-1")
	g.boot.next = time.Time{} // the retry's wait passed
	g.judged(false, verdictHealthy, "", "", false)
	write("boot-2")
	g.judged(false, verdictHealthy, "", "", false)
	var ids []string
	for _, ev := range ofKind(held(t, g.In.O.Dir), evBootJudged) {
		ids = append(ids, ev.BootID)
	}
	if strings.Join(ids, ",") != ",boot-1,boot-1" {
		t.Errorf("judged in boots %q", ids)
	}
}

// A healthcheck still starting is not ready yet, named; one that failed fails, as an install's
// start judges them.
func TestTheGateJudgesTheServicesAsAStartDoes(t *testing.T) {
	t.Parallel()
	for ps, want := range map[string]string{
		`{"Service":"api","State":"running","Health":"starting","Image":"a"}` + "\n" + `{"Service":"web","State":"running","Health":"starting","Image":"w"}`: "api, web is starting",
		`{"Service":"api","State":"running","Health":"unhealthy","Image":"a"}`:                                                                               "api is unhealthy",
		`{"Service":"api","State":"exited","Health":"","Image":"a","ExitCode":3}`:                                                                            "api exited with code 3",
		``: "no service of the stack runs",
	} {
		g := newGate(t, "", nil, false)
		g.docker.answer = func(a string) ([]byte, bool, error) {
			if strings.HasSuffix(a, "ps --all --format json") {
				return []byte(ps), true, nil
			}
			return nil, false, nil
		}
		if err := g.gate.In.ready(context.Background(), g.readEnv(), g.gate.Probe, nil); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", ps, err, want)
		}
	}
}

// A `command` provider decoded at run time without env, health's or schema_compat's, is refused
// naming its key, never run with only the variables Stowage provides.
func TestARuntimeCommandWithoutEnvIsRefused(t *testing.T) {
	t.Parallel()
	noEnv := spec.Provider{Name: "command", Config: map[string]any{"image": "api", "cmd": []any{"notes-api", "x"}}}
	g := newGate(t, "", nil, false)
	g.gate.In.R, _ = bundledInstaller(t, "1.0.0", 1, func(s *spec.Spec) {
		s.Health = noEnv
		s.Database.SchemaCompat = noEnv
	})
	ran := 0
	g.docker.health = func(map[string]any) (string, error) { ran++; return `{"ready": true}`, nil }
	const want = "env is required: the keys of the inputs, secrets and safe defaults the command reads ([] for none)"
	if err := g.gate.In.ready(context.Background(), g.readEnv(), nil, nil); err == nil || !strings.Contains(err.Error(), "health: "+want) {
		t.Errorf("health: %v, want %q", err, want)
	}
	var resp map[string]any
	if err := (schema{in: g.gate.In, stack: g.readEnv()}).call(context.Background(), g.readEnv(), map[string]any{"op": "schema.check"}, &resp); err == nil || err.Error() != "database.schema_compat: "+want {
		t.Errorf("schema_compat: %v, want %q", err, want)
	}
	if ran != 0 {
		t.Errorf("the command ran %d times", ran)
	}
}

// Kairos's state directory without its file is read as no marks only when it is a mount: else the
// gate would take every boot as off trial.
func TestTheAssessmentRefusesAStateThatIsNoMount(t *testing.T) {
	t.Parallel()
	if !mountPoint("/proc") || mountPoint(t.TempDir()) || mountPoint(filepath.Join(t.TempDir(), "absent")) {
		t.Fatal("mountPoint tells /proc and a directory of a test apart wrongly")
	}
	dir := t.TempDir()
	if _, err := (assessment{dir: dir, mounted: true}).read(); err == nil || !strings.Contains(err.Error(), dir+" is not a mounted partition: Kairos mounts COS_STATE") {
		t.Errorf("no file, no mount: %v", err)
	}
	if v, err := (assessment{dir: dir}).read(); err != nil || len(v) != 0 {
		t.Errorf("a directory given: %v %v", v, err)
	}
	if v, err := (assessment{dir: "/proc", mounted: true}).read(); err != nil || len(v) != 0 {
		t.Errorf("no file, on a mount: %v %v", v, err)
	}
	if err := os.WriteFile(filepath.Join(dir, assessFile), []byte(assessEnable+"=yes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if v, err := (assessment{dir: dir, mounted: true}).read(); err != nil || v[assessEnable] != "yes" {
		t.Errorf("a file: %v %v", v, err)
	}
	if a := assessmentIn("", nil); !a.mounted || a.dir != cosState {
		t.Errorf("Kairos's assessment: %+v", a)
	}
	if a := assessmentIn(dir, nil); a.mounted {
		t.Errorf("a given directory must be a mount: %+v", a)
	}
}

// What the host daemon and the seed rely on in Kairos's source (internal/kairos/testdata): COS_STATE
// mounted at cosState, the sentinels bootMode reads (a kairos.ram boot marked active), the
// installer's cloud-configs' names (afterInstallMove), and an upgrade that says it has no room for
// the image (before writing it), failed writing it or refused an older kairos-init's system
// (agentNoRoom, agentDeployFailed, agentRefused) before it hands the finalize to it
// (agentFinalizes) and moves the systems last (osJob).
func TestTheDaemonMatchesKairossContracts(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../kairos/testdata/kairos-" + kairos.KairosInitRelease + "-contracts.txt")
	if err != nil {
		t.Fatal(err)
	}
	k := string(raw)
	for _, want := range []string{
		`s.path("` + cosState + `"),`,
		`SentinelDir = "/run/cos"`, "above is already active_mode (kairos-sdk forces BootState=Active\n\t\t\t// when kairos.ram is present)",
		"\tif !u.spec.RecoveryUpgrade() {\n\t\tif err = u.checkStateSpace(); err != nil {", `msg := fmt.Sprintf("` + agentNoRoom + ` (%s) for the upgrade image:`,
		`u.Error("` + agentDeployFailed + ` '%s': %s", upgradeImg.File, err)`, `"` + agentRefused + ` %q is older than current %q "+`,
		"Files are named 9<index>_custom.yaml with the index zero-padded to the width\n// of the highest one, so they sort in list order",
		`u.Info("` + agentFinalizes + ` (%s)", constants.TargetKairosAgentPath)`,
		"\tif err := RefuseIfTargetIsDowngrade(current, target); err != nil {\n\t\treturn err\n\t}\n\treturn u.handoffFinalizeToTarget(upgradeImg)",
		"\tif err = u.runFinalizeStep(&upgradeImg); err != nil {\n\t\treturn err\n\t}\n\tif !u.spec.RecoveryUpgrade() && bootedFrom != state.Passive {",
		`source := filepath.Join(u.spec.Partitions.State.MountPoint, "cOS", constants.ActiveImgFile)`,
	} {
		if !strings.Contains(k, want) {
			t.Errorf("Kairos %s no longer holds %q: check the daemon against it", kairos.KairosInitRelease, want)
		}
	}
	for _, m := range []string{"active", "passive", "recovery", "autoreset", "live"} {
		if !strings.Contains(k, `sentinel = "`+m+`_mode"`) {
			t.Errorf("Kairos %s marks no %s system", kairos.KairosInitRelease, m)
		}
	}
	if n := strings.Count(k, `sentinel = "`); n != 5 {
		t.Errorf("Kairos %s marks %d systems, bootMode reads 5", kairos.KairosInitRelease, n)
	}
}

// Off trial, an install made again by --secrets that awaits its data is healthy without its
// readiness judged (a service may hang on that data); its boot unit is judged as ever. On trial,
// everything is: an unready boot falls back.
func TestTheGateDoesNotJudgeTheReadinessOfAnInstallAwaitingItsData(t *testing.T) {
	t.Parallel()
	awaiting := func(mode string, vars map[string]string) *gateEnv {
		t.Helper()
		g := newGate(t, mode, vars, true)
		if err := os.WriteFile(filepath.Join(g.dir, restoreAwaitedFile), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		g.probe.status = 503
		return g
	}
	for _, mode := range []string{"passive", "active"} {
		g := awaiting(mode, nil)
		if err := g.gate.Run(context.Background()); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
		if g.probe.asked != 0 || g.rebooted() || lastFailedBoot(g.dir) != nil {
			t.Errorf("%s: probed %d, rebooted %v", mode, g.probe.asked, g.rebooted())
		}
		if j := ofKind(held(t, g.dir), evBootJudged); len(j) != 1 || j[0].Verdict != verdictHealthy || !strings.Contains(g.log.String(), "its readiness is not judged until restore, provision or reset-db ends the wait") {
			t.Errorf("%s: judged %+v\n%s", mode, j, g.log)
		}
	}
	// A failed boot unit is judged as ever.
	g := awaiting("passive", nil)
	g.gate.Unit = time.Hour // waiting would never end
	g.host.boot = "failed"
	if err := g.gate.Run(context.Background()); err == nil || lastFailedBoot(g.dir) == nil {
		t.Errorf("a failed boot unit: %v", err)
	}
	// On trial, readiness is judged: not ready, it falls back.
	g = awaiting("active", onTrial)
	if err := g.gate.Run(context.Background()); err == nil || !g.rebooted() || g.probe.asked == 0 {
		t.Errorf("on trial: %v, rebooted %v, probed %d", err, g.rebooted(), g.probe.asked)
	}
}
