// Package vspheretest is a fake vCenter for tests: the vSphere Automation API's paths package
// vsphere calls, their answers and errors as vCenter 8.0.2's OpenAPI description gives them.
package vspheretest

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
)

// Token is the session token the fake gives at login.
const Token = "tok-1"

// VM is one VM of the fake vCenter.
type VM struct {
	Name, UUID string
	Power      string // POWERED_ON, POWERED_OFF or SUSPENDED
	Tools      bool   // VMware Tools run (guest power RUNNING, operations ready)
	Shutdown   bool   // a guest shutdown powers the VM off
	ToolsGone  bool   // the shutdown answers 503: Tools stopped meanwhile
	NoIdentity bool   // a vCenter before 7.0 Update 2
	Raced      bool   // a stop or a start finds the VM in that state already (another client's change)
	Guest      string // the guest's power state, when set (SHUTTING_DOWN: a shutdown under way)
	ToolsAfter int    // Tools answer NOT_RUNNING to this many guest reads first (a guest booting)
	Busy       int    // this many shutdowns are answered RESOURCE_BUSY first (another operation runs)
	NotAllowed int    // then this many NOT_ALLOWED_IN_CURRENT_STATE (the VM's state changing)
	OffAtRead  int    // the VM goes off by itself at this read of its power state (its guest ending)
	reads      int
}

// VCenter is a fake vCenter: it serves the vSphere Automation API's paths this package calls, as vCenter 8.0.2's
// OpenAPI description gives them, and records the actions posted.
type VCenter struct {
	mu      sync.Mutex
	VMs     map[string]*VM
	actions []string
	User    string
	Pass    string
	// EmptyToken: the login answers 201 with an empty token.
	EmptyToken bool
}

func stdErr(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error_type": typ, "messages": []map[string]string{{"id": "x", "default_message": msg}}})
}

func (f *VCenter) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/api/session" {
		switch r.Method {
		case http.MethodPost:
			u, p, ok := r.BasicAuth()
			if !ok || u != f.User || p != f.Pass {
				stdErr(w, 401, "UNAUTHENTICATED", "Authentication required.")
				return
			}
			w.WriteHeader(http.StatusCreated)
			if f.EmptyToken {
				_ = json.NewEncoder(w).Encode("")
				return
			}
			_ = json.NewEncoder(w).Encode(Token)
		case http.MethodDelete:
			f.actions = append(f.actions, "logout")
			w.WriteHeader(http.StatusNoContent)
		}
		return
	}
	if r.Header.Get("vmware-api-session-id") != Token {
		stdErr(w, 401, "UNAUTHENTICATED", "Authentication required.")
		return
	}
	rest, ok := strings.CutPrefix(r.URL.Path, "/api/vcenter/vm/")
	if !ok {
		stdErr(w, 404, "NOT_FOUND", "no such path")
		return
	}
	moid, sub, _ := strings.Cut(rest, "/")
	vm := f.VMs[moid]
	if vm == nil {
		stdErr(w, 404, "NOT_FOUND", "Virtual machine with identifier '"+moid+"' does not exist.")
		return
	}
	action := r.URL.Query().Get("action")
	ok200 := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case r.Method == http.MethodGet && sub == "":
		v := map[string]any{"power_state": vm.Power, "name": vm.Name}
		if !vm.NoIdentity {
			v["identity"] = map[string]string{"name": vm.Name, "bios_uuid": vm.UUID, "instance_uuid": "50" + vm.UUID[2:]}
		}
		ok200(v)
	case r.Method == http.MethodGet && sub == "power":
		if vm.reads++; vm.OffAtRead > 0 && vm.reads == vm.OffAtRead {
			vm.Power = "POWERED_OFF"
		}
		ok200(map[string]any{"state": vm.Power})
	case r.Method == http.MethodGet && sub == "guest/power":
		state := "NOT_RUNNING"
		switch {
		case vm.Guest != "":
			state = vm.Guest
		case vm.ToolsAfter > 0:
			vm.ToolsAfter--
		case vm.Tools && vm.Power == "POWERED_ON":
			state = "RUNNING"
		}
		ok200(map[string]any{"state": state, "operations_ready": state == "RUNNING"})
	case r.Method == http.MethodPost && sub == "power" && action == "stop":
		f.actions = append(f.actions, "stop")
		if vm.Raced {
			vm.Power = "POWERED_OFF"
		}
		if vm.Power == "POWERED_OFF" {
			stdErr(w, 400, "ALREADY_IN_DESIRED_STATE", "already off")
			return
		}
		vm.Power = "POWERED_OFF"
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && sub == "power" && action == "start":
		f.actions = append(f.actions, "start")
		if vm.Raced {
			vm.Power = "POWERED_ON"
		}
		if vm.Power == "POWERED_ON" {
			stdErr(w, 400, "ALREADY_IN_DESIRED_STATE", "already on")
			return
		}
		vm.Power = "POWERED_ON"
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodPost && sub == "guest/power" && action == "shutdown":
		f.actions = append(f.actions, "shutdown")
		if vm.Busy > 0 {
			vm.Busy--
			stdErr(w, 500, "RESOURCE_BUSY", "The virtual machine is performing another operation.")
			return
		}
		if vm.NotAllowed > 0 {
			vm.NotAllowed--
			stdErr(w, 400, "NOT_ALLOWED_IN_CURRENT_STATE", "The operation is not allowed in the current state.")
			return
		}
		if vm.ToolsGone || !vm.Tools {
			stdErr(w, 503, "SERVICE_UNAVAILABLE", "VMware Tools is not running.")
			return
		}
		if vm.Shutdown {
			vm.Power = "POWERED_OFF"
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		stdErr(w, 404, "OPERATION_NOT_FOUND", "no such operation")
	}
}

// Did is the actions posted, in order (start, stop, shutdown, logout).
func (f *VCenter) Did() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.actions...)
}

// State is moid's power state.
func (f *VCenter) State(moid string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.VMs[moid].Power
}
