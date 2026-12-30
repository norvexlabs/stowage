package install

import (
	"archive/tar"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"golang.org/x/sync/errgroup"

	"github.com/norvexlabs/stowage/internal/flock"
	"github.com/norvexlabs/stowage/internal/installerbin"
	"github.com/norvexlabs/stowage/internal/payload"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/version"
)

// NextDir prefixes the directory (one per run, NextDir-*) holding the installer `upgrade --version`
// fetched while it runs; it is kept when that run fails, so its hints name a file that exists.
const NextDir = ".stowage-next"

// maxInstaller bounds the installer file read from an installer image: the executable with its
// payload (installerbin.MaxFile); tests shorten it.
var maxInstaller int64 = installerbin.MaxFile

// ExitCode is the exit status of an installer run as a child, which printed its own error.
type ExitCode int

func (e ExitCode) Error() string { return "exit status " + strconv.Itoa(int(e)) }

// UpgradeRevision is a plain `upgrade` run by the installer of the release the install runs: when
// the install's channel holds a later revision of that version, it upgrades to it as UpgradeTo does,
// so a fix shipped as a revision reaches the install. It answers false, doing nothing, when this
// installer carries another release (Upgrade moves to it), the install never pulls (made
// --offline), or the channel holds no later revision (none of this version on it, yanked or
// retired, logged): Upgrade then says the install already runs the release. A channel that cannot
// be read (the registry unreachable, a manifest unread) is an error: the install stays as it is.
func (in *Installer) UpgradeRevision(ctx context.Context, args []string) (bool, error) {
	env, err := in.open()
	if err != nil {
		return false, err
	}
	m := in.R.Manifest
	name, cur, rev, err := in.sameProject(env, m)
	if err != nil {
		return false, err
	}
	if !isAt(m.ProjectVersion, m.Revision, cur, rev) || !pinnedImages(env) {
		return false, nil
	}
	// What the install trusts, read from the installer it keeps: a failure there is that
	// installer's to tell (logged), and Upgrade says the install runs the release.
	trust, kept, err := in.installTrust(ctx, name, cur, rev, cur)
	if err != nil {
		in.O.logf("no later revision of %s %s looked for: %v", name, cur, err)
		return false, nil
	}
	prefix, _ := env.Get("STOWAGE_REGISTRY")
	c, err := in.registryClient(prefix)
	if err != nil {
		return false, err
	}
	latest, err := findRelease(ctx, c, prefix, name, kept.Manifest.Channel, cur, trust, in.O.logf)
	if _, refused := Refusal(err); refused {
		// The channel read, and holds no revision of this version to move to (yanked, retired):
		// Upgrade says the install runs the release.
		in.O.logf("no later revision of %s %s looked for: %v", name, cur, err)
		return false, nil
	}
	if err != nil {
		// The registry's read alone: the install stays as it is, and the upgrade fails.
		return false, fmt.Errorf("the channel could not be read: %w; the install stays on %s %s (revision %s)", err, name, cur, rev)
	}
	// findRelease kept the manifests of this version alone, as its scheme reads them.
	if latest.Revision <= m.Revision {
		return false, nil
	}
	return true, in.runFetched(ctx, c, prefix, name, latest, args)
}

// channelRelease is version v's latest revision not yanked on the channel of the install's
// release (it runs name cur, revision rev), signed by a key the install trusts, read from the
// registry the install pulls from, with that registry's client and prefix.
func (in *Installer) channelRelease(ctx context.Context, env *EnvFile, name, cur, rev, v string) (*release.Manifest, *registry.Client, string, *sigverify.Verifier, error) {
	trust, kept, err := in.installTrust(ctx, name, cur, rev, v)
	if err != nil {
		return nil, nil, "", nil, err
	}
	prefix, _ := env.Get("STOWAGE_REGISTRY")
	c, err := in.registryClient(prefix)
	if err != nil {
		return nil, nil, "", nil, err
	}
	channel := kept.Manifest.Channel
	m, err := findRelease(ctx, c, prefix, name, channel, v, trust, in.O.logf)
	if r, aerr := strconv.Atoi(rev); aerr == nil {
		err = overlapFirst(ctx, c, prefix, name, channel, cur, r, v, trust, in.dockerHop(), err)
	}
	return m, c, prefix, trust, err
}

// dockerHop is overlapFirst's keyHop of a Docker install: `upgrade --version`, whose
// installer the install then keeps, with the keys of the release it runs.
func (in *Installer) dockerHop() keyHop {
	return keyHop{
		upgrade: func(v string) string {
			return "run `" + shellQuote(in.ctl()) + " upgrade --version " + v + " --dir " + shellQuote(in.O.Dir) + "`"
		},
		then:  func(*release.Manifest) string { return "this command again" },
		takes: func(m *release.Manifest) bool { return m.Artifacts.Installer != "" },
	}
}

// keysWhy is why installTrust's refusal runs the kept installer.
const keysWhy = "it knows the keys the install trusts"

// keysUnknown is the cause of installTrust's refusal of a kept installer whose keys this one
// cannot tell, which a caller gives its own fix.
type keysUnknown struct{ error }

