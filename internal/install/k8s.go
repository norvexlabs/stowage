package install

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/helm"
	"github.com/norvexlabs/stowage/internal/providers"
	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/spec"
	"github.com/norvexlabs/stowage/internal/ui"
)

// K8sOptions is one run of `<short>-stow k8s`.
type K8sOptions struct {
	// kit, set for one handoff's run, names the hook's objects after that handoff.
	kit       string
	Namespace string // the release's namespace
	Release   string // the helm release's name
	Context   string // the kubeconfig context; empty is the current one
	// Values are the operator's chart values files, given to helm after the ones the installer
	// writes, so they win.
	Values []string
	// Registry is the prefix the chart and the images are pulled from (a mirror); empty is the
	// project's registry on an install, the one the release was installed from on an upgrade.
	Registry string
	// PullLogin (--image-pull-login) writes the cluster's pull Secret for a mirror's host from the
	// Docker client's login the installer reads the mirror with: copying that login into the
	// cluster is the operator's choice, never made for them.
	PullLogin bool
	Timeout   time.Duration
	Revision  int // rollback: the helm revision to go back to; 0 is the one before the last upgrade
	// Data lets uninstall delete the release's PersistentVolumeClaims without asking.
	Data bool
	// UnsafeSysctls gives the pods the network settings the kubelet must allow (tune.Pod): true
	// gives them, false takes them away, nil keeps the release's (none on an install).
	UnsafeSysctls *bool
	Helm          Tool
	Kubectl       Tool
	// JobImage pins the installer image ref (an index) to the image a Job runs; nil reads the
	// index in the registry at prefix (jobImage).
	JobImage func(ctx context.Context, prefix, ref string) (string, error)
}

// MinHelm is the oldest helm the installer accepts: --reset-then-reuse-values.
var MinHelm = [3]int{3, 14, 0}

// maxChart bounds the chart archive read from the registry.
var maxChart int64 = 64 << 20

// managedBy labels the Secrets the installer writes.
const managedBy = "stowage"

// dnsLabel is a Kubernetes name of one DNS label (RFC 1123).
var dnsLabel = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// deployed is what a release of the chart records about itself in its values block.
type deployed struct {
	Registry string `json:"registry"`
	Release  struct {
		Name     string `json:"name"`
		Version  string `json:"version"`
		Revision int    `json:"revision"`
		Channel  string `json:"channel"`
		Tag      string `json:"tag"`
		// Installer is the release's installer image by digest (k8sInstallerKey); empty when the
		// deploy did not read it.
		Installer string `json:"installer"`
		// InstallerRelease is the release Installer was recorded for (k8sInstallerOfKey).
		InstallerRelease string `json:"installerRelease"`
	} `json:"release"`
	// PublicKeys are the keys the release was installed with: an installer carrying none does
	// not upgrade it.
	// Raw: a value of another shape an operator set must not break every verb.
	PublicKeys json.RawMessage `json:"publicKeys"`
	// Sysctls are the pods' network settings the release was given (stowage.sysctls). Raw, as
	// PublicKeys.
	Sysctls json.RawMessage `json:"sysctls"`
	// PullSecret is the pull Secret the release's pods name (stowage.pullSecret); "" for none.
	// Raw, as PublicKeys.
	PullSecret json.RawMessage `json:"pullSecret"`
}

// pullSecretName is the pull Secret the release names, "" when none or one of another shape.
func (d *deployed) pullSecretName() string {
	var s string
	if json.Unmarshal(d.PullSecret, &s) != nil {
		return ""
	}
	return s
}

// givesSysctls reports whether the release's values give its pods network settings.
func (d *deployed) givesSysctls() bool {
	var l []any
	return json.Unmarshal(d.Sysctls, &l) == nil && len(l) > 0
}

// listedKeys is the set of PEM keys (trimmed) a stowage.publicKeys value lists; a value of any
// other shape lists none.
func listedKeys(raw json.RawMessage) map[string]bool {
	var l []any
	if json.Unmarshal(raw, &l) != nil {
		return nil
	}
	out := map[string]bool{}
	for _, k := range l {
		s, ok := k.(string)
		if !ok {
			s = fmt.Sprint(k) // listed, matching no key
		}
		out[strings.TrimSpace(s)] = true
	}
	return out
}

// helmRelease is a line of `helm list`.
type helmRelease struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	AppVersion string `json:"app_version"`
}

// helmRevision is a line of `helm history`.
type helmRevision struct {
	Revision    int    `json:"revision"`
	Status      string `json:"status"`
	Chart       string `json:"chart"`
	Description string `json:"description"`
}

// rolledBackTo matches the description helm gives a revision a rollback made.
var rolledBackTo = regexp.MustCompile(`^Rollback to ([0-9]+)$`)

// releaseHistory is a release's helm history, newest first, and the values of the revisions read
// from it, each read once.
type releaseHistory struct {
	in   *Installer
	revs []helmRevision
	vals map[int]*revValues
}

// noPrevious: the release has no revision a rollback goes back to.
type noPrevious struct{ msg string }

func (e noPrevious) Error() string { return e.msg }

// helmHistory reads the release's helm history.
func (in *Installer) helmHistory(ctx context.Context) (*releaseHistory, error) {
	out, err := in.helm(ctx, Cmd{Args: []string{"history", in.O.K8s.Release, "--max", "1000", "--output", "json"}})
	if err != nil {
		return nil, err
	}
	var hs []helmRevision
	if err := json.Unmarshal(out, &hs); err != nil {
		return nil, fmt.Errorf("helm history: %w", err)
	}
	slices.SortFunc(hs, func(a, b helmRevision) int { return cmp.Compare(b.Revision, a.Revision) }) // newest first
	return &releaseHistory{in: in, revs: hs, vals: map[int]*revValues{}}, nil
}

// values is every value revision rev ran with, as canonical JSON (revisionRead), read once.
func (h *releaseHistory) values(ctx context.Context, rev int) ([]byte, error) {
	v, err := h.read(ctx, rev)
	if err != nil {
		return nil, err
	}
	return v.full, nil
}

// ran is revision rev's values as what it ran is compared: without the values a deploy records
// about itself (selfRecorded), made the first time a comparison asks.
func (h *releaseHistory) ran(ctx context.Context, rev int) ([]byte, error) {
	v, err := h.read(ctx, rev)
	if err != nil {
		return nil, err
	}
	if v.ran == nil {
		for _, path := range selfRecorded {
			deletePath(v.tree, append([]string{helm.ValuesKey}, path...))
		}
		if v.ran, err = json.Marshal(v.tree); err != nil {
			return nil, fmt.Errorf("helm get values --revision %d: %w", rev, err)
		}
	}
	return v.ran, nil
}

func (h *releaseHistory) read(ctx context.Context, rev int) (*revValues, error) {
	if v, ok := h.vals[rev]; ok {
		return v, nil
	}
	full, tree, err := h.in.revisionRead(ctx, rev)
	if err != nil {
		return nil, err
	}
	h.vals[rev] = &revValues{full: full, tree: tree}
	return h.vals[rev], nil
}

// revValues is a revision's values read once: as canonical JSON, decoded, and as what it ran
// (ran).
type revValues struct {
	full []byte
	tree any
	ran  []byte
}

// deployed is what the release runs, as its latest revision's values record it (deployedIn); an
// error when helm lists no revision.
func (h *releaseHistory) deployed(ctx context.Context) (*deployed, error) {
	k := h.in.O.K8s
	rev := h.latest()
	if rev == 0 {
		return nil, fmt.Errorf("helm history lists no revision of %s in %s", k.Release, k.Namespace)
	}
	raw, err := h.values(ctx, rev)
	if err != nil {
		return nil, err
	}
	return h.in.deployedIn(raw, fmt.Sprintf("helm get values --revision %d", rev))
}

// revision is revision rev as the history lists it; nil when it does not.
func (h *releaseHistory) revision(rev int) *helmRevision {
	for i := range h.revs {
		if h.revs[i].Revision == rev {
			return &h.revs[i]
		}
	}
	return nil
}

// latest is the newest revision; 0 when helm lists none.
func (h *releaseHistory) latest() int {
	if len(h.revs) == 0 {
		return 0
	}
	return h.revs[0].Revision
}

// previous is the revision a rollback goes back to. After a revision that did not deploy (a
// failed upgrade or rollback helm left), the latest one that deployed: what ran before it. Otherwise
// one upgrade back: the latest revision that deployed before the one the release runs came from (a
// revision a rollback made comes from the one it copies) and that ran other values, so neither a
// failed revision nor a copy of what runs (a rollback's, or an upgrade that changed nothing) is
// chosen. A noPrevious when h holds none.
func (h *releaseHistory) previous(ctx context.Context) (int, error) {
	k, hs := h.in.O.K8s, h.revs
	if len(hs) == 0 {
		return 0, noPrevious{fmt.Sprintf("helm history lists no revision of %s in %s", k.Release, k.Namespace)}
	}
	latest := hs[0]
	if latest.Status == "uninstalled" { // `helm uninstall --keep-history`: what ran until then
		return latest.Revision, nil
	}
	if !deployedOnce(latest) {
		for _, r := range hs[1:] {
			if deployedOnce(r) {
				return r.Revision, nil
			}
		}
		return 0, noPrevious{fmt.Sprintf("release %s in %s has no revision that deployed (`helm history %s --namespace %s` lists them)", k.Release, k.Namespace, k.Release, k.Namespace)}
	}
	byRev := map[int]helmRevision{}
	for _, r := range hs {
		byRev[r.Revision] = r
	}
	// Each step goes to a lower revision, so the walk ends; a revision helm no longer keeps ends it.
	from := latest.Revision
	for {
		r, ok := byRev[from]
		m := rolledBackTo.FindStringSubmatch(r.Description)
		if !ok || m == nil {
			break
		}
		n, err := strconv.Atoi(m[1])
		if err != nil || n >= from {
			break
		}
		from = n
	}
	var running []byte
	var err error
	for _, r := range hs {
		if r.Revision >= from || !deployedOnce(r) {
			continue
		}
		if r.Chart == latest.Chart {
			if running == nil {
				if running, err = h.ran(ctx, latest.Revision); err != nil {
					return 0, err
				}
			}
			ran, err := h.ran(ctx, r.Revision)
			if err != nil {
				return 0, err
			}
			if bytes.Equal(ran, running) {
				continue
			}
		}
		return r.Revision, nil
	}
	return 0, noPrevious{fmt.Sprintf("release %s in %s has no revision that ran something else before revision %d, the one it runs comes from (`helm history %s --namespace %s` lists them; --revision N picks one)",
		k.Release, k.Namespace, from, k.Release, k.Namespace)}
}

// deployedOnce: the revision deployed (superseded: deployed, then replaced; deployed: still runs,
// as after a failed upgrade helm did not roll back).
func deployedOnce(h helmRevision) bool { return h.Status == "superseded" || h.Status == "deployed" }

// revisionValues is every value a revision ran with, as canonical JSON.
// revisionRead is revision rev's values as canonical JSON, and as decoded from it.
func (in *Installer) revisionRead(ctx context.Context, rev int) ([]byte, any, error) {
	out, err := in.helm(ctx, Cmd{Args: []string{"get", "values", in.O.K8s.Release, "--revision", strconv.Itoa(rev), "--all", "--output", "json"}})
	if err != nil {
		return nil, nil, err
	}
	d := json.NewDecoder(bytes.NewReader(out))
	d.UseNumber() // numbers compared as written, not as float64
	var v any
	if err := d.Decode(&v); err != nil {
		return nil, nil, fmt.Errorf("helm get values --revision %d: %w", rev, err)
	}
	full, err := json.Marshal(v) // map keys sorted, no spacing
	if err != nil {
		return nil, nil, fmt.Errorf("helm get values --revision %d: %w", rev, err)
	}
	return full, v, nil
}

// deletePath deletes the value at path in v, nested maps; nothing when one is missing.
func deletePath(v any, path []string) {
	for _, k := range path[:len(path)-1] {
		m, _ := v.(map[string]any)
		v = m[k]
	}
	if m, ok := v.(map[string]any); ok {
		delete(m, path[len(path)-1])
	}
}

// envSecret names the Secret holding the release's secrets and inputs, as KEY: value.
func (k K8sOptions) envSecret() string { return k.Release + "-stowage" }

