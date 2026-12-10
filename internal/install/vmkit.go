package install

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/crypto/ssh"

	"github.com/norvexlabs/stowage/internal/kit"
)

// vmLink reaches a VM over SSH: as user with the key next to pub, at addr, checked strictly
// against the one host key the file known holds under alias, the line --known-hosts-line gave. ssh
// refuses another key.
type vmLink struct {
	ssh             Tool
	user, pub, addr string
	known, alias    string
	// line is the known_hosts line --known-hosts-line gave, as givenKnownHosts wrote it.
	line string
	// probed is set once ssh here took the link's options (probe); noKnownHostsCommand once it
	// did not know KnownHostsCommand, which it then never runs (before OpenSSH 8.5).
	probed, noKnownHostsCommand bool
}

// VMReach names a VM and how SSH reaches it: vm create's defaults, the host name. KnownHostsLine,
// required, is the VM's host key as a known_hosts line: Stowage keeps no record of a VM.
type VMReach struct {
	Host                  string
	User, SSHKey, Address string
	KnownHostsLine        string
}

// link is the SSH link to the VM r names, the one way this machine reaches a VM over SSH: refused
// before any connection without the VM's host key (--known-hosts-line).
func (in *Installer) link(r VMReach) (*vmLink, error) {
	o := &in.O
	if err := checkHostname(r.Host); err != nil {
		return nil, err
	}
	if r.KnownHostsLine == "" {
		return nil, refuse("give --known-hosts-line the VM's host key as one known_hosts line: `vm seed --json`'s host_keys' known_hosts_line until the VM's install retires that one-time key, then the VM's own, which `vm host-key --json` prints (host_keys' first known_hosts_line), or read on its console (`cat "+ownP384Pub+"`, the address put before the key)",
			"%s: the VM's host key is not known: --known-hosts-line gives it", r.Host)
	}
	if o.SSH == nil {
		return nil, errors.New("ssh is not available to this run")
	}
	l := &vmLink{ssh: o.SSH, user: cmp.Or(r.User, defaultUser(o.getenv)), pub: r.SSHKey, addr: cmp.Or(r.Address, r.Host)}
	if l.pub == "" {
		var passed string
		if l.pub, passed = defaultKey(o.getenv("HOME")); passed != "" {
			o.logf("%s", passed)
		}
	}
	if err := checkUser(l.user); err != nil {
		return nil, fmt.Errorf("--user %s: %w", l.user, err)
	}
	if err := checkLinkKey(r.SSHKey); err != nil {
		return nil, err
	}
	if strings.HasPrefix(l.addr, "-") || strings.ContainsAny(l.addr, " \t\r\n%@\"'\\") {
		return nil, fmt.Errorf("--host %q: a host name or an address", l.addr)
	}
	var err error
	if l.known, l.alias, l.line, err = o.givenKnownHosts(in.R.Spec.Name, r.KnownHostsLine); err != nil {
		return nil, err
	}
	return l, nil
}

