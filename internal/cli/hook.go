package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/norvexlabs/stowage/internal/gitcmd"
	"github.com/norvexlabs/stowage/internal/hook"
	"github.com/norvexlabs/stowage/internal/project"
	"github.com/norvexlabs/stowage/internal/spec"
)

func hookCmd(o *options) *cobra.Command {
	c := &cobra.Command{
		Use:   "hook",
		Short: "Ship a release from git's post-commit hook when a commit moves the version",
		Args:  cobra.NoArgs,
	}
	// A hook ship is the project's release: its background run takes no test flag.
	c.PersistentPreRunE = func(*cobra.Command, []string) error {
		if o.test.on() {
			return errors.New("hook: a commit ships the project's release, never a test one: the --test-… flags and --shapes are for ship")
		}
		return nil
	}
	c.AddCommand(postCommitCmd(o), hookInstallCmd(o))
	return c
}

func postCommitCmd(o *options) *cobra.Command {
	var channel, ship, commit string
	var disks bool
	c := &cobra.Command{
		Use:   "post-commit",
		Short: "When HEAD moved the version, start its ship in the background (always exits 0)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if ship != "" || commit != "" {
				if ship == "" || commit == "" {
					return errors.New("--ship and --commit go together")
				}
				return o.hookShip(cmd.Context(), channel, ship, commit, disks)
			}
			if err := o.postCommit(channel, disks || o.envDisks()); err != nil {
				fmt.Fprintf(o.err, "stowage hook: %v\n", err)
			}
			return nil
		},
	}
	c.Flags().StringVar(&channel, "channel", "", "channel (default: the one that moves latest, else the first)")
	c.Flags().StringVar(&ship, "ship", "", "ship this version now, under the hook's lock (what the background run does)")
	c.Flags().StringVar(&commit, "commit", "", "with --ship: the commit the project must be exactly at")
	c.Flags().BoolVar(&disks, "disks", false, "the ship publishes the disks (as ship --disks)")
	return c
}

// postCommit starts the release's ship in a session of its own when HEAD moved the version; it
// returns at once, so the commit never waits for its release.
func (o *options) postCommit(channel string, disks bool) error {
	p, err := o.open()
	if err != nil {
		return err
	}
	if channel == "" {
		channel = defaultChannel(p.Spec.Channels, p.Spec.ChannelNames())
	}
	if _, ok := p.Spec.Channels[channel]; !ok {
		return fmt.Errorf("channel %q is not declared (%s)", channel, strings.Join(p.Spec.ChannelNames(), ", "))
	}
	r, err := hook.Open(p.Root)
	if err != nil {
		return err
	}
	specRel, err := o.specInRepo(r, "HEAD")
	if err != nil {
		return err
	}
	d, err := hook.Detect(p, r)
	if err != nil {
		return err
	}
	if d.Version == "" {
		fmt.Fprintf(o.out, "stowage hook: %s\n", d.Reason)
		return nil
	}
	// Said at the commit, rather than by the background run's log.
	if err := p.Scheme.Guard(d.Version, o.now()); err != nil {
		return fmt.Errorf("version.scheme month_guard: %w; not shipped", err)
	}
	tag, err := p.Scheme.Tag(d.Version)
	if err != nil {
		return err
	}
	exe, err := o.executable()
	if err != nil {
		return err
	}
	args := []string{"-C", p.Root}
	if o.specPath != "" {
		spec, err := filepath.Abs(o.specPath)
		if err != nil {
			return err
		}
		args = append(args, "-f", spec)
	}
	args = append(args, "hook", "post-commit", "--channel", channel, "--ship", d.Version, "--commit", d.Commit)
	disks = disks || p.Spec.Shapes.Kairos.AlwaysDisks()
	if disks {
		args = append(args, "--disks")
	}
	// The untracked files are taken now, at the commit: a file staged for a later release never
	// reaches this one, however long its ship waits for the lock. A commit whose earlier ship
	// failed keeps the files taken then: a run again never takes the working tree's, which may
	// hold the next release's.
	kept := false
	rel, _, err := repoPath(r.Top, d.Commit, p.Root, true)
	if err != nil {
		return err
	}
	s, err := specAt(r, d.Commit, rel, specRel)
	if err != nil {
		return fmt.Errorf("%w; %s not shipped", err, d.Version)
	}
	// Said at the commit: the background ship checks the submodules out from the repository's
	// modules, which must hold the commits HEAD records.
	if _, err := r.CheckoutSubmodules(d.Commit, rel, ""); err != nil {
		return fmt.Errorf("%w; %s not shipped", err, d.Version)
	}
	if _, err := os.Stat(r.StagedDir(d.Commit)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the untracked files staged for %s: %w; %s not shipped", d.Commit, err, d.Version)
	} else if err == nil && declaresUntracked(s) {
		kept = true
		fmt.Fprintf(o.out, "stowage hook: the untracked files taken at this commit's first run are shipped (%s; remove it to take the working tree's)\n", r.StagedDir(d.Commit))
	} else {
		staged, err := stageUntracked(p, r, d.Commit, specRel)
		if err != nil {
			return fmt.Errorf("%w; %s not shipped", err, d.Version)
		}
		for _, s := range staged {
			fmt.Fprintf(o.out, "stowage hook: untracked %s taken for the ship\n", s)
		}
	}
	logPath := r.LogPath(p.Spec.Name, tag)
	if err := o.launch(exe, args, logPath); err != nil {
		if !kept {
			_ = os.RemoveAll(r.StagedDir(d.Commit))
		}
		return fmt.Errorf("start the ship of %s: %w", d.Version, err)
	}
	// The disks are said where they are decided: a release without them is one vm create refuses
	// unless the channel's disks boot it.
	with := ""
	switch {
	case disks:
		with = ", with its disks"
	case p.Spec.Shapes.Kairos != nil && len(p.Spec.Shapes.Kairos.DiskFormats) > 0:
		with = ", without disks (vm create of it refused unless the channel's disks boot it)"
	}
	fmt.Fprintf(o.out, "stowage hook: release %s: ship to channel %s started in the background%s\n  follow: tail -f %s\n", d.Version, channel, with, logPath)
	return nil
}

