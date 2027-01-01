package install

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"filippo.io/age"
	"filippo.io/age/armor"
	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/providers"
)

// SecretsFile is an install's secrets as `secrets export` writes them, encrypted to the operator's
// age keys, and as `install --secrets` and `vm create --secrets` take them back, decrypted: a
// machine lost makes its install again with them (a disaster recovery). Secrets holds what the
// install generated (a rotated secret's next and previous values included) and the secret inputs
// it was given; Provision what the provision hook returned; FrontCA the front's local CA, for an
// install in the internal mode whose front made one; Given the rest of what it was given, which no
// kit gives a machine made again: its other inputs, and the front's byo certificate, key and CA
// and its client CA, as --given reads them; Front the front's TLS mode and ACME directory it
// recorded. Export marks a file `secrets export` wrote:
// only such a file makes an install made again (made_again, its data awaited); a file without it
// is secrets a deployment seeds into a new install, which takes no provision values.
type SecretsFile struct {
	Project   string            `yaml:"project"`
	Export    bool              `yaml:"export,omitempty"`
	Secrets   map[string]string `yaml:"secrets"`
	Provision map[string]string `yaml:"provision,omitempty"`
	FrontCA   *FrontCA          `yaml:"front_ca,omitempty"`
	Given     *Given            `yaml:"given,omitempty"`
	Front     *ExportFront      `yaml:"front,omitempty"`
}

// ExportFront is what a Docker or VM install recorded of how its front serves, which `secrets
// export` carries so a machine made again serves as the old one did: its TLS mode, and in the acme
// and dns-cloudflare modes the ACME directory given instead of Let's Encrypt's and its root, PEM.
// Not part of Given, a kit's format: no issuer chooses the target's mode.
type ExportFront struct {
	TLSMode    string `yaml:"tls_mode"`
	ACMECA     string `yaml:"acme_ca,omitempty"`
	ACMECARoot string `yaml:"acme_ca_root,omitempty"`
}

// newExport is the SecretsFile `secrets export` starts from, on every shape: marked an export.
func newExport(project string) *SecretsFile {
	return &SecretsFile{Project: project, Export: true, Secrets: map[string]string{}}
}

// maxSecretsFile bounds a secrets file read.
const maxSecretsFile = 1 << 20

// secretKey reports whether the install records k as a secret: one it generates, a rotated
// secret's next or previous value, a secret input, or the Cloudflare token.
func (in *Installer) secretKey(k string) bool {
	for _, s := range in.secrets() {
		if k == s.Key || s.Rotation && (k == NextVar(s.Key) || k == PreviousVar(s.Key) || k == AcceptedVar(s.Key)) {
			return true
		}
	}
	for _, i := range in.R.Spec.Inputs {
		if i.Key == k && i.Secret && (!in.kube || i.OnKubernetes()) {
			return true
		}
	}
	// The Cloudflare token is the Docker front's: a Kubernetes release's ingress takes none.
	return k == CloudflareTokenVar && !in.kube
}

// exportSecrets is the install's SecretsFile: its recorded secrets that are not empty, the
// provision hook's record, the front's local CA, and what it was given (exportGiven).
func (in *Installer) exportSecrets(ctx context.Context, env *EnvFile) (*SecretsFile, error) {
	f := newExport(in.R.Spec.Name)
	for _, k := range env.Keys() {
		if v, _ := env.Get(k); v != "" && in.secretKey(k) {
			f.Secrets[k] = v
		}
	}
	f.Given = in.exportGiven(env)
	f.Front = in.exportFront(env)
	p, err := ReadEnvFile(in.path(ProvisionEnv))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		for _, k := range p.Keys() {
			if f.Provision == nil {
				f.Provision = map[string]string{}
			}
			f.Provision[k], _ = p.Get(k)
		}
	}
	// The secrets go out whatever the front's state: a recovery needs them most. But not when a
	// lifecycle run cut the read: the same export, run again, carries the CA, and one without it
	// would take the place of a whole one.
	f.FrontCA, err = in.frontCA(ctx, env)
	if errors.Is(err, errReaderKilled) || errors.Is(err, errReaderCut) {
		return nil, fmt.Errorf("nothing exported: %w", err)
	}
	if err != nil {
		in.O.logf("warning: %v: the export carries no front CA, and a machine made again from it issues from a new root", err)
	}
	return f, nil
}