func (e keysUnknown) Unwrap() error { return e.error }

// installTrust is the keys an install trusts (it runs name cur, revision rev), and its kept
// release: the keys of the install's release decide; the installer run's only when it carries
// none (an install of a release from before its project signed): an older installer must not
// bring back a key a later release dropped. v is the version asked, which its refusal's fix names
// (empty: none).
func (in *Installer) installTrust(ctx context.Context, name, cur, rev, v string) (*sigverify.Verifier, *keptRelease, error) {
	kept, err := in.keptInstaller(ctx, name, cur, rev)
	if err != nil {
		return nil, nil, err
	}
	trust, err := in.trustOf(kept, v)
	return trust, kept, err
}

// trustOf is installTrust's keys of the kept release kept.
func (in *Installer) trustOf(kept *keptRelease, v string) (*sigverify.Verifier, error) {
	src, keys := in.ctl(), kept.Keys
	switch {
	case len(keys) == 0 && kept.Release == nil:
		// Another Stowage's payload may keep its keys elsewhere: none found is not none carried.
		return nil, refusal(sameArgs(in.ctl(), keysWhy, v), keysUnknown{fmt.Errorf("%s carries no key this installer finds, and %s: the keys the install trusts cannot be told; run its own installer", in.ctl(), kept.foreign())})
	case len(keys) == 0:
		src, keys = "this installer", in.R.Keys
	}
	return trusted(src, keys)
}

// UpgradeTo moves the install to version v of the project, on the channel the install's release
// came from: it fetches that release's installer from the registry the install pulls from (a
// mirror included, never another one), checks it carries v, and runs its `upgrade` with args.
// Among v's revisions the latest one not yanked is taken.
func (in *Installer) UpgradeTo(ctx context.Context, v string, args []string) error {
	env, err := in.open()
	if err != nil {
		return err
	}
	name, cur, rev, err := in.sameProject(env, in.R.Manifest)
	if err != nil {
		return err
	}
	if !pinnedImages(env) {
		return refusal("run the new release's installer, upgrade --dir "+in.O.Dir, errors.New("--version: this install was made with --offline and never pulls: run the new release's installer, `upgrade --dir "+in.O.Dir+"`"))
	}
	m, c, prefix, _, err := in.channelRelease(ctx, env, name, cur, rev, v)
	if err != nil {
		return err
	}
	if err := in.unorderedTo(m, cur, "upgrade", ""); err != nil {
		return err
	}
	// Ordered by the scheme the release records, as its own `upgrade` orders it; decided here
	// first, so nothing is fetched to be refused.
	order, err := compareTo(m, cur)
	if err != nil {
		return err
	}
	r, err := strconv.Atoi(rev)
	if err != nil {
		return fmt.Errorf("the install's revision %q is not a number", rev)
	}
	switch {
	case order > 0 || (order == 0 && r > m.Revision):
		return refuse(laterFix(in.ctl()), "%s runs %s %s (revision %s), after %s %s (revision %d): `%s rollback --dir %s` goes back one upgrade", in.O.Dir, name, cur, rev, name, m.ProjectVersion, m.Revision, in.ctl(), in.O.Dir)
	case order == 0 && r == m.Revision:
		in.nothing = true
		fmt.Fprintf(in.O.Out, "%s already runs %s %s (revision %s)\n", in.O.Dir, name, cur, rev)
		return nil
	}
	return in.runFetched(ctx, c, prefix, name, m, args)
}

// runFetched fetches the installer of release m from the registry c reads at prefix and runs
// its `upgrade` with args; the installer is kept when that fails.
func (in *Installer) runFetched(ctx context.Context, c *registry.Client, prefix, name string, m *release.Manifest, args []string) error {
	in.O.logf("fetching the installer of %s %s (revision %d, %s)", name, m.ProjectVersion, m.Revision, m.Tag)
	exe, _, err := in.fetchInstaller(ctx, c, prefix, m)
	if err != nil {
		return err
	}
	if err := in.runChild(ctx, exe, append([]string{"upgrade", "--dir", in.O.Dir}, args...)); err != nil {
		in.O.logf("the fetched installer is kept: %s", exe)
		return err
	}
	if err := os.RemoveAll(filepath.Dir(exe)); err != nil {
		in.O.logf("the fetched installer could not be removed: %v", err)
	}
	return nil
}

// scheme is the version scheme a release records; nil for a `command` scheme, the project's own
// program, which an install does not run.
func scheme(m *release.Manifest) (version.Scheme, error) {
	if m.Scheme.Provider == "command" {
		return nil, nil
	}
	s, err := version.NewScheme("", spec.Provider{Name: m.Scheme.Provider, Config: m.Scheme.Config})
	if err != nil {
		return nil, fmt.Errorf("%s: the release's version scheme: %w", m.Tag, err)
	}
	return s, nil
}

