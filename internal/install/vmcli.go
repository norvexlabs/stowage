package install

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/ui"
)

// The verbs `<short>-stow` takes on a VM, where the OS bundle carries it.
const (
	bootCmd         = "boot"
	bootRollbackCmd = "boot-rollback"
	hostdCmd        = "hostd"
	healthGateCmd   = "health-gate"
)

// bootLockWait is how long the boot waits for an operator's run (a service action, a provision)
// to release the install.
const bootLockWait = 10 * time.Minute

// vmCommand is the command line of the <short>-stow an OS bundle carries: the first install and the
// boot run as root on the VM; every other verb asks the host daemon, which root and the admin
// group reach.
// times are the client's clocks (tests shorten them; zero is the real ones).
func vmCommand(r *Release, self string, stdout, stderr io.Writer, terminal func(accessible bool) Prompter, times clientTimes) *cobra.Command {
	name := r.Spec.Name
	o := Options{Out: stdout, Log: stderr, term: newRunTerm(stderr), Docker: ExecTool{Bin: "docker"}, Self: self, Dir: VMDir(name), Offline: true, Preloaded: true,
		Firewall: PortRules, HostsFile: VMHostsFile(name), Host: HostTool{}, Tune: vmTune(r.Ctl()), TunedAtBoot: true}
	if _, err := os.Stat("/proc/self/exe"); err == nil {
		o.SelfExe = "/proc/self/exe"
	}
	in := &Installer{R: r}
	var ports, sets, setFiles, domains []string
	var answers, secretsFile string
	var given givenFlags
	var noInput, accessible, asJSON bool
	// resultJSON: install, upgrade and rollback print their Result alone on standard output
	// (--json); prepared: prepare gave in the run's options.
	var resultJSON, prepared bool
	var group, issueDir string
	socket := Socket(name)
	prepare := func() error {
		var err error
		if o.Ports, err = parsePorts(ports); err != nil {
			return err
		}
		if o.Set, err = parseSets(sets); err != nil {
			return err
		}
		if err = addSetFiles(o.Set, setFiles); err != nil {
			return err
		}
		if o.Domains, err = parseDomains(domains); err != nil {
			return err
		}
		if answers != "" {
			if err = o.readAnswersFile(answers, true); err != nil {
				return err
			}
		}
		in.O = o
		prepared = true
		if resultJSON {
			in.O.toMachine()
		}
		return nil
	}
	resultFlag := func(cmd *cobra.Command) {
		cmd.Flags().BoolVar(&resultJSON, "json", false, "print the run's result as one JSON object at its end, for a program; what the run prints otherwise goes to standard error")
	}
	c := &hostClient{http: socketClient(&socket), out: stdout, clientTimes: times, ctl: r.Ctl(), runsBackups: providers.RunsBackups(r.Spec)}
	// vmVerb makes cmd run its PreRunE, then run, and end on c.result: under --json every outcome,
	// a PreRunE's refusal included, prints one Result. run tells whether there was nothing to do.
	vmVerb := func(cmd *cobra.Command, run func(ctx context.Context) (nothing bool, err error)) {
		var nothing bool
		cmd.RunE = func(cmd *cobra.Command, _ []string) (err error) {
			nothing, err = run(cmd.Context())
			return err
		}
		endsOn(cmd, func(cmd *cobra.Command, err error) error {
			return c.result(cmd.Context(), resultJSON, stderr, err, nothing)
		})
	}
	root := &cobra.Command{
		Use:           c.ctl,
		Short:         fmt.Sprintf("Manage %s on this VM (its OS carries %s, revision %d)", name, r.Manifest.ProjectVersion, r.Manifest.Revision),
		Version:       r.versionLine(),
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.SetOut(stdout) // --version, as every verb's output
	root.PersistentFlags().StringVar(&socket, "socket", socket, "the host daemon's socket")
	_ = root.PersistentFlags().MarkHidden("socket")
	dirFlag := func(cmd *cobra.Command) {
		cmd.Flags().StringVar(&o.Dir, "dir", o.Dir, "the install directory")
		_ = cmd.Flags().MarkHidden("dir")
	}
	settingsFlag := func(cmd *cobra.Command) {
		cmd.Flags().StringVar(&o.Settings, "settings", SettingsFile(name), "the settings file a first install takes its values from")
		_ = cmd.Flags().MarkHidden("settings")
	}

	install := &cobra.Command{
		Use:   "install",
		Short: fmt.Sprintf("Install %s %s on this VM from the images its OS carries (as root)", name, r.Manifest.ProjectVersion),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			if given.any() && secretsFile != "" {
				return refuse("give --secrets or "+given.name()+", not both", "--secrets restores an install, %s gives a new one its secret inputs and TLS material: give one", given.name())
			}
			var prompt Prompter
			if !noInput {
				prompt = terminal(accessible)
			}
			if err := given.take(cmd.Context(), in, cmd.InOrStdin(), prompt, time.Now(), func(g *Given, flag string) error {
				return in.useGiven(g, flag, in.shape())
			}); err != nil {
				return err
			}
			if ch := in.O.Channel; ch != "" && !lint.ChannelName(ch) {
				return fmt.Errorf("--channel %q is not a channel name", ch)
			}
			if secretsFile != "" {
				if in.O.NewSecrets {
					return errors.New("--secrets gives the secrets, --new-secrets generates them: give one")
				}
				var err error
				if in.O.Secrets, err = readSecretsArg(secretsFile, cmd.InOrStdin()); err != nil {
					return err
				}
			}
			if err := in.vmInstallReady(cmd.Context(), os.Geteuid(), dirWritable); err != nil {
				return err
			}
			flagChannel := in.O.Channel
			if err := in.withSettings(); err != nil {
				return err
			}
			if err := in.checkInstallChannel(cmd.Context(), flagChannel); err != nil {
				return err
			}
			in.O.Prompt = prompt
			in.O.Cert, in.O.Key, in.O.CA, in.O.ClientCA = expandHome(in.O.Cert), expandHome(in.O.Key), expandHome(in.O.CA), expandHome(in.O.ClientCA)
			in.O.ACMECARoot = expandHome(in.O.ACMECARoot)
			if err := in.Install(cmd.Context()); err != nil {
				return err
			}
			in.retune(cmd.Context(), vmTune(r.Ctl()), stderr)
			in.Finished(cmd.Context(), onVM)
			return nil
		},
	}
	f := install.Flags()
	f.StringSliceVar(&ports, "ports", nil, "a route's port, route=port (loopback mode; on an installed VM, changes it)")
	f.StringVar(&o.Address, "address", "", "loopback address the ports bind to, default 127.0.0.1 (or ::1)")
	ipv6Flag(f, &o.IPv6, "IPv6 on the stack's network, so the front's IPv6 clients keep their address; --ipv6=false turns it off (default: the cloud-config's, `vm create --ipv6`; on an installed VM, changes it)")
	tuneProfileFlag(f, &o.TuneProfile, "the VM's tuning profile over the release's tune.profile ("+r.Spec.TuneProfile()+"): default or network; release follows the release's again (default: the cloud-config's, `vm create --tune-profile`; on an installed VM, changes it: a higher profile applies at once, a lower one at the next reboot)")
	f.StringVar(&o.TLS, "tls", "", tlsHelp(in))
	f.StringSliceVar(&domains, "domains", nil, "a route's domain, route=host: HTTPS (on an installed VM, changes it)")
	f.StringVar(&o.Cert, "cert", "", "--tls byo: the certificate chain, PEM, copied into the install")
	f.StringVar(&o.Key, "key", "", "--tls byo: the certificate's private key, PEM, copied into the install")
	if r.Spec.Front.PublishCA != nil {
		f.StringVar(&o.CA, "ca", "", "--tls byo: the CA the certificate chains to, PEM, published to the stack (none: no CA)")
	}
	if len(clientAuthRoutes(r.Spec)) > 0 {
		f.StringVar(&o.ClientCA, "client-ca", "", "the CA, PEM, the client certificates of the routes with client_auth chain to, copied into the install (on an installed VM, replaces it; none removes it)")
	}
	acmeCAFlags(f, r.Spec, &o, "an installed VM's re-run")
	f.IntVar(&o.HTTPPort, "http-port", 0, "the host port a TLS front serves HTTP on (default the project's front.http_port, else 80; on an installed VM, changes it)")
	f.IntVar(&o.HTTPSPort, "https-port", 0, "the host port a TLS front serves HTTPS on (default the project's front.https_port, else 443; on an installed VM, changes it)")
	f.StringVar(&o.Channel, "channel", "", "the channel `updates` and `upgrade` follow")
	hideFrontFlags(f, r.Spec, frontFlagNames)
	f.BoolVar(&o.DryRun, "dry-run", false, "check, print what would be written (secrets redacted), write nothing")
	f.StringArrayVar(&sets, "set", nil, "an input, KEY=VALUE (repeatable; on an installed VM, changes the recorded one)")
	f.StringArrayVar(&setFiles, "set-file", nil, "a file input's file, KEY=PATH (repeatable; on an installed VM, changes the recorded one)")
	f.StringVar(&answers, "answers", "", "a YAML file of inputs, KEY: value, and the front's tls section (on an installed VM, changes the recorded ones)")
	f.BoolVar(&noInput, "no-input", false, "never ask: an input nothing gave takes its default")
	f.BoolVar(&o.NoProvision, "no-provision", false, "start the stack without running the provision hook (`provision` runs it later)")
	f.StringVar(&secretsFile, "secrets", "", "a first install's secrets: the file `secrets export` wrote, decrypted (- for standard input)")
	given.defineGiven(f, "secret inputs and TLS material, as `vm create` gives them over SSH or leaves them in a .given file (- for standard input); on an installed VM, changes the recorded ones")
	given.defineKit(f, "a handoff kit, or - for standard input: what it holds, taken as --given's")
	f.BoolVar(&o.NewSecrets, "new-secrets", false, "go on though `vm create` made the install wait: generate the secrets `vm create --secrets` would give, or take from the flags what its secret inputs and TLS material were")
	f.BoolVar(&accessible, "accessible", false, "ask with plain line prompts (screen readers); also when ACCESSIBLE is set or TERM=dumb")
	dirFlag(install)
	settingsFlag(install)
	resultFlag(install)
	machineVerb(install, &resultJSON, stdout, in, verbKind{}, func() {
		if !prepared {
			in.O = o // a refusal before prepare took them, or in it
		}
	})

	boot := &cobra.Command{
		Use:    bootCmd,
		Short:  "Bring the install up with this OS's release: upgrade it to that release, or go back to it (run at boot)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			in.O.LockWait = bootLockWait
			return in.Boot(cmd.Context())
		},
	}
	dirFlag(boot)
	settingsFlag(boot)
	back := &cobra.Command{
		Use:    bootRollbackCmd,
		Short:  "Go back to the release the last upgrade replaced, which the VM booted (run at boot)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			in.O.LockWait = bootLockWait
			return in.BootRollback(cmd.Context())
		},
	}
	dirFlag(back)
	hostd := &cobra.Command{
		Use:    hostdCmd,
		Short:  "Serve the host daemon on its socket (a systemd service)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			h := &Hostd{R: r, O: in.O, Host: HostTool{}, Group: group, Issue: issueDir, Stowage: StowageVersion}
			return h.Serve(cmd.Context(), socket)
		},
	}
	dirFlag(hostd)
	hostd.Flags().StringVar(&group, "group", AdminGroup, "the group the socket opens to besides root (empty: root's alone)")
	_ = hostd.Flags().MarkHidden("group")
	// A test running the daemon on its own host gives another directory: the host's login
	// banners are never written.
	hostd.Flags().StringVar(&issueDir, "issue-dir", "", "the directory of the console's login banners (default /etc/issue.d)")
	_ = hostd.Flags().MarkHidden("issue-dir")
	gate := &cobra.Command{
		Use:    healthGateCmd,
		Short:  "Judge this boot: mark an upgraded boot good once the install is healthy, or reboot into the passive system (run at boot)",
		Args:   cobra.NoArgs,
		Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			return (&Gate{In: in, Host: HostTool{}}).Run(cmd.Context())
		},
	}
	dirFlag(gate)
	netBoot := netBootCommand(r, &o.Dir, stderr)
	dirFlag(netBoot)
	tablesBoot := tablesBootCommand(func(*cobra.Command) (*Installer, error) { return in, prepare() })
	dirFlag(tablesBoot)
	root.AddCommand(install, boot, back, hostd, gate, netBoot, tuneBootCommand(r, stderr), route6BootCommand(r, stderr), sshBootCommand(r, stderr), bootNetworkCommand(r), tablesBoot, tuneCommand(in, prepare, terminal, true))

	var values bool
	jsonFlag := func(cmd *cobra.Command) {
		cmd.Flags().BoolVar(&asJSON, "json", false, "print the daemon's JSON answer")
	}
	status := &cobra.Command{
		Use:   "status",
		Short: "The release this OS carries, the install's, the disk and the services",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if values && !asJSON {
				return errors.New("--values goes with --json")
			}
			return c.status(cmd.Context(), asJSON, values)
		},
	}
	jsonFlag(status)
	status.Flags().BoolVar(&values, "values", false, "with --json, add the recorded values a configuration gives again: the inputs that are not secret, the TLS mode, the domains and the ports (the operator's alone)")
	ps := &cobra.Command{
		Use:   "ps",
		Short: "The stack's services and their state",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return c.services(cmd.Context(), asJSON)
		},
	}
	jsonFlag(ps)
	var tail int
	logs := &cobra.Command{
		Use:   "logs SERVICE",
		Short: "A service's last log lines",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var out struct{ Logs string }
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/services/"+url.PathEscape(args[0])+"/logs?tail="+strconv.Itoa(tail), nil, &out); err != nil {
				return err
			}
			_, err := io.WriteString(stdout, out.Logs)
			return err
		},
	}
	logs.Flags().IntVar(&tail, "tail", 200, "how many lines (1 to 5000)")
	var execStdin bool
	exec := &cobra.Command{
		Use:   "exec SERVICE -- COMMAND [ARG...]",
		Short: "Run a command in a running service's container, without a terminal; with --stdin it reads this command's standard input (at most 4 MiB), else none; its outputs are printed once it ends (each cut at 4 MiB), its exit status is the run's",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.ArgsLenAtDash() != 1 || len(args) < 2 {
				return errors.New("exec SERVICE -- COMMAND: the command goes after --")
			}
			req := ExecRequest{Args: args[1:]}
			if execStdin {
				in, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxExecInput+1))
				if err != nil {
					return fmt.Errorf("--stdin: %w", err)
				}
				if len(in) > maxExecInput {
					return fmt.Errorf("--stdin: the input is over the %d bytes an exec takes: split it, and pipe each part into its own exec", maxExecInput)
				}
				req.Stdin = in
			}
			var out ExecResult
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/services/"+url.PathEscape(args[0])+"/exec", req, &out); err != nil {
				return err
			}
			if _, err := stdout.Write(out.Stdout); err != nil {
				return err
			}
			if _, err := stderr.Write(out.Stderr); err != nil {
				return err
			}
			for _, cut := range []struct {
				what string
				cut  bool
			}{{"standard output", out.StdoutCut}, {"standard error", out.StderrCut}} {
				if cut.cut {
					fmt.Fprintf(stderr, "%s: the command's %s was cut at %d bytes\n", c.ctl, cut.what, maxExecOutput)
				}
			}
			if out.Exit != 0 {
				return ExitCode(out.Exit)
			}
			return nil
		},
	}
	exec.Flags().BoolVarP(&execStdin, "stdin", "i", false, "pass this command's standard input to the command (at most 4 MiB); without it the command reads none")
	health := &cobra.Command{
		Use:   "health",
		Short: "Whether the install is ready, as the health gate judges it: every service up (healthy where it has a healthcheck), and the health provider's answer",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var h Health
			if err := c.do(cmd.Context(), http.MethodGet, "/v1/health", nil, &h); err != nil {
				return err
			}
			if asJSON {
				if err := printJSON(stdout, h); err != nil {
					return err
				}
			} else if h.Ready {
				fmt.Fprintln(stdout, "ready")
			}
			if !h.Ready {
				return fmt.Errorf("not ready: %s", h.Reason)
			}
			return nil
		},
	}
	jsonFlag(health)
	var after int64
	var followEvents bool
	events := &cobra.Command{
		Use:   "events",
		Short: "What the host daemon and the health gate did, from the event journal: jobs, reboots, boots and their verdicts, the first install",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if after < 0 {
				return fmt.Errorf("--after %d is not an event number", after)
			}
			return c.events(cmd.Context(), stderr, after, followEvents, asJSON)
		},
	}
	events.Flags().Int64Var(&after, "after", 0, "the entries after this number (status --json's events is the last one)")
	events.Flags().BoolVarP(&followEvents, "follow", "f", false, "then wait for new entries, until interrupted")
	events.Flags().BoolVar(&asJSON, "json", false, "print each entry as the daemon's JSON, one per line")
	root.AddCommand(status, health, ps, logs, exec, events, describeCommand(r, stdout))
	for _, a := range []string{"restart", "stop", "start"} {
		root.AddCommand(&cobra.Command{
			Use:   a + " SERVICE",
			Short: strings.ToUpper(a[:1]) + a[1:] + " one service of the stack",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := c.do(cmd.Context(), http.MethodPost, "/v1/services/"+url.PathEscape(args[0])+"/"+a, nil, nil); err != nil {
					return err
				}
				fmt.Fprintf(stdout, "%s: %s done\n", args[0], a)
				return nil
			},
		})
	}
	var provSets []string
	prov := &cobra.Command{
		Use:   "provision",
		Short: "Run the provision hook again on the running stack (idempotent)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			set, err := parseSets(provSets)
			if err != nil {
				return err
			}
			var out struct{ Output string }
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/provision", ProvisionRequest{Set: set}, &out); err != nil {
				return err
			}
			_, err = io.WriteString(stdout, out.Output)
			return err
		},
	}
	prov.Flags().StringArrayVar(&provSets, "set", nil, "correct an input only the hook reads, or set a value it returned or declares it returns (empty forgets it), KEY=VALUE (repeatable)")
	if k := kitCommand(r, stdout, stderr, terminal, vmKitVerbs(c, stderr)); k != nil {
		root.AddCommand(k)
	}
	var channel, version string
	var yes, noReboot, skipBackup, metered, dryRun, unordered bool
	updates := &cobra.Command{
		Use:   "updates",
		Short: "The release an upgrade would install: the channel's latest, or --version's",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			wait := runPrinter(stderr).Spin(updatesWait)
			u, err := c.updates(cmd.Context(), channel, version)
			wait.Stop()
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(stdout, u)
			}
			printUpdate(stdout, u)
			return nil
		},
	}
	updates.Flags().StringVar(&channel, "channel", "", "the channel to look on (default: the install's; before the first install, its settings')")
	updates.Flags().StringVar(&version, "version", "", "this version's latest revision, not the channel's latest release")
	jsonFlag(updates)
	upgrade := &cobra.Command{
		Use:   "upgrade",
		Short: "Write a newer release's OS to the passive slot and reboot into it; the boot upgrades the install (database dumped first)",
		Args:  cobra.NoArgs,
	}
	resultFlag(upgrade)
	refusesKit(upgrade, fmt.Sprintf("a re-run, `sudo %s install --kit FILE`, gives it to the install", r.Ctl()))
	vmVerb(upgrade, func(ctx context.Context) (bool, error) {
		out := c.textOut(resultJSON, stderr)
		var nothing bool
		err := func() error {
			if unordered && version == "" {
				return unorderedAlone("upgrade")
			}
			inputs, err := upgradeInputs(sets, setFiles, answers)
			if err != nil {
				return err
			}
			u, err := c.updates(ctx, channel, version)
			if err != nil {
				return err
			}
			refused := refusedVersion(version, u)
			// The daemon's refusal of a version it cannot order, before the release is shown as
			// available and before the question; after the refusals that do not depend on the
			// order, which tell their own reason.
			if refused == nil && u.Available && u.NeedsUnordered && !unordered {
				cur := u.Current
				if u.Installed != nil {
					cur = *u.Installed
				}
				return unorderedRefusal(name, u.Target.Version, cur.Version, "upgrade", "")
			}
			printUpdate(out, u)
			if refused != nil {
				return refused
			}
			if !u.Available {
				// The inputs given would go nowhere: refused, so a script never takes them as recorded.
				if inputs != nil {
					return refuse("leave out --set, --set-file and --answers: a re-run of `install` changes a recorded input", "there is nothing to upgrade to, so no release takes the inputs given")
				}
				nothing = true
				return nil
			}
			// The daemon would refuse them once asked: told before the question, as it tells it.
			if inputs != nil && !u.TakesInputs {
				if u.Installed == nil || u.Rewrite {
					why := inputsNotTaken(u.Installed == nil)
					return refuse("leave out the inputs: "+why, "an upgrade to %s adds no input to the install: %s", u.Target, why)
				}
				return refuse("upgrade without them, then give them by a re-run of `install` once it runs: an input it requires with no default fails the boot into it",
					"an upgrade to %s takes no input: its boot takes none an upgrade gives (published by a Stowage before %s, or one it does not record)", u.Target, stagedInputsSince)
			}
			reboot := !noReboot
			req := UpgradeRequest{Channel: channel, Version: version, Confirm: &u.Target, Reboot: &reboot, SkipBackup: skipBackup, Metered: metered, Unordered: unordered, Inputs: inputs}
			// The daemon downloads the release's installer whole before it answers, when updates says
			// it checks it.
			checking := func() {
				if u.ChecksInstaller {
					fmt.Fprintf(out, "checking %s against the install: its installer is downloaded first\n", u.Target)
				}
			}
			if dryRun {
				req.DryRun, nothing = true, true
				checking()
				var p UpgradePlan
				if err := c.do(ctx, http.MethodPost, "/v1/upgrade", req, &p); err != nil {
					return err
				}
				boot := "the boot into it (the reboot the upgrade schedules)"
				if noReboot {
					boot = "the next boot (no reboot scheduled)"
				}
				first := ""
				if p.Backup {
					first = "a backup first, then "
				}
				if p.Unchecked != "" {
					fmt.Fprintf(out, "not checked here: %s\n", p.Unchecked)
				}
				fmt.Fprintf(out, "dry run: every check passed; an upgrade takes %s%s %s written to the %s slot, and %s %s; nothing changed\n", first, name, p.To, p.Slot, boot, p.Does)
				return nil
			}
			if !yes {
				p := terminal(accessible)
				if p == nil {
					return refuse("give --yes, which upgrades without asking", "no terminal to confirm on: --yes upgrades without asking")
				}
				a, err := p.Ask(ctx, Form{Questions: []Question{{
					Title: fmt.Sprintf("Upgrade to %s and reboot?", u.Target), Key: "--yes", Required: true,
					Choices: []Choice{{"yes", "Upgrade"}, {"no", "Not now"}},
				}}})
				if err != nil {
					return err
				}
				if a["--yes"] != "yes" {
					return ErrAborted
				}
			}
			checking()
			var started JobStarted
			if err := c.do(ctx, http.MethodPost, "/v1/upgrade", req, &started); err != nil {
				return err
			}
			// The job started: the run changed the VM.
			return changed(c.follow(ctx, stderr, started))
		}()
		return nothing, err
	})
	uf := upgrade.Flags()
	uf.StringVar(&channel, "channel", "", "the channel to upgrade on (default: the install's; before the first install, its settings')")
	uf.StringVar(&version, "version", "", "this version's latest revision, not the channel's latest release")
	uf.StringArrayVar(&sets, "set", nil, "an input the release adds, KEY=VALUE (repeatable): given to the boot into it")
	uf.StringArrayVar(&setFiles, "set-file", nil, "a file input the release adds, KEY=PATH (repeatable): given to the boot into it")
	uf.StringVar(&answers, "answers", "", "a YAML file of the inputs the release adds, KEY: value: given to the boot into it")
	uf.BoolVarP(&yes, "yes", "y", false, "upgrade without asking")
	uf.BoolVar(&noReboot, "no-reboot", false, "write the new OS but do not reboot (the next boot runs it)")
	uf.BoolVar(&skipBackup, "skip-backup", false, "no backup first, though one is configured")
	uf.BoolVar(&metered, "metered", false, "upgrade though the uplink in use is metered (host.uplinks), which the upgrade otherwise waits out")
	uf.BoolVar(&dryRun, "dry-run", false, "run every check the upgrade runs, ask nothing, change nothing")
	uf.BoolVar(&unordered, "unordered", false, "with --version under a `command` version scheme, which the VM cannot run: upgrade to that version, its order checked by you")
	uf.BoolVar(&accessible, "accessible", false, "confirm with a plain line prompt")
	var drain int
	power := func(use, short, path string) *cobra.Command {
		cmd := &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if err := c.do(cmd.Context(), http.MethodPost, path, PowerRequest{DrainSecs: &drain}, nil); err != nil {
					return err
				}
				fmt.Fprintf(stdout, "%s in %d s\n", use, drain)
				return nil
			},
		}
		cmd.Flags().IntVar(&drain, "drain-secs", 30, "seconds before it (0 to 600)")
		return cmd
	}
	rollback := &cobra.Command{
		Use:   "rollback",
		Short: "Go back to the release the last upgrade replaced: reboot into the passive system, which the VM keeps running (refused when the database moved past what that release reads)",
		Args:  cobra.NoArgs,
	}
	resultFlag(rollback)
	vmVerb(rollback, func(ctx context.Context) (bool, error) {
		var nothing bool
		err := func() error {
			out := c.textOut(resultJSON, stderr)
			// A dry run's POST runs the plan's checks and every other: no GET first, no confirm.
			var p RollbackPlan
			var err error
			if dryRun {
				nothing = true
				err = c.do(ctx, http.MethodPost, "/v1/rollback", RollbackRequest{DryRun: true}, &p)
			} else {
				err = c.do(ctx, http.MethodGet, "/v1/rollback", nil, &p)
			}
			if err != nil {
				return err
			}
			fmt.Fprintf(out, "the passive system carries %s %s; the install runs %s\n", name, p.To, p.From)
			if dryRun {
				for _, l := range p.Checks {
					fmt.Fprintln(out, l)
				}
				fmt.Fprintf(out, "dry run: every check passed; going back reboots into %s %s; nothing changed\n", name, p.To)
				return nil
			}
			if !yes {
				t := terminal(accessible)
				if t == nil {
					return refuse("give --yes, which goes back without asking", "no terminal to confirm on: --yes goes back without asking")
				}
				a, err := t.Ask(ctx, Form{Questions: []Question{{
					Title: fmt.Sprintf("Go back to %s and reboot?", p.To), Key: "--yes", Required: true,
					Choices: []Choice{{"yes", "Go back"}, {"no", "Not now"}},
				}}})
				if err != nil {
					return err
				}
				if a["--yes"] != "yes" {
					return ErrAborted
				}
			}
			var started JobStarted
			if err := c.do(ctx, http.MethodPost, "/v1/rollback", RollbackRequest{Confirm: &p.To}, &started); err != nil {
				return err
			}
			// The job started: the run changed the VM.
			return changed(c.follow(ctx, stderr, started))
		}()
		return nothing, err
	})
	rollback.Flags().BoolVarP(&yes, "yes", "y", false, "go back without asking")
	rollback.Flags().BoolVar(&dryRun, "dry-run", false, "run every check going back runs, ask nothing, change nothing")
	rollback.Flags().BoolVar(&accessible, "accessible", false, "confirm with a plain line prompt")
	var noProvision, newBaseline, resetUnordered bool
	var resetChannel, resetVersion string
	reset := &cobra.Command{
		Use:   "reset-db",
		Short: "Wipe the data (the volumes data.reset names) and start again as first installed, without a reboot; the service stops meanwhile, nothing is dumped. With --new-baseline, a later release at another schema baseline is installed instead: its OS is written and booted, and that boot wipes the data",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			// The daemon's refusals come before the question.
			switch {
			case !newBaseline && (resetChannel != "" || resetVersion != ""):
				return errors.New("--channel and --version name the release --new-baseline installs: give --new-baseline, or neither")
			case newBaseline && noProvision:
				return errors.New("--no-provision is not given to the boot that crosses the baseline: `provision` runs the hook afterwards")
			case resetUnordered && resetVersion == "":
				return unorderedAlone(verbNewBaseline)
			case !newBaseline && (len(sets) > 0 || len(setFiles) > 0 || answers != ""):
				return refuse("leave out --set, --set-file and --answers, or give --new-baseline", "--set, --set-file and --answers give the inputs the release --new-baseline installs adds: reset-db resets this release with the values the install records")
			}
			inputs, err := upgradeInputs(sets, setFiles, answers)
			if err != nil {
				return err
			}
			// A crossing's plan is asked with the inputs it gives, which no URL carries.
			var p ResetPlan
			if newBaseline {
				err = c.do(ctx, http.MethodPost, "/v1/reset-db/plan", ResetPlanRequest{NewBaseline: true, Channel: resetChannel, Version: resetVersion, Unordered: resetUnordered, Inputs: inputs}, &p)
			} else {
				err = c.do(ctx, http.MethodGet, "/v1/reset-db", nil, &p)
			}
			if err != nil {
				return err
			}
			var t Prompter
			if !yes {
				t = terminal(accessible)
			}
			if err := confirmReset(ctx, t, yes, name+" "+p.Target.String(), p.Plan); err != nil {
				return err
			}
			var started JobStarted
			if err := c.do(ctx, http.MethodPost, "/v1/reset-db", ResetRequest{Confirm: &p.Target, Token: p.Token, NoProvision: noProvision,
				NewBaseline: newBaseline, Channel: resetChannel, Version: resetVersion, Unordered: resetUnordered, Inputs: inputs}, &started); err != nil {
				return err
			}
			return c.follow(ctx, stderr, started)
		},
	}
	reset.Flags().BoolVarP(&yes, "yes", "y", false, "wipe without asking")
	reset.Flags().BoolVar(&noProvision, "no-provision", false, "start the stack without running the provision hook")
	reset.Flags().BoolVar(&accessible, "accessible", false, "confirm with a plain line prompt")
	reset.Flags().BoolVar(&newBaseline, "new-baseline", false, "install a later release at another schema baseline instead: its OS is written and booted, and that boot wipes the data")
	reset.Flags().StringVar(&resetChannel, "channel", "", "with --new-baseline: the channel to find the release on (default: the install's)")
	reset.Flags().StringVar(&resetVersion, "version", "", "with --new-baseline: this version's latest revision, not the channel's latest release")
	reset.Flags().BoolVar(&resetUnordered, "unordered", false, "with --version under a `command` version scheme, which the daemon cannot run: cross to that version, its order checked by you")
	reset.Flags().StringArrayVar(&sets, "set", nil, "with --new-baseline, an input the release adds, KEY=VALUE (repeatable): given to the boot that crosses")
	reset.Flags().StringArrayVar(&setFiles, "set-file", nil, "with --new-baseline, a file input the release adds, KEY=PATH (repeatable): given to the boot that crosses")
	reset.Flags().StringVar(&answers, "answers", "", "with --new-baseline, a YAML file of the inputs the release adds, KEY: value: given to the boot that crosses")
	var rotate func(cmd *cobra.Command, key, pass string, confirm func() error) error
	passes, replaces := rotations(r.Spec, onVM)
	if passes || replaces != nil {
		rotate = func(cmd *cobra.Command, key, pass string, confirm func() error) error {
			// What the spec refuses comes before the question; the daemon's, after.
			if _, err := (&Installer{R: r, O: o}).rotation(onVM, key, pass); err != nil {
				return err
			}
			if err := confirm(); err != nil {
				return err
			}
			var started JobStarted
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/secrets/rotate", SecretRotateRequest{Key: key, Pass: pass}, &started); err != nil {
				return err
			}
			return c.follow(cmd.Context(), stderr, started)
		}
	}
	var set func(cmd *cobra.Command, key, value string) error
	if slices.ContainsFunc(r.Spec.Secrets, func(s spec.Secret) bool { return s.Settable }) {
		set = func(cmd *cobra.Command, key, value string) error {
			var started JobStarted
			if err := c.do(cmd.Context(), http.MethodPost, "/v1/secrets/set", SecretSetRequest{Key: key, Value: value}, &started); err != nil {
				return err
			}
			return c.follow(cmd.Context(), stderr, started)
		}
	}
	secrets := secretsCommand(name, func(args string) string { return in.secretsCmd(onVM, args) }, stdout, stderr, func(*cobra.Command) {}, rotate, passes, replaces, set, in.checkSetValue, terminal, func(cmd *cobra.Command, recipients []string) ([]byte, error) {
		var out SecretsExport
		err := c.do(cmd.Context(), http.MethodPost, "/v1/secrets/export", SecretsExportRequest{Recipients: recipients}, &out)
		_, _ = io.WriteString(stderr, out.Log)
		return []byte(out.File), err
	}, settableShow(r.Spec, func(cmd *cobra.Command, key string) (string, error) {
		var out SecretShown
		err := c.do(cmd.Context(), http.MethodPost, "/v1/secrets/show", SecretShowRequest{Key: key}, &out)
		return out.Value, err
	}))
	netCmd := networkCommand(c, name, stdout)
	root.AddCommand(sshAllowCommand(c, stdout, stderr), uplinksCommand(c, stdout), lanCommand(c, stdout))
	netAttach := netAttachCommand(r, &o.Dir, stdout)
	dirFlag(netAttach)
	netCmd.AddCommand(netAttach)
	restore := restoreCommand(c, name, func() error { return (&Installer{R: r, O: o}).noInstall(o.Dir) }, stderr, terminal)
	var hkJSON bool
	hostKey := &cobra.Command{
		Use:   "host-key",
		Short: "Print this VM's own SSH host key as a known_hosts line and retire its seed's one-time key, on this VM as root (refused on the recovery or a live boot)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in.O = o
			k, err := in.LocalHostKey(cmd.Context())
			return printHostKey(stdout, stderr, k, err, hkJSON)
		},
	}
	hostKey.Flags().BoolVar(&hkJSON, "json", false, "print the keys as one JSON object (format, host_keys — each type, public_key, known_hosts_line when the host name can hold one, fingerprint; the P-384 key first — retired, reason when not, note), a refusal as one too")
	root.AddCommand(hostKey)
	regLogin := registryLoginCommand(in, &o, stdout, os.Geteuid)
	dirFlag(regLogin)
	settingsFlag(regLogin)
	root.AddCommand(regLogin)
	remake := remakeCommand(in, prepare, &o.Registry, stdout)
	for _, seed := range remake.Commands() {
		dirFlag(seed)
	}
	root.AddCommand(remake)
	root.AddCommand(prov, updates, upgrade, rollback, reset, secrets, restore, netCmd, backupCommand(c, name, stdout, stderr, terminal),
		power("reboot", "Reboot the VM", "/v1/reboot"),
		power("shutdown", "Power the VM off", "/v1/shutdown"))
	return root
}

