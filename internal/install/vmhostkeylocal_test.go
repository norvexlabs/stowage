package install

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/testutil"
)

// hostKeyHost answers the command host-key runs on the VM with out (or err), recording it.
type hostKeyHost struct {
	out []byte
	err error
	ran []string
}

func (h *hostKeyHost) Run(_ context.Context, c Cmd) ([]byte, error) {
	run := strings.Join(c.Args, " ")
	if c.Stdin != nil {
		b, _ := io.ReadAll(c.Stdin)
		run += " <<< " + string(b)
	}
	h.ran = append(h.ran, run)
	return h.out, h.err
}

const testHostKeyBlob = "AAAAC3NzaC1lZDI1NTE5AAAAIHxW7ZbkC7Ocl3rG3Vh3cZQmOl2nQxvYgMAkSPqfkHaZ"

// testP384Blob is a P-384 public key's blob (ssh-keygen -t ecdsa -b 384), testP384Fingerprint its
// fingerprint as ssh-keygen -l prints it; testP256Blob a P-256 key's.
const (
	testP384Blob        = "AAAAE2VjZHNhLXNoYTItbmlzdHAzODQAAAAIbmlzdHAzODQAAABhBD81Lmox0Zz+OlS5KW0GkoZimTTkVbg0WPnWPXhbPUNf6db/ab9c4M8BQ7OnObGfvLIA3mdd6eghtdAPzIsSSoPEh1o53Jb0Kv4SV63S4tIE8jPQCAcY0jYj8xWKflGkwA=="
	testP384Fingerprint = "SHA256:8zn9mTxdExvRXY5RQd9DWmaiUK+60krVTqyTv4tlprY"
	testP256Blob        = "AAAAE2VjZHNhLXNoYTItbmlzdHAyNTYAAAAIbmlzdHAyNTYAAABBBKndXhy1WQcu12vo9OvQxX56p74NEngXGphvcNEBAN1h4XtnQW36RomQtdX9lTMgQ6KROU8YrZJsAcmfiJjWCaY="
)

// localHostKeyInstaller is an installed VM's installer whose host answers host's.
func localHostKeyInstaller(t *testing.T, host *hostKeyHost) *Installer {
	t.Helper()
	r, _ := testInstallerWith(t, "1.0.0", nil)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, envName), []byte("STOWAGE_NAME='notes'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Installer{R: r, O: Options{Dir: dir, Cos: t.TempDir(), Host: host, Euid: func() int { return 0 }, Hostname: func() (string, error) { return "notes-1", nil }}}
}