// compareTo orders the install's version cur against m's, by m's scheme: 0 when equal, which a
// `command` scheme decides by spelling only (and calls any other version earlier, leaving the
// order to the release's own upgrade).
func compareTo(m *release.Manifest, cur string) (int, error) {
	s, err := scheme(m)
	if err != nil {
		return 0, err
	}
	if s == nil {
		if cur == m.ProjectVersion {
			return 0, nil
		}
		return -1, nil
	}
	if err := s.Validate(cur); err != nil {
		return 0, fmt.Errorf("the install's version %q under %s's scheme: %w", cur, m.Tag, err)
	}
	return s.Compare(cur, m.ProjectVersion)
}

// unorderedTo refuses verb's --version to m when
// the scheme m records is a `command` scheme and m's version is not cur as written, unless
// O.Unordered: that scheme is the project's own command, which runs only where the project
// publishes, so whether m comes after cur is not known here. Its fix names no command line, which
// only the operator's shell holds (sudo, --dir, --channel, `k8s`, --namespace): it says to add
// --unordered to the same command, or run verb plain — verb as the operator types it (`upgrade`,
// `k8s upgrade`, `reset-db --new-baseline`). A plain verb follows the channel, which ship moves
// only to a release the scheme orders after the channel's, and is never refused so. retry, when
// not empty, replaces the fix's "add --unordered" (unorderedRefusal).
func (in *Installer) unorderedTo(m *release.Manifest, cur, verb, retry string) error {
	if !needsUnordered(m, cur) || in.O.Unordered {
		return nil
	}
	return unorderedRefusal(m.Name, m.ProjectVersion, cur, verb, retry)
}

// unorderedRefusal is unorderedTo's refusal of verb's --version v, from cur, of project name: the
// daemon's, and the VM client's before it asks for confirmation. Its reason says what --unordered
// does with v: upgrades to it, or with verbNewBaseline wipes the data and installs it. Its fix
// retries with --unordered: the same command with it added, or retry when not empty (the
// operator's command over SSH, to a caller that may not send unordered: the app socket).
func unorderedRefusal(name, v, cur, verb, retry string) error {
	then := "--unordered upgrades to it once you know it does"
	if verb == verbNewBaseline {
		then = "--unordered wipes the data and installs it once you know it comes after"
	}
	if retry == "" {
		retry = "run the same command again with --unordered added"
	}
	return refuse(retry+" (only if you checked "+v+" comes after "+cur+"), or a plain "+verb+" (the channel's release)",
		"%s orders its versions with its own command, which runs only where the project publishes, never in an installer: whether %s comes after %s, which the install runs, is not known here: %s", name, v, cur, then)
}

// verbNewBaseline is reset-db's crossing as the operator types it, a verb of unorderedRefusal and
// unorderedAlone.
const verbNewBaseline = "reset-db --new-baseline"

// needsUnordered reports whether a --version that finds the release m, from cur, needs
// --unordered: the scheme m records is a `command` scheme and m's version is not cur as written.
// It is the one rule unorderedTo refuses by and every hint naming such a --version decides by,
// always with the release that --version finds (its latest revision on the channel), never another.
func needsUnordered(m *release.Manifest, cur string) bool {
	return m.Scheme.Provider == "command" && m.ProjectVersion != cur
}

// unorderedFlag is " --unordered" when a hint's --version needs it (needsUnordered on the release
// that --version finds, which the hint holds).
func unorderedFlag(needed bool) string {
	if needed {
		return " --unordered"
	}
	return ""
}

// isVersion reports whether m is version v by m's own scheme (by spelling for a `command` scheme).
func isVersion(m *release.Manifest, v string) bool {
	s, err := scheme(m) // built once by readRelease
	if err != nil || s == nil {
		return err == nil && m.ProjectVersion == v
	}
	c, err := s.Compare(m.ProjectVersion, v)
	return err == nil && c == 0
}

// login is the Docker client's login (Options.Login).
func (o *Options) login() authn.Keychain {
	if o.Login != nil {
		return o.Login
	}
	return authn.DefaultKeychain
}

// mirrorPull is the Docker config of the pull Secret (secret) a cluster pulls from the mirror at
// prefix with (--image-pull-login): the user and password the Docker client's login holds for its
// host, said. A login it cannot write one from — none, a token alone, a user or a password alone —
// is refused: the run was asked for that Secret.
func (in *Installer) mirrorPull(prefix, secret string) ([]byte, error) {
	host := registryHost(prefix)
	reg, err := name.NewRegistry(host)
	if err != nil {
		return nil, fmt.Errorf("--image-registry %s: %w", prefix, err)
	}
	a, err := in.O.login().Resolve(reg)
	if err != nil {
		return nil, fmt.Errorf("the Docker client's login for %s: %w", host, err)
	}
	cfg, err := a.Authorization()
	if err != nil {
		return nil, fmt.Errorf("the Docker client's login for %s: %w", host, err)
	}
	user, pass := cfg.Username, cfg.Password
	if (user == "" || pass == "") && cfg.Auth != "" {
		raw, err := base64.StdEncoding.DecodeString(cfg.Auth)
		if err != nil {
			return nil, fmt.Errorf("the Docker client's login for %s: its auth is not base64", host)
		}
		user, pass, _ = strings.Cut(string(raw), ":")
	}
	fix := "docker login " + host + " with a read-only pull account, or point DOCKER_CONFIG at a config holding one"
	switch {
	case user != "" && pass != "":
		if in.O.DryRun {
			in.O.logf("note: a run writes the pull Secret %s from the Docker login for %s (user %s)", secret, host, user)
		} else {
			in.O.logf("note: the pull Secret %s holds the Docker login for %s (user %s), which anyone reading Secrets in the namespace reads: a long-lived, read-only pull account (DOCKER_CONFIG), as a password a credential helper renews expires there", secret, host, user)
		}
		return dockerAuths(host, user, pass)
	case cfg.IdentityToken != "" || cfg.RegistryToken != "" || user != "" || pass != "":
		return nil, refuse(fix, "--image-pull-login: the Docker login for %s holds no user and password a cluster's nodes pull with (a token, or a user or password alone)", host)
	}
	return nil, refuse(fix, "--image-pull-login: no Docker login for %s", host)
}

