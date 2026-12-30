package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/spec"
)

// givenEnv is an install of the minimal example with a secret input, a file input and a route
// asking for a client certificate, and the client CA's file.
func givenEnv(t *testing.T) (e *env, clientCA string) {
	t.Helper()
	e = newEnv(t)
	e.r, e.self = testInstallerWith(t, "1.0.0", withSecretInput)
	e.r.Spec.Inputs = append(e.r.Spec.Inputs, spec.Input{Key: "CA_FILE", Prompt: "CA file", Optional: true, Type: spec.InputFile})
	e.r.Spec.Inputs = append(e.r.Spec.Inputs, inputWithDefault("OWNER_EMAIL", "${ADMIN_EMAIL}"))
	e.r.Spec.Front.Routes[1].ClientAuth = true
	e.vars["SMTP_PASSWORD"] = "smtp-pw"
	cert, _ := testRoot(t, true)
	clientCA = filepath.Join(t.TempDir(), "client-ca.pem")
	if err := os.WriteFile(clientCA, cert, 0o600); err != nil {
		t.Fatal(err)
	}
	return e, clientCA
}

// exported is the decrypted export of e's install, as `install --secrets` takes it.
func exported(t *testing.T, e *env) (*SecretsFile, []byte) {
	t.Helper()
	f, err := e.installer(nil).exportSecrets(context.Background(), e.readEnv())
	if err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	raw, err := yaml.Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	return f, raw
}