// On the VM itself, host-key runs vm host-key's own steps locally, as root without sudo: the VM's
// key under its host name, the one-time key retired; refused on the recovery or a live boot
// (nothing retired), not as root and before the first install; a failure of the steps, or no host
// name, fails naming what.
func TestHostKeyOnTheVM(t *testing.T) {
	t.Parallel()
	ed, p384 := "ssh-ed25519 "+testHostKeyBlob, "ecdsa-sha2-nistp384 "+testP384Blob
	host := &hostKeyHost{out: []byte(ed + " root@notes\n" + p384 + " \n")}
	in := localHostKeyInstaller(t, host)
	in.O.Hostname = func() (string, error) { return "Notes-1.", nil } // as ssh matches it
	k, err := in.LocalHostKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	edPub, _ := parseHostPub("ssh-ed25519", testHostKeyBlob)
	want := []HostKey{
		{Type: "ecdsa-sha2-nistp384", PublicKey: p384, KnownHostsLine: "notes-1 " + p384, Fingerprint: testP384Fingerprint},
		{Type: "ssh-ed25519", PublicKey: ed, KnownHostsLine: "notes-1 " + ed, Fingerprint: edPub.Fingerprint},
	}
	if k.Format != MachineFormat || !reflect.DeepEqual(k.HostKeys, want) || !k.Retired || k.Note != "" {
		t.Errorf("%+v", k)
	}
	if len(host.ran) != 1 || host.ran[0] != "sh -s <<< "+strings.Join(in.retireSeedKeyCommand(false, in.O.cos()), " ")+"\n" || strings.Contains(host.ran[0], "sudo") {
		t.Errorf("ran %q", host.ran)
	}
	if over := strings.Join(in.retireSeedKeyCommand(true, "/run/cos"), " "); strings.Count(over, "sudo ") != 3 || !strings.Contains(over, retireStepsChecked("notes", true)) {
		t.Errorf("over SSH: %s", over)
	}
	// The steps' own check of the boot (it changed since): refused, nothing retired.
	host.out = []byte(recoveryMark + "\n")
	if _, err := in.LocalHostKey(context.Background()); !isRefused(err) || !strings.Contains(err.Error(), "recovery or live system") {
		t.Errorf("recovery: %v", err)
	}
	host.out, host.err = nil, errors.New("touch: /oem/notes-seed-host-key.retired: Read-only file system")
	if _, err := in.LocalHostKey(context.Background()); err == nil || isRefused(err) || !strings.Contains(err.Error(), "the steps retiring the seed's one-time host key") || !strings.Contains(err.Error(), "Read-only") {
		t.Errorf("the steps failing: %v", err)
	}
	host.err = nil
	// sshd not reloaded: the key printed, not retired, the run failing naming the fix.
	host.out = []byte(p384 + "\n" + sshdNotReloaded + "\n")
	k, err = in.LocalHostKey(context.Background())
	if !errors.Is(err, errNotReloaded) || isRefused(err) || k == nil || k.Retired || k.Reason == "" || len(k.HostKeys) != 1 || k.HostKeys[0].PublicKey != p384 || !strings.Contains(err.Error(), "sudo systemctl reload ssh") {
		t.Errorf("not reloaded: %+v %v", k, err)
	}
	host.out = []byte(p384 + "\n" + ed + "\n")
	// A host name no known_hosts line can hold: the key and its retirement all the same, no line,
	// a note saying why.
	for _, h := range []func() (string, error){
		func() (string, error) { return "", nil },
		func() (string, error) { return "localhost", nil },
		func() (string, error) { return "localhost.localdomain", nil },
		func() (string, error) { return "(none)", nil },
		func() (string, error) { return "*", nil },
		func() (string, error) { return "LOCALHOST.", nil },
	} {
		in.O.Hostname = h
		k, err := in.LocalHostKey(context.Background())
		if err != nil || len(k.HostKeys) != 2 || k.HostKeys[0].KnownHostsLine != "" || k.HostKeys[1].KnownHostsLine != "" || k.HostKeys[0].PublicKey != p384 || !k.Retired || !strings.Contains(k.Note, "no known_hosts line: the VM's host name cannot sit in one") {
			t.Errorf("host name: %+v %v", k, err)
		}
	}
	in.O.Hostname = func() (string, error) { return "", errors.New("uname failed") }
	if _, err := in.LocalHostKey(context.Background()); err == nil || !strings.Contains(err.Error(), "uname") {
		t.Errorf("no host name: %v", err)
	}
	// Refused before anything runs: not as root; not installed yet.
	for name, mod := range map[string]func(*Installer){
		"run the same command with sudo": func(in *Installer) { in.O.Euid = func() int { return 1000 } },
		"is not installed yet":           func(in *Installer) { _ = os.Remove(filepath.Join(in.O.Dir, envName)) },
		"first install is not done": func(in *Installer) {
			_ = os.WriteFile(filepath.Join(in.O.Dir, installingFile), []byte("2026-11-11T00:00:00Z\n"), 0o600)
		},
		// A recovery or live boot has no install to look at: refused as such, before that check.
		"Kairos's recovery system or a live boot": func(in *Installer) {
			_ = os.Remove(filepath.Join(in.O.Dir, envName))
			_ = os.WriteFile(filepath.Join(in.O.Cos, "recovery_mode"), nil, 0o600)
		},
		"recovery system or a live boot, whose host keys": func(in *Installer) {
			_ = os.WriteFile(filepath.Join(in.O.Cos, "live_mode"), nil, 0o600)
		},
	} {
		host := &hostKeyHost{}
		in := localHostKeyInstaller(t, host)
		mod(in)
		if _, err := in.LocalHostKey(context.Background()); !isRefused(err) || !strings.Contains(err.Error()+fixOf(err), name) || len(host.ran) != 0 {
			t.Errorf("%s: %v, ran %q", name, err, host.ran)
		}
	}
}

// fixOf is a refusal's fix, "" for another error.
func fixOf(err error) string {
	r, _ := Refusal(err)
	return r.Fix
}