// exportGiven is what the Docker or VM install recorded in env was given beyond its secrets, as
// --given reads it; nil when nothing. Its inputs (exportedInputs); in the byo mode the certificate, its
// key and CA the front serves; in any mode the client CA. A file that cannot be read is a warning,
// the export going out without it, as the secrets go out whatever the front's state.
func (in *Installer) exportGiven(env *EnvFile) *Given {
	g := &Given{Project: in.R.Spec.Name, Inputs: in.exportedInputs(env.Get, derivedInputs(env))}
	var t GivenTLS
	read := func(name string, to *string) {
		raw, err := os.ReadFile(in.path(name))
		switch {
		case errors.Is(err, os.ErrNotExist):
		case err != nil:
			in.O.logf("warning: %v: the export carries no %s", err, name)
		default:
			*to = string(raw)
		}
	}
	if mode, _ := env.Get("STOWAGE_TLS_MODE"); mode == "byo" {
		for _, f := range []struct {
			name string
			to   *string
		}{{"cert.pem", &t.Cert}, {"key.pem", &t.Key}, {"ca.pem", &t.CA}} {
			read(filepath.Join(TLSDir, f.name), f.to)
		}
		// The secrets go out whatever the front's state: a pair half gone goes out as none.
		if t.Cert == "" || t.Key == "" {
			in.O.logf("warning: the byo certificate's copy in %s is not whole: the export carries no certificate, and a machine made again from it is given one by `install --secrets FILE --cert FILE --key FILE`", in.path(TLSDir))
			t.Cert, t.Key, t.CA = "", "", ""
		}
	}
	read(ClientCAFile, &t.ClientCA)
	if t != (GivenTLS{}) {
		g.TLS = &t
	}
	if g.empty() {
		return nil
	}
	return g
}

// exportFront is the front's TLS settings env records, nil without a front or a mode. An ACME
// root that cannot be read is a warning, the export going out without it.
func (in *Installer) exportFront(env *EnvFile) *ExportFront {
	mode, _ := env.Get("STOWAGE_TLS_MODE")
	if !in.R.Spec.HasFront() || mode == "" {
		return nil
	}
	fr := &ExportFront{TLSMode: mode}
	if acmeMode(mode) {
		fr.ACMECA, _ = env.Get(ACMECAVar)
		root, err := in.heldACMERoot(mode, fr.ACMECA)
		if err != nil {
			in.O.logf("warning: %v: the export carries no ACME root, and a machine made again from it is given one by `install --secrets FILE --acme-ca-root FILE`", err)
		}
		fr.ACMECARoot = string(root)
	}
	return fr
}

// exportedInputs are the inputs value records that a secrets export gives as --given would: each
// one the release declares, but a secret input (the export's secrets hold it), and on Docker and
// the VM each route's domain and the ACME contact, that is not empty; a file input in its recorded
// form, stowage-file:<base64>, which --given reads. One of derived whose value this release's default
// gives (derivedValue) is left out: the install made again derives it again. Nil when none.
func (in *Installer) exportedInputs(get func(key string) (string, bool), derived map[string]bool) map[string]string {
	var keys []string
	for _, i := range in.R.Spec.Inputs {
		if !i.Secret && !in.secretKey(i.Key) {
			keys = append(keys, i.Key)
		}
	}
	if !in.kube && in.R.Spec.HasFront() {
		domains, _ := in.R.Spec.DomainGroups()
		keys = append(append(keys, domains...), ACMEEmailVar)
	}
	var out map[string]string
	for _, k := range keys {
		if i, ok := in.R.Spec.Input(k); ok && derived[k] && derivedValue(i, get) {
			continue
		}
		if v, _ := get(k); v != "" {
			if out == nil {
				out = map[string]string{}
			}
			out[k] = v
		}
	}
	return out
}

// exportMode is the TLS mode the Docker or VM install made again from f takes, as far as it is
// decided before the form: --tls, the VM's settings' or f's own (takeExportFront); byo when --cert
// or --key gives a certificate, or f one the release takes; "" when the domains or the form decide.
func (in *Installer) exportMode(f *SecretsFile) string {
	o, sp := &in.O, in.R.Spec
	switch {
	case !sp.HasFront():
		return ""
	case o.TLS != "":
		return o.TLS
	case o.Cert != "" || o.Key != "",
		f.Given != nil && f.Given.TLS != nil && f.Given.TLS.Cert != "" && slices.Contains(sp.Front.TLSModes, "byo"):
		return "byo"
	}
	return ""
}

