package install

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// xdgDir is the XDG base directory env names, else home's def; a relative value is ignored, as
// the XDG spec says.
func (o *Options) xdgDir(env, def, what string) (string, error) {
	if base := o.getenv(env); filepath.IsAbs(base) {
		return base, nil
	}
	if home := o.getenv("HOME"); filepath.IsAbs(home) {
		return filepath.Join(home, def), nil
	}
	return "", fmt.Errorf("neither %s nor HOME is an absolute path: where %s goes", env, what)
}

// sshPathOK refuses a directory ssh would misread in a known hosts file's path, with its escapes and
// % tokens.
func sshPathOK(dir string) error {
	if strings.ContainsAny(dir, `%\"`) {
		return fmt.Errorf("%s: a path ssh reads cannot hold %%, \\ or \"", dir)
	}
	return nil
}

// sshArgsChecking are ssh's arguments to run command on the VM at addr as user: in batch mode (no
// prompt), with the private key next to the public one given when there is one, else the agent's
// key of that public one alone (ssh's other keys would spend the VM's few authentication tries),
// and StrictHostKeyChecking set to checking. The VM's key is the file known's alone: the
// operator's global known hosts are never read, and a key ssh records is written in the clear
// (HashKnownHosts=no), which the operator can read and check. No other source of trust is taken:
// no known-hosts command, no SSHFP record in DNS, no key the server offers to rotate in, no address
// check against another file, and no multiplexed connection another ssh opened and checked against
// other files.
//
// alias is the name the VM's key has in known (HostKeyAlias): every link names it, so ssh never
// looks the key up under its own idea of the host (an ssh_config HostName or Port).
func sshArgsChecking(checking, alias, known, user, addr, pubKey string, command ...string) []string {
	// Quoted: ssh splits an option's value at white space, into several files.
	args := []string{"-o", "HostKeyAlias=" + alias, "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", "-o", "StrictHostKeyChecking=" + checking,
		"-o", `UserKnownHostsFile="` + known + `"`, "-o", "GlobalKnownHostsFile=/dev/null", "-o", "HashKnownHosts=no",
		"-o", "KnownHostsCommand=none", "-o", "CheckHostIP=no", "-o", "UpdateHostKeys=no", "-o", "VerifyHostKeyDNS=no",
		"-o", "ControlMaster=no", "-o", "ControlPath=none"}
	pub := expandHome(pubKey)
	if priv, ok := strings.CutSuffix(pub, ".pub"); ok {
		if _, err := os.Stat(priv); err == nil {
			args = append(args, "-i", priv, "-o", "IdentitiesOnly=yes")
		} else if _, err := os.Stat(pub); err == nil {
			args = append(args, "-i", pub, "-o", "IdentitiesOnly=yes")
		}
	}
	return append(append(args, user+"@"+addr, "--"), command...)
}

// withoutKnownHostsCommand is args without -o KnownHostsCommand=none among ssh's options (before
// "--": the command's words are kept as they are), for an ssh that does not know the option
// (before OpenSSH 8.5) and so runs no known-hosts command.
func withoutKnownHostsCommand(args []string) []string {
	out := make([]string, 0, len(args))
	for n := 0; n < len(args); n++ {
		if args[n] == "--" {
			return append(out, args[n:]...)
		}
		if args[n] == "-o" && n+1 < len(args) && args[n+1] == "KnownHostsCommand=none" {
			n++
			continue
		}
		out = append(out, args[n])
	}
	return out
}

// seedHostAlias is the name a pinned known_hosts file gives the VM's one-time host key.
const seedHostAlias = "vm-seed-host-key"

// pinnedSSHArgs are ssh's arguments with the VM's host key checked against the file pin's alone
// (its line names seedHostAlias): ssh refuses any other, never adding one.
func pinnedSSHArgs(pin, user, addr, pubKey string, command ...string) []string {
	return sshArgsChecking("yes", seedHostAlias, pin, user, addr, pubKey, command...)
}
