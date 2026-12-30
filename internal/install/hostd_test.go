package install

import (
	"bytes"
	"context"
	"crypto/elliptic"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// fakeHost records the host programs the daemon runs.
type fakeHost struct {
	mu     sync.Mutex
	ran    [][]string
	config string // the Docker config kairos-agent ran with
	out    string // what kairos-agent prints
	out2   string // what it prints next, in a write of its own
	err    error  // kairos-agent fails
	// gate, when set, holds kairos-agent until it is closed.
	gate chan struct{}
	// agent, when set, runs as kairos-agent does, before it ends.
	agent func()
	// boot is the ActiveState of <name>.service, and judge of <name>-health.service; empty is
	// active; judge "<error>": systemctl fails to read it.
	boot, judge string
	// reset is the ActiveState of kairos-reset.service, network of cos-setup-network.service;
	// empty is active.
	reset, network string
	// editErr fails grub2-editenv; remountErr fails a remount, roErr a remount read-only;
	// rebootErr fails `systemctl reboot`; editAfterReboot, once it failed, fails grub2-editenv.
	editErr, remountErr, roErr, rebootErr, editAfterReboot error
	// rebootHold, when set, holds `systemctl reboot` (recorded) until it is closed: a reboot
	// whose shutdown stops the daemon before the command returns.
	rebootHold chan struct{}
	// rebootAt is when `systemctl reboot` last ran.
	rebootAt time.Time
	// onEdit, when set, runs as grub2-editenv writes, with its variables.
	onEdit func(vars []string)
	// editHang is how many grub2-editenv calls, the next ones, hang until their context ends.
	editHang int
	// calendarErr fails systemd-analyze calendar; noTimer: systemd has no backup timer.
	calendarErr error
	noTimer     bool
	// journal is what journalctl prints, when set.
	journal string
}

// waitCall waits for h to run a command whose arguments read call, failing the test when it never
// does.
func waitCall(t *testing.T, h *fakeHost, call string) {
	t.Helper()
	for range 2000 {
		if strings.Contains(fmt.Sprint(h.calls()), call) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("no %s: %v", call, h.calls())
}

func (f *fakeHost) Run(ctx context.Context, c Cmd) ([]byte, error) {
	if len(c.Args) > 1 && c.Args[0] == "systemctl" && c.Args[1] == "show" {
		f.mu.Lock()
		defer f.mu.Unlock()
		var st string
		switch c.Args[len(c.Args)-1] {
		case "notes-backup.timer":
			switch {
			case slices.Contains(c.Args, "--value"):
				return []byte("Sun 2026-10-11 03:04:05 UTC\n"), nil
			case f.noTimer:
				return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
			}
			return []byte("LoadState=loaded\nActiveState=active\n"), nil
		case "notes.service":
			if f.boot == "<error>" {
				return nil, errors.New("Failed to connect to bus")
			}
			st = f.boot
		case "notes-health.service":
			if f.judge == "<error>" {
				return nil, errors.New("Failed to connect to bus")
			}
			st = f.judge
		case kairosReset:
			st = f.reset
		case kairosNetwork:
			if f.network == "<error>" {
				return nil, errors.New("Failed to connect to bus")
			}
			st = f.network
		default:
			return nil, fmt.Errorf("asked about %v", c.Args)
		}
		switch st {
		case "":
			return []byte("LoadState=loaded\nActiveState=active\n"), nil
		case noBootUnit:
			return []byte("LoadState=not-found\nActiveState=inactive\n"), nil
		case "queued": // inactive, its start queued
			return []byte("LoadState=loaded\nActiveState=inactive\nJob=42\n"), nil
		}
		return []byte("LoadState=loaded\nActiveState=" + st + "\n"), nil
	}
	if f.gate != nil && c.Args[0] == "kairos-agent" {
		<-f.gate
	}
	if c.Args[0] == "grub2-editenv" {
		if err := ctx.Err(); err != nil { // as exec refuses a context that ended
			return nil, err
		}
		f.mu.Lock()
		hang := f.editHang > 0
		if hang {
			f.editHang--
			f.ran = append(f.ran, c.Args)
		}
		f.mu.Unlock()
		if hang {
			<-ctx.Done()
			return nil, ctx.Err()
		}
	}
	if f.rebootHold != nil && len(c.Args) > 1 && c.Args[0] == "systemctl" && c.Args[1] == "reboot" {
		f.mu.Lock()
		f.ran = append(f.ran, c.Args)
		f.rebootAt = time.Now()
		f.mu.Unlock()
		<-f.rebootHold
		return nil, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, c.Args)
	switch c.Args[0] {
	case "mount":
		if f.roErr != nil && c.Args[2] == "remount,ro" {
			return nil, f.roErr
		}
		return nil, f.remountErr
	case "grub2-editenv":
		if f.onEdit != nil {
			f.onEdit(c.Args[3:])
		}
		if f.editErr != nil {
			return nil, f.editErr
		}
		return nil, editEnv(c.Args[1], c.Args[3:])
	case "systemctl":
		if len(c.Args) > 1 && c.Args[1] == "reboot" {
			f.rebootAt = time.Now()
			if f.rebootErr != nil && f.editAfterReboot != nil {
				f.editErr = f.editAfterReboot
			}
			return nil, f.rebootErr
		}
		return nil, nil
	case "journalctl":
		if f.journal != "" {
			return []byte(f.journal), nil
		}
		return []byte("the boot's journal\n"), nil
	case "systemd-analyze":
		return nil, f.calendarErr
	case "kairos-agent":
	default:
		return nil, nil
	}
	if d := dockerConfig(c.Env); d != "" {
		raw, _ := os.ReadFile(filepath.Join(d, "config.json"))
		f.config = string(raw)
	}
	_, _ = io.WriteString(c.Stream, f.out)
	if f.out2 != "" {
		_, _ = io.WriteString(c.Stream, f.out2)
	}
	if f.agent != nil {
		f.agent()
	}
	return nil, f.err
}

// editEnv does `grub2-editenv file set kv...` on a plain file.
func editEnv(file string, kv []string) error {
	vars, err := assessment{dir: filepath.Dir(file)}.read()
	if err != nil {
		return err
	}
	for _, s := range kv {
		k, v, _ := strings.Cut(s, "=")
		vars[k] = v
	}
	var b strings.Builder
	b.WriteString("# GRUB Environment Block\n")
	for _, k := range sortedKeys(vars) {
		fmt.Fprintf(&b, "%s=%s\n", k, vars[k])
	}
	return os.WriteFile(file, []byte(b.String()), 0o644)
}

func (f *fakeHost) calls() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string(nil), f.ran...)
}

// daemon is a host daemon over e's install, carrying e's release, on a disk with room to spare:
// a test of the disk's space sets Statfs itself, so none depends on the machine's free space.
func daemon(e *env, host *fakeHost) *Hostd {
	o := e.installer(vm).O
	o.OEM = e.t.TempDir()
	return &Hostd{R: e.r, O: o, Host: host, Unit: time.Millisecond, Run: e.t.TempDir(), State: e.t.TempDir(), Networkd: e.t.TempDir(), RunNetworkd: e.t.TempDir(), Issue: e.t.TempDir(), InstallNet: filepath.Join(e.t.TempDir(), "install-network.yaml"), Systemd: e.t.TempDir(), Stowage: testStowage, Exe: e.self,
		Statfs: roomyDisk}
}

// roomyDisk is a 1 TiB disk a tenth used, for dir.
func roomyDisk(dir string) *Disk {
	return &Disk{Path: dir, Total: 1 << 40, Used: 1 << 40 / 10, Available: 1 << 40 / 10 * 9}
}

// call asks h and decodes its JSON answer into out; it returns the status.
func call(t *testing.T, h http.Handler, method, path string, body any, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, rd))
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, w.Body)
		}
	}
	return w.Code
}

// asApp is the app socket of e's daemon, every request with the install's token (HostTokenVar),
// which it writes to e's .env first.
func asApp(t *testing.T, e *env) http.Handler {
	t.Helper()
	const token = "app-token"
	f := e.readEnv()
	f.Set(HostTokenVar, token)
	if err := f.WriteFile(filepath.Join(e.dir, envName)); err != nil {
		t.Fatal(err)
	}
	app := daemon(e, &fakeHost{}).AppHandler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token)
		app.ServeHTTP(w, r)
	})
}

// errOf is an error answer's message.
// errOf is the daemon's error answer: its message, and a refusal's fix.
// exitCodeErr is a command's exit with code, as exec's ExitError reports it.
type exitCodeErr struct {
	code int
	msg  string
}

func (e exitCodeErr) Error() string { return e.msg }
func (e exitCodeErr) ExitCode() int { return e.code }

type errOf struct {
	Error, Fix string
	Refused    bool
}

