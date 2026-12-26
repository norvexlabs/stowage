package install

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/sigstore/sigstore/pkg/cryptoutils"
	"golang.org/x/sync/errgroup"

	"github.com/norvexlabs/stowage/internal/identity"
	"github.com/norvexlabs/stowage/internal/lint"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/spec"
)

// Resolution is `stowage resolve --json`: the release of a version on a channel, its signature
// checked against the keys given, and the installer it names by digest.
type Resolution struct {
	Format  int     `json:"format"` // MachineFormat
	Name    string  `json:"name"`
	Release Version `json:"release"`
	Channel string  `json:"channel"`
	// Installer is <prefix>/<name>-installer@sha256:…, the installer the release manifest names.
	Installer string `json:"installer"`
	// OpenTofu is <prefix>/<name>-opentofu@sha256:…, the OpenTofu package the release manifest
	// names; "" for a release without one.
	OpenTofu string `json:"opentofu"`
	// StowageVersion is the Stowage that built the release, as its manifest records it.
	StowageVersion string `json:"stowage_version"`
	// SignedBy is the KeyID of the given key whose signature the release carries.
	SignedBy string `json:"signed_by"`
	Yanked   bool   `json:"yanked"`
	// Changelog is the release's section of the project's changelog, as its signed manifest
	// records it; left out when it records none.
	Changelog string `json:"changelog,omitempty"`
	// YankReason is the yank's reason, for the text output; never in the JSON.
	YankReason string `json:"-"`
}

// Latest is the version word that asks for the release of the channel's pointer: no release is
// spelled so (version.ReservedTags).
const Latest = "latest"

// ResolveRequest is what `stowage resolve` asks: the installer repository <prefix>/<name>-installer,
// a version, its channel (empty: the one channel holding it), its revision (0: the latest), the PEM
// public keys a signature is checked against (by a name, a file's, for errors), and whether a
// yanked release is answered.
type ResolveRequest struct {
	Installer   string
	Version     string
	Channel     string
	Revision    int
	Keys        map[string][]byte
	AllowYanked bool
}