// restoreCommand is `restore OBJECT`, asking the host daemon c reaches; noInstall is the shape's
// refusal of a restore before the first install (Installer.noInstall's). The confirmation of
// --unrecorded says what it vouches for by object kind (unrecordedConfirm): the daemon, which knows
// the backup's objects and the role its release loads a dump as, names them in its log or refusal.
func restoreCommand(c *hostClient, name string, noInstall func() error, stderr io.Writer, terminal func(accessible bool) Prompter) *cobra.Command {
	var yes, accessible, unrecorded bool
	var identity, input string
	restore := &cobra.Command{
		Use:   "restore OBJECT | --input FILE|-",
		Short: "Load a backup (`backup list` names them; or an archive `backup export` or `backup run --output` streamed out, given with --input) of the release the install runs into its database and its volumes; the age identity that decrypts it is read from standard input or --identity, and kept nowhere; the services but the database (every service, without one) stop meanwhile",
		Args:  cobra.RangeArgs(0, 1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			f := cmd.Flags()
			switch {
			case f.Changed("input") && input == "":
				return Refused{Reason: "--input names no file: a file, or - for standard input"}
			case f.Changed("input") == (len(args) == 1):
				return Refused{Reason: "restore OBJECT, or restore --input FILE|-: one of them"}
			case input == "-" && (!f.Changed("identity") || identity == "-"):
				return Refused{Reason: "--input - reads the archive from standard input: give the identity as a file, --identity FILE (a plain dump, which needs none, is given as a file: --input FILE)"}
			case input == "-" && !yes:
				return Refused{Reason: "--input - reads the archive from standard input, which leaves nothing to confirm on: --yes restores without asking"}
			}
			var archive io.Reader
			form := formArchive
			if input != "" {
				if input == "-" {
					archive = cmd.InOrStdin()
				} else {
					a, err := os.Open(input)
					if err != nil {
						return fmt.Errorf("--input: %w", err)
					}
					defer a.Close()
					br := bufio.NewReader(a)
					form, archive = formOf(br), br
				}
			}
			var st Status
			if err := c.do(ctx, http.MethodGet, "/v1/status", nil, &st); err != nil {
				return err
			}
			if st.Installed == nil {
				return noInstall()
			}
			var key []byte
			if form != formDump || f.Changed("identity") { // a plain dump needs none
				var err error
				if key, err = readFileOrStdin(identity, cmd.InOrStdin()); err != nil {
					return fmt.Errorf("--identity: %w", err)
				}
			}
			if !yes {
				t := terminal(accessible)
				if t == nil {
					return errors.New("no terminal to confirm on: --yes restores without asking")
				}
				what := input
				if len(args) == 1 {
					what = args[0]
				}
				if at, ok := backupTime(name, what); ok && len(args) == 1 {
					what += ", taken " + at.Format("2006-01-02 15:04") + " UTC"
				}
				title := fmt.Sprintf("Replace %s %s's data with %s?", name, st.Installed, what)
				if form != formArchive {
					title = fmt.Sprintf("Replace %s %s's database with the dump %s? It holds the database alone: the volumes stay as they are.", name, st.Installed, what)
				}
				if unrecorded {
					title += " " + unrecordedConfirm
				}
				a, err := t.Ask(ctx, Form{Questions: []Question{{
					Title: title, Key: "--yes", Required: true,
					Choices: []Choice{{"yes", "Restore"}, {"no", "Not now"}},
				}}})
				if err != nil {
					return err
				}
				if a["--yes"] != "yes" {
					return ErrAborted
				}
			}
			req := RestoreRequest{Identity: string(key), Confirm: st.Installed, Unrecorded: unrecorded}
			var started JobStarted
			if archive == nil {
				req.Object = args[0]
				if err := c.do(ctx, http.MethodPost, "/v1/restore", req, &started); err != nil {
					return err
				}
				return c.follow(ctx, stderr, started)
			}
			// The request on one line, then the archive as it is read.
			inReq := RestoreInputRequest{RestoreRequest: req}
			if base := filepath.Base(input); form != formArchive && dumpName(base) {
				inReq.Name = base
			}
			line, err := json.Marshal(inReq)
			if err != nil {
				return err
			}
			resp, err := c.send(ctx, http.MethodPost, "/v1/restore/input", "application/x-stowage-restore", io.MultiReader(bytes.NewReader(append(line, '\n')), archive))
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&started); err != nil {
				return fmt.Errorf("the host daemon's answer: %w", err)
			}
			return c.follow(ctx, stderr, started)
		},
	}
	restore.Flags().StringVar(&input, "input", "", "restore the backup of this archive (backup export, backup run --output), or the database alone from a dump an upgrade took (snapshots/), a file or - for standard input (then --identity FILE and --yes)")
	restore.Flags().StringVar(&identity, "identity", "-", "the age identity file that decrypts the backup; - for standard input (a plain dump needs none)")
	restore.Flags().BoolVarP(&yes, "yes", "y", false, "restore without asking")
	restore.Flags().BoolVar(&accessible, "accessible", false, "confirm with a plain line prompt")
	restore.Flags().BoolVar(&unrecorded, "unrecorded", false, "load a backup nothing proves, unchecked: this install recorded no digest of it, and it has no seal made under this install's backup key (one taken by an install whose `secrets export` this one was not made from). A dump's statements run with the rights of the database's migrate role (an upgrade's dump may run psql's own commands too, in the database's container), and a volume's archive replaces the volume's files as they are, owners and modes included. Give it only for a backup you made. A backup that differs from its record or its seal is refused whatever this says, and so is a dump under the name an upgrade recorded it by; one altered and renamed cannot be told from one never recorded.")
	return restore
}