// keychain is the login the installer's registry reads use: the account the image pulls use
// (pullAccount: TOKEN_ENV's, the login held, the baked one on the release's own registry; the
// login held on a mirror); else anonymous on the registry of a project whose images are public;
// else the Docker client's own login.
func (in *Installer) keychain(prefix string) (authn.Keychain, error) {
	user, token, err := in.pullAccount(prefix)
	switch {
	case err != nil:
		return nil, err
	case token != "":
		return registry.Fixed(authn.FromConfig(authn.AuthConfig{Username: user, Password: token})), nil
	case in.R.Spec.Registry.Pull.Name == "none" && prefix == in.R.Spec.Registry.Prefix:
		return registry.Fixed(authn.Anonymous), nil
	}
	return in.O.login(), nil
}

// readers bounds the release manifests findRelease reads, and the revisions firstSigned checks, at
// once.
const readers = 8

// findRelease reads the release manifests of the project's release repository and returns
// version v's (by the scheme each records) on channel: its latest revision not yanked, refused
// unless it is signed by a key trust holds (nil: the install trusts no key, its project does not
// sign). A tag holding something else, or a pointer (whose manifest names another tag), is passed
// over; the channel's pointer, the reserved tags and signature tags are not read.
func findRelease(ctx context.Context, c *registry.Client, prefix, name, channel, v string, trust *sigverify.Verifier, logf func(string, ...any)) (*release.Manifest, error) {
	return findRevision(ctx, c, prefix, name, channel, v, 0, trust, logf)
}

// findRevision is findRelease of revision rev of v; 0 is its latest revision.
func findRevision(ctx context.Context, c *registry.Client, prefix, name, channel, v string, rev int, trust *sigverify.Verifier, logf func(string, ...any)) (*release.Manifest, error) {
	read, err := readChannel(ctx, c, prefix, name, channel)
	if err != nil {
		return nil, err
	}
	return read.revision(ctx, c, name, channel, v, rev, trust, logf)
}

// channelRead is the release repository's tags but the channel's pointer, the reserved tags and
// the signature tags, sorted, with each one's manifest (nil when it holds no release manifest)
// and digest, or the error its read ended with.
type channelRead struct {
	repo name.Repository
	tags []string
	ms   []*release.Manifest
	hs   []v1.Hash
	errs []error
}

// readChannel reads the release manifests of name's release repository at prefix, as findRelease
// judges them; an error is the listing's, each tag's own is in its errs.
func readChannel(ctx context.Context, c *registry.Client, prefix, name, channel string) (*channelRead, error) {
	return readReleases(ctx, c, prefix, name, channel, func(err error) bool { return errors.As(err, new(foreignManifest)) })
}

// readReleases is readChannel, a tag's error for which over answers true left in errs alone: any other
// stops the read.
func readReleases(ctx context.Context, c *registry.Client, prefix, name, channel string, over func(error) bool) (*channelRead, error) {
	repo, err := c.Repo(prefix + "/" + name + "-release")
	if err != nil {
		return nil, err
	}
	tags, err := c.Tags(ctx, repo)
	if err != nil {
		return nil, err
	}
	tags = slices.DeleteFunc(tags, func(t string) bool {
		return t == channel || slices.Contains(version.ReservedTags, t) || registry.IsReferrerTag(t)
	})
	slices.Sort(tags) // a tie between equal spellings does not depend on the registry's listing
	r := &channelRead{repo: repo, tags: tags, ms: make([]*release.Manifest, len(tags)), hs: make([]v1.Hash, len(tags)), errs: make([]error, len(tags))}
	// The first read that fails (but on a manifest of no release this Stowage reads, which a
	// caller may pass over) cancels the others: every caller fails on it, and it is the error
	// returned, never a sibling's cancellation.
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(readers)
	for i, t := range tags {
		g.Go(func() error {
			r.ms[i], r.hs[i], r.errs[i] = readRelease(gctx, c, repo.String(), t)
			if over(r.errs[i]) {
				return nil
			}
			return r.errs[i]
		})
	}
	if err := g.Wait(); err != nil {
		return r, err
	}
	return r, ctx.Err()
}