// exportInputLeft says why the Docker or VM install in mode (exportMode) leaves out the input key
// of an export's given section, "" when it takes it: one this release does not declare, or for
// other shapes alone, and once the mode is known one its own inputs (inputList) do not hold — a
// route's domain in the loopback mode, an input `when` names another mode for, the ACME contact
// outside acme and dns-cloudflare — so the install never refuses one.
func (in *Installer) exportInputLeft(mode string) func(key string) string {
	sp := in.R.Spec
	takes := map[string]bool{}
	if mode != "" {
		for _, i := range in.inputList(mode) {
			takes[i.Key] = true
		}
	}
	return func(key string) string {
		i, declared := sp.Input(key)
		switch {
		case !declared && !(sp.HasFront() && (sp.IsDomainInput(key) || key == ACMEEmailVar)):
			return fmt.Sprintf("is no input of %s %s", sp.Name, in.R.Manifest.ProjectVersion)
		case declared && len(i.Shapes) > 0 && !slices.Contains(i.Shapes, in.shape()):
			return "is no input of the " + in.shape() + " shape"
		case mode == "":
			return ""
		case mode == Loopback && sp.IsDomainInput(key):
			return "is a route's domain, which the loopback mode serves none of"
		case !takes[key]:
			return fmt.Sprintf("is no input of %s %s in the %s TLS mode", sp.Name, in.R.Manifest.ProjectVersion, mode)
		}
		return ""
	}
}

// exportACMERoot is the name readPEM reads an export's ACME root by, in place of the file
// --acme-ca-root names.
const exportACMERoot = "the export's acme_ca_root"

// takeExportFront makes f's front section the Docker or VM install's TLS settings where nothing
// else decides them: its mode when no --tls, certificate or VM settings chose one, the mode being
// one the release offers and no domain given over a loopback one. Its ACME directory and root,
// checked as the flags would be, are kept for fitExport (exportACME) unless --acme-ca gives one,
// the root unless --acme-ca-root does, or the mode already decided takes none. What it leaves out
// is said.
func (in *Installer) takeExportFront(f *SecretsFile) {
	o, sp, fr := &in.O, in.R.Spec, f.Front
	if fr == nil {
		return
	}
	version := sp.Name + " " + in.R.Manifest.ProjectVersion
	domain := len(o.Domains) > 0
	for _, k := range in.domainKeys() {
		_, given := in.domainGiven(k)
		domain = domain || given
	}
	picked := o.TLS
	if picked == "" && (o.Cert != "" || o.Key != "") {
		picked = "byo"
	}
	switch {
	case !sp.HasFront():
		o.logf("--secrets: front left out: %s has no front", version)
		return
	case picked != "":
		if picked != fr.TLSMode {
			o.logf("--secrets: front: tls_mode %s left out, as %s", fr.TLSMode, o.tlsDecider())
		}
	case !slices.Contains(sp.Front.TLSModes, fr.TLSMode):
		o.logf("--secrets: front: tls_mode %s left out: %s offers %s", fr.TLSMode, version, strings.Join(sp.Front.TLSModes, ", "))
	case fr.TLSMode == Loopback && domain:
		o.logf("--secrets: front: tls_mode %s left out: a domain given picks an HTTPS mode", fr.TLSMode)
	default:
		o.TLS, o.modeFrom = fr.TLSMode, "the export's tls_mode decides"
	}
	if fr.ACMECA == "" {
		return
	}
	// Checked as the flags would be, but left out, said, rather than refused naming a flag the
	// operator never gave.
	acme := &ExportFront{TLSMode: fr.TLSMode, ACMECA: fr.ACMECA, ACMECARoot: fr.ACMECARoot}
	if err := checkACMEDirectory(acme.ACMECA); err != nil {
		o.logf("--secrets: front: %s left out: %v", acme.acmeNames(), err)
		return
	}
	if acme.ACMECARoot != "" {
		if _, err := clientCAs([]byte(acme.ACMECARoot)); err != nil {
			o.logf("--secrets: front: acme_ca_root left out: %v", err)
			acme.ACMECARoot = ""
		}
	}
	switch {
	case o.ACMECA != "":
		o.logf("--secrets: front: %s left out, as --acme-ca decides", acme.acmeNames())
	case picked != "" && !acmeMode(picked):
		o.logf("--secrets: front: %s left out: the %s mode takes no ACME directory", acme.acmeNames(), picked)
	default:
		// The mode may still be open (the domains or the form decide it): fitExport keeps the
		// directory in an acme mode alone.
		if o.ACMECARoot != "" && acme.ACMECARoot != "" {
			o.logf("--secrets: front: acme_ca_root left out, as --acme-ca-root decides")
			acme.ACMECARoot = ""
		}
		in.exportACME = acme
	}
}

