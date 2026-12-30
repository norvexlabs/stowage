package install

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/norvexlabs/stowage/internal/spec"
)

// Loopback is the TLS mode "none": plain HTTP, each route on its own port of a loopback address.
const Loopback = "none"

// ACMEEmailVar records the contact Let's Encrypt registers the front's account with.
const ACMEEmailVar = "STOWAGE_ACME_EMAIL"

// CloudflareTokenVar records the Cloudflare API token the front proves each domain with in the
// dns-cloudflare mode. The front's container is given it as CLOUDFLARE_API_TOKEN; the project's
// services and the provision hook are not (a stack that reads .env itself sees it).
const CloudflareTokenVar = "STOWAGE_CLOUDFLARE_API_TOKEN"

// TLSDir holds a byo certificate and key in the install directory.
const TLSDir = "tls"

var modeLabels = map[string]string{
	Loopback:         "Only on this machine: plain HTTP on a loopback address",
	"acme":           "HTTPS on your domains, certificates from Let's Encrypt",
	"dns-cloudflare": "HTTPS on your domains, Let's Encrypt through Cloudflare DNS",
	"byo":            "HTTPS on your domains, with your own certificate",
	"internal":       "HTTPS on your domains, certificates from a local CA browsers do not trust",
}

// domainKeys maps each route to the input holding its domain: the front's routes, and the L4
// routes it terminates TLS on.
func (in *Installer) domainKeys() map[string]string {
	out := map[string]string{}
	for _, d := range in.R.Spec.RouteDomains() {
		out[d.Route] = d.Input
	}
	return out
}

// domainGiven is the value this run gives the route domain input k: --set's (--domains' once
// applied), else the answers file's; ok reports that one was given. It is the one rule of "a
// domain was given" the mode, the VM's settings and a re-run's changes read.
func (in *Installer) domainGiven(k string) (v string, ok bool) {
	if v, ok = in.O.Set[k]; !ok {
		v, ok = in.O.Answers[k]
	}
	return v, ok
}

// applyDomains turns --domains route=host into the routes' domain inputs.
func (in *Installer) applyDomains() error {
	o := &in.O
	if !in.R.Spec.HasFront() {
		return in.frontFlags()
	}
	keys := in.domainKeys()
	by := map[string]string{} // input → the route --domains gave it for
	for _, route := range slices.Sorted(maps.Keys(o.Domains)) {
		host := o.Domains[route]
		k, ok := keys[route]
		if !ok {
			return fmt.Errorf("--domains: %q is no route (%s)", route, strings.Join(slices.Sorted(maps.Keys(keys)), ", "))
		}
		if other, given := by[k]; given && o.Domains[other] != host {
			return fmt.Errorf("--domains %s=%s and %s=%s disagree: both routes take their domain from %s", other, o.Domains[other], route, host, k)
		}
		by[k] = route
		if v, set := o.Set[k]; set && v != host {
			return fmt.Errorf("--domains %s=%s and --set %s=%s disagree", route, host, k, v)
		}
		if o.Set == nil {
			o.Set = map[string]string{}
		}
		o.Set[k] = host
	}
	return nil
}