// host-key prints the line, or under --json the key or its refusal as one object.
func TestHostKeyOutput(t *testing.T) {
	t.Parallel()
	k := &VMHostKey{Format: MachineFormat, HostKeys: []HostKey{
		{Type: "ecdsa-sha2-nistp384", PublicKey: "ecdsa-sha2-nistp384 BBBB", KnownHostsLine: "notes-1 ecdsa-sha2-nistp384 BBBB", Fingerprint: "SHA256:y"},
		{Type: "ssh-ed25519", PublicKey: "ssh-ed25519 AAAA", KnownHostsLine: "notes-1 ssh-ed25519 AAAA", Fingerprint: "SHA256:x"},
	}}
	var out bytes.Buffer
	if err := printHostKey(&out, nil, k, nil, false); err != nil || out.String() != "notes-1 ecdsa-sha2-nistp384 BBBB\n" {
		t.Errorf("text: %q %v", out.String(), err)
	}
	out.Reset()
	var got VMHostKey
	if err := printHostKey(&out, nil, k, nil, true); err != nil || json.Unmarshal(out.Bytes(), &got) != nil || !reflect.DeepEqual(got, *k) ||
		!strings.Contains(out.String(), `"host_keys": [`) || !strings.Contains(out.String(), `"type": "ecdsa-sha2-nistp384"`) {
		t.Errorf("json: %q %v", out.String(), err)
	}
	refused := refuse("run it again once the VM rebooted into its active system", "the VM answers from its recovery or live system")
	out.Reset()
	var sr StatusRefused
	if err := printHostKey(&out, nil, nil, refused, true); !isRefused(err) || json.Unmarshal(out.Bytes(), &sr) != nil || sr.Refused.Fix != "run it again once the VM rebooted into its active system" {
		t.Errorf("json refusal: %q %v", out.String(), err)
	}
	out.Reset()
	if err := printHostKey(&out, nil, nil, refused, false); !isRefused(err) || out.Len() != 0 {
		t.Errorf("text refusal: %q %v", out.String(), err)
	}
	// No line: the public key, the note on the other stream; not retired: printed, and failing.
	var errOut bytes.Buffer
	out.Reset()
	nl := &VMHostKey{Format: MachineFormat, HostKeys: []HostKey{{Type: "ecdsa-sha2-nistp384", PublicKey: "ecdsa-sha2-nistp384 BBBB", Fingerprint: "SHA256:y"}}, Retired: true, Note: "no known_hosts line: …"}
	if err := printHostKey(&out, &errOut, nl, nil, false); err != nil || out.String() != "ecdsa-sha2-nistp384 BBBB\n" || errOut.String() != "note: no known_hosts line: …\n" {
		t.Errorf("no line: %q %q %v", out.String(), errOut.String(), err)
	}
	out.Reset()
	nr := &VMHostKey{Format: MachineFormat, HostKeys: []HostKey{{Type: "ecdsa-sha2-nistp384", PublicKey: "ecdsa-sha2-nistp384 BBBB", Fingerprint: "SHA256:y"}}, Reason: "sshd did not reload"}
	got = VMHostKey{}
	if err := printHostKey(&out, nil, nr, errNotReloaded, true); !errors.Is(err, errNotReloaded) || json.Unmarshal(out.Bytes(), &got) != nil || got.Retired || got.Reason == "" {
		t.Errorf("not retired, json: %q %v", out.String(), err)
	}
	if !strings.Contains(out.String(), `"retired": false`) || strings.Contains(out.String(), "known_hosts_line") {
		t.Errorf("json fields: %s", out.String())
	}
}

