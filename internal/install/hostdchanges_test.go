package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/kairos"
)

// changesOf is h's journal, the entries of what requests changed, as text.
func changesOf(t *testing.T, h *Hostd) []string {
	t.Helper()
	held, err := h.journal().read()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range held {
		if !slices.Contains([]string{evNetworkChanged, evSSHChanged, evUplinksChanged, evServiceAction, evSetChanged}, e.Kind) {
			continue
		}
		s := fmt.Sprintf("%s target=%s action=%s state=%s via=%s reason=%s", e.Kind, e.Target, e.Action, e.State, e.Via, e.Reason)
		if e.Deadline != nil {
			s += " awaits"
		}
		if e.Kind == evSetChanged || e.Changes > 1 {
			s += fmt.Sprintf(" %d:+%d-%d", e.Changes, e.Added, e.Deleted)
		}
		out = append(out, s)
	}
	return out
}

// startedAgain is h's daemon started again: what it held in memory is gone.
func startedAgain(h *Hostd) *Hostd {
	return &Hostd{R: h.R, O: h.O, Host: h.Host, Unit: h.Unit, Networkd: h.Networkd, RunNetworkd: h.RunNetworkd, Issue: h.Issue, InstallNet: h.InstallNet, SSHRules: h.SSHRules, ctx: h.ctx, afterFunc: h.afterFunc}
}

