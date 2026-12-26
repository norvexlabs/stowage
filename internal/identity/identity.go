// Package identity is the trust entry beside a public key: the GitHub Actions workflow whose keyless
// signatures an install trusts (sigverify checks them).
package identity

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// GitHubIssuer is the OIDC issuer of GitHub Actions' workflow identities.
const GitHubIssuer = "https://token.actions.githubusercontent.com"

// kind is the kind of trust entry an Identity is.
const kind = "github-workflow"

// Identity is a trust entry beside a public key: the GitHub Actions workflow whose keyless
// signatures an install trusts, run on a tag of Tag's form. It is carried wherever a public key's
// PEM is, as the JSON Encode writes.
type Identity struct {
	Kind   string `json:"kind"`
	Issuer string `json:"issuer"`
	// Repository is the owner and name, RepositoryID and OwnerID their numeric ids: a repository
	// made later under the same name has other ids.
	Repository   string `json:"repository"`
	RepositoryID uint64 `json:"repository_id"`
	OwnerID      uint64 `json:"owner_id"`
	// Workflow is the file's name in .github/workflows.
	Workflow string `json:"workflow"`
	// Tag is the form of the release tags: {v} is the project's version, with -r<N> appended for a
	// package revision above 1.
	Tag string `json:"tag"`
}

var (
	repositoryForm = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*/[A-Za-z0-9._-]+$`)
	workflowForm   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]*\.ya?ml$`)
	tagForm        = regexp.MustCompile(`^[A-Za-z0-9._+/-]*\{v\}[A-Za-z0-9._+/-]*$`)
)

// tagVersion matches what {v} stands for in a tag: a version is opaque, so any run of a tag's
// characters but the slash.
const tagVersion = `[^/\s]+`

// New is the entry of the fields given, its kind set, refused unless Check takes it.
func New(i Identity) (Identity, error) {
	i.Kind = kind
	return i, i.Check()
}

// Check refuses an identity an install could not hold a signature to.
func (i Identity) Check() error {
	switch {
	case i.Kind != kind:
		return fmt.Errorf("kind %q is not %s", i.Kind, kind)
	case i.Issuer != GitHubIssuer:
		return fmt.Errorf("issuer %q is not %s, the only one supported", i.Issuer, GitHubIssuer)
	case !repositoryForm.MatchString(i.Repository):
		return fmt.Errorf("repository %q is not <owner>/<name>", i.Repository)
	case i.RepositoryID == 0:
		return fmt.Errorf("repository_id is required (`gh api repos/%s --jq .id`)", i.Repository)
	case i.OwnerID == 0:
		return fmt.Errorf("owner_id is required (`gh api repos/%s --jq .owner.id`)", i.Repository)
	case !workflowForm.MatchString(i.Workflow):
		return fmt.Errorf("workflow %q is not the name of a .yml file of .github/workflows", i.Workflow)
	case !tagForm.MatchString(i.Tag):
		return fmt.Errorf("tag %q is not a release tag's form: it holds {v} once (v{v})", i.Tag)
	}
	return nil
}

// Encode is the entry's one encoding, on one line.
func (i Identity) Encode() []byte {
	b, _ := json.Marshal(i) // strings and numbers alone
	return b
}

// Is reports whether a trust entry is an identity rather than a PEM public key.
func Is(raw []byte) bool { return bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) }

// Parse reads an entry Encode wrote.
func Parse(raw []byte) (Identity, error) {
	var i Identity
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&i); err != nil {
		return Identity{}, err
	}
	if d.More() {
		return Identity{}, errors.New("text after the identity")
	}
	return i, i.Check()
}

// GitTag is the tag the workflow signs version v, package revision revision, from.
func (i Identity) GitTag(v string, revision int) string {
	if revision > 1 {
		v += "-r" + strconv.Itoa(revision)
	}
	return strings.Replace(i.Tag, "{v}", v, 1)
}

// Revision is the package revision of version v released from tag; ok is false when tag is not v's.
func (i Identity) Revision(v, tag string) (revision int, ok bool) {
	if tag == i.GitTag(v, 1) {
		return 1, true
	}
	before, after, _ := strings.Cut(i.Tag, "{v}")
	n, ok := strings.CutPrefix(tag, before+v+"-r")
	if !ok || !strings.HasSuffix(n, after) {
		return 0, false
	}
	r, err := strconv.Atoi(strings.TrimSuffix(n, after))
	if err != nil || r < 2 || tag != i.GitTag(v, r) {
		return 0, false
	}
	return r, true
}

// OwnTag reports whether tag is of the identity's form.
func (i Identity) OwnTag(tag string) bool {
	return tag != "" && regexp.MustCompile(i.SANPattern()).MatchString(i.SAN(tag))
}

// SAN is the certificate name of the workflow run on the git tag tag.
func (i Identity) SAN(tag string) string {
	return "https://github.com/" + i.Repository + "/.github/workflows/" + i.Workflow + "@refs/tags/" + tag
}

// String names the identity in a message, and as the signer `resolve` answers.
func (i Identity) String() string { return i.SAN(i.Tag) }

// SANPattern is the regular expression of every certificate name of the identity, anchored: a
// tag of the form, whatever its version.
func (i Identity) SANPattern() string {
	before, after, _ := strings.Cut(i.SAN(i.Tag), "{v}")
	return "^" + regexp.QuoteMeta(before) + tagVersion + regexp.QuoteMeta(after) + "$"
}

// Triggers are the events that start a run whose signature is trusted: a tag's push, and a run
// started by hand on a tag (yank, promote). A pull request's run is none.
var Triggers = []string{"push", "workflow_dispatch"}

// Triggered reports whether a run started by event may sign.
func Triggered(event string) bool { return slices.Contains(Triggers, event) }

// RunnerEnvironment is the runners' whose signatures are trusted: GitHub's own.
const RunnerEnvironment = "github-hosted"