// The keys are read one per line and listed in hostKeyTypes' order, a type it does not name last; a
// line that is no key is left out, a note saying why; a P-384 key must be there.
func TestTheHostKeysAreListedInPreferenceOrder(t *testing.T) {
	t.Parallel()
	r, _ := testInstallerWith(t, "1.0.0", nil)
	in := &Installer{R: r}
	ed, p384, p256 := "ssh-ed25519 "+testHostKeyBlob, "ecdsa-sha2-nistp384 "+testP384Blob, "ecdsa-sha2-nistp256 "+testP256Blob
	for _, c := range []struct {
		name, out string
		types     []string
		note      string
	}{
		{"P-384 alone", p384 + "\n", []string{"ecdsa-sha2-nistp384"}, ""},
		{"listed after the others", p256 + "\n" + ed + " root@x\n\n" + p384 + "\n", []string{"ecdsa-sha2-nistp384", "ssh-ed25519", "ecdsa-sha2-nistp256"}, ""},
		{"sshd not reloaded", ed + "\n" + p384 + "\n" + sshdNotReloaded + "\n", []string{"ecdsa-sha2-nistp384", "ssh-ed25519"}, ""},
		{"a file unread", unreadableMark + " /etc/ssh/ssh_host_rsa_key\n" + p384 + "\n", []string{"ecdsa-sha2-nistp384"}, "sshd serves /etc/ssh/ssh_host_rsa_key, whose public half is empty or cannot be read: not listed"},
		{"other text", "not a key\n" + p384 + "\n", []string{"ecdsa-sha2-nistp384"}, `a host key sshd serves is not a public key ("not a key")`},
		{"a type alone", "ssh-ed25519\n" + p384 + "\n", []string{"ecdsa-sha2-nistp384"}, `is not a public key ("ssh-ed25519")`},
		{"a blob of another type", "ssh-ed25519 " + testP384Blob + "\n" + p384 + "\n", []string{"ecdsa-sha2-nistp384"}, "is not a public key"},
	} {
		k, err := in.hostKeyFrom([]byte(c.out), "notes-1", "", "")
		var types []string
		if k != nil {
			for _, e := range k.HostKeys {
				types = append(types, e.Type)
			}
		}
		if err != nil || !slices.Equal(types, c.types) || (c.note == "") != (k.Note == "") || !strings.Contains(k.Note, c.note) || k.Retired == strings.Contains(c.out, sshdNotReloaded) {
			t.Errorf("%s: %+v %v", c.name, k, err)
		}
	}
	// The note joins one the host name gave.
	k, err := in.hostKeyFrom([]byte("x\n"+p384+"\n"), "", "", "no known_hosts line: x")
	if err != nil || k.Note != `no known_hosts line: x; a host key sshd serves is not a public key ("x"): not listed` || k.HostKeys[0].KnownHostsLine != "" {
		t.Errorf("%+v %v", k, err)
	}
	// No P-384 key among them, or one whose blob is another curve's: no answer.
	for _, out := range []string{ed + "\n", "", "ecdsa-sha2-nistp384 " + testP256Blob + "\n" + ed + "\n", p256 + "\n"} {
		if _, err := in.hostKeyFrom([]byte(out), "notes-1", "", ""); err == nil || !strings.Contains(err.Error(), "no P-384 host key") {
			t.Errorf("%q: %v", out, err)
		}
	}
}

// The verb is the VM's: `<short>-stow host-key`, with --json.
func TestTheVMHasHostKey(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	cmd := vmCommand(e.r, e.self, nil, nil, func(bool) Prompter { return nil }, clientTimes{})
	c, _, err := cmd.Find([]string{"host-key"})
	if err != nil || c.Name() != "host-key" || c.Flags().Lookup("json") == nil {
		t.Fatalf("%v", err)
	}
}