// hookShip is the background run: under the repository's hook lock (waiting for another hook
// ship to end), it ships version v from a checkout of commit, so the release is that commit
// whatever the working tree holds meanwhile.
func (o *options) hookShip(ctx context.Context, channel, v, commit string, disks bool) (err error) {
	fmt.Fprintf(o.out, "%s stowage hook: ship %s (commit %s) to channel %s\n", o.now().UTC().Format(time.RFC3339), v, commit, channel)
	root, err := filepath.Abs(o.root)
	if err != nil {
		return err
	}
	r, err := hook.Open(root)
	if err != nil {
		return err
	}
	id, err := r.Commit(commit)
	if err != nil {
		return err
	}
	rel, _, err := repoPath(r.Top, id, root, true)
	if err != nil {
		return err
	}
	spec, err := o.specInRepo(r, id)
	if err != nil {
		return err
	}
	unlock, err := hook.Lock(r.LockPath(), func() {
		fmt.Fprintln(o.out, "stowage hook: waiting for the hook ship running in this repository")
	})
	if err != nil {
		return err
	}
	defer unlock()
	top, remove, err := r.Checkout(id)
	if err != nil {
		return fmt.Errorf("check out %s: %w", id, err)
	}
	defer func() {
		if rerr := remove(); rerr != nil && err == nil {
			err = fmt.Errorf("remove the checkout of %s: %w", id, rerr)
		}
	}()
	// The submodules' content, which a checkout leaves out, from the repository's own modules;
	// before the untracked files, so one a submodule's commit records is refused as any other.
	subs, err := r.CheckoutSubmodules(id, rel, top)
	if err != nil {
		return fmt.Errorf("%s is not shipped: %w", v, err)
	}
	for _, s := range subs {
		fmt.Fprintf(o.out, "stowage hook: submodule %s checked out at %s\n", s.Path, s.Commit)
	}
	// The untracked files the working tree held at the commit, into the checkout. Under the lock:
	// a ship of the commit that ran first and published removed them, and a ship without the files
	// a commit declares is never made.
	if _, err := os.Stat(r.StagedDir(id)); errors.Is(err, os.ErrNotExist) {
		s, err := specAt(r, id, rel, spec)
		if err != nil {
			return err
		}
		if declaresUntracked(s) {
			return fmt.Errorf("%s is not shipped: no untracked files are staged for %s, whose spec declares some (a ship of it published already, which removed them: publish it again with stowage ship from a tree holding its files; or check %s out and run stowage hook post-commit there, which stages the working tree's)", v, id, id)
		}
	}
	copied, err := r.Unstage(id, top)
	if err != nil {
		return err
	}
	for _, c := range copied {
		fmt.Fprintf(o.out, "stowage hook: untracked %s copied into the checkout\n", c)
	}
	if err := o.inCheckout(top, rel, spec, root).ship(ctx, channel, 1, v, disks); err != nil {
		return err // the staged files kept, for its run by hand
	}
	// Published: its staged files go, and stale ones before it; the release stands either way.
	if err := r.Sweep(id, o.now()); err != nil {
		fmt.Fprintf(o.out, "stowage hook: warning: staged untracked files left in %s: %v\n", filepath.Dir(r.StagedDir(id)), err)
	}
	return nil
}