// unrecordedConfirm is what the confirmation of restore --unrecorded adds: what a backup without a
// digest is trusted with, by kind of object, true whatever the backup holds and whichever release
// the daemon runs.
const unrecordedConfirm = "With --unrecorded, nothing checks what loads: a database dump's statements run with the database's migrate role's rights (an upgrade's dump may run psql's own commands too, in the database's container), a volume's archive replaces the volume's files, owners and modes included, as they are; give it only for a backup you made."

// socketClient is an HTTP client that dials the unix socket *path.
func socketClient(path *string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", *path)
		},
	}}
}

// hostClient asks the host daemon.
type hostClient struct {
	http *http.Client
	out  io.Writer
	// ctl is the installer's name, which messages give the operator.
	ctl string
	// runsBackups: the release runs backups, so a restore gives an install made again its data.
	runsBackups bool
	clientTimes
}

// clientTimes are the host client's clocks. unit is its second, which its waits count (tests
// shorten it); 0 is a second. margin is how long a follow's request may take past the wait it asks
// for, whatever the unit; 0 is requestMargin. Only a test of a daemon that never answers
// shortens it: a short one would fail a request a loaded machine answers late.
type clientTimes struct {
	unit, margin time.Duration
	// env reads the client's environment (SSH_CONNECTION); nil is the process's. Tests set it.
	env func(string) string
}

