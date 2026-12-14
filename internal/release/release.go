// Package release is the release manifest: the one document every consumer reads to learn what a
// release is, where its artifacts are and whether it may be installed. It is published as an OCI
// artifact of type MediaType under the release's tag and under its channel's pointer tag.
package release

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/types"

	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/version"
)

var sha256Digest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// diskFormat is a disk format name: it ends a tag (DiskTag) and a media type.
var diskFormat = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,15}$`)

// MediaType is the manifest's artifact type.
const MediaType = "application/vnd.stowage.release.v1+json"

// SchemaVersion is the only manifest format this build reads and writes.
const SchemaVersion = 2

// Reads are the features this build reads in a release manifest beyond its schema version,
// sorted: a manifest's Needs names the ones its reader must have. A name is added with the change
// a reader without it would misread or half-apply, and never removed.
var Reads = []string{}

// featureName is the form of a feature's name in Needs.
var featureName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// stowageVersion is the form of a Stowage release's version a refusal names (its hint alone:
// never ordered).
var stowageVersion = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}(-[0-9A-Za-z.-]{1,40})?$`)

// maxNamed is how many missing features a refusal names.
const maxNamed = 8

// Manifest describes one published release.
//
// Its envelope — SchemaVersion, Needs and StowageVersion — is what every reader decodes before
// the rest, leniently (decode): it is frozen, and a change to its meaning raises the media type.
type Manifest struct {
	SchemaVersion int `json:"schemaVersion"`
	// Needs are the features (Reads) a reader of this manifest must have, sorted; a reader that
	// lacks one refuses it before it reads the rest (NeedsError). Encode writes them from the
	// manifest's content (needed).
	Needs []string `json:"needs,omitempty"`
	Name  string   `json:"name"`
	// ShortName names the release's installer, <short_name>-stow.
	ShortName      string `json:"short_name"`
	ProjectVersion string `json:"project_version"`
	Revision       int    `json:"revision"`
	// ReleaseSeq numbers the channel's publications in order; a number is never handed out twice,
	// and a mutable tag rebuilt with new content gets a new one.
	ReleaseSeq int    `json:"release_seq"`
	Channel    string `json:"channel"`
	// Tag is the tag every artifact of the release carries.
	Tag  string    `json:"tag"`
	Date time.Time `json:"date"`
	// Inputs is the release node's inputs digest: equal inputs, equal release.
	Inputs         string    `json:"inputs"`
	Scheme         Scheme    `json:"scheme"`
	StowageVersion string    `json:"stowage_version"`
	Artifacts      Artifacts `json:"artifacts"`
	Changelog      Changelog `json:"changelog"`
	Yanked         *Yank     `json:"yanked"`
}

// Scheme is the version scheme the project declared, so consumers order releases without the
// project's spec.
type Scheme struct {
	Provider string         `json:"provider"`
	Config   map[string]any `json:"config,omitempty"`
}

// SchemeOf records a spec provider.
func SchemeOf(p spec.Provider) Scheme { return Scheme{Provider: p.Name, Config: p.Config} }

// Artifacts holds the digest of every published artifact. Images are keyed by the spec's images
// key; each lives at <prefix>/<name>-<key>.
type Artifacts struct {
	Images map[string]string `json:"images"`
	// Configs is each image's linux/amd64 config digest: the ID the classic Docker image store
	// gives an image loaded from an archive, which keeps no registry digest. An offline install
	// checks a loaded image against it (or against Images, the ID on the containerd store).
	Configs map[string]string `json:"configs"`
	// Manifests is each image's linux/amd64 manifest digest (the image digest itself when the
	// image is not an index): the ID the containerd store gives a single-platform archive.
	Manifests map[string]string `json:"manifests"`
	// Installer is the installer image's digest, at <prefix>/<name>-installer. The installer
	// carries this manifest without this field, which names the installer itself.
	Installer string `json:"installer,omitempty"`
	// Chart is the release's Helm chart, for a project with the kubernetes shape.
	Chart *Chart `json:"chart,omitempty"`
	// OS is the Kairos OS bundle's digest, at <prefix>/<name>-os, for a project with the kairos
	// shape; Disks is each of its disk images' digest by format, at <prefix>/<name>-disk under
	// DiskTag.
	OS    string            `json:"os,omitempty"`
	Disks map[string]string `json:"disks,omitempty"`
	// BootDisks is the disk set an install of a release that published no disk of its own boots:
	// the newest one its channel published when it was shipped (nil when there was none, and on a
	// release with Disks). That set's release boots, then takes this release's OS bundle.
	BootDisks *BootDisks `json:"boot_disks,omitempty"`
	// OpenTofu is the OpenTofu package's digest, at <prefix>/<name>-opentofu under the release's
	// tag, for a project that declares one: an OpenTofu module package of its root modules. It is
	// never in the manifest's JSON, which an older installer decodes strictly: the release
	// artifact's OCI manifest carries it as OpenTofuAnnotation, under the same signature
	// (Annotations writes it, Annotated reads it back).
	OpenTofu string `json:"-"`
}