// pullSecret names the Secret holding the pull account, as a Docker config.
func (k K8sOptions) pullSecret() string { return k.Release + "-stowage-pull" }

// filesSecret is the Secret holding each file input's content under its key, for a chart to mount.
func (k K8sOptions) filesSecret() string { return k.Release + "-stowage-files" }

// secretFilesSecret is the Secret holding each secret delivered as a file (as_file) under its key,
// for a chart to mount: never in envSecret, which a chart may read whole into an environment.
func (k K8sOptions) secretFilesSecret() string { return k.Release + "-stowage-secret-files" }

// k8sRecorded is what the release records: envSecret's data, with each key secretFilesSecret holds
// that this release delivers as a file, or that envSecret does not hold (a key a later release
// delivered as a file, carried back). Nil when envSecret is absent.
func (in *Installer) k8sRecorded(ctx context.Context) (map[string]string, error) {
	k := in.O.K8s
	in.k8sHeld.env, in.k8sHeld.files, in.k8sHeld.derived = nil, nil, derivedList{}
	rec, meta, err := in.readSecretMeta(ctx, k.envSecret())
	if err != nil {
		return nil, err
	}
	if rec == nil {
		// None recorded yet: a Secret of the secret files' name is another tool's, or one left
		// behind; another tool's is refused before a run writes over it.
		if len(in.R.Spec.AsFileKeys()) > 0 {
			if _, err := in.readSecret(ctx, k.secretFilesSecret()); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}
	in.k8sHeld.env = map[string]bool{}
	for key := range rec {
		in.k8sHeld.env[key] = true
	}
	if list, ok := meta.Annotations[derivedAnnotation]; ok {
		keys := map[string]bool{}
		for _, key := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' }) {
			keys[key] = true
		}
		in.k8sHeld.derived = listDerived(keys)
	}
	files, err := in.readSecret(ctx, k.secretFilesSecret())
	var foreign *foreignSecret
	if errors.As(err, &foreign) && len(in.R.Spec.AsFileKeys()) == 0 {
		return rec, nil // never written nor read: the name is free for another tool's
	}
	if err != nil {
		return nil, err
	}
	in.k8sHeld.files = files
	for key, v := range files {
		// A key this release declares: delivered as a file, or carried back from one (a later
		// release delivered it so); a key it does not declare stays in that Secret alone, for the
		// release a rollback brings back, never in envSecret.
		_, held := rec[key]
		if in.R.Spec.AsFile(key) || !held && in.R.Spec.Declares(key) {
			rec[key] = v
		}
	}
	return rec, nil
}

// k8sCtl is the command line of a k8s verb on this release.
func (in *Installer) k8sCtl(verb string) string {
	return in.R.Ctl() + " k8s " + verb + k8sTarget(in.O.K8s)
}

// k8sTarget is the flags naming the release, as an operator gives them again.
func k8sTarget(k K8sOptions) string {
	s := " --namespace " + shellQuote(k.Namespace) + " --release " + shellQuote(k.Release)
	if k.Context != "" {
		s += " --kube-context " + shellQuote(k.Context)
	}
	return s
}

// checkTarget refuses a namespace or a release name Kubernetes would refuse, and names that leave
// no room for the Secrets named after the release.
func (in *Installer) checkTarget() error {
	in.k8sRun = true // every k8s verb checks its target first: heldLogin waits for k8sLogins
	k := in.O.K8s
	if len(k.Namespace) > 63 || !dnsLabel.MatchString(k.Namespace) {
		return fmt.Errorf("--namespace %q: a namespace is a DNS label (lower-case letters, digits, '-'; at most 63)", k.Namespace)
	}
	if len(k.Release) > 53 || !dnsLabel.MatchString(k.Release) {
		return fmt.Errorf("--release %q: a release name is a DNS label of at most 53 characters (lower-case letters, digits, '-')", k.Release)
	}
	return nil
}

func (in *Installer) helm(ctx context.Context, c Cmd) ([]byte, error) {
	k := in.O.K8s
	c.Args = append(c.Args, "--namespace", k.Namespace)
	if k.Context != "" {
		c.Args = append(c.Args, "--kube-context", k.Context)
	}
	return k.Helm.Run(ctx, c)
}

func (in *Installer) kubectl(ctx context.Context, c Cmd) ([]byte, error) {
	k := in.O.K8s
	c.Args = append(c.Args, k.kubectlTarget()...)
	return k.Kubectl.Run(ctx, c)
}

// kubectlTarget are the flags every kubectl command of the run takes — the namespace, and the
// context when one is given —, the ones a hint names too (kubectlWhere).
func (k K8sOptions) kubectlTarget() []string {
	if k.Context != "" {
		return []string{"--namespace", k.Namespace, "--context", k.Context}
	}
	return []string{"--namespace", k.Namespace}
}

// checkHelm requires helm ≥ MinHelm and returns its major version.
func (in *Installer) checkHelm(ctx context.Context) (int, error) {
	out, err := in.O.K8s.Helm.Run(ctx, Cmd{Args: []string{"version", "--template", "{{.Version}}"}})
	if err != nil {
		return 0, fmt.Errorf("helm is required: %w", err)
	}
	v, ok := parseVersion(string(out))
	if !ok {
		return 0, fmt.Errorf("helm version %q could not be read", strings.TrimSpace(string(out)))
	}
	if older(v, MinHelm) {
		return 0, fmt.Errorf("helm %d.%d.%d is older than %d.%d.%d, the oldest this installer runs", v[0], v[1], v[2], MinHelm[0], MinHelm[1], MinHelm[2])
	}
	return v[0], nil
}

// release returns the helm release, in any status, nil when the namespace has none of that name.
// Each status is named: helm 3 lists deployed and failed releases by default, and helm 4 has no --all.
func (in *Installer) release(ctx context.Context) (*helmRelease, error) {
	k := in.O.K8s
	out, err := in.helm(ctx, Cmd{Args: []string{"list", "--filter", "^" + regexp.QuoteMeta(k.Release) + "$",
		"--deployed", "--failed", "--pending", "--superseded", "--uninstalled", "--uninstalling", "--output", "json"}})
	if err != nil {
		return nil, err
	}
	var rs []helmRelease
	if err := json.Unmarshal(out, &rs); err != nil {
		return nil, fmt.Errorf("helm list: %w", err)
	}
	for _, r := range rs {
		if r.Name == k.Release {
			return &r, nil
		}
	}
	// A status helm list shows under no flag (helm's unknown) is still a release: helm status
	// reads any, and says when there is none.
	out, err = in.helm(ctx, Cmd{Args: []string{"status", k.Release, "--output", "json"}})
	if err != nil {
		if strings.Contains(err.Error(), "release: not found") {
			return nil, nil
		}
		return nil, err
	}
	var st struct {
		Info struct {
			Status string `json:"status"`
		} `json:"info"`
	}
	if err := json.Unmarshal(out, &st); err != nil {
		return nil, fmt.Errorf("helm status: %w", err)
	}
	return &helmRelease{Name: k.Release, Status: st.Info.Status}, nil
}

// installedRelease reads what the release runs from its values; an error when it was not installed
// from a chart of this project.
func (in *Installer) installedRelease(ctx context.Context) (*deployed, error) {
	out, err := in.helm(ctx, Cmd{Args: []string{"get", "values", in.O.K8s.Release, "--all", "--output", "json"}})
	if err != nil {
		return nil, err
	}
	return in.deployedIn(out, "helm get values")
}

// deployedIn is what values, read by the helm call named, record the release runs; an error when
// it was not installed from a chart of this project.
func (in *Installer) deployedIn(values []byte, read string) (*deployed, error) {
	k := in.O.K8s
	var v struct {
		Stowage *deployed `json:"stowage"`
	}
	if err := json.Unmarshal(values, &v); err != nil {
		return nil, fmt.Errorf("%s: %w", read, err)
	}
	if v.Stowage == nil || v.Stowage.Release.Name == "" {
		return nil, refuse("give the --release and --namespace of a release installed from this project's chart", "release %s in %s was not installed from a chart Stowage published", k.Release, k.Namespace)
	}
	if v.Stowage.Release.Name != in.R.Manifest.Name {
		return nil, refuse("give the --release and --namespace of a release of "+in.R.Manifest.Name, "release %s in %s runs %q, not %q", k.Release, k.Namespace, v.Stowage.Release.Name, in.R.Manifest.Name)
	}
	return v.Stowage, nil
}

// k8sInputs is every input an install on Kubernetes records: the project's that apply to the
// kubernetes shape and to no front mode (a front is Docker's).
func (in *Installer) k8sInputs() []input {
	var out []input
	for _, i := range in.R.Spec.Inputs {
		if i.OnKubernetes() {
			check := textInputCheck
			if pick := in.imagePick(i.Key); pick != nil {
				check = chainChecks(check, pick)
			}
			if i.File() {
				check = fileInputCheck(i)
			}
			out = append(out, input{Input: i, check: check})
		}
	}
	return out
}

// readSecret returns the data of a Secret the installer wrote; nil when there is none. A Secret of
// that name it did not write is refused: it is never written over.
func (in *Installer) readSecret(ctx context.Context, name string) (map[string]string, error) {
	data, _, err := in.readSecretLabeled(ctx, name)
	return data, err
}

// readSecretLabeled is readSecret, with the Secret's labels.
func (in *Installer) readSecretLabeled(ctx context.Context, name string) (map[string]string, map[string]string, error) {
	data, meta, err := in.readSecretMeta(ctx, name)
	return data, meta.Labels, err
}

// readSecretMeta is readSecret, with the Secret's labels and annotations.
func (in *Installer) readSecretMeta(ctx context.Context, name string) (data map[string]string, meta k8sMeta, err error) {
	out, err := in.kubectl(ctx, Cmd{Args: []string{"get", "secret", name, "--ignore-not-found", "--output", "json"}})
	if err != nil {
		return nil, meta, err
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, meta, nil
	}
	var s struct {
		Metadata k8sMeta           `json:"metadata"`
		Data     map[string][]byte `json:"data"`
	}
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, meta, fmt.Errorf("secret %s: %w", name, err)
	}
	want := in.secretLabels()
	// Who wrote it first: another tool's Secret is named as such, not as another release's.
	for _, key := range []string{"app.kubernetes.io/managed-by", "app.kubernetes.io/part-of", "app.kubernetes.io/instance"} {
		if got, want := s.Metadata.Labels[key], want[key]; got != want {
			return nil, meta, &foreignSecret{fmt.Sprintf("secret %s in %s was not written by %s for release %s (label %s is %q, not %q): it is not written over", name, in.O.K8s.Namespace, in.R.Ctl(), in.O.K8s.Release, key, got, want)}
		}
	}
	data = map[string]string{}
	for k, v := range s.Data {
		data[k] = string(v)
	}
	return data, s.Metadata, nil
}

// pullLoginLabel marks the pull Secret a run wrote from --registry-login-file's login
// (pullLoginByRun): a later run without the flag keeps it rather than write the pull account over
// it. A run writing the Secret otherwise leaves the label out, and the server-side apply removes it.
const (
	pullLoginLabel = "stowage.dev/pull-login"
	pullLoginByRun = "install"
)

// k8sTakeLogin checks --registry-login-file's login (O.RegistryLogin; nil: none) for a deploy
// whose images come from prefix: one auths entry for prefix's host, neither beside
// --image-pull-login nor beside the pull account's password (TOKEN_ENV), which each give the pull
// Secret another login. It is then the login this run reads prefix with (heldLogin), and the pull
// Secret's.
func (in *Installer) k8sTakeLogin(prefix string) error {
	raw := in.O.RegistryLogin
	if raw == nil {
		return nil
	}
	if in.O.K8s.PullLogin {
		return refuse("give --registry-login-file or --image-pull-login", "--registry-login-file gives the pull Secret its login, --image-pull-login copies the Docker client's: give one")
	}
	if len(raw) > maxRegistryLogin {
		return fmt.Errorf("--registry-login-file is over %d KiB: one entry is a few hundred bytes", maxRegistryLogin>>10)
	}
	l, err := parseRegistryLogin(raw)
	if err != nil {
		return fmt.Errorf("--registry-login-file: %w", err)
	}
	if h := registryHost(prefix); !strings.EqualFold(l.Host, h) {
		return fmt.Errorf("--registry-login-file: the login is for %s, but the release's images come from %s at %s: give an auths entry for %s", l.Host, prefix, h, h)
	}
	if in.tokenGiven(prefix) {
		c, _ := providers.Token(in.R.Spec.Registry.Pull)
		return refuse("leave out --registry-login-file, or unset "+c.TokenEnv, "--registry-login-file and %s both give the pull Secret of %s a login: give one", c.TokenEnv, prefix)
	}
	in.k8sLogin = &l
	return nil
}