// mode decides how the front serves: --tls; else byo for --cert or --key; else HTTPS (acme when
// offered) when a domain was given by --domains, --set or the answers file — or, with no terminal
// and no loopback mode offered, by the environment: nothing is published on an exported variable
// alone; else the operator's choice when there is a terminal; else loopback.
// asked reports that the operator chose, so the form may go back to that choice.
func (in *Installer) mode(ctx context.Context, prev string) (mode string, asked bool, err error) {
	if !in.R.Spec.HasFront() {
		return "", false, in.frontFlags()
	}
	o, offered := &in.O, in.R.Spec.Front.TLSModes
	if in.remote {
		offered = in.createModes()
		if len(offered) == 0 {
			return "", false, in.noCreateMode()
		}
	}
	if len(offered) == 0 {
		return "", false, fmt.Errorf("%s offers no TLS mode", in.R.Spec.Name)
	}
	domainGiven := false
	for _, k := range in.domainKeys() {
		_, given := in.domainGiven(k)
		// The environment counts only where loopback is not offered: a variable exported for
		// something else must not publish the stack.
		env := in.inputEnv(k) != "" && o.Prompt == nil && !slices.Contains(offered, Loopback)
		domainGiven = domainGiven || given || env
	}
	switch {
	case o.TLS != "":
		mode = o.TLS
	case o.Cert != "" || o.Key != "":
		mode = "byo"
	case domainGiven:
		if mode = domainMode(offered); mode == "" {
			return "", false, fmt.Errorf("a domain was given, but this installer serves %s over no HTTPS mode (it offers %s)", in.R.Spec.Name, strings.Join(offered, ", "))
		}
	case o.Prompt != nil && len(offered) > 1:
		var choices []Choice
		for _, m := range offered {
			choices = append(choices, Choice{m, modeLabels[m]})
		}
		def := cmpFirst(offered, Loopback, func(string) bool { return true })
		a, err := o.Prompt.Ask(ctx, Form{
			Questions: []Question{{Title: "How is it served", Key: "--tls", Choices: choices}},
			Defaults:  func(map[string]string) map[string]string { return map[string]string{"--tls": def} },
			Answers:   map[string]string{"--tls": prev},
		})
		if err != nil {
			return "", false, err
		}
		mode, asked = a["--tls"], true
		if mode == "" {
			mode = def
		}
	case slices.Contains(offered, Loopback):
		mode = Loopback
	case o.Prompt != nil && len(offered) == 1:
		mode = offered[0] // its domains are asked
	default:
		return "", false, fmt.Errorf("%s is served over HTTPS only: give --domains (%s)", in.R.Spec.Name, strings.Join(in.R.Spec.Front.RouteNames(), ", "))
	}
	if !slices.Contains(offered, mode) {
		return "", false, fmt.Errorf("--tls %s: %s offers %s", mode, in.R.Spec.Name, strings.Join(offered, ", "))
	}
	if mode == Loopback && domainGiven {
		return "", false, errors.New("a domain was given: loopback mode serves no domain")
	}
	if (o.Cert != "" || o.Key != "") && mode != "byo" {
		return "", false, fmt.Errorf("--cert and --key are for --tls byo, not %s", mode)
	}
	if err := in.caFlag(mode); err != nil {
		return "", false, err
	}
	return mode, asked, nil
}

// caFlag refuses --ca outside byo, and for a project that publishes no CA.
func (in *Installer) caFlag(mode string) error {
	switch {
	case in.O.CA == "":
		return nil
	case in.R.Spec.Front.PublishCA == nil:
		return fmt.Errorf("--ca: %s publishes no CA to its services", in.R.Spec.Name)
	case mode != "byo":
		return fmt.Errorf("--ca is for --tls byo, not %s", mode)
	}
	return nil
}

// frontFlags refuses, for a project without a front, the flags only a front takes: its TLS mode,
// certificate, domains, ports and loopback address.
func (in *Installer) frontFlags() error {
	o := &in.O
	var given []string
	for _, f := range []struct {
		flag string
		set  bool
	}{
		{"--tls", o.TLS != ""}, {"--cert", o.Cert != ""}, {"--key", o.Key != ""}, {"--ca", o.CA != ""}, {"--client-ca", o.ClientCA != ""},
		{"--acme-ca", o.ACMECA != ""}, {"--acme-ca-root", o.ACMECARoot != ""},
		{"--domains", len(o.Domains) > 0}, {"--http-port", o.HTTPPort != 0}, {"--https-port", o.HTTPSPort != 0},
		{"--ports", len(o.Ports) > 0}, {"--address", o.Address != ""},
	} {
		if f.set {
			given = append(given, f.flag)
		}
	}
	if len(given) > 0 {
		return fmt.Errorf("%s has no front: %s set how a front serves, and its L4 routes are its only way in", in.R.Spec.Name, strings.Join(given, ", "))
	}
	return nil
}

// remoteModes are the modes of offered a VM created from afar can take: it is reached over its
// network (no loopback), and its cloud-config carries no private key (no byo).
func remoteModes(offered []string) []string {
	return slices.DeleteFunc(slices.Clone(offered), func(m string) bool { return m == Loopback || m == "byo" })
}

// createModes are the modes `vm create` can take: remoteModes, and byo once its certificate is
// asked for by --tls or named, as its key then goes over the pinned SSH channel.
func (in *Installer) createModes() []string {
	o, offered := &in.O, in.R.Spec.Front.TLSModes
	if slices.Contains(offered, "byo") && (o.TLS == "byo" || o.Cert != "" || o.Key != "") {
		return slices.DeleteFunc(slices.Clone(offered), func(m string) bool { return m == Loopback })
	}
	return remoteModes(offered)
}

// noCreateMode is the refusal of a project whose front offers `vm create` no mode, naming the fix.
func (in *Installer) noCreateMode() error {
	fix := ""
	switch {
	case slices.Contains(in.R.Spec.Front.TLSModes, "byo") && in.seeding:
		fix = ": give --tls byo, whose first install waits for the certificate, given over SSH once the VM answers"
	case slices.Contains(in.R.Spec.Front.TLSModes, "byo"):
		fix = ": give --cert and --key, whose key goes over SSH once the VM answers"
	}
	return refuse(strings.TrimPrefix(fix, ": "), "%s offers no TLS mode a VM can be created with: %s (loopback is not reached from outside the VM, and byo's key never goes in its cloud-config)%s", in.R.Spec.Name, strings.Join(in.R.Spec.Front.TLSModes, ", "), fix)
}