// acmeNames names what fr holds of an ACME directory, as a left-out line says it.
func (fr *ExportFront) acmeNames() string {
	if fr.ACMECARoot != "" {
		return "acme_ca, acme_ca_root"
	}
	return "acme_ca"
}

// sayOnce logs line once in this run: fitExport runs again each time the form goes back to the
// mode, and what it leaves out is said the first time.
func (in *Installer) sayOnce(line string) {
	if in.said[line] {
		return
	}
	if in.said == nil {
		in.said = map[string]bool{}
	}
	in.said[line] = true
	in.O.logf("%s", line)
}

// fitExport fits what the export gave the Docker or VM install to mode, decided (mode): each input
// of its given section the run's own flags and answers did not hold is given again, or left out,
// said, when mode takes none of it (exportInputLeft), so knownInputs never refuses one; its ACME
// directory and root are given in an acme mode and taken back in another, said. Run before each
// knownInputs, as going back to the mode on the form decides again; each line is said once in the
// run (sayOnce).
func (in *Installer) fitExport(mode string) {
	o := &in.O
	left := in.exportInputLeft(mode)
	for _, k := range sortedKeys(in.exportAnswers) {
		if why := left(k); why != "" {
			delete(o.Answers, k)
			in.sayOnce(fmt.Sprintf("--secrets: %s %s: left out", k, why))
			continue
		}
		if o.Answers == nil {
			o.Answers = map[string]string{}
		}
		o.Answers[k] = in.exportAnswers[k]
	}
	acme := in.exportACME
	switch {
	case acme == nil:
	case acmeMode(mode):
		o.ACMECA = acme.ACMECA
		if acme.ACMECARoot != "" {
			o.ACMECARoot, o.acmeRootPEM = exportACMERoot, []byte(acme.ACMECARoot)
		}
	default:
		if o.ACMECA == acme.ACMECA {
			o.ACMECA = ""
			if o.ACMECARoot == exportACMERoot {
				o.ACMECARoot = ""
			}
		}
		in.sayOnce(fmt.Sprintf("--secrets: front: %s left out: the %s mode takes no ACME directory", acme.acmeNames(), mode))
	}
}

// pqRecipientPrefix starts a post-quantum (ML-KEM-768 + X25519) age public key; a classic X25519
// key starts age1 and not this.
const pqRecipientPrefix = "age1pq1"

// classicRecipientsWarning is said wherever a list of age keys holding no post-quantum one is
// given or shown (what names what it encrypts): a copy taken today opens to a quantum computer
// later. A warning, never a refusal: the keys an operator holds decide. Empty for any other list.
func classicRecipientsWarning(list []string, what string) string {
	if len(list) == 0 {
		return ""
	}
	for _, s := range list {
		if strings.HasPrefix(s, pqRecipientPrefix) {
			return ""
		}
	}
	return fmt.Sprintf("warning: %s encrypted to classic age keys alone (age1…): a copy taken today opens to a quantum computer later; give post-quantum keys instead (age-keygen -pq makes one, age1pq1…)", what)
}

// maxRecipientLen bounds one recipient, in bytes: a post-quantum key is 1959, a classic one 62.
const maxRecipientLen = 2048

// maxRecipientsBody is what the recipients take of a request at most: each at its longest,
// JSON-escaped at its worst (6 bytes a byte: \u00XX). A request carrying them is sized from it,
// so one within every field's limit is never refused for its size.
const maxRecipientsBody = 6 * maxRecipients * maxRecipientLen

// shownRecipient is a refused recipient, the i-th given (from 0), as a message names it. Only one
// starting age1, a public key's form, shows, by its first 16 bytes; anything else may be an
// identity pasted by mistake, whole or in part, and is named by its place and length alone.
func shownRecipient(i int, s string) string {
	switch {
	case !strings.HasPrefix(s, "age1"):
		return fmt.Sprintf("%d (%d bytes, not shown: it does not start age1)", i+1, len(s))
	case len(s) <= 16:
		return fmt.Sprintf("%q", s)
	}
	n := 16
	for n > 0 && !utf8.RuneStart(s[n]) { // a character is shown whole or not at all
		n--
	}
	return fmt.Sprintf("%q…", s[:n])
}