func wantChanges(t *testing.T, h *Hostd, want ...string) {
	t.Helper()
	if got := changesOf(t, h); !slices.Equal(got, want) {
		t.Errorf("journaled\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

// Each change of the network is journaled with the socket it came by: set, confirmed, reverted on
// demand or by its window's end, and reset; a request refused, none.
func TestNetworkChangesAreJournaled(t *testing.T) {
	t.Parallel()
	h := netDaemon(t, newLink(t))
	timers := manualTimers(h)
	app, op := asCaller(h, ""), h.Handler()
	static := NetRequest{NetConfig: NetConfig{Mode: "static", Address: "192.0.2.5/24", Gateway: "192.0.2.1", DNS: []string{"192.0.2.53"}}}
	const set = "network.changed target= action=set state= via=%s reason=static 192.0.2.5/24, gateway 192.0.2.1, dns 192.0.2.53 awaits"
	do := func(api http.Handler, path string, body any, code int) {
		t.Helper()
		var a NetAnswer
		if got := call(t, api, http.MethodPost, path, body, &a); got != code {
			t.Fatalf("%s: %d, want %d", path, got, code)
		}
	}
	do(app, "/v1/network", NetRequest{NetConfig: NetConfig{Mode: "static"}}, http.StatusBadRequest)
	do(app, "/v1/network/confirm", nil, http.StatusConflict)
	wantChanges(t, h)

	do(app, "/v1/network", static, http.StatusOK)
	do(app, "/v1/network/revert", nil, http.StatusOK)
	want := []string{fmt.Sprintf(set, "app"), "network.changed target= action=reverted state= via=app reason="}
	wantChanges(t, h, want...)

	do(op, "/v1/network", static, http.StatusOK)
	timers.fire(t)
	want = append(want, fmt.Sprintf(set, "operator"), "network.changed target= action=reverted state= via= reason=not confirmed in time")
	eventually(t, "the window's end journaled", func() bool { return len(changesOf(t, h)) == len(want) })
	wantChanges(t, h, want...)

	do(op, "/v1/network", static, http.StatusOK)
	do(app, "/v1/network/confirm", nil, http.StatusOK)
	do(app, "/v1/network", static, http.StatusOK) // what it is already: no change
	do(op, "/v1/network/reset", NetResetRequest{RevertSecs: intp(0)}, http.StatusOK)
	wantChanges(t, h, append(want, fmt.Sprintf(set, "operator"), "network.changed target= action=confirmed state= via=app reason=",
		"network.changed target= action=reset state= via=operator reason=")...)
}

func TestSSHChangesAreJournaled(t *testing.T) {
	t.Parallel()
	h, _ := sshDaemon(t, "")
	manualTimers(h)
	var a SSHAllow
	many := make([]string, maxSourcesText+2)
	for i := range many {
		many[i] = fmt.Sprintf("192.0.2.%d/32", i+1)
	}
	for _, c := range []struct {
		path string
		body any
	}{{"", SSHRequest{Sources: []string{"198.51.100.0/24"}}}, {"/revert", nil}, {"", SSHRequest{Sources: many}}, {"/confirm", nil}} {
		if code := call(t, h.Handler(), http.MethodPost, "/v1/ssh-allow"+c.path, c.body, freshSSH(&a)); code != http.StatusOK {
			t.Fatalf("%q: %d", c.path, code)
		}
	}
	wantChanges(t, h, "ssh.changed target= action=set state= via=operator reason=198.51.100.0/24 awaits", "ssh.changed target= action=reverted state= via=operator reason=",
		"ssh.changed target= action=set state= via=operator reason="+strings.Join(many[:maxSourcesText], ", ")+" and 2 more awaits", "ssh.changed target= action=confirmed state= via=operator reason=")
}

// How a change awaiting confirmation ended is journaled once, whatever stopped the daemon before it
// could: the boot's undo, a confirmation or a revert cut after the record settled. One the record
// still awaits did not end.
func TestAnEndCutShortIsJournaledAtTheNextStart(t *testing.T) {
	t.Parallel()
	static := NetRequest{NetConfig: NetConfig{Mode: "static", Address: "192.0.2.5/24", Gateway: "192.0.2.1"}}
	const ends = "network.changed target= action=%s state= via=%s reason=%s"
	start := func(t *testing.T) (*Hostd, *fakeLink, []string) {
		link := newLink(t)
		h := netDaemon(t, link)
		manualTimers(h)
		var a NetAnswer
		if code := call(t, h.Handler(), http.MethodPost, "/v1/network", static, &a); code != http.StatusOK {
			t.Fatal(code)
		}
		return h, link, changesOf(t, h)
	}
	// noJournal makes the journal refuse entries until the function it returns runs.
	noJournal := func(t *testing.T, h *Hostd) func() {
		file, aside := h.journal().path(), h.journal().path()+".aside"
		if err := os.Rename(file, aside); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(file, 0o700); err != nil {
			t.Fatal(err)
		}
		return func() {
			if err := errors.Join(os.Remove(file), os.Rename(aside, file)); err != nil {
				t.Fatal(err)
			}
		}
	}
	twice := func(t *testing.T, h *Hostd, want []string) {
		t.Helper()
		for range 2 {
			h = startedAgain(h)
			h.startJournal()
		}
		wantChanges(t, h, want...)
		if left, _ := filepath.Glob(filepath.Join(h.O.Dir, settledPrefix+"*")); len(left) != 0 {
			t.Errorf("left %v", left)
		}
	}
	t.Run("the boot", func(t *testing.T) {
		h, _, was := start(t)
		if err := h.netFiles().boot(io.Discard); err != nil {
			t.Fatal(err)
		}
		twice(t, h, append(was, fmt.Sprintf(ends, "reverted", "", rebootedUnconfirmed)))
	})
	t.Run("a confirmation", func(t *testing.T) {
		h, _, was := start(t)
		again := noJournal(t, h)
		var a NetAnswer
		if code := call(t, asCaller(h, ""), http.MethodPost, "/v1/network/confirm", nil, &a); code != http.StatusOK {
			t.Fatal(code)
		}
		again()
		twice(t, h, append(was, fmt.Sprintf(ends, "confirmed", "app", "")))
	})
	t.Run("a revert that failed", func(t *testing.T) {
		h, link, was := start(t)
		link.mu.Lock()
		link.reloadFails = 1
		link.mu.Unlock()
		if code := call(t, asCaller(h, ""), http.MethodPost, "/v1/network/revert", nil, nil); code != http.StatusInternalServerError {
			t.Fatal(code)
		}
		wantChanges(t, h, was...)
		twice(t, h, append(was, fmt.Sprintf(ends, "reverted", "app", "")))
	})
	t.Run("a revert that failed, replaced", func(t *testing.T) {
		h, link, was := start(t)
		link.mu.Lock()
		link.reloadFails = 1
		link.mu.Unlock()
		if code := call(t, asCaller(h, ""), http.MethodPost, "/v1/network/revert", nil, nil); code != http.StatusInternalServerError {
			t.Fatal(code)
		}
		next := static
		next.Address, next.RevertSecs = "192.0.2.6/24", intp(0)
		var a NetAnswer
		if code := call(t, h.Handler(), http.MethodPost, "/v1/network", next, &a); code != http.StatusOK {
			t.Fatal(code)
		}
		twice(t, h, append(was, fmt.Sprintf(ends, "reverted", "app", ""), "network.changed target= action=set state= via=operator reason=static 192.0.2.6/24, gateway 192.0.2.1"))
	})
	t.Run("none yet", func(t *testing.T) {
		h, _, was := start(t)
		st, err := h.netFiles().read()
		if err != nil {
			t.Fatal(err)
		}
		h.settling("", st.Pending.ID, Event{Kind: evNetworkChanged, Action: changeConfirmed, Via: viaApp})
		twice(t, h, was)
		h = startedAgain(h)
		h.NetResume()
		wantChanges(t, h, append(was, fmt.Sprintf(ends, "reverted", "", restartedUnconfirmed))...)
	})
	t.Run("a role gone, and a file that does not read", func(t *testing.T) {
		h, _, was := start(t)
		h.settling("lan", "x", Event{Kind: evNetworkChanged, Target: "lan", Action: changeConfirmed, Via: viaApp})
		for name, raw := range map[string]string{"cut": "{", "moved": `{"owner": "", "id": "other", "event": {}}`} {
			if err := os.WriteFile(settledFile(h.O.Dir, name), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		twice(t, h, append(was, "network.changed target=lan action=confirmed state= via=app reason="))
	})
	t.Run("SSH's, replaced", func(t *testing.T) {
		h, _ := sshDaemon(t, "")
		manualTimers(h)
		set := func(source string) {
			t.Helper()
			var a SSHAllow
			if code := call(t, h.Handler(), http.MethodPost, "/v1/ssh-allow", SSHRequest{Sources: []string{source}}, &a); code != http.StatusOK {
				t.Fatal(code)
			}
		}
		set("198.51.100.0/24")
		was := changesOf(t, h)
		again := noJournal(t, h)
		if code := call(t, h.Handler(), http.MethodPost, "/v1/ssh-allow/confirm", nil, nil); code != http.StatusOK {
			t.Fatal(code)
		}
		again()
		set("203.0.113.0/24")
		twice(t, h, append(was, "ssh.changed target= action=confirmed state= via=operator reason=", "ssh.changed target= action=set state= via=operator reason=203.0.113.0/24 awaits"))
	})
	t.Run("SSH's, at boot", func(t *testing.T) {
		h, _ := sshDaemon(t, "")
		manualTimers(h)
		var a SSHAllow
		if code := call(t, h.Handler(), http.MethodPost, "/v1/ssh-allow", SSHRequest{Sources: []string{"198.51.100.0/24"}}, &a); code != http.StatusOK {
			t.Fatal(code)
		}
		was := changesOf(t, h)
		if err := h.sshBoot(context.Background()); err != nil {
			t.Fatal(err)
		}
		twice(t, h, append(was, "ssh.changed target= action=reverted state= via= reason="+rebootedUnconfirmed))
	})
}

// An end that cannot be recorded leaves no earlier one of its window to be taken for it, and the
// entry is the end's own.
func TestAnEndNotRecordedLeavesNoOther(t *testing.T) { // replaces createTemp: not parallel
	h := netDaemon(t, newLink(t))
	h.settling("", "1", Event{Kind: evNetworkChanged, Action: changeConfirmed, Via: viaApp})
	if !fileExists(settledFile(h.O.Dir, "1")) {
		t.Fatal("no end recorded")
	}
	was := createTemp
	defer func() { createTemp = was }()
	createTemp = func(string, string) (*os.File, error) { return nil, errors.New("no space left on device") }
	h.settling("", "1", Event{Kind: evNetworkChanged, Action: changeReverted, Reason: notConfirmed})
	if fileExists(settledFile(h.O.Dir, "1")) {
		t.Error("the earlier end is left")
	}
	h.settled("")
	h.settled("")
	wantChanges(t, h, "network.changed target= action=reverted state= via= reason="+notConfirmed)
}

// An action on a target is journaled at once the first time, then counted: one entry a period, each
// socket's apart, in the order of the last requests; the daemon's stop journals the period under
// way, and a period without any ends it.
func TestRepeatedChangesAreCounted(t *testing.T) {
	t.Parallel()
	r := testRelease(t, "1.0.0")
	r.Nftables = map[string][]byte{"ingest": []byte(ingestTable)}
	h := &Hostd{R: r, O: Options{Dir: t.TempDir(), Host: &stdinHost{}, Log: io.Discard}, ctx: context.Background()}
	timers := manualTimers(h)
	post := func(api http.Handler, body string, code int) {
		t.Helper()
		w := httptest.NewRecorder()
		api.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/nftables/ingest/sets/probes", strings.NewReader(body)))
		if w.Code != code {
			t.Fatalf("%s: %d %s", body, w.Code, w.Body)
		}
	}
	periods := func() int { h.changes.mu.Lock(); defer h.changes.mu.Unlock(); return len(h.changes.of) }
	app, op := asCaller(h, ""), h.Handler()
	const one, entry = `{"add": ["192.0.2.1", "192.0.2.2"], "delete": ["192.0.2.9"]}`, "set.changed target=ingest/probes action= state= via=%s reason= %s"
	post(app, `{"add": ["nope"]}`, http.StatusBadRequest)
	for range 50 {
		post(app, one, http.StatusOK)
	}
	want := []string{fmt.Sprintf(entry, "app", "1:+2-1")}
	wantChanges(t, h, want...)
	// Another's first: what was counted before it is journaled before it.
	post(op, one, http.StatusOK)
	want = append(want, fmt.Sprintf(entry, "app", "49:+98-49"), fmt.Sprintf(entry, "operator", "1:+2-1"))
	wantChanges(t, h, want...)
	// The period's end: the last asked comes last.
	post(op, one, http.StatusOK)
	post(app, one, http.StatusOK)
	post(op, one, http.StatusOK)
	wantChanges(t, h, want...)
	<-timers.fire(t)
	want = append(want, fmt.Sprintf(entry, "app", "1:+2-1"), fmt.Sprintf(entry, "operator", "2:+4-2"))
	wantChanges(t, h, want...)
	<-timers.fire(t) // a period without any
	if n := periods(); n != 0 {
		t.Errorf("%d periods left", n)
	}
	post(app, one, http.StatusOK)
	post(app, one, http.StatusOK)
	h.closeChanges()
	want = append(want, fmt.Sprintf(entry, "app", "1:+2-1"), fmt.Sprintf(entry, "app", "1:+2-1"))
	wantChanges(t, h, want...)
	post(app, one, http.StatusOK) // a request the stop found under way: journaled on its own
	wantChanges(t, h, append(want, fmt.Sprintf(entry, "app", "1:+2-1"))...)
}

// The last entry of a target says what it was last changed to, whatever was asked in between.
func TestTheLastEntryIsTheLastChange(t *testing.T) {
	t.Parallel()
	for _, actions := range []string{"stop start", "stop start stop start", "start stop start stop", "stop stop start", "stop start start stop stop start stop"} {
		h := netDaemon(t, newLink(t))
		manualTimers(h)
		asked := strings.Fields(actions)
		for _, a := range asked {
			h.change(Event{Kind: evServiceAction, Target: "api", Action: a, State: "done", Via: viaApp}, true, nil)
		}
		h.closeChanges()
		held, err := h.journal().read()
		if err != nil || len(held) == 0 {
			t.Fatal(held, err)
		}
		n := 0
		for _, e := range held {
			n += e.Changes
		}
		if last := held[len(held)-1]; last.Action != asked[len(asked)-1] || n != len(asked) {
			t.Errorf("%s: the last entry is %s, %d counted", actions, last.Action, n)
		}
	}
}

// A network change without a window is counted too, its last settings kept: alternating two fills no
// journal.
func TestNetworkChangesWithoutAWindowAreCounted(t *testing.T) {
	t.Parallel()
	h := netDaemon(t, newLink(t))
	manualTimers(h)
	for i := range 10 {
		var a NetAnswer
		req := NetRequest{NetConfig: NetConfig{Mode: "dhcp", DNS: []string{fmt.Sprintf("192.0.2.%d", 53+i%2)}}, RevertSecs: intp(0)}
		if code := call(t, asCaller(h, ""), http.MethodPost, "/v1/network", req, &a); code != http.StatusOK {
			t.Fatal(code)
		}
	}
	h.closeChanges()
	wantChanges(t, h, "network.changed target= action=set state= via=app reason=dhcp, dns 192.0.2.53", "network.changed target= action=set state= via=app reason=dhcp, dns 192.0.2.54 9:+0-0")
}

// What was counted on a NIC is journaled before a change with a window, so the last entry is the
// last change.
func TestAWindowComesAfterWhatWasCounted(t *testing.T) {
	t.Parallel()
	h := netDaemon(t, newLink(t))
	manualTimers(h)
	dns := func(s string) NetRequest {
		return NetRequest{NetConfig: NetConfig{Mode: "dhcp", DNS: []string{s}}, RevertSecs: intp(0)}
	}
	for _, req := range []NetRequest{dns("192.0.2.53"), dns("192.0.2.54"), {NetConfig: NetConfig{Mode: "static", Address: "192.0.2.5/24", Gateway: "192.0.2.1"}}} {
		var a NetAnswer
		if code := call(t, h.Handler(), http.MethodPost, "/v1/network", req, &a); code != http.StatusOK {
			t.Fatal(code)
		}
	}
	h.closeChanges()
	got := changesOf(t, h)
	if len(got) != 3 || !strings.Contains(got[1], "dns 192.0.2.54") || !strings.Contains(got[2], "static 192.0.2.5/24") {
		t.Errorf("journaled %q", got)
	}
}

// Entries the journal refuses are kept, in order and before those that follow, and written by the
// retry or with the next.
func TestRefusedEntriesAreKept(t *testing.T) {
	t.Parallel()
	h := netDaemon(t, newLink(t))
	timers := manualTimers(h)
	file := h.journal().path()
	act := func(a string) {
		h.change(Event{Kind: evServiceAction, Target: "api", Action: a, State: "done", Via: viaApp}, true, nil)
	}
	actions := func() string {
		held, err := h.journal().read()
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range held {
			if e.Kind == evServiceAction {
				out = append(out, fmt.Sprintf("%s:%d", e.Action, e.Changes))
			}
		}
		return strings.Join(out, " ")
	}
	if err := os.Mkdir(file, 0o700); err != nil {
		t.Fatal(err)
	}
	act("stop")
	act("stop")
	act("start")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	<-timers.fire(t) // the retry, and the period's end
	if got := actions(); got != "stop:1 stop:1 start:1" {
		t.Errorf("after the retry: %s", got)
	}

	// The retry alone, nothing else asked nor counted.
	h = netDaemon(t, newLink(t))
	timers = manualTimers(h)
	if err := os.Mkdir(h.journal().path(), 0o700); err != nil {
		t.Fatal(err)
	}
	h.change(Event{Kind: evSSHChanged, Action: changeConfirmed, Via: viaOperator}, false, nil)
	if err := os.Remove(h.journal().path()); err != nil {
		t.Fatal(err)
	}
	<-timers.fire(t)
	wantChanges(t, h, "ssh.changed target= action=confirmed state= via=operator reason=")
}

// Ends left by a daemon stopped before it journaled them keep their time, and come in its order.
func TestEndsLeftKeepTheirTime(t *testing.T) {
	t.Parallel()
	h := netDaemon(t, newLink(t))
	for _, id := range []string{"c", "a", "b"} { // the files' order is another
		h.settling("", id, Event{Kind: evNetworkChanged, Action: changeConfirmed, Reason: id})
		time.Sleep(time.Millisecond)
	}
	before := time.Now()
	time.Sleep(time.Millisecond)
	h = startedAgain(h)
	h.startJournal()
	wantChanges(t, h, "network.changed target= action=confirmed state= via= reason=c", "network.changed target= action=confirmed state= via= reason=a", "network.changed target= action=confirmed state= via= reason=b")
	held, err := h.journal().read()
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range held {
		if e.Kind == evNetworkChanged && e.At.After(before) {
			t.Errorf("%s ended at %s, its entry says %s", e.Reason, before, e.At)
		}
	}
}

// Entries the journal holds are not written again because its rotation failed.
func TestARotationThatFailsWritesNothingTwice(t *testing.T) { // replaces createTemp: not parallel
	h := netDaemon(t, newLink(t))
	timers := manualTimers(h)
	withBootID(t, h)
	j := h.journal()
	// Full, one entry short of a rotation: the boot's own entry counts.
	if last, err := j.append(make([]Event, eventsMax-1)...); err != nil || last != eventsMax {
		t.Fatal(last, err)
	}
	was := createTemp
	defer func() { createTemp = was }()
	createTemp = func(string, string) (*os.File, error) { return nil, errors.New("no space left on device") }
	wrote := 0
	h.change(Event{Kind: evSSHChanged, Action: changeConfirmed, Via: viaOperator}, false, func() { wrote++ })
	timers.mu.Lock()
	armed := len(timers.armed)
	timers.mu.Unlock()
	if armed != 0 || wrote != 1 {
		t.Errorf("%d retries armed, written %d times", armed, wrote)
	}
	wantChanges(t, h, "ssh.changed target= action=confirmed state= via=operator reason=")
}

// The daemon's stop waits for the entry of a request that ends as it stops, and a start whose
// journal refused tries again once it serves.
func TestTheStopAndTheStartLeaveNoEntry(t *testing.T) {
	t.Parallel()
	h := netDaemon(t, newLink(t))
	h.changes.serving = true
	unlock, err := flockWait(context.Background(), h.journal().statePath(), true)
	if err != nil {
		t.Fatal(err)
	}
	h.change(Event{Kind: evSSHChanged, Action: changeSet}, false, nil) // its writer waits for the lock
	closed := make(chan struct{})
	go func() { defer close(closed); h.closeChanges() }()
	eventually(t, "the stop under way", func() bool { h.changes.mu.Lock(); defer h.changes.mu.Unlock(); return h.changes.closed })
	h.change(Event{Kind: evSSHChanged, Action: changeConfirmed}, false, nil)
	unlock()
	<-closed
	wantChanges(t, h, "ssh.changed target= action=set state= via= reason=", "ssh.changed target= action=confirmed state= via= reason=")

	d := daemon(installedVM(t), &fakeHost{boot: "active"})
	if err := markSettled(d.O.Dir, settlementOf(sshOwner, "x", Event{Kind: evSSHChanged, Action: changeReverted})); err != nil {
		t.Fatal(err)
	}
	file := d.journal().path()
	if err := errors.Join(os.RemoveAll(file), os.Mkdir(file, 0o700)); err != nil {
		t.Fatal(err)
	}
	served(t, d)
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the end the start's journal refused", func() bool { return len(changesOf(t, d)) == 1 })
}

// A writer stuck on the journal holds up no change, nor the undo of one, nor the daemon's stop past
// its bound; what it held up is written once it is gone.
func TestAStuckJournalHoldsUpNoRevert(t *testing.T) {
	t.Parallel()
	h := netDaemon(t, newLink(t))
	h.changes.serving = true
	timers := manualTimers(h)
	unlock, err := flockWait(context.Background(), h.journal().statePath(), true)
	if err != nil {
		t.Fatal(err)
	}
	within := func(what string, done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s waits for the journal", what)
		}
	}
	set := make(chan struct{})
	go func() {
		defer close(set)
		var a NetAnswer
		if code := call(t, h.Handler(), http.MethodPost, "/v1/network", NetRequest{NetConfig: NetConfig{Mode: "static", Address: "192.0.2.5/24", Gateway: "192.0.2.1"}}, &a); code != http.StatusOK {
			t.Errorf("set: %d", code)
		}
	}()
	within("the change", set)
	within("the window's end", timers.fire(t))
	if st, err := h.netFiles().read(); err != nil || st.Pending != nil || st.Config != nil {
		t.Errorf("not undone: %+v %v", st, err)
	}
	unlock()
	h.closeChanges()
	got := changesOf(t, h)
	if len(got) != 2 || !strings.Contains(got[0], "action=set") || !strings.Contains(got[1], "action=reverted") {
		t.Errorf("journaled %q", got)
	}
}

func TestNetText(t *testing.T) {
	t.Parallel()
	for want, c := range map[string]*NetConfig{
		"":                                      nil,
		"dhcp":                                  {Mode: "dhcp"},
		"none":                                  {Mode: "none"},
		"dhcp, IPv6, dns 192.0.2.53 192.0.2.54": {Mode: "dhcp", IPv6: true, DNS: []string{"192.0.2.53", "192.0.2.54"}},
		"static 192.0.2.1/24, dhcp pool 192.0.2.9-192.0.2.99, 1 kept addresses":                       {Mode: "static", Address: "192.0.2.1/24", DHCPPool: "192.0.2.9-192.0.2.99", Reservations: []kairos.Reservation{{}}},
		"static 192.0.2.5/24, gateway 192.0.2.1, IPv6, address6 2001:db8::5/64, gateway6 2001:db8::1": {Mode: "static", Address: "192.0.2.5/24", Gateway: "192.0.2.1", IPv6: true, Address6: "2001:db8::5/64", Gateway6: "2001:db8::1"},
	} {
		if got := netText(c); got != want {
			t.Errorf("%q, want %q", got, want)
		}
	}
}

// leavingClient is a Docker whose client goes as the api service starts, which cuts the command
// when it runs on the request's context.
type leavingClient struct {
	*fakeDocker
	leave func()
}

func (l leavingClient) Run(ctx context.Context, c Cmd) ([]byte, error) {
	if strings.HasSuffix(strings.Join(c.Args, " "), " start api") {
		l.leave()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return l.fakeDocker.Run(ctx, c)
}

// A service acted on by request is journaled with how it ended; a request refused before it, none.
func TestServiceActionsAreJournaled(t *testing.T) {
	t.Parallel()
	e := installedVM(t)
	h := daemon(e, &fakeHost{boot: "active"})
	if code := call(t, asCaller(h, ""), "POST", "/v1/services/api/restart", nil, nil); code != http.StatusOK {
		t.Fatalf("restart: %d", code)
	}
	for _, path := range []string{"/v1/services/nope/restart", "/v1/services/api/pause"} {
		if code := call(t, asCaller(h, ""), "POST", path, nil, nil); code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, code)
		}
	}
	// A client gone before the action ends (a service restarting itself) changes neither it nor its
	// entry.
	for range 20 { // asked again in the period: counted, as the daemon stops here
		if code := call(t, asCaller(h, ""), "POST", "/v1/services/api/restart", nil, nil); code != http.StatusOK {
			t.Fatalf("restart: %d", code)
		}
	}
	gone, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.O.Docker = leavingClient{e.docker, cancel}
	asCaller(h, "").ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/services/api/start", nil).WithContext(gone))
	was := e.docker.answer
	e.docker.answer = func(a string) ([]byte, bool, error) {
		if strings.HasSuffix(a, "stop --timeout 30 api") {
			return nil, true, errors.New("PASSWORD=hunter2 in compose's words")
		}
		return was(a)
	}
	if code := call(t, h.Handler(), "POST", "/v1/services/api/stop", nil, nil); code != http.StatusInternalServerError {
		t.Fatalf("stop: %d", code)
	}
	h.closeChanges()
	wantChanges(t, h, "service.action target=api action=restart state=done via=app reason=", "service.action target=api action=restart state=done via=app reason= 20:+0-0",
		"service.action target=api action=start state=done via=app reason=", "service.action target=api action=stop state=failed via=operator reason=")
	if raw, _ := os.ReadFile(h.journal().path()); strings.Contains(string(raw), "hunter2") {
		t.Errorf("the journal holds compose's error: %s", raw)
	}
}

func TestChangesPrinted(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	var b strings.Builder
	printEvent(&b, Event{Seq: 1, At: at, Kind: evSSHChanged, Action: changeSet, Via: viaOperator, Deadline: &at, Reason: "192.0.2.0/24"})
	printEvent(&b, Event{Seq: 2, At: at, Kind: evSetChanged, Target: "ingest/probes", Via: viaApp, Service: "edge", Changes: 3, Added: 4})
	if want := "1  2026-12-19T18:00:00Z  ssh.changed action=set via=operator deadline=2026-12-19T18:00:00Z reason=192.0.2.0/24\n" +
		"2  2026-12-19T18:00:00Z  set.changed target=ingest/probes via=app service=edge changes=3 added=4 deleted=0\n"; b.String() != want {
		t.Errorf("printed\n%s", b.String())
	}
}

// The daemon's stop journals what a set's period under way counted.
func TestTheDaemonsStopJournalsTheSetChanges(t *testing.T) {
	t.Parallel()
	h := daemon(installedVM(t), &fakeHost{boot: "active"})
	withBootID(t, h)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sock := filepath.Join(shortDir(t), "run", "host.sock")
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx, sock) }()
	waitSocket(t, sock)
	h.change(Event{Kind: evSetChanged, Target: "ingest/probes", Via: viaApp, Added: 1, Deleted: 0}, true, nil)
	h.change(Event{Kind: evSetChanged, Target: "ingest/probes", Via: viaApp, Added: 2, Deleted: 3}, true, nil)
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantChanges(t, h, "set.changed target=ingest/probes action= state= via=app reason= 1:+1-0", "set.changed target=ingest/probes action= state= via=app reason= 1:+2-3")
}
