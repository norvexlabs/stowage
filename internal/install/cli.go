package install

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"golang.org/x/term"

	"github.com/norvexlabs/stowage/internal/installerbin"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/tune"
)

// Command is the installer's command line: with no subcommand it installs (or finishes an
// install), as the bootstrap one-liner runs it. self is the running installer, which an install
// keeps.
func Command(r *Release, self string, stdout, stderr io.Writer) *cobra.Command {
	return newCommand(r, self, stdout, stderr, K8sOptions{Helm: ExecTool{Bin: "helm"}, Kubectl: ExecTool{Bin: "kubectl"}}, Terminal)
}

// newCommand is Command running helm and kubectl as tools gives them, asking with terminal, on
// this program's platform.
func newCommand(r *Release, self string, stdout, stderr io.Writer, tools K8sOptions, terminal func(accessible bool) Prompter) *cobra.Command {
	return newCommandOn(hostPlatform(), r, self, stdout, stderr, tools, terminal)
}

// newCommandOn is newCommand on platform (os/arch): every verb but an operator's machine's
// (operatorVerbs) refuses a platform other than the target's (onTargetOnly).
func newCommandOn(platform string, r *Release, self string, stdout, stderr io.Writer, tools K8sOptions, terminal func(accessible bool) Prompter) *cobra.Command {
	if r.Manifest.Bundled() {
		return vmCommand(r, self, stdout, stderr, terminal, clientTimes{})
	}
	o := Options{Out: stdout, Log: stderr, term: newRunTerm(stderr), Docker: ExecTool{Bin: "docker"}, SSH: ExecTool{Bin: "ssh"}, Self: self, K8s: tools,
		Tune: hostTune(r.Ctl(), runHost, tune.SystemLook, ""), Platform: platform}
	if _, err := os.Stat("/proc/self/exe"); err == nil {
		o.SelfExe = "/proc/self/exe" // the running file, even when its path was replaced since
	}
	var ports, sets, setFiles, domains []string
	var answers, to, secretsFile, loginFile string
	var noInput, accessible bool
	var given givenFlags
	var takesTLS bool // the running command is install or vm create, which alone take an answers file's tls section
	name := r.Spec.Name
	in := &Installer{R: r}
	// prepared: prepare gave in the run's options (in.O).
	var prepared bool
	// resultJSON: the verb prints its Result alone on standard output (--json, machineVerb).
	var resultJSON bool
	jsonFlag := func(c *cobra.Command, kind verbKind) {
		c.Flags().BoolVar(&resultJSON, "json", false, "print the run's result as one JSON object at its end, for a program; what the run prints otherwise goes to standard error")
		machineVerb(c, &resultJSON, stdout, in, kind, func() {
			if !prepared {
				in.O = o // a refusal before prepare took them, or in it
			}
		})
	}
	var dirGiven, dirVerb bool // --dir given; the running verb takes it (markDirVerbs)
	prepare := func() error {
		var err error
		if dirVerb && !dirGiven {
			if o.Dir, err = defaultDir(name, r.Ctl(), self, workDir()); err != nil {
				return err
			}
		}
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
			if err = o.readAnswersFile(answers, takesTLS); err != nil {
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
	root := &cobra.Command{
		Use:           r.Ctl(),
		Short:         fmt.Sprintf("Install and manage %s %s with Docker", name, r.Manifest.ProjectVersion),
		Version:       r.versionLine(),
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			takesTLS = true
			if err := prepare(); err != nil {
				return err
			}
			if !noInput {
				in.O.Prompt = terminal(accessible)
			}
			in.O.Cert, in.O.Key, in.O.CA, in.O.ClientCA = expandHome(in.O.Cert), expandHome(in.O.Key), expandHome(in.O.CA), expandHome(in.O.ClientCA)
			in.O.ACMECARoot = expandHome(in.O.ACMECARoot)
			if err := readRunFiles(&in.O, secretsFile, loginFile, given, cmd.InOrStdin()); err != nil {
				return err
			}
			if err := given.take(cmd.Context(), in, cmd.InOrStdin(), in.O.Prompt, time.Now(), func(g *Given, flag string) error {
				return in.useGiven(g, flag, in.shape())
			}); err != nil {
				return err
			}
			if in.O.Prompt != nil && !cmd.Flags().Changed("dir") {
				def := in.O.Dir
				a, err := in.O.Prompt.Ask(cmd.Context(), Form{
					Questions: []Question{{Title: "Install into", Key: "--dir", Required: true, Check: checkDir}},
					Defaults:  func(map[string]string) map[string]string { return map[string]string{"--dir": def} },
				})
				if err != nil {
					return err
				}
				in.O.Dir = expandHome(cmp.Or(a["--dir"], def))
			}
			if err := in.Install(cmd.Context()); err != nil {
				return err
			}
			in.Finished(cmd.Context(), onDocker)
			return nil
		},
	}
	root.SetOut(stdout) // --version, as every verb's output
	o.Dir = "./" + name
	dirFlag := func(c *cobra.Command) {
		c.Flags().Var(dirValue{&o.Dir, &dirGiven}, "dir", "install directory; without it, the installed "+r.Ctl()+"'s own directory, else")
	}
	dirFlag(root)
	rf := root.Flags()
	rf.StringSliceVar(&ports, "ports", nil, "a route's port, route=port (loopback mode; a re-run changes it)")
	rf.StringVar(&o.Address, "address", "", "loopback address the ports bind to, 127.x.x.x or ::1, default 127.0.0.1 (first install only)")
	rf.StringVar(&o.TLS, "tls", "", tlsHelp(in))
	rf.StringSliceVar(&domains, "domains", nil, "a route's domain, route=host: HTTPS (a re-run changes it)")
	rf.StringVar(&o.Cert, "cert", "", "--tls byo: the certificate chain, PEM, copied into the install (a re-run replaces it)")
	rf.StringVar(&o.Key, "key", "", "--tls byo: the certificate's private key, PEM, copied into the install")
	if r.Spec.Front.PublishCA != nil {
		rf.StringVar(&o.CA, "ca", "", "--tls byo: the CA the certificate chains to, PEM, published to the stack")
	}
	if len(clientAuthRoutes(r.Spec)) > 0 {
		rf.StringVar(&o.ClientCA, "client-ca", "", "the CA, PEM, the client certificates of the routes with client_auth chain to, copied into the install (a re-run replaces it; none removes it)")
	}
	acmeCAFlags(rf, r.Spec, &o, "a re-run")
	rf.IntVar(&o.HTTPPort, "http-port", 0, "the host port a TLS front serves HTTP on (default the project's front.http_port, else 80; a re-run changes it)")
	rf.IntVar(&o.HTTPSPort, "https-port", 0, "the host port a TLS front serves HTTPS on (default the project's front.https_port, else 443; a re-run changes it)")
	rf.StringVar(&o.Registry, "registry", "", "pull the images from this registry prefix, a mirror (first install only)")
	rf.StringVar(&o.RegistryCA, "registry-ca", "", "a PEM file of the CA the registry's certificate chains to, a mirror's own: kept in the install, given to the Docker daemon (first install only)")
	rf.Var(pathFlag{&loginFile}, "registry-login-file", "this install's own login, a Docker config holding one auths entry for the host of the release's registry or of the mirror (- for standard input): recorded beside the install (0600) before anything is pulled, its reads of that host take it; a re-run with it replaces it")
	ipv6Flag(rf, &o.IPv6, "IPv6 on the stack's network, so the front's IPv6 clients keep their address (Docker 27 or later); --ipv6=false turns it off (default off; on a re-run, the recorded choice)")
	tuneProfileFlag(rf, &o.TuneProfile, "the containers' tuning profile over the release's tune.profile ("+r.Spec.TuneProfile()+"): default (as fast as on the host's network) or network (the network profile's own settings too); release follows the release's again (default: on a re-run, the recorded choice)")
	rf.Var(interfacesValue{&o.Interfaces}, "interface", "a NIC of this host playing a role the release names (host.interfaces), ROLE=NIC (repeatable; ROLE= removes the record; a re-run changes it): where a service's address of its own is (services.<name>.interface); the VM names its NICs itself")
	rf.BoolVar(&o.Offline, "offline", false, "the images are already loaded: never log in or pull")
	rf.BoolVar(&o.DryRun, "dry-run", false, "check, print what would be written (secrets redacted), write nothing")
	hideFrontFlags(rf, r.Spec, frontFlagNames)
	rf.StringVar(&secretsFile, "secrets", "", "a first install's secrets: the file `secrets export` wrote, decrypted (- for standard input)")
	given.defineGiven(rf, "inputs and TLS material another install gives, a file in the clear (- for standard input); a re-run changes the recorded ones")
	given.defineKit(rf, "a handoff kit, or - for standard input: what it holds, taken as --given's")
	rf.StringArrayVar(&sets, "set", nil, "an input, KEY=VALUE (repeatable; a re-run changes the recorded one)")
	rf.StringArrayVar(&setFiles, "set-file", nil, "a file input's file, KEY=PATH (repeatable; a re-run changes the recorded one)")
	rf.StringVar(&answers, "answers", "", "a YAML file of inputs, KEY: value, and the front's tls section (a re-run changes the recorded ones)")
	rf.BoolVar(&noInput, "no-input", false, "never ask: an input nothing gave takes its default")
	rf.BoolVar(&o.NoProvision, "no-provision", false, "start the stack without running the provision hook (`provision` runs it later)")
	rf.BoolVar(&accessible, "accessible", false, "ask with plain line prompts (screen readers); also when ACCESSIBLE is set or TERM=dumb")
	jsonFlag(root, verbKind{})
	var statusJSON bool
	status := &cobra.Command{
		Use:   "status",
		Short: "What the install runs, its URLs and its services",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.StatusValues && !statusJSON {
				return errors.New("--values goes with --json")
			}
			err := prepare()
			if statusJSON {
				if err == nil {
					err = in.StatusJSON(cmd.Context())
				}
				return printStatusRefused(stdout, err)
			}
			if err != nil {
				return err
			}
			return in.Status(cmd.Context())
		},
	}
	dirFlag(status)
	status.Flags().BoolVar(&statusJSON, "json", false, "print the install's status as one JSON object, for a program (never an input's value but with --values)")
	status.Flags().BoolVar(&o.StatusValues, "values", false, "with --json, add the recorded values a configuration gives again: the inputs that are not secret, the TLS mode, the domains and the ports")
	root.AddCommand(status)
	var asJSON bool
	ps := &cobra.Command{
		Use:   "ps",
		Short: "The stack's services, their state and health",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			return in.Ps(cmd.Context(), asJSON)
		},
	}
	ps.Flags().BoolVar(&asJSON, "json", false, "Compose's JSON, one service per line")
	dirFlag(ps)
	var tail int
	var follow bool
	logs := &cobra.Command{
		Use:   "logs SERVICE",
		Short: "A service's last log lines",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := prepare(); err != nil {
				return err
			}
			return in.Logs(cmd.Context(), args[0], tail, follow)
		},
	}
	logs.Flags().IntVar(&tail, "tail", 200, fmt.Sprintf("how many lines (1 to %d)", maxLogTail))
	logs.Flags().BoolVarP(&follow, "follow", "f", false, "then the lines it writes, until interrupted")
	dirFlag(logs)
	root.AddCommand(ps, logs)
	for _, verb := range ServiceVerbs {
		c := &cobra.Command{
			Use:   verb + " SERVICE",
			Short: strings.ToUpper(verb[:1]) + verb[1:] + " one service of the stack",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := prepare(); err != nil {
					return err
				}
				return in.Service(cmd.Context(), verb, args[0])
			},
		}
		dirFlag(c)
		root.AddCommand(c)
	}
	var execStdin bool
	exec := &cobra.Command{
		Use:   "exec [--stdin] SERVICE -- COMMAND [ARG...]",
		Short: "Run a command in a running service's container (with a terminal when standard input is one); without one it reads this command's standard input only with --stdin; its exit status is the run's",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := prepare(); err != nil {
				return err
			}
			if cmd.ArgsLenAtDash() != 1 {
				return errors.New("exec SERVICE -- COMMAND: the command goes after --")
			}
			stdin := cmd.InOrStdin()
			f, ok := stdin.(*os.File)
			terminal := ok && term.IsTerminal(int(f.Fd()))
			if ok && !terminal && !execStdin && pipedInput(f) {
				in.O.logf("warning: this command's standard input is a pipe or a file, which exec passes only with --stdin (-i): the command reads none")
			}
			return in.Exec(cmd.Context(), args[0], args[1:], execInput(stdin, terminal, execStdin), terminal)
		},
	}
	exec.Flags().BoolVarP(&execStdin, "stdin", "i", false, "without a terminal, pass this command's standard input to the command; without it the command reads none")
	dirFlag(exec)
	var after string
	schemaCmd := &cobra.Command{
		Use:   "schema",
		Short: "The database's migration, the one the release kept for rollback recorded, and the rollback barriers after it",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			return in.Schema(cmd.Context(), after, asJSON)
		},
	}
	schemaCmd.Flags().StringVar(&after, "after", "", "the barriers after this migration (default: the one the kept release recorded)")
	schemaCmd.Flags().BoolVar(&asJSON, "json", false, "print the report as JSON")
	dirFlag(schemaCmd)
	var data bool
	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Remove the install's containers and networks; with --data its volumes and directory too",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			if !noInput {
				in.O.Prompt = terminal(accessible)
			}
			return in.Uninstall(cmd.Context(), data)
		},
	}
	unf := uninstall.Flags()
	unf.BoolVar(&data, "data", false, "delete the volumes and the install directory too (its secrets, the dumps, the release kept for rollback)")
	unf.BoolVarP(&o.Yes, "yes", "y", false, "uninstall without asking (the data kept, unless --data)")
	unf.BoolVar(&noInput, "no-input", false, "never ask: without --yes, refuse")
	unf.BoolVar(&accessible, "accessible", false, "confirm with a plain line prompt")
	unf.BoolVar(&o.DryRun, "dry-run", false, "print what would be removed and kept, change nothing")
	jsonFlag(uninstall, verbKind{uninstall: true})
	dirFlag(uninstall)
	root.AddCommand(exec, schemaCmd, uninstall)
	prov := &cobra.Command{
		Use:   "provision",
		Short: "Run the provision hook again on the running stack (idempotent; continues an unfinished one)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			return in.Provision(cmd.Context())
		},
	}
	prov.Flags().StringArrayVar(&sets, "set", nil, "correct an input only the hook reads, or set a value it returned or declares it returns (empty forgets it), KEY=VALUE (repeatable)")
	dirFlag(prov)
	root.AddCommand(prov)
	if c := kitCommand(r, stdout, stderr, terminal, dockerKitVerbs(in, prepare, dirFlag)); c != nil {
		root.AddCommand(c)
	}
	up := &cobra.Command{
		Use:   "upgrade",
		Short: fmt.Sprintf("Move an install of an earlier %s release to %s (dumps the database first; `rollback` goes back)", name, r.Manifest.ProjectVersion),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			if to != "" {
				if in.O.Offline {
					return refusal("leave out --offline, or upgrade with the new release's own installer", errors.New("--version fetches the release from the registry: --offline upgrades with the new release's own installer"))
				}
				return in.UpgradeTo(cmd.Context(), to, passed(cmd, "version", "unordered"))
			}
			if o.Unordered {
				return unorderedAlone("upgrade")
			}
			if !in.O.Offline {
				if done, err := in.UpgradeRevision(cmd.Context(), passed(cmd, "version")); done || err != nil {
					return err
				}
			}
			if !noInput {
				in.O.Prompt = terminal(accessible)
			}
			if err := in.Upgrade(cmd.Context()); err != nil {
				return err
			}
			if in.upgraded {
				in.Finished(cmd.Context(), onDocker)
			}
			return nil
		},
	}
	refusesKit(up, fmt.Sprintf("a re-run, `%s --dir <the install> --kit FILE`, gives it to the install", r.Ctl()))
	uf := up.Flags()
	uf.StringVar(&to, "version", "", "fetch the installer of this version (its latest revision, on the install's channel) from the install's registry, and upgrade with it")
	uf.BoolVar(&o.Unordered, "unordered", false, "with --version under a `command` version scheme, which an installer cannot run: upgrade to that version, its order checked by you")
	uf.StringArrayVar(&sets, "set", nil, "an input this release adds, KEY=VALUE (repeatable)")
	uf.StringArrayVar(&setFiles, "set-file", nil, "a file input this release adds, KEY=PATH (repeatable)")
	uf.StringVar(&answers, "answers", "", "a YAML file of the inputs this release adds, KEY: value")
	uf.StringSliceVar(&ports, "ports", nil, "the port of a route this release adds, route=port (loopback mode; default the release's front.loopback_ports)")
	uf.BoolVar(&noInput, "no-input", false, "never ask: an added input nothing gave takes its default")
	uf.BoolVar(&accessible, "accessible", false, "ask with plain line prompts")
	uf.BoolVar(&o.Offline, "offline", false, "the images are already loaded: never log in or pull")
	uf.BoolVar(&o.DryRun, "dry-run", false, "check, print the values that would change (secrets redacted), change nothing")
	uf.BoolVar(&o.NoProvision, "no-provision", false, "start the release without running the provision hook")
	jsonFlag(up, verbKind{})
	dirFlag(up)
	root.AddCommand(up)
	root.AddCommand(updatesCommand("upgrade", dirFlag, nil, func(cmd *cobra.Command, channel, version string) (Update, string, error) {
		if err := prepare(); err != nil {
			return Update{}, "", err
		}
		u, err := in.Updates(cmd.Context(), channel, version)
		return u, in.O.Dir, err
	}, stdout))
	back := &cobra.Command{
		Use:   "rollback",
		Short: "Go back to the release the last upgrade replaced; refused when the database moved past what it reads",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			return in.Rollback(cmd.Context())
		},
	}
	back.Flags().BoolVar(&o.Offline, "offline", false, "the images are already loaded: never log in or pull")
	back.Flags().BoolVar(&o.DryRun, "dry-run", false, "check (pulling the previous images the check reads), change nothing")
	jsonFlag(back, verbKind{})
	dirFlag(back)
	root.AddCommand(back)
	tablesBoot := dockerTablesBootCommand(in, prepare)
	dirFlag(tablesBoot)
	root.AddCommand(tablesBoot)
	reset := &cobra.Command{
		Use:   "reset-db",
		Short: "Wipe the data (the volumes data.reset names) and start again as first installed; the service stops meanwhile, nothing is dumped",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			if !noInput {
				in.O.Prompt = terminal(accessible)
			}
			return in.Reset(cmd.Context())
		},
	}
	rsf := reset.Flags()
	rsf.BoolVarP(&o.Yes, "yes", "y", false, "wipe without asking")
	rsf.BoolVar(&noInput, "no-input", false, "never ask: without --yes, refuse")
	rsf.BoolVar(&accessible, "accessible", false, "confirm with a plain line prompt")
	rsf.BoolVar(&o.DryRun, "dry-run", false, "print what would be wiped, change nothing")
	rsf.BoolVar(&o.NoProvision, "no-provision", false, "start the stack without running the provision hook")
	rsf.BoolVar(&o.NewBaseline, "new-baseline", false, "the install runs another schema baseline: wipe it and install this installer's release instead")
	dirFlag(reset)
	root.AddCommand(reset)
	var rotate func(cmd *cobra.Command, key, pass string, confirm func() error) error
	passes, replaces := rotations(r.Spec, onDocker)
	if passes || replaces != nil {
		rotate = func(cmd *cobra.Command, key, pass string, confirm func() error) error {
			if err := prepare(); err != nil {
				return err
			}
			// What the install's absence refuses comes before the question.
			if _, err := in.open(); isAbsent(err) {
				return err
			}
			if _, err := in.rotation(onDocker, key, pass); err != nil {
				return err
			}
			if err := confirm(); err != nil {
				return err
			}
			return in.RotateSecret(cmd.Context(), key, pass)
		}
	}
	var set func(cmd *cobra.Command, key, value string) error
	if slices.ContainsFunc(r.Spec.Secrets, func(s spec.Secret) bool { return s.Settable }) {
		set = func(cmd *cobra.Command, key, value string) error {
			if err := prepare(); err != nil {
				return err
			}
			return in.SetSecret(cmd.Context(), key, value)
		}
	}
	root.AddCommand(secretsCommand(name, func(args string) string { return in.secretsCmd(onDocker, args) }, stdout, stderr, func(c *cobra.Command) { dirFlag(c) }, rotate, passes, replaces, set, in.checkSetValue, terminal, func(_ *cobra.Command, recipients []string) ([]byte, error) {
		if err := prepare(); err != nil {
			return nil, err
		}
		return in.ExportSecrets(recipients)
	}, settableShow(r.Spec, func(cmd *cobra.Command, key string) (string, error) {
		if err := prepare(); err != nil {
			return "", err
		}
		return in.ShowSecret(cmd.Context(), key)
	})))
	if r.Spec.Shapes.Kubernetes != nil {
		root.AddCommand(k8sCommand(in, &o, prepare, terminal, &sets, &setFiles, &answers, &noInput, &accessible, func(c *cobra.Command, uninstall bool) {
			jsonFlag(c, verbKind{k8s: true, uninstall: uninstall})
		}))
	}
	if operatorVMVerbs(r) {
		root.AddCommand(vmCreateCommand(in, &o, prepare, terminal, &sets, &setFiles, &domains, &answers, &noInput, &accessible, &takesTLS))
	}
	root.AddCommand(mirrorCommand(in, &o, prepare), describeCommand(r, stdout))
	root.AddCommand(auditCommand(in, &o, prepare, dirFlag, stdout), sbomCommand(in, &o, prepare, dirFlag, stdout))
	root.AddCommand(tuneCommand(in, prepare, terminal, false))
	root.AddCommand(dockerHostCommands(in, prepare, dirFlag, stdout, stderr, terminal)...)
	regLogin := registryLoginCommand(in, &o, stdout, nil)
	dirFlag(regLogin)
	root.AddCommand(regLogin)
	// What a hook's Job and a handoff's Job run (a finish check's runs its own image alone).
	if r.Spec.Shapes.Kubernetes != nil && (r.Spec.Hooks.Provision != nil || len(r.Spec.Handoffs) > 0) {
		root.AddCommand(k8sHookPodCommand(stderr))
	}
	root.AddCommand(&cobra.Command{
		Use:   payload.ScriptCommand,
		Short: "Print the bootstrap script: this installer inside a shell script, as its image prints it",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			f, err := os.Open(self)
			if err != nil {
				return err
			}
			defer f.Close()
			return payload.Script(stdout, name, r.Ctl(), f)
		},
	})
	finish := func(cmd *cobra.Command, err error) error {
		if !resultJSON {
			return err
		}
		if !prepared {
			in.O = o
		}
		return in.printResult(cmd.Context(), stdout, verbKind{}, err)
	}
	onTargetOnly(root, r, platform, finish)
	guardStale(root, r, &o)
	markDirVerbs(root, &dirVerb)
	return root
}