// parseRecipients reads age public keys, one each, that can encrypt one file together: classic
// (age1…) or post-quantum (age1pq1…) keys, never both, as age refuses.
func parseRecipients(list []string, max int) ([]age.Recipient, error) {
	if len(list) == 0 || len(list) > max {
		return nil, fmt.Errorf("recipients: 1 to %d age public keys (age1…, or post-quantum age1pq1…)", max)
	}
	var recips []age.Recipient
	var classic []string
	for i, s := range list {
		if len(s) > maxRecipientLen {
			return nil, fmt.Errorf("recipient %s is over the %d bytes an age public key has at most", shownRecipient(i, s), maxRecipientLen)
		}
		if strings.ContainsAny(s, "\r\n#") {
			return nil, fmt.Errorf("recipient %s: one age public key (age1…, or post-quantum age1pq1…)", shownRecipient(i, s))
		}
		r, err := age.ParseRecipients(strings.NewReader(s))
		if err != nil || len(r) != 1 {
			return nil, fmt.Errorf("recipient %s is not an age public key (age1…, or post-quantum age1pq1…): an identity's (age-keygen -y prints it)", shownRecipient(i, s))
		}
		recips = append(recips, r[0])
		if !strings.HasPrefix(s, pqRecipientPrefix) {
			classic = append(classic, s)
		}
	}
	// Some recipient types do not mix: a header for them all is what a file needs.
	if _, err := age.Encrypt(io.Discard, recips...); err != nil {
		if len(classic) > 0 && len(classic) < len(list) {
			return nil, fmt.Errorf("recipients: post-quantum keys (age1pq1…) and classic ones cannot encrypt one file together, or it would be open to a quantum computer: replace %s with post-quantum keys (age-keygen -pq makes one), or give classic keys alone", strings.Join(classic, ", "))
		}
		return nil, fmt.Errorf("recipients: %w", err)
	}
	return recips, nil
}

// largestValues names the n largest values f holds, each by its section, key and size, never its
// value: what to shrink in an export over maxSecretsFile.
func largestValues(f *SecretsFile, n int) string {
	type value struct {
		name string
		size int
	}
	var all []value
	add := func(section string, m map[string]string) {
		for k, v := range m {
			if v != "" {
				all = append(all, value{section + " " + k, len(v)})
			}
		}
	}
	add("secret", f.Secrets)
	add("provision", f.Provision)
	if g := f.Given; g != nil {
		add("given input", g.Inputs)
		if t := g.TLS; t != nil {
			add("given tls", map[string]string{"cert": t.Cert, "key": t.Key, "ca": t.CA, "client_ca": t.ClientCA})
		}
	}
	if fr := f.Front; fr != nil {
		add("front", map[string]string{"acme_ca_root": fr.ACMECARoot})
	}
	slices.SortFunc(all, func(a, b value) int { return cmp.Or(b.size-a.size, strings.Compare(a.name, b.name)) })
	var out []string
	for _, v := range all[:min(n, len(all))] {
		out = append(out, fmt.Sprintf("%s (%d bytes)", v.name, v.size))
	}
	return strings.Join(out, ", ")
}

// exportShrink is how the operator makes an export over maxSecretsFile smaller on this install's
// shape, the commands as typed there: on Docker and the VM (O.Preloaded) a re-run of the install
// changes an input or the TLS material and provision --set a provision value; on Kubernetes, which
// exports no TLS material, k8s upgrade --set or --set-file replaces a recorded input and k8s
// provision --set a provision value.
func (in *Installer) exportShrink() string {
	var input, tls, provision string
	switch {
	case in.kube:
		input = fmt.Sprintf("an input by `%s` or `%s`", in.k8sCtl("upgrade --set-file KEY=PATH"), in.k8sCtl("upgrade --set KEY=VALUE"))
		provision = fmt.Sprintf("a provision value by `%s`", in.k8sCtl("provision --set KEY=VALUE"))
		return fmt.Sprintf("make the largest values smaller — %s, %s — then export again", input, provision)
	case in.O.Preloaded:
		ctl := "sudo " + in.R.Ctl()
		input = fmt.Sprintf("an input by `%s install --set-file KEY=PATH` or `--set KEY=VALUE` (`--set KEY=` empties an optional one)", ctl)
		tls = fmt.Sprintf("TLS material by `%s install` with --cert, --key, --ca, --client-ca or --acme-ca-root", ctl)
		provision = fmt.Sprintf("a provision value by `%s provision --set KEY=VALUE`", ctl)
	default:
		at := func(args string) string { return fmt.Sprintf("%s %s--dir %s", in.ctl(), args, in.O.Dir) }
		input = fmt.Sprintf("an input by `%s` or `--set KEY=VALUE` (`--set KEY=` empties an optional one)", at("--set-file KEY=PATH "))
		tls = fmt.Sprintf("TLS material by `%s` with --cert, --key, --ca, --client-ca or --acme-ca-root", at(""))
		provision = fmt.Sprintf("a provision value by `%s`", at("provision --set KEY=VALUE "))
	}
	return fmt.Sprintf("make the largest values smaller — %s, %s, %s — then export again", input, tls, provision)
}

