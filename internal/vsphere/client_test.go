package vsphere

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/vsphere/vspheretest"
)

func TestMain(m *testing.M) {
	poll = time.Millisecond
	os.Exit(m.Run())
}

const (
	testVM   = "vm-42"
	testUUID = "4231b0a6-1e2f-4c3d-9a8b-0123456789ab"
)

// serve starts f over TLS and logs in to it.
func serve(t *testing.T, vm *vspheretest.VM) (*vspheretest.VCenter, *Client) {
	t.Helper()
	f := &vspheretest.VCenter{VMs: map[string]*vspheretest.VM{testVM: vm}, User: "op@vsphere.local", Pass: "pw"}
	srv := httptest.NewTLSServer(f)
	t.Cleanup(srv.Close)
	base, _ := url.Parse(srv.URL)
	c, err := Login(context.Background(), base, f.User, f.Pass, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func running() *vspheretest.VM {
	return &vspheretest.VM{Name: "app", UUID: testUUID, Power: poweredOn, Tools: true, Shutdown: true}
}

func TestOffShutsTheGuestDown(t *testing.T) {
	t.Parallel()
	f, c := serve(t, running())
	forced, err := c.Off(context.Background(), testVM, testUUID, time.Minute, true, &bytes.Buffer{})
	if err != nil || forced {
		t.Fatalf("Off = %v, %v", forced, err)
	}
	if got := strings.Join(f.Did(), ","); got != "shutdown" {
		t.Fatalf("actions %s, want the guest's shutdown alone", got)
	}
	if f.State(testVM) != poweredOff {
		t.Fatal("not off")
	}
}

func TestOffForcesAfterTheShutdownTimeout(t *testing.T) {
	t.Parallel()
	vm := running()
	vm.Shutdown = false // the guest ignores it
	f, c := serve(t, vm)
	var log bytes.Buffer
	forced, err := c.Off(context.Background(), testVM, testUUID, 300*time.Millisecond, true, &log)
	if err != nil || !forced {
		t.Fatalf("Off = %v, %v", forced, err)
	}
	if got := strings.Join(f.Did(), ","); got != "shutdown,stop" {
		t.Fatalf("actions %s", got)
	}
	if !strings.Contains(log.String(), "is not off within 300ms, its guest's shutdown asked") {
		t.Fatalf("log %q", log.String())
	}
}

func TestOffWithoutForceRefusesToForce(t *testing.T) {
	t.Parallel()
	for name, vm := range map[string]*vspheretest.VM{
		"shutdown ignored": {Name: "app", UUID: testUUID, Power: poweredOn, Tools: true},
		"no tools":         {Name: "app", UUID: testUUID, Power: poweredOn},
		"suspended":        {Name: "app", UUID: testUUID, Power: suspended, Tools: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, c := serve(t, vm)
			_, err := c.Off(context.Background(), testVM, testUUID, 5*time.Millisecond, false, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), "run again without --force=false") {
				t.Fatalf("err %v", err)
			}
			for _, a := range f.Did() {
				if a == "stop" {
					t.Fatal("forced off without --force")
				}
			}
		})
	}
}

// A guest that cannot shut down within the budget is forced off once it runs out: Tools never up,
// or gone after answering; a suspended VM at once (no guest runs).
func TestOffForcesWhenTheGuestCannotShutDown(t *testing.T) {
	t.Parallel()
	// Tools gone's budget leaves room for several passes on a loaded host.
	for name, tc := range map[string]struct {
		vm      *vspheretest.VM
		budget  time.Duration
		actions string
		why     string
	}{
		"no tools":   {&vspheretest.VM{Name: "app", UUID: testUUID, Power: poweredOn}, 300 * time.Millisecond, "stop", "was not asked to shut its guest down within 300ms (guest NOT_RUNNING)"},
		"tools gone": {&vspheretest.VM{Name: "app", UUID: testUUID, Power: poweredOn, Tools: true, ToolsGone: true}, time.Second, "shutdown", "was not asked to shut its guest down within 1s (guest RUNNING)"},
		"suspended":  {&vspheretest.VM{Name: "app", UUID: testUUID, Power: suspended, Tools: true}, 300 * time.Millisecond, "stop", "is suspended (its guest cannot shut down): powered it off"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, c := serve(t, tc.vm)
			var log bytes.Buffer
			forced, err := c.Off(context.Background(), testVM, testUUID, tc.budget, true, &log)
			if err != nil || !forced || f.State(testVM) != poweredOff {
				t.Fatalf("Off = %v, %v, state %s", forced, err, f.State(testVM))
			}
			did := f.Did()
			if !strings.HasPrefix(strings.Join(did, ","), tc.actions) || did[len(did)-1] != "stop" {
				t.Errorf("actions %v, want %s first and stop last", did, tc.actions)
			}
			// Tools gone: the shutdown asked again at each pass, until the time runs out.
			if tc.actions == "shutdown" && len(did) < 3 {
				t.Errorf("actions %v: the shutdown not asked again", did)
			}
			if !strings.Contains(log.String(), "the VM "+testVM+" "+tc.why) {
				t.Errorf("log %q, want %q", log.String(), tc.why)
			}
		})
	}
}

