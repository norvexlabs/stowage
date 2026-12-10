package install

import (
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/crypto/ssh"
)

// hostKeyTypes is the order of preference of SSH host key types: `host-key --json` and `vm seed
// --json` list the VM's keys in it (host_keys), a reader pins the first type it takes, and the
// seed's one-time key is of the first type. A type the VM serves that it does not name comes last.
var hostKeyTypes = []string{pinnedHostKeyType, ssh.KeyAlgoED25519, ssh.KeyAlgoRSA}

// pinnedHostKeyType is the type every pin of a VM is of, and seedHostKeyCurve its curve: the seed's
// one-time key's, the VM's own key host-key requires, and the operator's preferred SSH key.
const pinnedHostKeyType = ssh.KeyAlgoECDSA384

var seedHostKeyCurve = elliptic.P384()

// HostKey is one SSH host key as the machine interface gives it (host_keys): its type, its public
// key as a known_hosts line's key ("TYPE <base64>"), that line under the host name the run reached
// the VM by (absent when there is none, the document's note saying why), and its SHA256
// fingerprint as ssh prints it.
type HostKey struct {
	Type           string `json:"type"`
	PublicKey      string `json:"public_key"`
	KnownHostsLine string `json:"known_hosts_line,omitempty"`
	Fingerprint    string `json:"fingerprint"`
}

// hostKeyEntries is keys as host_keys entries, each line under alias (none when alias is ""), in
// hostKeyTypes' order.
func hostKeyEntries(keys []hostPub, alias string) []HostKey {
	out := make([]HostKey, 0, len(keys))
	for _, k := range keys {
		e := HostKey{Type: k.Type(), PublicKey: k.Key, Fingerprint: k.Fingerprint}
		if alias != "" {
			e.KnownHostsLine = alias + " " + k.Key
		}
		out = append(out, e)
	}
	slices.SortStableFunc(out, func(a, b HostKey) int { return cmp.Compare(typeRank(a.Type), typeRank(b.Type)) })
	return out
}

// typeRank is t's place in hostKeyTypes, past its end for a type it does not name.
func typeRank(t string) int {
	if i := slices.Index(hostKeyTypes, t); i >= 0 {
		return i
	}
	return len(hostKeyTypes)
}

// seedHostKey is a one-time SSH host key: the OpenSSH private key the VM's cloud-config carries,
// and its public key.
type seedHostKey struct {
	Private []byte
	hostPub
}

// newSeedHostKey generates a host key on seedHostKeyCurve, written in OpenSSH's private key format
// (unencrypted: sshd reads it unattended), comment its comment.
func newSeedHostKey(comment string) (*seedHostKey, error) {
	priv, err := ecdsa.GenerateKey(seedHostKeyCurve, rand.Reader)
	if err != nil {
		return nil, err
	}
	blk, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return nil, err
	}
	sp, err := ssh.NewPublicKey(&priv.PublicKey)
	if err != nil {
		return nil, err
	}
	return &seedHostKey{
		Private: pem.EncodeToMemory(blk),
		hostPub: hostPub{Key: strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))), Fingerprint: ssh.FingerprintSHA256(sp)},
	}, nil
}

// retireSeedKeyCommand is the command, run on the VM over SSH, that prints the public half of each
// host key this boot's list of sshd's keys names (hostKeysList), one per line (unreadableMark and
// the file for one it cannot read), then retires the one-time key: its file and drop-in removed,
// its retirement marked on the OEM partition, sshd reloaded. Unless that list names the VM's own
// P-384 key (ownP384) and its public half is one, it prints noOwnKeyMark alone and changes
// nothing, the one-time key kept: the key every reader pins would not replace it (an older bundle,
// a rollback's among them, or a key the bundle could not make). Run again, it prints the keys and
// changes nothing more.
// On Kairos's recovery system, or a live (installer) boot, it prints recoveryMark alone and
// changes nothing: their keys are not the active system's, and the mark would keep the active
// system from serving the one-time key. Its steps are retireSteps', under sudo or not; cos is
// the directory Kairos marks its boot's mode in (/run/cos).
func (in *Installer) retireSeedKeyCommand(sudo bool, cos string) []string {
	list := hostKeysList(in.R.Spec.Name)
	return []string{"if", "[", "-e", shellQuote(cos + "/recovery_mode"), "]", "||", "[", "-e", shellQuote(cos + "/live_mode"), "];", "then", "echo", recoveryMark + ";",
		"elif", "!", "grep", "-qxF", shellQuote("HostKey " + ownP384), list, "2>/dev/null", "||", "!", "head", "-n1", ownP384Pub, "2>/dev/null", "|", "ssh-keygen", "-l", "-f", "-", "2>/dev/null", "|", "grep", "-q", shellQuote("^384 .*(ECDSA)$") + ";", "then", "echo", noOwnKeyMark + ";", "else",
		"sed", "-n", shellQuote("s/^HostKey //p"), list, "|", "while", "read", "-r", "f;", "do", "head", "-n1", `"$f.pub"`, "2>/dev/null", "|", "grep", ".", "||", "echo", unreadableMark, `"$f";`, "done",
		"&&", retireStepsChecked(in.R.Spec.Name, sudo) + ";", "fi"}
}