func TestStatusBeforeAndAfterTheInstall(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	h := daemon(e, &fakeHost{}).Handler()
	var st Status
	if code := call(t, h, "GET", "/v1/status", nil, &st); code != 200 || st.Installed != nil || st.OS != (Version{"1.0.0", 1}) || st.Job != "idle" {
		t.Fatalf("%d %+v", code, st)
	}
	var e409 errOf
	if code := call(t, h, "GET", "/v1/services", nil, &e409); code != 409 || !strings.Contains(e409.Error, "not installed yet") {
		t.Errorf("services before the install: %d %s", code, e409.Error)
	}
	if err := e.install(func(o *Options) { vm(o); o.Channel = "beta" }); err != nil {
		t.Fatal(err)
	}
	if code := call(t, h, "GET", "/v1/status", nil, &st); code != 200 || st.Installed == nil || *st.Installed != (Version{"1.0.0", 1}) || st.Channel != "beta" || st.Installing {
		t.Fatalf("%d %+v", code, st)
	}
	// A first install not finished: under way (an empty marker), then failed (why in it).
	marker := filepath.Join(e.dir, installingFile)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	st = Status{}
	if code := call(t, h, "GET", "/v1/status", nil, &st); code != 200 || st.Installed == nil || !st.Installing || st.InstallFailed != "" {
		t.Fatalf("under way: %d %+v", code, st)
	}
	if err := os.WriteFile(marker, []byte("failed: the stack did not come up\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st = Status{}
	if code := call(t, h, "GET", "/v1/status", nil, &st); code != 200 || !st.Installing || st.InstallFailed != "the stack did not come up" {
		t.Fatalf("failed: %d %+v", code, st)
	}
	// The boot runs the install again: the failure recorded before is not the last word.
	hb := &fakeHost{boot: "activating"}
	st = Status{}
	if code := call(t, daemon(e, hb).Handler(), "GET", "/v1/status", nil, &st); code != 200 || !st.Installing || st.InstallFailed != "" {
		t.Fatalf("retried by the boot: %d %+v", code, st)
	}
	// Queued, it is retried too; inactive with nothing queued (stopped, a dependency failed), the
	// boot has ended (boot_settled) and the failure recorded stands.
	for boot, failed := range map[string]string{"queued": "", "inactive": "the stack did not come up"} {
		st = Status{}
		if code := call(t, daemon(e, &fakeHost{boot: boot}).Handler(), "GET", "/v1/status", nil, &st); code != 200 || st.InstallFailed != failed {
			t.Errorf("boot unit %s: %d %+v", boot, code, st)
		}
	}
}

func TestStatusTellsABootThatFailedBeforeWritingTheInstall(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	for boot, failed := range map[string]bool{"failed": true, "active": false, "activating": false} {
		var st Status
		if code := call(t, daemon(e, &fakeHost{boot: boot}).Handler(), "GET", "/v1/status", nil, &st); code != 200 || st.Installed != nil || (st.InstallFailed != "") != failed {
			t.Errorf("%s: %d %+v", boot, code, st)
		}
	}
}

// On the recovery system, a failed automatic reset is told with its journal; a reset not failed,
// or a failed one on another system, is not.
func TestStatusTellsAFailedAutomaticReset(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mode, reset string
		want        string
	}{
		{"recovery", "failed", kairosReset + " failed: the boot's journal"},
		{"recovery", "activating", ""},
		{"recovery", "", ""},
		{"active", "failed", ""},
	} {
		e := vmEnv(t, "1.0.0")
		d := daemon(e, &fakeHost{reset: c.reset})
		d.O.Cos = t.TempDir()
		if err := os.WriteFile(filepath.Join(d.O.Cos, c.mode+"_mode"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		var st Status
		if call(t, d.Handler(), "GET", "/v1/status", nil, &st); st.ResetFailed != c.want {
			t.Errorf("%s, reset %q: reset_failed %q, want %q", c.mode, c.reset, st.ResetFailed, c.want)
		}
	}
}

// An auroraboot disk's reset runs in the network stage: once its unit has ended on the recovery
// system with the reset still due (/oem/01_reset.yaml there, no /oem/.autoreset.skip), it failed,
// told with the image's step's log (its last resetLines lines); a reset done or skipped, a unit
// still running (its next step tries again) or unknown to systemd, or another system is not told;
// a log past resetTail is read from its end.
func TestStatusTellsAFirstBootResetFailedInTheNetworkStage(t *testing.T) {
	t.Parallel()
	why := func(oem string) string {
		return "the first boot's reset failed: the network stage ended on the recovery system, its reset still due (`journalctl -u " + kairosNetwork + " -b` and " + FirstResetLog(oem, "notes") + " on the VM tell more)"
	}
	// The debug lines between (the configuration the reset read among them) are never told.
	const log = "no layout step's record on this boot\nudev's watch still off on /dev/sda after the layout: udev did not reload its rules\nudev's watch left on /dev/sda: udev did not reload its rules\nudev's queue drained in 1 s; the reset runs\nDEBU config: users: ops: passwd: secret\n  ERR failed to read udev info for device /dev/sda1\n\nfailed initializing spec: EFI partition not found\nthe reset failed (exit status 1)\n"
	const told = ": no layout step's record on this boot | udev's watch still off on /dev/sda after the layout: udev did not reload its rules | udev's watch left on /dev/sda: udev did not reload its rules | udev's queue drained in 1 s; the reset runs | failed initializing spec: EFI partition not found | the reset failed (exit status 1)"
	var many, kept []string
	for i := range resetLines + 1 {
		l := fmt.Sprintf("failed to reset: try %d", i)
		many = append(many, l)
		if i > 0 {
			kept = append(kept, l)
		}
	}
	for _, c := range []struct {
		name, mode, network string
		due, skip           bool
		log, want           string // want: after why, "-" for nothing
	}{
		{"failed, unit ended", "recovery", "", true, false, log, told},
		{"failed, unit failed", "recovery", "failed", true, false, log, told},
		{"failed, unit inactive", "recovery", "inactive", true, false, log, told},
		{"no log", "recovery", "", true, false, "", "; the image's reset step left no log"},
		{"the last lines", "recovery", "", true, false, strings.Join(many, "\n"), ": " + strings.Join(kept, " | ")},
		{"the unit still runs", "recovery", "activating", true, false, log, "-"},
		{"the unit queued", "recovery", "queued", true, false, log, "-"},
		{"the unit unknown", "recovery", noBootUnit, true, false, log, "-"},
		{"the unit's state unread", "recovery", "<error>", true, false, log, "-"},
		{"no error in the log", "recovery", "", true, false, "DEBU config: users: ops: passwd: secret\n", "; its log tells no error"},
		{"a long line", "recovery", "", true, false, "failed to reset: " + strings.Repeat("z", resetLineMax), ": failed to reset: " + strings.Repeat("z", resetLineMax-len("failed to reset: ")) + "…"},
		{"a long log", "recovery", "", true, false, strings.Repeat("x", resetTail) + "\n" + strings.Join(many, "\n"), ": " + strings.Join(kept, " | ")},
		{"a long log cut in its first line", "recovery", "", true, false, strings.Repeat("y", resetTail+1) + "\nthe reset failed (exit status 2)", ": the reset failed (exit status 2)"},
		{"a long log holding no line's start", "recovery", "", true, false, strings.Repeat("y", resetTail+1) + " failed to reset", "; its log tells no error"},
		{"no reset due", "recovery", "", false, false, log, "-"},
		{"the reset skipped", "recovery", "", true, true, log, "-"},
		{"another system", "active", "", true, false, log, "-"},
	} {
		e := vmEnv(t, "1.0.0")
		d := daemon(e, &fakeHost{network: c.network})
		d.O.Cos = t.TempDir()
		for f, w := range map[string]bool{filepath.Join(d.O.Cos, c.mode+"_mode"): true, filepath.Join(d.O.OEM, "01_reset.yaml"): c.due,
			filepath.Join(d.O.OEM, ".autoreset.skip"): c.skip} {
			if w {
				if err := os.WriteFile(f, nil, 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}
		if c.log != "" {
			if err := os.WriteFile(FirstResetLog(d.O.OEM, "notes"), []byte(c.log), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want := ""
		if c.want != "-" {
			want = why(d.O.OEM) + c.want
		}
		var st Status
		if call(t, d.Handler(), "GET", "/v1/status", nil, &st); st.ResetFailed != want {
			t.Errorf("%s: reset_failed %q, want %q", c.name, st.ResetFailed, want)
		}
	}
	// kairos-reset.service's failure, the boot's own reset, is told first.
	e := vmEnv(t, "1.0.0")
	d := daemon(e, &fakeHost{reset: "failed"})
	d.O.Cos = t.TempDir()
	for _, f := range []string{filepath.Join(d.O.Cos, "recovery_mode"), filepath.Join(d.O.OEM, "01_reset.yaml")} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var st Status
	if call(t, d.Handler(), "GET", "/v1/status", nil, &st); st.ResetFailed != kairosReset+" failed: the boot's journal" {
		t.Errorf("kairos-reset.service failed, a first-boot reset due: reset_failed %q", st.ResetFailed)
	}
}

func TestStatusNamesTheSystemKairosBooted(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	d := daemon(e, &fakeHost{})
	d.O.Cos = t.TempDir()
	h := d.Handler()
	var st Status
	if call(t, h, "GET", "/v1/status", nil, &st); st.Boot != "" {
		t.Errorf("boot %q with no mark", st.Boot)
	}
	for _, m := range []string{"recovery", "passive", "active"} {
		if err := os.WriteFile(filepath.Join(d.O.Cos, m+"_mode"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		st = Status{}
		if call(t, h, "GET", "/v1/status", nil, &st); st.Boot != m {
			t.Errorf("boot %q, want %s", st.Boot, m)
		}
		if err := os.Remove(filepath.Join(d.O.Cos, m+"_mode")); err != nil {
			t.Fatal(err)
		}
	}
}

func TestServicesReadsEitherComposeFormat(t *testing.T) {
	t.Parallel()
	for name, out := range map[string]string{
		"lines": `{"Service":"api","State":"running","Health":"healthy","Image":"a"}` + "\n" + `{"Service":"web","State":"exited","Health":"","Image":"w","ExitCode":3}` + "\n",
		"array": `[{"Service":"api","State":"running","Health":"healthy","Image":"a"},{"Service":"web","State":"exited","Image":"w","ExitCode":3}]`,
	} {
		e := vmEnv(t, "1.0.0")
		if err := e.install(vm); err != nil {
			t.Fatal(err)
		}
		e.docker.answer = func(a string) ([]byte, bool, error) {
			return []byte(out), strings.HasSuffix(a, "ps --all --format json"), nil
		}
		var list []Service
		if code := call(t, daemon(e, &fakeHost{}).Handler(), "GET", "/v1/services", nil, &list); code != 200 {
			t.Fatalf("%s: %d", name, code)
		}
		want := []Service{{Service: "api", State: "running", Health: "healthy", Image: "a"}, {Service: "web", State: "exited", Image: "w", ExitCode: 3}}
		if fmt.Sprint(list) != fmt.Sprint(want) {
			t.Errorf("%s: %+v", name, list)
		}
	}
}

// installedVM is a VM install of 1.0.0 whose stack has the services api, web and postgres.
func installedVM(t *testing.T) *env {
	t.Helper()
	e := vmEnv(t, "1.0.0")
	if err := e.install(vm); err != nil {
		t.Fatal(err)
	}
	e.docker.answer = func(a string) ([]byte, bool, error) {
		switch {
		case strings.HasSuffix(a, "config --services"):
			return []byte("api\nweb\npostgres\n"), true, nil
		case strings.Contains(a, " logs "):
			return []byte("a line\n"), true, nil
		}
		return nil, false, nil
	}
	return e
}

func TestLogsTakeAKnownServiceAndABoundedTail(t *testing.T) {
	t.Parallel()
	e := installedVM(t)
	h := daemon(e, &fakeHost{}).Handler()
	for path, want := range map[string]int{
		"/v1/services/api/logs":           200,
		"/v1/services/api/logs?tail=1":    200,
		"/v1/services/api/logs?tail=5000": 200,
		"/v1/services/api/logs?tail=0":    400,
		"/v1/services/api/logs?tail=5001": 400,
		"/v1/services/api/logs?tail=x":    400,
		"/v1/services/nope/logs":          404,
		"/v1/services/-x/logs":            400,
	} {
		if code := call(t, h, "GET", path, nil, nil); code != want {
			t.Errorf("%s: %d, want %d", path, code, want)
		}
	}
	var out struct{ Logs string }
	call(t, h, "GET", "/v1/services/web/logs?tail=7", nil, &out)
	if out.Logs != "a line\n" {
		t.Errorf("logs = %q", out.Logs)
	}
	got := e.docker.ran("compose")
	if last := strings.Join(got[len(got)-1].Args, " "); !strings.HasSuffix(last, "logs --no-color --tail 7 web") {
		t.Errorf("ran %s", last)
	}
}

func TestServiceActions(t *testing.T) {
	t.Parallel()
	e := installedVM(t)
	h := daemon(e, &fakeHost{}).Handler()
	for action, args := range map[string]string{"restart": "restart --timeout 30 api", "stop": "stop --timeout 30 api", "start": "start api"} {
		if code := call(t, h, "POST", "/v1/services/api/"+action, nil, nil); code != 200 {
			t.Errorf("%s: %d", action, code)
		}
		got := e.docker.ran("compose")
		if last := strings.Join(got[len(got)-1].Args, " "); !strings.HasSuffix(last, " "+args) {
			t.Errorf("%s ran %s", action, last)
		}
	}
	if code := call(t, h, "POST", "/v1/services/api/kill", nil, nil); code != 404 {
		t.Errorf("an unknown action: %d", code)
	}
	if code := call(t, h, "POST", "/v1/services/nope/restart", nil, nil); code != 404 {
		t.Errorf("an unknown service: %d", code)
	}
}

// vmPublished is a VM install of 1.0.0 whose registry is an in-process one, where 1.0.0 and the
// releases a test publishes are, each with an OS bundle.
func vmPublished(t *testing.T, pull spec.Provider, bake *payload.Account) *pubEnv {
	t.Helper()
	p := published(t, pull, bake)
	p.r, p.self = bundledInstaller(t, "1.0.0", 1, p.spec)
	p.r.Pull = bake
	return p
}

// release publishes version at revision on stable with an OS bundle, and moves stable's pointer
// to it: the tag's manifest, as a publisher re-tags it.
func (p *pubEnv) release(version string, revision int, mm func(*release.Manifest)) *release.Manifest {
	var out *release.Manifest
	p.publish(version, revision, func(m *release.Manifest) {
		m.Artifacts.OS = "sha256:" + strings.Repeat("0", 64)
		if mm != nil {
			mm(m)
		}
		out = m
	}, nil)
	p.retag(fmt.Sprintf("%s-%d", version, revision), "stable")
	return out
}

// retag points the release repository's tag to at the manifest from holds.
func (p *pubEnv) retag(from, to string) {
	t := p.t
	t.Helper()
	src, err := name.NewTag(p.prefix + "/notes-release:" + from)
	if err != nil {
		t.Fatal(err)
	}
	d, err := remote.Get(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Tag(src.Context().Tag(to), d); err != nil {
		t.Fatal(err)
	}
}

func TestUpdatesFindTheChannelsLatestOrAVersion(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.release("2.0.0", 1, func(m *release.Manifest) { m.Changelog.Project = "### Added\n- More.\n" })
	h := daemon(p.env, &fakeHost{}).Handler()
	var u Update
	if code := call(t, h, "GET", "/v1/updates?channel=stable", nil, &u); code != 200 {
		t.Fatalf("%d", code)
	}
	if !u.Available || u.Target != (Version{"2.0.0", 1}) || u.Current != (Version{"1.0.0", 1}) || !strings.Contains(u.Changelog, "More.") {
		t.Errorf("%+v", u)
	}
	if code := call(t, h, "GET", "/v1/updates?channel=stable&version=1.0.0", nil, &u); code != 200 || u.Available {
		t.Errorf("1.0.0: %d %+v", code, u)
	}
	var e errOf
	if code := call(t, h, "GET", "/v1/updates", nil, &e); code != 400 || !strings.Contains(e.Error, "follows no channel") {
		t.Errorf("no channel: %d %s", code, e.Error)
	}
	if code := call(t, h, "GET", "/v1/updates?channel=Bad!", nil, nil); code != 400 {
		t.Errorf("a bad channel: %d", code)
	}
	if code := call(t, h, "GET", "/v1/updates?channel=nightly", nil, nil); code != 502 {
		t.Errorf("a channel with no release: %d", code)
	}
}

// A VM whose release carries trusted keys finds only a release signed by one of them, by the
// channel's pointer or by version.
func TestUpdatesNeedASignatureByTheOSKeys(t *testing.T) {
	t.Parallel()
	k, other := testutil.NewKeySigner(t), testutil.NewKeySigner(t)
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.r.Keys = map[string][]byte{"release.pub": k.PEM}
	p.release("2.0.0", 1, nil)
	h := daemon(p.env, &fakeHost{}).Handler()
	for _, q := range []string{"channel=stable", "channel=stable&version=2.0.0"} {
		var e errOf
		if code := call(t, h, "GET", "/v1/updates?"+q, nil, &e); code != 502 || !strings.Contains(e.Error, "notes 2.0.0 (revision 1, 2.0.0-1) is not signed by a key this install trusts") {
			t.Errorf("%s, unsigned: %d %s", q, code, e.Error)
		}
	}
	p.signRelease("2.0.0-1", other)
	if code := call(t, h, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, nil); code != 502 {
		t.Errorf("an upgrade to a release signed by another key: %d", code)
	}
	p.signRelease("2.0.0-1", k) // the pointer is the same manifest
	for _, q := range []string{"channel=stable", "channel=stable&version=2.0.0"} {
		var u Update
		if code := call(t, h, "GET", "/v1/updates?"+q, nil, &u); code != 200 || !u.Available || u.Target != (Version{"2.0.0", 1}) {
			t.Errorf("%s, signed: %d %+v", q, code, u)
		}
	}
	// A pointer left on a publication its tag no longer holds (rebuilt since) is no pointer,
	// though validly signed.
	p.publish("2.0.0", 1, func(m *release.Manifest) { m.Artifacts.OS = "sha256:" + strings.Repeat("1", 64) }, nil)
	p.signRelease("2.0.0-1", k)
	var e errOf
	if code := call(t, h, "GET", "/v1/updates?channel=stable", nil, &e); code != 502 || !strings.Contains(e.Error, "which its tag no longer holds") {
		t.Errorf("a stale pointer: %d %s", code, e.Error)
	}
	// A pointer on a yanked release is none either.
	p.publish("2.0.0", 2, func(m *release.Manifest) { m.Artifacts.OS = "sha256:" + strings.Repeat("2", 64) }, &release.Yank{Reason: "broken", Date: time.Now()})
	p.signRelease("2.0.0-2", k)
	p.retag("2.0.0-2", "stable")
	if code := call(t, h, "GET", "/v1/updates?channel=stable", nil, &e); code != 502 || !strings.Contains(e.Error, "is yanked: broken") {
		t.Errorf("a yanked pointer: %d %s", code, e.Error)
	}
}

// A signing key's rotation on the VM: a VM whose OS skipped the release listing both keys is
// refused the new key's, by the channel's pointer or by version, naming that release with the
// command over SSH (and the channel given, when one is).
func TestAVMsSkippedOverlapIsNamed(t *testing.T) {
	t.Parallel()
	old, next := testutil.NewKeySignerOn(t, elliptic.P256()), testutil.NewKeySigner(t)
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.r.Keys = map[string][]byte{"release.pub": old.PEM}
	p.release("1.5.0", 1, nil)
	p.signRelease("1.5.0-1", old)
	p.release("1.8.0", 1, nil) // the VM went back from it: not named
	p.signRelease("1.8.0-1", old)
	p.release("2.0.0", 1, nil)
	p.signRelease("2.0.0-1", next)
	failed := filepath.Join(p.dir, FailedDir)
	if err := os.MkdirAll(failed, 0o700); err != nil {
		t.Fatal(err)
	}
	f := p.readEnv()
	f.Set("STOWAGE_PROJECT_VERSION", "1.8.0")
	if err := f.WriteFile(filepath.Join(failed, ".env")); err != nil {
		t.Fatal(err)
	}
	env := p.env.readEnv()
	env.Set(ChannelVar, "stable") // the channel the VM follows, which a hint does not repeat
	if err := env.WriteFile(filepath.Join(p.env.dir, envName)); err != nil {
		t.Fatal(err)
	}
	h := daemon(p.env, &fakeHost{}).Handler()
	for q, flag := range map[string]string{"version=2.0.0": "", "channel=stable": " --channel stable"} {
		var e errOf
		code := call(t, h, "GET", "/v1/updates?"+q, nil, &e)
		if code != 502 || !strings.Contains(e.Error, "; notes 1.5.0 (revision 1) is the latest release on stable after the one the install runs that a key it trusts signs") ||
			e.Fix != "run `sudo notes-stow upgrade --version 1.5.0"+flag+"` over SSH first, then this command again once the VM boots into it" {
			t.Errorf("%s: %d %s (fix %q)", q, code, e.Error, e.Fix)
		}
	}
	p.r.Keys["next.pub"] = next.PEM // the overlap's OS carries both
	var u Update
	if code := call(t, h, "GET", "/v1/updates?channel=stable", nil, &u); code != 200 || u.Target != (Version{"2.0.0", 1}) {
		t.Errorf("the new key's release: %d %+v", code, u)
	}
}

// waitJob waits for h's job to leave running.
func waitJob(t *testing.T, h http.Handler) JobStatus {
	t.Helper()
	for range 2000 {
		var j JobStatus
		call(t, h, "GET", "/v1/job", nil, &j)
		if j.State != "running" {
			return j
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("the job did not end")
	return JobStatus{}
}

func TestUpgradeWritesTheOSByDigestWithThePullAccountThenReboots(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "token", Config: map[string]any{"user": "pull", "token_env": "NOTES_PULL_TOKEN"}}, &payload.Account{User: "pull", Password: "baked"})
	m := p.release("2.0.0", 1, nil)
	host := &fakeHost{out: "pulling\nwritten"}
	h := daemon(p.env, host)
	hh := h.Handler()
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, nil); code != 202 {
		t.Fatalf("%d", code)
	}
	j := waitJob(t, hh)
	if j.State != "done" || j.Target != "2.0.0-1" {
		t.Fatalf("%+v", j)
	}
	if want := "oci:" + p.prefix + "/notes-os@" + m.Artifacts.OS; !strings.Contains(fmt.Sprint(host.calls()), "kairos-agent upgrade --source "+want) {
		t.Errorf("ran %v, want %s", host.calls(), want)
	}
	if !strings.Contains(host.config, `"auth"`) || !strings.Contains(host.config, strings.Split(p.prefix, "/")[0]) {
		t.Errorf("kairos-agent pulled with %s", host.config)
	}
	if log := strings.Join(j.Log, "\n"); !strings.Contains(log, "pulling\nwritten") || !strings.HasSuffix(log, "rebooting into 2.0.0-1 in 30 s: the boot upgrades the install") {
		t.Errorf("log %v", j.Log)
	}
	if j.Reboot == nil || *j.Reboot != (EventReboot{"reboot", 30}) {
		t.Errorf("the job's reboot: %+v", j.Reboot)
	}
	// The reboot comes after the drain, once; no other job starts meanwhile.
	for range 2000 {
		if strings.Contains(fmt.Sprint(host.calls()), "systemctl reboot") {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !strings.Contains(fmt.Sprint(host.calls()), "systemctl reboot") {
		t.Fatalf("no reboot: %v", host.calls())
	}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, nil); code != 409 {
		t.Errorf("an upgrade after the reboot was scheduled: %d", code)
	}
	var st Status
	call(t, hh, "GET", "/v1/status", nil, &st)
	if !st.RebootPending || st.Job != "done" {
		t.Errorf("%+v", st)
	}
}

func TestUpgradeWithoutRebootLeavesTheVMRunning(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.release("2.0.0", 1, nil)
	host := &fakeHost{}
	hh := daemon(p.env, host).Handler()
	no := false
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", Reboot: &no}, nil); code != 202 {
		t.Fatalf("%d", code)
	}
	if j := waitJob(t, hh); j.State != "done" || !strings.Contains(strings.Join(j.Log, "\n"), "next boot runs it") {
		t.Fatalf("%+v", j)
	}
	// Its end schedules nothing, and says so.
	if e := ofKind(held(t, p.env.dir), evJobEnded); len(e) != 1 || e[0].State != "done" || e[0].Reboot != nil {
		t.Errorf("job.ended %+v", e)
	}
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(fmt.Sprint(host.calls()), "systemctl") {
		t.Errorf("rebooted: %v", host.calls())
	}
	if host.config != "" {
		t.Errorf("a public registry got a Docker config: %s", host.config)
	}
}

// commandScheme records a `command` version scheme, which no installer runs.
func commandScheme(m *release.Manifest) {
	m.Scheme = release.Scheme{Provider: "command", Config: map[string]any{"cmd": []any{"./scheme.sh"}}}
}

// Each refusal of an upgrade is answered before anything runs, a rule's with its fix (the
// client's exit 3); a bad request's with none.
func TestUpgradeRefusals(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		publish func(p *pubEnv)
		body    UpgradeRequest
		want    string
		fix     string
	}{
		"not newer": {func(p *pubEnv) { p.release("0.9.0", 1, nil) }, UpgradeRequest{Channel: "stable"}, "does not come after", "choose a release after the one this OS runs"},
		"same":      {func(p *pubEnv) { p.release("1.0.0", 1, nil) }, UpgradeRequest{Channel: "stable", Version: "1.0.0"}, "does not come after", "choose a release after the one this OS runs"},
		"no os":     {func(p *pubEnv) { p.release("2.0.0", 1, func(m *release.Manifest) { m.Artifacts.OS = "" }) }, UpgradeRequest{Channel: "stable"}, "without an OS bundle", "choose a release published with an OS bundle (its kairos shape)"},
		"bad body":  {func(p *pubEnv) { p.release("2.0.0", 1, nil) }, UpgradeRequest{}, "follows no channel", ""},
		"yanked": {func(p *pubEnv) {
			m := p.release("2.0.0", 1, nil)
			m.Yanked = &release.Yank{Reason: "broken", Date: time.Now()}
			p.putRelease("stable", m)
		}, UpgradeRequest{Channel: "stable"}, "yanked: broken", "choose another release with --version: the channel's is yanked"},
		"version not published": {func(p *pubEnv) { p.release("2.0.0", 1, nil) }, UpgradeRequest{Channel: "stable", Version: "4.0.0"}, "is not published on stable", "choose a version published on stable"},
		"new revison":           {func(p *pubEnv) { p.release("1.0.0", 2, nil) }, UpgradeRequest{Channel: "stable"}, "", ""},
		// A `command` scheme, which the daemon cannot run, orders no other version: an earlier
		// one is taken only as the operator's (unordered), as Docker's `upgrade --version`.
		"command scheme, another version": {func(p *pubEnv) { p.release("0.9.0", 1, commandScheme) }, UpgradeRequest{Channel: "stable", Version: "0.9.0"}, "own command, which runs only where the project publishes",
			"run the same command again with --unordered added (only if you checked 0.9.0 comes after 1.0.0), or a plain upgrade (the channel's release)"},
		"command scheme, unordered": {func(p *pubEnv) { p.release("0.9.0", 1, commandScheme) }, UpgradeRequest{Channel: "stable", Version: "0.9.0", Unordered: true}, "", ""},
		"unordered alone":           {func(p *pubEnv) { p.release("2.0.0", 1, nil) }, UpgradeRequest{Channel: "stable", Unordered: true}, "--unordered is for --version", "leave out --unordered, or give --version"},
	} {
		p := vmPublished(t, spec.Provider{Name: "none"}, nil)
		c.publish(p)
		host := &fakeHost{}
		hh := daemon(p.env, host).Handler()
		var e struct{ Error, Fix string }
		code := call(t, hh, "POST", "/v1/upgrade", c.body, &e)
		if c.want == "" {
			if code != 202 {
				t.Errorf("%s: %d %s", name, code, e.Error)
			}
			waitJob(t, hh)
			continue
		}
		if code < 400 || !strings.Contains(e.Error, c.want) || e.Fix != c.fix {
			t.Errorf("%s: %d %q (fix %q), want %q (fix %q)", name, code, e.Error, e.Fix, c.want, c.fix)
		}
		if len(host.calls()) > 0 {
			t.Errorf("%s: ran %v", name, host.calls())
		}
	}
}

// Under a `command` scheme the daemon orders a --version from the release the install runs, not
// the OS's: an install a crossing left on 2.0.0 over an OS of 1.0.0 takes --version 2.0.0, its
// own release, without unordered, and names 2.0.0 in the refusal of 3.0.0.
func TestTheDaemonOrdersAVersionFromTheInstalledRelease(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	_, installed := testInstallerWith(t, "2.0.0", p.spec)
	if err := copyFile(installed, filepath.Join(p.env.dir, "notes-stow"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := p.env.readEnv()
	env.Set("STOWAGE_PROJECT_VERSION", "2.0.0")
	if err := env.WriteFile(filepath.Join(p.env.dir, envName)); err != nil {
		t.Fatal(err)
	}
	p.release("2.0.0", 1, commandScheme)
	p.release("3.0.0", 1, commandScheme)
	hh := daemon(p.env, &fakeHost{}).Handler()
	var e errOf
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", Version: "2.0.0", DryRun: true}, &e); code != 200 {
		t.Errorf("the installed release: %d %s (fix %q)", code, e.Error, e.Fix)
	}
	e = errOf{}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", Version: "3.0.0", DryRun: true}, &e); code != 409 ||
		!strings.Contains(e.Error, "whether 3.0.0 comes after 2.0.0, which the install runs") ||
		e.Fix != "run the same command again with --unordered added (only if you checked 3.0.0 comes after 2.0.0), or a plain upgrade (the channel's release)" {
		t.Errorf("another release: %d %s (fix %q)", code, e.Error, e.Fix)
	}
	// The app, which may not send unordered, is told the operator's command over SSH.
	e = errOf{}
	if code := call(t, asApp(t, p.env), "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", Version: "3.0.0", DryRun: true}, &e); code != 409 ||
		!strings.Contains(e.Error, "whether 3.0.0 comes after 2.0.0, which the install runs") ||
		e.Fix != "run `sudo notes-stow upgrade --channel stable --version 3.0.0 --unordered` over SSH (only if you checked 3.0.0 comes after 2.0.0), or a plain upgrade (the channel's release)" {
		t.Errorf("the app's: %d %s (fix %q)", code, e.Error, e.Fix)
	}
}

// The daemon's updates says when its --version needs unordered: under a `command` scheme, a
// release other than the one the install runs (2.0.0, over an OS of 1.0.0); never the install's
// own, nor without --version, nor under a scheme the daemon orders.
func TestTheDaemonSaysWhenAVersionNeedsUnordered(t *testing.T) {
	t.Parallel()
	for _, command := range []bool{false, true} {
		p := vmPublished(t, spec.Provider{Name: "none"}, nil)
		_, installed := testInstallerWith(t, "2.0.0", p.spec)
		if err := copyFile(installed, filepath.Join(p.env.dir, "notes-stow"), 0o755); err != nil {
			t.Fatal(err)
		}
		env := p.env.readEnv()
		env.Set("STOWAGE_PROJECT_VERSION", "2.0.0")
		if err := env.WriteFile(filepath.Join(p.env.dir, envName)); err != nil {
			t.Fatal(err)
		}
		var scheme func(*release.Manifest)
		if command {
			scheme = commandScheme
		}
		p.release("2.0.0", 1, scheme)
		p.release("3.0.0", 1, scheme)
		hh := daemon(p.env, &fakeHost{}).Handler()
		for q, want := range map[string]bool{"version=3.0.0": command, "version=2.0.0": false, "": false} {
			var u Update
			if code := call(t, hh, "GET", "/v1/updates?channel=stable&"+q, nil, &u); code != 200 || u.NeedsUnordered != want {
				t.Errorf("command scheme %v, %q: %d %+v", command, q, code, u)
			}
		}
	}
}

func TestOneJobAtATime(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.release("2.0.0", 1, nil)
	host := &fakeHost{gate: make(chan struct{}), err: errors.New("no space left")}
	d := daemon(p.env, host)
	hh := d.Handler()
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, nil); code != 202 {
		t.Fatalf("%d", code)
	}
	var e errOf
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, &e); code != 409 || !strings.Contains(e.Error, "a job (upgrade) is running") || !e.Refused {
		t.Errorf("a second upgrade: %d %+v", code, e)
	}
	e = errOf{}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", DryRun: true}, &e); code != 409 || !strings.Contains(e.Error, "a job (upgrade) is running") || !e.Refused {
		t.Errorf("a dry run during the upgrade: %d %+v", code, e)
	}
	e = errOf{}
	if code := call(t, hh, "POST", "/v1/reboot", nil, &e); code != 409 || !e.Refused || e.Fix != "wait for the job to end, then run again" {
		t.Errorf("a reboot during the upgrade: %d %+v", code, e)
	}
	close(host.gate)
	j := waitJob(t, hh)
	if j.State != "failed" || !strings.Contains(j.Error, "no space left") {
		t.Errorf("%+v", j)
	}
	if strings.Contains(fmt.Sprint(host.calls()), "systemctl") {
		t.Errorf("a failed upgrade rebooted: %v", host.calls())
	}
	// A failed job frees the slot; the next upgrade waits for a reboot (kairos-agent may have
	// moved the slots), which empties the daemon's runtime directory.
	host.err = nil
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, nil); code != 409 {
		t.Errorf("after a failure: %d", code)
	}
	e = errOf{}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", DryRun: true}, &e); code != 409 || !strings.Contains(e.Error, "reboot first") || !e.Refused {
		t.Errorf("a dry run after a failure: %d %+v", code, e)
	}
	if err := os.Remove(filepath.Join(d.Run, osWritten)); err != nil {
		t.Fatal(err)
	}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, nil); code != 202 {
		t.Errorf("after the reboot: %d", code)
	}
	waitJob(t, hh)
}

func TestJobLogFromALine(t *testing.T) {
	t.Parallel()
	h := &Hostd{}
	hh := h.Handler()
	var j JobStatus
	if call(t, hh, "GET", "/v1/job", nil, &j); j.State != "idle" || j.Log == nil || j.Started != nil {
		t.Errorf("%+v", j)
	}
	started := time.Date(2026, 10, 14, 9, 0, 0, 1, time.UTC)
	h.job = &job{Started: started, Kind: "upgrade", State: "running", Log: []string{"a", "b", "c"}}
	call(t, hh, "GET", "/v1/job?since=1", nil, &j)
	if strings.Join(j.Log, ",") != "b,c" || j.LogTotal != 3 || j.Started == nil || !j.Started.Equal(started) {
		t.Errorf("%+v", j)
	}
	call(t, hh, "GET", "/v1/job?since=9", nil, &j)
	if len(j.Log) != 0 || j.LogTotal != 3 {
		t.Errorf("%+v", j)
	}
	if code := call(t, hh, "GET", "/v1/job?since=-1", nil, nil); code != 400 {
		t.Errorf("since -1: %d", code)
	}
}

func TestPowerTakesABoundedDrainAndHappensOnce(t *testing.T) {
	t.Parallel()
	for drain, want := range map[int]int{-1: 400, 0: 202, 600: 202, 601: 400} {
		host := &fakeHost{}
		hh := (&Hostd{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir()}, Host: host, Unit: time.Millisecond}).Handler()
		if code := call(t, hh, "POST", "/v1/shutdown", PowerRequest{DrainSecs: &drain}, nil); code != want {
			t.Errorf("drain %d: %d, want %d", drain, code, want)
		}
		if want == 202 {
			if code := call(t, hh, "POST", "/v1/reboot", nil, nil); code != 409 {
				t.Errorf("a second: %d", code)
			}
		}
	}
	host := &fakeHost{}
	hh := (&Hostd{R: testRelease(t, "1.0.0"), O: Options{Dir: t.TempDir()}, Host: host, Unit: time.Millisecond}).Handler()
	zero := 0
	call(t, hh, "POST", "/v1/reboot", PowerRequest{DrainSecs: &zero}, nil)
	for range 2000 {
		if len(host.calls()) > 0 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if fmt.Sprint(host.calls()) != "[[systemctl reboot]]" {
		t.Errorf("ran %v", host.calls())
	}
	var unknown errOf
	if code := call(t, hh, "POST", "/v1/reboot", map[string]any{"drain": 1}, &unknown); code != 400 || !unknown.Refused {
		t.Errorf("an unknown field: %d %+v, want a refusal", code, unknown)
	}
}

func TestNothingChangesWhileTheBootRuns(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.release("2.0.0", 1, nil)
	p.docker.answer = func(a string) ([]byte, bool, error) {
		return []byte("api\nweb\npostgres\n"), strings.HasSuffix(a, "config --services"), nil
	}
	host := &fakeHost{boot: "activating"}
	hh := daemon(p.env, host).Handler()
	for _, c := range []struct {
		path string
		body any
	}{
		{"/v1/upgrade", UpgradeRequest{Channel: "stable"}},
		{"/v1/services/api/restart", nil},
		{"/v1/provision", nil},
	} {
		var e errOf
		// A refusal, whatever the verb: nothing changed.
		if code := call(t, hh, "POST", c.path, c.body, &e); code != 409 || !strings.Contains(e.Error, "still bringing the install up") || !e.Refused || e.Fix == "" {
			t.Errorf("%s: %d %+v", c.path, code, e)
		}
	}
	if len(host.calls()) > 0 {
		t.Errorf("ran %v", host.calls())
	}
	host.boot = "active"
	if code := call(t, hh, "POST", "/v1/services/api/restart", nil, nil); code != 200 {
		t.Errorf("after the boot: %d", code)
	}
	// A boot that hangs can still be power-cycled.
	host.boot = "activating"
	if code := call(t, hh, "POST", "/v1/reboot", nil, nil); code != 202 {
		t.Errorf("a reboot during the boot: %d", code)
	}
}

func TestUpgradeRefusesAReleaseOtherThanTheConfirmed(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.release("2.0.0", 2, nil)
	host := &fakeHost{}
	hh := daemon(p.env, host).Handler()
	var e errOf
	for _, other := range []Version{{"2.0.0", 1}, {"3.0.0", 2}} {
		for _, dry := range []bool{false, true} {
			e = errOf{}
			if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", Confirm: &other, DryRun: dry}, &e); code != 409 || !strings.Contains(e.Error, "which was confirmed") || !e.Refused {
				t.Fatalf("%v (dry run %t): %d %+v", other, dry, code, e)
			}
		}
	}
	// A dry run of the confirmed release answers its plan and starts nothing.
	var plan UpgradePlan
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", Confirm: &Version{"2.0.0", 2}, DryRun: true}, &plan); code != 200 ||
		plan.To != (Version{"2.0.0", 2}) || plan.Does == "" {
		t.Fatalf("the dry run: %d %+v", code, plan)
	}
	var st JobStatus
	if call(t, hh, "GET", "/v1/job", nil, &st); st.State != "idle" || len(host.calls()) > 0 {
		t.Fatalf("a dry run started %+v, ran %v", st, host.calls())
	}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", Confirm: &Version{"2.0.0", 2}}, nil); code != 202 {
		t.Fatalf("the confirmed revision: %d", code)
	}
	waitJob(t, hh)
}