// knownHostName is the host field --known-hosts-line takes: one plain name or address, never a
// pattern, a hashed name, a list or a [host]:port.
var knownHostName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,252}$`)

// givenKnownHosts checks line, the one known_hosts line --known-hosts-line gives — a host name and
// a public key, no marker — and writes it, the name lower-cased as ssh matches it, into a file of
// its own: $XDG_STATE_HOME/<name>/known-hosts/<its digest>, written whole, so a run giving the
// same line meets the same file. alias is the line's host name, which ssh looks the key up by;
// written the line written, without its line end.
func (o *Options) givenKnownHosts(name, line string) (file, alias, written string, err error) {
	// One line end is taken off, a Windows one (CRLF) too.
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if strings.ContainsAny(line, "\r\n") {
		return "", "", "", errors.New("--known-hosts-line: one line")
	}
	marker, hosts, key, _, _, err := ssh.ParseKnownHosts([]byte(line))
	switch {
	case err != nil:
		return "", "", "", fmt.Errorf("--known-hosts-line: not a known_hosts line (HOST KEYTYPE BASE64): %w", err)
	case marker != "":
		return "", "", "", fmt.Errorf("--known-hosts-line: a host key, not a @%s line", marker)
	case len(hosts) != 1 || !knownHostName.MatchString(hosts[0]):
		return "", "", "", fmt.Errorf("--known-hosts-line: its host field %q is not one host name or address (no pattern, list, hashed name or [host]:port)", strings.Join(hosts, ","))
	}
	alias = strings.ToLower(hosts[0])
	text := alias + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + "\n"
	base, err := o.xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state"), "the VM's host key")
	if err != nil {
		return "", "", "", err
	}
	dir := filepath.Join(base, name, "known-hosts")
	if err := sshPathOK(dir); err != nil {
		return "", "", "", fmt.Errorf("%w (set XDG_STATE_HOME elsewhere)", err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", "", err
	}
	sum := sha256.Sum256([]byte(text))
	file = filepath.Join(dir, hex.EncodeToString(sum[:16]))
	if err := writeAtomic(file, strings.NewReader(text), 0o600, nil); err != nil {
		return "", "", "", err
	}
	return file, alias, strings.TrimSuffix(text, "\n"), nil
}

// args are ssh's arguments running command on the VM; ssh joins command's words for the VM's
// shell, so each word is a constant or quoted.
func (l *vmLink) args(command ...string) []string {
	args := sshArgsChecking("yes", l.alias, l.known, l.user, l.addr, l.pub, command...)
	if l.noKnownHostsCommand {
		args = withoutKnownHostsCommand(args)
	}
	return args
}

// run runs command on the VM, its output returned.
func (l *vmLink) run(ctx context.Context, command ...string) ([]byte, error) {
	return l.do(ctx, Cmd{}, command...)
}

// do runs command on the VM with c's input and outputs, once probe has passed on this link: its
// arguments are made after the probe, which may leave an option out.
func (l *vmLink) do(ctx context.Context, c Cmd, command ...string) ([]byte, error) {
	if err := l.probe(ctx); err != nil {
		return nil, err
	}
	c.Args = l.args(command...)
	return l.ssh.Run(ctx, c)
}

// probe has ssh read the link's options without connecting (ssh -G), once a link. An ssh that does
// not know KnownHostsCommand (before OpenSSH 8.5) runs none, so the option is left out for it; any
// other option ssh does not read refuses the run here, naming the fix, before a run whose failure
// would read as the VM's, or as no answer.
func (l *vmLink) probe(ctx context.Context) error {
	if l.probed {
		return nil
	}
	read := func() error {
		_, err := l.ssh.Run(ctx, Cmd{Args: append([]string{"-G"}, l.args("true")...)})
		return err
	}
	err := read()
	if err != nil && ctx.Err() == nil && !l.noKnownHostsCommand && strings.Contains(strings.ToLower(err.Error()), "bad configuration option: knownhostscommand") {
		l.noKnownHostsCommand = true
		err = read()
	}
	switch {
	case err == nil:
		l.probed = true
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, exec.ErrNotFound):
		return fmt.Errorf("ssh is not installed on this machine, and the VM is reached over SSH: %w", err)
	}
	return refuse("fix what ssh says: its configuration (~/.ssh/config, /etc/ssh/ssh_config) or an ssh too old for these options, then run the same command again",
		"this machine's ssh does not read the options that make the VM's pinned host key the only one it trusts (%v)", err)
}

// try runs `sudo -n <ctl> --help` on the VM: the link as strict as a run's, and the very sudo
// each run's command takes (a sudoers rule naming the ctl alone included), before anything is
// asked.
func (l *vmLink) try(ctx context.Context, ctl string) error {
	// Probed here, not through run alone: its refusal is returned as it is, not as the VM's.
	if err := l.probe(ctx); err != nil {
		return err
	}
	if _, err := l.run(ctx, "sudo", "-n", shellQuote(ctl), "--help"); err != nil {
		return fmt.Errorf("%s does not answer over SSH, or does not run sudo without a password: %w (--host, --user and --ssh-key reach it, and "+defaultKeyHint+"; its key is the one in %s, which --known-hosts-line gave; or its sudoers does not let the user run `%s` without a password)", l.at(), err, l.known, ctl)
	}
	return nil
}

// command is the ssh command line running command over this link, as a shell takes it: what a
// message tells the operator to run.
func (l *vmLink) command(command ...string) string { return sshCommandLine(l.args(command...)) }

// at names the VM as an ssh destination, in messages.
func (l *vmLink) at() string { return l.user + "@" + l.addr }

// checkLinkKey refuses a given --ssh-key ssh would not log in with: ssh is given the private key
// beside a public key file (its name without .pub), so a path that is not a .pub, or one with
// neither file, would leave ssh to its default keys, which the VM need not admit.
func checkLinkKey(key string) error {
	if key == "" {
		return nil
	}
	pub := expandHome(key)
	// ssh expands % tokens and ${…} in -i's path: a key there would be another file.
	if i := strings.IndexAny(pub, "%$"); i >= 0 {
		return refuse("give --ssh-key a key in a path without % or $",
			"--ssh-key %s: ssh reads %q in a key's path", key, pub[i])
	}
	priv, ok := strings.CutSuffix(pub, ".pub")
	if !ok {
		fix := "give --ssh-key the public key file (.pub) of a key this machine holds, its private key beside it"
		if _, err := os.Stat(pub); err == nil {
			fix = "give --ssh-key " + key + ".pub (ssh logs in with " + key + ", beside it; the .pub need not exist)"
		}
		return refuse(fix, "--ssh-key %s: not a public key file (.pub): ssh logs in with the private key beside it", key)
	}
	for _, f := range []string{priv, pub} {
		if _, err := os.Stat(f); err == nil {
			return nil
		}
	}
	return refuse("give --ssh-key the public key file of a key this machine holds",
		"--ssh-key %s: neither it nor %s exists", key, priv)
}

// reachFlags are --user, --ssh-key, --host and --known-hosts-line: how SSH reaches a VM, as every
// verb that does takes them.
func reachFlags(f *pflag.FlagSet, user, key, host, known *string) {
	f.StringVar(user, "user", "", "the VM's administrator, who logs in over SSH (default: your user name, else sysadmin)")
	f.StringVar(key, "ssh-key", "", "the administrator's SSH public key file (default: ~/.ssh/id_ecdsa.pub when it is P-384, else id_ed25519.pub, else id_rsa.pub)")
	f.StringVar(host, "host", "", "the name or address the VM answers at (default: HOSTNAME)")
	f.StringVar(known, "known-hosts-line", "", "required: the VM's SSH host key as one known_hosts line, HOST KEYTYPE BASE64 — `vm seed --json`'s host_keys known_hosts_line until the install retires that one-time key, then `vm host-key --json`'s first: that key alone is accepted")
}

// exitCoder is an error carrying the exit status of the program that failed (exec's ExitError).
type exitCoder interface{ ExitCode() int }

// sshKitVerbs run a handoff on the VM reach names, over SSH: create through the VM's
// `kit create --json`, the request on standard input (its answers never on a command line, which
// the VM's process list and journal show), the kit coming back to this machine alone; check
// through the VM's `kit check`, its status read as it exits there.
func (in *Installer) sshKitVerbs(reach *VMReach, stderr io.Writer, prepare func() error) kitVerbs {
	ctl := in.R.Ctl()
	// One link a run, made at its first use: prepare runs once.
	var link *vmLink
	connect := func() (*vmLink, error) {
		if link != nil {
			return link, nil
		}
		if err := prepare(); err != nil {
			return nil, err
		}
		l, err := in.link(*reach)
		link = l
		return l, err
	}
	return kitVerbs{
		host: &reach.Host,
		flags: func(c *cobra.Command) {
			reachFlags(c.Flags(), &reach.User, &reach.SSHKey, &reach.Address, &reach.KnownHostsLine)
		},
		// The link, tried before anything is asked: ssh itself, as strict as the run's, so a VM it
		// cannot reach, or whose recorded key it refuses, costs no answer.
		precheck: func(cmd *cobra.Command) error {
			l, err := connect()
			if err == nil {
				err = l.try(cmd.Context(), ctl)
			}
			return err
		},
		create: func(cmd *cobra.Command, req KitRequest) (*IssuedKit, error) {
			l, err := connect()
			if err != nil {
				return nil, err
			}
			body, err := json.Marshal(req)
			if err != nil {
				return nil, err
			}
			var out bytes.Buffer
			in.O.logf("running the handoff %s on %s", req.Handoff, l.at())
			_, err = l.do(cmd.Context(), Cmd{Stdin: bytes.NewReader(body), Stdout: &limitedWriter{w: &out, n: maxKitAnswer + 1}, Stream: stderr}, "sudo", shellQuote(ctl), "kit", "create", shellQuote(req.Handoff), "--json")
			if err != nil {
				return nil, fmt.Errorf("%s: %s kit create: %w; if its run went that far, what it issued is lost: the project's script decides whether it can be issued again", l.at(), ctl, err)
			}
			// Not strict: the run already happened, and a newer VM's answer may carry a field this
			// release does not know, which must not cost the kit.
			var issued IssuedKit
			if out.Len() > maxKitAnswer {
				err = fmt.Errorf("more than %d bytes", maxKitAnswer)
			}
			dec := json.NewDecoder(&out)
			if err == nil {
				err = dec.Decode(&issued)
			}
			if err != nil || issued.Kit == "" || issued.Code == "" {
				if err == nil {
					err = errors.New("no kit or no code")
				}
				return nil, fmt.Errorf("%s: what %s kit create --json answered does not read (%v); what the handoff issued is lost: the project's script decides whether it can be issued again", l.at(), ctl, err)
			}
			return &issued, nil
		},
		check: func(cmd *cobra.Command, handoff, instance string) (int, error) {
			l, err := connect()
			if err != nil {
				return 0, err
			}
			// Its verdict line is this run's to print: the VM's stdout is read, not shown, its stderr
			// shown. A status the VM's check gives counts only with the verdict it prints: sudo or
			// ssh failing exit 1 or 255 too, and that is no answer, never not proven.
			var out bytes.Buffer
			_, err = l.do(cmd.Context(), Cmd{Stdout: &limitedWriter{w: &out, n: maxKitVerdict}, Stream: stderr}, "sudo", shellQuote(ctl), "kit", "check", shellQuote(handoff), shellQuote(instance))
			said := func(verdict string) bool {
				return slices.Contains(strings.Split(out.String(), "\n"), handoff+" "+instance+": "+verdict)
			}
			var ec exitCoder
			switch {
			case err == nil && said("proven"):
				return KitProven, nil
			case errors.As(err, &ec) && ec.ExitCode() == 1:
				if code, ok := notProven(out.String(), handoff, instance); ok {
					return code, nil
				}
			case errors.As(err, &ec) && ec.ExitCode() == KitUnknown && said("unknown"):
				return KitUnknown, nil
			case err == nil:
				err = errors.New("it exited 0 without saying proven")
			}
			return 0, fmt.Errorf("%s: %s kit check: %w", l.at(), ctl, err)
		},
	}
}

// notProven reads the VM's `kit check` verdict of not proven for handoff and instance in out: the
// status its check exited with, as it says it (1 when it names none it reads). ok is false
// without that verdict.
func notProven(out, handoff, instance string) (int, bool) {
	prefix := handoff + " " + instance + ": not proven"
	for l := range strings.Lines(out) {
		rest, found := strings.CutPrefix(strings.TrimSuffix(l, "\n"), prefix)
		if !found {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rest, " (its check, or starting it, exited "), ")"))
		if err != nil || n <= 0 || n == KitUnknown {
			return 1, true
		}
		return n, true
	}
	return 0, false
}

// maxKitVerdict bounds what `vm kit check` reads of the VM's `kit check`: its verdict line.
const maxKitVerdict = 64 << 10

// limitedWriter keeps the first n bytes written to w and drops the rest, never failing a write.
type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if k := min(len(p), l.n); k > 0 {
		_, _ = l.w.Write(p[:k])
		l.n -= k
	}
	return len(p), nil
}

// maxKitAnswer bounds what `kit create --json` answers: the kit (kit.MaxSize), its code and the
// run's log (cut at maxKitLog), each byte JSON-escaped at worst to six (\u00XX, \ufffd).
const maxKitAnswer = 6*(kit.MaxSize+maxKitLog) + 64<<10

// vmKitCommand is `vm kit`, for a project that declares a handoff: create and check run on the VM
// over SSH, take gives the VM's install a kit opened here.
// o is the command's own Options, whose writers are set while the tree is built (in.O is set from
// it by prepare, at a run).
func (in *Installer) vmKitCommand(o *Options, prepare func() error, terminal func(bool) Prompter) *cobra.Command {
	reach := &VMReach{}
	k := kitCommand(in.R, o.Out, o.Log, terminal, in.sshKitVerbs(reach, o.Log, prepare))
	if k == nil {
		return nil
	}
	k.Short = "Issue a handoff kit on a VM `vm create` made, over SSH, or check one issued there, or give its install a kit"
	var take VMKitTake
	var noInput, accessible bool
	c := &cobra.Command{
		Use:   "take HOSTNAME FILE|-",
		Short: "Open a kit here, with its code, and give what it holds to the VM's install over SSH (`install --given -` there)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := prepare(); err != nil {
				return err
			}
			take.Host, take.Kit = args[0], args[1]
			var prompt Prompter
			if !noInput {
				prompt = terminal(accessible)
			}
			return in.TakeKitVM(cmd.Context(), &take, cmd.InOrStdin(), prompt, time.Now())
		},
	}
	f := c.Flags()
	f.Var(pathFlag{&take.CodeFile}, "kit-code-file", "the file holding the kit's code (default: "+KitCodeVar+", else asked on a terminal)")
	reachFlags(f, &take.User, &take.SSHKey, &take.Address, &take.KnownHostsLine)
	f.BoolVar(&noInput, "no-input", false, "never ask: the code comes from --kit-code-file or "+KitCodeVar)
	f.BoolVar(&accessible, "accessible", false, "ask with plain line prompts (screen readers); also when ACCESSIBLE is set or TERM=dumb")
	k.AddCommand(c)
	return k
}

// VMKitTake is `vm kit take`: the kit file (or - for standard input) and its code's file.
type VMKitTake struct {
	VMReach
	Kit, CodeFile string
}

// TakeKitVM opens a kit on this machine and gives what it holds to the VM's install over SSH, on
// standard input, as `install --kit` takes a first install's: the code never leaves this
// machine, and the VM's install checks each input as `install --given` does (an input of another
// shape left out and said there, one it does not declare refused).
func (in *Installer) TakeKitVM(ctx context.Context, t *VMKitTake, stdin io.Reader, prompt Prompter, now time.Time) error {
	o := &in.O
	l, err := in.link(t.VMReach)
	if err == nil {
		err = l.try(ctx, in.R.Ctl()) // before the code is asked
	}
	if err != nil {
		return err
	}
	g, err := in.openKit(ctx, t.Kit, t.CodeFile, stdin, prompt, now)
	if err != nil {
		return err
	}
	raw, err := marshalGiven(g)
	if err != nil {
		return err
	}
	ctl := in.R.Ctl()
	o.logf("installing on %s over SSH with %s", l.at(), g.names())
	if _, err := l.do(ctx, Cmd{Stdin: bytes.NewReader(raw), Stream: o.Log}, "sudo", shellQuote(ctl), "install", "--given", "-", "--no-input"); err != nil {
		return fmt.Errorf("%s: the install over SSH: %w; `%s` tells where it stopped, and the same `vm kit take` command, with the same flags, gives the kit again", l.at(), err, l.command("sudo", shellQuote(ctl), "status"))
	}
	return nil
}