// KeyID names a PEM public key: "sha256:" and the lowercase hex SHA-256 of its DER
// SubjectPublicKeyInfo, which `openssl pkey -pubin -outform DER | sha256sum` prints of it. A workflow's
// identity is named by its certificates' name, its tag's form in place of a tag.
func KeyID(pemKey []byte) (string, error) {
	if identity.Is(pemKey) {
		id, err := identity.Parse(pemKey)
		return id.String(), err
	}
	pub, err := cryptoutils.UnmarshalPEMToPublicKey(pemKey)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// installerSuffix ends an installer repository's name.
const installerSuffix = "-installer"

// openTofuSuffix ends the repository of a project's OpenTofu package, <prefix>/<name>-opentofu.
const openTofuSuffix = "-opentofu"

// SplitInstaller is the registry prefix and project name of an installer repository,
// <prefix>/<name>-installer.
func SplitInstaller(repo string) (prefix, name string, err error) {
	bad := fmt.Errorf("%s is not an installer repository, <prefix>/<name>-installer (the repository the release's installer is pulled from)", repo)
	i := strings.LastIndex(repo, "/")
	if i < 0 {
		return "", "", bad
	}
	prefix, last := repo[:i], repo[i+1:]
	name = strings.TrimSuffix(last, installerSuffix)
	if name == last || !spec.NamePattern.MatchString(name) {
		return "", "", bad
	}
	if _, err := registry.Repository(repo); err != nil {
		return "", "", fmt.Errorf("%s: %w", repo, err)
	}
	return prefix, name, nil
}

// Resolve finds q's release with the registry c, as `upgrade --version` finds a release (findRevision):
// the latest revision of the version on the channel signed by a key q.Keys holds, one not yanked
// before a yanked one. It refuses (Refused) no such release, one no key given signs, a yanked one
// unless q.AllowYanked, one published without an installer, a version the release's scheme
// refuses, and a version on more than one channel without q.Channel; any other error is a failure
// (the registry not read, a release manifest that does not decode, the installer not there).
func Resolve(ctx context.Context, c *registry.Client, q ResolveRequest) (*Resolution, error) {
	r, err := resolveRelease(ctx, c, q)
	if err != nil {
		return nil, err
	}
	m := r.p.m
	if m.Artifacts.Installer == "" {
		return nil, refuse("choose a release published with its installer", "%s %s (revision %d, %s) was published without an installer: %s names none", r.name, m.ProjectVersion, m.Revision, m.Tag, q.Installer)
	}
	ref, err := c.Digest(r.prefix+"/"+r.name+installerSuffix, m.Artifacts.Installer)
	if err != nil {
		return nil, err
	}
	switch d, err := c.Head(ctx, ref); {
	case err != nil:
		return nil, err
	case d == nil || d.Digest.String() != m.Artifacts.Installer:
		return nil, fmt.Errorf("%s %s (revision %d, %s): its installer %s is not in the registry (a mirror holds the %s-release and %s-installer repositories)", r.name, m.ProjectVersion, m.Revision, m.Tag, ref, r.name, r.name)
	}
	by, err := r.signedBy(ctx, c, q.Keys)
	if err != nil {
		return nil, err
	}
	res := &Resolution{Format: MachineFormat, Name: r.name, Release: Version{m.ProjectVersion, m.Revision}, Channel: r.channel,
		Installer: ref.String(), StowageVersion: m.StowageVersion, SignedBy: by, Yanked: m.Yanked != nil, Changelog: m.Changelog.Project}
	if m.Artifacts.OpenTofu != "" {
		res.OpenTofu = r.prefix + "/" + r.name + openTofuSuffix + "@" + m.Artifacts.OpenTofu
	}
	if m.Yanked != nil {
		res.YankReason = m.Yanked.Reason
	}
	return res, nil
}

// resolved is the release a request picked: its registry prefix, its project's name, its channel,
// the channel's read and the manifest picked, its signature checked.
type resolved struct {
	prefix, name, channel string
	read                  *channelRead
	p                     picked
}

// resolveRelease picks the release q asks for, its signature checked against q.Keys, and refuses
// a yanked one unless q.AllowYanked (Resolve's refusals and failures before the installer's).
func resolveRelease(ctx context.Context, c *registry.Client, q ResolveRequest) (*resolved, error) {
	prefix, name, err := SplitInstaller(q.Installer)
	if err != nil {
		return nil, err
	}
	if len(q.Keys) == 0 {
		return nil, errors.New("no key to check the release's signature with")
	}
	trust, err := newVerifier(q.Keys)
	if err != nil {
		return nil, err
	}
	if q.Channel != "" && !lint.ChannelName(q.Channel) {
		return nil, refuse("give --channel a channel name (lower-case letters, digits and -)", "--channel %q is not a channel name", q.Channel)
	}
	who := keysGiven(name)
	if q.Version == Latest && q.Revision > 0 {
		return nil, refuse("give the version instead of "+Latest+" to take one of its revisions", "--revision %d with %s: the latest is its version's latest revision", q.Revision, Latest)
	}
	if q.Version == Latest {
		// The pointer before the listing: a release is tagged before a pointer moves to it, so
		// the listing that follows holds the version the pointer names.
		if q.Version, err = pointerVersion(ctx, c, prefix, name, q.Channel, trust, who); err != nil {
			return nil, err
		}
	}
	read, err := readChannel(ctx, c, prefix, name, q.Channel)
	if err != nil {
		return nil, err
	}
	if err := readFailed(read); err != nil {
		return nil, err
	}
	channel, p, err := read.resolve(ctx, c, name, q, trust, who)
	if err != nil {
		return nil, err
	}
	if m := p.m; m.Yanked != nil && !q.AllowYanked {
		return nil, yankRefusal(name, m, channel, q.Revision)
	}
	return &resolved{prefix: prefix, name: name, channel: channel, read: read, p: p}, nil
}

// keysGiven is how a refusal for want of a signature names the keys `resolve --key` gives, and
// its fix.
func keysGiven(name string) trustee {
	return trustee{"a key given (--key)", "give --key what " + name + " signs its releases with (a public key its project lists in signing.public_keys, or its release workflow's identity), or choose a release it signs"}
}

// readFailed is the first error a read of the release repository ended with, a manifest from a
// newer Stowage named so.
func readFailed(read *channelRead) error { return resolveReadErr(read.failed()) }

// resolveReadErr is err, a release manifest from a newer Stowage named so for `resolve`.
func resolveReadErr(err error) error {
	if f, ok := errors.AsType[foreignManifest](err); ok {
		return fmt.Errorf("release manifest %s could not be read (from a newer Stowage? resolve with the stowage that published it): %w", f.tag, f.err)
	}
	return err
}

// pointerVersion is the version of the release channel's pointer names, its signature checked:
// `latest`, read as an install's `updates` reads a pointer (channelTarget): a yanked pointer is
// refused, and one its release's tag no longer holds (a yank or a rebuild under way) fails, to try
// again. The version's latest revision is then picked as any version's is.
func pointerVersion(ctx context.Context, c *registry.Client, prefix, name, channel string, trust *sigverify.Verifier, who trustee) (string, error) {
	if channel == "" {
		return "", refuse("add --channel: "+Latest+" is a channel's latest release", "%s %s: which channel is not told", name, Latest)
	}
	repo, err := c.Repo(prefix + "/" + name + "-release")
	if err != nil {
		return "", err
	}
	m, d, err := readRelease(ctx, c, repo.String(), channel)
	if err != nil {
		return "", resolveReadErr(err)
	}
	if m == nil {
		return "", refuse("choose a channel "+name+" publishes on", "the channel %s has no release in %s", channel, repo)
	}
	if err := verifySigned(ctx, c, repo, d, m, trust, who); err != nil {
		return "", err
	}
	if m.Name != name || m.Channel != channel {
		return "", fmt.Errorf("the channel %s's pointer in %s names %s's release on %s, not %s's on %s", channel, repo, m.Name, m.Channel, name, channel)
	}
	if m.Yanked != nil {
		return "", refuse("give a version instead of "+Latest+": the channel's latest is yanked", "the channel %s's release %s is yanked: %s", channel, m.Tag, m.Yanked.Reason)
	}
	switch tm, td, err := readRelease(ctx, c, repo.String(), m.Tag); {
	case err != nil:
		return "", resolveReadErr(err)
	case tm == nil || td != d:
		return "", fmt.Errorf("the channel %s's pointer names %s, which its tag no longer holds: a yank or a rebuild of it is under way (or was cut short); try again once it ends, or give a version", channel, m.Tag)
	}
	return m.ProjectVersion, nil
}

// signedBy is the KeyID of the given key whose signature the release picked carries.
func (r *resolved) signedBy(ctx context.Context, c *registry.Client, keys map[string][]byte) (string, error) {
	m := r.p.m
	by, err := signer(ctx, c, r.read.repo.Digest(r.p.h.String()), m, keys)
	if err != nil {
		return "", fmt.Errorf("%s %s (revision %d, %s): %w", r.name, m.ProjectVersion, m.Revision, m.Tag, err)
	}
	return by, nil
}

// signer is the KeyID of the first key of keys, in name order, whose signature d, the release
// manifest m, carries: each key is tried, so one whose check fails (a referrer not read) does not
// hide another that verifies; that failure is the answer only when no key verifies.
func signer(ctx context.Context, c sigverify.Registry, d name.Digest, m *release.Manifest, keys map[string][]byte) (string, error) {
	var failed error
	for _, n := range slices.Sorted(maps.Keys(keys)) {
		v, err := newVerifier(map[string][]byte{n: keys[n]})
		if err != nil {
			return "", err
		}
		err = v.VerifyRelease(ctx, c, d, m.ProjectVersion, m.Revision)
		if errors.Is(err, sigverify.ErrUnsigned) {
			continue
		}
		if err != nil {
			failed = cmp.Or(failed, err)
			continue
		}
		return KeyID(keys[n])
	}
	if failed != nil {
		return "", failed
	}
	return "", errors.New("no key given signs it any more: run the same command again")
}

// resolve is q's release: on q.Channel when given, else on the one channel where pick answers a
// release signed by a key trust holds, so a manifest on another channel no key given signs does
// not make the choice ambiguous. A signed release yanked on one channel counts there: a yank is
// never bypassed by resolving the version on another channel without --channel. With no channel
// answering, the refusal is the first channel's, in name order.
func (r *channelRead) resolve(ctx context.Context, c *registry.Client, name string, q ResolveRequest, trust *sigverify.Verifier, who trustee) (string, picked, error) {
	answer := func(channel string) (picked, error) {
		p, err := r.pick(ctx, c, name, channel, q.Version, q.Revision, trust, who, func(string, ...any) {})
		if _, ok := Refusal(err); ok {
			if verr := r.schemeRefuses(name, q.Version); verr != nil {
				return picked{}, verr
			}
		}
		return p, err
	}
	if q.Channel != "" {
		p, err := answer(q.Channel)
		return q.Channel, p, err
	}
	channels, err := r.channelsOf(name, q.Version, q.Revision)
	if err != nil {
		return "", picked{}, err
	}
	var found []string
	var ps []picked
	var refused error
	for _, ch := range channels {
		p, err := answer(ch)
		if _, ok := Refusal(err); ok {
			refused = cmp.Or(refused, err)
			continue
		}
		if err != nil {
			return "", picked{}, err
		}
		found, ps = append(found, ch), append(ps, p)
	}
	switch len(found) {
	case 0:
		return "", picked{}, refused
	case 1:
		return found[0], ps[0], nil // Resolve refuses it yanked, unless q.AllowYanked
	}
	// Several: a choice --channel makes, each yanked one named so (Resolve refuses it without
	// q.AllowYanked); yanked on each, no choice resolves it, and the first channel's yank is the
	// refusal.
	names, live := make([]string, len(found)), 0
	for i, ch := range found {
		names[i] = ch
		if ps[i].m.Yanked == nil {
			live++
		} else if !q.AllowYanked {
			names[i] = ch + " (yanked there)"
		}
	}
	if live == 0 && !q.AllowYanked {
		return found[0], ps[0], nil
	}
	return "", picked{}, refuse("add --channel, one of "+strings.Join(names, ", "), "%s %s is published on %s: which one is not told", name, q.Version, strings.Join(found, ", "))
}

// yankRefusal refuses the yanked release m on channel; with a revision asked (rev), another
// revision of the version may be live.
func yankRefusal(name string, m *release.Manifest, channel string, rev int) error {
	fix := "choose another version, or add --allow-yanked to resolve it anyway"
	if rev > 0 {
		fix = "choose another revision (or drop --revision for the latest one not yanked), or add --allow-yanked to resolve it anyway"
	}
	return refuse(fix, "%s %s (revision %d) is yanked on %s: %s", name, m.ProjectVersion, m.Revision, channel, m.Yanked.Reason)
}

// channelsOf is the channels a release of name's version v (revision rev; 0: any) is on (its own
// tag, by the scheme each records), in name order, refusing none (as pick does).
func (r *channelRead) channelsOf(name, v string, rev int) ([]string, error) {
	var channels []string
	for i, t := range r.tags {
		m := r.ms[i]
		if m != nil && m.Name == name && m.Tag == t && isVersion(m, v) && (rev == 0 || m.Revision == rev) && !slices.Contains(channels, m.Channel) {
			channels = append(channels, m.Channel)
		}
	}
	slices.Sort(channels)
	if len(channels) > 0 {
		return channels, nil
	}
	if err := r.schemeRefuses(name, v); err != nil {
		return nil, err
	}
	what, fix := v, "choose a version published in "+r.repo.String()
	if rev > 0 {
		what, fix = fmt.Sprintf("%s (revision %d)", v, rev), "choose a revision published in "+r.repo.String()
	}
	return nil, refuse(fix, "%s %s is not published in %s (a mirror holds the %s-release and %s-installer repositories too)", name, what, r.repo, name, name)
}

// schemeRefuses is the refusal of a version v every scheme name's releases record refuses, naming
// the first such release in tag order (nil when one scheme takes v, none is read, or one is a
// `command` scheme, which runs only where the project publishes): no release is preferred to
// another, so a project that changed its scheme is judged by each.
func (r *channelRead) schemeRefuses(name, v string) error {
	var refused error
	for i, t := range r.tags {
		m := r.ms[i]
		if m == nil || m.Name != name || m.Tag != t {
			continue
		}
		s, err := scheme(m)
		if err != nil || s == nil {
			return nil
		}
		if err := s.Validate(v); err != nil {
			refused = cmp.Or(refused, refuse("give a version "+m.Scheme.Provider+" spells", "%s: not a version of %s (%s's scheme, %s): %v", v, name, t, m.Scheme.Provider, err))
			continue
		}
		return nil
	}
	return refused
}

// ReleaseList is `stowage resolve --after V --json`: the releases of a channel after version V,
// in the order of the release scheme, each its version's latest revision signed by a key given.
type ReleaseList struct {
	Format   int             `json:"format"` // MachineFormat
	Name     string          `json:"name"`
	Channel  string          `json:"channel"`
	After    string          `json:"after"`
	Releases []ListedRelease `json:"releases"`
}

// ListedRelease is one release of a ReleaseList.
type ListedRelease struct {
	Version  string `json:"version"`
	Revision int    `json:"revision"`
	// Yanked is true when no revision of the version signed by a key given is live.
	Yanked bool `json:"yanked"`
	// Changelog is the release's section of the project's changelog; left out when none.
	Changelog string `json:"changelog,omitempty"`
}

// ResolveAfter lists the releases on q.Channel after version q.Version, by the scheme the
// releases record: each later version once, as its latest revision signed by a key q.Keys
// holds, a revision not yanked before a yanked one (listed, marked yanked). A version no key
// given signs is left out and decides nothing, as resolve passes it over; a signed release whose
// scheme does not take q.Version is left out. It refuses (Refused) no channel, a channel that is
// no channel name or holds no signed release, a version no release's scheme takes, and a signed
// release of a `command` scheme, which orders versions with a program only a project runs; the
// failures are Resolve's.
func ResolveAfter(ctx context.Context, c *registry.Client, q ResolveRequest) (*ReleaseList, error) {
	prefix, name, err := SplitInstaller(q.Installer)
	if err != nil {
		return nil, err
	}
	if len(q.Keys) == 0 {
		return nil, errors.New("no key to check the release's signature with")
	}
	trust, err := newVerifier(q.Keys)
	if err != nil {
		return nil, err
	}
	if q.Version == Latest {
		return nil, refuse("give the version the list starts after", "--after %s: %s is no version", Latest, Latest)
	}
	if q.Channel == "" {
		return nil, refuse("add --channel: --after lists one channel's releases", "%s --after %s: which channel is not told", name, q.Version)
	}
	if !lint.ChannelName(q.Channel) {
		return nil, refuse("give --channel a channel name (lower-case letters, digits and -)", "--channel %q is not a channel name", q.Channel)
	}
	read, err := readChannel(ctx, c, prefix, name, q.Channel)
	if err != nil {
		return nil, err
	}
	if err := readFailed(read); err != nil {
		return nil, err
	}
	// Each version of the channel once (by spelling: pick takes a scheme's equal spellings), its
	// latest revision signed by a key given; a manifest no key signs decides nothing, a refusal
	// included.
	var versions []string
	for i, t := range read.tags {
		if m := read.ms[i]; m != nil && m.Name == name && m.Tag == t && m.Channel == q.Channel && !slices.Contains(versions, m.ProjectVersion) {
			versions = append(versions, m.ProjectVersion)
		}
	}
	picks := make([]*release.Manifest, len(versions))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(readers)
	for i, v := range versions {
		g.Go(func() error {
			p, err := read.pick(gctx, c, name, q.Channel, v, 0, trust, keysGiven(name), func(string, ...any) {})
			if _, ok := Refusal(err); ok {
				return nil // no revision signed by a key given
			}
			if err == nil {
				picks[i] = p.m
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	// One release per version: two spellings a scheme takes as equal pick one each.
	var signed []*release.Manifest
	for _, m := range picks {
		if m != nil && !slices.ContainsFunc(signed, func(o *release.Manifest) bool { return o.Tag == m.Tag || isVersion(o, m.ProjectVersion) }) {
			signed = append(signed, m)
		}
	}
	if len(signed) == 0 {
		return nil, refuse("choose a channel "+name+" publishes on", "the channel %s has no release signed by a key given (--key) in %s", q.Channel, read.repo)
	}
	// The signed releases after V by each one's scheme; one whose scheme does not take V (a
	// project that changed its scheme) is left out, as it cannot be ordered against V, and V no
	// signed release's scheme takes is refused.
	var later []*release.Manifest
	taken := false
	for _, m := range signed {
		s, err := scheme(m)
		if err != nil {
			return nil, err
		}
		if s == nil {
			return nil, refuse("resolve a version by name: "+m.Tag+"'s scheme orders versions with a command its project runs", "%s's releases on %s cannot be listed in order", name, q.Channel)
		}
		if err := s.Validate(q.Version); err != nil {
			continue
		}
		taken = true
		if cmpv, err := s.Compare(q.Version, m.ProjectVersion); err != nil {
			return nil, fmt.Errorf("%s: %w", m.Tag, err)
		} else if cmpv < 0 {
			later = append(later, m)
		}
	}
	if !taken {
		return nil, refuse("give --after a version "+name+"'s releases on "+q.Channel+" spell", "%s: not a version of %s by the scheme of any of its signed releases on %s", q.Version, name, q.Channel)
	}
	// One order: releases of several schemes (a project that changed its scheme) have none.
	for _, m := range later[min(1, len(later)):] {
		if !reflect.DeepEqual(m.Scheme, later[0].Scheme) {
			return nil, refuse("resolve a version by name: the project changed its scheme", "%s's releases after %s on %s are of several schemes (%s and %s): they have no one order", name, q.Version, q.Channel, later[0].Tag, m.Tag)
		}
	}
	list := &ReleaseList{Format: MachineFormat, Name: name, Channel: q.Channel, After: q.Version, Releases: []ListedRelease{}}
	if len(later) > 0 {
		s, err := scheme(later[0])
		if err != nil {
			return nil, err
		}
		var sortErr error
		slices.SortStableFunc(later, func(a, b *release.Manifest) int {
			r, err := s.Compare(a.ProjectVersion, b.ProjectVersion)
			if err != nil {
				sortErr = cmp.Or(sortErr, fmt.Errorf("%s and %s: %w", a.Tag, b.Tag, err))
			}
			return r
		})
		if sortErr != nil {
			return nil, sortErr
		}
	}
	picks = later
	for _, m := range picks {
		list.Releases = append(list.Releases, ListedRelease{Version: m.ProjectVersion, Revision: m.Revision, Yanked: m.Yanked != nil, Changelog: m.Changelog.Project})
	}
	return list, nil
}