func TestTheReleaseARollbackLeftIsNotOffered(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.release("2.0.0", 1, nil)
	// The install went back from 2.0.0.
	failed := filepath.Join(p.dir, FailedDir)
	if err := os.MkdirAll(failed, 0o700); err != nil {
		t.Fatal(err)
	}
	f := p.readEnv()
	f.Set("STOWAGE_PROJECT_VERSION", "2.0.0")
	if err := f.WriteFile(filepath.Join(failed, ".env")); err != nil {
		t.Fatal(err)
	}
	host := &fakeHost{}
	hh := daemon(p.env, host).Handler()
	var u Update
	if call(t, hh, "GET", "/v1/updates?channel=stable", nil, &u); u.Available || !u.LeftByRollback {
		t.Errorf("%+v", u)
	}
	var e errOf
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, &e); code != 409 || !strings.Contains(e.Error, "went back from") ||
		e.Fix != "upgrade to a later release; or, to try this one again, remove the record of the release the install went back from" {
		t.Errorf("%d %s (fix %q)", code, e.Error, e.Fix)
	}
	if len(host.calls()) > 0 {
		t.Errorf("ran %v", host.calls())
	}
}

func TestTheJobLogSplitsProgressLinesAndKeepsItsEnd(t *testing.T) {
	t.Parallel()
	h := &Hostd{}
	j := &job{Kind: "upgrade", State: "running"}
	h.job = j
	w := &jobWriter{h: h, j: j}
	_, _ = io.WriteString(w, "pull 10%\rpull 50%\r\npart")
	_, _ = io.WriteString(w, "ial\n")
	if strings.Join(j.Log, "|") != "pull 10%|pull 50%|partial" {
		t.Errorf("log %q", j.Log)
	}
	// A line is cut at maxLine, whether its end came or not.
	_, _ = io.WriteString(w, strings.Repeat("x", maxLine+1))
	if len(j.Log) != 4 || len(j.Log[3]) != maxLine {
		t.Errorf("unterminated: %d lines", len(j.Log))
	}
	_, _ = io.WriteString(w, "\n"+strings.Repeat("y", 2*maxLine)+"\n")
	if len(j.Log) != 7 || j.Log[4] != "x" || len(j.Log[5]) != maxLine || len(j.Log[6]) != maxLine {
		t.Errorf("terminated: %d lines", len(j.Log))
	}
	// Up to twice maxLog lines are kept; past that, the last maxLog.
	for i := len(j.Log); i < 2*maxLog; i++ {
		h.logf(j, "line %d", i)
	}
	if len(j.Log) != 2*maxLog || j.dropped != 0 {
		t.Fatalf("kept %d, dropped %d", len(j.Log), j.dropped)
	}
	h.logf(j, "last")
	if len(j.Log) != maxLog || j.dropped != maxLog+1 || j.Log[maxLog-1] != "last" {
		t.Fatalf("kept %d, dropped %d", len(j.Log), j.dropped)
	}
	var st JobStatus
	hh := h.Handler()
	call(t, hh, "GET", fmt.Sprintf("/v1/job?since=%d", 2*maxLog), nil, &st)
	if strings.Join(st.Log, "|") != "last" || st.LogTotal != 2*maxLog+1 {
		t.Errorf("%d lines, total %d", len(st.Log), st.LogTotal)
	}
	call(t, hh, "GET", "/v1/job?since=0", nil, &st)
	if len(st.Log) != maxLog || st.Log[0] != fmt.Sprintf("line %d", maxLog+1) {
		t.Errorf("from 0: %d lines from %q", len(st.Log), st.Log[0])
	}
}