// failed is the first error a tag's read ended with: a manifest that cannot be read could be the
// release asked, so a choice among the manifests read fails closed on it.
func (r *channelRead) failed() error {
	for _, err := range r.errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// revision is findRevision's choice among the manifests read.
func (r *channelRead) revision(ctx context.Context, c *registry.Client, name, channel, v string, rev int, trust *sigverify.Verifier, logf func(string, ...any)) (*release.Manifest, error) {
	p, err := r.pick(ctx, c, name, channel, v, rev, trust, installTrustee, logf)
	if err != nil {
		return nil, err
	}
	if p.m.Yanked != nil {
		return nil, refuse("choose another version", "%s %s is yanked on %s: %s", name, v, channel, p.m.Yanked.Reason)
	}
	return p.m, nil
}

// picked is pick's answer: the release manifest and its digest.
type picked struct {
	m *release.Manifest
	h v1.Hash
}

// pick is version v's release on channel (revision rev; 0: its latest) among the manifests read:
// its latest revision signed by a key trust holds, one not yanked before a yanked one, which it
// answers when no revision not yanked is signed (the caller refuses or takes it). Who is how a
// refusal for want of a signature names the keys trusted and its fix.
func (r *channelRead) pick(ctx context.Context, c *registry.Client, name, channel, v string, rev int, trust *sigverify.Verifier, who trustee, logf func(string, ...any)) (picked, error) {
	repo, tags, ms, hs := r.repo, r.tags, r.ms, r.hs
	// Fail closed: a manifest that cannot be read could be V's latest revision.
	if err := r.failed(); err != nil {
		return picked{}, err
	}
	// V's candidates in order of preference: the latest revision, among equal revisions the
	// spelling typed, else the first tag in sorted order.
	var live, yanked []picked
	for i, t := range tags {
		m := ms[i]
		if m == nil || m.Name != name || m.Tag != t || m.Channel != channel || !isVersion(m, v) || (rev > 0 && m.Revision != rev) {
			continue
		}
		if m.Yanked != nil {
			yanked = append(yanked, picked{m, hs[i]})
		} else {
			live = append(live, picked{m, hs[i]})
		}
	}
	prefer := func(a, b picked) int {
		return cmp.Or(cmp.Compare(b.m.Revision, a.m.Revision), // the latest revision
			cmp.Compare(b2i(b.m.ProjectVersion == v), b2i(a.m.ProjectVersion == v))) // the spelling typed
	}
	slices.SortStableFunc(live, prefer)
	slices.SortStableFunc(yanked, prefer)
	// The first one signed by a trusted key, live ones first: a manifest without that signature
	// (pushed by someone without the key) is passed over — neither offered nor allowed to hide a
	// signed one — and a yank counts only signed too. One whose signatures cannot be read stops
	// the search: it may be the latest signed revision, and an older one must not stand in for
	// it. With none signed, the first refusal is the answer.
	var refused error
	x, ok, err := firstSigned(ctx, append(live, yanked...), func(ctx context.Context, x picked) error {
		return verifySigned(ctx, c, repo, x.h, x.m, trust, who)
	}, func(err error) {
		logf("passed over: %v", err)
		refused = cmp.Or(refused, err)
	})
	if err != nil {
		return picked{}, err
	}
	if ok {
		return x, nil
	}
	if refused != nil {
		return picked{}, refused
	}
	if rev > 0 {
		return picked{}, refuse("choose a revision published on "+channel, "%s %s (revision %d) is not published on %s in %s", name, v, rev, channel, repo)
	}
	return picked{}, refuse("choose a version published on "+channel, "%s %s is not published on %s in %s (a mirror holds the %s-release and %s-installer repositories too)", name, v, channel, repo, name, name)
}

// firstSigned is the first of xs, in their order, that check finds signed; false when it finds none
// so. An unsigned one (sigverify.ErrUnsigned) is given to passed, in order, and passed over; any
// other error of check ends the search with it, as the one it could not tell of may be the answer.
//
// The first is checked alone: signed, as a release is, it costs one check. The others are then checked
// readers at a time, but judged in the order of xs, whichever check ends first: what one after the
// answer found, an error included, decides nothing. The checks the answer leaves running are
// cancelled and waited for.
func firstSigned[T any](ctx context.Context, xs []T, check func(context.Context, T) error, passed func(error)) (T, bool, error) {
	var none T
	judge := func(x T, err error) (T, bool, error) {
		switch {
		case err == nil:
			return x, true, nil
		case errors.Is(err, sigverify.ErrUnsigned):
			passed(err)
			return none, false, nil
		}
		return none, false, err
	}
	if len(xs) == 0 {
		return none, false, nil
	}
	if x, ok, err := judge(xs[0], check(ctx, xs[0])); ok || err != nil {
		return x, ok, err
	}
	xs = xs[1:]
	// The answer cancels cctx, never before it is made: no check judged was cancelled by it.
	cctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	results := make([]chan error, len(xs))
	for i := range results {
		results[i] = make(chan error, 1)
	}
	var next atomic.Int64
	for range min(readers, len(xs)) {
		wg.Go(func() {
			for i := int(next.Add(1)) - 1; i < len(xs) && cctx.Err() == nil; i = int(next.Add(1)) - 1 {
				results[i] <- check(cctx, xs[i])
			}
		})
	}
	for i, x := range xs {
		var err error
		select {
		case err = <-results[i]:
		case <-ctx.Done():
			err = ctx.Err()
		}
		if x, ok, err := judge(x, err); ok || err != nil {
			return x, ok, err
		}
	}
	return none, false, nil
}

// foreignManifest is readRelease's answer that the registry holds a release manifest this Stowage
// does not read: an answer, not a registry that could not be read. Its message tells an install
// what to do; tag and err let another caller word its own.
type foreignManifest struct {
	tag string
	err error
}

func (e foreignManifest) Error() string {
	return fmt.Sprintf("release manifest %s could not be read (from another Stowage? run that release's installer): %v", e.tag, e.err)
}

func (e foreignManifest) Unwrap() error { return e.err }

// readRelease reads the release manifest under tag and its digest; nil when the tag holds
// something else or is gone. A manifest this installer cannot read, or whose scheme it cannot
// build, is an error.
func readRelease(ctx context.Context, c *registry.Client, repo, tag string) (*release.Manifest, v1.Hash, error) {
	ref, err := c.Tag(repo, tag)
	if err != nil {
		return nil, v1.Hash{}, err
	}
	a, h, err := c.GetArtifact(ctx, ref, release.MediaType)
	if errors.Is(err, registry.ErrNotArtifact) || (err == nil && a == nil) {
		return nil, v1.Hash{}, nil
	}
	if err != nil {
		return nil, v1.Hash{}, err
	}
	m, err := release.Decode(a.Data)
	if err == nil {
		err = m.Annotated(a.Annotations)
	}
	if err == nil {
		_, err = scheme(m)
	}
	if ne, ok := errors.AsType[*release.NeedsError](err); ok {
		// Never passed over as another Stowage's format: the release is this project's, and every
		// read fails closed on it, refused where the command answers (ExitRefusal).
		return nil, v1.Hash{}, fmt.Errorf("release manifest %s: %w", tag, ne)
	}
	if err != nil {
		return nil, v1.Hash{}, foreignManifest{tag, err}
	}
	return m, h, nil
}

// b2i is 1 for true.
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// newVerifier makes the verifier of what is trusted; a test replaces it with one of a Sigstore of its own.
var newVerifier = sigverify.New

// trusted is the verifier of the public keys a release carries, named by src (where they come
// from, for errors); nil when it carries none, its project not signing.
func trusted(src string, keys map[string][]byte) (*sigverify.Verifier, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	named := map[string][]byte{}
	for n, k := range keys {
		named[src+": "+n] = k
	}
	v, err := newVerifier(named)
	if err != nil {
		return nil, fmt.Errorf("trusted public keys: %w", err)
	}
	return v, nil
}

// trustee is how a refusal for want of a signature names the keys trusted (keys) and its fix.
type trustee struct{ keys, fix string }

// installTrustee is an install's: the keys it trusts.
var installTrustee = trustee{"a key this install trusts", "choose a release signed by a key the install trusts"}

// checkSigned refuses the release m, read from repo with the digest h, unless h carries a
// signature by a key trust holds, or by a workflow it holds run on m's own tag; with no trust (the
// install's project does not sign) nothing is checked. Once an install trusts a key, an unsigned release is refused: no silent downgrade.
func checkSigned(ctx context.Context, c sigverify.Registry, repo name.Repository, h v1.Hash, m *release.Manifest, trust *sigverify.Verifier) error {
	return verifySigned(ctx, c, repo, h, m, trust, installTrustee)
}

// verifySigned is checkSigned, its refusal worded by who.
func verifySigned(ctx context.Context, c sigverify.Registry, repo name.Repository, h v1.Hash, m *release.Manifest, trust *sigverify.Verifier, who trustee) error {
	if trust == nil {
		return nil
	}
	err := trust.VerifyRelease(ctx, c, repo.Digest(h.String()), m.ProjectVersion, m.Revision)
	if errors.Is(err, sigverify.ErrUnsigned) {
		return refuse(who.fix, "%s %s (revision %d, %s) is not signed by %s: refused (%w)", m.Name, m.ProjectVersion, m.Revision, m.Tag, who.keys, err)
	}
	if err != nil {
		return fmt.Errorf("%s %s (revision %d, %s): its signature could not be checked: %w", m.Name, m.ProjectVersion, m.Revision, m.Tag, err)
	}
	return nil
}

// keyHop is how a shape moves an install through a release (overlapFirst): upgrade is its
// command to version v, as the operator types it; then what to do once it ran, for release m;
// takes whether the shape installs m (it carries the shape's artifact, and the install did not go
// back from it).
type keyHop struct {
	upgrade func(v string) string
	then    func(m *release.Manifest) string
	takes   func(m *release.Manifest) bool
}

// overlapChecks bounds the versions overlapFirst reads the signatures of, the latest first.
const overlapChecks = 32

// overlapFirst is err, when it refuses a release because no key the install trusts signs it, with the
// release to upgrade to first named: of the versions on channel before version to (empty: any),
// the latest whose release `upgrade --version` would take (revision: its latest revision signed by
// a key trust holds, not yanked) comes after the release the install runs (version cur, revision
// rev) and is one the shape takes. A project that changes its signing key publishes such a
// release, listing the old and the new key and signed by the old one; an install that has not run
// it moves through it. Versions are ordered by one scheme, the latest-tagged candidate's: a
// version it cannot read, or a `command` scheme, which the installer does not run, is passed
// over. Without such a release among the overlapChecks latest versions, or when a read fails, err
// is returned as it is: the hint names a release only when its command would take it.
func overlapFirst(ctx context.Context, c *registry.Client, prefix, name, channel, cur string, rev int, to string, trust *sigverify.Verifier, x keyHop, err error) error {
	if _, ok := Refusal(err); !ok || trust == nil || !errors.Is(err, sigverify.ErrUnsigned) {
		return err
	}
	read, rerr := readChannel(ctx, c, prefix, name, channel)
	if rerr != nil {
		return err
	}
	var ref version.Scheme
	var vs []string
	for i := len(read.tags) - 1; i >= 0; i-- {
		m := read.ms[i]
		if read.errs[i] != nil || m == nil || m.Name != name || m.Tag != read.tags[i] || m.Channel != channel || m.Scheme.Provider == "command" || slices.Contains(vs, m.ProjectVersion) {
			continue
		}
		if ref == nil {
			if ref, rerr = scheme(m); rerr != nil {
				return err
			}
		}
		if ref.Validate(m.ProjectVersion) != nil {
			continue
		}
		if to != "" {
			if o, cerr := ref.Compare(m.ProjectVersion, to); cerr != nil || o >= 0 {
				continue // to, or after it
			}
		}
		if o, cerr := ref.Compare(m.ProjectVersion, cur); cerr != nil || o < 0 {
			continue // before the release the install runs
		}
		vs = append(vs, m.ProjectVersion)
	}
	slices.SortStableFunc(vs, func(a, b string) int {
		o, _ := ref.Compare(b, a) // validated: the latest first
		return o
	})
	quiet := func(string, ...any) {}
	for _, v := range vs[:min(len(vs), overlapChecks)] {
		m, ferr := read.revision(ctx, c, name, channel, v, 0, trust, quiet)
		if _, refused := Refusal(ferr); refused {
			continue // none signed, or yanked
		}
		if ferr != nil {
			return err
		}
		if later, lerr := laterRelease(m, cur, rev); lerr != nil || !later || !x.takes(m) {
			continue
		}
		return refusal(x.upgrade(v)+" first, then "+x.then(m), fmt.Errorf("%w; %s %s (revision %d) is the latest release on %s after the one the install runs that a key it trusts signs: upgrade to it first (if the project changed its signing key, a release listing the old and the new key is the one to cross)", err, name, v, m.Revision, channel))
	}
	return err
}

// fetchInstaller pulls m's installer image by digest (its image for the platform this installer
// runs on), writes its executable in NextDir and returns
// its path, with its payload, once that is checked to carry m: the manifest as published, but for
// the installer's own digest and a yank, which the payload never records.
func (in *Installer) fetchInstaller(ctx context.Context, c *registry.Client, prefix string, m *release.Manifest) (string, payload.Files, error) {
	if m.Artifacts.Installer == "" {
		return "", nil, fmt.Errorf("%s %s (%s) has no installer", m.Name, m.ProjectVersion, m.Tag)
	}
	ref, err := c.Digest(prefix+"/"+m.Name+"-installer", m.Artifacts.Installer)
	if err != nil {
		return "", nil, err
	}
	// The installer index's image for the platform this one runs on: a target's is the target's
	// (Command refuses another), an operator's machine its own (a Kubernetes upgrade's).
	platform, err := v1.ParsePlatform(in.O.platform())
	if err != nil {
		return "", nil, err
	}
	img, err := c.ImageFor(ctx, ref, *platform)
	if errors.Is(err, registry.ErrNoPlatform) && in.O.platform() != installerbin.Target {
		// An installer a stowage before 0.40.0 published is one image, of the target's platform.
		return "", nil, refuse(fmt.Sprintf("run the same command from a %s machine: every installer image has its executable", installerbin.Target),
			"the installer of %s %s (%s) has none for this machine, %s (one a stowage before 0.40.0 published is a %s image alone): %v",
			m.Name, m.ProjectVersion, m.Tag, in.O.platform(), installerbin.Target, err)
	}
	if err != nil {
		return "", nil, err
	}
	layers, err := img.Layers()
	if err != nil {
		return "", nil, fmt.Errorf("%s: %w", ref, err)
	}
	if len(layers) != 1 {
		return "", nil, fmt.Errorf("%s: %d layers, an installer image has one", ref, len(layers))
	}
	dir, err := os.MkdirTemp(in.O.Dir, NextDir+"-") // 0700, one per run
	if err != nil {
		return "", nil, err
	}
	exe := filepath.Join(dir, providers.Ctl(m.ShortName))
	if err := extract(layers[0], providers.Ctl(m.ShortName), exe); err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("%s: %w", ref, err)
	}
	files, err := readPayload(exe)
	if err == nil {
		err = carries(files, m)
	}
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("%s: %w", ref, err)
	}
	return exe, files, nil
}