// markDirVerbs makes each verb of root say, as it runs, whether it takes --dir: only those resolve
// the directory a run without it acts on (defaultDir); another (k8s, mirror, vm, tune) has none.
func markDirVerbs(root *cobra.Command, dirVerb *bool) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		for _, sub := range c.Commands() {
			walk(sub)
		}
		if run := c.RunE; run != nil {
			c.RunE = func(cmd *cobra.Command, args []string) error {
				*dirVerb = cmd.Flags().Lookup("dir") != nil
				return run(cmd, args)
			}
		}
	}
	walk(root)
}

// operatorVerbs are the verbs an operator's machine runs, on any platform: the bootstrap script,
// describe, the Kubernetes shape (helm and kubectl, from the operator's machine), the VM's
// first-boot material and its platform steps, the mirror, and cobra's help and completion. Every
// other verb works on an install on this host, a target, whose images are the target's platform's.
var operatorVerbs = []string{payload.ScriptCommand, "describe", "k8s", "vm", "mirror", "help", "completion"}

// onTargetOnly makes every verb of root but operatorVerbs refuse to run on platform when it is
// not the target's (installerbin.Target), naming it: an arm64 Docker host pulls the installer
// image's arm64 entry, whose installs would pull images for amd64. finish makes the refusal the
// verb's own (its --json Result).
func onTargetOnly(root *cobra.Command, r *Release, platform string, finish func(*cobra.Command, error) error) {
	if platform == installerbin.Target {
		return
	}
	image := r.Spec.Registry.Prefix + "/" + r.Spec.Name + "-installer:" + r.Manifest.Tag
	refusal := refuse(fmt.Sprintf("install from a %[1]s host: `docker run --rm --platform %[1]s %[2]s > %[3]s.sh` writes its bootstrap script", installerbin.Target, image, r.Spec.Name),
		"this installer is the %s build: %s installs on %s hosts alone (its images are built for it); here it runs %s alone",
		platform, r.Spec.Name, installerbin.Target, strings.Join(operatorVerbs[:5], ", "))
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c != root && slices.Contains(operatorVerbs, verbOf(root, c)) {
			return
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
		if c.RunE == nil && c.Run == nil {
			return
		}
		c.Run, c.PreRunE, c.PreRun = nil, nil, nil
		c.RunE = func(cmd *cobra.Command, _ []string) error { return finish(cmd, refusal) }
		if c.Annotations == nil {
			c.Annotations = map[string]string{}
		}
		c.Annotations[targetOnlyAnnotation] = installerbin.Target
	}
	walk(root)
}