// OpenTofuAnnotation is the release artifact's annotation holding Artifacts.OpenTofu.
const OpenTofuAnnotation = "dev.stowage.opentofu"

// Annotations is what the release artifact's OCI manifest carries of m beside its JSON.
func (m *Manifest) Annotations() map[string]string {
	if m.Artifacts.OpenTofu == "" {
		return nil
	}
	return map[string]string{OpenTofuAnnotation: m.Artifacts.OpenTofu}
}

// Annotated reads back what the release artifact's annotations carry of m (Annotations): a
// digest that is not one is refused.
func (m *Manifest) Annotated(ann map[string]string) error {
	d, ok := ann[OpenTofuAnnotation]
	if !ok {
		return nil
	}
	if !sha256Digest.MatchString(d) {
		return fmt.Errorf("release manifest: annotation %s: %q is no sha256 digest", OpenTofuAnnotation, d)
	}
	m.Artifacts.OpenTofu = d
	return nil
}

// BootDisks is another release's disk set: its tag (the disks are under DiskTag of it), the
// stowage that published it (its OS's <short>-stow decides what its first boot can do), and each
// disk's digest by format.
type BootDisks struct {
	Release string            `json:"release"`
	Stowage string            `json:"stowage_version"`
	Disks   map[string]string `json:"disks"`
}

// DiskSetMediaType is a channel's disk set record, at <prefix>/<name>-disk under DiskSetTag: the
// disks the channel's VMs boot, which only a ship publishing disks writes.
const DiskSetMediaType = "application/vnd.stowage.disk-set.v1+json"

// DiskSetTag is the tag of a channel's disk set record.
func DiskSetTag(channel string) string { return "set-" + channel }

// DiskSet is a channel's disk set record: the release that published the disks, the stowage that
// published it, and each disk's digest by format.
type DiskSet struct {
	Channel string            `json:"channel"`
	Release string            `json:"release"`
	Stowage string            `json:"stowage_version"`
	Disks   map[string]string `json:"disks"`
}

// Check refuses a record that is not one of channel's.
func (d *DiskSet) Check(channel string) error {
	if d.Channel != channel || d.Release == "" || len(d.Disks) == 0 {
		return fmt.Errorf("disk set record: not channel %s's, or no release or disk", channel)
	}
	return checkDisks(d.Disks)
}

// Boot is the disk set an install of the release boots: its own disks, else BootDisks; the
// release tag they are under, and the disks, empty when there are none.
func (a Artifacts) Boot(tag string) (string, map[string]string) {
	if len(a.Disks) > 0 {
		return tag, a.Disks
	}
	if b := a.BootDisks; b != nil {
		return b.Release, b.Disks
	}
	return "", nil
}

// BootStowage is the stowage that published the disk set an install of m boots (Artifacts.Boot):
// m's own when it has disks, else BootDisks'; m's when it boots none.
func (m *Manifest) BootStowage() string {
	if b := m.Artifacts.BootDisks; len(m.Artifacts.Disks) == 0 && b != nil {
		return b.Stowage
	}
	return m.StowageVersion
}

// DiskArtifactType is a disk image's artifact type; its one layer is the disk file compressed with
// zstd, of media type DiskMediaType(format) and registry.ZstdSuffix, titled with the file's name
// and ".zst", annotated with the file's own digest (registry.ZstdFileBlob); a release before 0.5.0
// has the file as it is, of media type DiskMediaType(format), titled with its name.
const DiskArtifactType = "application/vnd.stowage.disk.v1"

