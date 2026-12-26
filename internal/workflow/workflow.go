// Package workflow writes the GitHub Actions workflows that build, sign and publish a project's
// releases with no key kept anywhere: Release, the workflow signing's cosign-keyless names, and
// Verify, which checks what was published again on a schedule.
package workflow

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/norvexlabs/stowage/internal/graph"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/publish"
	"github.com/norvexlabs/stowage/internal/spec"
)

// headerMark begins every file written: what tells it from one a person wrote.
const headerMark = "# Written by `stowage workflow"

// Header is the first line of the files of the project whose spec is at the path spec in its
// repository, written with the flags args.
func Header(spec, args string) string { return headerMark + args + "` for " + spec + ":" }

// WrittenFor is the spec a file was written for, by its first line; ok is false for a file of
// another hand.
func WrittenFor(file []byte) (spec string, ok bool) {
	line, _, _ := strings.Cut(string(file), "\n")
	rest, ok := strings.CutPrefix(line, headerMark)
	if !ok {
		return "", false
	}
	_, rest, ok = strings.Cut(rest, "` for ")
	if !ok {
		return "", false
	}
	return strings.TrimSuffix(rest, ":"), true
}

// VerifyFile is the scheduled workflow's file name: each project of a repository has its own.
func VerifyFile(project string) string { return "verify-" + project + "-releases.yml" }

// UntrackedFile is the project's own workflow that makes the images' untracked files, called by
// Release when an image has some.
func UntrackedFile(project string) string { return "untracked-" + project + ".yml" }

//go:embed release.yml.tmpl
var releaseTemplate string

//go:embed verify.yml.tmpl
var verifyTemplate string

// Options are what the workflows need beside the spec.
type Options struct {
	// Dir is the project's directory in its repository, "." at its root; Spec its spec's path there.
	Dir, Spec string
	// Args are the flags the workflows are written with, each after a space.
	Args string
	// Since is the day (YYYY-MM-DD) before which the scheduled workflow verifies no release, "" for
	// none.
	Since string
	// Nodes are the release's parts (publish.SplitNodes).
	Nodes []string
	// Channel is the channel a pushed tag publishes on.
	Channel string
	// Stowage is the version of the Stowage the jobs run, SHA256 its linux-amd64 binary's.
	Stowage, SHA256 string
}

// Files are the workflows of a project, by file name in .github/workflows.
type Files map[string][]byte

// job builds one part of a release.
type job struct {
	ID, Node, Part string
	// Env is the variable a step gets the part's digest in.
	Env string
	// Needs are the jobs whose parts this one reads.
	Needs     []job
	Untracked bool
	OnDemand  bool // a disk made only when asked
}

// stepVariables are the variables the templates' own steps set beside the parts' and the accounts'.
var stepVariables = []string{"BRANCH", "CHANNEL", "DISKS", "REASON", "REVISION", "SHA256", "TO", "VERSION"}

// DisksVariable is the repository variable that has a pushed tag's release make its disks.
const DisksVariable = "STOWAGE_DISKS"

type values struct {
	Options
	Name          string
	TagPattern    string
	Release       job
	Builds        []job // the images, the OS bundle and the disks
	Images        []job // the images alone
	OS            *job
	Inspect       job
	Untracked     []spec.Untracked
	UntrackedFile string
	PushEnv       string
	PullEnv       string // "" when installs pull anonymously
	OnDemand      bool   // disks are made only when asked
	Actions       map[string]string
}

// actions are the actions the workflows use, each pinned by the commit of the release beside it: a
// tag can be moved to other code, a commit cannot.
var actions = map[string]string{
	"checkout": "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1 # v7.0.1",
	"upload":   "actions/upload-artifact@cf430e030ddbb5b0abf93d22962f4752f3646cd9 # v7.0.2",
	"download": "actions/download-artifact@9000827ccba6bdab643e8b6fd33ac0654aef8333 # v8.0.2",
	"attest":   "actions/attest@1e69f48acb82d1966a394da916b4c1698aa569d6 # v4.2.2",
}