// The script as host-key sends it, run by a shell against a directory standing in for the VM's
// paths (systemctl stubbed out: the host's own is never called): the VM's key printed and every
// step's status kept, so a step that fails (the mark not written) fails the script.
func TestTheRetirementScriptRunsAndFailsAsAList(t *testing.T) {
	t.Parallel()
	r, _ := testInstallerWith(t, "1.0.0", nil)
	in := &Installer{R: r}
	// run runs the steps against root, standing in for /etc/ssh, its files' contents given (none
	// written for ""); list is this boot's list of sshd's keys (none written for "").
	var root string
	run := func(markDir, list string, files map[string]string) ([]byte, error) {
		root = t.TempDir()
		key, dropIn, retired := seedHostKeyFiles("notes")
		script := strings.Join(in.retireSeedKeyCommand(false, filepath.Join(root, "cos")), " ")
		for from, to := range map[string]string{
			"/etc/ssh/":           root + "/",
			hostKeysList("notes"): filepath.Join(root, "list.conf"),
			dropIn:                filepath.Join(root, "dropin.conf"),
			key:                   filepath.Join(root, "seed-key"),
			retired:               filepath.Join(root, markDir, "retired"),
			"systemctl":           "true",
		} {
			script = strings.ReplaceAll(script, from, to)
		}
		if list != "" {
			files["list.conf"] = strings.ReplaceAll(list, "/etc/ssh/", root+"/")
		}
		for name, content := range files {
			if content == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(root, "oem"), 0o755); err != nil {
			t.Fatal(err)
		}
		return exec.Command("sh", "-c", script).Output()
	}
	ed := "ssh-ed25519 " + testHostKeyBlob
	p384 := "ecdsa-sha2-nistp384 " + testP384Blob
	listed := "# x\nHostKey /etc/ssh/ssh_host_ecdsa384_key\nHostKey /etc/ssh/ssh_host_ed25519_key\nHostKey /etc/ssh/ssh_host_rsa_key\n"
	unlisted := "# x\nHostKey /etc/ssh/ssh_host_ed25519_key\nHostKey /etc/ssh/ssh_host_rsa_key\n"
	for _, c := range []struct {
		name, list string
		ed, p384   string
		types      []string
	}{
		{"listed", listed, ed + "\n", p384 + "\n", []string{"ecdsa-sha2-nistp384", "ssh-ed25519"}},
		{"listed, no last line end", listed, ed, p384, []string{"ecdsa-sha2-nistp384", "ssh-ed25519"}},
		{"listed, the ed25519 file empty", listed, "", p384 + "\n", []string{"ecdsa-sha2-nistp384"}},
	} {
		out, err := run("oem", c.list, map[string]string{"ssh_host_ed25519_key.pub": c.ed, "ssh_host_ecdsa384_key.pub": c.p384})
		k, rerr := in.hostKeyFrom(out, "notes-1", "", "")
		var types []string
		if k != nil {
			for _, e := range k.HostKeys {
				types = append(types, e.Type)
			}
		}
		if err != nil || rerr != nil || !slices.Equal(types, c.types) || !k.Retired || !strings.Contains(k.Note, "ssh_host_rsa_key, whose public half is empty or cannot be read") ||
			(c.ed == "") != strings.Contains(k.Note, "ssh_host_ed25519_key,") {
			t.Errorf("%s: %q %v %+v %v", c.name, out, err, k, rerr)
		}
		if _, serr := os.Stat(filepath.Join(root, "oem", "retired")); serr != nil {
			t.Errorf("%s: not retired: %v", c.name, serr)
		}
	}
	if _, err := run("no-such-dir", listed, map[string]string{"ssh_host_ecdsa384_key.pub": p384}); err == nil {
		t.Error("a mark not written, yet the steps succeeded")
	}
	// No P-384 key of the VM's served (no list: an older bundle's, a rollback's; not listed; its
	// public half empty, another curve's or no key): nothing changes, the one-time key kept, and
	// host-key refuses naming the fix.
	for _, c := range []struct{ list, p384 string }{
		{"", p384 + "\n"}, {unlisted, p384 + "\n"}, {listed, ""}, {listed, "\n"}, {listed, "ecdsa-sha2-nistp256 " + testP256Blob + "\n"},
		{listed, ed + "\n"}, {listed, "ecdsa-sha2-nistp384 AAAAE2VjZHNh\n"},
	} {
		out, err := run("oem", c.list, map[string]string{"ssh_host_ed25519_key.pub": ed + "\n", "ssh_host_ecdsa384_key.pub": c.p384})
		_, serr := os.Stat(filepath.Join(root, "oem", "retired"))
		_, rerr := in.hostKeyFrom(out, "notes-1", "notes-1: ", "")
		if err != nil || strings.TrimSpace(string(out)) != noOwnKeyMark || serr == nil || !isRefused(rerr) ||
			!strings.Contains(rerr.Error(), "notes-1: the VM does not serve its own P-384 host key /etc/ssh/ssh_host_ecdsa384_key, the type it is pinned by, so host-key does not retire the one-time key") ||
			refusedFix(rerr) != "on the VM, `sudo systemctl restart notes-sshd-hostkeys.service`, which makes the key and lists it (its journal says why it could not), then run it again; a VM whose OS has no such unit (built before Stowage 0.56.0) gets it by an upgrade to a release built by Stowage 0.64.0 or later" {
			t.Errorf("%+v: %q %v (mark: %v) %v", c, out, err, serr, rerr)
		}
	}
}

// The checked reload, run by a shell with a systemctl of the test's: it takes when a running sshd
// unit reloads, or when none runs but its socket (an sshd started per connection reads its
// configuration then); it fails when a running unit's reload fails, or nothing serves SSH.
func TestTheSshdReloadIsChecked(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for _, c := range []struct {
		active, fails string // the units systemctl says are active, and the one whose reload fails
		ok            bool
	}{
		{"ssh.service", "", true},
		{"sshd.service", "", true},
		{"ssh.service", "ssh.service", false},
		{"ssh.socket", "", true},
		{"", "", false},
	} {
		bin := t.TempDir()
		stub := `#!/bin/sh
case "$1" in
is-active) for u in ` + c.active + `; do [ "$u" = "$3" ] && exit 0; done; exit 3;;
reload-or-restart) [ "$2" = "` + c.fails + `" ] && exit 1; exit 0;;
esac
exit 2
`
		if err := testutil.WriteExecutable(filepath.Join(bin, "systemctl"), []byte(stub)); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(sh, "-c", sshdReloadChecked)
		cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin"}
		err := cmd.Run()
		if (err == nil) != c.ok {
			t.Errorf("%+v: %v", c, err)
		}
	}
}