// DiskOSAnnotation is, on a disk, the MiB Kairos takes of the disk a VM boots it on besides the
// persistent partition (the boot, recovery and state partitions): what `vm create` adds to the
// app's space.
const DiskOSAnnotation = "dev.stowage.disk.os-mib"

// DiskStateAnnotation is, on a disk, the MiB of the state partition its build sized: what an
// install that no ISO's own config sizes (a netboot's, `vm create --platform metal-ipxe`) is given.
const DiskStateAnnotation = "dev.stowage.disk.state-mib"

// DiskSeedAnnotation is, on an installer ISO disk, the size in bytes of its /config.yaml, the
// cloud-config `vm create --platform metal` writes a machine's seed over, in place: an ISO
// without it embeds no room for one.
const DiskSeedAnnotation = "dev.stowage.disk.seed-bytes"

// DiskMediaType is the media type of a disk file of format.
func DiskMediaType(format string) types.MediaType {
	return types.MediaType("application/vnd.stowage.disk." + format)
}

// DiskTag is the tag of a release's disk image of format.
func DiskTag(tag, format string) string { return tag + "-" + format }

// Chart locates a release's Helm chart: version ChartRepository's tag Version holds Digest.
type Chart struct {
	// Repository is under the registry prefix: charts/<name>-<channel>.
	Repository string `json:"repository"`
	Version    string `json:"version"`
	Digest     string `json:"digest"`
}

// ChartRepository is the chart repository of a project's channel, under its registry prefix.
func ChartRepository(name, channel string) string { return "charts/" + name + "-" + channel }

// Changelog is what operators read before upgrading.
type Changelog struct {
	Project  string `json:"project"`
	Platform string `json:"platform,omitempty"`
}

// Yank marks a release consumers must not upgrade to.
type Yank struct {
	Reason string    `json:"reason"`
	Date   time.Time `json:"date"`
}

// needed are the features m's content needs of its reader, sorted: none in this build.
func (m *Manifest) needed() []string { return nil }

// NeedsError is a manifest this build does not read: it needs features (Missing) this build
// lacks. Stowage is the Stowage that published it, which reads it.
type NeedsError struct {
	Missing []string
	Stowage string
}

func (e *NeedsError) Error() string {
	if e.Stowage == "" {
		return fmt.Sprintf("the release needs %s, which this Stowage does not read", strings.Join(e.Missing, ", "))
	}
	return fmt.Sprintf("the release needs %s, which this Stowage does not read (Stowage %s published it)", strings.Join(e.Missing, ", "), e.Stowage)
}

// Fix is what to run instead: a Stowage that reads the release.
func (e *NeedsError) Fix() string {
	if e.Stowage == "" {
		return "read it with a later Stowage: a later stowage command, or the release's own installer"
	}
	return "read it with Stowage " + e.Stowage + " or later: its stowage command, or the release's own installer"
}

// VMFix is Fix on a VM, whose OS's installer reads every release it moves to: the VM crosses a
// release that installer reads and a Stowage reading this one published.
func (e *NeedsError) VMFix() string {
	by := "a later Stowage"
	if e.Stowage != "" {
		by = "Stowage " + e.Stowage + " or later"
	}
	return "upgrade the VM first to a release " + by + " published that this VM still reads (upgrade --version <it>), then to this one"
}

// missing are the names of needs that reads lacks, in needs' order.
func missing(needs, reads []string) []string {
	var out []string
	for _, n := range needs {
		if !slices.Contains(reads, n) {
			out = append(out, n)
		}
	}
	return out
}

// Encode serialises m after checking it, with the features its content needs.
func (m *Manifest) Encode() ([]byte, error) {
	m.Needs = m.needed()
	if err := m.check(); err != nil {
		return nil, err
	}
	return json.MarshalIndent(m, "", "  ")
}

// Decode parses a manifest strictly: an unknown field or another schema version is refused, so a
// consumer never acts on a document it only half understands.
func Decode(raw []byte) (*Manifest, error) { return decode(raw, (*Manifest).check) }