var (
	dirForm       = regexp.MustCompile(`^(\.|[A-Za-z0-9_][A-Za-z0-9._-]*(/[A-Za-z0-9_][A-Za-z0-9._-]*)*)$`)
	untrackedForm = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._+-]*(/[A-Za-z0-9_][A-Za-z0-9._+-]*)*$`)
	sha256Form    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Generate is the workflows of the project s. It refuses a project they could not release, naming
// the key to change.
func Generate(s *spec.Spec, o Options) (Files, error) {
	id, err := providers.SigningIdentity(s.Signing)
	if err != nil {
		return nil, fmt.Errorf("signing: %w", err)
	}
	if id == nil {
		return nil, errors.New("signing: the workflow signs with its own identity: list cosign-keyless")
	}
	if id.Workflow == VerifyFile(s.Name) || id.Workflow == UntrackedFile(s.Name) {
		return nil, fmt.Errorf("signing: cosign-keyless: workflow %s is another workflow's file: name it release.yml", id.Workflow)
	}
	keys, err := providers.SigningKeys(s.Signing)
	if err != nil {
		return nil, fmt.Errorf("signing: %w", err)
	}
	v := values{Options: o, UntrackedFile: UntrackedFile(s.Name), Name: s.Name, Actions: actions, TagPattern: tagPattern(id.Tag)}
	for _, k := range keys.Keys {
		return nil, fmt.Errorf("signing: cosign-key: the workflow holds no key, and %s signs too: during a move from a key to the workflow, ship from a job of your own that holds both", k)
	}
	if !strings.HasPrefix(s.Registry.Prefix, "ghcr.io/") {
		return nil, fmt.Errorf("registry.prefix: %s is not on ghcr.io, the registry a workflow's own token writes to", s.Registry.Prefix)
	}
	if s.Registry.Push.Name != "token" {
		return nil, fmt.Errorf("registry.push: %s is not token: the workflow gives its own token in the variable token_env names", s.Registry.Push.Name)
	}
	push, err := providers.Token(s.Registry.Push)
	if err != nil {
		return nil, fmt.Errorf("registry.push: %w", err)
	}
	v.PushEnv = push.TokenEnv
	switch s.Registry.Pull.Name {
	case "none":
	case "token":
		pull, err := providers.Token(s.Registry.Pull)
		if err != nil {
			return nil, fmt.Errorf("registry.pull: %w", err)
		}
		if pull.TokenEnv == v.PushEnv {
			return nil, fmt.Errorf("registry.pull: token_env %s is registry.push's too: the installer carries the pull account, and never the publisher's", pull.TokenEnv)
		}
		if strings.HasPrefix(strings.ToUpper(pull.TokenEnv), "GITHUB_") {
			return nil, fmt.Errorf("registry.pull: token_env %s: its password is a repository secret of that name, and GitHub takes none beginning with GITHUB_: name it otherwise", pull.TokenEnv)
		}
		v.PullEnv = pull.TokenEnv
	default:
		return nil, fmt.Errorf("registry.pull: %s is neither none nor token: the workflow has no file of accounts", s.Registry.Pull.Name)
	}
	d := s.Registry.Delete
	if k := s.Shapes.Kairos; k != nil && len(k.Formats()) > 0 && d.Or("oci").Name != "github" {
		return nil, errors.New("registry.delete: a release's new disks replace the channel's older ones, and ghcr deletes nothing through the registry's own interface: set `delete: { provider: github }`")
	}
	if d.Or("oci").Name == "github" {
		c, err := providers.GitHubDelete(d, s.Registry.Push)
		if err != nil {
			return nil, fmt.Errorf("registry.delete: %w", err)
		}
		if c.TokenEnv != v.PushEnv {
			return nil, fmt.Errorf("registry.delete: token_env %s is not registry.push's: the workflow has one token, its own", c.TokenEnv)
		}
	}
	if s.Version.Scheme.Name == "command" {
		return nil, errors.New("version.scheme: command: the job that signs runs none of the project's code: use a built-in scheme")
	}
	for _, path := range []string{o.Dir, o.Spec} {
		if !dirForm.MatchString(path) {
			return nil, fmt.Errorf("the project's path %q in its repository: a workflow takes letters, digits, `.`, `_`, `-` and `/` alone", path)
		}
	}
	if o.Since != "" {
		if _, err := time.Parse(time.DateOnly, o.Since); err != nil {
			return nil, fmt.Errorf("since %q is not a day (YYYY-MM-DD)", o.Since)
		}
	}
	if _, ok := s.Channels[o.Channel]; !ok {
		return nil, fmt.Errorf("channel %q is not declared (%s)", o.Channel, strings.Join(s.ChannelNames(), ", "))
	}
	if !sha256Form.MatchString(o.SHA256) {
		return nil, fmt.Errorf("the SHA-256 of stowage %q is not one", o.SHA256)
	}
	if err := v.jobs(s); err != nil {
		return nil, err
	}
	// Two variables of one name in a step make the whole file invalid.
	used := append(slices.Clone(stepVariables), v.Release.Env, v.Inspect.Env)
	for _, j := range v.Builds {
		used = append(used, j.Env)
	}
	for key, name := range map[string]string{"registry.push": v.PushEnv, "registry.pull": v.PullEnv} {
		if slices.Contains(used, name) {
			return nil, fmt.Errorf("%s: token_env %s is a variable the workflow's own steps use: name it otherwise", key, name)
		}
	}
	out := Files{}
	for name, t := range map[string]string{id.Workflow: releaseTemplate, VerifyFile(s.Name): verifyTemplate} {
		b, err := render(name, t, v)
		if err != nil {
			return nil, err
		}
		out[name] = b
	}
	return out, nil
}

func (v *values) jobs(s *spec.Spec) error {
	v.Release = newJob(publish.NodeRelease)
	v.Inspect = newJob(publish.NodeInspect)
	taken := map[string]bool{v.Release.Env: true, v.Inspect.Env: true}
	for _, n := range stepVariables {
		taken[n] = true
	}
	add := func(j job) job {
		for taken[j.ID] {
			j.ID += "_"
		}
		for taken[j.Env] {
			j.Env += "_"
		}
		taken[j.ID], taken[j.Env] = true, true
		v.Builds = append(v.Builds, j)
		return j
	}
	for _, node := range v.Nodes {
		name, ok := strings.CutPrefix(node, graph.KindImage+"/")
		if !ok {
			continue
		}
		j := newJob(node)
		j.Needs = []job{v.Release}
		for _, u := range s.Images[name].Untracked {
			if !untrackedForm.MatchString(u.Path) {
				return fmt.Errorf("images.%s.untracked: %q: a workflow takes a path of letters, digits, `.`, `_`, `+`, `-` and `/` alone", name, u.Path)
			}
			if !slices.ContainsFunc(v.Untracked, func(o spec.Untracked) bool { return o.Path == u.Path }) {
				v.Untracked = append(v.Untracked, u)
			}
		}
		v.Images = append(v.Images, add(j))
	}
	if !slices.Contains(v.Nodes, graph.KindOSBundle) {
		return nil
	}
	b := newJob(graph.KindOSBundle)
	b.Needs = append([]job{v.Release}, v.Images...)
	b = add(b)
	v.OS = &b
	for _, node := range v.Nodes {
		if strings.HasPrefix(node, publish.NodeDisk("")) {
			d := newJob(node)
			d.Needs, d.OnDemand = []job{v.Release, b}, !s.Shapes.Kairos.AlwaysDisks()
			add(d)
			v.OnDemand = d.OnDemand
		}
	}
	return nil
}

// newJob is node's job: its id takes no dot, which an image's name may hold, and its variable no dash.
func newJob(node string) job {
	part := publish.PartDir(node)
	return job{ID: strings.ReplaceAll(part, ".", "_"), Node: node, Part: part, Env: strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(part))}
}

// tagPattern is the GitHub filter of the tags of form, whose own characters stand for themselves.
func tagPattern(form string) string {
	before, after, _ := strings.Cut(form, "{v}")
	quote := func(s string) string { return strings.ReplaceAll(s, "+", `\+`) }
	return quote(before) + "*" + quote(after)
}

func render(name, text string, v values) ([]byte, error) {
	t, err := template.New(name).Delims("[[", "]]").Option("missingkey=error").Parse(text)
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