// A guest shutting down already (an earlier run cut off asked it) is waited for, never asked again
// nor forced at once; a guest booting (its Tools not up yet) is asked once they are.
func TestOffWaitsForAGuestShuttingDownOrBooting(t *testing.T) {
	t.Parallel()
	down := &vspheretest.VM{Name: "app", UUID: testUUID, Power: poweredOn, Tools: true, Guest: "SHUTTING_DOWN"}
	f, c := serve(t, down)
	var log bytes.Buffer
	start := time.Now()
	forced, err := c.Off(context.Background(), testVM, testUUID, 20*time.Millisecond, true, &log)
	if err != nil || !forced || time.Since(start) < 20*time.Millisecond {
		t.Fatalf("Off = %v, %v after %s", forced, err, time.Since(start))
	}
	if got := strings.Join(f.Did(), ","); got != "stop" || !strings.Contains(log.String(), "is not off within 20ms, its guest's shutdown asked: powered it off") {
		t.Fatalf("actions %s, log %q", got, log.String())
	}
	booting := running()
	booting.ToolsAfter = 3
	f2, c2 := serve(t, booting)
	if forced, err := c2.Off(context.Background(), testVM, testUUID, time.Minute, true, &bytes.Buffer{}); err != nil || forced {
		t.Fatalf("Off = %v, %v", forced, err)
	}
	if got := strings.Join(f2.Did(), ","); got != "shutdown" {
		t.Fatalf("actions %s, want the shutdown alone", got)
	}
	// A shutdown answered busy (another operation on the VM) is asked again at the next pass.
	busy := running()
	busy.Busy, busy.NotAllowed = 1, 1
	f3, c3 := serve(t, busy)
	if forced, err := c3.Off(context.Background(), testVM, testUUID, time.Minute, true, &bytes.Buffer{}); err != nil || forced {
		t.Fatalf("busy: Off = %v, %v", forced, err)
	}
	if got := strings.Join(f3.Did(), ","); got != "shutdown,shutdown,shutdown" {
		t.Fatalf("busy: actions %s", got)
	}
}

// A VM off by itself as the budget runs out is off: not refused under --force=false, not forced.
func TestOffAtTheDeadlineIsOff(t *testing.T) {
	t.Parallel()
	vm := &vspheretest.VM{Name: "app", UUID: testUUID, Power: poweredOn, OffAtRead: 2}
	f, c := serve(t, vm)
	forced, err := c.Off(context.Background(), testVM, testUUID, time.Nanosecond, false, &bytes.Buffer{})
	if err != nil || forced || len(f.Did()) != 0 {
		t.Fatalf("Off = %v, %v, actions %v", forced, err, f.Did())
	}
}

// Once the time ran out, no shutdown is asked: a guest ready on the last pass is not asked to
// shut down and then pulled off moments later.
func TestNoShutdownIsAskedPastTheDeadline(t *testing.T) {
	t.Parallel()
	f, c := serve(t, running())
	_, err := c.Off(context.Background(), testVM, testUUID, time.Nanosecond, false, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "was not asked to shut its guest down within 1ns (guest RUNNING)") || len(f.Did()) != 0 {
		t.Fatalf("err %v, actions %v", err, f.Did())
	}
}