// stageUntracked stages, for the ship of commit id, every untracked file the commit's spec
// declares (images.<key>.untracked: the spec the ship builds with, whatever the working tree's
// holds), from the working tree as it is at the commit, and returns their paths (relative to the
// working tree's top level). A required one absent is refused. specRel is the spec's path in the
// repository (specInRepo), "" for the project's own.
func stageUntracked(p *project.Project, r hook.Repo, id, specRel string) ([]string, error) {
	rel, _, err := repoPath(r.Top, id, p.Root, true)
	if err != nil {
		return nil, err
	}
	s, err := specAt(r, id, rel, specRel)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, key := range s.ImageNames() {
		for _, u := range s.Images[key].Untracked {
			clean, _, ok, err := spec.UntrackedFile(p.Root, u.Path)
			if err != nil {
				return nil, fmt.Errorf("images.%s.untracked: %w", key, err)
			}
			if !ok && u.Required {
				return nil, fmt.Errorf("images.%s.untracked: %s is required and absent from the working tree", key, clean)
			}
			if ok {
				files = append(files, path.Join(filepath.ToSlash(rel), clean))
			}
		}
	}
	return files, r.Stage(id, files)
}

// specAt is the project's spec as commit id records it: at specRel ("": the project directory
// rel's stowage.yaml).
func specAt(r hook.Repo, id, rel, specRel string) (*spec.Spec, error) {
	if specRel == "" {
		specRel = filepath.Join(rel, project.SpecFile)
	}
	raw, ok, err := gitcmd.FileAt(r.Top, id, filepath.ToSlash(specRel))
	if err == nil && !ok {
		err = fmt.Errorf("%s is not committed", specRel)
	}
	if err != nil {
		return nil, fmt.Errorf("the spec at %s: %w", id, err)
	}
	s, err := spec.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("the spec at %s: %w", id, err)
	}
	return s, nil
}

// declaresUntracked reports whether an image of s declares untracked files.
func declaresUntracked(s *spec.Spec) bool {
	for _, key := range s.ImageNames() {
		if len(s.Images[key].Untracked) > 0 {
			return true
		}
	}
	return false
}

// inCheckout is o run on the project at rel (and the spec at spec, when set) in the checkout at
// top, reading a relative signing key from root, the project's own directory.
func (o *options) inCheckout(top, rel, spec, root string) *options {
	at := *o
	at.root = filepath.Join(top, rel)
	if spec != "" {
		at.specPath = filepath.Join(top, spec)
	}
	at.keyRoot = root
	return &at
}

func hookInstallCmd(o *options) *cobra.Command {
	var channel string
	var disks, preCommit bool
	c := &cobra.Command{
		Use:   "install",
		Short: "Write git's post-commit hook so it runs stowage hook post-commit for this project (and with --pre-commit, the pre-commit hook running stowage lint)",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			p, err := o.open()
			if err != nil {
				return err
			}
			if channel != "" {
				if _, ok := p.Spec.Channels[channel]; !ok {
					return fmt.Errorf("channel %q is not declared (%s)", channel, strings.Join(p.Spec.ChannelNames(), ", "))
				}
			}
			r, err := hook.Open(p.Root)
			if err != nil {
				return err
			}
			exe, err := o.executable()
			if err != nil {
				return err
			}
			// Git runs a hook from the working tree's top level: the project is named from there,
			// so the hook keeps working wherever the clone moves. Git resolves symbolic links in
			// the top level, so the project's path is resolved too.
			rel, _, err := repoPath(r.Top, "HEAD", p.Root, true)
			if err != nil {
				return err
			}
			spec, err := o.specInRepo(r, "HEAD")
			if err != nil {
				return err
			}
			projectArgv := []string{exe, "-C", rel}
			if spec != "" {
				projectArgv = append(projectArgv, "-f", spec)
			}
			argv := append(slices.Clone(projectArgv), "hook", "post-commit")
			if channel != "" {
				argv = append(argv, "--channel", channel)
			}
			if disks {
				argv = append(argv, "--disks")
			}
			type write struct {
				h    hook.Hook
				path string
				argv []string
			}
			hooks := []write{{hook.PostCommit, r.HookFile, argv}}
			if preCommit {
				// Only where the project is: git runs the hook in every working tree and branch.
				when := []string{path.Join(filepath.ToSlash(rel), project.SpecFile)}
				if spec != "" {
					when = []string{filepath.ToSlash(rel), filepath.ToSlash(spec)}
				}
				hooks = append(hooks, write{hook.PreCommit.When(when...), r.PreCommitFile, append(slices.Clone(projectArgv), "lint")})
			}
			// Each refusal before any write: a refused hook leaves the other as it was.
			for _, w := range hooks {
				if _, err := w.h.Check(w.path, w.argv); err != nil {
					return err
				}
			}
			for _, w := range hooks {
				replaced, err := w.h.Install(w.path, w.argv)
				if err != nil {
					return err
				}
				verb := "wrote"
				if replaced {
					verb = "updated"
				}
				fmt.Fprintf(o.out, "%s %s\n", verb, w.path)
			}
			return nil
		},
	}
	c.Flags().StringVar(&channel, "channel", "", "channel the hook ships to (default: the one that moves latest, else the first)")
	c.Flags().BoolVar(&disks, "disks", false, "every release the hook ships publishes its disks (without it, a commit made with STOWAGE_SHIP_DISKS=1 does)")
	c.Flags().BoolVar(&preCommit, "pre-commit", false, "also write git's pre-commit hook, which refuses a commit while stowage lint reports an error")
	return c
}