// targetOnlyAnnotation marks a verb onTargetOnly made refuse, with the platform it runs on.
const targetOnlyAnnotation = "stowage.target-only"

// verbOf is the verb of root c is under: the name of its ancestor (or itself) right under root.
func verbOf(root, c *cobra.Command) string {
	for c.HasParent() && c.Parent() != root {
		c = c.Parent()
	}
	return c.Name()
}

// k8sCommand is `k8s`: the release on a Kubernetes cluster, with helm and kubectl. Every
// subcommand works in the current directory, where `upgrade --version` fetches an installer.
func k8sCommand(in *Installer, o *Options, prepare func() error, terminal func(bool) Prompter, sets, setFiles *[]string, answers *string, noInput, accessible *bool, jsonFlag func(c *cobra.Command, uninstall bool)) *cobra.Command {
	name, v := in.R.Spec.Name, in.R.Manifest.ProjectVersion
	var to, loginFile, secretsFile string
	var given givenFlags
	// One per subcommand: a flag writes its default into its variable when it is defined.
	var installTimeout, upTimeout, backTimeout time.Duration
	// run prepares the options, then asks on the terminal when the subcommand asks and the operator
	// did not say --no-input.
	run := func(cmd *cobra.Command, timeout time.Duration, asks bool, f func(context.Context) error) error {
		if err := prepare(); err != nil {
			return err
		}
		in.O.Dir, in.O.K8s.Timeout = ".", timeout
		if asks && !*noInput {
			in.O.Prompt = terminal(*accessible)
		}
		return f(cmd.Context())
	}
	// deployWith is run for what takes --given and --kit: what they give joins the inputs before f reads them.
	deployWith := func(cmd *cobra.Command, timeout time.Duration, f func(context.Context) error) error {
		return run(cmd, timeout, true, func(ctx context.Context) error {
			if err := readRunFiles(&in.O, secretsFile, loginFile, given, cmd.InOrStdin()); err != nil {
				return err
			}
			if err := given.take(ctx, in, cmd.InOrStdin(), in.O.Prompt, time.Now(), in.useK8sGiven); err != nil {
				return err
			}
			return f(ctx)
		})
	}
	k := &cobra.Command{
		Use:   "k8s",
		Short: fmt.Sprintf("Install and manage %s %s on Kubernetes, with helm and kubectl", name, v),
		Args:  cobra.NoArgs,
		// No Docker install's login file: the release's is its pull Secret.
		PersistentPreRun: func(*cobra.Command, []string) { in.noLoginFile = true },
	}
	pf := k.PersistentFlags()
	pf.StringVar(&o.K8s.Namespace, "namespace", name, "the release's namespace")
	pf.StringVar(&o.K8s.Release, "release", name, "the helm release's name")
	pf.StringVar(&o.K8s.Context, "kube-context", "", "the kubeconfig context (default: the current one)")
	deployFlags := func(c *cobra.Command, timeout *time.Duration, def time.Duration, what, whatFile string) {
		f := c.Flags()
		f.StringArrayVar(&o.K8s.Values, "values", nil, "a chart values file, given to helm after the installer's (repeatable)")
		f.StringVar(&o.K8s.Registry, "image-registry", "", "pull the chart and the images from this registry prefix, a mirror")
		f.BoolVar(&o.K8s.PullLogin, "image-pull-login", false, "write the cluster's pull Secret for the mirror's host from the Docker client's login (its user and password), which the installer reads the mirror with")
		f.Var(pathFlag{&loginFile}, "registry-login-file", "this release's own login, a Docker config holding one auths entry for the host its images come from (the release's registry or the mirror; - for standard input): the pull Secret is written from it, and a later run without it keeps it")
		f.StringVar(&o.RegistryCA, "registry-ca", "", "a PEM file of the CA the registry's certificate chains to, a mirror's own: the installer's reads trust it (the cluster's nodes must trust it already)")
		f.StringArrayVar(sets, "set", nil, what)
		f.StringArrayVar(setFiles, "set-file", nil, whatFile)
		f.StringVar(answers, "answers", "", "a YAML file of inputs, KEY: value")
		given.defineGiven(f, "the file of what another install gives, or - for standard input: its inputs, which on an upgrade replace the recorded ones and restart what reads them")
		given.defineKit(f, "a handoff kit, or - for standard input: its inputs, taken as --given's")
		f.BoolVar(noInput, "no-input", false, "never ask: an input nothing gave takes its default")
		f.BoolVar(accessible, "accessible", false, "ask with plain line prompts (screen readers); also when ACCESSIBLE is set or TERM=dumb")
		f.BoolVar(&o.DryRun, "dry-run", false, "check, print what would be applied (secrets redacted), change nothing")
		f.DurationVar(timeout, "timeout", def, "how long helm waits for the release to be ready before it rolls it back (not while it awaits its data: helm then neither waits nor rolls back)")
		f.BoolVar(&o.NoProvision, "no-provision", false, "deploy without running the provision hook (`k8s provision` runs it later)")
		f.VarPF(optionalBool{&o.K8s.UnsafeSysctls}, "unsafe-sysctls", "", "give the pods the network settings `k8s tune` lists, which each node's kubelet must allow; =false takes them away (default: the release's, none on an install)").NoOptDefVal = "true"
	}
	install := &cobra.Command{
		Use:   "install",
		Short: fmt.Sprintf("Install %s %s as a new helm release: its Secrets, then the chart (rolled back when not ready, unless it awaits its data)", name, v),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return deployWith(cmd, installTimeout, in.K8sInstall)
		},
	}
	deployFlags(install, &installTimeout, 10*time.Minute, "an input, KEY=VALUE (repeatable)", "a file input's file, KEY=PATH (repeatable)")
	install.Flags().StringVar(&secretsFile, "secrets", "", "a first install's secrets: the file `secrets export` wrote (on any shape), decrypted (- for standard input)")
	up := &cobra.Command{
		Use:   "upgrade",
		Short: fmt.Sprintf("Move the release to %s, or apply it again with new values; rolled back by helm when not ready", v),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if to != "" {
				return run(cmd, upTimeout, false, func(ctx context.Context) error {
					if given.any() {
						flag := given.name()
						return refuse("run "+in.k8sCtl("upgrade")+" --version "+to+" first, then the new release's installer with "+given.name(), "%s with --version: `%s --version %s` first, then the installer of %s (`docker run --rm %s/%s-installer:<its tag> > %s.sh`) takes `k8s upgrade %s FILE` with the same target", flag, in.k8sCtl("upgrade"), to, to, in.R.Spec.Registry.Prefix, in.R.Spec.Name, in.R.Spec.Name, flag)
					}
					if err := readRunFiles(&in.O, "", loginFile, given, cmd.InOrStdin()); err != nil {
						return err
					}
					return in.K8sUpgradeTo(ctx, to, passed(cmd, "version", "unordered", "registry-login-file"))
				})
			}
			if o.Unordered {
				return unorderedAlone("k8s upgrade")
			}
			return deployWith(cmd, upTimeout, in.K8sUpgrade)
		},
	}
	deployFlags(up, &upTimeout, 6*time.Minute, "an input, KEY=VALUE (repeatable): a recorded one is replaced, and what reads it restarted", "a file input's file, KEY=PATH (repeatable), replacing the recorded one as --set does")
	if c := kitCommand(in.R, o.Out, o.Log, terminal, k8sKitVerbs(in, o, func(cmd *cobra.Command, f func(context.Context) error) error {
		return run(cmd, 0, false, f)
	})); c != nil {
		k.AddCommand(c)
	}
	up.Flags().StringVar(&to, "version", "", "fetch the installer of this version (its latest revision, on the release's channel) from the release's registry, and upgrade with it")
	up.Flags().BoolVar(&o.Unordered, "unordered", false, "with --version under a `command` version scheme, which an installer cannot run: upgrade to that version, its order checked by you")
	back := &cobra.Command{
		Use:   "rollback",
		Short: "Roll the helm release back to its previous revision, or --revision N",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, backTimeout, false, in.K8sRollback)
		},
	}
	back.Flags().IntVar(&o.K8s.Revision, "revision", 0, "the helm revision to go back to (helm history lists them)")
	back.Flags().DurationVar(&backTimeout, "timeout", 6*time.Minute, "how long helm waits for the rolled-back release to be ready")
	back.Flags().BoolVar(&o.DryRun, "dry-run", false, "check, change nothing")
	var statusJSON bool
	status := &cobra.Command{
		Use:   "status",
		Short: "What the helm release runs, then helm's status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if o.StatusValues && !statusJSON {
				return errors.New("--values goes with --json")
			}
			if statusJSON {
				err := run(cmd, 0, false, in.K8sStatusJSON)
				return printStatusRefused(o.Out, err)
			}
			return run(cmd, 0, false, in.K8sStatus)
		},
	}
	status.Flags().BoolVar(&statusJSON, "json", false, "print the release's status as one JSON object, for a program (never an input's value but with --values)")
	status.Flags().BoolVar(&o.StatusValues, "values", false, "with --json, add the recorded inputs that are not secret")
	var resetTimeout time.Duration
	reset := &cobra.Command{
		Use:   "reset-db",
		Short: "Uninstall the release, delete its PersistentVolumeClaims and install it again with the same values, as first installed; the release is down meanwhile, nothing is dumped",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, resetTimeout, true, in.K8sReset)
		},
	}
	rf := reset.Flags()
	rf.BoolVarP(&o.Yes, "yes", "y", false, "wipe without asking")
	rf.BoolVar(noInput, "no-input", false, "never ask: without --yes, refuse")
	rf.BoolVar(accessible, "accessible", false, "confirm with a plain line prompt")
	rf.BoolVar(&o.DryRun, "dry-run", false, "print what would be deleted, change nothing")
	rf.StringVar(&o.RegistryCA, "registry-ca", "", "a PEM file of the CA the release's registry's certificate chains to, a mirror's own")
	rf.DurationVar(&resetTimeout, "timeout", 10*time.Minute, "how long helm and kubectl wait at each step")
	rf.BoolVar(&o.NoProvision, "no-provision", false, "install again without running the provision hook")
	rf.StringArrayVar(setFiles, "set-file", nil, "with --new-baseline, a file input the release adds, KEY=PATH (repeatable)")
	rf.BoolVar(&o.NewBaseline, "new-baseline", false, "the release runs another schema baseline: wipe it and install this installer's release instead")
	var uninstallTimeout time.Duration
	uninstall := &cobra.Command{
		Use:   "uninstall",
		Short: "Uninstall the release and what the installer made beside it (its Secrets, the provision hook's Secret, account and Job); its PersistentVolumeClaims only with --data or when answered",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, uninstallTimeout, true, in.K8sUninstall)
		},
	}
	uf := uninstall.Flags()
	uf.BoolVar(&o.K8s.Data, "data", false, "delete the release's PersistentVolumeClaims too: its data")
	uf.BoolVarP(&o.Yes, "yes", "y", false, "uninstall without asking (the data is kept unless --data)")
	uf.BoolVar(noInput, "no-input", false, "never ask: without --yes, refuse")
	uf.BoolVar(accessible, "accessible", false, "confirm with a plain line prompt")
	uf.BoolVar(&o.DryRun, "dry-run", false, "print what would be deleted, change nothing")
	uf.DurationVar(&uninstallTimeout, "timeout", 10*time.Minute, "how long helm and kubectl wait at each step")
	tuneCmd := &cobra.Command{
		Use:   "tune",
		Short: "Print the pods' network settings --unsafe-sysctls gives, the kubelet setting that allows them, and how the nodes are tuned",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return run(cmd, 0, false, func(context.Context) error { return in.K8sTune() })
		},
	}
	updates := updatesCommand("k8s upgrade", nil, func(f *pflag.FlagSet) {
		f.StringVar(&o.K8s.Registry, "image-registry", "", "read the release's registry at this prefix, a mirror, in place of the one its values record")
		f.StringVar(&o.RegistryCA, "registry-ca", "", "a PEM file of the CA the registry's certificate chains to, a mirror's own")
	}, func(cmd *cobra.Command, channel, version string) (u Update, runs string, err error) {
		err = run(cmd, 0, false, func(ctx context.Context) error {
			u, err = in.K8sUpdates(ctx, channel, version)
			return err
		})
		return u, fmt.Sprintf("release %s in %s", in.O.K8s.Release, in.O.K8s.Namespace), err
	}, o.Out)
	k.AddCommand(updates)
	jsonFlag(install, false)
	jsonFlag(up, false)
	jsonFlag(back, false)
	jsonFlag(uninstall, true)
	k.AddCommand(install, up, back, status, reset, uninstall, tuneCmd)
	// Without a hook, what ends the wait a finish check's --secrets install began (K8sProvision).
	if in.R.Spec.Hooks.Provision != nil || in.finishChecks() {
		prov := &cobra.Command{
			Use:   "provision",
			Short: "Run the provision hook again on the release, as a Job (idempotent; continues an unfinished one); ends the wait for its data of a release made with --secrets",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return run(cmd, 0, false, in.K8sProvision)
			},
		}
		pf := prov.Flags()
		pf.StringArrayVar(sets, "set", nil, "set a value the hook returned before or declares it returns (empty forgets it), KEY=VALUE (repeatable)")
		pf.StringVar(&o.RegistryCA, "registry-ca", "", "a PEM file of the CA the release's registry's certificate chains to, a mirror's own")
		k.AddCommand(prov)
	}
	var rotateTimeout time.Duration
	var rotate func(cmd *cobra.Command, key, pass string) error
	if passes, _ := rotations(in.R.Spec, onK8s); passes {
		rotate = func(cmd *cobra.Command, key, pass string) error {
			return run(cmd, rotateTimeout, false, func(ctx context.Context) error { return in.K8sRotateSecret(ctx, key, pass) })
		}
	}
	var threePasses func(cmd *cobra.Command, key, pass string, confirm func() error) error // the three passes alone: nothing to confirm
	if rotate != nil {
		threePasses = func(cmd *cobra.Command, key, pass string, _ func() error) error { return rotate(cmd, key, pass) }
	}
	show := settableShow(in.R.Spec, func(cmd *cobra.Command, key string) (v string, err error) {
		err = run(cmd, 0, false, func(ctx context.Context) error { v, err = in.K8sShowSecret(ctx, key); return err })
		return v, err
	})
	export := func(cmd *cobra.Command, recipients []string) (raw []byte, err error) {
		err = run(cmd, 0, false, func(ctx context.Context) error { raw, err = in.K8sExportSecrets(ctx, recipients); return err })
		return raw, err
	}
	k.AddCommand(secretsCommand(in.R.Spec.Name, func(args string) string { return in.secretsCmd(onK8s, args) }, o.Out, o.Log, func(c *cobra.Command) {
		if c.Name() == "rotate" {
			c.Flags().DurationVar(&rotateTimeout, "timeout", 6*time.Minute, "how long kubectl waits for each restarted workload to be ready")
		}
	}, threePasses, true, nil, nil, nil, nil, export, show))
	return k
}