// tokenGiven reports whether the pull account's password is given this run (TOKEN_ENV) for prefix,
// the release's own registry.
func (in *Installer) tokenGiven(prefix string) bool {
	p := in.R.Spec.Registry.Pull
	if prefix != in.R.Spec.Registry.Prefix || p.Name != "token" {
		return false
	}
	c, err := providers.Token(p)
	return err == nil && in.O.getenv(c.TokenEnv) != ""
}

// pullLoginHeld is the login the release's pull Secret holds when --registry-login-file gave it
// (pullLoginLabel); nil otherwise. Another tool's Secret of that name, or one without the label,
// holds none of the installer's and is never read as a login. err is kubectl's read failing;
// broken, why the login of a labelled Secret that was read does not parse.
func (in *Installer) pullLoginHeld(ctx context.Context) (held *registryLogin, broken string, err error) {
	data, labels, err := in.readSecretLabeled(ctx, in.O.K8s.pullSecret())
	var foreign *foreignSecret
	if errors.As(err, &foreign) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if labels[pullLoginLabel] != pullLoginByRun {
		return nil, "", nil
	}
	l, err := parseRegistryLogin(secretLogin([]byte(data[".dockerconfigjson"])))
	if err != nil {
		return nil, err.Error(), nil
	}
	return &l, "", nil
}