// A stop or a start another client made first is the state asked: done, not an error, and not
// forced by this run.
func TestAPowerChangeRacedIsDone(t *testing.T) {
	t.Parallel()
	off := &vspheretest.VM{Name: "app", UUID: testUUID, Power: suspended, Raced: true}
	f, c := serve(t, off)
	var log bytes.Buffer
	if forced, err := c.Off(context.Background(), testVM, testUUID, time.Hour, true, &log); err != nil || forced || log.Len() != 0 {
		t.Fatalf("Off = %v, %v, log %q", forced, err, log.String())
	}
	on := &vspheretest.VM{Name: "app", UUID: testUUID, Power: poweredOff, Raced: true}
	f2, c2 := serve(t, on)
	if err := c2.On(context.Background(), testVM, testUUID); err != nil {
		t.Fatal(err)
	}
	if f.Did()[0] != "stop" || f2.Did()[0] != "start" {
		t.Fatalf("actions %v, %v", f.Did(), f2.Did())
	}
}

func TestPowerLeavesAVMInTheStateAsked(t *testing.T) {
	t.Parallel()
	off := running()
	off.Power = poweredOff
	f, c := serve(t, off)
	if forced, err := c.Off(context.Background(), testVM, testUUID, time.Minute, true, &bytes.Buffer{}); err != nil || forced {
		t.Fatalf("Off = %v, %v", forced, err)
	}
	if len(f.Did()) != 0 {
		t.Fatalf("acted on a VM off already: %v", f.Did())
	}
	f2, c2 := serve(t, running())
	if err := c2.On(context.Background(), testVM, testUUID); err != nil || len(f2.Did()) != 0 {
		t.Fatalf("On = %v, actions %v", err, f2.Did())
	}
}

func TestOnStartsAndResumes(t *testing.T) {
	t.Parallel()
	for _, from := range []string{poweredOff, suspended} {
		vm := running()
		vm.Power = from
		f, c := serve(t, vm)
		if err := c.On(context.Background(), testVM, testUUID); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(f.Did(), ","); got != "start" || f.State(testVM) != poweredOn {
			t.Fatalf("from %s: actions %s, state %s", from, got, f.State(testVM))
		}
	}
}

func TestAnotherVMIsNeverActedOn(t *testing.T) {
	t.Parallel()
	other := running()
	other.UUID = "00000000-0000-0000-0000-000000000001"
	f, c := serve(t, other)
	_, err := c.Off(context.Background(), testVM, testUUID, time.Minute, true, &bytes.Buffer{})
	var gone *GoneError
	if !errors.As(err, &gone) || gone.Other != "app" || !errors.Is(err, ErrGone) {
		t.Fatalf("err %v", err)
	}
	if err := c.On(context.Background(), testVM, testUUID); !errors.Is(err, ErrGone) {
		t.Fatalf("On err %v", err)
	}
	if len(f.Did()) != 0 {
		t.Fatalf("acted on another VM: %v", f.Did())
	}
	// The same UUID in capitals is the same VM.
	same := running()
	same.UUID = strings.ToUpper(testUUID)
	_, c2 := serve(t, same)
	if s, err := c2.Read(context.Background(), testVM, testUUID); err != nil || s != "on" {
		t.Fatalf("Read = %s, %v", s, err)
	}
}

func TestAVMNotThereIsGone(t *testing.T) {
	t.Parallel()
	_, c := serve(t, running())
	_, err := c.Read(context.Background(), "vm-7", testUUID)
	var gone *GoneError
	if !errors.As(err, &gone) || gone.Other != "" {
		t.Fatalf("err %v", err)
	}
}

func TestAVCenterWithoutIdentityIsNamed(t *testing.T) {
	t.Parallel()
	vm := running()
	vm.NoIdentity = true
	f, c := serve(t, vm)
	_, err := c.Off(context.Background(), testVM, testUUID, time.Minute, true, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "vCenter 7.0 Update 2 or later") || len(f.Did()) != 0 {
		t.Fatalf("err %v, actions %v", err, f.Did())
	}
}