// settableShow is show when the spec has a settable secret, else nil: `secrets show` is offered
// only where there is one to show.
func settableShow(sp *spec.Spec, show func(cmd *cobra.Command, key string) (string, error)) func(cmd *cobra.Command, key string) (string, error) {
	if slices.ContainsFunc(sp.Secrets, func(s spec.Secret) bool { return s.Settable }) {
		return show
	}
	return nil
}

// isTerminal reports whether w is a terminal: `secrets show` prints nowhere else.
var isTerminal = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// secretValue is the value `secrets set KEY` records: asked on terminal when standard input is
// one (the answer checked by check), else read from it.
func secretValue(cmd *cobra.Command, key string, check func(key, value string) error, terminal func(bool) Prompter, accessible bool) (string, error) {
	stdin := cmd.InOrStdin()
	if f, ok := stdin.(*os.File); !ok || !term.IsTerminal(int(f.Fd())) {
		v, err := readSetSecret(stdin)
		if err != nil {
			return "", fmt.Errorf("%s: %w", key, err) // checkSetSecret's refusal kept one; a read that failed, a failure
		}
		return v, nil
	}
	t := terminal(accessible)
	if t == nil {
		return "", refuse("", "%s: no terminal to ask on: pipe the value into this same command (printf '%%s\\n' \"$VALUE\" | …)", key)
	}
	a, err := t.Ask(cmd.Context(), Form{Questions: []Question{{Title: "The new value of " + key, Key: key, Required: true, Secret: true,
		Check: func(v string) error { return check(key, v) }}}})
	if err != nil {
		return "", err
	}
	return a[key], nil
}