// encryptSecrets is f as YAML, encrypted to recipients, ASCII-armored; ctl is the installer its
// header names, shrink the fix of a file over maxSecretsFile (exportShrink).
func encryptSecrets(f *SecretsFile, ctl string, recipients []string, shrink string) ([]byte, error) {
	recips, err := parseRecipients(recipients, maxRecipients)
	if err != nil {
		return nil, refusal("", err) // the keys given: nothing changed
	}
	raw, err := yaml.Marshal(f)
	if err != nil {
		return nil, err
	}
	head := fmt.Sprintf("# %s's secrets, written by `%s secrets export`. `install --secrets` takes this file back, decrypted.\n", f.Project, ctl)
	if n := len(head) + len(raw); n > maxSecretsFile {
		return nil, refuse(shrink,
			"the export comes to %d bytes, and `install --secrets` takes %d at most: its largest values are %s", n, maxSecretsFile, largestValues(f, 3))
	}
	var b bytes.Buffer
	aw := armor.NewWriter(&b)
	w, err := age.Encrypt(aw, recips...)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, head); err != nil {
		return nil, err
	}
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	if err := aw.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// ExportSecrets is the Docker install's SecretsFile in O.Dir, encrypted to recipients.
func (in *Installer) ExportSecrets(recipients []string) ([]byte, error) {
	env, err := in.open()
	if err != nil {
		return nil, err
	}
	if err := in.sameRelease(context.Background(), env); err != nil {
		return nil, err
	}
	f, err := in.exportSecrets(context.Background(), env)
	if err != nil {
		return nil, err
	}
	return encryptSecrets(f, in.R.Ctl(), recipients, in.exportShrink())
}

// readSecrets strictly decodes a decrypted SecretsFile; one still encrypted, or another
// project's, is refused.
func (in *Installer) readSecrets(raw []byte) (*SecretsFile, error) {
	if len(raw) > maxSecretsFile {
		return nil, fmt.Errorf("--secrets: more than %d bytes", maxSecretsFile)
	}
	t := bytes.TrimSpace(raw)
	if bytes.HasPrefix(t, []byte(armor.Header)) || bytes.HasPrefix(t, []byte("age-encryption.org/")) {
		return nil, errors.New("--secrets: the file is still encrypted: `age --decrypt -i KEY FILE` gives what this flag takes")
	}
	var f SecretsFile
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("--secrets: %w", err)
	}
	if f.Project != in.R.Spec.Name {
		return nil, fmt.Errorf("--secrets: the file holds %q's secrets, not %s's", f.Project, in.R.Spec.Name)
	}
	if !f.Export {
		var keys []string
		if len(f.Provision) > 0 {
			keys = append(keys, "provision")
		}
		if f.FrontCA != nil {
			keys = append(keys, "front_ca")
		}
		if f.Given != nil {
			keys = append(keys, "given")
		}
		if f.Front != nil {
			keys = append(keys, "front")
		}
		if len(keys) > 0 {
			named := strings.Join(keys, " and ")
			return nil, fmt.Errorf("--secrets: %s: only a secrets export (export: true) gives %s, with its data, never a new install's secrets file: for an export a release built with Stowage 0.48.0 or earlier wrote, which lacks the mark, add the line `export: true`; for a new install's file, remove %s", named, named, named)
		}
	}
	if ca := f.FrontCA; ca != nil {
		if _, err := parseFrontCA([]byte(ca.Cert), []byte(ca.Key)); err != nil {
			return nil, fmt.Errorf("--secrets: front_ca: %w", err)
		}
	}
	if fr := f.Front; fr != nil {
		switch {
		case fr.TLSMode == "":
			return nil, errors.New("--secrets: front: tls_mode is required")
		case fr.ACMECARoot != "" && fr.ACMECA == "":
			return nil, errors.New("--secrets: front: acme_ca_root is the root of acme_ca, which the file does not hold")
		case fr.ACMECA != "" && !acmeMode(fr.TLSMode):
			return nil, fmt.Errorf("--secrets: front: acme_ca is for the acme and dns-cloudflare modes, not %s", fr.TLSMode)
		}
	}
	if g := f.Given; g != nil {
		if g.Project != f.Project {
			return nil, fmt.Errorf("--secrets: given: project %q, and the file is %q's", g.Project, f.Project)
		}
		if err := g.check("--secrets: given"); err != nil {
			return nil, err
		}
	}
	return &f, nil
}