// getenv is the client's environment variable key.
func (c *hostClient) getenv(key string) string {
	if c.env != nil {
		return c.env(key)
	}
	return os.Getenv(key)
}

// second is the client's second.
func (c *hostClient) second() time.Duration { return cmp.Or(c.unit, time.Second) }

// patience is how long a follow's request may take past its wait.
func (c *hostClient) patience() time.Duration { return cmp.Or(c.margin, requestMargin) }

// unreachable is a request that got no answer from the daemon: it is not running, or it stopped
// before answering.
type unreachable struct{ err error }

func (u unreachable) Error() string { return u.err.Error() }
func (u unreachable) Unwrap() error { return u.err }

// do sends body (JSON, when not nil) and decodes the answer into out (when not nil).
func (c *hostClient) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	ct := ""
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd, ct = bytes.NewReader(raw), "application/json"
	}
	resp, err := c.send(ctx, method, path, ct, rd)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return unreachable{fmt.Errorf("the host daemon stopped before it answered: %w", err)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("the host daemon's answer: %w", err)
	}
	return nil
}

// send sends a request with body (of type ct, when set) and answers the daemon's answer, its body
// to read and close; an answer of 400 or more is its error (a refusal one), the body closed.
func (c *hostClient) send(ctx context.Context, method, path, ct string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://hostd"+path, body)
	if err != nil {
		return nil, err
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := c.http.Do(req)
	if me := (madeErr{}); errors.As(err, &me) {
		return nil, me.error // the daemon of this process failed to be made: its error as it is
	}
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && errors.Is(err, os.ErrPermission) {
			return nil, fmt.Errorf("the host daemon's socket: permission denied (are you root or in the %s group?)", AdminGroup)
		}
		return nil, unreachable{fmt.Errorf("the host daemon is not reachable (systemctl status of its service tells why): %w", err)}
	}
	if resp.StatusCode < 400 {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, unreachable{fmt.Errorf("the host daemon stopped before it answered: %w", err)}
	}
	var e struct {
		Error, Fix      string
		Refused, Absent bool
	}
	switch {
	case json.Unmarshal(raw, &e) != nil || e.Error == "":
	case e.Refused: // the daemon's refusal, with its fix or without: nothing changed
		return nil, Refused{Reason: e.Error, Fix: e.Fix, Absent: e.Absent}
	default:
		return nil, errors.New(e.Error)
	}
	return nil, fmt.Errorf("the host daemon answered %s", resp.Status)
}