// readSecretsArg reads --secrets' file, or standard input for "-".
func readSecretsArg(path string, stdin io.Reader) ([]byte, error) {
	return readStdinFlag("--secrets", path, stdin)
}

// secretsWithGiven refuses --secrets beside --given or --kit: one restores an install, the other
// gives one its inputs.
func secretsWithGiven(given givenFlags) error {
	return refuse("give --secrets or "+given.name()+", not both", "--secrets restores an install, %s gives one its inputs and TLS material: give one", given.name())
}

// readRunFiles reads what a run's --secrets (secretsFile) and --registry-login-file (loginFile)
// name, either standard input for -, into o: --secrets never beside --given or --kit, and
// standard input, read once, named by one flag alone.
func readRunFiles(o *Options, secretsFile, loginFile string, given givenFlags, stdin io.Reader) error {
	if secretsFile != "" {
		if given.any() {
			return secretsWithGiven(given)
		}
		var err error
		if o.Secrets, err = readSecretsArg(secretsFile, stdin); err != nil {
			return err
		}
	}
	if loginFile != "" {
		var err error
		if o.RegistryLogin, err = readLoginFlag(loginFile, stdin, secretsFile, given.given, given.kit); err != nil {
			return err
		}
	}
	return nil
}

// readLoginFlag reads the file --registry-login-file names (loginFile; nil for none), standard
// input for -, refused when another flag of the run (others: their values) names standard input
// too.
func readLoginFlag(loginFile string, stdin io.Reader, others ...string) ([]byte, error) {
	if loginFile == "" {
		return nil, nil
	}
	if loginFile == "-" && slices.Contains(others, "-") {
		return nil, errors.New("--registry-login-file and another flag both name standard input, which is read once")
	}
	return readFlagFile("--registry-login-file", loginFile, stdin, maxRegistryLogin)
}

// readStdinFlag reads the file flag names, standard input for -, up to one byte past
// maxSecretsFile, so its reader refuses it.
func readStdinFlag(flag, path string, stdin io.Reader) ([]byte, error) {
	return readFlagFile(flag, path, stdin, maxSecretsFile)
}

// readFlagFile reads the file flag names, standard input for -, up to one byte past limit. A
// path naming a descriptor (/dev/fd/N) is kept from the processes the run starts before it is
// read, whether the read succeeds or not (keepFromChildren).
func readFlagFile(flag, path string, stdin io.Reader, limit int64) ([]byte, error) {
	r := stdin
	if path != "-" {
		p := expandHome(path)
		keepFromChildren(p)
		f, err := os.Open(p)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", flag, err)
		}
		defer f.Close()
		r = f
	}
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", flag, err)
	}
	return raw, nil
}

// execInput is what exec passes the command: this command's standard input on a terminal, which
// the command's own terminal reads, or with --stdin (asked); else none, as the VM's exec, so a
// script's own input is never read unless it says so.
func execInput(stdin io.Reader, terminal, asked bool) io.Reader {
	if terminal || asked {
		return stdin
	}
	return nil
}

// pipedInput reports whether f is a pipe or a non-empty file: input a caller meant to pass (not
// /dev/null, a character device, nor an empty file).
func pipedInput(f *os.File) bool {
	st, err := f.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeNamedPipe != 0 || st.Mode().IsRegular() && st.Size() > 0
}

