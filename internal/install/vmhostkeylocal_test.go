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
	if err := os.WriteFile(filepath.Join(dir, envName), nil, 0o600); err != nil {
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
	host := &hostKeyHost{out: []byte("ssh-ed25519 " + testHostKeyBlob + " root@notes\n")}
	in := localHostKeyInstaller(t, host)
	in.O.Hostname = func() (string, error) { return "Notes-1.", nil } // as ssh matches it
	k, err := in.LocalHostKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want, _ := parseHostPub("ssh-ed25519", testHostKeyBlob)
	if k.Format != MachineFormat || k.KnownHostsLine != "notes-1 ssh-ed25519 "+testHostKeyBlob || k.PublicKey != "ssh-ed25519 "+testHostKeyBlob || k.Fingerprint != want.Fingerprint || !k.Retired || k.Note != "" ||
		k.PublicKeyP384 != "" || k.KnownHostsLineP384 != "" || k.FingerprintP384 != "" {
		t.Errorf("%+v", k)
	}
	if len(host.ran) != 1 || host.ran[0] != "sh -s <<< "+strings.Join(in.retireSeedKeyCommand(false, in.O.cos()), " ")+"\n" || strings.Contains(host.ran[0], "sudo") {
		t.Errorf("ran %q", host.ran)
	}
	if over := strings.Join(in.retireSeedKeyCommand(true, "/run/cos"), " "); strings.Count(over, "sudo ") != 3 || !strings.Contains(over, retireStepsChecked("notes", true)) {
		t.Errorf("over SSH: %s", over)
	}
	// A VM whose bundle made a P-384 key beside it: that key too, under the same name.
	host.out = []byte("ssh-ed25519 " + testHostKeyBlob + " root@notes\n\necdsa-sha2-nistp384 " + testP384Blob + " \n")
	k, err = in.LocalHostKey(context.Background())
	if err != nil || k.PublicKey != "ssh-ed25519 "+testHostKeyBlob || k.PublicKeyP384 != "ecdsa-sha2-nistp384 "+testP384Blob ||
		k.KnownHostsLineP384 != "notes-1 ecdsa-sha2-nistp384 "+testP384Blob || k.FingerprintP384 != testP384Fingerprint || k.Note != "" || !k.Retired {
		t.Errorf("P-384: %+v %v", k, err)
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
	host.out = []byte("ssh-ed25519 " + testHostKeyBlob + " root@notes\n" + sshdNotReloaded + "\n")
	k, err = in.LocalHostKey(context.Background())
	if !errors.Is(err, errNotReloaded) || isRefused(err) || k == nil || k.Retired || k.Reason == "" || k.PublicKey != "ssh-ed25519 "+testHostKeyBlob || !strings.Contains(err.Error(), "sudo systemctl reload ssh") {
		t.Errorf("not reloaded: %+v %v", k, err)
	}
	host.out = []byte("ssh-ed25519 " + testHostKeyBlob + " root@notes\n")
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
		if err != nil || k.KnownHostsLine != "" || k.PublicKey != "ssh-ed25519 "+testHostKeyBlob || !k.Retired || !strings.Contains(k.Note, "no known_hosts line: the VM's host name cannot sit in one") {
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
	k := &VMHostKey{Format: MachineFormat, KnownHostsLine: "notes-1 ssh-ed25519 AAAA", Fingerprint: "SHA256:x"}
	var out bytes.Buffer
	if err := printHostKey(&out, nil, k, nil, false); err != nil || out.String() != "notes-1 ssh-ed25519 AAAA\n" {
		t.Errorf("text: %q %v", out.String(), err)
	}
	out.Reset()
	var got VMHostKey
	if err := printHostKey(&out, nil, k, nil, true); err != nil || json.Unmarshal(out.Bytes(), &got) != nil || got != *k {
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
	nl := &VMHostKey{Format: MachineFormat, PublicKey: "ssh-ed25519 AAAA", Fingerprint: "SHA256:x", Retired: true, Note: "no known_hosts line: …"}
	if err := printHostKey(&out, &errOut, nl, nil, false); err != nil || out.String() != "ssh-ed25519 AAAA\n" || errOut.String() != "note: no known_hosts line: …\n" {
		t.Errorf("no line: %q %q %v", out.String(), errOut.String(), err)
	}
	out.Reset()
	nr := &VMHostKey{Format: MachineFormat, PublicKey: "ssh-ed25519 AAAA", Fingerprint: "SHA256:x", Reason: "sshd did not reload"}
	got = VMHostKey{}
	if err := printHostKey(&out, nil, nr, errNotReloaded, true); !errors.Is(err, errNotReloaded) || json.Unmarshal(out.Bytes(), &got) != nil || got.Retired || got.Reason == "" {
		t.Errorf("not retired, json: %q %v", out.String(), err)
	}
	if !strings.Contains(out.String(), `"retired": false`) || strings.Contains(out.String(), "known_hosts_line") {
		t.Errorf("json fields: %s", out.String())
	}
}

// The P-384 key is read from its own line after the ed25519 one, when there is one; a line that
// holds no P-384 key leaves it out, a note saying why, the ed25519 key and the retirement standing.
func TestTheP384HostKeyIsReadWhenThere(t *testing.T) {
	t.Parallel()
	ed := "ssh-ed25519 " + testHostKeyBlob + " root@notes\n"
	for _, c := range []struct {
		name, out, p384, note string
	}{
		{"none", ed, "", ""},
		{"none, sshd not reloaded", ed + "\n" + sshdNotReloaded + "\n", "", ""},
		{"there", ed + "\necdsa-sha2-nistp384 " + testP384Blob + " \n", "ecdsa-sha2-nistp384 " + testP384Blob, ""},
		{"there, sshd not reloaded", ed + "\necdsa-sha2-nistp384 " + testP384Blob + "\n" + sshdNotReloaded + "\n", "ecdsa-sha2-nistp384 " + testP384Blob, ""},
		{"a P-256 key", ed + "\necdsa-sha2-nistp384 " + testP256Blob + "\n", "", `encoded type "ecdsa-sha2-nistp256"`},
		{"no key", ed + "\necdsa-sha2-nistp384\n", "", `it holds "ecdsa-sha2-nistp384"`},
		{"another type", ed + "\necdsa-sha2-nistp256 " + testP256Blob + "\n", "", `it holds "ecdsa-sha2-nistp256 `},
		{"other text", ed + "\n\nnot a key\n" + sshdNotReloaded + "\n", "", `it holds "not a key"`},
		{"not base64", ed + "\necdsa-sha2-nistp384 !!\n", "", "no P-384 key: the VM's /etc/ssh/ssh_host_ecdsa384_key.pub is not a P-384 public key"},
	} {
		k, err := hostKeyFrom([]byte(c.out), "notes-1", "", "")
		if err != nil || k.PublicKey != "ssh-ed25519 "+testHostKeyBlob || k.PublicKeyP384 != c.p384 || (c.p384 == "") != (k.KnownHostsLineP384 == "" && k.FingerprintP384 == "") ||
			(c.note == "") != (k.Note == "") || !strings.Contains(k.Note, c.note) || k.Retired == strings.Contains(c.out, sshdNotReloaded) {
			t.Errorf("%s: %+v %v", c.name, k, err)
		}
	}
	// The note joins one the host name gave.
	k, err := hostKeyFrom([]byte(ed+"\necdsa-sha2-nistp384\n"), "", "", "no known_hosts line: x")
	if err != nil || k.Note != "no known_hosts line: x; no P-384 key: the VM's "+ownP384Pub+" is not a P-384 public key (it holds \"ecdsa-sha2-nistp384\"); check it on the VM's console (`ssh-keygen -lf "+ownP384Pub+"`)" || k.KnownHostsLineP384 != "" {
		t.Errorf("%+v %v", k, err)
	}
	// The ed25519 key is the first line's: a P-384 key alone is no answer.
	if _, err := hostKeyFrom([]byte("ecdsa-sha2-nistp384 "+testP384Blob+"\n"+ed), "notes-1", "", ""); err == nil || !strings.Contains(err.Error(), "no ed25519 host key") {
		t.Errorf("P-384 first: %v", err)
	}
	if _, err := hostKeyFrom([]byte("ssh-ed25519 "+testP384Blob+"\n"), "notes-1", "", ""); err == nil {
		t.Error("an ed25519 line holding a P-384 key was taken")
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
	// run runs the steps; list is this boot's list of sshd's keys ("" for none written).
	var root string
	run := func(markDir, own, own384, list string) ([]byte, string, error) {
		root = t.TempDir()
		key, dropIn, retired := seedHostKeyFiles("notes")
		script := strings.Join(in.retireSeedKeyCommand(false, filepath.Join(root, "cos")), " ")
		for from, to := range map[string]string{
			"/etc/ssh/ssh_host_ed25519_key.pub":  filepath.Join(root, "own.pub"),
			"/etc/ssh/ssh_host_ecdsa384_key.pub": filepath.Join(root, "own384.pub"),
			hostKeysList("notes"):                filepath.Join(root, "list.conf"),
			dropIn:                               filepath.Join(root, "dropin.conf"),
			key:                                  filepath.Join(root, "seed-key"),
			retired:                              filepath.Join(root, markDir, "retired"),
			"systemctl":                          "true",
		} {
			script = strings.ReplaceAll(script, from, to)
		}
		for name, content := range map[string]string{"own.pub": own, "own384.pub": own384, "list.conf": list} {
			if content == "" && name != "own.pub" {
				continue
			}
			if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(root, "oem"), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sh", "-c", script)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		return out, stderr.String(), err
	}
	ed := "ssh-ed25519 " + testHostKeyBlob
	p384 := "ecdsa-sha2-nistp384 " + testP384Blob
	listed := "# x\nHostKey /etc/ssh/ssh_host_ed25519_key\nHostKey /etc/ssh/ssh_host_rsa_key\nHostKey /etc/ssh/ssh_host_ecdsa384_key\n"
	unlisted := "# x\nHostKey /etc/ssh/ssh_host_ed25519_key\nHostKey /etc/ssh/ssh_host_rsa_key\n"
	for _, c := range []struct {
		name, own, own384, list, p384 string
	}{
		{"an older bundle's VM: no P-384 key, no list", ed + "\n", "", "", ""},
		{"listed", ed + "\n", p384 + "\n", listed, p384},
		{"listed, a last line end missing", ed, p384, listed, p384},
		// A rollback to a bundle that writes no list: the key file stays, sshd does not serve it.
		{"no list", ed + "\n", p384 + "\n", "", ""},
		{"not listed", ed + "\n", p384 + "\n", unlisted, ""},
		// Listed, its file giving nothing: no key, a note saying why.
		{"listed, no file", ed + "\n", "", listed, ""},
	} {
		out, _, err := run("oem", c.own, c.own384, c.list)
		k, rerr := hostKeyFrom(out, "notes-1", "", "")
		note := c.name == "listed, no file"
		if err != nil || rerr != nil || k.PublicKey != ed || k.PublicKeyP384 != c.p384 || (k.Note != "") != note || !k.Retired ||
			note && !strings.Contains(k.Note, "it is empty or cannot be read, though sshd serves the key") {
			t.Errorf("%s: %q %v %+v %v", c.name, out, err, k, rerr)
		}
		if _, serr := os.Stat(filepath.Join(root, "oem", "retired")); serr != nil {
			t.Errorf("%s: not retired: %v", c.name, serr)
		}
	}
	if _, _, err := run("no-such-dir", ed+"\n", "", ""); err == nil {
		t.Error("a mark not written, yet the steps succeeded")
	}
	// No ed25519 key of the VM's to hand back (its file's first line no ed25519 key): nothing
	// changes, the one-time key kept, and host-key refuses naming the fix.
	for _, own := range []string{"", "\n", "\n" + ed + "\n", p384 + "\n", "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHxW\n", "ssh-ed25519 " + testP384Blob + "\n"} {
		out, _, err := run("oem", own, "", "")
		_, serr := os.Stat(filepath.Join(root, "oem", "retired"))
		_, rerr := hostKeyFrom(out, "notes-1", "notes-1: ", "")
		if err != nil || strings.TrimSpace(string(out)) != noOwnKeyMark || serr == nil || !isRefused(rerr) ||
			!strings.Contains(rerr.Error(), "notes-1: the VM's own ed25519 host key /etc/ssh/ssh_host_ed25519_key.pub holds no key") ||
			refusedFix(rerr) != "write it from the private key on the VM (`sudo sh -c 'ssh-keygen -y -f /etc/ssh/ssh_host_ed25519_key > /etc/ssh/ssh_host_ed25519_key.pub'`), then run it again" {
			t.Errorf("own %q: %q %v (mark: %v) %v", own, out, err, serr, rerr)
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