// useSecrets makes f the secrets this first install takes: the generated ones it holds are not
// generated again, its secret inputs are given (over the environment, under the flags), and the
// provision hook is given what it returned before. A key of f that is no secret of this release is
// left out, and a generated secret f lacks is generated: both are told.
func (in *Installer) useSecrets(f *SecretsFile) {
	in.restored = f
	for _, k := range sortedKeys(f.Secrets) {
		if !in.secretKey(k) {
			in.O.logf("--secrets: %s is no secret of %s %s: left out", k, in.R.Spec.Name, in.R.Manifest.ProjectVersion)
		}
	}
	for _, s := range in.secrets() {
		if f.Secrets[s.Key] == "" {
			in.O.logf("--secrets: the file has no %s: the install generates a new one", s.Key)
		}
	}
}

// givenExportSince is the first Stowage whose `secrets export` carries the given section.
const givenExportSince = "0.59.0"

// takeExportGiven makes f's given section this first install's given material, as use takes
// --given's (useGiven, useK8sGiven): a flag, the environment and an answers file win over it. An
// input the install does not take (left says why; "" takes it) is left out and said, never
// refused, as useSecrets leaves out a secret; so is TLS material the release takes none of
// (front: false on Kubernetes, which takes none). What is left is given to use, and a section the
// shape leaves nothing of is skipped, never refused. A --given or --kit given wins: the section is
// left out whole, said.
func (in *Installer) takeExportGiven(f *SecretsFile, left func(key string) string, front bool, use func(*Given, string) error) error {
	o, sp := &in.O, in.R.Spec
	if f.Given == nil {
		return nil
	}
	if o.Given != nil {
		o.logf("--secrets: given left out: --given or --kit gives this install its inputs and TLS material")
		return nil
	}
	g := &Given{Project: f.Given.Project}
	for _, k := range sortedKeys(f.Given.Inputs) {
		if why := left(k); why != "" {
			o.logf("--secrets: %s %s: left out", k, why)
			continue
		}
		if g.Inputs == nil {
			g.Inputs = map[string]string{}
		}
		g.Inputs[k] = f.Given.Inputs[k]
	}
	if t := f.Given.TLS; t != nil {
		c := *t
		if !front {
			o.logf("--secrets: tls left out: on Kubernetes the chart's ingress owns the certificate")
			c = GivenTLS{}
		} else {
			var out []string
			if c.Cert != "" && !(sp.HasFront() && slices.Contains(sp.Front.TLSModes, "byo")) {
				out = append(out, "cert", "key")
				if c.CA != "" {
					out = append(out, "ca")
				}
				c.Cert, c.Key, c.CA = "", "", ""
			}
			if c.CA != "" && sp.Front.PublishCA == nil {
				c.CA = ""
				out = append(out, "ca")
			}
			if c.ClientCA != "" && len(clientAuthRoutes(sp)) == 0 {
				c.ClientCA = ""
				out = append(out, "client_ca")
			}
			if len(out) > 0 {
				o.logf("--secrets: tls: %s left out: %s %s takes none", strings.Join(out, ", "), sp.Name, in.R.Manifest.ProjectVersion)
			}
		}
		if c != (GivenTLS{}) {
			g.TLS = &c
		}
	}
	if g.empty() {
		return nil
	}
	in.exportAnswers = map[string]string{}
	for k, v := range g.Inputs {
		if _, set := o.Set[k]; !set {
			if _, answered := o.Answers[k]; !answered {
				in.exportAnswers[k] = v
			}
		}
	}
	return use(g, "--secrets")
}