func TestAServiceActionIsRefusedUnderTheLifecycleLock(t *testing.T) {
	t.Parallel()
	e := installedVM(t)
	unlock, err := lockFile(filepath.Join(e.dir, lifecycleLock))
	if err != nil {
		t.Fatal(err)
	}
	hh := daemon(e, &fakeHost{}).Handler()
	var er errOf
	if code := call(t, hh, "POST", "/v1/services/api/restart", nil, &er); code != 409 || !strings.Contains(er.Error, "is running") {
		t.Errorf("%d %s", code, er.Error)
	}
	// The install is read under the lock: nothing of it is looked at before.
	if code := call(t, hh, "POST", "/v1/services/nope/restart", nil, &er); code != 409 {
		t.Errorf("an unknown service under the lock: %d %s", code, er.Error)
	}
	// So are reboot and shutdown, but for the boot's own run.
	if code := call(t, hh, "POST", "/v1/reboot", nil, &er); code != 409 || !strings.Contains(er.Error, "is running") {
		t.Errorf("reboot: %d %s", code, er.Error)
	}
	unlock()
	if code := call(t, hh, "POST", "/v1/services/api/restart", nil, nil); code != 200 {
		t.Errorf("after: %d", code)
	}
}

func TestTheBootMustHaveRun(t *testing.T) {
	t.Parallel()
	e := installedVM(t)
	host := &fakeHost{}
	hh := daemon(e, host).Handler()
	for state, want := range map[string]int{"queued": 409, "inactive": 200, "activating": 409, "deactivating": 409, "active": 200, "failed": 200, noBootUnit: 200} {
		host.mu.Lock()
		host.boot = state
		host.mu.Unlock()
		if code := call(t, hh, "POST", "/v1/services/api/restart", nil, nil); code != want {
			t.Errorf("%s: %d, want %d", state, code, want)
		}
	}
	// A hung boot holds the install's lock: it can still be power-cycled.
	unlock, err := lockFile(filepath.Join(e.dir, lifecycleLock))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	host.mu.Lock()
	host.boot = "activating"
	host.mu.Unlock()
	if code := call(t, hh, "POST", "/v1/shutdown", nil, nil); code != 202 {
		t.Errorf("a shutdown during the boot: %d", code)
	}
}