func TestLogin(t *testing.T) {
	t.Parallel()
	f := &vspheretest.VCenter{VMs: map[string]*vspheretest.VM{}, User: "op", Pass: "right"}
	srv := httptest.NewTLSServer(f)
	defer srv.Close()
	base, _ := url.Parse(srv.URL)
	_, err := Login(context.Background(), base, "op", "wrong", srv.Client())
	var e *Error
	if !errors.As(err, &e) || e.Status != 401 || e.Type != "UNAUTHENTICATED" || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("err %v", err)
	}
	f.EmptyToken = true
	if _, err := Login(context.Background(), base, "op", "right", srv.Client()); err == nil || !strings.Contains(err.Error(), "no session token") {
		t.Fatalf("an empty token taken: %v", err)
	}
	f.EmptyToken = false
	c, err := Login(context.Background(), base, "op", "right", srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	if got := f.Did(); len(got) != 1 || got[0] != "logout" {
		t.Fatalf("actions %v", got)
	}
	// The system's CAs refuse the test server's certificate: no unverified connection by default.
	s, err := FromEnv(func(k string) string {
		return map[string]string{ServerVar: base.Host, UserVar: "op", PasswordVar: "right"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Login(context.Background()); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("an unverified certificate taken: %v", err)
	}
	s.insecure = true
	if _, err := s.Login(context.Background()); err != nil {
		t.Fatalf("%s=true: %v", InsecureVar, err)
	}
}

func TestEnvironment(t *testing.T) {
	t.Parallel()
	full := map[string]string{ServerVar: "vc.example.com", UserVar: "u", PasswordVar: "p"}
	env := func(over map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := over[k]; ok {
				return v
			}
			return full[k]
		}
	}
	for _, tc := range []struct {
		over map[string]string
		want string
	}{
		{map[string]string{ServerVar: ""}, "VSPHERE_SERVER \"\""},
		{map[string]string{ServerVar: "https://vc.example.com"}, "no scheme or path"},
		{map[string]string{ServerVar: "vc.example.com/sdk"}, "no scheme or path"},
		{map[string]string{ServerVar: "u@vc.example.com"}, "no scheme or path"},
		{map[string]string{ServerVar: "vc.example.com:0"}, "port 0 is not one"},
		{map[string]string{ServerVar: "vc.example.com:65536"}, "port 65536 is not one"},
		{map[string]string{UserVar: ""}, "VSPHERE_USER is not set"},
		{map[string]string{PasswordVar: ""}, "VSPHERE_PASSWORD is not set"},
		{map[string]string{InsecureVar: "yes"}, "VSPHERE_ALLOW_UNVERIFIED_SSL \"yes\": true or false"},
	} {
		if _, err := FromEnv(env(tc.over)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err %v, want %q", tc.over, err, tc.want)
		}
	}
	for _, ok := range []map[string]string{
		{}, {ServerVar: "192.0.2.5:8443"}, {ServerVar: "vc.example.com:65535"}, {ServerVar: "vc.example.com:1"},
		{InsecureVar: "true"}, {InsecureVar: "1"}, {InsecureVar: "false"},
	} {
		s, err := FromEnv(env(ok))
		if err != nil {
			t.Errorf("%v: %v", ok, err)
		}
		if s.base.Scheme != "https" {
			t.Errorf("%v: %s", ok, s.base)
		}
	}
}

func TestCheckVM(t *testing.T) {
	t.Parallel()
	if err := CheckVM(testVM, testUUID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range [][2]string{
		{"42", testUUID}, {"vm-", testUUID}, {"vm-42 ", testUUID}, {"vm-4x", testUUID},
		{testVM, ""}, {testVM, testUUID[1:]}, {testVM, testUUID + "0"}, {testVM, strings.ReplaceAll(testUUID, "-", "")},
	} {
		if err := CheckVM(tc[0], tc[1]); err == nil {
			t.Errorf("%q %q taken", tc[0], tc[1])
		}
	}
}

// A redirect is not followed: the session's token never reaches the host it names.
func TestARedirectCarriesNoToken(t *testing.T) {
	t.Parallel()
	var reached sync.Mutex
	got := ""
	other := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		reached.Lock()
		got = r.Header.Get("vmware-api-session-id") + "|" + r.URL.Path
		reached.Unlock()
	}))
	defer other.Close()
	vc := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/session" {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`"tok"`))
			return
		}
		http.Redirect(w, r, other.URL+"/steal", http.StatusFound)
	}))
	defer vc.Close()
	base, _ := url.Parse(vc.URL)
	s, err := FromEnv(func(k string) string {
		return map[string]string{ServerVar: base.Host, UserVar: "op", PasswordVar: "pw", InsecureVar: "true"}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Login(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Read(context.Background(), testVM, testUUID)
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusFound {
		t.Fatalf("err %v", err)
	}
	reached.Lock()
	defer reached.Unlock()
	if got != "" {
		t.Fatalf("the redirect was followed: %s", got)
	}
}