// secretsCommand is `secrets`: `rotate KEY [--stage | --finish]`, one pass of a rotated secret's
// rotation run by rotate (none without it) — or, for a key replaces names (nil: none), its one
// pass, RotateReplace, which rotate confirms (confirm) once its own checks passed; passes says a
// secret has rotation: true, whose three passes the help and the flags offer —, `set KEY`, the value read from standard input (asked on
// terminal when it is one) recorded by set (none without it), and `export`, the secrets export
// returns written where --output says (none without it); flags adds the shape's own flags to each.
// Its help names the verbs it has alone.
func secretsCommand(name string, cmdFor func(args string) string, stdout, stderr io.Writer, flags func(*cobra.Command), rotate func(cmd *cobra.Command, key, pass string, confirm func() error) error, passes bool, replaces func(key string) bool,
	set func(cmd *cobra.Command, key, value string) error, check func(key, value string) error, terminal func(accessible bool) Prompter,
	export func(cmd *cobra.Command, recipients []string) ([]byte, error), show func(cmd *cobra.Command, key string) (string, error)) *cobra.Command {
	var verbs []string
	for _, v := range []struct {
		on   bool
		what string
	}{{rotate != nil, "rotate one"}, {set != nil, "set one"}, {show != nil, "show a settable one"}, {export != nil, "export them all for a disaster recovery"}} {
		if v.on {
			verbs = append(verbs, v.what)
		}
	}
	short := "The install's secrets"
	switch n := len(verbs); {
	case n == 1:
		short += ": " + verbs[0]
	case n > 1:
		short += ": " + strings.Join(verbs[:n-1], ", ") + " or " + verbs[n-1]
	}
	s := &cobra.Command{Use: "secrets", Short: short, Args: cobra.NoArgs}
	if show != nil {
		c := &cobra.Command{
			Use:   "show KEY",
			Short: "Print the value the install records for a secret whose spec entry has settable: true (a login), on a terminal only: refused when standard output is a pipe or a file",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				if !isTerminal(stdout) {
					return refuse("", "%s: standard output is no terminal: `secrets show` prints a value on a terminal only, never into a pipe, a file or a log; `secrets export` carries the secrets encrypted", args[0])
				}
				v, err := show(cmd, args[0])
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(stdout, v)
				return err
			},
		}
		flags(c)
		s.AddCommand(c)
	}
	if set != nil {
		var accessible bool
		c := &cobra.Command{
			Use:   "set KEY",
			Short: "Record a value you choose for a generated secret whose spec entry has settable: true, read from standard input (asked, unechoed, on a terminal); the services reading it are recreated",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				v, err := secretValue(cmd, args[0], check, terminal, accessible)
				if err != nil {
					return err
				}
				return set(cmd, args[0], v)
			},
		}
		c.Flags().BoolVar(&accessible, "accessible", false, "on a terminal, ask with a plain line prompt")
		flags(c)
		s.AddCommand(c)
	}
	if rotate != nil {
		var stage, finish, yes, noInput, accessible bool
		const three = "--stage records a new value as KEY_NEXT, then a run without a flag makes it KEY and keeps the old one as KEY_PREVIOUS, then --finish drops KEY_PREVIOUS; the stack restarts at each pass"
		const one = "confirmed first (the services reading it are recreated, the old value is not kept)"
		var short string
		switch {
		case passes && replaces != nil:
			short = "Replace a generated secret: one with rotation: true in three passes (" + three + "), one with replace: true in one, " + one
		case passes:
			short = "Replace a generated secret with rotation: true in three passes: " + three
		default:
			short = "Replace a generated secret with replace: true in one pass, " + one
		}
		r := &cobra.Command{
			Use:   "rotate KEY",
			Short: short,
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				key, pass := args[0], RotateSwap
				one := replaces != nil && replaces(key)
				confirming := cmd.Flags().Changed("yes") || cmd.Flags().Changed("no-input") || cmd.Flags().Changed("accessible")
				switch {
				case stage && finish:
					return refuse("", "--stage and --finish are two passes: give one")
				case stage:
					pass = RotateStage
				case finish:
					pass = RotateFinish
				case one:
					pass = RotateReplace
				}
				// Called by rotate once its own checks passed (the key among them): a flag that
				// confirms nothing is refused only then, its fix holding.
				return rotate(cmd, key, pass, func() error {
					if pass != RotateReplace {
						if confirming {
							return refuse("", "--yes, --no-input and --accessible confirm the one pass of a secret with replace: true, which %s is not: leave them out", key)
						}
						return nil
					}
					if noInput && !yes {
						return refuse(cmdFor("rotate "+key+" --yes"), "secrets rotate %s replaces it at once, and --no-input asks nothing: give --yes", key)
					}
					return confirmReplace(cmd.Context(), terminal, yes, accessible, cmdFor("rotate "+key+" --yes"), key)
				})
			},
		}
		if passes {
			r.Flags().BoolVar(&stage, "stage", false, "the first pass of a secret with rotation: true: record a new value as KEY_NEXT, accepted but not used")
			r.Flags().BoolVar(&finish, "finish", false, "the last pass of a secret with rotation: true: drop KEY_PREVIOUS")
		}
		if replaces != nil {
			r.Flags().BoolVarP(&yes, "yes", "y", false, "replace a secret with replace: true without asking")
			r.Flags().BoolVar(&noInput, "no-input", false, "never ask: without --yes, refuse")
			r.Flags().BoolVar(&accessible, "accessible", false, "confirm with a plain line prompt")
		}
		flags(r)
		s.AddCommand(r)
	}
	if export != nil {
		var recipients []string
		var output string
		e := &cobra.Command{
			Use:   "export",
			Short: "Write the install's secrets (generated, given, the provision hook's) encrypted to age public keys: `install --secrets` takes them back, decrypted, on a machine made again",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				if len(recipients) == 0 {
					return refuse("", "--recipient is required: an age public key (age1…, or post-quantum age1pq1…, never both kinds) the file is encrypted to; its private key stays off this machine")
				}
				raw, err := export(cmd, recipients)
				if err != nil {
					return err
				}
				// Once the file is written: a refused export warns of nothing.
				warn := func() {
					if w := classicRecipientsWarning(recipients, "the secrets file is"); w != "" {
						fmt.Fprintln(stderr, w)
					}
				}
				if output == "-" {
					if _, err = stdout.Write(raw); err == nil {
						warn()
					}
					return err
				}
				f, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
				if err != nil {
					return fmt.Errorf("--output: %w", err)
				}
				if _, err := f.Write(raw); err != nil {
					f.Close()
					return err
				}
				if err := f.Close(); err != nil {
					return err
				}
				fmt.Fprintf(stdout, "wrote %s, encrypted to %d key(s): keep it off this machine\n", output, len(recipients))
				warn()
				return nil
			},
		}
		e.Flags().StringArrayVar(&recipients, "recipient", nil, "an age public key (age1…, or post-quantum age1pq1…) the file is encrypted to (repeatable; never both kinds)")
		e.Flags().StringVarP(&output, "output", "o", name+"-secrets.age", "the file written, never over another; - for standard output")
		flags(e)
		s.AddCommand(e)
	}
	return s
}

// rotations says which ways of `secrets rotate` the spec's secrets take on shape (rotateWay):
// passes, a secret takes the three passes; replaces, which key takes the one pass — nil when none.
func rotations(sp *spec.Spec, shape string) (passes bool, replaces func(key string) bool) {
	passes = slices.ContainsFunc(sp.Secrets, func(s spec.Secret) bool { return rotateWay(s, shape) == RotatePasses })
	if slices.ContainsFunc(sp.Secrets, func(s spec.Secret) bool { return rotateWay(s, shape) == RotateReplace }) {
		replaces = func(key string) bool {
			return slices.ContainsFunc(sp.Secrets, func(s spec.Secret) bool { return s.Key == key && rotateWay(s, shape) == RotateReplace })
		}
	}
	return passes, replaces
}

// confirmReplace asks before `secrets rotate` replaces key in one pass, unless yes; without a
// terminal it refuses, naming --yes.
func confirmReplace(ctx context.Context, terminal func(accessible bool) Prompter, yes, accessible bool, fix, key string) error {
	if yes {
		return nil
	}
	p := terminal(accessible)
	if p == nil {
		return refuse(fix, "secrets rotate %s replaces it at once and asks first, and there is no terminal to answer: give --yes", key)
	}
	a, err := p.Ask(ctx, Form{
		Questions: []Question{{Title: fmt.Sprintf("Replace %s now? Its services are recreated with a new value, and what was made with the old one (data it encrypted, a password another service keeps) no longer matches it; `secrets export` first keeps the old value", key),
			Key: "confirm", Choices: []Choice{{"no", "No, keep it"}, {"yes", "Yes, replace it"}}}},
		Defaults: func(map[string]string) map[string]string { return map[string]string{"confirm": "no"} },
	})
	if err != nil {
		return err
	}
	if a["confirm"] != "yes" {
		return ErrAborted
	}
	return nil
}

// mirrorCommand is `mirror`: a release carried, as one file, to a registry without internet.
func mirrorCommand(in *Installer, o *Options, prepare func() error) *cobra.Command {
	name := in.R.Spec.Name
	m := &cobra.Command{
		Use:   "mirror",
		Short: fmt.Sprintf("Carry %s's latest release to a registry without internet: export it to one file, import that file", name),
		Args:  cobra.NoArgs,
		// The operator's reads, never a Docker install's login.
		PersistentPreRun: func(*cobra.Command, []string) { in.noLoginFile = true },
	}
	var channel, output, to, version string
	var older bool
	var revision int
	var disks, shapes []string
	export := &cobra.Command{
		Use:   "export",
		Short: "Write the channel's latest release (or --version's), every artifact and signature, into one OCI layout archive",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := prepare(); err != nil {
				return err
			}
			formats := disks
			if !cmd.Flags().Changed("disks") {
				formats = nil
			} else if len(disks) == 1 && disks[0] == "none" || len(disks) == 0 {
				formats = []string{}
			}
			if revision != 0 && version == "" {
				return errors.New("--revision goes with --version")
			}
			if revision < 0 {
				return fmt.Errorf("--revision %d: a revision is 1 or more", revision)
			}
			req := MirrorExportRequest{Channel: channel, File: output, Version: version, Revision: revision, Formats: formats}
			if cmd.Flags().Changed("shapes") {
				req.Shapes = append([]string{}, shapes...)
			}
			return in.MirrorExport(cmd.Context(), req)
		},
	}
	ef := export.Flags()
	ef.StringVar(&channel, "channel", "", "the channel whose latest release is exported (default: this release's, "+in.R.Manifest.Channel+")")
	ef.StringVarP(&output, "output", "o", "", "the archive written (default: "+name+"-<tag>.oci.tar here); an existing file is refused")
	ef.StringSliceVar(&disks, "disks", nil, "the VM disk formats exported (default: all; none for no disk)")
	ef.StringVar(&version, "version", "", "export this release of the channel (its latest revision) instead of its latest")
	ef.IntVar(&revision, "revision", 0, "with --version: that revision")
	ef.StringSliceVar(&shapes, "shapes", nil, "the shapes the site runs (default: every shape): without kairos no OS bundle and no disk, without kubernetes no chart")
	imp := &cobra.Command{
		Use:   "import FILE",
		Short: "Push an exported archive into a registry (a mirror), by digest, under the tags it was published with",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := prepare(); err != nil {
				return err
			}
			if to == "" {
				return errors.New("--to: the registry prefix to import into is required")
			}
			return in.MirrorImport(cmd.Context(), args[0], to, older)
		},
	}
	imp.Flags().StringVar(&to, "to", "", "the registry prefix the release goes under, e.g. mirror.example:5000/"+name+" (the login is the Docker client's: `docker login`)")
	imp.Flags().StringVar(&o.RegistryCA, "registry-ca", "", "a PEM file of the CA the registry's certificate chains to")
	imp.Flags().BoolVar(&older, "older", false, "import a release that is an earlier publication of its channel than the mirror's (the channel went back where it is published: a yank)")
	m.AddCommand(export, imp)
	return m
}

// passed is the flags given to cmd, but for skip's, as the arguments that give them again.
func passed(cmd *cobra.Command, skip ...string) []string {
	var args []string
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if slices.Contains(skip, f.Name) || f.Name == "dir" {
			return
		}
		if s, ok := f.Value.(pflag.SliceValue); ok {
			for _, v := range s.GetSlice() {
				args = append(args, "--"+f.Name+"="+v)
			}
			return
		}
		args = append(args, "--"+f.Name+"="+f.Value.String())
	})
	return args
}

// optionalBool is a boolean flag that may be left out: --ipv6, --ipv6=false, or nil.
type optionalBool struct{ v **bool }