// byoWithoutCert refuses a first install --secrets gives that takes the byo mode with no
// certificate to serve and no terminal to ask one: the file held none, and no flag gave one. The
// message names what chose byo. A release offering no byo is left to the mode's own refusal.
func (in *Installer) byoWithoutCert() error {
	o := &in.O
	if in.restored == nil || o.TLS != "byo" || o.Cert != "" || o.Key != "" || o.Prompt != nil || !slices.Contains(in.R.Spec.Front.TLSModes, "byo") {
		return nil
	}
	return refuse("run the install again with --cert FILE --key FILE beside --secrets",
		"--secrets: the install's TLS mode is byo, as %s, and the file holds no certificate: run the install again with --cert FILE --key FILE beside --secrets, or give it an export written by an install of a release built with Stowage %s or later, which carries the certificate", o.tlsDecider(), givenExportSince)
}

// restoredSecret is the value --secrets gives a secret, empty when none.
func (in *Installer) restoredSecret(k string) string {
	if in.restored == nil || !in.secretKey(k) {
		return ""
	}
	return in.restored.Secrets[k]
}

// madeAgainRecords writes the records of a first install: made_again when it is given a secrets
// export (Export: a seeded file makes a plain install), and restore_awaited when that install awaits its data — its release runs backups (a
// restore loads them), its hook is given the file's provision values, or a finish check has to
// read that data: the machine made again
// is not the old one until a backup of it is loaded (restore), or the operator says it is
// (provision, reset-db). One an earlier attempt left (its .env never written) is removed when
// this install makes none. Run before .env, so no install exists without its records. It says
// which it wrote.
func (in *Installer) madeAgainRecords() (written []string, err error) {
	again := in.restored != nil && in.restored.Export
	if in.restored != nil && !again {
		in.O.logf("--secrets: a new install's secrets (no export: true): a plain install, not made again. If the file is an export a release built with Stowage 0.48.0 or earlier wrote, this machine is not made again: give it no backup settings, add the line `export: true` to the file, and make the machine again from it (`uninstall` this install on Docker, or create the VM again; `--secrets` is refused on an install that exists)")
	}
	var h *providers.ProvisionHook
	if again {
		if h, err = in.hook(); err != nil {
			return nil, fmt.Errorf("--secrets: %w", err)
		}
	}
	awaits := again && (providers.RunsBackups(in.R.Spec) || len(in.restored.Provision) > 0 && h != nil || in.finishChecks())
	for _, r := range []struct {
		file string
		on   bool
	}{{madeAgainFile, again}, {restoreAwaitedFile, awaits}} {
		if !r.on {
			if err := os.Remove(in.path(r.file)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return written, fmt.Errorf("a record an earlier attempt left: %w", err)
			}
			continue
		}
		if err := os.WriteFile(in.path(r.file), nil, 0o600); err != nil {
			return written, fmt.Errorf("--secrets: %w", err)
		}
		written = append(written, r.file)
	}
	// The hook's values the file gives belong with the wait: written with it, before .env.
	switch wrote, err := in.writeRestoredProvision(h); {
	case err != nil:
		return written, err
	case wrote:
		written = append(written, ProvisionEnv)
	}
	if awaits && h == nil { // a hook's provisionUp says it otherwise
		in.O.logf("an install made again by --secrets awaits its data: %s", in.awaitedHint())
	}
	return written, nil
}

// writeRestoredProvision records the provision hook h's values --secrets gives, as the hook's own
// run would: its next run is given them; the install awaits its data (madeAgainRecords). It says
// whether it wrote them.
func (in *Installer) writeRestoredProvision(h *providers.ProvisionHook) (bool, error) {
	if in.restored == nil || len(in.restored.Provision) == 0 {
		return false, nil
	}
	if h == nil {
		in.O.logf("--secrets: %s %s runs no provision hook: its values in the file are left out", in.R.Spec.Name, in.R.Manifest.ProjectVersion)
		return false, nil
	}
	// The values are what the hook returned on another install's data: run on this empty database
	// it would be refused them, or mint new ones the restore then leaves matching nothing. Every
	// run — this one, a re-run after a failure or --no-provision, the boot's — waits until the data
	// is loaded (provisionUp).
	p := NewEnvFile()
	for _, k := range sortedKeys(in.restored.Provision) {
		p.Set(k, in.restored.Provision[k])
	}
	if err := p.Check(); err != nil {
		return false, fmt.Errorf("--secrets: provision: %w", err)
	}
	if err := p.WriteFile(in.path(ProvisionEnv)); err != nil {
		return false, err
	}
	return true, nil
}
