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
	"slices"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/sigstore/sigstore/pkg/cryptoutils"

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
	// YankReason is the yank's reason, for the text output; never in the JSON.
	YankReason string `json:"-"`
}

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
// SubjectPublicKeyInfo, which `openssl pkey -pubin -outform DER | sha256sum` prints of it.
func KeyID(pemKey []byte) (string, error) {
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
		Installer: ref.String(), StowageVersion: m.StowageVersion, SignedBy: by, Yanked: m.Yanked != nil}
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
	trust, err := sigverify.New(q.Keys)
	if err != nil {
		return nil, err
	}
	if q.Channel != "" && !lint.ChannelName(q.Channel) {
		return nil, refuse("give --channel a channel name (lower-case letters, digits and -)", "--channel %q is not a channel name", q.Channel)
	}
	read, err := readChannel(ctx, c, prefix, name, q.Channel)
	if err != nil {
		return nil, err
	}
	if err := read.failed(); err != nil {
		if f, ok := errors.AsType[foreignManifest](err); ok {
			return nil, fmt.Errorf("release manifest %s could not be read (from a newer Stowage? resolve with the stowage that published it): %w", f.tag, f.err)
		}
		return nil, err
	}
	who := trustee{"a key given (--key)", "give --key a public key " + name + " signs its releases with (one its project lists in signing.public_keys), or choose a release it signs"}
	channel, p, err := read.resolve(ctx, c, name, q, trust, who)
	if err != nil {
		return nil, err
	}
	if m := p.m; m.Yanked != nil && !q.AllowYanked {
		return nil, yankRefusal(name, m, channel, q.Revision)
	}
	return &resolved{prefix: prefix, name: name, channel: channel, read: read, p: p}, nil
}

// signedBy is the KeyID of the given key whose signature the release picked carries.
func (r *resolved) signedBy(ctx context.Context, c *registry.Client, keys map[string][]byte) (string, error) {
	m := r.p.m
	by, err := signer(ctx, c, r.read.repo.Digest(r.p.h.String()), keys)
	if err != nil {
		return "", fmt.Errorf("%s %s (revision %d, %s): %w", r.name, m.ProjectVersion, m.Revision, m.Tag, err)
	}
	return by, nil
}

// signer is the KeyID of the first key of keys, in name order, whose signature d carries: each key
// is tried, so one whose check fails (a referrer not read) does not hide another that verifies;
// that failure is the answer only when no key verifies.
func signer(ctx context.Context, c sigverify.Registry, d name.Digest, keys map[string][]byte) (string, error) {
	var failed error
	for _, n := range slices.Sorted(maps.Keys(keys)) {
		v, err := sigverify.New(map[string][]byte{n: keys[n]})
		if err != nil {
			return "", err
		}
		err = v.Verify(ctx, c, d)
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