func TestTheJobLogKeepsBlankLinesAndOneEndPerCRLF(t *testing.T) {
	t.Parallel()
	h := &Hostd{}
	j := &job{Kind: "upgrade", State: "running"}
	w := &jobWriter{h: h, j: j}
	for _, chunk := range []string{"error:\n\ndetails\r", "\nnext\r\n", "a\rb\n"} {
		_, _ = io.WriteString(w, chunk)
	}
	if got := strings.Join(j.Log, "|"); got != "error:||details|next|a|b" {
		t.Errorf("log %q", got)
	}
}

// An upgrade whose reboot cannot be scheduled fails, and its log never announces the reboot.
func TestAnUpgradeAnnouncesItsRebootOnlyOnceScheduled(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.release("2.0.0", 1, nil)
	host := &fakeHost{gate: make(chan struct{})}
	d := daemon(p.env, host)
	hh := d.Handler()
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, nil); code != 202 {
		t.Fatalf("%d", code)
	}
	// A reboot claimed while the OS is written: the upgrade cannot schedule its own.
	if err := d.claimReboot(false, nil); err != nil {
		t.Fatal(err)
	}
	close(host.gate)
	j := waitJob(t, hh)
	if j.State != "failed" || !strings.Contains(j.Error, "a reboot is scheduled") || j.Reboot != nil {
		t.Errorf("%+v", j)
	}
	if log := strings.Join(j.Log, "\n"); strings.Contains(log, "rebooting into") {
		t.Errorf("announced a reboot not scheduled:\n%s", log)
	}
	if evs := ofKind(held(t, d.O.Dir), evRebootScheduled); len(evs) != 0 {
		t.Errorf("%+v", evs)
	}
}