// layer is the part of an image layer extract reads.
type layer interface {
	Uncompressed() (io.ReadCloser, error)
}

// extract writes the file called file of a layer to dst, executable by its owner only. The layer
// is read to its end, so its digest is checked.
func extract(l layer, file, dst string) error {
	rc, err := l.Uncompressed()
	if err != nil {
		return err
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	found := false
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if h.Name != file {
			continue
		}
		if found || h.Typeflag != tar.TypeReg {
			return fmt.Errorf("%s is not one regular file", file)
		}
		if h.Size > maxInstaller {
			return fmt.Errorf("%s: %d bytes, more than %d", file, h.Size, maxInstaller)
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		found = true
	}
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("no %s in the layer", file)
	}
	return nil
}

// readPayload reads an installer's payload (payload.Read); tests replace it to count the reads.
var readPayload = payload.Read

// carries checks that the installer whose payload is files carries the release m, by its release
// manifest alone: the installer of a release a newer Stowage built carries a spec this one may not
// read, and its own run reads it.
func carries(files payload.Files, m *release.Manifest) error {
	got, err := payloadRelease(files)
	if err != nil {
		return err
	}
	same, err := sameBuild(got, m)
	if err != nil {
		return err
	}
	if !same {
		return fmt.Errorf("the installer carries %s %s (revision %d, %s), not the release %s", got.Name, got.ProjectVersion, got.Revision, got.Tag, m.Tag)
	}
	return nil
}