// repoPath is path (a directory when dir is set, else a file) relative to the repository's top
// level top, as the hook ships read it at commit rev: the path as written below the way into the
// repository (underTop), whose links the commit resolves, when rev records it there; else the
// path with every link resolved in the working tree (an untracked link to a committed directory).
// present is whether rev records the path chosen; rel is "" for a path outside the repository.
func repoPath(top, rev, path string, dir bool) (rel string, present bool, err error) {
	written, err := underTop(top, path)
	if err != nil {
		return "", false, err
	}
	resolved, err := relTo(top, path)
	if err != nil {
		return "", false, err
	}
	if !filepath.IsLocal(resolved) {
		resolved = ""
	}
	for _, c := range []string{written, resolved} {
		if c == "" {
			continue
		}
		var ok bool
		switch {
		case dir && c == ".":
			ok = true
		case dir:
			ok, err = gitcmd.Verify(top, rev+":"+filepath.ToSlash(c))
		default:
			_, ok, err = gitcmd.FileAt(top, rev, filepath.ToSlash(c))
		}
		if err != nil {
			return "", false, err
		}
		if ok {
			return c, true, nil
		}
	}
	return cmp.Or(written, resolved), false, nil
}

// relTo is path relative to top, symbolic links resolved on both sides.
func relTo(top, path string) (string, error) {
	t, err := filepath.EvalSymlinks(top)
	if err != nil {
		return "", err
	}
	p, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	return filepath.Rel(t, p)
}

// specInRepo is the -f spec's path relative to the repository's top level, "" without -f, as
// repoPath maps it. A spec outside the repository, or one commit rev does not record, is
// refused: a hook ship runs in a checkout of the commit, which does not have it.
func (o *options) specInRepo(r hook.Repo, rev string) (string, error) {
	if o.specPath == "" {
		return "", nil
	}
	abs, err := filepath.Abs(o.specPath)
	if err != nil {
		return "", err
	}
	rel, present, err := repoPath(r.Top, rev, abs, false)
	if err != nil {
		return "", fmt.Errorf("the spec %s: %w", abs, err)
	}
	if rel == "" {
		return "", fmt.Errorf("the spec %s is outside the repository: a hook ship runs in a checkout of the commit", abs)
	}
	if !present {
		return "", fmt.Errorf("the spec %s is not committed (at %s): a hook ship runs in a checkout of the commit", abs, rev)
	}
	return rel, nil
}

// underTop is path relative to the top level top: the outermost of its parent directories that
// resolves (links followed) to top or a directory under it is the way into the repository, taken
// as it resolves, and every component below it is kept as written, so a link inside the
// repository is the commit's to resolve; "" when none resolves into the repository.
func underTop(top, path string) (string, error) {
	t, err := filepath.EvalSymlinks(top)
	if err != nil {
		return "", err
	}
	rel := ""
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if d, err := filepath.EvalSymlinks(dir); err == nil {
			if in, err := filepath.Rel(t, d); err == nil && filepath.IsLocal(in) {
				below, err := filepath.Rel(dir, path)
				if err != nil {
					return "", err
				}
				rel = filepath.Join(in, below)
			}
		}
		if dir == filepath.Dir(dir) {
			return rel, nil
		}
	}
}