// secretLogin is a pull Secret's Docker config as a login file parseRegistryLogin reads: the
// entry dockerAuths writes holds the user and password twice, in auth and in username and
// password, and keeps auth alone when both say the same. Any other config is returned as it is.
func secretLogin(raw []byte) []byte {
	var doc struct {
		Auths map[string]loginEntry `json:"auths"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&doc) != nil || len(doc.Auths) != 1 {
		return raw
	}
	for host, e := range doc.Auths {
		if e.Auth == "" || e.Username == "" || e.Password == "" || e.Auth != base64.StdEncoding.EncodeToString([]byte(e.Username+":"+e.Password)) {
			return raw
		}
		out, err := json.Marshal(map[string]any{"auths": map[string]loginEntry{host: {Auth: e.Auth}}})
		if err != nil {
			return raw
		}
		return out
	}
	return raw
}

// k8sLogins takes the login a Kubernetes run reads prefix with, before its first read of it:
// --registry-login-file's (k8sTakeLogin); without it, unless --image-pull-login asks for the
// Docker client's, the one the release's pull Secret holds from a run before, which heldLogin
// gives the reads of its own host alone, after the password TOKEN_ENV gives. The Secret is read
// once per run and prefix (k8sPulls), so every read of one prefix takes one login. When kubectl
// cannot read the Secret, a run that writes it (writes: install, upgrade, reset-db) is refused,
// as it would write over a login it cannot see; any other run logs it and reads without a login.
// A labelled Secret whose login does not parse is logged, with the way to give one again, and the
// run goes on as one holding no login: a run writing the Secret writes the account it has over it.
// heldLogin refuses a Kubernetes run's read of a prefix before it.
func (in *Installer) k8sLogins(ctx context.Context, prefix string, writes bool) error {
	if _, ok := in.k8sPulls[prefix]; ok {
		return nil
	}
	if err := in.k8sTakeLogin(prefix); err != nil {
		return err
	}
	var held *registryLogin
	if in.k8sLogin == nil && !in.O.K8s.PullLogin {
		name := in.O.K8s.pullSecret()
		h, broken, err := in.pullLoginHeld(ctx)
		switch {
		case err != nil && writes:
			return fmt.Errorf("the pull Secret %s could not be read (%v): run again once it can be read (the run needs `get` on that Secret in %s) — a run that cannot see it would overwrite the login --registry-login-file gave", name, err, in.O.K8s.Namespace)
		case err != nil:
			in.O.logf("the pull Secret %s could not be read (%v); this run reads the registry without the login it may hold", name, err)
		case broken != "":
			in.O.logf("the pull Secret %s: the login --registry-login-file gave does not read (%s); this run reads the registry without it (`%s --registry-login-file FILE` gives one again)", name, broken, in.k8sCtl("upgrade"))
		}
		held = h
	}
	if in.k8sPulls == nil {
		in.k8sPulls = map[string]*registryLogin{}
	}
	in.k8sPulls[prefix] = held
	return nil
}

// pullKeep is what a run does with the pull Secret holding a login a run before gave (k8sPulls).
type pullKeep int

const (
	pullNoLogin  pullKeep = iota // none held, or this run gives the Secret its login: written as the run decides
	pullKept                     // kept as it is, and the pods name it
	pullReplaced                 // the pull account written over it
	pullDropped                  // a login for another host than the images': the pods name it no longer
)

// pullLoginRule is what a run whose images come from prefix does with the pull Secret holding a
// login a run before gave, token being the pull account's password it would write ("" for none),
// and the line it logs. A login for another host is never named for prefix's images: the pull
// account replaces it when the run has one, else the pods name no pull Secret. On prefix's host
// it is kept, unless the pull account's password is given (TOKEN_ENV).
func (in *Installer) pullLoginRule(prefix, token string) (pullKeep, string) {
	held, name, host := in.k8sPulls[prefix], in.O.K8s.pullSecret(), registryHost(prefix)
	switch {
	case held == nil:
		return pullNoLogin, ""
	case !strings.EqualFold(held.Host, host) && token != "":
		return pullReplaced, fmt.Sprintf("the pull Secret %s holds a login --registry-login-file gave for %s, but the images come from %s: the pull account replaces it", name, held.Host, host)
	case !strings.EqualFold(held.Host, host):
		return pullDropped, fmt.Sprintf("the pull Secret %s holds a login --registry-login-file gave for %s, but the images come from %s: the pods no longer name it and pull from %s without a login (`%s --registry-login-file FILE`, FILE an auths entry for %s, gives them one)", name, held.Host, host, host, in.k8sCtl("upgrade"), host)
	case in.tokenGiven(prefix):
		return pullReplaced, fmt.Sprintf("the pull Secret %s holds a login --registry-login-file gave: the pull account's password, given, replaces it", name)
	}
	return pullKept, fmt.Sprintf("the pull Secret %s keeps the login --registry-login-file gave for %s (a run with --registry-login-file replaces it)", name, host)
}

// k8sObject is a Kubernetes object the installer applies.
type k8sObject struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Metadata   k8sMeta           `json:"metadata"`
	Type       string            `json:"type,omitempty"`
	Data       map[string][]byte `json:"data,omitempty"`
}

type k8sMeta struct {
	Name      string            `json:"name"`
	Namespace string            `json:"namespace,omitempty"`
	Labels    map[string]string `json:"labels,omitempty"`
	// Annotations are given on each apply: one left out is removed.
	Annotations map[string]string `json:"annotations,omitempty"`
}

func (in *Installer) secretObject(name, typ string, data map[string][]byte) k8sObject {
	k := in.O.K8s
	return k8sObject{APIVersion: "v1", Kind: "Secret", Type: typ, Data: data, Metadata: k8sMeta{Name: name, Namespace: k.Namespace, Labels: in.secretLabels()}}
}

// secretLabels mark a Secret the installer writes, for this project's release: one of its names
// without all of them is never written over or read.
func (in *Installer) secretLabels() map[string]string {
	return map[string]string{
		"app.kubernetes.io/managed-by": managedBy,
		"app.kubernetes.io/part-of":    in.R.Spec.Name,
		"app.kubernetes.io/instance":   in.O.K8s.Release,
	}
}

// dockerAuths is a pull account as a kubernetes.io/dockerconfigjson Secret holds it.
func dockerAuths(host, user, token string) ([]byte, error) {
	auth := base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
	return json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{"username": user, "password": token, "auth": auth}}})
}

// deploy is a plan the installer applies: the Secrets, then the chart.
type deploy struct {
	namespace     bool // the namespace is created
	env           map[string]string
	secret        map[string]bool   // keys of env never printed
	derived       derivedList       // the inputs of env derived; not known keeps the Secret's list
	changed       []string          // keys this run adds to env, changes or removes from it
	pull          []byte            // the pull Secret's Docker config; nil writes none
	pullLogin     bool              // pull is the login --registry-login-file gave (pullLoginLabel)
	files         map[string][]byte // the files Secret's data; nil writes none
	asFile        []string          // the keys of env delivered as files: in secretFilesSecret, never envSecret
	heldEnv       map[string]bool   // the keys envSecret held (k8sRecorded)
	heldFiles     map[string]string // what secretFilesSecret held (k8sRecorded)
	historyAsFile map[string]bool   // the keys every revision of the helm history delivers as files
	restart       []string          // the keys whose readers an upgrade restarts (k8sRestartList)
	values        []byte            // the values file the installer gives helm
}

// secretFiles is secretFilesSecret's data: each key the release delivers as a file, empty while env
// holds none (an optional input left empty), so a chart's mount of it holds a file either way; and
// each key the Secret held already, with env's value (its own while env holds none), so a release a
// rollback brings back that delivers it as a file never mounts an older value. Nil, writing none,
// when the release delivers none and the Secret held none.
func (d deploy) secretFiles() map[string][]byte {
	if len(d.asFile) == 0 && len(d.heldFiles) == 0 {
		return nil
	}
	data := map[string][]byte{}
	for key, v := range d.heldFiles {
		data[key] = []byte(v)
		if cur, ok := d.env[key]; ok {
			data[key] = []byte(cur)
		}
	}
	for _, key := range d.asFile {
		data[key] = []byte(d.env[key])
	}
	return data
}

// inEnvSecret reports whether key of env is written to envSecret: every key but one delivered as a
// file, which stays where envSecret held it while a revision of the release's helm history reads
// it there (historyAsFile leaves it out), as a rollback may bring that one back; once every one
// delivers it as a file, a run drops it.
func (d deploy) inEnvSecret(key string) bool {
	return !slices.Contains(d.asFile, key) || d.heldEnv[key] && !d.historyAsFile[key]
}

// historyAsFile is which of keys every revision of the release's helm history that deployed lists
// in its values' stowage.asFile: none for a release in no history yet. It stops reading once none
// of keys is left.
func (in *Installer) historyAsFile(ctx context.Context, keys []string) (map[string]bool, error) {
	h, err := in.helmHistory(ctx)
	if err != nil {
		return nil, err
	}
	all := map[string]bool{}
	for _, k := range keys {
		all[k] = true
	}
	seen := false
	for _, r := range h.revs {
		if !deployedOnce(r) {
			continue
		}
		if len(all) == 0 {
			return all, nil
		}
		seen = true
		raw, err := h.values(ctx, r.Revision)
		if err != nil {
			return nil, err
		}
		var v struct {
			Stowage struct {
				AsFile []string `json:"asFile"`
			} `json:"stowage"`
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, fmt.Errorf("helm get values --revision %d: %w", r.Revision, err)
		}
		listed := map[string]bool{}
		for _, k := range v.Stowage.AsFile {
			if all[k] {
				listed[k] = true
			}
		}
		all = listed
	}
	if !seen {
		return nil, nil
	}
	return all, nil
}

// k8sSecrets fills d's Secrets' data for a run: the values (k8sEnv), the file inputs' (k8sFiles),
// the keys delivered as files and what the Secrets held, read once (k8sRecorded).
func (in *Installer) k8sSecrets(ctx context.Context, d *deploy, upgrade bool) (err error) {
	d.asFile = in.R.Spec.AsFileKeys()
	if d.env, d.secret, d.changed, err = in.k8sEnv(ctx, upgrade); err != nil {
		return err
	}
	d.derived = listDerived(in.follows)
	d.heldEnv, d.heldFiles = in.k8sHeld.env, in.k8sHeld.files
	// Read only when a key delivered as a file is held in envSecret, which it may still have to keep.
	var heldAsFile []string
	for _, k := range d.asFile {
		if d.heldEnv[k] {
			heldAsFile = append(heldAsFile, k)
		}
	}
	if upgrade && len(heldAsFile) > 0 {
		if d.historyAsFile, err = in.historyAsFile(ctx, heldAsFile); err != nil {
			return err
		}
	}
	d.files, err = in.k8sFiles(ctx, d.env)
	return err
}

// K8sInstall installs the release the installer carries as a new helm release: its namespace
// and Secrets, then `helm upgrade --install` with the chart pulled by the digest the release
// records, rolled back by helm when it does not become ready. A Secret left by an install that
// stopped is kept, its values never asked or generated again.
func (in *Installer) K8sInstall(ctx context.Context) error {
	return in.k8sDeploy(ctx, false)
}

// K8sUpgrade moves the helm release to the release the installer carries: refused when the
// release runs a later one. The same release again re-applies it with the values given (how a
// release is reconfigured). An input the release adds is asked; every recorded value is kept.
func (in *Installer) K8sUpgrade(ctx context.Context) error {
	return in.k8sDeploy(ctx, true)
}

// selfRecorded are the values under helm.ValuesKey a deploy records about itself, not about what
// the release runs, each by its path: the release's installer image (k8sInstallerKey, and
// k8sInstallerOfKey, the release it names) and the schema an upgrade read (k8sSchemaFrom). What a
// revision ran is compared without them (releaseHistory.ran): a re-apply of the same release whose reads
// answered otherwise is a copy of it.
var selfRecorded = [][]string{{"release", k8sInstallerKey}, {"release", k8sInstallerOfKey}, {k8sSchemaFrom}}

func (in *Installer) k8sDeploy(ctx context.Context, upgrade bool) (err error) {
	var mutated bool
	defer afterChange(&mutated, &err)
	in.givenCA, in.kube = true, true
	o, k, m := &in.O, in.O.K8s, in.R.Manifest
	if err := in.checkTarget(); err != nil {
		return err
	}
	if o.Secrets != nil && upgrade {
		return refuse("leave out --secrets: an upgrade keeps the release's secrets", "--secrets is for a first install (a machine made again): release %s in %s keeps its secrets", k.Release, k.Namespace)
	}
	if m.Artifacts.Chart == nil {
		return refuse("install the release with Docker, or a release published with the kubernetes shape", "%s %s has no chart (published without the kubernetes shape): it is not installed on Kubernetes", m.Name, m.ProjectVersion)
	}
	for _, f := range k.Values {
		if _, err := os.Stat(f); err != nil {
			return fmt.Errorf("--values: %w", err)
		}
	}
	major, err := in.checkHelm(ctx)
	if err != nil {
		return err
	}
	if _, err := k.Kubectl.Run(ctx, Cmd{Args: []string{"version", "--client"}}); err != nil {
		return fmt.Errorf("kubectl is required: %w", err)
	}
	rel, err := in.release(ctx)
	if err != nil {
		return err
	}
	prefix := cmp.Or(k.Registry, in.R.Spec.Registry.Prefix)
	// sysctls: the release gives its pods network settings, as reused or given now.
	var sysctls bool
	// runningPull: the pull Secret the running release names, on an upgrade.
	var runningPull string
	switch {
	case rel != nil && rel.Status == "uninstalled":
		// Neither an install nor an upgrade goes over it: each names what does.
		return in.uninstalledRelease()
	case !upgrade && rel != nil:
		return refuse(in.k8sCtl("upgrade"), "release %s in %s exists (%s, %s): `%s` moves it to %s", k.Release, k.Namespace, rel.Status, rel.AppVersion, in.k8sCtl("upgrade"), m.ProjectVersion)
	case upgrade && rel == nil:
		return in.noRelease()
	case upgrade:
		if err := in.pending(rel); err != nil {
			return err
		}
		cur, err := in.installedRelease(ctx)
		if err != nil {
			return err
		}
		if err := in.k8sNewer(cur); err != nil {
			return err
		}
		prefix = cmp.Or(k.Registry, cur.Registry)
		sysctls = cur.givesSysctls()
		runningPull = cur.pullSecretName()
		// The login first: the release that runs is read with it.
		if err := in.k8sLogins(ctx, prefix, true); err != nil {
			return err
		}
		// The same release applied again shares its baseline and its inputs: nothing to fetch.
		if !in.carries(cur) {
			running, runErr := in.k8sRunning(ctx, cur, prefix)
			if err := in.k8sMoving(ctx, cur); err != nil {
				return err
			}
			switch {
			case runErr != nil:
				in.O.logf("the release %s %s runs could not be read (%v): the inputs it removes are kept", cur.Release.Name, cur.Release.Version, runErr)
			case running.Release == nil:
				in.O.logf("the release %s %s runs could not be read (%s): the inputs it removes are kept", cur.Release.Name, cur.Release.Version, running.foreign())
			default:
				in.dropped = removedBy(running.Release, in.R)
			}
			if from, to, ok := in.k8sBaselines(running, runErr, cur); ok && from != to {
				return baselineRefused(in.k8sCtl("reset-db")+" --new-baseline", m, to, fmt.Sprintf("release %s in %s runs %s %s", k.Release, k.Namespace, cur.Release.Name, cur.Release.Version), from,
					fmt.Sprintf("`%s --new-baseline` wipes it and installs %s", in.k8sCtl("reset-db"), m.ProjectVersion))
			}
		}
	}
	// The file first, as Docker's install reads it: a refusal here wastes no answer either.
	if err := in.k8sUseSecrets(); err != nil {
		return err
	}
	// The pull account first, before any input is asked: a refusal here wastes no answer.
	var d deploy
	if !upgrade { // an upgrade took them before it read the release that runs
		if err := in.k8sLogins(ctx, prefix, true); err != nil {
			return err
		}
	}
	user, token, err := in.pullAccount(prefix)
	if err != nil {
		return err
	}
	if k.PullLogin && in.R.Spec.Registry.Pull.Name == "token" && strings.EqualFold(registryHost(prefix), registryHost(in.R.Spec.Registry.Prefix)) {
		c, err := providers.Token(in.R.Spec.Registry.Pull)
		if err != nil {
			return err
		}
		return refuse("leave out --image-pull-login: the run writes the pull account's Secret ("+c.TokenEnv+"), or --registry-login-file FILE's login", "--image-pull-login: the images come from %s, the host of the release's own registry, whose images the cluster pulls with the pull account %s (%s), or with the release's own login --registry-login-file gives: the Docker login there is never copied into the cluster", registryHost(prefix), c.User, c.TokenEnv)
	}
	// A login --registry-login-file gave is the pull Secret's record: a run without it keeps it
	// (pullLoginRule), unless it is asked for another (--image-pull-login, which holds
	// none), the pull account's password is given (TOKEN_ENV) or the images come from another host.
	d.pullLogin = in.k8sLogin != nil // pullAccount gives it: the Secret below is written from it
	keep, line := in.pullLoginRule(prefix, token)
	if line != "" {
		o.logf("%s", line)
	}
	keptLogin := keep == pullKept
	if keptLogin {
		token = "" // the Secret holds it already
	}
	if token == "" && !keptLogin && !upgrade && in.R.Spec.Registry.Pull.Name == "token" && prefix == in.R.Spec.Registry.Prefix {
		c, err := providers.Token(in.R.Spec.Registry.Pull)
		if err != nil {
			return err
		}
		return refuse("set "+c.TokenEnv, "the cluster pulls the images with the pull account %s, whose password this installer does not carry: set %s", c.User, c.TokenEnv)
	}
	if token != "" {
		if d.pull, err = dockerAuths(registryHost(prefix), user, token); err != nil {
			return err
		}
	} else if k.PullLogin {
		// Asked: the cluster pulls from the registry with the login the installer reads it with.
		if d.pull, err = in.mirrorPull(prefix, k.pullSecret()); err != nil {
			return err
		}
	}
	if d.pull != nil {
		if _, err := in.readSecret(ctx, k.pullSecret()); err != nil {
			return err
		}
	}
	// An upgrade writing no pull account names the Secret the release names, once it is seen to
	// exist: never one reused unseen. The Secret keeping a login a run gave for the images' host
	// is named on an install, and on an upgrade of a release naming it or none (a run before
	// dropped it for another host's images): never in place of another Secret the operator's
	// values name, unless that one is gone.
	keptPull := ""
	if keptLogin && (!upgrade || runningPull == "" || runningPull == k.pullSecret()) {
		keptPull = k.pullSecret()
	}
	// A login for another host is never named again for these images (pullDropped).
	dropped := keep == pullDropped && runningPull == k.pullSecret()
	if upgrade && d.pull == nil && runningPull != "" && keptPull == "" && !dropped {
		out, err := in.kubectl(ctx, Cmd{Args: []string{"get", "secret", runningPull, "--ignore-not-found", "--output", "name"}})
		if err != nil {
			return err
		}
		switch {
		case len(bytes.TrimSpace(out)) > 0:
			keptPull = runningPull
		case keptLogin:
			keptPull = k.pullSecret()
			o.logf("the pull Secret %s the release names is gone: the pods name %s", runningPull, keptPull)
		case in.R.Spec.Registry.Pull.Name == "token" && prefix == in.R.Spec.Registry.Prefix:
			c, err := providers.Token(in.R.Spec.Registry.Pull)
			if err != nil {
				return err
			}
			return refuse("set "+c.TokenEnv, "the pull Secret %s the release names is gone: set %s (the pull account %s) to write it again", runningPull, c.TokenEnv, c.User)
		default:
			o.logf("the pull Secret %s the release names is gone: the pods pull from %s with none", runningPull, prefix)
		}
	}
	if !upgrade {
		// Reading a namespace takes a cluster-wide grant an operator limited to it may not have:
		// one that cannot be read is taken to exist, and the Secrets' apply says when it does not.
		ns, err := in.kubectl(ctx, Cmd{Args: []string{"get", "namespace", k.Namespace, "--ignore-not-found", "--output", "name"}})
		if err != nil {
			o.logf("namespace %s could not be read (%v): taken to exist, it is not created", k.Namespace, err)
		}
		d.namespace = err == nil && len(bytes.TrimSpace(ns)) == 0
	}
	if err := in.k8sSecrets(ctx, &d, upgrade); err != nil {
		return err
	}
	restoredOuts, err := in.k8sRestoredOutputs(ctx)
	if err != nil {
		return err
	}
	// A value the release no longer declares as an input leaves its Secret: the server-side apply
	// removes a key the installer no longer gives.
	for _, k := range in.dropped.inputs {
		if _, ok := d.env[k]; ok {
			delete(d.env, k)
			o.logf("input %s is not in %s %s: dropped", k, m.Name, m.ProjectVersion)
		}
	}
	if upgrade {
		d.restart = in.k8sRestartList(d.changed)
	}
	vals := map[string]any{"registry": prefix, "secret": k.envSecret()}
	// Given on every deploy: a value reused could name a Secret deleted since.
	vals["pullSecret"] = keptPull
	if d.pull != nil {
		vals["pullSecret"] = k.pullSecret()
	}
	// Given on every deploy, an upgrade's too: a value reused could name a Secret deleted since.
	vals["files"] = ""
	if d.files != nil {
		vals["files"] = k.filesSecret()
	}
	vals["secretFiles"] = ""
	if d.secretFiles() != nil {
		vals["secretFiles"] = k.secretFilesSecret()
	}
	vals["asFile"] = append([]string{}, d.asFile...)
	// Given on every deploy of a release whose inputs choose images, both keys of each: a reused
	// value would keep the choice replaced.
	chosen, err := in.k8sChosenOrRefuse(d.env)
	if err != nil {
		return err
	}
	if len(chosen) > 0 {
		vals["services"] = k8sChosen(chosen)
	}
	if u := k.UnsafeSysctls; u != nil {
		sysctls = *u
	}
	switch u := k.UnsafeSysctls; {
	case u != nil && *u:
		vals["sysctls"] = podSysctls()
	case u != nil || !upgrade:
		vals["sysctls"] = []any{}
		// An upgrade without --unsafe-sysctls keeps the release's list as given (reused values),
		// an operator's own included.
	}
	// The release's settings: given now, refused at once where Pod Security refuses them; kept
	// by an upgrade (pods that run with them today: the cluster may exempt the namespace), said.
	if sysctls {
		if err := in.podSecurityAdmitsSysctls(ctx); err != nil {
			if k.UnsafeSysctls != nil {
				return err
			}
			o.logf("warning: %v", err)
		}
	}
	// Given on every deploy, so a reused value never names the installer of the release replaced;
	// merged into the chart's stowage.release, and taken back by `helm rollback` (selfRecorded).
	// Read once: the values record it, and the provision hook runs in it.
	ctlRef, ctlErr := in.readInstallerImage(ctx, prefix)
	vals["release"] = map[string]any{k8sInstallerKey: recordedImage(ctlRef, ctlErr), k8sInstallerOfKey: installerOf(m.ProjectVersion, m.Revision)}
	if d.values, err = yaml.Marshal(map[string]any{helm.ValuesKey: vals}); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "stowage-chart-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	chart := filepath.Join(dir, "chart.tgz")
	if err := in.fetchChart(ctx, prefix, chart); err != nil {
		return err
	}
	valuesFile := filepath.Join(dir, "stowage-values.yaml")
	if err := os.WriteFile(valuesFile, d.values, 0o600); err != nil {
		return err
	}
	// The hook runs from the release's installer image: one the registry does not hold refuses
	// the run before anything changes.
	plan, err := in.k8sHookPlanWith(ctx, prefix, func() (string, error) { return in.hookImage(ctx, prefix, ctlRef, ctlErr, hookUse) })
	if err != nil {
		return err
	}
	in.unrecorded(ctlErr) // the deploy goes on: a failed read is said
	// A release awaiting its data (restoreAwaitedLabel, written below or by an earlier run) is
	// not judged by its readiness, which that data may hold: helm neither waits nor rolls back.
	awaited := restoredOuts != nil
	if !awaited {
		if awaited, err = in.k8sAwaitsData(ctx); err != nil {
			return err
		}
	}
	// Every install that waits has its Secret: without one, the wait is an attempt's that stopped.
	leftWait := awaited && restoredOuts == nil && !upgrade && len(in.recorded) == 0
	if leftWait {
		awaited = false
	}
	args := helmDeploy(major, k, chart, valuesFile, !awaited)
	if upgrade {
		// helm keeps the values given before, over the new chart's own: the operator's and the
		// installer's, never the release's images, which the chart's values carry.
		args = append(args, "--reset-then-reuse-values")
	}
	for _, f := range k.Values {
		args = append(args, "--values", f)
	}
	if o.DryRun {
		if restoredOuts != nil && !givesValue(restoredOuts) {
			o.logf("--secrets: a run marks the release as awaiting its data (label %s on the Secret %s)", restoreAwaitedLabel, k.provisionName())
		} else if restoredOuts != nil {
			o.logf("--secrets: a run writes the provision hook's values %s into the Secret %s, and the hook waits for the backup they belong to", strings.Join(sortedKeys(in.restored.Provision), ", "), k.provisionName())
		}
		c := m.Artifacts.Chart
		return in.printDeploy(d, args, map[string]string{chart: "oci://" + prefix + "/" + c.Repository + "@" + c.Digest, valuesFile: "<the values above>"}, plan)
	}
	mutated = true // the Secrets, then helm
	if leftWait {
		if err := in.k8sForgetWait(ctx); err != nil {
			return err
		}
	}
	// First: the release's Secret, once there, refuses --secrets, so no run records it without the wait.
	if err := in.k8sWriteRestoredOutputs(ctx, restoredOuts, d.namespace); err != nil {
		return err
	}
	if err := in.applySecrets(ctx, d); err != nil {
		return err
	}
	// The schema before helm migrates, which a rollback past this upgrade is checked against; empty
	// when it is not read, so the value an earlier upgrade recorded is never reused for this one.
	if upgrade && in.k8sSchemaOn() {
		vals[k8sSchemaFrom] = in.k8sRecordSchema(ctx, prefix)
		if d.values, err = yaml.Marshal(map[string]any{helm.ValuesKey: vals}); err != nil {
			return err
		}
		if err := os.WriteFile(valuesFile, d.values, 0o600); err != nil {
			return err
		}
	}
	o.logf("helm: %s %s %s (chart %s) in %s", map[bool]string{false: "installing", true: "upgrading to"}[upgrade], m.Name, m.ProjectVersion, m.Artifacts.Chart.Version, k.Namespace)
	if awaited {
		o.logf("helm: not waiting for the release to be ready: it awaits its data (label %s on the Secret %s), so a release that is not ready is neither failed nor rolled back; `%s` once the backup is loaded runs the provision hook, if any, and ends the wait", restoreAwaitedLabel, k.provisionName(), in.k8sCtl("provision"))
	}
	if err := in.helmWaited(ctx, "helm: waiting for "+k.Release, args); err != nil {
		if sysctls {
			err = fmt.Errorf("%w\na node whose kubelet does not allow the pods' sysctls refuses them (SysctlForbidden), as does a namespace whose Pod Security level is not privileged: `%s` prints the kubelet's setting", err, in.k8sCtl("tune"))
		}
		if awaited { // no --atomic: helm leaves what it applied, which an upgrade moves on
			msg := fmt.Sprintf("%v\nhelm left the release as it applied it (it awaits its data, so nothing is rolled back): `%s` shows it", err, in.k8sCtl("status"))
			// The command that runs again is named only from a release status it takes.
			switch rel, rerr := in.release(ctx); {
			case rerr != nil:
			case rel == nil:
				msg += fmt.Sprintf(", and `%s` runs again", in.k8sInstallCmd()) // helm recorded no release
			case rel.Status == "deployed" || rel.Status == "failed":
				msg += fmt.Sprintf(", and `%s` runs again", in.k8sRunCmd("upgrade"))
			}
			return errors.New(msg)
		}
		if upgrade {
			return fmt.Errorf("%w\nhelm rolled the release back to what it ran: `%s` shows it", err, in.k8sCtl("status"))
		}
		return fmt.Errorf("%w\nhelm removed the release; its Secret %s is kept, and a new `%s` reuses its values", err, k.envSecret(), in.k8sInstallCmd())
	}
	fmt.Fprintf(o.Out, "release %s in %s runs %s %s (revision %d)\n", k.Release, k.Namespace, m.Name, m.ProjectVersion, m.Revision)
	if upgrade {
		if err := in.k8sRestartReaders(ctx, d.restart, !awaited); err != nil {
			in.k8sFinished(ctx, d.env, prefix)
			msg := fmt.Sprintf("%v\nthe release runs, and its Secrets hold the new values of %s", err, strings.Join(d.restart, ", "))
			if plan != nil {
				msg += fmt.Sprintf(", then `%s` runs the provision hook, which has not run", in.k8sCtl("provision"))
			}
			return errors.New(msg)
		}
	}
	// The release runs: its endpoint and tips are printed whatever the hook does.
	err = in.k8sProvisioned(ctx, plan, awaited)
	in.k8sFinished(ctx, d.env, prefix)
	return err
}

// k8sFinished prints what a Kubernetes install or upgrade ends with: the project's endpoint
// inside the cluster, when it declares one, and a tip per extension whose input the release
// records empty.
func (in *Installer) k8sFinished(ctx context.Context, env map[string]string, prefix string) {
	if url := in.k8sEndpoint(); url != "" {
		fmt.Fprintf(in.O.Out, "endpoint  %s (the URL a project using %s as an extension is given)\n", url, in.R.Spec.Name)
	}
	in.extensionTips(ctx, onK8s, prefix, func(key string) (string, bool) {
		if i, ok := in.R.Spec.Input(key); !ok || !i.OnKubernetes() {
			return "", false
		}
		return env[key], true
	})
	in.kitTips(onK8s)
	in.loginTips(onK8s)
}

// helmDeploy is the helm command that installs or upgrades the release with chart; with wait, it
// waits for it and rolls it back when it is not ready: `--atomic` on helm 3, `--rollback-on-failure`
// on 4. Without, helm applies the chart and returns.
func helmDeploy(major int, k K8sOptions, chart, values string, wait bool) []string {
	args := []string{"upgrade", "--install", k.Release, chart, "--timeout", k.Timeout.String(), "--values", values}
	if !wait {
		return args
	}
	args = slices.Insert(args, 4, "--wait")
	if major >= 4 {
		return append(args, "--rollback-on-failure")
	}
	return append(args, "--atomic")
}

// pending refuses a release helm is working on, or left half done.
func (in *Installer) pending(rel *helmRelease) error {
	k := in.O.K8s
	switch {
	case slices.Contains([]string{"deployed", "failed", "superseded", "uninstalled"}, rel.Status):
		return nil
	case !strings.HasPrefix(rel.Status, "pending-"):
		return refuse("repair or uninstall release "+k.Release+" with helm first", "release %s in %s is in helm's %s status: `helm history %s --namespace %s` shows it; repair or uninstall it with helm first", k.Release, k.Namespace, cmp.Or(rel.Status, "empty"), k.Release, k.Namespace)
	}
	end := "helm rollback"
	if rel.Status == "pending-install" {
		end = "helm uninstall" // no earlier revision to go back to; the Secrets are kept
	}
	return refuse(end+" "+k.Release+" --namespace "+k.Namespace, "release %s in %s is %s: another helm operation runs on it, or one stopped before it finished (`%s %s --namespace %s` ends it)", k.Release, k.Namespace, rel.Status, end, k.Release, k.Namespace)
}

// k8sCurrent is the release the namespace runs, as its latest revision's values record it: refused
// when there is none (noRelease) or helm is working on it or left it in another status (pending).
// Each verb acting on the installed release reads it here.
func (in *Installer) k8sCurrent(ctx context.Context) (*deployed, error) {
	return in.k8sLatest(ctx, false)
}

// k8sLatest is k8sCurrent, which, with uninstalledToo, also reads a release uninstalled with its
// history kept (what `k8s rollback` brings back) rather than refuse it.
func (in *Installer) k8sLatest(ctx context.Context, uninstalledToo bool) (*deployed, error) {
	if err := in.k8sLatestStatus(ctx, uninstalledToo); err != nil {
		return nil, err
	}
	return in.installedRelease(ctx)
}

// k8sLatestStatus is k8sLatest's refusals, on the release's status alone.
func (in *Installer) k8sLatestStatus(ctx context.Context, uninstalledToo bool) error {
	rel, err := in.release(ctx)
	if err != nil {
		return err
	}
	if rel == nil {
		return in.noRelease()
	}
	if rel.Status == "uninstalled" && !uninstalledToo {
		return in.uninstalledRelease()
	}
	return in.pending(rel)
}

// k8sNewer refuses a release that comes before the one the helm release runs, by the scheme the
// release records; the same release passes (it is applied again).
func (in *Installer) k8sNewer(cur *deployed) error {
	m := in.R.Manifest
	if m.Scheme.Provider == "command" {
		if cur.Release.Version != m.ProjectVersion {
			in.O.logf("%s orders its versions with its own command, which an install does not run: not checking %s comes after %s", m.Name, m.ProjectVersion, cur.Release.Version)
		}
		return nil
	}
	c, err := compareTo(m, cur.Release.Version)
	if err != nil {
		return err
	}
	if cmp.Or(c, cmp.Compare(cur.Release.Revision, m.Revision)) > 0 {
		return refuse(laterFix("the installer of the release it runs"), "release %s in %s runs %s %s (revision %d), after this installer's %s (revision %d): `%s` goes back one upgrade",
			in.O.K8s.Release, in.O.K8s.Namespace, m.Name, cur.Release.Version, cur.Release.Revision, m.ProjectVersion, m.Revision, in.k8sCtl("rollback"))
	}
	return nil
}

// k8sMoving refuses, on a bootstrap run (Release.Bootstrap: a script fetched as the channel's
// latest, whose release the operator did not choose), an upgrade without --version that is given a
// change to the release that runs (runningChange: its values, given material, pods' settings or
// pull Secret; a value it records, k8sReplacing) while it would also move it to this installer's release. The running release's own
// installer applies the change alone; --version moves it with the change, chosen. The same release
// applied again passes, as does an installer run otherwise (a kept or fetched one, which was
// chosen).
func (in *Installer) k8sMoving(ctx context.Context, cur *deployed) error {
	m, r, k := in.R.Manifest, cur.Release, in.O.K8s
	if !in.R.Bootstrap || in.carries(cur) {
		return nil
	}
	set := map[string]bool{"values": len(k.Values) > 0, "given": in.O.Given != nil, "unsafe-sysctls": k.UnsafeSysctls != nil,
		"registry-login-file": in.O.RegistryLogin != nil, "image-pull-login": k.PullLogin, "image-registry": k.Registry != ""}
	var flags []string
	for _, f := range k8sChanges(&in.O, cur, func(f string) bool { return set[f] }) {
		if f == "given" {
			f += " (or --kit)" // one value, Given, holds what either gave
		}
		flags = append(flags, "--"+f)
	}
	replacing, err := in.k8sReplacing(ctx)
	if err != nil {
		return err
	}
	if flags = append(flags, replacing...); len(flags) == 0 {
		return nil
	}
	given, running := strings.Join(flags, ", "), in.runningInstaller(cur)
	// --version passes every change on to the installer it fetches but the given material, which
	// that installer takes once it runs the release (K8sUpgradeTo's caller refuses the two): the
	// move first, with the flags this run reads the registry with.
	move := "add --version " + m.ProjectVersion
	if in.O.Given != nil {
		var reads []string
		for _, f := range []struct {
			name string
			set  bool
		}{{"--image-registry", k.Registry != ""}, {"--registry-ca", in.O.RegistryCA != ""}, {"--registry-login-file", in.O.RegistryLogin != nil}, {"--image-pull-login", k.PullLogin}} {
			if f.set {
				reads = append(reads, f.name)
			}
		}
		with := ""
		if len(reads) > 0 {
			with = " with this command's " + strings.Join(reads, ", ")
		}
		move = fmt.Sprintf("run `%s --version %s`%s first, then this command again with the installer of the release it then runs (`%s --json` names it by digest)", in.k8sCtl("upgrade"), m.ProjectVersion, with, in.k8sCtl("status"))
	}
	return refuse(fmt.Sprintf("run %s with the same arguments, or %s", running, move),
		"release %s in %s runs %s %s (revision %d), and this installer carries %s (revision %d): an upgrade with %s would move it to %s as well. To change the release that runs, run %s with the same arguments; to move it to %s with the change, %s",
		k.Release, k.Namespace, m.Name, r.Version, r.Revision, m.ProjectVersion, m.Revision, given, m.ProjectVersion, running, m.ProjectVersion, move)
}

// carries reports whether this installer's release is the one cur runs.
func (in *Installer) carries(cur *deployed) bool {
	return cur.Release.Version == in.R.Manifest.ProjectVersion && cur.Release.Revision == in.R.Manifest.Revision
}

// k8sReplacing are the flags that give an input the release that runs declares (k8sRuns), recorded or
// not: --set (--set-file's values with it), --answers. When that release was not read, one its Secret
// records, which an input this release adds is too once a run that failed wrote it. What --given or --kit gave, joined to the answers (useK8sGiven), is
// theirs, and a secret's key is k8sEnv's to refuse. Nil, reading nothing, when neither flag gives any.
func (in *Installer) k8sReplacing(ctx context.Context) ([]string, error) {
	o := &in.O
	if len(o.Set) == 0 && len(o.Answers) == 0 {
		return nil, nil
	}
	declared := func(key string) bool {
		i, ok := in.k8sRuns.Input(key)
		return ok && i.OnKubernetes()
	}
	if in.k8sRuns == nil {
		rec, err := in.k8sRecorded(ctx)
		if err != nil {
			return nil, err
		}
		declared = func(key string) bool { _, ok := rec[key]; return ok }
	}
	var flags []string
	for _, f := range []struct {
		flag string
		of   map[string]string
	}{{"--set (or --set-file)", o.Set}, {"--answers", o.Answers}} {
		for key := range f.of {
			_, given := o.givenInputs()[key]
			secret := slices.ContainsFunc(in.R.Spec.Secrets, func(s spec.Secret) bool { return s.Key == key })
			if declared(key) && !secret && (f.flag != "--answers" || !given) {
				flags = append(flags, f.flag)
				break
			}
		}
	}
	return flags, nil
}

// k8sEnv is the Secret of the release's secrets and inputs: what it holds, with every input it does
// not hold resolved and every secret it does not hold generated. --set, --answers and --given are
// taken over a value an earlier run recorded, which the inputs whose default names it follow, on a first install and on an upgrade alike, but on the
// one across a schema baseline (reset-db --new-baseline), which sets only an input the release adds.
func (in *Installer) k8sEnv(ctx context.Context, upgrade bool) (env map[string]string, secret map[string]bool, changed []string, err error) {
	o := &in.O
	rec, err := in.k8sRecorded(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if rec != nil && in.restored != nil {
		k := o.K8s
		return nil, nil, nil, refuse(fmt.Sprintf("leave out --secrets: the install reuses the Secret %s; or `kubectl delete secret %s %s` first", k.envSecret(), k.envSecret(), k.kubectlWhere()),
			"the Secret %s in %s holds release %s's secrets (an install that stopped, or one uninstalled, kept it), which a first install reuses: --secrets is for one with none", k.envSecret(), k.Namespace, k.Release)
	}
	recorded := NewEnvFile()
	for _, key := range sortedKeys(rec) {
		recorded.Set(key, rec[key])
	}
	all := in.k8sInputs()
	var list, replace []input // those resolved as an install's, and the recorded ones given another value
	given := map[string]string{}
	for _, i := range all {
		_, set := o.Set[i.Key]
		_, ans := o.Answers[i.Key]
		rv, ok := rec[i.Key]
		_, material := o.givenInputs()[i.Key]
		replaced := material || (set || ans) && !(upgrade && o.NewBaseline)
		switch {
		// A value the run keeps must be readable. One an upgrade replaces may not change form, text
		// to file or back, whatever is given: the release a rollback brings back reads it too.
		case ok && wrongForm(i.Input, rv) && (!replaced || in.givenValue(i) == rv || upgrade && isFileValue(rv) != i.File() && rv != ""):
			if !upgrade {
				return nil, nil, nil, fmt.Errorf("%w; or give it a new value with this install", in.unreadable(i.Input))
			}
			return nil, nil, nil, in.unreadable(i.Input)
		case !ok, i.File() && i.Required && rv == "":
			list = append(list, i)
		// A recorded value choosing no image of the release is taken as an input it adds, as on
		// Docker (addedInputs): a reused stowage.services would name the image replaced.
		case upgrade && in.imagePick(i.Key) != nil && in.imagePick(i.Key)(rv) != nil:
			o.logf("note: %s: %s: it is given, asked or defaulted again", i.Key, in.refusedRecord(i, rv))
			list = append(list, i)
		case replaced:
			replace = append(replace, i)
			given[i.Key] = in.givenValue(i)
		}
	}
	if upgrade && o.NewBaseline {
		err = in.onlyAdded(recorded, list)
	} else {
		err = in.knownK8sInputs(all)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	// A recorded value changes as on a Docker re-run: takeGiven, then rederive.
	in.follows = in.k8sDerived(rec)
	next := NewEnvFile()
	for _, key := range recorded.Keys() {
		next.Set(key, rec[key])
	}
	bad := takeGiven(replace, given, in.follows, recorded, next)
	if len(bad) > 0 {
		return nil, nil, nil, refusal("give each a value its input accepts", errors.New(strings.Join(bad, "; ")))
	}
	// What the release adds is resolved over the values this run records.
	in.recorded = map[string]string{}
	for _, key := range next.Keys() {
		in.recorded[key], _ = next.Get(key)
	}
	values, err := in.inputs(ctx, list, false)
	in.recorded = rec
	if err != nil {
		return nil, nil, nil, err
	}
	// An input it adds is no change to one recorded, which an upgrade alone keeps.
	from := NewEnvFile()
	for _, key := range sortedKeys(values) {
		next.Set(key, values[key])
		if _, ok := rec[key]; !ok {
			from.Set(key, values[key])
		}
	}
	for _, key := range recorded.Keys() {
		from.Set(key, rec[key])
	}
	for _, i := range list {
		in.follows[i.Key] = in.derived[i.Key]
	}
	if bad = rederive(all, in.follows, from, next); len(bad) > 0 {
		return nil, nil, nil, refusal("give each a value its input accepts", errors.New(strings.Join(bad, "; ")))
	}
	for _, key := range next.Keys() {
		values[key], _ = next.Get(key)
	}
	secret = map[string]bool{}
	for _, i := range all {
		secret[i.Key] = i.Secret
	}
	for _, s := range in.R.Spec.Secrets {
		secret[s.Key] = true
		if _, ok := values[s.Key]; ok {
			continue
		}
		if v := in.restoredSecret(s.Key); v != "" {
			values[s.Key] = v
			continue
		}
		if values[s.Key], err = generate(o.rand(), s.Gen); err != nil {
			return nil, nil, nil, fmt.Errorf("secret %s: %w", s.Key, err)
		}
	}
	// A rotation under way when the secrets were exported goes on from where it was.
	rotationVars(in.R.Spec.Secrets, func(k string) bool { _, ok := rec[k]; return ok }, func(k, _ string) { values[k] = in.restoredSecret(k); secret[k] = true })
	acceptedVars(in.R.Spec.Secrets, func(k string) string { return values[k] }, func(k, v string) { values[k] = v; secret[k] = true })
	for _, key := range sortedKeys(values) {
		if old, ok := rec[key]; !ok || old != values[key] {
			changed = append(changed, key)
			if ok {
				o.logf("changing %s: %s → %s", key, cmp.Or(in.shownValue(key, old, secret), `""`), cmp.Or(in.shownValue(key, values[key], secret), `""`))
			}
		}
	}
	for _, key := range sortedKeys(rec) {
		if _, ok := values[key]; !ok {
			changed = append(changed, key)
			o.logf("removing %s", key)
		}
	}
	return values, secret, changed, nil
}

// givenValue is the value a run gives i, as in.inputs takes it: --set, the environment (never an
// advanced input's, which would be recorded unseen), then the answers.
func (in *Installer) givenValue(i input) string {
	if v, ok := in.O.Set[i.Key]; ok {
		return v
	}
	if v := in.inputEnv(i.Key); v != "" {
		return v
	}
	return in.O.Answers[i.Key]
}

// knownK8sInputs refuses a --set or answers key that is no input of the release on Kubernetes.
func (in *Installer) knownK8sInputs(list []input) error {
	var keys, unknown []string
	for _, i := range list {
		keys = append(keys, i.Key)
	}
	for _, m := range []map[string]string{in.O.Set, in.O.Answers} {
		for _, key := range sortedKeys(m) {
			if !slices.Contains(keys, key) && !slices.Contains(unknown, key) {
				unknown = append(unknown, key)
			}
		}
	}
	if len(unknown) > 0 {
		hint := ""
		for _, s := range in.R.Spec.Secrets {
			switch {
			case !slices.Contains(unknown, s.Key):
			case rotateWay(s, onK8s) == RotatePasses:
				hint += fmt.Sprintf("; %s is a secret the installer generates, which `%s` changes", s.Key, in.secretsCmd(onK8s, "rotate "+s.Key))
			default:
				hint += fmt.Sprintf("; %s is a secret the installer generates, which nothing changes on Kubernetes", s.Key)
			}
		}
		return refuse("leave out "+strings.Join(unknown, ", "), "no input of this release on Kubernetes is named %s (inputs: %s)%s", strings.Join(unknown, ", "), cmp.Or(strings.Join(keys, ", "), "none"), hint)
	}
	return nil
}

// fetchChart pulls the release's chart by the digest its manifest records into file.
func (in *Installer) fetchChart(ctx context.Context, prefix, file string) error {
	c := in.R.Manifest.Artifacts.Chart
	cl, err := in.registryClient(prefix)
	if err != nil {
		return err
	}
	ref, err := cl.Digest(prefix+"/"+c.Repository, c.Digest)
	if err != nil {
		return err
	}
	in.O.logf("pulling the chart %s %s (%s)", c.Repository, c.Version, registry.Short(c.Digest))
	data, err := cl.GetLayer(ctx, ref, helm.ConfigMediaType, helm.ContentMediaType, maxChart)
	if err != nil {
		return fmt.Errorf("chart: %w", err)
	}
	if data == nil {
		return fmt.Errorf("chart %s is not in the registry (a mirror holds the charts/ repositories too)", ref)
	}
	return os.WriteFile(file, data, 0o600)
}

// applySecrets creates the namespace when it is missing, then applies the Secrets, server-side. The
// list of derived inputs of a d that does not know it is the Secret's own, given back as it is.
func (in *Installer) applySecrets(ctx context.Context, d deploy) error {
	k := in.O.K8s
	var items []any
	if d.namespace {
		items = append(items, k8sObject{APIVersion: "v1", Kind: "Namespace", Metadata: k8sMeta{Name: k.Namespace}})
	}
	data := map[string][]byte{}
	for key, v := range d.env {
		if d.inEnvSecret(key) {
			data[key] = []byte(v)
		}
	}
	env := in.secretObject(k.envSecret(), "Opaque", data)
	if d.derived.known {
		var derived []string
		for _, key := range sortedKeys(d.derived.keys) {
			if _, ok := d.env[key]; ok && d.derived.keys[key] {
				derived = append(derived, key)
			}
		}
		env.Metadata.Annotations = map[string]string{derivedAnnotation: strings.Join(derived, ",")}
	} else {
		_, meta, err := in.readSecretMeta(ctx, k.envSecret())
		if err != nil {
			return err
		}
		if list, ok := meta.Annotations[derivedAnnotation]; ok {
			env.Metadata.Annotations = map[string]string{derivedAnnotation: list}
		}
	}
	items = append(items, env)
	if d.files != nil {
		items = append(items, in.secretObject(k.filesSecret(), "Opaque", d.files))
	}
	if f := d.secretFiles(); f != nil {
		items = append(items, in.secretObject(k.secretFilesSecret(), "Opaque", f))
	}
	if d.pull != nil {
		obj := in.secretObject(k.pullSecret(), "kubernetes.io/dockerconfigjson", map[string][]byte{".dockerconfigjson": d.pull})
		if d.pullLogin {
			obj.Metadata.Labels[pullLoginLabel] = pullLoginByRun
		}
		items = append(items, obj)
	}
	list, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "List", "items": items})
	if err != nil {
		return err
	}
	in.O.logf("kubectl: applying the Secrets %s", strings.Join(secretNames(d, k), ", "))
	_, err = in.kubectl(ctx, Cmd{Args: []string{"apply", "--server-side", "--field-manager", managedBy, "--filename", "-"}, Stdin: bytes.NewReader(list)})
	return err
}

func secretNames(d deploy, k K8sOptions) []string {
	names := []string{k.envSecret()}
	if d.files != nil {
		names = append(names, k.filesSecret())
	}
	if d.secretFiles() != nil {
		names = append(names, k.secretFilesSecret())
	}
	if d.pull != nil {
		names = append(names, k.pullSecret())
	}
	return names
}

// printDeploy prints what a run would apply: the Secrets' changed values (secrets redacted), the
// installer's values and the helm command, its files (which the run removes) named by shown.
func (in *Installer) printDeploy(d deploy, args []string, shown map[string]string, plan *k8sHookPlan) error {
	k, w := in.O.K8s, in.O.Out
	if d.namespace {
		fmt.Fprintf(w, "namespace %s: created\n", k.Namespace)
	}
	fmt.Fprintf(w, "secret %s:\n", k.envSecret())
	for _, key := range d.changed {
		if _, ok := d.env[key]; !ok {
			fmt.Fprintf(w, "  %s removed\n", key)
		} else if d.inEnvSecret(key) {
			fmt.Fprintf(w, "  %s=%s\n", key, in.shownValue(key, d.env[key], d.secret))
		}
	}
	if d.files != nil {
		fmt.Fprintf(w, "secret %s: the file inputs %s\n", k.filesSecret(), cmp.Or(strings.Join(sortedKeys(d.files), ", "), "(none)"))
	}
	if f := d.secretFiles(); f != nil {
		fmt.Fprintf(w, "secret %s: the secrets delivered as files %s (redacted)\n", k.secretFilesSecret(), strings.Join(sortedKeys(f), ", "))
	}
	switch {
	case d.pull != nil && d.pullLogin:
		fmt.Fprintf(w, "secret %s: the login --registry-login-file gave (redacted)\n", k.pullSecret())
	case d.pull != nil:
		fmt.Fprintf(w, "secret %s: the pull account (redacted)\n", k.pullSecret())
	}
	fmt.Fprintf(w, "values:\n%s", indent(string(d.values)))
	a := []string{"helm"}
	for _, s := range args {
		a = append(a, cmp.Or(shown[s], s))
	}
	a = append(a, "--namespace", k.Namespace)
	if k.Context != "" {
		a = append(a, "--kube-context", k.Context)
	}
	fmt.Fprintf(w, "%s\n", strings.Join(a, " "))
	if len(d.restart) > 0 {
		fmt.Fprintf(w, "then a restart of what reads %s\n", strings.Join(d.restart, ", "))
	}
	if plan != nil {
		fmt.Fprintf(w, "then the provision hook, as the Job %s (the installer image %s)\n", k.hookJob(), plan.ctl)
	}
	return nil
}

func indent(s string) string {
	lines := strings.SplitAfter(s, "\n")
	for i, l := range lines {
		if l != "" {
			lines[i] = "  " + l
		}
	}
	return strings.Join(lines, "")
}

// K8sRollback rolls the helm release back to a revision: by default the one before the last
// upgrade (the history's previous).
func (in *Installer) K8sRollback(ctx context.Context) (err error) {
	var mutated bool
	defer afterChange(&mutated, &err)
	o, k := &in.O, in.O.K8s
	if err := in.checkTarget(); err != nil {
		return err
	}
	if k.Revision < 0 {
		return refuse("--revision N, N from 1 (`helm history` lists them)", "--revision %d: a helm revision is 1 or more (`helm history %s --namespace %s` lists them)", k.Revision, k.Release, k.Namespace)
	}
	if _, err := in.checkHelm(ctx); err != nil {
		return err
	}
	// An uninstall that kept the history is what a rollback brings back.
	if err := in.k8sLatestStatus(ctx, true); err != nil {
		return err
	}
	// The history and each revision's values are read once: what the release runs (its latest
	// revision), the revision to go back to, and the schema check share them.
	h, err := in.helmHistory(ctx)
	if err != nil {
		return err
	}
	cur, err := h.deployed(ctx)
	if err != nil {
		return err
	}
	to := k.Revision
	if to == 0 {
		if to, err = h.previous(ctx); err != nil {
			return err
		}
	}
	// The database is checked before helm is called, as Docker's and the VM's rollbacks check it.
	if err := in.k8sRollbackCheck(ctx, cur, to, h); err != nil {
		return err
	}
	args := []string{"rollback", k.Release, strconv.Itoa(to), "--wait", "--timeout", k.Timeout.String()}
	// A release awaiting its data is not judged by its readiness (as a deploy's).
	awaited, err := in.k8sAwaitsData(ctx)
	if err != nil {
		return err
	}
	if awaited {
		args = slices.Delete(args, 3, 4)
		o.logf("helm: not waiting for the release to be ready: it awaits its data (label %s on the Secret %s)", restoreAwaitedLabel, k.provisionName())
	}
	if o.DryRun {
		args = append(args, "--dry-run")
	}
	mutated = !o.DryRun // helm rolls the release back
	o.logf("helm: rolling %s in %s back to revision %d", k.Release, k.Namespace, to)
	if err := in.helmWaited(ctx, "helm: rolling "+k.Release+" back", args); err != nil {
		return err
	}
	if o.DryRun {
		return nil
	}
	if cur, err = in.installedRelease(ctx); err != nil {
		return err
	}
	fmt.Fprintf(o.Out, "release %s in %s runs %s %s (revision %d)\n", k.Release, k.Namespace, cur.Release.Name, cur.Release.Version, cur.Release.Revision)
	return nil
}

// noRelease is the refusal of a verb that needs the release when the namespace holds none, as
// Docker's refuses a directory that holds no install: nothing changed, and the install is what
// to run, named in the message too, as a verb without --json prints no fix.
func (in *Installer) noRelease() error { return in.noReleaseTo("") }

// uninstalledRelease refuses, as noRelease does (nothing runs), a verb on a release uninstalled
// with its history kept — an install and an upgrade alike —, naming what works: the rollback that
// brings it back, or, to start over, dropping its history with helm, then the install.
func (in *Installer) uninstalledRelease() error {
	k, cmd := in.O.K8s, in.k8sInstallCmd()
	drop := "helm uninstall " + k.Release + " --namespace " + k.Namespace
	if k.Context != "" {
		drop += " --kube-context " + shellQuote(k.Context)
	}
	return absent("bring it back first: `"+in.k8sCtl("rollback")+"`; or, to start over, `"+drop+"` (its history dropped), then `"+cmd+"`",
		"release %s in %s is uninstalled, its history kept: nothing runs; `%s` brings it back; to install %s afresh, `%s` drops its history, then `%s`",
		k.Release, k.Namespace, in.k8sCtl("rollback"), in.R.Manifest.ProjectVersion, drop, cmd)
}

// noReleaseTo is noRelease for an upgrade asked for version to (empty: none): it says what this
// installer installs, which may be another release than the one asked.
func (in *Installer) noReleaseTo(to string) error {
	k, cmd := in.O.K8s, in.k8sInstallCmd()
	asked := ""
	if to != "" {
		asked = " to upgrade to " + to
	}
	return absent("install first: `"+cmd+"`"+in.k8sInputsNote(), "no release %s in %s%s: `%s` installs %s", k.Release, k.Namespace, asked, cmd, in.R.Manifest.ProjectVersion)
}

// k8sInstallCmd is the k8s install an operator runs instead of this run: the release's flags and
// what this run was given that the install takes — the mirror (--image-registry), its CA
// (--registry-ca), --image-pull-login, the values files (--values), --unsafe-sysctls and
// --no-provision. Never --dry-run (the install named is the one to run) nor --timeout (each
// verb's own default).
func (in *Installer) k8sInstallCmd() string { return in.k8sRunCmd("install") }

// k8sRunCmd is k8sInstallCmd's command line for verb, `install` or `upgrade`, which take the same flags.
func (in *Installer) k8sRunCmd(verb string) string {
	k := in.O.K8s
	cmd := in.k8sCtl(verb)
	if k.Registry != "" {
		cmd += " --image-registry " + shellQuote(k.Registry)
	}
	if ca := in.O.RegistryCA; ca != "" {
		cmd += " --registry-ca " + shellQuote(ca)
	}
	if k.PullLogin {
		cmd += " --image-pull-login"
	}
	for _, v := range k.Values {
		cmd += " --values " + shellQuote(v)
	}
	if u := k.UnsafeSysctls; u != nil {
		cmd += " --unsafe-sysctls=" + strconv.FormatBool(*u)
	}
	if in.O.NoProvision {
		cmd += " --no-provision"
	}
	return cmd
}

// k8sInputsNote names, for an install hint, the inputs this run was given, which the install
// takes the same way (never their values, a secret's included); empty when none was given.
func (in *Installer) k8sInputsNote() string {
	if len(in.O.Set) == 0 && len(in.O.Answers) == 0 && in.O.Given == nil {
		return ""
	}
	return ", given the inputs this run was given (its --set, --set-file, --answers, --given or --kit)"
}

// k8sStatusRelease is the release both forms of `k8s status` report on, as helm lists it; a
// refusal when there is none (noRelease).
func (in *Installer) k8sStatusRelease(ctx context.Context) (*helmRelease, error) {
	if err := in.checkTarget(); err != nil {
		return nil, err
	}
	rel, err := in.release(ctx)
	if err != nil {
		return nil, err
	}
	if rel == nil {
		return nil, in.noRelease()
	}
	return rel, nil
}

// K8sStatus prints what the helm release runs (its name, version, revision and channel) and its
// registry, the project's endpoint when its spec names one, a line per Secret a handoff's run left,
// then helm's own status.
func (in *Installer) K8sStatus(ctx context.Context) error {
	o, k := &in.O, in.O.K8s
	st, cur, err := in.k8sReleaseStatus(ctx, false)
	if err != nil {
		return err
	}
	pr := ui.New(o.Out, false)
	if st.Installed == nil {
		fmt.Fprintf(o.Out, "release %s in %s is uninstalled, its history kept (revision %d)", k.Release, k.Namespace, st.Helm.Revision)
		if p := st.Previous; p != nil {
			fmt.Fprintf(o.Out, ": `%s` brings back %s %s (revision %d)", in.k8sCtl("rollback"), st.Name, p.Version, p.Revision)
		}
		fmt.Fprintln(o.Out)
	} else {
		r := cur.Release
		fmt.Fprintln(o.Out, pr.Heading(fmt.Sprintf("%s %s (revision %d, %s)", r.Name, r.Version, r.Revision, r.Channel)))
		pr.Field(9, "registry", cur.Registry)
		if url := in.k8sEndpoint(); url != "" {
			pr.Field(9, "endpoint", url)
		}
	}
	left, err := in.k8sKitLeftovers(ctx)
	if err != nil {
		o.logf("the handoffs' leftovers could not be read: %v", err)
	}
	for _, name := range left {
		pr.Field(9, "leftover", fmt.Sprintf("the Secret %s holds what a handoff's run gave, a run under way or one interrupted: once none runs, `kubectl delete job/%s secret/%s --ignore-not-found %s` deletes it", name, name, name, k.kubectlWhere()))
	}
	_, err = in.helm(ctx, Cmd{Args: []string{"status", k.Release}, Stdout: o.Out})
	return err
}

// K8sUpgradeTo moves the helm release to version v, on the channel its release came from: it
// fetches that release's installer from the registry the release was installed from (or the
// --image-registry mirror), checks it carries v, and runs its `k8s upgrade` with args. Among v's
// revisions the latest one not yanked is taken.
func (in *Installer) K8sUpgradeTo(ctx context.Context, v string, args []string) error {
	in.givenCA = true
	k := in.O.K8s
	if err := in.checkTarget(); err != nil {
		return err
	}
	if _, err := in.checkHelm(ctx); err != nil {
		return err
	}
	rel, err := in.release(ctx)
	if err != nil {
		return err
	}
	if rel == nil {
		return in.noReleaseTo(v)
	}
	if rel.Status == "uninstalled" {
		return in.uninstalledRelease()
	}
	if err := in.pending(rel); err != nil {
		return err
	}
	cur, err := in.installedRelease(ctx)
	if err != nil {
		return err
	}
	prefix := cmp.Or(k.Registry, cur.Registry)
	// The release and the installer are read with the login --registry-login-file gives, else the
	// one the pull Secret holds; the installer it runs writes the pull Secret, and reads it again.
	if err := in.k8sLogins(ctx, prefix, false); err != nil {
		return err
	}
	c, err := in.registryClient(prefix)
	if err != nil {
		return err
	}
	name, r := cur.Release.Name, cur.Release
	trust, err := in.k8sTrust(cur)
	if err != nil {
		return err
	}
	m, err := findRelease(ctx, c, prefix, name, r.Channel, v, trust, in.O.logf)
	if err != nil {
		return in.k8sUnsigned(ctx, c, prefix, cur, r.Channel, v, trust, err)
	}
	if err := in.unorderedTo(m, r.Version, "k8s upgrade", ""); err != nil {
		return err
	}
	order, err := compareTo(m, r.Version)
	if err != nil {
		return err
	}
	switch {
	case order > 0 || (order == 0 && r.Revision > m.Revision):
		return refuse(laterFix("the installer of the release it runs"), "release %s in %s runs %s %s (revision %d), after %s %s (revision %d): `%s` goes back one upgrade", k.Release, k.Namespace, name, r.Version, r.Revision, name, m.ProjectVersion, m.Revision, in.k8sCtl("rollback"))
	case order == 0 && r.Revision == m.Revision:
		in.nothing = true
		fmt.Fprintf(in.O.Out, "release %s in %s already runs %s %s (revision %d)\n", k.Release, k.Namespace, name, r.Version, r.Revision)
		if len(in.O.Set) > 0 || len(in.O.Answers) > 0 {
			fmt.Fprintf(in.O.Out, "the inputs given are not applied: without --version, the installer of %s %s (revision %d) applies them (`%s` with the same --set, --set-file and --answers)\n", name, r.Version, r.Revision, in.k8sCtl("upgrade"))
		}
		if u := k.UnsafeSysctls; u != nil && *u != cur.givesSysctls() {
			fmt.Fprintf(in.O.Out, "--unsafe-sysctls is not applied: `%s --unsafe-sysctls=%t`, without --version, by the installer of %s %s (revision %d), applies it\n", in.k8sCtl("upgrade"), *u, name, r.Version, r.Revision)
		}
		if k.PullLogin {
			fmt.Fprintf(in.O.Out, "--image-pull-login is not applied: an upgrade to the release that runs changes nothing\n")
		}
		if in.k8sLogin != nil {
			fmt.Fprintf(in.O.Out, "--registry-login-file is not applied: an upgrade to the release that runs changes nothing (`%s` without --version writes the pull Secret from it)\n", in.k8sCtl("upgrade"))
		}
		return nil
	}
	in.O.logf("fetching the installer of %s %s (revision %d, %s)", name, m.ProjectVersion, m.Revision, m.Tag)
	exe, _, err := in.fetchInstaller(ctx, c, prefix, m)
	if err != nil {
		return err
	}
	args = append([]string{"k8s", "upgrade"}, args...)
	if in.k8sLogin != nil {
		// The child reads the login from a pipe it inherits, never from a file on disk: its
		// standard input stays its own (its terminal, a flag's -).
		file, done, err := in.childLogin()
		if err != nil {
			return err
		}
		defer done()
		args = append(args, "--registry-login-file="+file)
	}
	if err := in.runChild(ctx, exe, args); err != nil {
		in.O.logf("the fetched installer is kept: %s", exe)
		if in.k8sLogin != nil {
			in.O.logf("note: if it refused --registry-login-file as an unknown flag, it was made before it, and takes no login of its own: run `%s --version %s` without it, with the pull account's password (the release's own registry) or a Docker login to the mirror", in.k8sCtl("upgrade"), m.ProjectVersion)
		}
		if k.UnsafeSysctls != nil {
			in.O.logf("note: if it refused --unsafe-sysctls as an unknown flag, it was made before it: run `%s --version %s` without it; its release gives the pods no such settings", in.k8sCtl("upgrade"), m.ProjectVersion)
		}
		if k.PullLogin {
			in.O.logf("note: if it refused --image-pull-login as an unknown flag, it was made before it, and writes no pull Secret from a login: run `%s --version %s` without it, and give the chart your own pull Secret through --values", in.k8sCtl("upgrade"), m.ProjectVersion)
		}
		return err
	}
	if err := os.RemoveAll(filepath.Dir(exe)); err != nil {
		in.O.logf("the fetched installer could not be removed: %v", err)
	}
	return nil
}

// childLogin hands the login --registry-login-file gave (k8sLogin) to the installer `k8s upgrade
// --version` runs: the read end of a pipe holding it, the child's first descriptor past standard
// error (O.childFiles, childFD), whose path it returns for the child's --registry-login-file.
// The child's readFlagFile marks that descriptor close-on-exec before it reads it, whether the
// read succeeds or not, so none of the processes the child starts inherits it. No copy reaches the disk, so none outlives a killed run. done
// closes the parent's ends once the child ended.
func (in *Installer) childLogin() (path string, done func(), err error) {
	raw, err := in.k8sLogin.marshal()
	if err != nil {
		return "", nil, err
	}
	r, w, err := os.Pipe()
	if err != nil {
		return "", nil, fmt.Errorf("--registry-login-file: %w", err)
	}
	// Written beside the child: a login past the pipe's buffer waits for its read.
	go func() {
		_, _ = w.Write(raw)
		_ = w.Close()
	}()
	in.O.childFiles = []*os.File{r}
	return childFD(0), func() {
		in.O.childFiles = nil
		_ = r.Close()
	}, nil
}

// k8sBaselines are the schema baselines of the release the helm release runs (from) and of this
// installer's (to), running being that release (k8sRunning). ok is false when either has no
// database or a baseline cannot be told (said in the log): the check then does not refuse, as on
// Docker.
func (in *Installer) k8sBaselines(running *keptRelease, runErr error, cur *deployed) (int, int, bool) {
	if !in.R.Spec.HasDatabase() {
		return 0, 0, false
	}
	if runErr != nil {
		in.O.logf("the schema baseline of %s %s is not known (%v): not checked", cur.Release.Name, cur.Release.Version, runErr)
		return 0, 0, false
	}
	return baselines(&in.O, running, in)
}

// k8sRunning is the release the helm release runs, as its installer carries it: a release's spec
// travels in its installer, which is fetched by the tag the release was installed from, from
// prefix, signature-checked against this installer's keys, and read — its Release nil when this
// Stowage refuses its spec, whose schema baseline it still tells. Once read, its spec is in.k8sRuns.
func (in *Installer) k8sRunning(ctx context.Context, cur *deployed, prefix string) (*keptRelease, error) {
	r := cur.Release
	unknown := func(err error) (*keptRelease, error) { return nil, err }
	if r.Tag == "" {
		return unknown(errors.New("the release records no tag"))
	}
	c, err := in.registryClient(prefix)
	if err != nil {
		return unknown(err)
	}
	repo, err := c.Repo(prefix + "/" + r.Name + "-release")
	if err != nil {
		return unknown(err)
	}
	m, h, err := readRelease(ctx, c, repo.String(), r.Tag)
	if err == nil && m == nil {
		err = fmt.Errorf("%s holds no release manifest", r.Tag)
	}
	if err != nil {
		return unknown(err)
	}
	trust, err := trusted("this installer", in.R.Keys)
	if err == nil {
		err = checkSigned(ctx, c, repo, h, m, trust)
	}
	if err != nil {
		return unknown(err)
	}
	// Fetched to the system's temporary directory: an operator's current one may be read-only.
	probe := &Installer{R: in.R, O: in.O}
	probe.O.Dir = os.TempDir()
	exe, files, err := probe.fetchInstaller(ctx, c, prefix, m)
	if err != nil {
		return unknown(err)
	}
	defer func() {
		if err := os.RemoveAll(filepath.Dir(exe)); err != nil {
			in.O.logf("the fetched installer could not be removed: %v", err)
		}
	}()
	// Read as this Stowage reads it: a release it cannot read is not known, whatever the reason
	// (nothing here runs a fetched installer).
	kept, err := keptOf(files)
	if err == nil && kept.Release != nil {
		in.k8sRuns = kept.Release.Spec
	}
	return kept, err
}

// PodSecurityEnforce is the namespace label naming the Pod Security level its pods must meet.
const PodSecurityEnforce = "pod-security.kubernetes.io/enforce"

// podSecurityAdmitsSysctls refuses --unsafe-sysctls, before anything changes, in a namespace whose
// label enforces a Pod Security level below privileged, which refuses every pod given them (helm
// would wait them out). A namespace that cannot be read, has no such label or does not exist
// yet is let through: the cluster's own default level is not readable from it.
func (in *Installer) podSecurityAdmitsSysctls(ctx context.Context) error {
	k := in.O.K8s
	out, err := in.kubectl(ctx, Cmd{Args: []string{"get", "namespace", k.Namespace, "--ignore-not-found", "--output", "jsonpath={.metadata.labels." + strings.ReplaceAll(PodSecurityEnforce, ".", `\.`) + "}"}})
	if err != nil {
		in.O.logf("namespace %s could not be read (%v): its Pod Security level is not checked", k.Namespace, err)
		return nil
	}
	switch level := strings.TrimSpace(string(out)); level {
	case "", "privileged":
		return nil
	default:
		return refuse(fmt.Sprintf("kubectl label namespace %s %s=privileged --overwrite, or --unsafe-sysctls=false", k.Namespace, PodSecurityEnforce), "--unsafe-sysctls: namespace %s enforces the Pod Security level %s, which refuses pods given those settings: label it privileged (`kubectl label namespace %s %s=privileged --overwrite`), or give the pods none (--unsafe-sysctls=false)", k.Namespace, level, k.Namespace, PodSecurityEnforce)
	}
}

// registryHost is the host of a registry prefix (host[:port]/path), as written: the key a pull
// Secret's auths names it by, which the kubelet matches against the images' references.
func registryHost(prefix string) string {
	host, _, _ := strings.Cut(prefix, "/")
	return host
}