func (b optionalBool) String() string {
	if b.v == nil || *b.v == nil {
		return ""
	}
	return strconv.FormatBool(**b.v)
}

func (b optionalBool) Set(s string) error {
	v, err := strconv.ParseBool(s)
	if err != nil {
		return err
	}
	*b.v = &v
	return nil
}

func (optionalBool) Type() string     { return "bool" }
func (optionalBool) IsBoolFlag() bool { return true }

// ipv6Flag adds --ipv6 to f.
func ipv6Flag(f *pflag.FlagSet, v **bool, usage string) {
	f.VarPF(optionalBool{v}, "ipv6", "", usage).NoOptDefVal = "true"
}

// vmCreateCommand is `vm create`: the files a new VM of the release needs, on a hypervisor or a
// cloud (Installer.CreateVM).
func vmCreateCommand(in *Installer, o *Options, prepare func() error, terminal func(bool) Prompter, sets, setFiles, domains *[]string, answers *string, noInput, accessible, takesTLS *bool) *cobra.Command {
	name, m := in.R.Spec.Name, in.R.Manifest
	var c VMCreate
	var secretsFile, loginFile string
	vm := &cobra.Command{
		Use:   "vm",
		Short: fmt.Sprintf("Run %s on a VM of its own: its Kairos OS, from a disk image", name),
		Args:  cobra.NoArgs,
		// The operator's reads, never a Docker install's login (the VM's own is given over SSH).
		PersistentPreRun: func(*cobra.Command, []string) { in.noLoginFile = true },
	}
	create := &cobra.Command{
		Use:   "create",
		Short: fmt.Sprintf("Write a new VM's disk image of %s %s and its cloud-config, then print the platform's steps", name, m.ProjectVersion),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) (err error) {
			*takesTLS = true
			if err := prepare(); err != nil {
				return err
			}
			if !*noInput {
				in.O.Prompt = terminal(*accessible)
			}
			in.O.Cert, in.O.Key, in.O.CA, in.O.ClientCA = expandHome(in.O.Cert), expandHome(in.O.Key), expandHome(in.O.CA), expandHome(in.O.ClientCA)
			c.Progress = downloadProgress(in.O.logWriter())
			if c.RegistryLogin, err = readLoginFlag(loginFile, cmd.InOrStdin(), secretsFile); err != nil {
				return err
			}
			if secretsFile != "" {
				if c.Secrets, err = readSecretsArg(secretsFile, cmd.InOrStdin()); err != nil {
					return err
				}
			}
			return in.CreateVM(cmd.Context(), &c)
		},
	}
	f := create.Flags()
	machineFlags(f, &c, in.R.Spec, false)
	f.StringVar(&c.Out, "out", ".", "the directory the disk image and the cloud-config are written to")
	f.StringVar(&secretsFile, "secrets", "", "the install's secrets, the file `secrets export` wrote, decrypted: the first install waits for them, given over SSH, never in the cloud-config (refused with a secret input or TLS material)")
	tlsVM := "how the VM's front serves: none a VM can take (" + name + " offers " + strings.Join(in.R.Spec.Front.TLSModes, ", ") + ")"
	if remote := remoteModes(in.R.Spec.Front.TLSModes); len(remote) > 0 {
		tlsVM = "how the VM's front serves: " + strings.Join(remote, ", ") + "; default " + domainMode(remote) + " with --domains, else asked on a terminal"
	}
	if slices.Contains(in.R.Spec.Front.TLSModes, "byo") {
		tlsVM += "; byo with --cert and --key, given over SSH"
		f.StringVar(&o.Cert, "cert", "", "--tls byo: the certificate chain, PEM, given over SSH once the VM answers, never in the cloud-config")
		f.StringVar(&o.Key, "key", "", "--tls byo: the certificate's private key, PEM, given over SSH once the VM answers, never in the cloud-config")
		if in.R.Spec.Front.PublishCA != nil {
			f.StringVar(&o.CA, "ca", "", "--tls byo: the CA the certificate chains to, PEM, given over SSH once the VM answers and published to the stack")
		}
	}
	if len(clientAuthRoutes(in.R.Spec)) > 0 {
		f.StringVar(&o.ClientCA, "client-ca", "", "the CA, PEM, the client certificates of the routes with client_auth chain to, given over SSH once the VM answers")
	}
	f.StringVar(&o.TLS, "tls", "", tlsVM)
	f.StringSliceVar(domains, "domains", nil, "a route's domain, route=host: HTTPS")
	f.IntVar(&o.HTTPPort, "http-port", 0, "the VM's port a TLS front serves HTTP on (default the project's front.http_port, else 80)")
	f.IntVar(&o.HTTPSPort, "https-port", 0, "the VM's port a TLS front serves HTTPS on (default the project's front.https_port, else 443)")
	hideFrontFlags(f, in.R.Spec, []string{"tls", "domains", "cert", "key", "ca", "client-ca", "http-port", "https-port"}) // --address is the VM's own
	f.StringArrayVar(sets, "set", nil, "an input, KEY=VALUE (repeatable; never a secret input: --answers gives one)")
	f.StringArrayVar(setFiles, "set-file", nil, "a file input's file, KEY=PATH (repeatable; never a secret input: --answers gives one)")
	f.StringVar(answers, "answers", "", "a YAML file of inputs, KEY: value, and the front's tls section: secret inputs and TLS material are given over SSH once the VM answers, never in the cloud-config")
	f.BoolVar(noInput, "no-input", false, "never ask: what nothing gave takes its default")
	f.BoolVar(accessible, "accessible", false, "ask with plain line prompts (screen readers); also when ACCESSIBLE is set or TERM=dumb")
	f.StringVar(&o.Registry, "registry", "", "a registry prefix to read the disk and the VM's updates from, a mirror")
	f.StringVar(&o.RegistryCA, "registry-ca", "", "a PEM file of the CA the registry's certificate chains to, a mirror's own: trusted here and, through the cloud-config, by the VM")
	f.Var(pathFlag{&loginFile}, "registry-login-file", "a Docker config holding one auths entry, this VM's own login for the host of the release's registry or of the mirror, which its reads of that host take: given over SSH once the VM answers, never in the cloud-config")
	var sc VMCreate
	var so SeedOptions
	var seedLogin string
	stdout := o.Out // the command's standard output, which the seed alone goes to
	var diskOnly bool
	seed := &cobra.Command{
		Use:   "seed",
		Short: fmt.Sprintf("Print a new VM's first-boot material for %s %s as JSON, without creating the VM: its cloud-config, a one-time SSH host key and its disk image per platform by digest; never asks", name, m.ProjectVersion),
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			*takesTLS = true
			if diskOnly {
				d, err := func() (*VMDiskSet, error) {
					if err := prepare(); err != nil {
						return nil, err
					}
					in.O.Out = in.O.Log
					return in.SeedDiskSet(cmd.Context(), sc.Platform)
				}()
				if err != nil {
					return printStatusRefused(stdout, err)
				}
				return printJSON(stdout, d)
			}
			s, err := func() (*VMSeed, error) {
				if err := prepare(); err != nil {
					return nil, err
				}
				// No other flag of the seed reads standard input.
				var err error
				if so.RegistryLogin, err = readLoginFlag(seedLogin, cmd.InOrStdin()); err != nil {
					return nil, err
				}
				// Standard output is the seed's alone; nothing is asked.
				in.O.Out, in.O.Prompt = in.O.Log, nil
				return in.SeedVM(cmd.Context(), &sc, so)
			}()
			if err != nil {
				return printStatusRefused(stdout, err) // a refusal's object, as status --json's
			}
			return printJSON(stdout, s)
		},
	}
	sf := seed.Flags()
	machineFlags(sf, &sc, in.R.Spec, true)
	sf.StringVar(&so.Channel, "channel", "", "the channel the VM's updates and upgrades follow (default: the release's, "+m.Channel+")")
	sf.StringVar(&o.TLS, "tls", "", "how the VM's front serves: a mode the release offers a VM; byo makes the first install wait for the certificate, given over SSH (`install --given -`)")
	sf.BoolVar(&so.AwaitSecrets, "await-secrets", false, "the first install waits for a decrypted secrets export, given over SSH once the VM answers (`install --secrets -`)")
	sf.StringVar(&so.DiskDir, "disk-dir", "", "write --platform's disk into this directory, decompressed, and name it in the seed (disk_file); on metal-ipxe, the release's kernel, initrd and root filesystem out of it, named in netboot.files (the disk not kept); on metal, the machine's installer, <hostname>-installer.iso, the ISO with user_data written into it (0600, replaced at each run)")
	sf.StringSliceVar(domains, "domains", nil, "a route's domain, route=host: HTTPS")
	sf.IntVar(&o.HTTPPort, "http-port", 0, "the VM's port a TLS front serves HTTP on (default the project's front.http_port, else 80)")
	sf.IntVar(&o.HTTPSPort, "https-port", 0, "the VM's port a TLS front serves HTTPS on (default the project's front.https_port, else 443)")
	hideFrontFlags(sf, in.R.Spec, []string{"tls", "domains", "http-port", "https-port"})
	sf.StringArrayVar(sets, "set", nil, "an input, KEY=VALUE (repeatable; never a secret input)")
	sf.StringArrayVar(setFiles, "set-file", nil, "a file input's file, KEY=PATH (repeatable; never a secret input)")
	sf.StringVar(answers, "answers", "", "a YAML file of the non-secret inputs, KEY: value, and the front's tls section (no secret input, no certificate: those go after the boot, over SSH)")
	sf.StringVar(&o.Registry, "registry", "", "a registry prefix to read the disk and the VM's updates from, a mirror")
	sf.StringVar(&o.RegistryCA, "registry-ca", "", "a PEM file of the CA the registry's certificate chains to, a mirror's own: trusted here and, through the cloud-config, by the VM")
	sf.Var(pathFlag{&seedLogin}, "registry-login-file", "a Docker config holding one auths entry, the VM's own login for the host of the release's registry or of the mirror: checked, and named in the seed (registry_login) by its host alone; the program gives it over SSH once the VM answers (`registry-login -`)")
	sf.BoolVar(&diskOnly, "disk-only", false, "print the disk set a VM of --platform boots alone (format, platform, disk, app_gib), reading no machine setting: whether one can be made from the registry")
	var seedJSON bool
	sf.BoolVar(&seedJSON, "json", false, "print the seed as one JSON object (required: the seed is for a program)")
	_ = seed.MarkFlagRequired("json")
	var hk VMReach
	hostKey := &cobra.Command{
		Use:   "host-key HOSTNAME",
		Short: "Read the VM's own SSH host key through the key it is checked by, retire its seed's one-time key, and print the VM's key as JSON",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			k, err := func() (*VMHostKey, error) {
				if err := prepare(); err != nil {
					return nil, err
				}
				in.O.Out = in.O.Log
				hk.Host = args[0]
				return in.HostKey(cmd.Context(), hk)
			}()
			return printHostKey(stdout, in.O.Log, k, err, true)
		},
	}
	reachFlags(hostKey.Flags(), &hk.User, &hk.SSHKey, &hk.Address, &hk.KnownHostsLine)
	var hkJSON bool
	hostKey.Flags().BoolVar(&hkJSON, "json", false, "print the key as one JSON object (required: it is for a program)")
	_ = hostKey.MarkFlagRequired("json")
	vm.AddCommand(create, seed, hostKey, truenasCommand(os.Getenv), vsphereCommand(os.Getenv))
	if k := in.vmKitCommand(o, prepare, terminal); k != nil {
		vm.AddCommand(k)
	}
	return vm
}