// domainMode is the mode a domain given without --tls picks: acme when offered, else the first
// HTTPS mode offered; "" when there is none.
func domainMode(offered []string) string {
	return cmpFirst(offered, "acme", func(m string) bool { return m != Loopback })
}

// cmpFirst returns want when offered holds it, else the first offered mode ok accepts.
func cmpFirst(offered []string, want string, ok func(string) bool) string {
	if slices.Contains(offered, want) {
		return want
	}
	for _, m := range offered {
		if ok(m) {
			return m
		}
	}
	return ""
}

// byoCert is the operator's certificate and key, checked as a pair, and the CA it chains to when
// one was given.
type byoCert struct {
	cert, key, ca []byte
	leaf          *x509.Certificate
}

// loadCert reads --cert and --key, asking for the paths nothing gave. The form checks each file as
// it is asked, and opens again, saying why, when the two are not a pair.
func (in *Installer) loadCert(ctx context.Context) (*byoCert, error) {
	o := &in.O
	if (o.Cert == "") != (o.Key == "") || (o.Cert == "" && o.Prompt == nil) {
		return nil, errors.New("--tls byo needs --cert FILE and --key FILE: the certificate chain and its private key, PEM")
	}
	if o.Cert != "" {
		c, err := o.readPair(o.Cert, o.Key)
		if err != nil {
			return nil, fmt.Errorf("--cert and --key: %w", err)
		}
		return c, in.checkChain(c)
	}
	// What the form asks stays this run's, never a flag: going back to the mode asks it again.
	f := Form{
		Questions: []Question{
			{Title: "Certificate chain (PEM file)", Key: "--cert", Required: true, Check: func(v string) error {
				_, _, err := readLeaf(expandHome(v))
				return err
			}},
			{Title: "Its private key (PEM file)", Key: "--key", Required: true, Check: func(v string) error {
				raw, err := os.ReadFile(expandHome(v))
				if err == nil && !strings.Contains(string(raw), "PRIVATE KEY-----") {
					err = fmt.Errorf("%s holds no PEM private key", v)
				}
				return err
			}},
		},
		Defaults: func(map[string]string) map[string]string { return nil },
	}
	for {
		a, err := o.Prompt.Ask(ctx, f)
		if err != nil {
			return nil, err
		}
		c, err := readPair(expandHome(a["--cert"]), expandHome(a["--key"]))
		if err == nil {
			err = in.checkChain(c)
		}
		if err == nil {
			return c, nil
		}
		f.Answers, f.Note = a, fmt.Sprintf("These two files are not a certificate and its key (%v): change either.", err)
	}
}

// checkChain checks a byo certificate's chain: to --ca when given, else to the host's trusted CAs.
func (in *Installer) checkChain(c *byoCert) error {
	if in.O.CA != "" && in.O.CA != noCA {
		if err := in.readCA(c); err != nil {
			return err
		}
	} else if err := in.chainComplete(c); err != nil {
		return fmt.Errorf("--cert: %w", err)
	}
	in.warnByoChain(c)
	return nil
}

// noCA is --ca's value that publishes no CA: a re-run moving a byo install to a certificate of a
// public CA.
const noCA = "none"

// readCA reads --ca, when given, into c: PEM certificates, one of which c's chain ends at.
func (in *Installer) readCA(c *byoCert) error {
	if in.O.CA == "" || in.O.CA == noCA {
		return nil
	}
	raw, err := in.O.readPEM(in.O.CA)
	if err != nil {
		return fmt.Errorf("--ca: %w", err)
	}
	if err := chainsTo(c, raw); err != nil {
		return fmt.Errorf("--ca: %w", err)
	}
	c.ca = raw
	return nil
}

// chainsTo checks that c's chain ends at one of the PEM certificates ca holds.
func chainsTo(c *byoCert, ca []byte) error {
	roots, inter := x509.NewCertPool(), x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		return errors.New("it holds no PEM certificate")
	}
	inter.AppendCertsFromPEM(c.cert)
	if _, err := c.leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
		return fmt.Errorf("the certificate does not chain to it: %w", err)
	}
	return nil
}

// readLeaf reads a PEM certificate chain and returns it and its first certificate, refused when
// expired.
func readLeaf(path string) ([]byte, *x509.Certificate, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	return leafFrom(path, raw)
}