// textOut is where a verb prints its text for people: standard output, or log under --json
// (asJSON), where standard output is its Result's alone.
func (c *hostClient) textOut(asJSON bool, log io.Writer) io.Writer {
	if asJSON {
		return log
	}
	return c.out
}

// result ends a verb that changes the install: under --json (asJSON) it prints the verb's Result
// on standard output, the release after it being the one the install runs as the daemon answers
// (absent when none is, or the daemon does not answer: said on log). err is returned either way.
func (c *hostClient) result(ctx context.Context, asJSON bool, log io.Writer, err error, nothing bool) error {
	if !asJSON {
		return err
	}
	return printMachineResult(c.out, err, nothing, func(bool) *Version {
		var st Status
		if serr := c.do(ctx, http.MethodGet, "/v1/status", nil, &st); serr != nil {
			fmt.Fprintf(log, "%s: the release installed is not known: %v\n", c.ctl, serr)
			return nil
		}
		return st.Installed
	})
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func (c *hostClient) status(ctx context.Context, asJSON, values bool) error {
	var st Status
	p := "/v1/status"
	if values {
		p += "?values=true"
	}
	if err := c.do(ctx, http.MethodGet, p, nil, &st); err != nil {
		return err
	}
	if asJSON {
		return printJSON(c.out, st)
	}
	pr := ui.New(c.out, false)
	pr.Field(10, "os", fmt.Sprintf("%s %s", st.Name, st.OS))
	if st.Installed == nil {
		pr.Field(10, "installed", fmt.Sprintf("no (`sudo %s install` installs it)", c.ctl))
	} else {
		pr.Field(10, "installed", fmt.Sprintf("%s %s", st.Name, st.Installed))
		switch {
		case st.VolumesSplit:
			fmt.Fprintf(c.out, "           not running: a restore left the volumes half restored; `sudo %s restore OBJECT` again (with --unrecorded if it had it) finishes it\n", c.ctl)
		case st.InstallFailed != "":
			fmt.Fprintf(c.out, "           not finished: the first install failed: %s (`journalctl -u %s` tells more); `sudo %s install` runs it again\n", st.InstallFailed, st.Name, c.ctl)
		case st.Installing:
			fmt.Fprintln(c.out, "           not finished: the stack is coming up, or the provision hook runs")
		case st.RestoreAwaited:
			fmt.Fprintf(c.out, "           awaiting its data: made again by --secrets: %s\n", awaitedHint(c.runsBackups, func(args string) string { return "sudo " + c.ctl + " " + args }))
		}
		if st.FrontWaits {
			fmt.Fprintln(c.out, "           the front waits for the restore, which brings its certificates back (an `acme` or `dns-cloudflare` mode): its routes are not served until then")
		}
	}
	if st.Channel != "" {
		pr.Field(10, "channel", st.Channel)
	}
	if st.Tune != "" {
		pr.Field(10, "tune", st.Tune)
	}
	if st.Boot != "" {
		boot := st.Boot
		if st.Fallback {
			boot += " (the fallback: the last upgrade failed its health gate, or `rollback` chose it)"
		}
		if st.ResetFailed != "" {
			boot += " (the first boot gave up: " + st.ResetFailed + ")"
		}
		pr.Field(10, "boot", boot)
	}
	if j := st.BootJudged; j != nil {
		judged := j.Verdict
		switch {
		case j.Reboots:
			judged += ", rebooting into the passive system"
		case j.Error != "":
			judged += ": " + j.Error
		case j.Verdict == verdictWentBack:
			judged += ": the next boot goes back"
		case j.Verdict == verdictNotInstalled:
			judged += ": the gate ran before the first install; nothing was judged in this boot"
		}
		pr.Field(10, "judged", judged)
	} else if st.BootJudgedError != "" {
		pr.Field(10, "judged", fmt.Sprintf("unknown: %s", st.BootJudgedError))
	} else if st.BootSettled && st.Installed != nil && st.Boot != "" {
		pr.Field(10, "judged", "no verdict: the health gate ended without one in this boot (`journalctl -u "+st.Name+"-health` tells why)")
	}
	if !st.BootSettled && st.Boot != "" {
		pr.Field(10, "settling", "the boot or its health gate still runs, or their state cannot be read (`systemctl status "+st.Name+" "+st.Name+"-health`)")
	}
	if fb := st.FailedBoot; fb != nil {
		pr.Field(10, "failed", fmt.Sprintf("%s %s at %s: %s\n           diagnostics: %s", st.Name, fb.Release, fb.At.Format(time.RFC3339), fb.Reason, fb.Dir))
		if fb.Kept != "" {
			fmt.Fprintf(c.out, "           kept on this system, as going back is refused: %s\n", strings.ReplaceAll(fb.Kept, "\n", "\n           "))
		}
	}
	if d := st.Disk; d != nil && d.Total > 0 {
		pr.Field(10, "disk", fmt.Sprintf("%s: %s free of %s", d.Path, size(d.Available), size(d.Total)))
	}
	if p := st.Pressure; p != nil {
		if p.Level == "unknown" {
			pr.Field(10, "pressure", fmt.Sprintf("unknown: the disk cannot be read (soft %d%%, hard %d%%)", p.SoftPct, p.HardPct))
		} else {
			pr.Field(10, "pressure", fmt.Sprintf("%s: %.1f%% used (soft %d%%, hard %d%%)", p.Level, p.UsedPct, p.SoftPct, p.HardPct))
		}
		if l := p.Last; l != nil {
			fmt.Fprintf(c.out, "           last POST at %s (%s, %.1f%%): %s\n", l.At.Format(time.RFC3339), l.Level, l.UsedPct, l.Result)
		}
	}
	if ct := st.Cert; ct != nil {
		pr.Field(10, "cert", fmt.Sprintf("%s, valid until %s (%d days)", ct.Subject, ct.NotAfter.Format(time.DateOnly), ct.DaysLeft))
		if ct.Warning != "" {
			fmt.Fprintf(c.out, "           %s %s\n", pr.Warn("warning:"), ct.Warning)
		}
	}
	for _, w := range st.CAWarnings {
		pr.Field(10, "ca", pr.Warn("warning:")+" "+w)
	}
	if st.RegistryLogin != "" {
		pr.Field(10, "login", fmt.Sprintf("held for %s", st.RegistryLogin))
	}
	if st.RegistryLoginError != "" {
		pr.Field(10, "login", fmt.Sprintf("unreadable: %s", st.RegistryLoginError))
	}
	if st.NetworkWarning != "" {
		pr.Field(10, "network", pr.Warn("warning:")+" "+st.NetworkWarning)
	}
	if u := st.Uplinks; u != nil {
		pr.Field(10, "uplink", uplinkInUse(*u)+"; mode "+u.UplinkMode.String())
		if u.BackupWaits {
			fmt.Fprintln(c.out, "           the scheduled backup waits for an uplink that is not metered")
		}
	}
	for _, n := range st.LANs {
		line := fmt.Sprintf("%s; %d DHCP client(s)", lanLine(n), len(n.Leases))
		switch {
		case n.Error != "":
			line = lanLine(n) + "; " + n.Error
		case n.Clash != "":
			line += "; " + pr.Warn("warning:") + " " + n.Clash
		}
		pr.Field(10, "lan", line)
	}
	if st.RebootPending {
		pr.Field(10, "reboot", "scheduled")
	}
	if st.Job != "idle" {
		pr.Field(10, "job", st.Job)
	}
	if st.Installed == nil {
		return nil
	}
	return c.services(ctx, false)
}

func size(b uint64) string {
	const g = 1 << 30
	return fmt.Sprintf("%.1f GiB", float64(b)/g)
}

func (c *hostClient) services(ctx context.Context, asJSON bool) error {
	var list []Service
	if err := c.do(ctx, http.MethodGet, "/v1/services", nil, &list); err != nil {
		return err
	}
	if asJSON {
		return printJSON(c.out, list)
	}
	return printServices(runPrinter(c.out), list)
}

func (c *hostClient) updates(ctx context.Context, channel, version string) (Update, error) {
	q := url.Values{}
	if channel != "" {
		q.Set("channel", channel)
	}
	if version != "" {
		q.Set("version", version)
	}
	path := "/v1/updates"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var u Update
	err := c.do(ctx, http.MethodGet, path, nil, &u)
	return u, err
}

// printUpdate is the VM's `updates`: printUpdateOf for the release this OS carries, then what
// the VM's passive system or a later release the install runs leaves to do. Each hint's
// `upgrade --version` names the release the install runs, which needs no --unordered.
func printUpdate(w io.Writer, u Update) {
	printUpdateOf(w, u, "this OS", "upgrade")
	switch {
	case u.Passive && u.Installed != nil && *u.Installed != u.Current && !u.Available:
		fmt.Fprintf(w, "the install runs %s, which this OS (%s) does not carry: `upgrade --version %s` writes its OS\n", *u.Installed, u.Current, u.Installed.Version)
	case u.Passive && !u.Rewrite && !u.Available:
		fmt.Fprintf(w, "the VM runs the passive system (a boot that failed went back to it): `upgrade --version %s` writes %s's latest revision (%s again when it is that one) to the active slot\n", u.Current.Version, u.Current.Version, u.Current)
	}
}

// printUpdateOf prints u, the release an upgrade of what runs (the VM's OS, a Docker install, a
// helm release) would install, or that there is none to, every shape's `updates` alike; upgrade
// is the shape's upgrade verb. Styled, "no upgrade" and the release an upgrade installs stand out.
func printUpdateOf(w io.Writer, u Update, runs, upgrade string) {
	pr := runPrinter(w)
	none := pr.Heading("no upgrade")
	if u.LeftByRollback {
		fmt.Fprintf(w, "%s on %s: the install went back from %s, and the boot does not upgrade to it again: a new revision of %s is the way forward\n", none, u.Channel, u.Target, u.Target.Version)
		return
	}
	if u.Follows != "" {
		defer fmt.Fprintf(w, "%s follows %s: `%s --version` moves it on %s alone\n", runs, u.Follows, upgrade, u.Follows)
	}
	if u.NoInstaller {
		fmt.Fprintf(w, "%s on %s: %s runs %s; %s, after it, was published without an installer, which `%s --version` fetches\n", none, u.Channel, runs, u.Current, u.Target, upgrade)
		return
	}
	if !u.Available {
		fmt.Fprintf(w, "%s on %s: %s runs %s, the release found is %s\n", none, u.Channel, runs, u.Current, u.Target)
		return
	}
	target := pr.OK(u.Target.String())
	if u.Rewrite {
		fmt.Fprintf(w, "%s on %s: the VM runs it from the passive system (a boot that failed went back to it); an upgrade writes it to the active slot again\n", target, u.Channel)
		return
	}
	fmt.Fprintf(w, "%s on %s: %s runs %s\n", target, u.Channel, runs, u.Current)
	if u.Changelog != "" {
		fmt.Fprintf(w, "\n%s\n", strings.TrimSpace(u.Changelog))
	}
}

// refusedVersion is upgrade's error when the version it was asked for (--version) is one it does
// not write, the release the OS already carries aside: a script that asked for a version then
// tells "nothing to do" (exit 0) from "refused".
func refusedVersion(version string, u Update) error {
	switch {
	case version == "" || u.Available || u.Target == u.Current:
		return nil
	case u.LeftByRollback:
		return refuse("upgrade to a later release: the boot does not upgrade to one the install went back from", "upgrade --version %s: refused, the install went back from %s; publish a new revision of %s to upgrade to it", version, u.Target, u.Target.Version)
	default:
		return refuse("choose a release published with an OS bundle after the one this VM runs", "upgrade --version %s: refused, %s is not one this VM, which runs %s, can be upgraded to: yanked, published without an OS bundle, or not after it", version, u.Target, u.Current)
	}
}

// follow prints the log of the job started until it ends; a failed job is an error, and so is
// a job lost, another job in its place, and an interrupted follow. A job done that scheduled a
// reboot or power-off ends the follow there (rebootNote): the follow runs on the VM, which that
// reboot stops, so its outcome is the journal's, read after it.
func (c *hostClient) follow(ctx context.Context, w io.Writer, started JobStarted) error {
	_, err := c.followJob(ctx, w, started)
	return err
}

// jobEvents is what the event journal, and GET job, told of a job, the journal read from after
// on.
type jobEvents struct {
	started JobStarted
	after   int64
	// since is the job's log lines printed; unlogged tells unlogged said so.
	since    int
	unlogged bool
	// blind: the journal does not hold the job's start (its 202 gave no number), so the follow
	// reads the job alone, and never the journal.
	blind bool
	// job is the job's end as GET job answered it (done or failed); nil until read.
	job *JobStatus
	// ended is the job's job.ended, lost its job.lost.
	ended, lost *Event
	// pr styles the job's log lines (ui.Printer.LogLine); plain, they are printed as they are.
	pr ui.Printer
}

// read tells the job's end or loss was read: from then on it is the follow's answer, whatever a
// later request meets.
func (f *jobEvents) read() bool { return f.final() != nil || f.lost != nil }

// final is the job's end: GET job's, else the journal's job.ended (whose log is not read); nil
// when neither was read.
func (f *jobEvents) final() *JobStatus {
	if f.job != nil {
		return f.job
	}
	e := f.ended
	if e == nil {
		return nil
	}
	return &JobStatus{Started: &f.started.Started, Kind: e.JobKind, Target: e.Target, State: e.State, Error: e.Error, Result: e.Result, Reboot: e.Reboot, Log: []string{}}
}

const (
	// requestMargin is how long a follow's request may take past the wait it asks for, in real
	// time (never the client's shortened second): a daemon that takes the request and never
	// answers is then one that does not answer.
	requestMargin = 120 * time.Second
)

// interrupted is the error of a follow its context ended (Ctrl-C): what the job did is not
// known here, never taken as done.
func interrupted(ctx context.Context, what string) error {
	return fmt.Errorf("interrupted before %s: `status` and `events` tell how it went: %w", what, ctx.Err())
}

// stopped answers a follow its context ended: from the job's end or loss when it was read
// (known), whatever stopped the follow; anything else is interrupted.
func (c *hostClient) stopped(ctx context.Context, w io.Writer, f *jobEvents, what string) (JobStatus, error) {
	if f.read() {
		return c.known(w, f)
	}
	return JobStatus{}, interrupted(ctx, what)
}

// known answers a follow from the job's end (endedAs), else its loss (f.read holds).
func (c *hostClient) known(w io.Writer, f *jobEvents) (JobStatus, error) {
	if f.final() != nil {
		return c.endedAs(w, f)
	}
	return JobStatus{}, fmt.Errorf("%s %s lost: %s", f.started.Job, f.started.Target, f.lost.Reason)
}

// rebootSeen is how a follow read the end of a job that scheduled a reboot: from GET job
// (seenLive), or from the journal (seenJournal).
type rebootSeen int

const (
	seenLive rebootSeen = iota
	seenJournal
)

// doneAs answers a job done: with the reboot or power-off it scheduled, it says so and where
// that reboot's outcome is read (rebootNote). The follow asks nothing more.
func (c *hostClient) doneAs(w io.Writer, j JobStatus, seen rebootSeen) (JobStatus, error) {
	if j.Reboot != nil {
		fmt.Fprintln(w, c.rebootNote(j, seen))
	}
	return j, nil
}

// rebootNotes is, per action a job schedules, what the VM does (counted down by rebootNote) and
// what follows it.
var rebootNotes = map[string]struct{ verb, then string }{
	"reboot":   {"reboots", " to run it — after it"},
	"poweroff": {"powers off", ", and its next start runs it — after that start"},
}

// rebootNote is the line a follow ends with at the reboot or power-off its job scheduled: the
// follow runs on the VM, so it never follows that reboot; status and events tell its outcome
// after it. It counts the drain down only from GET job's answer (seenLive) and a drain that is
// not 0: an end read from the journal was written a part of the drain ago. It never says the
// reboot is under way: a daemon that stops answering tells nothing of it.
func (c *hostClient) rebootNote(j JobStatus, seen rebootSeen) string {
	n, ok := rebootNotes[j.Reboot.Action]
	if !ok {
		n = rebootNotes["reboot"]
	}
	if seen == seenLive && j.Reboot.DrainSecs > 0 {
		n.verb += fmt.Sprintf(" in %d s", j.Reboot.DrainSecs)
	}
	ctl := c.ctl
	return fmt.Sprintf("%s done: the VM %s%s, `%s status` and `%s events` tell how it went", j.Kind, n.verb, n.then, ctl, ctl)
}

// logged prints j's log lines (from f.since on) and moves f.since past them.
func (c *hostClient) logged(w io.Writer, f *jobEvents, j JobStatus) {
	for _, l := range j.Log {
		fmt.Fprintf(w, "  %s\n", f.pr.LogLine(l))
	}
	f.since = max(f.since, j.LogTotal)
}

// unlogged says, of a job answered from its journaled end (never read done or failed from GET
// job), that its last log lines were not read — whatever kept them unread.
func (c *hostClient) unlogged(w io.Writer, f *jobEvents) {
	if f.job == nil && f.ended != nil && !f.unlogged {
		f.unlogged = true
		fmt.Fprintf(w, "the %s's last log lines were not read: its end is the journal's (`%s events`)\n",
			f.started.Job, c.ctl)
	}
}

// within is do, given wait of the client's seconds (the wait the request asks the daemon for) and
// the client's patience to answer.
func (c *hostClient) within(ctx context.Context, wait int, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(wait)*c.second()+c.patience())
	defer cancel()
	return c.do(ctx, method, path, body, out)
}

