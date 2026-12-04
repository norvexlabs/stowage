package install

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/ssh"
)

// seedHostKey is a one-time SSH host key: the OpenSSH private key the VM's cloud-config carries,
// its public key as a known_hosts line's key ("ssh-ed25519 <base64>") and its SHA256 fingerprint
// as ssh prints it.
type seedHostKey struct {
	Private     []byte
	Public      string
	Fingerprint string
}

// newSeedHostKey generates an ed25519 host key, written in OpenSSH's private key format
// (unencrypted: sshd reads it unattended), comment its comment.
func newSeedHostKey(comment string) (*seedHostKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	blk, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return nil, err
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, err
	}
	return &seedHostKey{
		Private:     pem.EncodeToMemory(blk),
		Public:      strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))),
		Fingerprint: ssh.FingerprintSHA256(sp),
	}, nil
}

// retireSeedKeyCommand is the command, run on the VM over SSH, that prints the VM's own ed25519
// host key, then after an empty line its P-384 key (ownP384Pub) when this boot's list of sshd's
// keys names it (hostKeysList: an older bundle, a rollback's among them, lists none, and its sshd
// serves none), then retires the one-time key: its file and drop-in removed, its retirement marked
// on the OEM partition, sshd reloaded. When the ed25519 key file's first line is no ed25519 key it
// prints noOwnKeyMark alone and changes nothing, the one-time key kept: no key of the VM's would
// replace it. Run again, it prints the
// keys and changes nothing more.
// On Kairos's recovery system, or a live (installer) boot, it prints recoveryMark alone and
// changes nothing: their keys are not the active system's, and the mark would keep the active
// system from serving the one-time key. Its steps are retireSteps', under sudo or not; cos is
// the directory Kairos marks its boot's mode in (/run/cos).
func (in *Installer) retireSeedKeyCommand(sudo bool, cos string) []string {
	return []string{"if", "[", "-e", shellQuote(cos + "/recovery_mode"), "]", "||", "[", "-e", shellQuote(cos + "/live_mode"), "];", "then", "echo", recoveryMark + ";",
		"elif", "!", "head", "-n1", ownEd25519Pub, "2>/dev/null", "|", "ssh-keygen", "-l", "-f", "-", "2>/dev/null", "|", "grep", "-q", shellQuote("(ED25519)$") + ";", "then", "echo", noOwnKeyMark + ";", "else",
		"cat", ownEd25519Pub, "&&", "{", "echo;", "if", "grep", "-qxF", shellQuote("HostKey " + ownP384), hostKeysList(in.R.Spec.Name), "2>/dev/null;", "then", "grep", "-s", ".", ownP384Pub, "||", "echo", p384Unreadable + ";", "fi;", "}",
		"&&", retireStepsChecked(in.R.Spec.Name, sudo) + ";", "fi"}
}

// noOwnKeyMark is what retireSeedKeyCommand prints, changing nothing, when the VM's ed25519 public
// key file's first line is no ed25519 key; p384Unreadable stands for a P-384 public key file that
// gives nothing although sshd serves that key.
const (
	noOwnKeyMark   = "stowage-no-own-host-key"
	p384Unreadable = "stowage-p384-unreadable"
)

// hostKeysList is the list of sshd's host keys the OS bundle writes at each boot, of the key files
// /etc/ssh holds (files/usr/sbin/NAME-sshd-hostkeys).
func hostKeysList(name string) string { return "/run/" + name + "-sshd-hostkeys.conf" }

// ownEd25519Pub and ownP384Pub are the VM's own host keys' public halves: the system's ed25519
// key, and the P-384 key its bundle makes beside it (NAME-sshd-hostkeys.service).
const (
	ownEd25519Pub = "/etc/ssh/ssh_host_ed25519_key.pub"
	ownP384       = "/etc/ssh/ssh_host_ecdsa384_key"
	ownP384Pub    = ownP384 + ".pub"
)

// recoveryMark is what retireSeedKeyCommand prints on a recovery or live boot.
const recoveryMark = "stowage-not-the-active-system"

// errNoOwnKey is ownHostKey's error for a VM whose ed25519 public key file holds no key.
var errNoOwnKey = errors.New("the VM's own ed25519 host key " + ownEd25519Pub + " holds no key, so none would replace the one-time key, which is kept")

// errNotActive is ownHostKey's error for a VM answering from its recovery or live system.
var errNotActive = errors.New("the VM answers from its recovery or live system: its first boot is not done, and the one-time key is kept")

// hostPub is one of the VM's host keys: "TYPE BASE64", and its SHA256 fingerprint as ssh prints it.
type hostPub struct{ Key, Fingerprint string }

// ownHostKey reads the VM's own host keys from what retireSeedKeyCommand printed: its ed25519 key,
// on the first line (none is an error), and its P-384 key, the first later line that is neither
// empty nor sshdNotReloaded, when there is one; badP384 says why that line is not a P-384 public
// key (the key then left out).
func ownHostKey(out []byte) (ed, p384 hostPub, badP384, err error) {
	switch strings.TrimSpace(string(out)) {
	case recoveryMark:
		return hostPub{}, hostPub{}, nil, errNotActive
	case noOwnKeyMark:
		return hostPub{}, hostPub{}, nil, errNoOwnKey
	}
	first, rest, _ := strings.Cut(string(out), "\n")
	f := strings.Fields(first)
	if len(f) < 2 || f[0] != ssh.KeyAlgoED25519 {
		return hostPub{}, hostPub{}, nil, fmt.Errorf("no ed25519 host key in %q", out)
	}
	if ed, err = parseHostPub(f[0], f[1]); err != nil {
		return hostPub{}, hostPub{}, nil, err
	}
	for line := range strings.Lines(rest) {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] == sshdNotReloaded {
			continue
		}
		if f[0] == p384Unreadable {
			return ed, hostPub{}, errors.New("it is empty or cannot be read, though sshd serves the key"), nil
		}
		if len(f) < 2 || f[0] != ssh.KeyAlgoECDSA384 {
			return ed, hostPub{}, fmt.Errorf("it holds %q", strings.TrimSpace(line)), nil
		}
		p384, badP384 = parseHostPub(f[0], f[1])
		return ed, p384, badP384, nil
	}
	return ed, hostPub{}, nil, nil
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
	return fmt.Sprintf("Until its install, the VM's SSH host key is a one-time key its cloud-config carries: ssh must show %s (ED25519), or do not send the secrets. After the install and a reboot it serves its own: `ssh-keygen -R %s` then.\n", k.Fingerprint, addr)
}