// noOwnKeyMark is what retireSeedKeyCommand prints, changing nothing, when the VM does not serve
// its own P-384 key; unreadableMark starts the line of a key sshd serves whose public half gives
// nothing.
const (
	noOwnKeyMark   = "stowage-no-own-host-key"
	unreadableMark = "stowage-unreadable"
)

// hostKeysList is the list of sshd's host keys the OS bundle writes at each boot, of the key files
// /etc/ssh holds (files/usr/sbin/NAME-sshd-hostkeys).
func hostKeysList(name string) string { return "/run/" + name + "-sshd-hostkeys.conf" }

// ownP384 and ownP384Pub are the VM's own P-384 host key, which its bundle makes at its first boot
// (NAME-sshd-hostkeys.service), and its public half.
const (
	ownP384    = "/etc/ssh/ssh_host_ecdsa384_key"
	ownP384Pub = ownP384 + ".pub"
)

// recoveryMark is what retireSeedKeyCommand prints on a recovery or live boot.
const recoveryMark = "stowage-not-the-active-system"

// errNoOwnKey is ownHostKeys' error for a VM that does not serve its own P-384 key.
var errNoOwnKey = errors.New("the VM does not serve its own P-384 host key " + ownP384 + ", the type it is pinned by, so host-key does not retire the one-time key")

// errNotActive is ownHostKeys' error for a VM answering from its recovery or live system.
var errNotActive = errors.New("the VM answers from its recovery or live system: its first boot is not done, and the one-time key is kept")

// hostPub is one of the VM's host keys: "TYPE BASE64", and its SHA256 fingerprint as ssh prints it.
type hostPub struct{ Key, Fingerprint string }

// Type is the key's type, its first field.
func (k hostPub) Type() string { t, _, _ := strings.Cut(k.Key, " "); return t }

// ownHostKeys reads the VM's own host keys from what retireSeedKeyCommand printed, one per line
// (empty lines and sshdNotReloaded skipped). A P-384 key must be among them (none is an error); a
// line that is no public key is left out, notes saying why.
func ownHostKeys(out []byte) (keys []hostPub, notes []string, err error) {
	switch strings.TrimSpace(string(out)) {
	case recoveryMark:
		return nil, nil, errNotActive
	case noOwnKeyMark:
		return nil, nil, errNoOwnKey
	}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		switch {
		case len(f) == 0 || f[0] == sshdNotReloaded:
			continue
		case f[0] == unreadableMark:
			notes = append(notes, fmt.Sprintf("sshd serves %s, whose public half is empty or cannot be read: not listed", strings.Join(f[1:], " ")))
			continue
		}
		var k hostPub
		if len(f) >= 2 {
			k, err = parseHostPub(f[0], f[1])
		}
		if len(f) < 2 || err != nil {
			notes = append(notes, fmt.Sprintf("a host key sshd serves is not a public key (%q): not listed", strings.TrimSpace(line)))
			continue
		}
		keys = append(keys, k)
	}
	if !slices.ContainsFunc(keys, func(k hostPub) bool { return k.Type() == pinnedHostKeyType }) {
		return nil, nil, fmt.Errorf("no P-384 host key in %q", out)
	}
	return keys, notes, nil
}

// parseHostPub is the hostPub of a public key's type and base64 blob, refused unless the blob is a
// key of that type (the parser refuses a blob of another type).
func parseHostPub(typ, blob64 string) (hostPub, error) {
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(typ + " " + blob64))
	if err != nil {
		return hostPub{}, err
	}
	return hostPub{Key: typ + " " + blob64, Fingerprint: ssh.FingerprintSHA256(k)}, nil
}

// seedHostKeyNote tells the operator who sends the secrets the one-time host key to expect, and
// that the VM's own replaces it once the install is done and the VM rebooted.
func seedHostKeyNote(k *seedHostKey, addr string) string {
	if k == nil {
		return ""
	}
	return fmt.Sprintf("Until its install, the VM's SSH host key is a one-time key its cloud-config carries: ssh must show %s (ECDSA), or do not send the secrets. After the install and a reboot it serves its own: `ssh-keygen -R %s` then.\n", k.Fingerprint, addr)
}
