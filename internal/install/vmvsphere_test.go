package install

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/vsphere/vspheretest"
)

const vsUUID = "4231b0a6-1e2f-4c3d-9a8b-0123456789ab"

// runVSphere runs `vm vsphere` args against the fake f (nil: no vCenter, an address nothing
// answers), the run's environment env over the account's.
func runVSphere(t *testing.T, f *vspheretest.VCenter, env map[string]string, args ...string) (string, error) {
	t.Helper()
	full := map[string]string{"VSPHERE_SERVER": "127.0.0.1:1", "VSPHERE_USER": "op", "VSPHERE_PASSWORD": "pw"}
	if f != nil {
		srv := httptest.NewTLSServer(f)
		t.Cleanup(srv.Close)
		u, _ := url.Parse(srv.URL)
		full["VSPHERE_SERVER"] = u.Host
		full["VSPHERE_ALLOW_UNVERIFIED_SSL"] = "true"
	}
	for k, v := range env {
		full[k] = v
	}
	c := vsphereCommand(func(k string) string { return full[k] })
	var out bytes.Buffer
	c.SetArgs(args)
	c.SetOut(&out)
	c.SetErr(&bytes.Buffer{})
	err := c.Execute()
	return out.String(), err
}

func fakeVCenter(power string) *vspheretest.VCenter {
	return &vspheretest.VCenter{User: "op", Pass: "pw", VMs: map[string]*vspheretest.VM{
		"vm-42": {Name: "app", UUID: vsUUID, Power: power, Tools: true, Shutdown: true},
	}}
}

// Every argument and the environment are checked before the vCenter is reached, each a refusal
// (exit 3) naming what to give.
func TestVSpherePowerRefusesBeforeReachingTheVCenter(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		env  map[string]string
		args []string
		want string
	}{
		{nil, []string{"power", "reboot", "--vm", "vm-42", "--uuid", vsUUID}, `power "reboot": on or off`},
		{nil, []string{"power", "off", "--uuid", vsUUID}, `--vm "": the VM's managed object id`},
		{nil, []string{"power", "off", "--vm", "vm-42"}, `--uuid "": the VM's BIOS UUID`},
		{nil, []string{"power", "off", "--vm", "vm-42", "--uuid", vsUUID, "--timeout", "0s"}, "--timeout 0s"},
		{nil, []string{"power", "off", "--vm", "vm-42", "--uuid", vsUUID, "--shutdown-timeout", "0s"}, "--shutdown-timeout 0s"},
		{map[string]string{"VSPHERE_PASSWORD": ""}, []string{"power", "--vm", "vm-42", "--uuid", vsUUID}, "VSPHERE_PASSWORD is not set"},
		{map[string]string{"VSPHERE_SERVER": "https://vc"}, []string{"power", "--vm", "vm-42", "--uuid", vsUUID}, "no scheme or path"},
		{map[string]string{"VSPHERE_ALLOW_UNVERIFIED_SSL": "maybe"}, []string{"power", "--vm", "vm-42", "--uuid", vsUUID}, "true or false"},
		{nil, []string{"power", "off", "--vm", "vm-42", "--uuid", vsUUID, "--shutdown-timeout", "9m0s1ns"}, "--timeout 10m0s is not 1m0s longer than --shutdown-timeout 9m0.000000001s"},
		{nil, []string{"power", "off", "--vm", "vm-42", "--uuid", vsUUID, "--shutdown-timeout", "2m", "--timeout", "1m"}, "--timeout 1m0s is not 1m0s longer than --shutdown-timeout 2m0s"},
		{nil, []string{"power", "off", "--vm", "vm-42", "--uuid", vsUUID, "--shutdown-timeout", "2562047h47m"}, "is not 1m0s longer than --shutdown-timeout 2562047h47m0s"},
		{nil, []string{"power", "on", "off", "--vm", "vm-42", "--uuid", vsUUID}, "accepts at most 1 arg"},
	} {
		_, err := runVSphere(t, nil, tc.env, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v %v: err %v, want %q", tc.env, tc.args, err, tc.want)
			continue
		}
		if _, ok := Refusal(err); !ok && !strings.Contains(tc.want, "accepts") {
			t.Errorf("%v: %v is not a refusal", tc.args, err)
		}
	}
	// Given everything, the run reaches the address: its failure is no refusal.
	if _, err := runVSphere(t, nil, nil, "power", "--vm", "vm-42", "--uuid", vsUUID, "--timeout", "2s"); err == nil {
		t.Fatal("no vCenter answered, and no error")
	} else if _, ok := Refusal(err); ok {
		t.Fatalf("a vCenter not reached is a refusal: %v", err)
	}
}