// machineFlags are the flags giving a VM's platform and machine, which `vm create` and `vm seed`
// take into c: s is the release's spec. seed: `vm seed`'s, which never asks, so --platform (and
// metal's --device) is required there; `vm create` asks them on a terminal.
func machineFlags(f *pflag.FlagSet, c *VMCreate, s *spec.Spec, seed bool) {
	var keys []string
	for _, p := range Platforms {
		keys = append(keys, p.Key)
	}
	asked, device, baseURL := "; asked on a terminal", "; asked on a terminal", "; asked on a terminal"
	if seed {
		asked, device, baseURL = "; required", "; required with metal and metal-ipxe", "; required with metal-ipxe"
	}
	f.StringVar(&c.Platform, "platform", "", "where the VM runs: "+strings.Join(keys, ", ")+" (it decides the disk format and how the cloud-config reaches the VM)"+asked)
	f.StringVar(&c.Hostname, "hostname", "", "the VM's host name (default: "+s.Name+")")
	f.StringVar(&c.User, "user", "", "its administrator, in the admin group, who logs in over SSH (default: your user name, else sysadmin)")
	f.StringVar(&c.SSHKey, "ssh-key", "", "the administrator's SSH public key file (default: ~/.ssh/id_ecdsa.pub when it is P-384, else id_ed25519.pub, else id_rsa.pub)")
	f.StringVar(&c.Network, "network", "", "dhcp (default), static, or boot (metal-ipxe: the IPv4 address the network boot was given, static from then on)")
	f.StringVar(&c.Address, "address", "", "--network static: the address with its prefix, e.g. 192.0.2.10/24")
	f.StringVar(&c.Gateway, "gateway", "", "--network static: the gateway")
	f.BoolVar(&c.IPv6, "ipv6", false, "turn IPv6 on: the VM takes router advertisements (and DHCPv6 with dhcp), and its front IPv6 clients (default: no IPv6)")
	f.VarPF(optionalBool{&c.StackIPv6}, "stack-ipv6", "", "IPv6 on the stack's network alone, so the front's IPv6 clients keep their address without IPv6 on the VM's link (a client over an overlay interface); --stack-ipv6=false keeps it off with --ipv6 (default: --ipv6's)").NoOptDefVal = "true"
	f.Var(profileValue{&c.TuneProfile}, "tune-profile", "the VM's tuning profile over the release's tune.profile ("+s.TuneProfile()+"): default (Docker's path as fast as the VM's network) or network (a heavy network load)")
	f.StringVar(&c.Address6, "address6", "", "with --ipv6: a static IPv6 address with its prefix, e.g. 2001:db8::10/64, either network")
	f.StringVar(&c.Gateway6, "gateway6", "", "with --address6: the IPv6 gateway, link-local or in its subnet (default: the router advertisements')")
	f.StringSliceVar(&c.DNS, "dns", nil, "--network static: a DNS server (repeatable, or comma-separated)")
	f.StringArrayVar(&c.Hosts, "add-host", nil, fmt.Sprintf("a host record, NAME=IP (repeatable, at most %d): the VM and its stack's containers resolve NAME to IP", maxHosts))
	f.StringSliceVar(&c.SSHAllow, "ssh-allow", nil, "the sources SSH accepts, CIDR (repeatable, or comma-separated; default: every source)")
	f.StringVar(&c.Timezone, "timezone", "", "the VM's time zone, an IANA name such as Europe/Paris (default UTC)")
	f.StringArrayVar(&c.Interfaces, "interface", nil, "a NIC the release names (host.interfaces), ROLE=SPEC (repeatable): a secondary's dhcp, static,address=A/P or none (the default; an uplink of host.uplinks takes none of them), then mac= (default: generated on a hypervisor; a server's own on metal) and attach= (the hypervisor's network or bridge; default the primary's)")
	f.StringVar(&c.Device, "device", "", "metal, metal-ipxe: the disk the OS installs on, wiped — a path under /dev/ (a /dev/disk/by-id/ one names it whatever the boot order), or auto (the largest disk)"+device)
	f.StringVar(&c.BaseURL, "base-url", "", "metal-ipxe: the https URL the machine reads its boot script, the release's kernel, initrd and root filesystem and its cloud-config from"+baseURL)
}

// downloadProgress reports a download to w at every tenth of it: what a log that shows no progress
// bar gets (registry.WithProgress).
func downloadProgress(w io.Writer) func(done, total int64) {
	last := int64(-1)
	return func(done, total int64) {
		if total <= 0 {
			return
		}
		if tenth := done * 10 / total; tenth != last {
			last = tenth
			fmt.Fprintf(w, "  %d%% of %d MiB\n", tenth*10, total>>20)
		}
	}
}

// checkDir refuses a directory name holding a control character, which no unit file the install
// writes can name as it is; anything else is the file system's call.
func checkDir(v string) error {
	if strings.ContainsFunc(v, isControl) {
		return errors.New("a directory name cannot hold a control character (a line break, a tab, a NUL): the host's systemd units name it")
	}
	return nil
}

// expandHome expands a leading ~/ in a typed directory, as the shell does for --dir.
func expandHome(dir string) string {
	rest, ok := strings.CutPrefix(dir, "~/")
	if dir == "~" {
		rest, ok = "", true
	}
	if !ok {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return dir
	}
	return filepath.Join(home, rest)
}

func parsePorts(items []string) (map[string]int, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := map[string]int{}
	for _, it := range items {
		k, v, ok := strings.Cut(it, "=")
		n, err := strconv.Atoi(v)
		if !ok || err != nil {
			return nil, fmt.Errorf("--ports: %q is not route=port", it)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("--ports: %s given twice", k)
		}
		out[k] = n
	}
	return out, nil
}

// frontFlagNames are the install flags only a front takes.
var frontFlagNames = []string{"tls", "domains", "cert", "key", "ca", "client-ca", "acme-ca", "acme-ca-root", "http-port", "https-port", "ports", "address"}

// hideFrontFlags hides, for a project without a front, the flags of names f has; given, they are
// refused naming it (frontFlags).
func hideFrontFlags(f *pflag.FlagSet, s *spec.Spec, names []string) {
	if s.HasFront() {
		return
	}
	for _, name := range names {
		if f.Lookup(name) != nil {
			_ = f.MarkHidden(name)
		}
	}
}

// tlsHelp describes --tls for the modes this project offers.
func tlsHelp(in *Installer) string {
	offered := in.R.Spec.Front.TLSModes
	var defaults []string
	if m := domainMode(offered); m != "" {
		defaults = append(defaults, m+" with --domains")
	}
	if slices.Contains(offered, "byo") {
		defaults = append(defaults, "byo with --cert or --key")
	}
	if slices.Contains(offered, Loopback) {
		defaults = append(defaults, "else asked, or none")
	} else {
		defaults = append(defaults, "else asked")
	}
	return "how the front serves: " + strings.Join(modesHelp(offered), ", ") + "; default " + strings.Join(defaults, ", ") + " (a re-run moves between TLS modes)"
}

// modesHelp lists the TLS modes the project offers, none meaning loopback.
func modesHelp(offered []string) []string {
	var out []string
	for _, m := range offered {
		if m == Loopback {
			m += " (loopback)"
		}
		out = append(out, m)
	}
	return out
}

func parseDomains(items []string) (map[string]string, error) {
	if len(items) == 0 {
		return nil, nil
	}
	out := map[string]string{}
	for _, it := range items {
		k, v, ok := strings.Cut(it, "=")
		if !ok || k == "" || v == "" {
			return nil, fmt.Errorf("--domains: %q is not route=host", it)
		}
		if _, dup := out[k]; dup {
			return nil, fmt.Errorf("--domains: %s given twice", k)
		}
		out[k] = v
	}
	return out, nil
}

func parseSets(items []string) (map[string]string, error) {
	out := map[string]string{}
	for _, it := range items {
		k, v, ok := strings.Cut(it, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("--set: %q is not KEY=VALUE", it)
		}
		out[k] = v
	}
	return out, nil
}