// A byo install's export carries its other inputs (a file input in its recorded form), the
// certificate, its key and the client CA, and a machine made again from it alone serves the same
// certificate; a flag still wins over it.
func TestAByoInstallIsMadeAgainFromItsExportAlone(t *testing.T) {
	t.Parallel()
	e, clientCA := givenEnv(t)
	cert, key := writeCert(t, time.Now().AddDate(1, 0, 0), "notes.example.com", "api.example.com")
	certPEM, _ := os.ReadFile(cert)
	keyPEM, _ := os.ReadFile(key)
	caPEM, _ := os.ReadFile(clientCA)
	file := encodeFileInput([]byte("the file's content"))
	if err := e.install(func(o *Options) {
		tlsDomains(o)
		o.TLS, o.Cert, o.Key, o.ClientCA = "byo", cert, key, clientCA
		o.Set = map[string]string{"CA_FILE": file}
	}); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	f, raw := exported(t, e)
	g := f.Given
	if g == nil || g.Project != "notes" || g.Inputs["ADMIN_EMAIL"] != "admin@example.org" || g.Inputs["CA_FILE"] != file ||
		g.Inputs["APP_DOMAIN"] != "notes.example.com" || g.Inputs["API_DOMAIN"] != "api.example.com" {
		t.Fatalf("given %+v", g)
	}
	if _, ok := g.Inputs["SMTP_PASSWORD"]; ok || f.Secrets["SMTP_PASSWORD"] != "smtp-pw" {
		t.Errorf("the secret input is the secrets' alone: %v", g.Inputs)
	}
	// An input whose default named another is derived again, never given.
	if _, ok := g.Inputs["OWNER_EMAIL"]; ok || get(e.readEnv(), "OWNER_EMAIL") != "admin@example.org" {
		t.Errorf("a derived input given: %v", g.Inputs)
	}
	if g.TLS == nil || g.TLS.Cert != string(certPEM) || g.TLS.Key != string(keyPEM) || g.TLS.ClientCA != string(caPEM) {
		t.Fatalf("tls %+v", g.TLS)
	}

	// Made again from the file alone: no flag, the environment empty of the secret input.
	e.dir = filepath.Join(t.TempDir(), "notes")
	delete(e.vars, "SMTP_PASSWORD")
	delete(e.vars, "ADMIN_EMAIL")
	if err := e.install(func(o *Options) { o.Set = nil; o.Secrets = raw }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	now := e.readEnv()
	for k, want := range map[string]string{"STOWAGE_TLS_MODE": "byo", "ADMIN_EMAIL": "admin@example.org", "CA_FILE": file, "APP_DOMAIN": "notes.example.com", "SMTP_PASSWORD": "smtp-pw"} {
		if get(now, k) != want {
			t.Errorf("%s = %q, want %q", k, get(now, k), want)
		}
	}
	if got := e.file(filepath.Join(TLSDir, "key.pem")); got != string(keyPEM) {
		t.Errorf("the key: %q", got)
	}
	if got := e.file(ClientCAFile); got == "" {
		t.Error("no client CA")
	}
	// The certificate's copy half gone: the export goes out without it, said.
	if err := os.Remove(filepath.Join(e.dir, TLSDir, "cert.pem")); err != nil {
		t.Fatal(err)
	}
	if f, _ := exported(t, e); f.Given == nil || f.Given.TLS == nil || f.Given.TLS.Cert != "" || f.Given.TLS.Key != "" || f.Given.TLS.ClientCA == "" ||
		!strings.Contains(e.log.String(), "the export carries no certificate, and a machine made again from it is given one by `install --secrets FILE --cert FILE --key FILE`") {
		t.Errorf("half a pair: %+v\n%s", f.Given, e.log)
	}

	// A flag wins: another mode leaves the certificate out, said; --set wins over an input.
	e.dir = filepath.Join(t.TempDir(), "notes")
	if err := e.install(func(o *Options) {
		o.TLS, o.Secrets = "internal", raw
		o.Set = map[string]string{"ADMIN_EMAIL": "flag@example.org"}
	}); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	now = e.readEnv()
	if get(now, "STOWAGE_TLS_MODE") != "internal" || get(now, "ADMIN_EMAIL") != "flag@example.org" || get(now, "CA_FILE") != file {
		t.Errorf("mode %q, ADMIN_EMAIL %q", get(now, "STOWAGE_TLS_MODE"), get(now, "ADMIN_EMAIL"))
	}
	if !strings.Contains(e.log.String(), "--secrets: tls: cert, key left out, as the flags given decide") {
		t.Errorf("not said:\n%s", e.log)
	}
}

// An install in another mode exports no certificate: its client CA alone, when it has one.
func TestAnExportOutsideByoCarriesTheClientCAAlone(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"internal", "acme"} {
		for _, withCA := range []bool{true, false} {
			e, clientCA := givenEnv(t)
			if err := e.install(func(o *Options) {
				tlsDomains(o)
				o.TLS = mode
				if withCA {
					o.ClientCA = clientCA
				}
			}); err != nil {
				t.Fatalf("%s: %v\n%s", mode, err, e.log)
			}
			// A certificate's copy left in the install (a byo one before the mode changed) is not its.
			if err := os.MkdirAll(filepath.Join(e.dir, TLSDir), 0o700); err != nil {
				t.Fatal(err)
			}
			for _, f := range []string{"cert.pem", "key.pem"} {
				if err := os.WriteFile(filepath.Join(e.dir, TLSDir, f), []byte("stale"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			f, _ := exported(t, e)
			if f.Given == nil || f.Given.Inputs["ADMIN_EMAIL"] == "" {
				t.Fatalf("%s: given %+v", mode, f.Given)
			}
			switch tls := f.Given.TLS; {
			case withCA && (tls == nil || tls.ClientCA == "" || tls.Cert != "" || tls.Key != "" || tls.CA != ""):
				t.Errorf("%s with a client CA: %+v", mode, tls)
			case !withCA && tls != nil:
				t.Errorf("%s: %+v", mode, tls)
			}
		}
	}
}

// An input of the export's given section the release no longer declares is left out and said,
// never refused.
func TestAnExportsGivenInputTheReleaseDropsIsLeftOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	raw := []byte("project: notes\nexport: true\nsecrets: {}\ngiven:\n  project: notes\n  inputs: {GONE: x, ADMIN_EMAIL: given@example.org}\n")
	delete(e.vars, "ADMIN_EMAIL")
	if err := e.install(func(o *Options) { o.Secrets = raw }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if f := e.readEnv(); get(f, "ADMIN_EMAIL") != "given@example.org" || get(f, "GONE") != "" {
		t.Errorf("ADMIN_EMAIL %q, GONE %q", get(f, "ADMIN_EMAIL"), get(f, "GONE"))
	}
	if !strings.Contains(e.log.String(), "--secrets: GONE is no input of notes 1.0.0: left out") {
		t.Errorf("not said:\n%s", e.log)
	}
	// A route's domain and the ACME contact the mode the flags chose takes none of: left out, said.
	e = newEnv(t)
	domains := []byte("project: notes\nexport: true\nsecrets: {}\ngiven:\n  project: notes\n  inputs: {APP_DOMAIN: notes.example.com, " + ACMEEmailVar + ": ops@example.org}\n")
	if err := e.install(func(o *Options) { o.Secrets, o.TLS = domains, Loopback }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	for _, want := range []string{"--secrets: APP_DOMAIN is a route's domain, which the loopback mode serves none of: left out", "--secrets: " + ACMEEmailVar + " is no input of notes 1.0.0 in the none TLS mode: left out"} {
		if !strings.Contains(e.log.String(), want) {
			t.Errorf("no %q in\n%s", want, e.log)
		}
	}
	// TLS material the release takes none of: left out, said.
	e = newEnv(t)
	e.r.Spec.Front.TLSModes = []string{"internal", Loopback}
	tls := []byte("project: notes\nexport: true\nsecrets: {}\ngiven:\n  project: notes\n  tls: {cert: c, key: k, client_ca: x}\n")
	if err := e.install(func(o *Options) { tlsDomains(o); o.Secrets = tls }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if get(e.readEnv(), "STOWAGE_TLS_MODE") != "internal" || !strings.Contains(e.log.String(), "--secrets: tls: cert, key, client_ca left out: notes 1.0.0 takes none") {
		t.Errorf("mode %q\n%s", get(e.readEnv(), "STOWAGE_TLS_MODE"), e.log)
	}
	// A Given of --given or --kit wins: the section is left out whole, said.
	e = newEnv(t)
	if err := e.install(func(o *Options) { o.Secrets, o.Given = raw, &Given{Project: "notes"} }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if get(e.readEnv(), "ADMIN_EMAIL") != "admin@example.org" || !strings.Contains(e.log.String(), "--secrets: given left out: --given or --kit gives this install") {
		t.Errorf("ADMIN_EMAIL %q\n%s", get(e.readEnv(), "ADMIN_EMAIL"), e.log)
	}
}

// A given section is checked as --given's file is, before anything is written.
func TestAnExportsGivenSectionIsChecked(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ given, want string }{
		"half a certificate": {"  project: notes\n  tls: {cert: c}\n", "--secrets: given: tls: cert and key are given together"},
		"empty":              {"  project: notes\n", "--secrets: given: the file holds neither an input nor TLS material"},
		"another project's":  {"  project: crm\n  inputs: {A: b}\n", `--secrets: given: project "crm", and the file is "notes"'s`},
	} {
		e := newEnv(t)
		err := e.install(func(o *Options) { o.Secrets = []byte("project: notes\nexport: true\nsecrets: {}\ngiven:\n" + c.given) })
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		e.nothingWritten()
	}
}

// A byo install --secrets gives no certificate to is refused, naming the flags that give one,
// and the hint followed literally installs.
func TestAByoInstallWhoseExportHoldsNoCertificateIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	raw := []byte("project: notes\nexport: true\nsecrets: {}\n")
	err := e.install(func(o *Options) { tlsDomains(o); o.TLS, o.Secrets = "byo", raw })
	r, ok := Refusal(err)
	if !ok || !strings.Contains(r.Reason, "--secrets: the install's TLS mode is byo, as the flags given decide, and the file holds no certificate: run the install again with --cert FILE --key FILE beside --secrets") ||
		!strings.Contains(r.Reason, "Stowage "+givenExportSince+" or later") || r.Fix != "run the install again with --cert FILE --key FILE beside --secrets" {
		t.Fatalf("%v", err)
	}
	e.nothingWritten()
	cert, key := writeCert(t, time.Now().AddDate(1, 0, 0), "notes.example.com", "api.example.com")
	if err := e.install(func(o *Options) { tlsDomains(o); o.TLS, o.Secrets, o.Cert, o.Key = "byo", raw, cert, key }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if get(e.readEnv(), "STOWAGE_TLS_MODE") != "byo" {
		t.Error("not byo")
	}
}

// A VM seeded --tls byo awaiting its secrets takes the export's certificate: the settings name
// byo beside the wait, which --secrets meets.
func TestAByoVMAwaitingItsSecretsTakesTheExportsCertificate(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	e.vars = nil
	with := settings(t, "await_secrets: true\ntls: byo\ninputs: { ADMIN_EMAIL: ops@example.org }\n")
	if err := e.installer(with).withSettings(); err == nil || !strings.Contains(err.Error(), "`sudo notes-stow install --secrets FILE` gives them") {
		t.Errorf("without --secrets: %v", err)
	}
	certPath, keyPath := writeCert(t, time.Now().AddDate(1, 0, 0), "notes.example.com", "api.example.com")
	certPEM, _ := os.ReadFile(certPath)
	keyPEM, _ := os.ReadFile(keyPath)
	g, err := yaml.Marshal(&SecretsFile{Project: "notes", Export: true, Secrets: map[string]string{"SESSION_SECRET": "kept"},
		Given: &Given{Project: "notes", Inputs: map[string]string{"APP_DOMAIN": "notes.example.com", "API_DOMAIN": "api.example.com"}, TLS: &GivenTLS{Cert: string(certPEM), Key: string(keyPEM)}}})
	if err != nil {
		t.Fatal(err)
	}
	// An export without a certificate: refused, naming the flags.
	bare := []byte("project: notes\nexport: true\nsecrets:\n  SESSION_SECRET: kept\ngiven:\n  project: notes\n  inputs: { APP_DOMAIN: notes.example.com, API_DOMAIN: api.example.com }\n")
	in := e.installer(func(o *Options) { with(o); o.Secrets = bare })
	if err := in.withSettings(); err != nil || in.O.TLS != "byo" {
		t.Fatalf("%v, mode %q", err, in.O.TLS)
	}
	if err := in.Install(context.Background()); err == nil || !strings.Contains(err.Error(), "the install's TLS mode is byo, as the VM's settings decide, and the file holds no certificate") {
		t.Errorf("no certificate: %v", err)
	}
	e.nothingWritten()
	in = e.installer(func(o *Options) { with(o); o.Secrets = g })
	if err := in.withSettings(); err != nil {
		t.Fatal(err)
	}
	if err := in.Install(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if f := e.readEnv(); get(f, "STOWAGE_TLS_MODE") != "byo" || get(f, "SESSION_SECRET") != "kept" || get(f, "ADMIN_EMAIL") != "ops@example.org" {
		t.Errorf("mode %q", get(f, "STOWAGE_TLS_MODE"))
	}
	if got := e.file(filepath.Join(TLSDir, "key.pem")); got != string(keyPEM) {
		t.Errorf("the key: %q", got)
	}
}

// Once the mode is known, every input of the export's given section the install would refuse in
// it is left out and said: one `when` names the other mode for, a declared input holding a route's
// domain under loopback, the ACME contact when a certificate picks byo.
func TestAnExportsGivenInputTheModeTakesNoneOfIsLeftOut(t *testing.T) {
	t.Parallel()
	raw := []byte("project: notes\nexport: true\nsecrets: {}\ngiven:\n  project: notes\n  inputs: {TLS_ONLY: x, APP_DOMAIN: notes.example.com, " + ACMEEmailVar + ": ops@example.org}\n")
	e := newEnv(t)
	e.r.Spec.Inputs = append(e.r.Spec.Inputs, spec.Input{Key: "TLS_ONLY", Prompt: "t", Optional: true, When: "tls"}, spec.Input{Key: "APP_DOMAIN", Prompt: "d", Optional: true})
	if err := e.install(func(o *Options) { o.Secrets, o.TLS = raw, Loopback }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	for _, want := range []string{"--secrets: TLS_ONLY is no input of notes 1.0.0 in the none TLS mode: left out", "--secrets: APP_DOMAIN is a route's domain, which the loopback mode serves none of: left out"} {
		if !strings.Contains(e.log.String(), want) {
			t.Errorf("no %q in\n%s", want, e.log)
		}
	}
	e = newEnv(t)
	cert, key := writeCert(t, time.Now().AddDate(1, 0, 0), "notes.example.com", "api.example.com")
	if err := e.install(func(o *Options) { tlsDomains(o); o.Secrets, o.Cert, o.Key = raw, cert, key }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if get(e.readEnv(), "STOWAGE_TLS_MODE") != "byo" || !strings.Contains(e.log.String(), "--secrets: "+ACMEEmailVar+" is no input of notes 1.0.0 in the byo TLS mode: left out") {
		t.Errorf("%s", e.log)
	}
}

// The export carries the front's mode and ACME directory: a machine made again keeps them where
// nothing else decides, a flag wins, and a mode the release no longer offers is left out, said.
func TestAnExportKeepsTheFrontsMode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	rootPEM, _ := testRoot(t, true)
	root := filepath.Join(t.TempDir(), "root.pem")
	if err := os.WriteFile(root, rootPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.install(func(o *Options) {
		tlsDomains(o)
		o.TLS, o.ACMECA, o.ACMECARoot = "acme", "https://acme.example.org/directory", root
	}); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	f, raw := exported(t, e)
	if fr := f.Front; fr == nil || fr.TLSMode != "acme" || fr.ACMECA != "https://acme.example.org/directory" || fr.ACMECARoot != e.file(ACMERootFile) {
		t.Fatalf("front %+v", f.Front)
	}
	// Made again with no flag: the same mode, directory and root, never the domains' default.
	e.dir = filepath.Join(t.TempDir(), "notes")
	if err := e.install(func(o *Options) { o.Secrets = raw }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if env := e.readEnv(); get(env, "STOWAGE_TLS_MODE") != "acme" || get(env, ACMECAVar) != "https://acme.example.org/directory" || e.file(ACMERootFile) != string(rootPEM) {
		t.Errorf("mode %q, CA %q", get(env, "STOWAGE_TLS_MODE"), get(env, ACMECAVar))
	}
	// An internal install comes back internal, not in the mode its domains would pick.
	in := newEnv(t)
	if err := in.install(func(o *Options) { tlsDomains(o); o.TLS = "internal" }); err != nil {
		t.Fatal(err)
	}
	_, rawIn := exported(t, in)
	in.dir = filepath.Join(t.TempDir(), "notes")
	if err := in.install(func(o *Options) { o.Secrets = rawIn }); err != nil || get(in.readEnv(), "STOWAGE_TLS_MODE") != "internal" {
		t.Errorf("internal: %v\n%s", err, in.log)
	}
	// A flag wins, said; the ACME directory goes with the mode.
	e.dir = filepath.Join(t.TempDir(), "notes")
	if err := e.install(func(o *Options) { o.Secrets, o.TLS = raw, "internal" }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if get(e.readEnv(), "STOWAGE_TLS_MODE") != "internal" || !strings.Contains(e.log.String(), "--secrets: front: tls_mode acme left out, as the flags given decide") ||
		!strings.Contains(e.log.String(), "--secrets: front: acme_ca, acme_ca_root left out: the internal mode takes no ACME directory") {
		t.Errorf("%s", e.log)
	}
	// --acme-ca leaves out the directory and its root, said.
	e.dir = filepath.Join(t.TempDir(), "notes")
	if err := e.install(func(o *Options) { o.Secrets, o.ACMECA = raw, "https://other.example.org/directory" }); err != nil {
		t.Fatalf("--acme-ca: %v\n%s", err, e.log)
	}
	if get(e.readEnv(), ACMECAVar) != "https://other.example.org/directory" || !strings.Contains(e.log.String(), "--secrets: front: acme_ca, acme_ca_root left out, as --acme-ca decides") {
		t.Errorf("--acme-ca: %s", e.log)
	}
	// --acme-ca-root alone, as the export's warning names it: the directory still the export's.
	e.dir = filepath.Join(t.TempDir(), "notes")
	if err := e.install(func(o *Options) { o.Secrets, o.ACMECARoot = raw, root }); err != nil {
		t.Fatalf("--acme-ca-root: %v\n%s", err, e.log)
	}
	if get(e.readEnv(), ACMECAVar) != "https://acme.example.org/directory" || !strings.Contains(e.log.String(), "--secrets: front: acme_ca_root left out, as --acme-ca-root decides") {
		t.Errorf("--acme-ca-root: CA %q\n%s", get(e.readEnv(), ACMECAVar), e.log)
	}
	// A loopback install's mode is left out when a domain is given: the domain picks an HTTPS mode.
	lo := newEnv(t)
	if err := lo.install(nil); err != nil {
		t.Fatal(err)
	}
	_, rawLo := exported(t, lo)
	lo.dir = filepath.Join(t.TempDir(), "notes")
	if err := lo.install(func(o *Options) { tlsDomains(o); o.Secrets = rawLo }); err != nil {
		t.Fatalf("%v\n%s", err, lo.log)
	}
	if get(lo.readEnv(), "STOWAGE_TLS_MODE") == Loopback || !strings.Contains(lo.log.String(), "--secrets: front: tls_mode none left out: a domain given picks an HTTPS mode") {
		t.Errorf("mode %q\n%s", get(lo.readEnv(), "STOWAGE_TLS_MODE"), lo.log)
	}
	// A mode the release no longer offers: left out, said; the domains then pick one.
	e.dir = filepath.Join(t.TempDir(), "notes")
	e.r.Spec.Front.TLSModes = []string{"internal", Loopback}
	if err := e.install(func(o *Options) { o.Secrets = raw }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if !strings.Contains(e.log.String(), "--secrets: front: tls_mode acme left out: notes 1.0.0 offers internal, none") {
		t.Errorf("%s", e.log)
	}
	// Only an export holds it, checked.
	for name, c := range map[string]struct{ file, want string }{
		"unmarked":       {"project: notes\nsecrets: {}\nfront: {tls_mode: acme}\n", "--secrets: front: only a secrets export"},
		"no mode":        {"project: notes\nexport: true\nsecrets: {}\nfront: {acme_ca: x}\n", "--secrets: front: tls_mode is required"},
		"a root alone":   {"project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: acme, acme_ca_root: x}\n", "acme_ca_root is the root of acme_ca"},
		"a CA elsewhere": {"project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: internal, acme_ca: x}\n", "acme_ca is for the acme and dns-cloudflare modes, not internal"},
	} {
		n := newEnv(t)
		if err := n.install(func(o *Options) { o.Secrets = []byte(c.file) }); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
		n.nothingWritten()
	}
}

// On the VM the settings' mode wins over the export's, said as the settings'.
func TestTheVMsSettingsWinOverTheExportsMode(t *testing.T) {
	t.Parallel()
	e := vmEnv(t, "1.0.0")
	e.vars = nil
	with := settings(t, "await_secrets: true\ntls: internal\ninputs: { ADMIN_EMAIL: ops@example.org, APP_DOMAIN: a.example.org, API_DOMAIN: b.example.org }\n")
	in := e.installer(func(o *Options) {
		with(o)
		o.Secrets = []byte("project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: acme}\ngiven:\n  project: notes\n  inputs: {ADMIN_EMAIL: old@example.org}\n  tls: {cert: c, key: k}\n")
	})
	if err := in.withSettings(); err != nil {
		t.Fatal(err)
	}
	if err := in.Install(context.Background()); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if f := e.readEnv(); get(f, "STOWAGE_TLS_MODE") != "internal" || get(f, "ADMIN_EMAIL") != "ops@example.org" {
		t.Errorf("mode %q, ADMIN_EMAIL %q", get(f, "STOWAGE_TLS_MODE"), get(f, "ADMIN_EMAIL"))
	}
	for _, want := range []string{"--secrets: front: tls_mode acme left out, as the VM's settings decide", "--secrets: tls: cert, key left out, as the VM's settings decide"} {
		if !strings.Contains(e.log.String(), want) {
			t.Errorf("no %q in\n%s", want, e.log)
		}
	}
}

// A byo install on a release offering no byo is refused by the mode's own rule, never as a file
// lacking a certificate.
func TestByoWithoutCertLeavesAReleaseWithoutByoToTheModesRefusal(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.r.Spec.Front.TLSModes = []string{"internal", Loopback}
	err := e.install(func(o *Options) {
		tlsDomains(o)
		o.TLS, o.Secrets = "byo", []byte("project: notes\nexport: true\nsecrets: {}\n")
	})
	if err == nil || !strings.Contains(err.Error(), "--tls byo: notes offers internal, none") {
		t.Errorf("%v", err)
	}
}

// An export over what `install --secrets` takes is refused naming its largest values; one at the
// limit is written and taken back.
func TestAnExportOverTheLimitIsRefused(t *testing.T) {
	t.Parallel()
	key, _ := age.GenerateX25519Identity()
	size := func(f *SecretsFile) int {
		raw, err := yaml.Marshal(f)
		if err != nil {
			t.Fatal(err)
		}
		return len(fmt.Sprintf("# %s's secrets, written by `%s secrets export`. `install --secrets` takes this file back, decrypted.\n", f.Project, "notes-stow")) + len(raw)
	}
	file := func(n int) *SecretsFile {
		return &SecretsFile{Project: "notes", Export: true, Secrets: map[string]string{"SESSION_SECRET": "s"},
			Given: &Given{Project: "notes", Inputs: map[string]string{"BIG": strings.Repeat("a", n), "SMALL": "b"}}}
	}
	n := maxSecretsFile - 200
	for range 5 {
		n += maxSecretsFile - size(file(n))
	}
	if size(file(n)) != maxSecretsFile {
		t.Fatalf("size %d", size(file(n)))
	}
	enc, err := encryptSecrets(file(n), "notes-stow", []string{key.Recipient().String()}, "the fix")
	if err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	plain := decrypt(t, enc, key)
	if len(plain) != maxSecretsFile {
		t.Fatalf("plain %d", len(plain))
	}
	e := newEnv(t)
	if _, err := e.installer(nil).readSecrets(plain); err != nil {
		t.Errorf("taken back: %v", err)
	}
	_, err = encryptSecrets(file(n+1), "notes-stow", []string{key.Recipient().String()}, "the fix")
	r, ok := Refusal(err)
	if !ok || !strings.Contains(r.Reason, fmt.Sprintf("the export comes to %d bytes, and `install --secrets` takes %d at most: its largest values are given input BIG (%d bytes), given input SMALL (1 bytes), secret SESSION_SECRET (1 bytes)", maxSecretsFile+1, maxSecretsFile, n+1)) ||
		r.Fix != "the fix" {
		t.Errorf("over: %v (fix %q)", err, r.Fix)
	}
}

// The fix of an export over the limit names the commands of its shape, as typed there.
func TestAnExportsShrinkFixIsItsShapes(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	docker := e.installer(func(o *Options) { o.Dir = "/srv/notes" }).exportShrink()
	for _, want := range []string{" --set-file KEY=PATH --dir /srv/notes`", " --dir /srv/notes` with --cert, --key", " provision --set KEY=VALUE --dir /srv/notes`"} {
		if !strings.Contains(docker, want) {
			t.Errorf("docker: no %q in %s", want, docker)
		}
	}
	vm := e.installer(func(o *Options) { o.Preloaded = true }).exportShrink()
	for _, want := range []string{"`sudo notes-stow install --set-file KEY=PATH`", "`sudo notes-stow install` with --cert", "`sudo notes-stow provision --set KEY=VALUE`"} {
		if !strings.Contains(vm, want) {
			t.Errorf("vm: no %q in %s", want, vm)
		}
	}
	k := e.installer(func(o *Options) { o.K8s = K8sOptions{Namespace: "ns", Release: "rel"} })
	k.kube = true
	kube := k.exportShrink()
	for _, want := range []string{"`notes-stow k8s upgrade --set-file KEY=PATH --namespace ns --release rel`", "`notes-stow k8s upgrade --set KEY=VALUE --namespace ns --release rel`", "`notes-stow k8s provision --set KEY=VALUE --namespace ns --release rel`"} {
		if !strings.Contains(kube, want) {
			t.Errorf("k8s: no %q in %s", want, kube)
		}
	}
	if strings.Contains(kube, "--cert") {
		t.Errorf("k8s names what it does not take: %s", kube)
	}
}

// largestValues names no empty value.
func TestLargestValuesSkipsEmptyOnes(t *testing.T) {
	t.Parallel()
	f := &SecretsFile{Secrets: map[string]string{"A": "xx", "E": ""}, Provision: map[string]string{"P": ""}, Given: &Given{TLS: &GivenTLS{ClientCA: "c"}}}
	if got := largestValues(f, 5); got != "secret A (2 bytes), given tls client_ca (1 bytes)" {
		t.Errorf("%s", got)
	}
}

// When the export's mode is left out and the domains pick one, an input of its given section
// that mode takes none of is left out, said, never refused.
func TestAnExportsInputIsFittedToTheModeTheDomainsPick(t *testing.T) {
	t.Parallel()
	// A loopback export beside --domains: an input asked in the loopback mode alone.
	e := newEnv(t)
	e.r.Spec.Inputs = append(e.r.Spec.Inputs, spec.Input{Key: "LOOP_ONLY", Prompt: "l", Optional: true, When: "loopback"})
	raw := []byte("project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: none}\ngiven:\n  project: notes\n  inputs: {LOOP_ONLY: x}\n")
	if err := e.install(func(o *Options) { tlsDomains(o); o.Secrets = raw }); err != nil {
		t.Fatalf("loopback beside domains: %v\n%s", err, e.log)
	}
	mode := get(e.readEnv(), "STOWAGE_TLS_MODE")
	if mode == Loopback || !strings.Contains(e.log.String(), "--secrets: LOOP_ONLY is no input of notes 1.0.0 in the "+mode+" TLS mode: left out") || get(e.readEnv(), "LOOP_ONLY") != "" {
		t.Errorf("mode %q\n%s", mode, e.log)
	}
	// On a terminal too, where the mode is decided with the form.
	e = newEnv(t)
	e.r.Spec.Inputs = append(e.r.Spec.Inputs, spec.Input{Key: "LOOP_ONLY", Prompt: "l", Optional: true, When: "loopback"})
	raw = []byte("project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: none}\ngiven:\n  project: notes\n  inputs: {LOOP_ONLY: x}\n")
	if err := e.install(func(o *Options) { tlsDomains(o); o.Secrets, o.Prompt = raw, &fakePrompter{} }); err != nil {
		t.Fatalf("on a terminal: %v\n%s", err, e.log)
	}
	if !strings.Contains(e.log.String(), "--secrets: LOOP_ONLY is no input of notes 1.0.0 in the ") {
		t.Errorf("on a terminal:\n%s", e.log)
	}
	// A mode the release no longer offers: the domains pick internal, which takes no ACME contact.
	e = newEnv(t)
	e.r.Spec.Front.TLSModes = []string{"internal", Loopback}
	raw = []byte("project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: acme}\ngiven:\n  project: notes\n  inputs: {" + ACMEEmailVar + ": ops@example.org}\n")
	if err := e.install(func(o *Options) { tlsDomains(o); o.Secrets = raw }); err != nil {
		t.Fatalf("no longer offered: %v\n%s", err, e.log)
	}
	if !strings.Contains(e.log.String(), "--secrets: "+ACMEEmailVar+" is no input of notes 1.0.0 in the internal TLS mode: left out") {
		t.Errorf("%s", e.log)
	}
}

// The export's client CA beside --client-ca is left out as --client-ca decides, whatever decided
// the mode.
func TestAnExportsClientCALeftOutNamesItsFlag(t *testing.T) {
	t.Parallel()
	e, clientCA := givenEnv(t)
	caPEM, _ := os.ReadFile(clientCA)
	raw, err := yaml.Marshal(&SecretsFile{Project: "notes", Export: true, Secrets: map[string]string{}, Front: &ExportFront{TLSMode: "internal"},
		Given: &Given{Project: "notes", TLS: &GivenTLS{ClientCA: string(caPEM)}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.install(func(o *Options) { tlsDomains(o); o.Secrets, o.ClientCA = raw, clientCA }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if !strings.Contains(e.log.String(), "--secrets: tls: client_ca left out, as --client-ca decides") {
		t.Errorf("%s", e.log)
	}
}

// An export's ACME directory or root a flag would refuse is left out, said; one whose mode the
// domains pick (the export's left out) is kept.
func TestAnExportsACMEDirectoryIsCheckedAndKeptForTheDomainsMode(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ front, want string }{
		"a plain URL": {"{tls_mode: acme, acme_ca: 'http://acme.example.org/dir'}", "--secrets: front: acme_ca left out: "},
		"no PEM root": {"{tls_mode: acme, acme_ca: 'https://acme.example.org/dir', acme_ca_root: nothing}", "--secrets: front: acme_ca_root left out: "},
	} {
		e := newEnv(t)
		if err := e.install(func(o *Options) {
			tlsDomains(o)
			o.Secrets = []byte("project: notes\nexport: true\nsecrets: {}\nfront: " + c.front + "\n")
		}); err != nil {
			t.Fatalf("%s: %v\n%s", name, err, e.log)
		}
		if !strings.Contains(e.log.String(), c.want) {
			t.Errorf("%s: %s", name, e.log)
		}
	}
	// The export's mode no longer offered: the domains pick acme, which takes its directory.
	e := newEnv(t)
	e.r.Spec.Front.TLSModes = []string{"acme", Loopback}
	if err := e.install(func(o *Options) {
		tlsDomains(o)
		o.Secrets = []byte("project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: dns-cloudflare, acme_ca: 'https://acme.example.org/dir'}\n")
	}); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if env := e.readEnv(); get(env, "STOWAGE_TLS_MODE") != "acme" || get(env, ACMECAVar) != "https://acme.example.org/dir" {
		t.Errorf("mode %q, CA %q\n%s", get(env, "STOWAGE_TLS_MODE"), get(env, ACMECAVar), e.log)
	}
}

// The export's ACME directory, kept while the mode was open, is taken back when the domains pick
// a mode that takes none, said, never refused as a flag would be.
func TestAnExportsACMEDirectoryIsTakenBackOutsideAnACMEMode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.r.Spec.Front.TLSModes = []string{"internal", Loopback}
	if err := e.install(func(o *Options) {
		tlsDomains(o)
		o.Secrets = []byte("project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: dns-cloudflare, acme_ca: 'https://acme.example.org/dir'}\n")
	}); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if env := e.readEnv(); get(env, ACMECAVar) != "" || !strings.Contains(e.log.String(), "--secrets: front: acme_ca left out: the internal mode takes no ACME directory") {
		t.Errorf("CA %q\n%s", get(env, ACMECAVar), e.log)
	}
}

// A certificate given by --cert picks byo, which the export's byo mode then is: not said left out.
func TestAnExportsByoModeBesideACertificateIsNotSaidLeftOut(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	cert, key := writeCert(t, time.Now().AddDate(1, 0, 0), "notes.example.com", "api.example.com")
	raw := []byte("project: notes\nexport: true\nsecrets: {}\nfront: {tls_mode: byo}\n")
	if err := e.install(func(o *Options) { tlsDomains(o); o.Secrets, o.Cert, o.Key = raw, cert, key }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if strings.Contains(e.log.String(), "tls_mode byo left out") {
		t.Errorf("%s", e.log)
	}
}

// fitExport gives the export's ACME directory in an acme mode and takes it back in another, as
// the form's way back to the mode decides again; said once in the run, however often it flips.
func TestFitExportTakesTheACMEDirectoryBack(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	in := e.installer(nil)
	in.exportACME = &ExportFront{TLSMode: "acme", ACMECA: "https://acme.example.org/dir", ACMECARoot: "root"}
	in.fitExport("acme")
	if in.O.ACMECA != "https://acme.example.org/dir" || in.O.ACMECARoot != exportACMERoot {
		t.Fatalf("acme: %q %q", in.O.ACMECA, in.O.ACMECARoot)
	}
	in.fitExport("internal")
	in.fitExport("acme")
	in.fitExport("internal")
	if in.O.ACMECA != "" || in.O.ACMECARoot != "" || strings.Count(e.log.String(), "acme_ca, acme_ca_root left out: the internal mode takes no ACME directory") != 1 {
		t.Errorf("internal: %q %q\n%s", in.O.ACMECA, in.O.ACMECARoot, e.log)
	}
}

// On a terminal, an input of the export the loopback mode left out comes back when the form goes
// back to the mode and an HTTPS one is chosen.
func TestTheFormsWayBackGivesTheExportsInputAgain(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.r.Spec.Inputs = append(e.r.Spec.Inputs, spec.Input{Key: "TLS_ONLY", Prompt: "t", Optional: true, When: "tls"})
	delete(e.vars, "ADMIN_EMAIL") // so the inputs' form is asked, and goes back
	raw := []byte("project: notes\nexport: true\nsecrets: {}\ngiven:\n  project: notes\n  inputs: {TLS_ONLY: kept}\n")
	p := &fakePrompter{}
	p.onAsk = func() {
		p.err = nil
		switch n := len(p.forms); {
		case n == 1:
			p.answers = map[string]string{"--tls": Loopback}
		case n == 2:
			p.err = ErrBack
		case n == 3:
			p.answers = map[string]string{"--tls": "internal"}
		case n > 8:
			p.err = errors.New("too many forms")
		default:
			p.answers = map[string]string{"ADMIN_EMAIL": "a@example.org", "APP_DOMAIN": "notes.example.com", "API_DOMAIN": "api.example.com"}
		}
	}
	if err := e.install(func(o *Options) { o.Secrets, o.Prompt = raw, p }); err != nil {
		t.Fatalf("%v\n%s", err, e.log)
	}
	if env := e.readEnv(); get(env, "STOWAGE_TLS_MODE") != "internal" || get(env, "TLS_ONLY") != "kept" ||
		strings.Count(e.log.String(), "--secrets: TLS_ONLY is no input of notes 1.0.0 in the none TLS mode: left out") != 1 {
		t.Errorf("mode %q, TLS_ONLY %q, %d forms\n%s", get(env, "STOWAGE_TLS_MODE"), get(env, "TLS_ONLY"), len(p.forms), e.log)
	}
}