// await reads the journal's entries after f.after, waiting up to wait seconds for one, and
// the client's patience more for the answer. A context that ended is its error, whatever the
// request's.
func (c *hostClient) await(ctx context.Context, f *jobEvents, wait int) error {
	var a EventsAnswer
	if err := c.within(ctx, wait, http.MethodGet, fmt.Sprintf("/v1/events?after=%d&wait=%d", f.after, wait), nil, &a); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	if a.Truncated {
		f.after = nextAfter(f.after, a)
	}
	job := func(t *time.Time) bool { return t != nil && t.Equal(f.started.Started) }
	for _, e := range a.Events {
		f.after = e.Seq
		switch {
		case e.Kind == evJobEnded && job(e.Job):
			f.ended = &e
		case e.Kind == evJobLost && job(e.Job):
			f.lost = &e
		}
	}
	return nil
}

// readOn reads the journal on from f.after while each read moves it, until the job's end or loss
// is read: a journal longer than one answer is read to its end. A read that fails stops it.
func (c *hostClient) readOn(ctx context.Context, f *jobEvents) {
	for !f.blind && f.lost == nil && f.ended == nil {
		before := f.after
		if c.await(ctx, f, 0) != nil || f.after == before {
			return
		}
	}
}

// followJob is follow, answering the job as it ended. The job is told by its start, which the
// 202 that started it carries. Between two reads of its log, the journal's long poll wakes the
// follow at the job's end, whose entry tells the end when reading the job again then fails in any
// way (the daemon stopping for the reboot the job scheduled), or when another job took its place;
// a job.lost read likewise answers the loss. A 202 without
// the journal's number is followed by the job's log alone, which the follow says. A context that
// ends is never the job's end (stopped). Every request is bounded (its wait and the client's patience).
func (c *hostClient) followJob(ctx context.Context, w io.Writer, started JobStarted) (JobStatus, error) {
	f := &jobEvents{started: started, pr: runPrinter(w)}
	if f.pr.On {
		// A spinner below the job's log while it runs.
		wait := f.pr.Wait(strings.TrimSpace(started.Job + " " + started.Target))
		defer wait.Stop()
		w = wait
	}
	if started.Events == nil {
		f.blind = true
		fmt.Fprintf(w, "the event journal does not hold this %s's start (%s): it is followed by its log alone\n",
			started.Job, cmp.Or(started.EventsError, "no number given"))
	} else {
		f.after = *started.Events
	}
	for {
		var j JobStatus
		if err := c.within(ctx, 0, http.MethodGet, "/v1/job?since="+strconv.Itoa(f.since), nil, &j); err != nil {
			if ctx.Err() != nil {
				return c.stopped(ctx, w, f, started.Job+" ended")
			}
			if !f.read() {
				return j, err
			}
			// The job's end or loss was journaled: it is the answer, whatever this request met —
			// the daemon stopping for the reboot the job scheduled, or failing as it stops.
			return c.known(w, f)
		}
		if j.Started == nil || !j.Started.Equal(started.Started) {
			return c.notThisJob(ctx, w, j, f)
		}
		c.logged(w, f, j)
		switch j.State {
		case "done":
			f.job = &j
			return c.doneAs(w, j, seenLive)
		case "failed":
			f.job = &j
			return j, fmt.Errorf("%s failed: %s", j.Kind, j.Error)
		case "running":
		default:
			return j, fmt.Errorf("the job is %s", j.State)
		}
		err := errors.New("no journal")
		if !f.blind {
			err = c.await(ctx, f, 2)
		}
		if err != nil {
			if ctx.Err() != nil {
				return c.stopped(ctx, w, f, started.Job+" ended")
			}
			select { // read the job again, which tells why
			case <-ctx.Done():
				return c.stopped(ctx, w, f, started.Job+" ended")
			case <-time.After(2 * c.second()):
			}
		}
	}
}