// leafFrom returns the PEM certificate chain raw, read from name, and its first certificate,
// refused when expired.
func leafFrom(path string, raw []byte) ([]byte, *x509.Certificate, error) {
	b, _ := pem.Decode(raw)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, nil, fmt.Errorf("%s holds no PEM certificate", path)
	}
	leaf, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, nil, err
	}
	if time.Now().After(leaf.NotAfter) {
		return nil, nil, fmt.Errorf("the certificate expired on %s", leaf.NotAfter.Format(time.DateOnly))
	}
	return raw, leaf, nil
}

// readPair reads a certificate chain and its private key, checked as a pair.
func readPair(certPath, keyPath string) (*byoCert, error) {
	return (&Options{}).readPair(certPath, keyPath)
}

// readPair is readPair over what the options' TLS flags name: a Given's PEM, else the files.
func (o *Options) readPair(certPath, keyPath string) (*byoCert, error) {
	raw, err := o.readPEM(certPath)
	if err != nil {
		return nil, err
	}
	cert, leaf, err := leafFrom(certPath, raw)
	if err != nil {
		return nil, err
	}
	key, err := o.readPEM(keyPath)
	if err != nil {
		return nil, err
	}
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return nil, err
	}
	return &byoCert{cert: cert, key: key, leaf: leaf}, nil
}

// writeCert copies a byo certificate and key into a tls/ directory this run creates, readable by
// the owner only (each start copies them into the front's volume: prepareFront); a failure
// removes it again.
func (in *Installer) writeCert() (err error) {
	if in.byo == nil {
		return nil
	}
	dir := in.path(TLSDir)
	if err := os.Mkdir(dir, 0o700); err != nil { // tlsFree refused one already there
		return err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(dir)
		}
	}()
	if err := writeCertFiles(dir, in.byo); err != nil {
		return err
	}
	in.O.logf("copied the certificate into %s", dir)
	return nil
}