// A login --timeout cuts off says to run again with a longer --timeout.
func TestVSpherePowerTimedOutHintsARunAgain(t *testing.T) {
	t.Parallel()
	hang := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hang.Close()
	u, _ := url.Parse(hang.URL)
	_, err := runVSphere(t, nil, map[string]string{"VSPHERE_SERVER": u.Host, "VSPHERE_ALLOW_UNVERIFIED_SSL": "true"},
		"power", "--vm", "vm-42", "--uuid", vsUUID, "--timeout", "50ms")
	if err == nil || !strings.Contains(err.Error(), "--timeout 50ms ran out: run it again, with a longer --timeout") {
		t.Fatalf("err %v", err)
	}
}

// --json prints the machine interface's object: the state once done, whether it was forced; a VM
// its moid no longer names reads as absent, and on or off refuse it.
func TestVSpherePowerJSON(t *testing.T) {
	t.Parallel()
	read := func(out string) VSpherePower {
		t.Helper()
		var p VSpherePower
		if err := json.Unmarshal([]byte(out), &p); err != nil {
			t.Fatalf("%v: %q", err, out)
		}
		return p
	}
	f := fakeVCenter("POWERED_ON")
	start := time.Now()
	out, err := runVSphere(t, f, nil, "power", "off", "--vm", "vm-42", "--uuid", vsUUID, "--json")
	if p := read(out); err != nil || p != (VSpherePower{Format: MachineFormat, VM: "vm-42", UUID: vsUUID, PowerState: "off"}) {
		t.Fatalf("off: %+v, %v", p, err)
	}
	// A guest off at once after its shutdown is read at once, not a poll's interval (2s) later: the
	// bound is the interval, so a loaded host's slowness alone never crosses it.
	if d := time.Since(start); d >= 2*time.Second {
		t.Fatalf("off after %s", d)
	}
	out, err = runVSphere(t, f, nil, "power", "on", "--vm", "vm-42", "--uuid", vsUUID, "--json")
	if p := read(out); err != nil || p.PowerState != "on" {
		t.Fatalf("on: %+v, %v", p, err)
	}
	// A --timeout exactly a minute longer than --shutdown-timeout is taken.
	if _, err := runVSphere(t, f, nil, "power", "off", "--vm", "vm-42", "--uuid", vsUUID, "--shutdown-timeout", "9m", "--json"); err != nil {
		t.Fatalf("--shutdown-timeout 9m, --timeout 10m: %v", err)
	}
	if _, err := runVSphere(t, f, nil, "power", "on", "--vm", "vm-42", "--uuid", vsUUID); err != nil {
		t.Fatal(err)
	}
	f.VMs["vm-42"].Shutdown = false
	start = time.Now()
	out, err = runVSphere(t, f, nil, "power", "off", "--vm", "vm-42", "--uuid", vsUUID, "--shutdown-timeout", "100ms", "--json")
	if p := read(out); err != nil || p.PowerState != "off" || !p.Forced {
		t.Fatalf("forced: %+v, %v", p, err)
	}
	// The wait for the shutdown ends at --shutdown-timeout, never a poll's interval (2s) later.
	if d := time.Since(start); d < 100*time.Millisecond || d >= 2100*time.Millisecond {
		t.Fatalf("forced after %s, past its 100ms --shutdown-timeout by a poll's interval", d)
	}
	out, err = runVSphere(t, f, nil, "power", "--vm", "vm-7", "--uuid", vsUUID, "--json")
	if p := read(out); err != nil || p.PowerState != "absent" {
		t.Fatalf("absent: %+v, %v", p, err)
	}
	for _, want := range []string{"on", "off"} {
		_, err = runVSphere(t, f, nil, "power", want, "--vm", "vm-7", "--uuid", vsUUID, "--json")
		if r, ok := Refusal(err); !ok || !strings.Contains(err.Error(), "is not on the vCenter") || !strings.Contains(r.Fix, "make the VM again") {
			t.Fatalf("%s of a VM not there: %v (fix %q)", want, err, r.Fix)
		}
	}
	out, err = runVSphere(t, f, nil, "power", "--vm", "vm-42", "--uuid", vsUUID)
	if err != nil || out != "vm-42: off\n" {
		t.Fatalf("text: %q, %v", out, err)
	}
}