// The daemon's socket appears at its path listening, with its owner and mode already given; closing
// it removes the path, unless another socket has taken it since.
func TestTheSocketAppearsListeningAndGuarded(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "sock") // short: a unix socket's path is bounded
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "host.sock")
	if err := os.WriteFile(path, nil, 0o600); err != nil { // a stale one is replaced
		t.Fatal(err)
	}
	l, err := listen(path, func(p string) error {
		if p == path {
			t.Error("perm given the socket's own path: it is reachable before its mode")
		}
		if fi, err := os.Stat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			t.Error("the socket is at its path before its mode is given")
		}
		if c, err := net.Dial("unix", p); err != nil {
			t.Errorf("not listening once made: %v", err)
		} else {
			c.Close()
		}
		return os.Chmod(p, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left beside it: %v", entries)
	}
	if l.Addr().String() != path {
		t.Errorf("serving on %s, not %s", l.Addr(), path)
	}
	if c, err := net.Dial("unix", path); err != nil {
		t.Fatal(err)
	} else {
		c.Close()
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("closed, the socket stays: %v", err)
	}
	// A daemon started since holds the path: the first one closing leaves it.
	first, err := listen(path, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	second, err := listen(path, func(string) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	first.Close()
	if c, err := net.Dial("unix", path); err != nil {
		t.Errorf("the newer socket was removed: %v", err)
	} else {
		c.Close()
	}
	// perm failing leaves nothing.
	if _, err := listen(filepath.Join(dir, "other.sock"), func(string) error { return errors.New("no group") }); err == nil {
		t.Fatal("perm's failure ignored")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("left after a failure: %v", entries)
	}
}

// Before the first install (none made, or one refused), updates and upgrade read the first
// install's settings: a newer release's OS replaces the one whose install was refused, and the boot
// into it makes the first install of that release.
func TestAnUpgradeBeforeTheFirstInstall(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	p.release("1.0.0", 2, nil)
	if err := os.RemoveAll(p.env.dir); err != nil {
		t.Fatal(err)
	}
	host := &fakeHost{}
	h := daemon(p.env, host)
	h.O.Settings = filepath.Join(t.TempDir(), "install.yaml")
	hh := h.Handler()
	// No settings: the request names the channel.
	var e errOf
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{}, &e); code != 400 || !strings.Contains(e.Error, "follows no channel") {
		t.Fatalf("no channel: %d %s", code, e.Error)
	}
	if err := os.WriteFile(h.O.Settings, []byte("channel: stable\nregistry: "+p.prefix+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e = errOf{}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "beta"}, &e); code != 409 || !strings.Contains(e.Error, "the first install follows stable (its settings)") || !e.Refused || e.Fix == "" {
		t.Fatalf("another channel: %d %+v", code, e)
	}
	var u Update
	if code := call(t, hh, "GET", "/v1/updates", nil, &u); code != 200 || !u.Available || u.Target != (Version{"1.0.0", 2}) {
		t.Fatalf("updates: %d %+v", code, u)
	}
	// An operator's first install holding the lock, .env not written yet.
	if err := os.MkdirAll(p.env.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockFile(filepath.Join(p.env.dir, lifecycleLock))
	if err != nil {
		t.Fatal(err)
	}
	e = errOf{}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{}, &e); code != 409 || !strings.Contains(e.Error, "an install is running") || !e.Refused ||
		e.Fix != "wait for the install to finish, then run again" {
		t.Fatalf("an install running: %d %+v", code, e)
	}
	unlock()
	no := false
	// The first install takes its inputs from its settings.
	e = errOf{}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Reboot: &no, Inputs: map[string]string{"SMTP_HOST": "mail"}}, &e); code != 409 || !e.Refused ||
		!strings.Contains(e.Error, "notes 1.0.0 (revision 2) adds no input to the install: the first install takes its inputs from its settings") {
		t.Fatalf("inputs: %d %+v", code, e)
	}
	// What an earlier upgrade staged, whose OS never booted, is not this one's.
	if err := os.WriteFile(stagedInputsFile(p.env.dir), []byte(`{"release":"0.9.0 1","inputs":{"K":"v"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Reboot: &no}, nil); code != 202 {
		t.Fatalf("%d", code)
	}
	j := waitJob(t, hh)
	if _, err := os.Stat(stagedInputsFile(p.env.dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an earlier upgrade's inputs are left: %v", err)
	}
	if log := strings.Join(j.Log, "\n"); j.State != "done" || !strings.Contains(log, "the next boot runs it and makes the first install") || strings.Contains(log, "backup") {
		t.Fatalf("%+v", j)
	}
	if !strings.Contains(fmt.Sprint(host.calls()), "kairos-agent upgrade --source oci:"+p.prefix+"/notes-os@") {
		t.Errorf("ran %v", host.calls())
	}
	if raw, err := os.ReadFile(osUpgradeFile(p.env.dir)); err != nil || string(raw) != "1.0.0 2\n" {
		t.Errorf("mark: %q %v", raw, err)
	}
	// A Docker host's daemon has no OS to write: still the install's alone.
	h.Docker = true
	if code := call(t, h.Handler(), "GET", "/v1/updates", nil, &e); code != 409 || !strings.Contains(e.Error, "not installed yet") {
		t.Errorf("Docker: %d %s", code, e.Error)
	}
}

// A handler giving an error its code keeps a refusal one: its fix and absent reach the client,
// which exits 3; any other error stays a failure.
func TestFailAsKeepsARefusal(t *testing.T) {
	t.Parallel()
	r := absent("install first", "no install")
	got, ok := Refusal(failAs(http.StatusBadRequest, fmt.Errorf("wrapped: %w", r)))
	if !ok || got.Fix != "install first" || !got.Absent || got.Reason != "wrapped: no install" {
		t.Errorf("a refusal: %+v %v", got, ok)
	}
	var he httpError
	if err := failAs(http.StatusConflict, r); !errors.As(err, &he) || he.code != http.StatusConflict {
		t.Errorf("the code: %v", err)
	}
	if _, ok := Refusal(failAs(http.StatusBadRequest, errors.New("broken"))); ok {
		t.Error("a failure became a refusal")
	}
}

// A body that is no request is refused, the same request refused again; one cut short is a
// failure.
func TestDecodeBodyRefusesWhatIsNoRequest(t *testing.T) {
	t.Parallel()
	var v struct{ Key string }
	for body, refused := range map[string]bool{`{"key": 1}`: true, `{"nope": 1}`: true, `{"key"`: false, `{"key":`: false, `nope`: true} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		err := decodeBodyUpTo(httptest.NewRecorder(), r, &v, 1024)
		if _, ok := Refusal(err); err == nil || ok != refused {
			t.Errorf("%s: %v, refused %v, want %v", body, err, ok, refused)
		}
	}
}

// bootMode reads immucore's sentinels: each system it marks, a reset of the disk as the recovery
// system it runs, a kairos.ram boot as the active system Kairos marks, none off Kairos.
func TestBootModeReadsEveryKairosSentinel(t *testing.T) {
	t.Parallel()
	for marks, want := range map[string]string{"": "", "active_mode": "active", "passive_mode": "passive", "recovery_mode": "recovery",
		"autoreset_mode": "recovery", "live_mode": "live", "active_mode in_ram_mode": "active", "upgrade_failure": ""} {
		dir := t.TempDir()
		for _, m := range strings.Fields(marks) {
			if err := os.WriteFile(filepath.Join(dir, m), []byte("1"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if got := bootMode(dir); got != want {
			t.Errorf("%q: %q, not %q", marks, got, want)
		}
	}
}

// An upgrade kairos-agent said it refused, or failed to write the image of, before it handed its
// finalize to the new system, both images as they were, leaves this system the active one: the
// next job needs no reboot. One that moved an image, failed once the finalize began (it may have
// labelled the images, written GRUB's entries), or failed without saying why keeps the mark until
// the reboot.
func TestAFailedUpgradeThatMovedNoSystemNeedsNoReboot(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		moved bool
		out   string
		kept  bool
	}{
		"refused":                  {out: "deploying image\nrefusing to upgrade: target KAIROS_INIT_VERSION \"v4.4.0\" is older\n"},
		"not written":              {out: "ERROR Failed deploying image to file '/run/cos/transition.img': pull: unauthorized\n"},
		"no room":                  {out: "ERROR not enough free space on the state partition (/run/initramfs/cos-state) for the upgrade image: 900 MiB free, about 2400 MiB needed. Free some space and run the upgrade again.\n"},
		"said nothing":             {kept: true},
		"no room, moved one":       {moved: true, out: "not enough free space on the state partition\n", kept: true},
		"no room, then finalize":   {out: "not enough free space on the state partition\nHanding off upgrade finalize to target kairos-agent\n", kept: true},
		"moved one":                {moved: true, out: "refusing to upgrade: target KAIROS_INIT_VERSION\n", kept: true},
		"failed in the finalize":   {out: "refusing to upgrade: target KAIROS_INIT_VERSION\nINFO Handing off upgrade finalize to target kairos-agent (/usr/bin/kairos-agent)\n", kept: true},
		"finalize said in a split": {out: "Failed deploying image to file\n" + strings.Repeat("x", 100) + "Handing off upgrade fina", kept: true},
	} {
		p := vmPublished(t, spec.Provider{Name: "none"}, nil)
		p.release("2.0.0", 1, nil)
		host := &fakeHost{err: errors.New("kairos-agent failed"), out: c.out}
		if name == "finalize said in a split" {
			host.out2 = "lize to target kairos-agent\n"
		}
		d := daemon(p.env, host)
		boots(t, d, "active", nil)
		// The images of one size and time: only which file each is tells a move.
		active, passive := filepath.Join(d.State, "cOS", "active.img"), filepath.Join(d.State, passiveImage)
		at := time.Unix(1700000000, 0)
		for _, img := range []string{active, passive} {
			if err := os.WriteFile(img, []byte("A"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(img, at, at); err != nil {
				t.Fatal(err)
			}
		}
		host.agent = func() {
			if c.moved {
				_ = os.Rename(active, passive)
				_ = os.WriteFile(active, []byte("B"), 0o644)
				_ = os.Chtimes(active, at, at)
			}
		}
		if err := os.WriteFile(newBaselineFile(d.O.Dir), []byte("notes 1.0.0 (revision 1)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		hh := d.Handler()
		if code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, nil); code != 202 {
			t.Fatalf("%s: %d", name, code)
		}
		j := waitJob(t, hh)
		if j.State != "failed" || !strings.Contains(j.Error, "kairos-agent failed") {
			t.Errorf("%s: %+v", name, j)
		}
		said := strings.Contains(strings.Join(j.Log, "\n"), "kairos-agent moved no system: this system stays the active one, and the next upgrade or rollback needs no reboot")
		if hint := strings.Contains(strings.Join(j.Log, "\n"), "does not fit the state partition this machine was installed with"); hint != strings.Contains(c.out, "not enough free space") {
			t.Errorf("%s: the no-room hint logged: %v", name, hint)
		}
		// What the job staged for the boot into 2.0.0 is put back as it was: the running
		// release's own pending crossing stays, no inputs are left staged.
		if raw, err := os.ReadFile(newBaselineFile(d.O.Dir)); c.kept == (err == nil && string(raw) == "notes 1.0.0 (revision 1)\n") {
			t.Errorf("%s: the crossing's mark: %q %v", name, raw, err)
		}
		if fileExists(filepath.Join(d.Run, osWritten)) != c.kept || said == c.kept {
			t.Errorf("%s: marked %v, said %v", name, fileExists(filepath.Join(d.Run, osWritten)), said)
		}
		e := errOf{}
		code := call(t, hh, "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable", DryRun: true}, &e)
		if c.kept != (code == 409 && strings.Contains(e.Error, "reboot first")) {
			t.Errorf("%s: a dry run after: %d %+v", name, code, e)
		}
	}
}

// A job whose marks for the boot into it fail to stage runs no kairos-agent: what it staged is
// put back (the running release's pending crossing, its inputs, no first-install mark), and the
// next job needs no reboot. Staging it could not read first keeps the mark.
func TestAnOSJobThatStagedNothingNeedsNoReboot(t *testing.T) {
	t.Parallel()
	for name, unreadable := range map[string]bool{"staged": false, "unreadable": true} {
		p := vmPublished(t, spec.Provider{Name: "none"}, nil)
		host := &fakeHost{}
		d := daemon(p.env, host)
		in, _ := d.run()
		dir := in.O.Dir
		if err := os.WriteFile(newBaselineFile(dir), []byte("notes 1.0.0 (revision 1)\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if unreadable {
			if err := os.Mkdir(osUpgradeFile(dir), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		j, err := d.startJob("upgrade", "notes:2.0.0", nil)
		if err != nil {
			t.Fatal(err)
		}
		d.osJob(j, in, "notes:2.0.0", "reg/notes", "reg/notes/notes-os@sha256:x", false, "upgrades the install", func() error {
			_ = os.Remove(newBaselineFile(dir))
			_ = os.WriteFile(stagedInputsFile(dir), []byte("{}"), 0o600)
			return errors.New("no space left on device")
		})
		st := waitJob(t, d.Handler())
		log := strings.Join(st.Log, "\n")
		if strings.Contains(fmt.Sprint(host.calls()), "kairos-agent") || st.State != "failed" {
			t.Errorf("%s: %+v %v", name, st, host.calls())
		}
		if unreadable {
			if !fileExists(filepath.Join(d.Run, osWritten)) || !strings.Contains(log, "kairos-agent did not run, but what the job staged for the boot could not be read before it: reboot before the next upgrade or rollback") {
				t.Errorf("%s: %s", name, log)
			}
			continue
		}
		raw, _ := os.ReadFile(newBaselineFile(dir))
		if fileExists(filepath.Join(d.Run, osWritten)) || string(raw) != "notes 1.0.0 (revision 1)\n" || fileExists(stagedInputsFile(dir)) ||
			!strings.Contains(log, "kairos-agent did not run: this system stays the active one, and the next upgrade or rollback needs no reboot") {
			t.Errorf("%s: crossing %q, %s", name, raw, log)
		}
	}
}
