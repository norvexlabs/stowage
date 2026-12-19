package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/norvexlabs/stowage/internal/testutil"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/norvexlabs/stowage/internal/spec"
)

// ctlSplit runs the VM's <short>-stow of e with args against the daemon on sock, its standard
// output and standard error apart.
func ctlSplit(e *env, sock string, args ...string) (stdout, stderr string, err error) {
	var out, errb bytes.Buffer
	cmd := vmCommand(e.r, e.self, &out, &errb, func(bool) Prompter { return nil }, clientTimes{unit: time.Millisecond})
	cmd.SetArgs(append(args, "--socket", sock))
	err = cmd.ExecuteContext(context.Background())
	return out.String(), errb.String(), err
}

// refusedFix is err's refusal's fix; empty when err is no refusal.
func refusedFix(err error) string { r, _ := Refusal(err); return r.Fix }

// strictJSON decodes raw into v, refusing a field v does not name and anything after it.
func strictJSON(t *testing.T, raw string, v any) {
	t.Helper()
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	if d.More() {
		t.Fatalf("more than one object:\n%s", raw)
	}
}

// boot-rollback's refusal (exit 3, nothing changed by it) is the boot's status, and the boot
// claims no change; any other exit is the boot's failure.
func TestTheBootPassesBootRollbacksRefusalOn(t *testing.T) {
	t.Parallel()
	for code, refused := range map[ExitCode]bool{3: true, 1: false} {
		e, _, _ := upgradedVM(t)
		e.r, e.self = bundledInstaller(t, "1.0.0", 1, nil) // the OS fell back to the release replaced
		in := e.installer(vm)
		var ran []string
		in.O.Exec = func(_ context.Context, _ string, args []string) error {
			ran = append(ran, args[0])
			return code
		}
		err := in.Boot(context.Background())
		if !slices.Equal(ran, []string{bootRollbackCmd}) {
			t.Fatalf("%d: ran %v", code, ran)
		}
		var got ExitCode
		switch {
		case refused && (!errors.As(err, &got) || got != 3 || errors.As(err, new(changedErr))):
			t.Errorf("%d: %#v", code, err)
		case !refused && (err == nil || errors.As(err, new(ExitCode)) || !strings.Contains(err.Error(), "exited with status 1")):
			t.Errorf("%d: %v", code, err)
		}
	}
	// A step before it removed a mark (an upgrade's, a stale new-baseline's): the boot changed
	// something, so the refusal is its failure; a removal that found nothing changed nothing.
	for name, mark := range map[string]func(dir string) string{"os-upgrade": osUpgradeFile, "new-baseline": newBaselineFile} {
		e, _, _ := upgradedVM(t)
		e.r, e.self = bundledInstaller(t, "1.0.0", 1, nil)
		in := e.installer(vm)
		if err := os.WriteFile(mark(in.O.Dir), []byte("notes-9.9.9-1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		in.O.Exec = func(context.Context, string, []string) error { return ExitCode(3) }
		err := in.Boot(context.Background())
		if err == nil || errors.As(err, new(ExitCode)) || isRefused(err) || !strings.Contains(err.Error(), "exited with status 3") || fileExists(mark(in.O.Dir)) {
			t.Errorf("%s: %#v", name, err)
		}
	}
}

// The VM's `status --json` carries the machine interface's names: the format, the release
// `rollback` goes back to, and the keys of the inputs recorded — never a value, an input's or a
// secret's.
func TestVMStatusJSON(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	e.r, e.self = bundledInstaller(t, "1.0.0", 1, func(s *spec.Spec) {
		s.Inputs = append(s.Inputs, spec.Input{Key: "ACCESS_TOKEN", Secret: true})
	})
	if err := e.install(func(o *Options) { vm(o); o.Set = map[string]string{"ACCESS_TOKEN": "tok-not-to-be-printed"} }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	sock := served(t, daemon(e, &fakeHost{}))
	out, _, err := ctlSplit(e, sock, "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var st Status
	strictJSON(t, out, &st)
	if !strings.HasPrefix(out, "{\n  \"format\": 2,\n") || st.Installed == nil || *st.Installed != (Version{"1.0.0", 1}) ||
		st.Previous != nil || !strings.Contains(out, `"previous": null`) || st.Inputs == nil || !slices.Equal(*st.Inputs, []string{"ACCESS_TOKEN", "ADMIN_EMAIL"}) {
		t.Errorf("%+v\n%s", st, out)
	}
	env := e.readEnv()
	for _, k := range []string{"ADMIN_EMAIL", "ACCESS_TOKEN", "SESSION_SECRET", "POSTGRES_PASSWORD"} {
		if v := get(env, k); v == "" || strings.Contains(out, v) {
			t.Errorf("%s=%q is printed, or not recorded:\n%s", k, v, out)
		}
	}
	// --values: the operator's alone, never a secret's; --json's alone.
	out, _, err = ctlSplit(e, sock, "status", "--json", "--values")
	if err != nil {
		t.Fatal(err)
	}
	st = Status{}
	strictJSON(t, out, &st)
	if st.Values == nil || st.Values.Inputs["ADMIN_EMAIL"] != get(env, "ADMIN_EMAIL") || st.Values.TLS != Loopback || len(st.Values.Ports) == 0 ||
		strings.Contains(out, "tok-not-to-be-printed") {
		t.Errorf("values %+v\n%s", st.Values, out)
	}
	if _, _, err := ctlSplit(e, sock, "status", "--values"); err == nil || !strings.Contains(err.Error(), "--values goes with --json") {
		t.Errorf("--values without --json: %v", err)
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/v1/status?values=1", nil)
	req.Header.Set("Authorization", "Bearer "+get(env, spec.HostTokenVar("api")))
	if daemon(e, &fakeHost{}).AppHandler().ServeHTTP(w, req); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), get(env, "ADMIN_EMAIL")) {
		t.Errorf("the app socket's values: %d %s", w.Code, w.Body.String())
	}
	// Any spelling of the query: the app socket refuses it; the operator's reads it or refuses it.
	for q, want := range map[string][2]int{"values=0": {http.StatusForbidden, http.StatusOK}, "values=true": {http.StatusForbidden, http.StatusOK}, "values=yes": {http.StatusForbidden, http.StatusBadRequest}} {
		for i, h := range []http.Handler{daemon(e, &fakeHost{}).AppHandler(), daemon(e, &fakeHost{}).Handler()} {
			w := httptest.NewRecorder()
			req := httptest.NewRequest("GET", "/v1/status?"+q, nil)
			req.Header.Set("Authorization", "Bearer "+get(env, spec.HostTokenVar("api")))
			if h.ServeHTTP(w, req); w.Code != want[i] || (q == "values=true" && i == 1 && !strings.Contains(w.Body.String(), `"values"`)) {
				t.Errorf("%s on socket %d: %d %s", q, i, w.Code, w.Body.String())
			}
		}
	}

	// Upgraded: the release replaced is the previous one, by version alone (the OS carries it).
	e, d, _ := upgradedVM(t)
	out, _, err = ctlSplit(e, served(t, d), "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	st = Status{}
	strictJSON(t, out, &st)
	if st.Previous == nil || *st.Previous != (StatusRelease{Version: "1.0.0", Revision: 1}) || st.Inputs == nil || !slices.Equal(*st.Inputs, []string{"ADMIN_EMAIL"}) {
		t.Errorf("%+v\n%s", st, out)
	}

	// Before the first install: no inputs to tell.
	e = vmEnv(t, "1.0.0")
	out, _, err = ctlSplit(e, served(t, daemon(e, &fakeHost{})), "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	st = Status{}
	strictJSON(t, out, &st)
	if st.Installed != nil || st.Previous != nil || st.Inputs != nil || strings.Contains(out, `"inputs"`) {
		t.Errorf("%+v\n%s", st, out)
	}
}

// The OS's <short>-stow describes the release it carries, as the Docker installer does.
func TestVMDescribe(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	out, _, err := ctlSplit(e, "unused", "describe", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := printJSON(&b, Describe(e.r)); err != nil {
		t.Fatal(err)
	}
	if out != b.String() {
		t.Errorf("%s\nwant\n%s", out, b.String())
	}
	// The VM's own installer has no `vm vsphere power`: it does not name it.
	if strings.Contains(out, "vsphere-power") {
		t.Errorf("the VM's describe names vsphere-power: %s", out)
	}
}

// result is one Result as --json prints it, decoded strictly.
func result(t *testing.T, out string) Result {
	t.Helper()
	var r Result
	strictJSON(t, out, &r)
	if r.Format != MachineFormat {
		t.Errorf("format %d", r.Format)
	}
	return r
}

// upgrade and rollback under --json print one Result alone on standard output: done, the release
// installed after the run as the daemon tells it; nothing, with the refusal and its fix when a
// rule said no before anything changed (client side, or the daemon's); and none at all on a
// failure — a refusal answered once the job started included, which is a failure.
func TestVMVerbsJSONResults(t *testing.T) {
	t.Parallel()
	avail := Update{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"2.0.0", 1}, Available: true}
	refused := func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 409, map[string]any{"error": "it is yanked", "fix": "choose another release", "refused": true})
	}
	refusedBare := func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 409, map[string]any{"error": "it is not the installer of notes 2.0.0", "refused": true})
	}
	started := func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 202, JobStarted{Job: "upgrade", Target: "2.0.0-1", Started: fakeStart, Events: ptr(int64(0))})
	}
	// dryRun answers plan to a request asking a dry run, confirming a release unless confirmless;
	// anything else fails.
	dryRun := func(plan any, confirmless bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				DryRun  bool     `json:"dry_run"`
				Confirm *Version `json:"confirm"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !body.DryRun || (body.Confirm == nil) != confirmless {
				reply(w, 500, map[string]any{"error": "not a confirmed dry run"})
				return
			}
			reply(w, 200, plan)
		}
	}
	// answers is the daemon's plain error answer, not a refusal, with status.
	answers := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			reply(w, status, map[string]any{"error": "the daemon says no"})
		}
	}
	jobEnds := func(state string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			reply(w, 200, JobStatus{Started: ptr(fakeStart), Kind: "upgrade", Target: "2.0.0-1", State: state, Error: "it broke", Log: []string{"a line"}})
		}
	}
	for name, c := range map[string]struct {
		args     []string
		routes   map[string]http.HandlerFunc
		result   string // "" : no Result, a failure
		fix      string
		exit3    bool
		released bool
	}{
		"upgrade done": {[]string{"upgrade", "--yes"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) }, "POST /v1/upgrade": started, "GET /v1/job": jobEnds("done"),
		}, ResultDone, "", false, true},
		"upgrade with nothing to do": {[]string{"upgrade", "--yes"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) {
				reply(w, 200, Update{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"1.0.0", 1}})
			},
		}, ResultNothing, "", false, true},
		"upgrade --version refused here": {[]string{"upgrade", "--yes", "--version", "0.9.0"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) {
				reply(w, 200, Update{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"0.9.0", 1}})
			},
		}, ResultNothing, "choose a release published with an OS bundle after the one this VM runs", true, true},
		"upgrade without a terminal or --yes": {[]string{"upgrade"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) },
		}, ResultNothing, "give --yes, which upgrades without asking", true, true},
		"upgrade --kit refused before it runs": {[]string{"upgrade", "--yes", "--kit", "k.kit"}, nil,
			ResultNothing, "a re-run, `sudo notes-stow install --kit FILE`, gives it to the install", true, true},
		"upgrade --given refused before it runs": {[]string{"upgrade", "--yes", "--given", "g.yaml"}, nil,
			ResultNothing, "a re-run, `sudo notes-stow install --kit FILE`, gives it to the install", true, true},
		"upgrade refused by the daemon": {[]string{"upgrade", "--yes"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) }, "POST /v1/upgrade": refused,
		}, ResultNothing, "choose another release", true, true},
		"upgrade refused by the daemon without a fix": {[]string{"upgrade", "--yes"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) }, "POST /v1/upgrade": refusedBare,
		}, ResultNothing, "", true, true},
		"upgrade refused once its job started": {[]string{"upgrade", "--yes"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) }, "POST /v1/upgrade": started, "GET /v1/job": refused,
		}, "", "", false, false},
		"upgrade failed": {[]string{"upgrade", "--yes"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) }, "POST /v1/upgrade": started, "GET /v1/job": jobEnds("failed"),
		}, "", "", false, false},
		"rollback done": {[]string{"rollback", "--yes"}, map[string]http.HandlerFunc{
			"GET /v1/rollback": func(w http.ResponseWriter, _ *http.Request) {
				reply(w, 200, RollbackPlan{From: Version{"2.0.0", 1}, To: Version{"1.0.0", 1}})
			},
			"POST /v1/rollback": started, "GET /v1/job": jobEnds("done"),
		}, ResultDone, "", false, true},
		"rollback refused by the daemon":               {[]string{"rollback", "--yes"}, map[string]http.HandlerFunc{"GET /v1/rollback": refused}, ResultNothing, "choose another release", true, true},
		"rollback refused by the daemon without a fix": {[]string{"rollback", "--yes"}, map[string]http.HandlerFunc{"GET /v1/rollback": refusedBare}, ResultNothing, "", true, true},
		"rollback refused once its job started": {[]string{"rollback", "--yes"}, map[string]http.HandlerFunc{
			"GET /v1/rollback": func(w http.ResponseWriter, _ *http.Request) {
				reply(w, 200, RollbackPlan{From: Version{"2.0.0", 1}, To: Version{"1.0.0", 1}})
			},
			"POST /v1/rollback": started, "GET /v1/job": refused,
		}, "", "", false, false},
		"upgrade --dry-run, nothing asked": {[]string{"upgrade", "--dry-run"}, map[string]http.HandlerFunc{
			"GET /v1/updates":  func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) },
			"POST /v1/upgrade": dryRun(UpgradePlan{To: Version{"2.0.0", 1}, Does: "upgrades the install"}, false),
		}, ResultNothing, "", false, true},
		"upgrade --dry-run refused by the daemon": {[]string{"upgrade", "--dry-run"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) }, "POST /v1/upgrade": refused,
		}, ResultNothing, "choose another release", true, true},
		"rollback --dry-run, nothing asked": {[]string{"rollback", "--dry-run"}, map[string]http.HandlerFunc{
			"POST /v1/rollback": dryRun(RollbackPlan{From: Version{"2.0.0", 1}, To: Version{"1.0.0", 1}}, true),
		}, ResultNothing, "", false, true},
		"rollback --dry-run refused by the daemon": {[]string{"rollback", "--dry-run"}, map[string]http.HandlerFunc{
			"POST /v1/rollback": refused,
		}, ResultNothing, "choose another release", true, true},
		// The daemon says what is a refusal: a plain error answer stays a failure, dry run or not.
		"upgrade --dry-run with a plain error": {[]string{"upgrade", "--dry-run"}, map[string]http.HandlerFunc{
			"GET /v1/updates": func(w http.ResponseWriter, _ *http.Request) { reply(w, 200, avail) }, "POST /v1/upgrade": answers(409),
		}, "", "", false, false},
		"rollback --dry-run with a plain error": {[]string{"rollback", "--dry-run"}, map[string]http.HandlerFunc{
			"POST /v1/rollback": answers(503),
		}, "", "", false, false},
		"rollback without a terminal or --yes": {[]string{"rollback"}, map[string]http.HandlerFunc{
			"GET /v1/rollback": func(w http.ResponseWriter, _ *http.Request) {
				reply(w, 200, RollbackPlan{From: Version{"2.0.0", 1}, To: Version{"1.0.0", 1}})
			},
		}, ResultNothing, "give --yes, which goes back without asking", true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := vmEnv(t, "1.0.0")
			mux := http.NewServeMux()
			for p, h := range c.routes {
				mux.HandleFunc(p, h)
			}
			mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
				reply(w, 200, Status{Name: "notes", Installed: &Version{"1.0.0", 1}, Job: "idle"})
			})
			out, log, err := ctlSplit(e, servedHandler(t, mux), append(c.args, "--json")...)
			if _, ok := Refusal(err); ok != c.exit3 || !c.exit3 && c.result != "" && err != nil {
				t.Errorf("err %v (refused %t)\n%s", err, ok, log)
			}
			if c.result == "" {
				if out != "" || err == nil {
					t.Errorf("a failure printed %q (err %v)", out, err)
				}
				return
			}
			r := result(t, out)
			if r.Result != c.result || (r.Release == nil || *r.Release != (Version{"1.0.0", 1})) != !c.released {
				t.Errorf("%+v\n%s", r, out)
			}
			switch {
			case !c.exit3 && r.Refused != nil, c.exit3 && (r.Refused == nil || r.Refused.Fix != c.fix || r.Refused.Reason != err.Error()):
				t.Errorf("refused %+v, want the fix %q", r.Refused, c.fix)
			}
			// The run's text is the log's, never standard output's.
			if strings.Contains(out, "2.0.0 (revision 1) on stable") || strings.Contains(out, "the passive system carries") || strings.Contains(out, "dry run") {
				t.Errorf("text on standard output:\n%s", out)
			}
		})
	}
}

// The VM's install under --json: a refusal prints its Result, a failure none.
func TestVMInstallJSON(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	dir := filepath.Join(t.TempDir(), "install")
	out, _, err := ctlSplit(e, "unused", "install", "--json", "--dir", dir, "--no-input", "--secrets", "s.yaml", "--given", "g.yaml")
	if r := result(t, out); !isRefused(err) || r.Result != ResultNothing || r.Refused == nil || r.Refused.Fix != "give --secrets or --given, not both" || r.Release != nil {
		t.Errorf("%v\n%s", err, out)
	}
	out, _, err = ctlSplit(e, "unused", "install", "--json", "--dir", dir, "--no-input", "--channel", "Bad Channel")
	if err == nil || isRefused(err) || out != "" {
		t.Errorf("%v\n%q", err, out)
	}
}

// The daemon answers a refusal as one (refused, with its fix when it has one), which the client
// takes as a refusal (exit 3); any other error is neither refused nor fixed.
func TestTheDaemonAnswersARefusalWithItsFix(t *testing.T) {
	t.Parallel()
	p := vmPublished(t, spec.Provider{Name: "none"}, nil)
	d := daemon(p.env, &fakeHost{})
	h := d.Handler()
	answer := func(method, path string, body any) (int, map[string]any) {
		t.Helper()
		var out map[string]any
		code := call(t, h, method, path, body, &out)
		if out["refused"] != true {
			t.Errorf("%s %s: not refused: %v", method, path, out)
		}
		return code, out
	}
	// Going back: from the passive system, with no passive system, with no previous release; and
	// a rollback check's refusal.
	boots(t, d, "passive", nil)
	if code, out := answer("GET", "/v1/rollback", nil); code != 409 || out["fix"] != "nothing to go back to: the VM runs the earlier system already" {
		t.Errorf("passive: %d %v", code, out)
	}
	_ = os.Remove(filepath.Join(d.O.Cos, "passive_mode"))
	boots(t, d, "active", nil)
	passive := filepath.Join(d.assessment().dir, passiveImage)
	if err := os.Remove(passive); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if code, out := answer("GET", "/v1/rollback", nil); code != 409 || out["fix"] != "nothing to go back to: an upgrade leaves the system it replaces" {
		t.Errorf("no passive: %d %v", code, out)
	}
	if err := os.MkdirAll(filepath.Dir(passive), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(passive, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out := answer("GET", "/v1/rollback", nil); code != 409 || out["fix"] != "nothing to go back to: an upgrade keeps the release it replaces" {
		t.Errorf("no previous: %d %v", code, out)
	}
	w := httptest.NewRecorder()
	replyErr(w, failAs(409, rollbackRefused("the database moved on")))
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if fix, _ := out["fix"].(string); w.Code != 409 || out["error"] != "the database moved on" || out["refused"] != true || !strings.HasPrefix(fix, "stay on the installed release") {
		t.Errorf("%d %v", w.Code, out)
	}
	// A refusal without a fix, as it is or as failAs makes it: refused, no fix.
	for _, err := range []error{refuse("", "no"), failAs(409, refuse("", "no"))} {
		w := httptest.NewRecorder()
		replyErr(w, err)
		if !strings.Contains(w.Body.String(), `"refused":true`) || strings.Contains(w.Body.String(), "fix") {
			t.Errorf("%v: %s", err, w.Body)
		}
	}
	// An error that is no refusal: neither refused nor fixed.
	for _, err := range []error{fail(409, "a job (upgrade) is running"), failAs(409, errors.New("plain"))} {
		w := httptest.NewRecorder()
		replyErr(w, err)
		if strings.Contains(w.Body.String(), "fix") || strings.Contains(w.Body.String(), "refused") {
			t.Errorf("%v: %s", err, w.Body)
		}
	}
	// The client: refused makes the answer a Refused, with its fix or without; a fix alone, or
	// neither, a plain error.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /refused", func(w http.ResponseWriter, _ *http.Request) { replyErr(w, refuseAs(409, "do this", "no")) })
	mux.HandleFunc("GET /refused-nofix", func(w http.ResponseWriter, _ *http.Request) { replyErr(w, refuseAs(409, "", "no")) })
	mux.HandleFunc("GET /fix-alone", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 409, map[string]string{"error": "no", "fix": "do this"})
	})
	mux.HandleFunc("GET /failed", func(w http.ResponseWriter, _ *http.Request) { replyErr(w, fail(409, "no")) })
	sock := servedHandler(t, mux)
	c := &hostClient{http: socketClient(&sock)}
	if r, ok := Refusal(c.do(context.Background(), "GET", "/refused", nil, nil)); !ok || r.Reason != "no" || r.Fix != "do this" {
		t.Errorf("%+v %t", r, ok)
	}
	if r, ok := Refusal(c.do(context.Background(), "GET", "/refused-nofix", nil, nil)); !ok || r.Reason != "no" || r.Fix != "" {
		t.Errorf("no fix: %+v %t", r, ok)
	}
	for _, path := range []string{"/fix-alone", "/failed"} {
		if err := c.do(context.Background(), "GET", path, nil, nil); err == nil || isRefused(err) {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// vm seed --json is the seed vm create's manual path writes, by the same steps: the cloud-config
// with its one-time host key, that key's known_hosts line, fingerprint and private key, and the
// disk each platform boots, by digest. It never asks, and carries no secret input.
func TestVMSeed(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2", "raw")
	v.r.Spec.Inputs = append(v.r.Spec.Inputs, spec.Input{Key: "ACCESS_TOKEN", Secret: true})
	v.vars["ACCESS_TOKEN"] = "tok-not-to-be-printed"
	asked := &askCounter{}
	platform := "truenas"
	seed := func(mod func(*Options), channel string) (*VMSeed, error) {
		in := v.installer(func(o *Options) {
			o.PublicAddr = func(context.Context) (netip.Addr, error) { return netip.MustParseAddr("198.51.100.40"), nil }
			o.TLS, o.Set = "internal", map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
			o.Prompt = asked // never asked
			if mod != nil {
				mod(o)
			}
		})
		return in.SeedVM(context.Background(), &VMCreate{Platform: platform, Hostname: "notes-1", User: "ops", SSHKey: v.key}, SeedOptions{Channel: channel})
	}
	beta := *v.r.Manifest
	beta.Channel = "beta"
	v.putRelease("beta", &beta) // --channel names a channel the registry holds a release on
	s, err := seed(nil, "beta")
	if err != nil || asked.n != 0 {
		t.Fatalf("%v (asked %d times)\n%s", err, asked.n, v.log)
	}
	raw, _ := json.Marshal(s)
	if strings.Contains(string(raw), "tok-not-to-be-printed") {
		t.Errorf("a secret input in the seed:\n%s", raw)
	}
	st, cc := cloudSettings(t, s.UserData)
	if s.Format != MachineFormat || s.Platform != "truenas" || st.Channel != "beta" || st.AwaitSecrets || st.Inputs["ADMIN_EMAIL"] != "admin@example.org" || st.Inputs["ACCESS_TOKEN"] != "" {
		t.Errorf("%+v\n%+v", s, st)
	}
	// The key the cloud-config carries is the one the line and the fingerprint name.
	var carried bool
	for _, stg := range cc.Stages {
		for _, x := range stg {
			for _, f := range x.Files {
				carried = carried || f.Content == s.HostKeyPrivate
			}
		}
	}
	priv, err := ssh.ParsePrivateKey([]byte(s.HostKeyPrivate))
	if err != nil || !carried {
		t.Fatalf("%v; carried %t", err, carried)
	}
	if len(s.HostKeys) != 1 {
		t.Fatalf("host keys %+v", s.HostKeys)
	}
	hk := s.HostKeys[0]
	_, hosts, pub, _, _, err := ssh.ParseKnownHosts([]byte(hk.KnownHostsLine))
	if err != nil || !slices.Equal(hosts, []string{seedHostAlias}) || !bytes.Equal(pub.Marshal(), priv.PublicKey().Marshal()) || hk.Fingerprint != ssh.FingerprintSHA256(pub) ||
		hk.Type != ssh.KeyAlgoECDSA384 || pub.Type() != hk.Type || hk.KnownHostsLine != seedHostAlias+" "+hk.PublicKey {
		t.Errorf("%v %v %+v", err, hosts, hk)
	}
	// Every platform the registry holds a disk for, by digest: qcow2 where it boots it, raw on EC2.
	for p, f := range map[string]string{"truenas": "qcow2", "proxmox": "qcow2", "libvirt": "qcow2", "scaleway": "qcow2", "aws": "raw"} {
		if d := s.Disk[p]; d.Format != f || d.Image != v.prefix+"/notes-disk@"+v.r.Manifest.Artifacts.Disks[f] {
			t.Errorf("%s: %+v", p, d)
		}
	}
	if _, ok := s.Disk["vmware"]; ok || len(s.Disk) != 5 {
		t.Errorf("%v", s.Disk)
	}

	// A secret input the answers give: the first install waits for it over SSH (install --given -),
	// as vm create's does; the seed names its key, never its value.
	answers := func(o *Options) { o.Answers = map[string]string{"ACCESS_TOKEN": "tok-not-to-be-printed"} }
	s2, err := seed(answers, "")
	if err != nil {
		t.Fatal(err)
	}
	raw2, _ := json.Marshal(s2)
	st2, cc2 := cloudSettings(t, s2.UserData)
	if strings.Contains(string(raw2), "tok-not") || !slices.Equal(s2.AwaitGiven, []string{"ACCESS_TOKEN"}) || s2.AwaitSecrets || s2.AwaitTLS ||
		!st2.AwaitSecrets || awaitedGiven(cc2) != "given" || st2.Inputs["ACCESS_TOKEN"] != "" {
		t.Errorf("answers' secret: %+v %+v %q\n%s", s2, st2, awaitedGiven(cc2), raw2)
	}
	if s.AwaitGiven != nil || strings.Contains(string(raw), `"await_given"`) {
		t.Errorf("await_given without a secret answer: %v", s.AwaitGiven)
	}
	// Beside --await-secrets: refused, as the install waits for one of them; never printed.
	in := v.installer(func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org"}
		answers(o)
	})
	_, err = in.SeedVM(context.Background(), &VMCreate{Platform: platform, Hostname: "notes-1", User: "ops", SSHKey: v.key}, SeedOptions{AwaitSecrets: true})
	if r, ok := Refusal(err); !ok || !strings.Contains(r.Reason, "--await-secrets and ACCESS_TOKEN: the first install waits for one of them") || strings.Contains(r.Reason, "tok-not") || r.Fix != "remove ACCESS_TOKEN from the --answers file, or leave out --await-secrets" {
		t.Errorf("answers and --await-secrets: %v", err)
	}
	modes := v.r.Spec.Front.TLSModes
	v.r.Spec.Front.TLSModes = append(append([]string{}, modes...), "dns-cloudflare")
	// On a command line too (--set-file lands in Set as well): the seed's own refusal (exit 3,
	// its fix), never vm create's, whose way a seed refuses; the front's token alike.
	for name, mod := range map[string]func(*Options){
		"a project secret": func(o *Options) { o.Set["ACCESS_TOKEN"] = "tok-not-to-be-printed" },
		"the front's token": func(o *Options) {
			o.TLS, o.Set[CloudflareTokenVar] = "dns-cloudflare", "tok-not-to-be-printed"
		},
	} {
		_, err = seed(mod, "")
		key := "ACCESS_TOKEN"
		if name == "the front's token" {
			key = CloudflareTokenVar
		}
		if r, ok := Refusal(err); !ok || !strings.Contains(r.Reason, key+": a seed carries no secret input") || strings.Contains(r.Reason, "tok-not") || !strings.Contains(r.Fix, "install --given -") {
			t.Errorf("%s: %v", name, err)
		}
	}
	v.r.Spec.Front.TLSModes = modes
	// A secret input the VM's install never takes (another shape's): not one of its inputs, so
	// refused as unknown, never as a secret the seed would give over SSH.
	v.r.Spec.Inputs = append(v.r.Spec.Inputs, spec.Input{Key: "DOCKER_ONLY_TOKEN", Secret: true, Shapes: []string{"docker"}})
	_, err = seed(func(o *Options) { o.Set["DOCKER_ONLY_TOKEN"] = "tok-not-to-be-printed" }, "")
	if err == nil || !strings.Contains(err.Error(), "no input of this install is named DOCKER_ONLY_TOKEN") || strings.Contains(err.Error(), "tok-not") {
		t.Errorf("another shape's secret: %v", err)
	}
	v.r.Spec.Inputs = v.r.Spec.Inputs[:len(v.r.Spec.Inputs)-1]
	// vm create given a secret input on a command line: a refusal too (exit 3), never the value,
	// with no fix: what clears it depends on the rest of the run (--answers, --secrets, others).
	create := v.installer(func(o *Options) {
		o.TLS, o.Set = "internal", map[string]string{"ADMIN_EMAIL": "admin@example.org", "APP_DOMAIN": "app.example.org", "API_DOMAIN": "api.example.org", "ACCESS_TOKEN": "tok-not-to-be-printed"}
		o.Prompt = asked
	})
	if _, _, _, err := create.vmSettings(context.Background()); !isRefused(err) || err.Error() != "ACCESS_TOKEN is a secret input, which a command line (--set, --set-file) never carries" ||
		refusedFix(err) != "" {
		t.Errorf("vm create --set of a secret: %v (fix %q)", err, refusedFix(err))
	}
	// A bad channel: refused before the registry is read (a --registry that does not parse would
	// be refused first).
	unread := func(o *Options) { o.Registry = "not a registry" }
	if _, err := seed(unread, "Bad Channel"); err == nil || !strings.Contains(err.Error(), "is not a channel name") {
		t.Errorf("%v", err)
	}
	if _, err := seed(unread, ""); err == nil || !strings.Contains(err.Error(), "--registry") {
		t.Fatalf("the positive control: %v", err)
	}
	// No platform, one no Stowage knows, or one whose disk the registry lacks: refused once the
	// registry is read (exit 3), naming the platforms it offers, so the fix holds.
	offered := "give --platform one of truenas, "
	for p, want := range map[string]string{"": "--platform is required (truenas, ", "nowhere": "--platform nowhere: notes 1.0.0 offers truenas, ", "vmware": "--platform vmware: "} {
		platform = p
		_, err := seed(nil, "")
		if fix := refusedFix(err); !isRefused(err) || !strings.Contains(err.Error(), want) || !strings.HasPrefix(fix, offered) || strings.Contains(fix, "vmware") {
			t.Errorf("%q: %v (fix %q)", p, err, fix)
		}
	}
	platform = "truenas"

	// No required secret input nothing gives: no waiting (the field left out).
	if s.Waiting != nil || strings.Contains(string(raw), `"waiting"`) {
		t.Errorf("waiting %v:\n%s", s.Waiting, raw)
	}
	// Required secret inputs nothing gives: their keys, sorted, never a value.
	v.r.Spec.Inputs = append(v.r.Spec.Inputs, spec.Input{Key: "ZONE_KEY", Secret: true, Required: true}, spec.Input{Key: "API_KEY", Secret: true, Required: true})
	s, err = seed(nil, "")
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := json.Marshal(s); !slices.Equal(s.Waiting, []string{"API_KEY", "ZONE_KEY"}) || !strings.Contains(string(raw), `"waiting":["API_KEY","ZONE_KEY"]`) {
		t.Errorf("waiting %v:\n%s", s.Waiting, raw)
	}
}

// vm seed's command prints the seed alone, as JSON, and takes --json only.
func TestVMSeedCommand(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	var out, errb bytes.Buffer
	o := v.installer(nil).O
	o.Out, o.Log = &out, &errb
	in := &Installer{R: v.r}
	var sets, setFiles, domains []string
	var answers string
	var noInput, accessible, takesTLS bool
	prepare := func() error {
		var err error
		if o.Set, err = parseSets(sets); err != nil {
			return err
		}
		if o.Domains, err = parseDomains(domains); err != nil {
			return err
		}
		in.O = o
		return nil
	}
	c := vmCreateCommand(in, &o, prepare, func(bool) Prompter { return nil }, &sets, &setFiles, &domains, &answers, &noInput, &accessible, &takesTLS)
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	// The machine flags' help is true of each command: vm seed never asks.
	for verb, want := range map[string]string{"seed": "; required", "create": "; asked on a terminal"} {
		sub, _, err := c.Find([]string{verb})
		if err != nil {
			t.Fatal(err)
		}
		p, d, b := sub.Flags().Lookup("platform").Usage, sub.Flags().Lookup("device").Usage, sub.Flags().Lookup("base-url").Usage
		if !strings.HasSuffix(p, want) || !strings.HasSuffix(d, map[string]string{"seed": "; required with metal and metal-ipxe", "create": want}[verb]) ||
			!strings.HasSuffix(b, map[string]string{"seed": "; required with metal-ipxe", "create": want}[verb]) {
			t.Errorf("%s: %q, %q, %q", verb, p, d, b)
		}
	}
	c.SetArgs([]string{"seed", "--platform", "truenas", "--ssh-key", v.key})
	if err := c.Execute(); err == nil || !strings.Contains(err.Error(), "json") {
		t.Errorf("without --json: %v", err)
	}
	c.SetArgs([]string{"seed", "--json", "--platform", "truenas", "--ssh-key", v.key, "--user", "ops", "--tls", "internal",
		"--set", "ADMIN_EMAIL=admin@example.org", "--domains", "app=app.example.org,api=api.example.org"})
	if err := c.Execute(); err != nil {
		t.Fatalf("%v\n%s", err, errb.String())
	}
	var s VMSeed
	strictJSON(t, out.String(), &s)
	if s.Platform != "truenas" || s.Disk["truenas"].Format != "qcow2" {
		t.Errorf("%+v", s)
	}
}

// --known-hosts-line gives the VM's host key in place of vm create's record: ssh checks that key
// alone, strictly, under the line's host name; a line that is not one host's key is refused
// before any connection.
func TestKnownHostsLine(t *testing.T) {
	t.Parallel()
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEAIlrmYko7n75rw1in9PSsqvQQwoVBxv2WjCA2q6yuS"
	state := t.TempDir()
	in := &Installer{R: kitRelease(), O: Options{Log: io.Discard, SSH: &kitSSH{}, Getenv: func(k string) string {
		if k == "XDG_STATE_HOME" {
			return state
		}
		return ""
	}}}
	// No vm create state for this VM: the line alone is its key.
	l, err := in.link(VMReach{Host: "notes-1", User: "ops", Address: "192.0.2.10", KnownHostsLine: "VM-Seed-Host-Key " + key + " a comment\n"})
	if err != nil {
		t.Fatal(err)
	}
	args := l.args("true")
	if !slices.Contains(args, "StrictHostKeyChecking=yes") || !slices.Contains(args, "HostKeyAlias=vm-seed-host-key") || !slices.Contains(args, `UserKnownHostsFile="`+l.known+`"`) ||
		slices.ContainsFunc(args, func(a string) bool { return strings.Contains(a, "accept-new") }) || !slices.Contains(args, "ops@192.0.2.10") {
		t.Errorf("%q", args)
	}
	if raw, err := os.ReadFile(l.known); err != nil || string(raw) != "vm-seed-host-key "+key+"\n" || filepath.Dir(l.known) != filepath.Join(state, "notes", "known-hosts") {
		t.Errorf("%s %q: %v", l.known, raw, err)
	}
	if fi, err := os.Stat(l.known); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", fi, err)
	}
	// The same line, the same file.
	if l2, err := in.link(VMReach{Host: "notes-1", KnownHostsLine: "vm-seed-host-key " + key}); err != nil || l2.known != l.known {
		t.Errorf("%v %s", err, l2.known)
	}
	// A line ending CRLF (a file saved on Windows) is the same line.
	if l3, err := in.link(VMReach{Host: "notes-1", KnownHostsLine: "vm-seed-host-key " + key + "\r\n"}); err != nil || l3.known != l.known {
		t.Errorf("CRLF: %v", err)
	}
	for line, want := range map[string]string{
		"": "the VM's host key is not known",
		"vm-seed-host-key " + key + "\nother " + key: "one line",
		"vm-seed-host-key " + key + "\r\r\n":         "one line",
		"@cert-authority * " + key:                   "not a @cert-authority line",
		"@revoked vm " + key:                         "not a @revoked line",
		"* " + key:                                   "not one host name",
		"a,b " + key:                                 "not one host name",
		"|1|c2FsdA==|aGFzaA== " + key:                "not one host name",
		"[vm]:2222 " + key:                           "not one host name",
		"vm ssh-ed25519 not-base64":                  "not a known_hosts line",
		"# a comment":                                "not a known_hosts line",
	} {
		if _, err := in.link(VMReach{Host: "notes-1", KnownHostsLine: line}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", line, err, want)
		}
	}
}

// A refusal whose Docker fix names the installer's --dir or its kept installer has none on the VM:
// the daemon answers it refused, without a fix, and the client exits 3 on it, its Result's refused
// naming no fix. Neither the reason nor the answer names --dir.
func TestTheDaemonAnswersARefusalWithoutAFix(t *testing.T) {
	t.Parallel()
	// A rollback the dry run refuses as another project's install, or one another installer keeps;
	// one the daemon refuses as the install runs another release than the OS's.
	for key, want := range map[string]string{"STOWAGE_NAME": `holds an install of "other", not "notes"`, "STOWAGE_SHORT_NAME": "kept by other-stow, not notes-stow",
		"STOWAGE_PROJECT_VERSION": "the install runs other (revision 1), not 2.0.0 (revision 1), which this OS carries"} {
		e, d, _ := upgradedVM(t)
		env := e.readEnv()
		env.Set(key, "other")
		if err := env.WriteFile(filepath.Join(e.dir, envName)); err != nil {
			t.Fatal(err)
		}
		var got errOf
		if code := call(t, d.Handler(), "GET", "/v1/rollback", nil, &got); code != 409 || !strings.Contains(got.Error, want) || !got.Refused || got.Fix != "" ||
			strings.Contains(got.Error, "--dir") || strings.Contains(got.Error, "afresh") {
			t.Errorf("%s: %d %+v", key, code, got)
		}
		stdout, _, err := ctlSplit(e, servedHandler(t, d.Handler()), "rollback", "--yes", "--json")
		r := result(t, stdout)
		if !isRefused(err) || refusedFix(err) != "" || r.Result != ResultNothing || r.Refused == nil || r.Refused.Fix != "" || !strings.Contains(r.Refused.Reason, want) ||
			strings.Contains(stdout, `"fix"`) {
			t.Errorf("%s client: %v\n%s", key, err, stdout)
		}
	}
}

// The rollback's dry run's refusals whose fix holds on the VM keep it: another run under way, the
// volumes half restored. The client exits 3 on them, its Result naming the fix.
func TestTheDaemonKeepsTheRollbacksVMFix(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		set func(t *testing.T, e *env) func()
		fix string
	}{
		"locked": {func(t *testing.T, e *env) func() {
			unlock, err := lockFile(filepath.Join(e.dir, lifecycleLock))
			if err != nil {
				t.Fatal(err)
			}
			return unlock
		}, "wait for the run under way to finish, then run again"},
		"half restored": {func(t *testing.T, e *env) func() {
			if err := os.WriteFile(filepath.Join(e.dir, volumesSplitFile), []byte("x\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return func() {}
		}, "finish the restore (run it again, with --unrecorded if it had it), then run again"},
	} {
		e, d, _ := upgradedVM(t)
		defer c.set(t, e)()
		var got errOf
		if code := call(t, d.Handler(), "GET", "/v1/rollback", nil, &got); code != 409 || got.Fix != c.fix {
			t.Errorf("%s: %d %+v", name, code, got)
		}
		stdout, _, err := ctlSplit(e, servedHandler(t, d.Handler()), "rollback", "--yes", "--json")
		var res Result
		strictJSON(t, stdout, &res)
		if !isRefused(err) || res.Result != ResultNothing || res.Refused == nil || res.Refused.Fix != c.fix {
			t.Errorf("%s client: %v %+v", name, err, res)
		}
	}
}

// An upgrade whose install runs a release its kept installer does not carry, or that keeps none,
// is refused without a fix, whatever the order of that release and the OS's: no step of the VM's
// verbs is sure to put that installer back (an upgrade --version V would find V's latest revision,
// not the one the install runs). Nothing names the Docker installer's --dir, nor a way out.
func TestTheDaemonRefusesAKeptInstallerOfAnotherRelease(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		version, revision string
		gone              bool
		want              string
	}{
		"a later release":                       {"2.0.0", "1", false, "is not the installer of notes 2.0.0 (revision 1), which the install runs"},
		"an earlier release":                    {"0.9.0", "1", false, "is not the installer of notes 0.9.0 (revision 1), which the install runs"},
		"a later revision of the OS's version":  {"1.0.0", "2", false, "is not the installer of notes 1.0.0 (revision 2), which the install runs"},
		"a later release, its installer absent": {"2.0.0", "1", true, "is not the installer of notes 2.0.0 (revision 1), which the install runs"},
	} {
		p := vmPublished(t, spec.Provider{Name: "none"}, nil)
		env := p.env.readEnv()
		env.Set("STOWAGE_PROJECT_VERSION", c.version)
		env.Set("STOWAGE_REVISION", c.revision)
		if err := env.WriteFile(filepath.Join(p.env.dir, envName)); err != nil {
			t.Fatal(err)
		}
		if c.gone {
			if err := os.Remove(filepath.Join(p.env.dir, "notes-stow")); err != nil {
				t.Fatal(err)
			}
		}
		p.releaseOf("2.1.0", func(*spec.Spec) {})
		host := &fakeHost{}
		d := daemon(p.env, host)
		var got errOf
		code := call(t, d.Handler(), "POST", "/v1/upgrade", UpgradeRequest{Channel: "stable"}, &got)
		if code != 409 || !strings.Contains(got.Error, c.want) || !got.Refused || got.Fix != "" ||
			strings.Contains(got.Error, "--dir") || strings.Contains(got.Error, "re-run") || strings.Contains(got.Error, "--version") {
			t.Errorf("%s: %d %+v", name, code, got)
		}
		if len(host.calls()) > 0 {
			t.Errorf("%s: ran %v", name, host.calls())
		}
		// The client: exit 3, its Result naming no fix.
		stdout, _, err := ctlSplit(p.env, servedHandler(t, d.Handler()), "upgrade", "--yes", "--channel", "stable", "--json")
		if r := result(t, stdout); !isRefused(err) || r.Refused == nil || r.Refused.Fix != "" || !strings.Contains(r.Refused.Reason, c.want) {
			t.Errorf("%s client: %v\n%s", name, err, stdout)
		}
	}
}

// status reads the installer the install keeps once per release and file, whether the read gave a
// spec or failed: a request after it reads nothing (a file changed in place but alike in size and
// time is not read again), a file changed is read again, and a read that failed is logged once,
// then read again only once the file changes.
func TestVMStatusReadsTheKeptInstallerOnce(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	if err := e.install(vm); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	dropInputsRecord(t, e)                             // the kept installer's spec alone tells the inputs
	e.r, e.self = bundledInstaller(t, "2.0.0", 1, nil) // the OS carries another release
	var log bytes.Buffer
	d := daemon(e, &fakeHost{})
	d.O.Log = &log
	h := d.Handler()
	inputs := func() []string {
		t.Helper()
		var st Status
		if code := call(t, h, "GET", "/v1/status", nil, &st); code != 200 {
			t.Fatalf("%d", code)
		}
		if st.Inputs == nil {
			return nil
		}
		return *st.Inputs
	}
	if got := inputs(); !slices.Equal(got, []string{"ADMIN_EMAIL"}) {
		t.Fatalf("%v", got)
	}
	kept := filepath.Join(e.dir, "notes-stow")
	fi, err := os.Stat(kept)
	if err != nil {
		t.Fatal(err)
	}
	orig, err := os.ReadFile(kept)
	if err != nil {
		t.Fatal(err)
	}
	if err := testutil.WriteExecutable(kept, bytes.Repeat([]byte("x"), int(fi.Size()))); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(kept, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if got := inputs(); !slices.Equal(got, []string{"ADMIN_EMAIL"}) || log.Len() != 0 {
		t.Errorf("read again: %v\n%s", got, log.String())
	}
	// Changed: read again, its error logged in the daemon's log once — the failure is kept under
	// the file's key — and the installer put back (another time) reads again.
	later := fi.ModTime().Add(time.Second)
	if err := os.Chtimes(kept, later, later); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if got := inputs(); got != nil {
			t.Errorf("%v", got)
		}
	}
	if n := strings.Count(log.String(), "the installer the install keeps"); n != 1 {
		t.Errorf("logged %d times:\n%s", n, log.String())
	}
	if err := testutil.WriteExecutable(kept, orig); err != nil {
		t.Fatal(err)
	}
	later = later.Add(time.Second)
	if err := os.Chtimes(kept, later, later); err != nil {
		t.Fatal(err)
	}
	if got := inputs(); !slices.Equal(got, []string{"ADMIN_EMAIL"}) {
		t.Errorf("put back: %v", got)
	}
	// An absent installer tells no inputs, and logs nothing.
	log.Reset()
	if err := os.Remove(kept); err != nil {
		t.Fatal(err)
	}
	if got := inputs(); got != nil || log.Len() != 0 {
		t.Errorf("absent: %v\n%s", got, log.String())
	}
}

// Each refusal whose Docker fix names the installer's --dir, the kept installer or an upgrade's
// flags is a refusal on the VM too (exit 3, a Result), its fix one that holds there or none, and
// neither its fix nor its reason names --dir; on Docker the same rule keeps its own fix.
func TestVMRefusalsCarryAFixThatHoldsOnTheVM(t *testing.T) {
	t.Parallel()
	// vmInstalled is a VM install of version; onVM runs on it as the VM's installer of then (none:
	// of version), dockerAlike as a Docker install's would.
	vmInstalled := func(t *testing.T, version string) *env {
		t.Helper()
		e := vmEnv(t, version)
		if err := e.install(vm); err != nil {
			t.Fatalf("%v\n%s", err, e.log)
		}
		return e
	}
	setEnv := func(t *testing.T, e *env, key, value string) {
		t.Helper()
		f := e.readEnv()
		f.Set(key, value)
		if err := f.WriteFile(filepath.Join(e.dir, envName)); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	for name, c := range map[string]struct {
		run    func(t *testing.T, mod func(*Options)) error
		want   string // in the reason
		vmFix  string
		docker string // in the Docker fix: what makes it Docker's
	}{
		"a re-run by an earlier installer": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "2.0.0")
			e.r, e.self = bundledInstaller(t, "1.0.0", 1, nil)
			return e.install(mod)
		}, "runs notes 2.0.0 (revision 1), and this OS's installer carries 1.0.0 (revision 1)", "", "--dir"},
		"a re-run by a later installer": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "1.0.0")
			e.r, e.self = bundledInstaller(t, "2.0.0", 1, nil)
			return e.install(mod)
		}, "runs notes 1.0.0 (revision 1), and this OS's installer carries 2.0.0 (revision 1)", "", "upgrade --dir"},
		"another project's install": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "1.0.0")
			setEnv(t, e, "STOWAGE_NAME", "other")
			return e.install(mod)
		}, `holds an install of "other", not "notes"`, "", "--dir"},
		"an install another installer keeps": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "1.0.0")
			setEnv(t, e, "STOWAGE_SHORT_NAME", "other")
			return e.install(mod)
		}, "kept by other-stow, not notes-stow", "", "--dir"},
		"a rollback by another release's installer": {func(t *testing.T, mod func(*Options)) error {
			e, _, _ := upgradedVM(t)
			e.r, e.self = bundledInstaller(t, "1.0.0", 1, nil)
			return e.installer(mod).Rollback(ctx)
		}, "runs notes 2.0.0 (revision 1), and this installer carries 1.0.0 (revision 1)", "", "instead of this installer"},
		"an upgrade by an earlier installer": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "2.0.0")
			e.r, e.self = bundledInstaller(t, "1.0.0", 1, nil)
			return e.installer(mod).Upgrade(ctx)
		}, "runs notes 2.0.0 (revision 1), after this installer's 1.0.0 (revision 1)", "", "or a later release's installer"},
		"a directory holding a compose file": {func(t *testing.T, mod func(*Options)) error {
			e := vmEnv(t, "1.0.0")
			if err := os.MkdirAll(e.dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(e.dir, "compose.yaml"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			return e.install(mod)
		}, "already holds a compose.yaml and no install of notes", "", "--dir"},
		"a directory holding a tls/": {func(t *testing.T, mod func(*Options)) error {
			cert, key := writeCert(t, time.Now().Add(24*time.Hour), "*.example.com")
			e := vmEnv(t, "1.0.0")
			if err := os.MkdirAll(filepath.Join(e.dir, TLSDir), 0o755); err != nil {
				t.Fatal(err)
			}
			return e.install(func(o *Options) { mod(o); tlsDomains(o); o.Cert, o.Key = cert, key })
		}, "already holds a tls/", "move tls/ away", "--dir"},
		"no install": {func(t *testing.T, mod func(*Options)) error {
			return vmEnv(t, "1.0.0").installer(mod).Rollback(ctx)
		}, "notes is not installed yet: `sudo notes-stow install` installs it", "sudo notes-stow install", "--dir"},
		"an upgrade crossing from another release than the one confirmed": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "1.0.0")
			e.r, e.self = bundledInstaller(t, "2.0.0", 1, nil)
			in := e.installer(mod)
			in.crossing = &crossing{version: "0.9.0", revision: "1"}
			return in.Upgrade(ctx)
		}, "not 0.9.0 (revision 1), which was confirmed: nothing was wiped", "", "reset-db --new-baseline --dir"},
		"a TLS mode the release does not offer": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "1.0.0")
			in := e.installer(mod)
			return in.sameFront(e.readEnv(), "nowhere")
		}, "does not offer the TLS mode this install uses (nowhere)", "sudo notes-stow install --tls MODE moves the install to a mode it offers, then upgrade", "--dir"},
		"a route's domain recorded empty": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "1.0.0")
			f := e.readEnv()
			f.Set("APP_DOMAIN", "")
			return e.installer(mod).sameFront(f, "acme")
		}, "takes the domain of app from APP_DOMAIN", "sudo notes-stow install --set APP_DOMAIN=<domain>, then upgrade", "--dir"},
		"an added route's port taken, on an upgrade given nothing": {func(t *testing.T, mod func(*Options)) error {
			e := vmInstalled(t, "1.0.0")
			in := e.installer(mod)
			in.givenNothing = in.O.Preloaded
			in.R.Spec.Front.LoopbackPorts["docs"] = 8080
			in.R.Spec.Front.Routes = append(in.R.Spec.Front.Routes, spec.Route{Name: "docs", Upstream: "web:8080"})
			_, err := in.upgradePorts(e.readEnv(), Loopback)
			return err
		}, "adds the route docs on port 8080, which app has", "", "--ports docs=PORT"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			err := c.run(t, vm)
			r, ok := Refusal(err)
			if !ok || !strings.Contains(r.Reason, c.want) || r.Fix != c.vmFix || strings.Contains(r.Reason+r.Fix, "--dir") {
				t.Fatalf("on the VM: %#v", err)
			}
			var out bytes.Buffer
			if perr := printMachineResult(&out, err, false, func(bool) *Version { return nil }); perr != err {
				t.Fatalf("%v", perr)
			}
			var res Result
			strictJSON(t, out.String(), &res)
			if res.Result != ResultNothing || res.Refused == nil || res.Refused.Fix != c.vmFix || (c.vmFix == "") != !strings.Contains(out.String(), `"fix"`) {
				t.Errorf("the Result: %s", out.String())
			}
			// The same rule on Docker: its own fix.
			docker := func(o *Options) { o.Preloaded = false }
			if r, ok := Refusal(c.run(t, docker)); !ok || !strings.Contains(r.Fix, c.docker) {
				t.Errorf("on Docker: %#v", r)
			}
		})
	}
}

// The dry runs' text, on the log under --json: rollback's prints the install's checks; upgrade's
// says which boot runs the new system, --no-reboot's the next.
func TestVMDryRunText(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/updates", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, Update{Channel: "stable", Current: Version{"1.0.0", 1}, Target: Version{"2.0.0", 1}, Available: true})
	})
	mux.HandleFunc("POST /v1/upgrade", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, UpgradePlan{To: Version{"2.0.0", 1}, Slot: "passive", Does: "upgrades the install", Backup: true})
	})
	mux.HandleFunc("POST /v1/rollback", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, RollbackPlan{From: Version{"2.0.0", 1}, To: Version{"1.0.0", 1}, Checks: []string{"the database is at 6", "a run would go back"}})
	})
	mux.HandleFunc("GET /v1/status", func(w http.ResponseWriter, _ *http.Request) {
		reply(w, 200, Status{Name: "notes", Installed: &Version{"2.0.0", 1}, Job: "idle"})
	})
	sock := servedHandler(t, mux)
	for _, c := range []struct {
		args      []string
		want, not string
	}{
		{[]string{"upgrade", "--dry-run"}, "an upgrade takes a backup first, then notes 2.0.0 (revision 1) written to the passive slot, and the boot into it (the reboot the upgrade schedules) upgrades the install", "no reboot scheduled"},
		{[]string{"upgrade", "--dry-run", "--no-reboot"}, "and the next boot (no reboot scheduled) upgrades the install", "the reboot the upgrade schedules"},
		{[]string{"rollback", "--dry-run"}, "the database is at 6\na run would go back\ndry run: every check passed; going back reboots into notes 1.0.0 (revision 1)", "\x00"},
	} {
		out, log, err := ctlSplit(e, sock, append(c.args, "--json")...)
		if err != nil || !strings.Contains(log, c.want) || strings.Contains(log, c.not) || result(t, out).Result != ResultNothing {
			t.Errorf("%v: %v\n%s\n%s", c.args, err, log, out)
		}
	}
}

// --ssh-key names a public key file and ssh logs in with the private key beside it: a path that is
// not a .pub, or one with neither file, is refused rather than leaving ssh to its default keys;
// a .pub beside its private key, or alone (an agent holds the private key), gives ssh that key.
func TestALinksKeyIsAPublicKeyFileThisMachineHolds(t *testing.T) {
	t.Parallel()
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEAIlrmYko7n75rw1in9PSsqvQQwoVBxv2WjCA2q6yuS"
	state, dir := t.TempDir(), t.TempDir()
	in := &Installer{R: kitRelease(), O: Options{Log: io.Discard, SSH: &kitSSH{}, Getenv: func(k string) string {
		if k == "XDG_STATE_HOME" {
			return state
		}
		return ""
	}}}
	priv, lone := filepath.Join(dir, "id"), filepath.Join(dir, "agent")
	for _, f := range []string{priv, priv + ".pub", lone + ".pub"} {
		if err := os.WriteFile(f, []byte("k"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reach := func(k string) VMReach {
		return VMReach{Host: "notes-1", User: "ops", Address: "192.0.2.10", SSHKey: k, KnownHostsLine: "notes-1 " + key}
	}
	for k, want := range map[string]string{priv + ".pub": priv, lone + ".pub": lone + ".pub"} {
		l, err := in.link(reach(k))
		if err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if args := l.args("true"); !slices.Contains(args, want) || !slices.Contains(args, "IdentitiesOnly=yes") {
			t.Errorf("%s: %q, want -i %s", k, args, want)
		}
	}
	for k, want := range map[string]string{
		priv:                           "not a public key file (.pub)",
		filepath.Join(dir, "none.pub"): "neither it nor " + filepath.Join(dir, "none") + " exists",
		filepath.Join(dir, "a%h.pub"):  `ssh reads '%' in a key's path`,
	} {
		_, err := in.link(reach(k))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", k, err, want)
		}
		if _, ok := Refusal(err); !ok {
			t.Errorf("%s: %v is no refusal", k, err)
		}
	}
	// The fix names the .pub beside a private key only when it is there: followed, it works.
	pem := filepath.Join(dir, "ops.pem")
	if err := os.WriteFile(pem, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{priv: "give --ssh-key " + priv + ".pub", pem: "give --ssh-key " + pem + ".pub", filepath.Join(dir, "gone"): "of a key this machine holds"} {
		_, err := in.link(reach(k))
		if r, _ := Refusal(err); !strings.Contains(r.Fix, want) {
			t.Errorf("%s: fix %q, want %q", k, r.Fix, want)
		}
	}
	// Followed, the fix for a private key with no .pub beside it is a link.
	if l, err := in.link(reach(pem + ".pub")); err != nil || !slices.Contains(l.args("true"), pem) {
		t.Errorf("%s.pub: %v", pem, err)
	}
}