// EncodeBundled serialises m as the OS bundle carries it, after checking it is one: a release
// without its publication — no channel, tag, number, date, yank or artifact beyond the images —
// since the bundle is built before the release is published and serves every channel it is
// promoted to.
func (m *Manifest) EncodeBundled() ([]byte, error) {
	m.Needs = m.needed()
	if err := m.checkBundled(); err != nil {
		return nil, err
	}
	return json.MarshalIndent(m, "", "  ")
}

// DecodeBundled parses a manifest an OS bundle carries, as strictly as Decode.
func DecodeBundled(raw []byte) (*Manifest, error) { return decode(raw, (*Manifest).checkBundled) }

// Bundled reports whether m is the release an OS bundle carries rather than a published one.
func (m *Manifest) Bundled() bool { return m.Channel == "" && m.Tag == "" }

func decode(raw []byte, check func(*Manifest) error) (*Manifest, error) {
	// The envelope, read leniently: a manifest needing what this build lacks is refused before its
	// body, whose fields this build may not know.
	var probe struct {
		SchemaVersion  int    `json:"schemaVersion"`
		Needs          []any  `json:"needs"`
		StowageVersion string `json:"stowage_version"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil, fmt.Errorf("release manifest: %w", err)
	}
	// The envelope is read before any signature is checked: what a refusal says of it is only
	// names and a version of their own forms, a few of them.
	var needs []string
	other := false
	for _, n := range probe.Needs {
		if name, ok := n.(string); ok && featureName.MatchString(name) {
			needs = append(needs, name)
		} else {
			other = true
		}
	}
	lack := missing(needs, Reads)
	if len(lack) > maxNamed {
		lack = append(lack[:maxNamed], fmt.Sprintf("%d more", len(lack)-maxNamed))
	}
	if other {
		lack = append(lack, "a feature of another form")
	}
	if len(lack) > 0 {
		stowage := probe.StowageVersion
		if !stowageVersion.MatchString(stowage) {
			stowage = ""
		}
		return nil, &NeedsError{Missing: lack, Stowage: stowage}
	}
	if probe.SchemaVersion != SchemaVersion {
		return nil, fmt.Errorf("release manifest schemaVersion %d is not supported (this stowage reads %d); upgrade stowage", probe.SchemaVersion, SchemaVersion)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("release manifest: %w", err)
	}
	if err := dec.Decode(&json.RawMessage{}); err != io.EOF {
		return nil, errors.New("release manifest: trailing data")
	}
	if err := check(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

func (m *Manifest) checkBundled() error {
	a := m.Artifacts
	switch {
	case !m.Bundled(), m.ReleaseSeq != 0, !m.Date.IsZero(), m.Yanked != nil:
		return errors.New("release manifest: an OS bundle's carries no channel, tag, release_seq, date or yank")
	case a.Installer != "", a.Chart != nil, a.OS != "", len(a.Disks) > 0, a.BootDisks != nil, a.OpenTofu != "":
		return errors.New("release manifest: an OS bundle's records no installer, chart, os, disks or opentofu")
	}
	// Everything else is checked as a published manifest's.
	c := *m
	c.Channel, c.Tag, c.ReleaseSeq = "-", "-", 1
	return c.check()
}

// PreloadTag is the tag an image is preloaded under in the OS bundle: its digest, so the bundle
// serves every channel and an install finds the release's images by digest alone.
func PreloadTag(digest string) string { return strings.Replace(digest, ":", "-", 1) }

// checkDisks checks a disk set. A format this build does not know is kept: a later stowage may
// publish more, and a consumer uses the formats it knows.
func checkDisks(disks map[string]string) error {
	for f, d := range disks {
		if !diskFormat.MatchString(f) {
			return fmt.Errorf("release manifest: disk format %q is not lowercase letters, digits, '.', '_' or '-'", f)
		}
		if !sha256Digest.MatchString(d) {
			return fmt.Errorf("release manifest: disk %s %q is not a sha256 digest", f, d)
		}
	}
	return nil
}

func (m *Manifest) check() error {
	switch {
	case m.SchemaVersion != SchemaVersion:
		return fmt.Errorf("release manifest: schemaVersion %d", m.SchemaVersion)
	case m.Name == "", m.ShortName == "", m.ProjectVersion == "", m.Channel == "", m.Tag == "", m.Inputs == "":
		return errors.New("release manifest: name, short_name, project_version, channel, tag and inputs are required")
	case !spec.NamePattern.MatchString(m.Name), !spec.NamePattern.MatchString(m.ShortName):
		return fmt.Errorf("release manifest: name %q or short_name %q is not a project name", m.Name, m.ShortName)
	case m.Revision < 1:
		return fmt.Errorf("release manifest: revision %d", m.Revision)
	case m.ReleaseSeq < 1:
		return fmt.Errorf("release manifest: release_seq %d", m.ReleaseSeq)
	case m.Scheme.Provider == "":
		return errors.New("release manifest: scheme.provider is required")
	case !slices.IsSorted(m.Needs) || len(slices.Compact(slices.Clone(m.Needs))) != len(m.Needs):
		return fmt.Errorf("release manifest: needs %q is not sorted, or repeats a name", m.Needs)
	}
	for _, n := range m.Needs {
		if !featureName.MatchString(n) {
			return fmt.Errorf("release manifest: needs: %q is no feature name", n)
		}
	}
	for k := range m.Artifacts.Images {
		if m.Artifacts.Configs[k] == "" || m.Artifacts.Manifests[k] == "" {
			return fmt.Errorf("release manifest: image %s has no linux/amd64 manifest or config digest", k)
		}
	}
	if i := m.Artifacts.Installer; i != "" && !sha256Digest.MatchString(i) {
		return fmt.Errorf("release manifest: installer %q is not a sha256 digest", i)
	}
	if o := m.Artifacts.OS; o != "" && !sha256Digest.MatchString(o) {
		return fmt.Errorf("release manifest: os %q is not a sha256 digest", o)
	}
	if o := m.Artifacts.OpenTofu; o != "" && !sha256Digest.MatchString(o) {
		return fmt.Errorf("release manifest: opentofu %q is not a sha256 digest", o)
	}
	if len(m.Artifacts.Disks) > 0 && m.Artifacts.OS == "" {
		return errors.New("release manifest: disks without an os bundle")
	}
	if err := checkDisks(m.Artifacts.Disks); err != nil {
		return err
	}
	if b := m.Artifacts.BootDisks; b != nil {
		switch {
		case len(m.Artifacts.Disks) > 0:
			return errors.New("release manifest: boot_disks beside disks of its own")
		case m.Artifacts.OS == "":
			return errors.New("release manifest: boot_disks without an os bundle")
		case b.Release == "" || b.Release == m.Tag || len(b.Disks) == 0:
			return fmt.Errorf("release manifest: boot_disks must name another release (%q) and its disks", b.Release)
		}
		if err := checkDisks(b.Disks); err != nil {
			return fmt.Errorf("boot_disks: %w", err)
		}
	}
	if c := m.Artifacts.Chart; c != nil {
		switch {
		case c.Repository != ChartRepository(m.Name, m.Channel):
			return fmt.Errorf("release manifest: chart repository %q is not %s", c.Repository, ChartRepository(m.Name, m.Channel))
		case c.Version != version.ChartVersion(m.ReleaseSeq):
			return fmt.Errorf("release manifest: chart version %q is not %s, from release_seq", c.Version, version.ChartVersion(m.ReleaseSeq))
		case !sha256Digest.MatchString(c.Digest):
			return fmt.Errorf("release manifest: chart digest %q is not a sha256 digest", c.Digest)
		}
	}
	if len(m.Artifacts.Configs) != len(m.Artifacts.Images) || len(m.Artifacts.Manifests) != len(m.Artifacts.Images) {
		return errors.New("release manifest: a manifest or config digest names no image")
	}
	return nil
}

// CloudImageName is the name `ship --disks` registers a disk of digest (sha256:…) under as a
// cloud's image, and that a VM's seed names it by: the project's name and the digest's first 12
// hex digits. Empty for a digest of another algorithm, or one too short.
func CloudImageName(project, digest string) string {
	hex, ok := strings.CutPrefix(digest, "sha256:")
	if !ok || len(hex) < 12 {
		return ""
	}
	return project + "-" + hex[:12]
}