// writeCertFiles writes c into dir, readable by the owner only: cert.pem, key.pem, and ca.pem when
// c has a CA (removed when it has none).
func writeCertFiles(dir string, c *byoCert) error {
	for name, data := range map[string][]byte{"cert.pem": c.cert, "key.pem": c.key, "ca.pem": c.ca} {
		p := filepath.Join(dir, name)
		if data == nil {
			if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := writeFile(p, data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// writeFile writes a file; tests replace it to fail a write.
var writeFile = os.WriteFile

// tlsFree refuses, for a byo install, a directory that already holds a tls/: the install copies
// the certificate there and owns it.
func (in *Installer) tlsFree(mode string) error {
	if mode != "byo" {
		return nil
	}
	if _, err := os.Lstat(in.path(TLSDir)); err == nil {
		return refuse(in.fixOn("move "+TLSDir+"/ away, or choose another --dir", "move "+TLSDir+"/ away"), "%s already holds a %s/, where the install copies its certificate: move it (keep --cert and --key elsewhere)%s", in.O.Dir, TLSDir, in.fixOn(" or choose another --dir", ""))
	}
	return nil
}

var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// checkDomain accepts a lowercase DNS name of two labels or more whose last label is not all
// digits (no IP address): the front routes by it and it is spliced into the Caddyfile.
func checkDomain(v string) error {
	labels := strings.Split(v, ".")
	if len(v) > 253 || len(labels) < 2 {
		return fmt.Errorf("%q is not a domain name (lowercase, like app.example.com)", v)
	}
	for _, l := range labels {
		if !hostLabel.MatchString(l) {
			return fmt.Errorf("%q is not a domain name (lowercase, like app.example.com)", v)
		}
	}
	if _, err := strconv.Atoi(labels[len(labels)-1]); err == nil {
		return fmt.Errorf("%q is an address, not a domain name", v)
	}
	return nil
}

var emailRe = regexp.MustCompile(`^[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)

// checkEmail accepts no address, or one the Caddyfile carries as is.
func checkEmail(v string) error {
	if v != "" && !emailRe.MatchString(v) {
		return fmt.Errorf("%q is not an email address", v)
	}
	return nil
}

// domainCheck checks a route's domain, and that a byo certificate covers it.
func (in *Installer) domainCheck(v string) error {
	if err := checkDomain(v); err != nil {
		return err
	}
	if in.byo != nil {
		if err := in.byo.leaf.VerifyHostname(v); err != nil {
			return fmt.Errorf("the certificate does not cover %s", v)
		}
	}
	return nil
}

// The token forms the front's Cloudflare plugin accepts: a classic API token, or a user (cfut_) or
// account (cfat_) one. The plugin refuses any other, and its error prints the token.
var cloudflareTokens = []*regexp.Regexp{
	regexp.MustCompile(`^[A-Za-z0-9_-]{35,50}$`),
	regexp.MustCompile(`^cf(ut|at)_[A-Za-z0-9_-]{32,256}$`),
}

// checkCloudflareToken accepts a token the front's plugin accepts.
func checkCloudflareToken(v string) error {
	for _, re := range cloudflareTokens {
		if re.MatchString(v) {
			return nil
		}
	}
	return errors.New("this is not a Cloudflare API token (35 to 50 letters, digits, - or _; or cfut_ / cfat_ and at least 32 more)")
}

// frontInputs are the inputs a TLS mode adds before the project's: each route's domain the
// project does not declare as an input itself, then the ACME contact, then the Cloudflare token.
func (in *Installer) frontInputs(mode string) []input {
	if mode == Loopback {
		return nil
	}
	// One input per domain, which the routes sharing it name.
	var out []input
	keys, routes := in.R.Spec.DomainGroups()
	for _, k := range keys {
		if _, ok := in.R.Spec.Input(k); !ok {
			out = append(out, input{spec.Input{Key: k, Required: true}, in.domainCheck, true})
		}
	}
	for i := range out {
		out[i].Prompt = "Domain for " + strings.Join(routes[out[i].Key], ", ")
	}
	for _, t := range tlsModeInputs {
		if slices.Contains(t.modes, mode) {
			out = append(out, input{t.Input, t.check, false})
		}
	}
	return out
}

// tlsModeInput is an input Stowage adds to the project's in the TLS modes it names.
type tlsModeInput struct {
	spec.Input
	check func(string) error
	modes []string
}

// tlsModeInputs are the inputs the TLS modes add after the routes' domains, in the form's order;
// describe lists them (tls_inputs) from this table too.
var tlsModeInputs = []tlsModeInput{
	{spec.Input{Key: ACMEEmailVar, Prompt: "Email Let's Encrypt writes to before a certificate expires (optional)"}, checkEmail, []string{"acme", "dns-cloudflare"}},
	{spec.Input{Key: CloudflareTokenVar, Prompt: "Cloudflare API token (Zone DNS Edit on each domain's zone)", Required: true, Secret: true}, checkCloudflareToken, []string{"dns-cloudflare"}},
}

// publicHTTPSPort is the HTTPS port clients reach: with acme always 443, which its challenge
// needs public (moved host ports sit behind a forward); otherwise — dns-cloudflare's DNS challenge
// needs no port — the host port.
func publicHTTPSPort(mode, hostPort string) string {
	if mode == "acme" {
		return "443"
	}
	return hostPort
}

const hsts = `header Strict-Transport-Security "max-age=31536000; includeSubDomains"`

// hstsOwn is the HSTS header binding a route's own name alone, for a front with
// hsts_subdomains: false.
const hstsOwn = `header Strict-Transport-Security "max-age=31536000"`

// hstsHeader is the HSTS header f's sites send.
func hstsHeader(f spec.Front) string {
	if f.HSTSIncludesSubdomains() {
		return hsts
	}
	return hstsOwn
}

// tlsCaddyfile serves each route on its domain over HTTPS, with one certificate source and no
// fallback: a failed issuance shows, rather than an untrusted certificate. dns-cloudflare proves
// each domain to Let's Encrypt through Cloudflare's DNS, with the token from the front's
// environment; acme gives both modes' issuer its contact, and another ACME directory than Let's
// Encrypt's with the root its TLS chains to. HSTS is sent except
// with the local CA, which browsers do not trust, covering the names under each domain unless the
// front says otherwise (hsts_subdomains). The front listens on 80 and 443 in its
// container, whatever host ports publish them; its redirects to HTTPS name the public port. Routes
// of one domain are one site, told apart by their paths. A route with client_auth requires a
// client certificate chaining to the install's client CA (clientCA: one was given), and refuses
// everyone while none was.
func tlsCaddyfile(f spec.Front, l4 []spec.L4Route, mode string, domains map[string]string, acme acmeIssuer, httpsPort string, clientCA bool, get func(string) string, logins map[string]login) string {
	public := publicHTTPSPort(mode, httpsPort)
	var b strings.Builder
	b.WriteString("# Written by the installer from the project's front routes; rewritten on every run.\n")
	// HTTP/1.1 and HTTP/2 only: HTTP/3 would need UDP published, probed and forwarded too.
	fmt.Fprintf(&b, "{\n\tadmin off\n\tpersist_config off\n\thttp_port 80\n\thttps_port 443\n\tservers {\n\t\tprotocols h1 h2\n\t}\n")
	switch mode {
	case "acme", "dns-cloudflare":
		if _, https := frontServed(f, l4, mode); mode == "acme" && !https {
			// The front publishes HTTP alone (frontServed): the TLS-ALPN challenge, on HTTPS,
			// would fail before HTTP-01 is tried.
			b.WriteString("\tcert_issuer acme {\n\t\tdisable_tlsalpn_challenge\n\t}\n")
		} else if mode == "acme" {
			b.WriteString("\tcert_issuer acme\n")
		} else {
			b.WriteString("\tcert_issuer acme {\n\t\tdns cloudflare {env.CLOUDFLARE_API_TOKEN}\n\t}\n")
		}
		if acme.Email != "" {
			fmt.Fprintf(&b, "\temail %s\n", acme.Email)
		}
		// Another directory than Let's Encrypt's, and the root its TLS chains to: global options,
		// which fill in the cert_issuer above (its CA and trusted roots).
		if acme.CA != "" {
			fmt.Fprintf(&b, "\tacme_ca %s\n", acme.CA)
			if acme.Root {
				fmt.Fprintf(&b, "\tacme_ca_root %s\n", acmeRootPath)
			}
		}
	case "internal":
		// The local CA's root is published (publish_ca), never put in the front's own trust
		// store: its root is read-only and its user no root. The internal issuer for every
		// certificate, signing with the root itself when the snippet beside a P-384 root
		// (localSignSnippet) is there.
		fmt.Fprintf(&b, "\tcert_issuer internal {\n\t\timport %s\n\t}\n\tskip_install_trust\n", localSignGlob)
	}
	layer4(&b, l4, get, func(r spec.L4Route) string { return domains[r.Name] }, public, clientCA, true)
	b.WriteString("}\n")
	// One site per domain, in the order of its first route.
	var order []string
	sites := map[string][]indexed{}
	for i, r := range f.Routes {
		d := domains[r.Name]
		if _, ok := sites[d]; !ok {
			order = append(order, d)
		}
		sites[d] = append(sites[d], indexed{i, r})
	}
	for _, d := range order {
		routes := sites[d]
		var names []string
		for _, x := range routes {
			names = append(names, x.r.Name)
		}
		// On the stack's network the domain names the front itself (frontCompose's aliases), which
		// a service dials at the URL's port: the front serves the site there too.
		addrs := d
		if public != "443" {
			addrs += ", " + d + ":" + public
		}
		fmt.Fprintf(&b, "\n# %s\n%s {\n", strings.Join(names, ", "), addrs)
		// A client certificate is asked for a whole site: a route asking for one has its domain
		// alone (routeDomains).
		auth := len(routes) == 1 && routes[0].r.ClientAuth
		siteTLS(&b, mode, auth && clientCA)
		if mode != "internal" {
			fmt.Fprintf(&b, "\t%s\n", hstsHeader(f))
		}
		serveRoutes(&b, routes, func(b *strings.Builder, r spec.Route) {
			// A route asking for a certificate on a site it shares refuses everyone, as the site
			// asks none.
			if r.ClientAuth && (!clientCA || !auth) {
				b.WriteString("\trespond 403\n")
			} else {
				routeBody(b, r, get, logins)
			}
		})
		b.WriteString("}\n")
		// Caddy's own redirect leaves out the port it listens on: a public port other than 443 is
		// named here.
		if public != "443" {
			fmt.Fprintf(&b, "http://%s {\n\tredir https://%s:%s{uri} 308\n}\n", d, d, public)
		}
	}
	// A domain only L4 routes terminate TLS for is a site of its own, which serves nothing over
	// HTTPS: it makes Caddy obtain, renew and hold its certificate as a route's (its ACME
	// challenges on the front's ports, byo's files loaded), which the layer4 TLS handler serves.
	var l4Order []string
	l4Names := map[string][]string{}
	for _, r := range l4 {
		d := domains[r.Name]
		if !r.Terminated() || d == "" || sites[d] != nil {
			continue
		}
		if l4Names[d] == nil {
			l4Order = append(l4Order, d)
		}
		l4Names[d] = append(l4Names[d], r.Name)
	}
	for _, d := range l4Order {
		fmt.Fprintf(&b, "\n# the L4 routes %s' certificate\n%s {\n", strings.Join(l4Names[d], ", "), d)
		siteTLS(&b, mode, false)
		b.WriteString("\trespond 404\n}\n")
	}
	return b.String()
}

// frontCurves are the key exchanges the front's TLS offers: Caddy's default three (the X25519 +
// ML-KEM-768 hybrid, X25519, P-256), which must all stay (a client offering only one of them is
// refused without it), and P-384 for a client held to CNSA's curve. Go picks among them in its
// own order (post-quantum first), whatever the order here. Each is a name Caddy's curves
// accepts: it refuses one it does not know, and the front then does not start.
const frontCurves = "x25519mlkem768 x25519 secp256r1 secp384r1"

// siteTLS writes a site's tls directive: byo's certificate files, the key exchanges, and the
// client certificate when auth. The site's certificate keeps its source (the global issuer, or
// byo's files) and Caddy's key type: a P-384 leaf would refuse a TLS 1.2 client offering P-256
// alone, whose curves bound the certificate's too.
func siteTLS(b *strings.Builder, mode string, auth bool) {
	b.WriteString("\ttls ")
	if mode == "byo" {
		fmt.Fprintf(b, "%[1]s/cert.pem %[1]s/key.pem ", frontTLS)
	}
	fmt.Fprintf(b, "{\n\t\tcurves %s\n", frontCurves)
	if auth {
		b.WriteString(clientAuth)
	}
	b.WriteString("\t}\n")
}

// l4Closed is why the front closes an L4 route it terminates TLS on to every source, "" when it
// serves it: its allowlist given and empty; a client certificate asked with no domain (loopback
// mode's plain TCP carries none) or no client CA; in a TLS mode, no domain. layer4 and the route's
// status line both read it, so what status says is what the front does.
func l4Closed(r spec.L4Route, get func(string) string, domain string, clientCA, tls bool) string {
	switch {
	case tls && r.AllowInput != "" && len(splitSources(get(r.AllowInput))) == 0:
		return r.AllowInput + " is empty"
	case r.TLS.ClientAuth && !tls:
		return "it asks for a client certificate, which loopback mode's plain TCP carries none of"
	case tls && domain == "":
		return "its domain " + r.TLS.DomainInput + " is empty"
	case r.TLS.ClientAuth && !clientCA:
		return "it asks for a client certificate, and the install holds no client CA (--client-ca)"
	}
	return ""
}

// layer4 writes the global layer4 block serving the L4 routes the front terminates TLS on, each
// on its port in the front's container (spec.FrontL4Port, by its index among l4), and in a TLS mode on
// the one its clients dial where the front can (spec.FrontL4Inside; public, the HTTPS port they reach): a source its allowlist does not hold is closed before any
// handshake (everyone while the list is empty); then, given a domain (a TLS mode), TLS with the
// certificate Caddy holds for it — a client sending no server name given it too — and a client
// certificate chaining to the install's client CA when the route asks one (everyone closed while
// none was given); then the plaintext stream to the upstream. Without a domain (loopback mode) the
// stream passes as it is, and a route asking for a client certificate closes everyone: plain TCP
// carries none. Nothing is written without such a route.
func layer4(b *strings.Builder, l4 []spec.L4Route, get func(string) string, domain func(spec.L4Route) string, public string, clientCA, tls bool) {
	if !slices.ContainsFunc(l4, spec.L4Route.Terminated) {
		return
	}
	b.WriteString("\tlayer4 {\n")
	for i, r := range l4 {
		if !r.Terminated() {
			continue
		}
		d := domain(r)
		fmt.Fprintf(b, "\t\t# %s, host port %d\n\t\t:%d", r.Name, r.Port, spec.FrontL4Port(i))
		if tls && spec.FrontL4Inside(l4, i, public) {
			// The port the stack's services dial by the domain, which names the front there.
			fmt.Fprintf(b, " :%d", r.Port)
		}
		b.WriteString(" {\n")
		// In loopback mode the route takes no allowlist: it is published on the loopback address
		// alone, and the front would see every client as the stack network's gateway.
		var sources []string
		if tls {
			sources = splitSources(get(r.AllowInput))
		}
		// In a TLS mode a route without its domain is closed, never served in the clear.
		switch {
		case l4Closed(r, get, d, clientCA, tls) != "":
			b.WriteString("\t\t\troute {\n\t\t\t\tclose\n\t\t\t}\n\t\t}\n")
			continue
		case len(sources) > 0:
			fmt.Fprintf(b, "\t\t\t@stowage_allowed remote_ip %s\n\t\t\troute @stowage_allowed {\n", strings.Join(sources, " "))
		default:
			b.WriteString("\t\t\troute {\n")
		}
		if d != "" {
			fmt.Fprintf(b, "\t\t\t\ttls {\n\t\t\t\t\tconnection_policy {\n\t\t\t\t\t\tdefault_sni %s\n", d)
			// The stream is the upstream's: the front selects its declared protocols alone, and none
			// without (Caddy's default, h2 and http/1.1, would answer for an upstream it never asked).
			alpn := r.TLS.ALPN
			if len(alpn) == 0 {
				alpn = []string{noALPNMark}
			}
			fmt.Fprintf(b, "\t\t\t\t\t\talpn %s\n\t\t\t\t\t\tcurves %s\n", strings.Join(alpn, " "), frontCurves)
			if r.TLS.ClientAuth {
				fmt.Fprintf(b, "\t\t\t\t\t\tclient_auth {\n\t\t\t\t\t\t\tmode require_and_verify\n\t\t\t\t\t\t\ttrust_pool file %s\n\t\t\t\t\t\t}\n", clientCAPath)
			}
			b.WriteString("\t\t\t\t\t}\n\t\t\t\t}\n")
		}
		fmt.Fprintf(b, "\t\t\t\tproxy %s\n\t\t\t}\n\t\t}\n", r.Upstream)
	}
	b.WriteString("\t}\n")
}

// clientAuthRoutes are the names of the routes asking for a client certificate the install's
// client CA issued: the front's, then the L4 routes it terminates TLS on.
func clientAuthRoutes(s *spec.Spec) []string {
	var names []string
	for _, r := range s.Front.Routes {
		if r.ClientAuth {
			names = append(names, r.Name)
		}
	}
	for _, r := range s.L4.Routes {
		if r.Terminated() && r.TLS.ClientAuth {
			names = append(names, r.Name)
		}
	}
	return names
}

// readClientCA reads --client-ca: nil when it was not given or is none (which removes the
// install's), else the file's CA certificates.
func (in *Installer) readClientCA() ([]byte, error) {
	v := in.O.ClientCA
	switch {
	case v == "":
		return nil, nil
	case len(clientAuthRoutes(in.R.Spec)) == 0:
		return nil, fmt.Errorf("--client-ca: no route of %s asks for a client certificate (client_auth)", in.R.Spec.Name)
	case v == noCA:
		return nil, nil
	}
	raw, err := in.O.readPEM(v)
	if err != nil {
		return nil, fmt.Errorf("--client-ca: %w", err)
	}
	certs, err := clientCAs(raw)
	if err != nil {
		return nil, fmt.Errorf("--client-ca %s: %w", v, err)
	}
	if w := clientCAWarning(pemCerts(certs)); w != "" {
		in.O.logf("warning: --client-ca: %s", w)
	}
	return certs, nil
}

// clientCAs are the PEM CA certificates raw holds, one at least, encoded again: a private key
// given by mistake is refused, and no text around the blocks is ever copied into the install.
func clientCAs(raw []byte) ([]byte, error) {
	var out bytes.Buffer
	for rest := raw; len(bytes.TrimSpace(rest)) > 0; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		switch {
		case b == nil:
			if out.Len() == 0 {
				return nil, errors.New("holds no PEM certificate")
			}
			return nil, errors.New("holds text after its certificates")
		case b.Type != "CERTIFICATE":
			return nil, fmt.Errorf("holds a %s: CA certificates alone are expected", b.Type)
		}
		c, err := x509.ParseCertificate(b.Bytes)
		if err != nil {
			return nil, err
		}
		if !c.IsCA {
			return nil, fmt.Errorf("%q is not a CA certificate", c.Subject.String())
		}
		if err := pem.Encode(&out, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}); err != nil {
			return nil, err
		}
	}
	if out.Len() == 0 {
		return nil, errors.New("holds no certificate")
	}
	return out.Bytes(), nil
}

// writeClientCA puts --client-ca's CA in the install (raw), or removes the install's (none), and
// says which routes refuse everyone in mode: all of them in loopback mode, which carries no
// client certificate, and in a TLS mode while the install holds no client CA.
func (in *Installer) writeClientCA(raw []byte, mode string) error {
	switch {
	case raw != nil:
		// 0755 whatever the umask: the front reads it as a user of its own.
		if err := os.MkdirAll(in.path(ClientCADir), 0o755); err != nil {
			return err
		}
		if err := os.Chmod(in.path(ClientCADir), 0o755); err != nil {
			return err
		}
		if err := writeAtomic(in.path(ClientCAFile), bytes.NewReader(raw), 0o644, nil); err != nil {
			return err
		}
		in.O.logf("copied the client CA into %s", in.path(ClientCAFile))
	case in.O.ClientCA == noCA:
		if err := os.RemoveAll(in.path(ClientCADir)); err != nil {
			return err
		}
	}
	routes := clientAuthRoutes(in.R.Spec)
	switch {
	case len(routes) == 0:
	case mode == Loopback:
		in.O.logf("%s refuse(s) everyone in loopback mode: plain HTTP or TCP carries no client certificate", strings.Join(routes, ", "))
	case !fileExists(in.path(ClientCAFile)):
		in.O.logf("%s refuse(s) everyone until --client-ca FILE gives the CA their client certificates chain to", strings.Join(routes, ", "))
	}
	return nil
}