// endedAs is the job's answer from its end (f.final), saying its last log lines were not read
// when it is the journal's (unlogged): failed, its error; done, doneAs. A follow that read the
// end from GET job answered there, so an end reaching endedAs is the journal's.
func (c *hostClient) endedAs(w io.Writer, f *jobEvents) (JobStatus, error) {
	c.unlogged(w, f)
	j := *f.final()
	if j.State == "failed" {
		return j, fmt.Errorf("%s failed: %s", j.Kind, j.Error)
	}
	return c.doneAs(w, j, seenJournal)
}

// notThisJob answers a follow whose job the daemon no longer holds (j is what it holds): from
// the job's end when the journal holds it (the next job took the slot since), else an error —
// lost (the journal's job.lost names it: the daemon restarted), or another job in its place, or
// none.
func (c *hostClient) notThisJob(ctx context.Context, w io.Writer, j JobStatus, f *jobEvents) (JobStatus, error) {
	c.readOn(ctx, f)
	this := f.started.Job + " " + f.started.Target
	if f.read() {
		return c.known(w, f)
	}
	switch {
	case ctx.Err() != nil:
		return c.stopped(ctx, w, f, f.started.Job+" ended")
	case j.Started == nil:
		return j, fmt.Errorf("the daemon holds no job now, not this %s: `status` and `events` tell how it went", this)
	}
	return j, fmt.Errorf("the daemon's job is now %s %s, not this %s: `status` and `events` tell how it went", j.Kind, j.Target, this)
}