// sameBuild: copy, the release as an installer (or an install) carries it, is the release m
// publishes: their encodings alike but the installer's digest, which the copy cannot hold, and
// the yank, which comes later. What only annotations carry (the OpenTofu package) is in neither
// encoding.
func sameBuild(copy, m *release.Manifest) (bool, error) {
	var enc [2][]byte
	for i, x := range []*release.Manifest{copy, m} {
		y := *x
		y.Artifacts.Installer, y.Yanked = "", nil
		b, err := y.Encode()
		if err != nil {
			return false, err
		}
		enc[i] = b
	}
	return bytes.Equal(enc[0], enc[1]), nil
}

// exec runs an installer as a child on this run's terminal. An interrupt reaches it (a terminal
// sends it to both); a stop of this run alone is passed on, and the child is waited for. The
// child's exit status is an ExitCode, which this run exits with: a caller whose status is not the
// child's makes it a failure (childFailed).
func (o *Options) exec(ctx context.Context, exe string, args []string) error {
	return o.execTo(ctx, exe, args, o.Out)
}

// runChild runs the installer exe that does this run's verb for it (upgrade --version, a later
// revision's upgrade), whose exit status this run passes on (ExitCode). Under --json the child is
// given it too (passed), and its standard output is this run's Result's: it prints the one Result.
func (in *Installer) runChild(ctx context.Context, exe string, args []string) error {
	out := in.O.Out
	if in.O.Machine != nil {
		out, in.delegated = in.O.Machine, true
	}
	return in.O.execTo(ctx, exe, args, out)
}

// execTo is exec with the child's standard output on out.
func (o *Options) execTo(ctx context.Context, exe string, args []string, out io.Writer) error {
	if o.Exec != nil {
		return o.Exec(ctx, exe, args)
	}
	cmd := o.childCmd(ctx, exe, args, out)
	err := cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() > 0 {
		return ExitCode(ee.ExitCode())
	}
	return err
}

// childCmd is the installer execTo runs: its descriptors past standard error are childFiles from
// childFD(0) on, then the lock handed (flock.Hand), whose number its environment names.
func (o *Options) childCmd(ctx context.Context, exe string, args []string, out io.Writer) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, o.Log
	cmd.ExtraFiles = slices.Clone(o.childFiles)
	if o.handLock != nil {
		flock.Hand(cmd, o.handLock)
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	return cmd
}

// childFD is the path, in the child execTo runs, of childFiles[i].
func childFD(i int) string { return fmt.Sprintf("/dev/fd/%d", 3+i) }

// unorderedAlone refuses verb's --unordered without --version, verb as the operator types it
// (`upgrade`, `k8s upgrade`, verbNewBaseline): the plain verb takes the channel's release, which
// ship moves only to one the scheme orders after it.
func unorderedAlone(verb string) error {
	plain := "a plain " + verb + " follows the channel"
	if verb == verbNewBaseline {
		plain = "a plain " + verb + " installs the channel's release"
	}
	return refuse("leave out --unordered, or give --version", "--unordered is for --version: %s, which ship moves only to a release the scheme orders after it", plain)
}
