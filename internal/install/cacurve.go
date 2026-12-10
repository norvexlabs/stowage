package install

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/norvexlabs/stowage/internal/spec"
)

// distrustedCACurves are the curves of a CA key that clients stop trusting: Windows distrusts a
// root with such a key from distrustRootsOn, and Chrome, Edge and WebView2 refuse a TLS server
// chain holding such a CA key from distrustChainsOn. A leaf's own curve is not concerned.
var distrustedCACurves = []elliptic.Curve{elliptic.P256()}

const (
	distrustRootsOn  = "2027-02-23"
	distrustChainsOn = "2027-03-15"
)

// distrustedCAs is the names of the certificates of certs whose key is on a distrusted curve, each
// once, in order.
func distrustedCAs(certs []*x509.Certificate) []string {
	var names []string
	for _, c := range certs {
		k, ok := c.PublicKey.(*ecdsa.PublicKey)
		if !ok || !slices.Contains(distrustedCACurves, k.Curve) {
			continue
		}
		name := cmp.Or(c.Subject.CommonName, c.Subject.String())
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// pemCerts is the certificates raw holds, PEM; a block that is no certificate, or does not parse,
// is passed over.
func pemCerts(raw []byte) []*x509.Certificate {
	var out []*x509.Certificate
	for rest := raw; ; {
		var b *pem.Block
		if b, rest = pem.Decode(rest); b == nil {
			return out
		}
		if b.Type != "CERTIFICATE" {
			continue
		}
		if c, err := x509.ParseCertificate(b.Bytes); err == nil {
			out = append(out, c)
		}
	}
}

// chainWarning is the warning for the CAs of a TLS server chain (an intermediate it serves, or the
// root it ends at) whose key is on a distrusted curve, fix the way to serve another; "" when none.
func chainWarning(cas []*x509.Certificate, fix string) string {
	names := distrustedCAs(cas)
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("the TLS chain holds %s, a CA with a P-256 key: Windows distrusts such roots from %s, and Chrome, Edge and WebView2 refuse such a chain from %s; %s",
		quoteAll(names), distrustRootsOn, distrustChainsOn, fix)
}

// clientCAWarning is the warning for the client CA's certificates whose key is on a distrusted
// curve; "" when none. No browser date applies to client certificates: the warning is policy.
func clientCAWarning(cas []*x509.Certificate) string {
	names := distrustedCAs(cas)
	if len(names) == 0 {
		return ""
	}
	return fmt.Sprintf("the client CA holds %s, a CA with a P-256 key: no browser date applies to client certificates, but Windows distrusts such roots from %s; give --client-ca a P-384 CA once it issues the clients' certificates",
		quoteAll(names), distrustRootsOn)
}

func quoteAll(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = fmt.Sprintf("%q", n)
	}
	return strings.Join(q, ", ")
}

// The fixes each source of a chain's CA names.
const (
	acmeCAFix     = "move to an ACME directory whose chain is P-384: a re-run with --acme-ca URL (or, from another directory, --acme-ca none for Let's Encrypt's, whose ECDSA chain is P-384)"
	internalCAFix = "this front's local CA was made before Stowage 0.56, and --tls internal, a demo's mode, never replaces it: a new install makes a P-384 one, unless --secrets gives it this install's export, which carries the old root"
)

// byoCAFix is the fix for a byo chain, on every shape.
const byoCAFix = "get a certificate from a P-384 CA, and give it with --cert and --key (and --ca for a private CA)"

// byoChainCAs is the CAs of the chain a client builds for a byo certificate (cert, PEM, the leaf
// first) to ca (PEM; none, or no certificate: the host's trusted CAs), at the leaf's end once past: a chain whose CAs are all on a trusted curve
// when one is, else the first; the leaf alone when it is self-signed (clients trust it as a root).
// A chain that does not verify is said by what the files hold: the certificates after the leaf,
// and ca's.
func (in *Installer) byoChainCAs(cert, ca []byte) []*x509.Certificate {
	certs := pemCerts(cert)
	if len(certs) == 0 {
		return nil
	}
	leaf := certs[0]
	if bytes.Equal(leaf.RawIssuer, leaf.RawSubject) && leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature) == nil {
		return certs[:1]
	}
	inter := x509.NewCertPool()
	for _, c := range certs[1:] {
		inter.AddCert(c)
	}
	var roots *x509.CertPool
	if cas := pemCerts(ca); len(cas) > 0 {
		roots = x509.NewCertPool()
		for _, c := range cas {
			roots.AddCert(c)
		}
	} else {
		read := in.O.Roots
		if read == nil {
			read = x509.SystemCertPool
		}
		roots, _ = read()
	}
	var chains [][]*x509.Certificate
	if roots != nil {
		// Within the leaf's validity: an expired certificate still names the chain it was served with.
		at := time.Now()
		if at.After(leaf.NotAfter) {
			at = leaf.NotAfter
		}
		chains, _ = leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}, CurrentTime: at})
	}
	if len(chains) == 0 {
		return append(certs[1:], pemCerts(ca)...)
	}
	for _, ch := range chains {
		if len(distrustedCAs(ch[1:])) == 0 {
			return ch[1:]
		}
	}
	return chains[0][1:]
}

// warnByoChain logs the warning for c's chain (byoChainCAs).
func (in *Installer) warnByoChain(c *byoCert) {
	if w := chainWarning(in.byoChainCAs(c.cert, c.ca), byoCAFix); w != "" {
		in.O.logf("warning: %s", w)
	}
}

// caWarnings is what an install in dir, of TLS mode mode, serves or trusts on a distrusted curve:
// the byo chain and its --ca (the files the install holds), the chain the front serves in the
// acme, dns-cloudflare and internal modes (read from it on the host's loopback, for each domain
// of routes without client_auth, unless the front waits for a restore: a front not answering adds
// nothing), and the client CA. The ACME directory's root (--acme-ca-root) is not read: only the
// front's ACME client trusts it.
func (in *Installer) caWarnings(ctx context.Context, routes []spec.Route, mode string, waits bool, get func(string) string) []string {
	var out []string
	add := func(w string) {
		if w != "" {
			out = append(out, w)
		}
	}
	read := func(rel string) []byte {
		raw, _ := os.ReadFile(in.path(rel))
		return raw
	}
	switch {
	case mode == "byo":
		add(chainWarning(in.byoChainCAs(read(filepath.Join(TLSDir, "cert.pem")), read(filepath.Join(TLSDir, "ca.pem"))), byoCAFix))
	case acmeMode(mode) && !waits:
		add(chainWarning(in.servedCAs(ctx, routes, get), acmeCAFix))
	case mode == "internal" && !waits:
		add(chainWarning(in.servedCAs(ctx, routes, get), internalCAFix))
	}
	add(clientCAWarning(pemCerts(read(ClientCAFile))))
	return out
}

// servedCAProbe bounds the handshakes servedCAs makes, together.
const servedCAProbe = 2 * time.Second

// servedCAs is the CA certificates (all but the leaf) the front serves on the host's loopback, at
// its HTTPS port, for each domain of routes without client_auth (a handshake without a client
// certificate would be refused there, and logged by the front).
func (in *Installer) servedCAs(ctx context.Context, routes []spec.Route, get func(string) string) []*x509.Certificate {
	ctx, cancel := context.WithTimeout(ctx, servedCAProbe)
	defer cancel()
	chain := handshakeChain
	if in.O.FrontChain != nil {
		chain = in.O.FrontChain
	}
	addr := net.JoinHostPort("127.0.0.1", cmp.Or(get(HTTPSPortVar), "443"))
	var out []*x509.Certificate
	var seen []string
	for _, r := range routes {
		u, err := url.Parse(get(spec.URLVar(r.Name)))
		if r.ClientAuth || err != nil || u.Hostname() == "" || slices.Contains(seen, u.Hostname()) {
			continue
		}
		seen = append(seen, u.Hostname())
		if certs := chain(ctx, addr, u.Hostname()); len(certs) > 1 {
			out = append(out, certs[1:]...)
		}
	}
	return out
}

// handshakeChain is the chain addr serves for sni, unverified (only its keys are read); nil when
// the handshake fails.
func handshakeChain(ctx context.Context, addr, sni string) []*x509.Certificate {
	d := tls.Dialer{Config: &tls.Config{ServerName: sni, InsecureSkipVerify: true}} //nolint:gosec // the chain's keys are read, nothing is trusted
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil
	}
	defer func() { _ = conn.Close() }()
	return conn.(*tls.Conn).ConnectionState().PeerCertificates
}

// servedChain is a chain the front served, and when it was read.
type servedChain struct {
	certs []*x509.Certificate
	at    time.Time
}

// chainEvery is how long, in Hostd.Unit, the host daemon answers with a chain it read from the
// front: a status poll opens no handshake at each request, and a front without a domain's
// certificate yet logs one at most this often.
const chainEvery = 600

// frontChain is the chain the front serves at addr for sni, read again once chainEvery passed.
func (h *Hostd) frontChain(ctx context.Context, addr, sni string) []*x509.Certificate {
	read := handshakeChain
	if h.O.FrontChain != nil {
		read = h.O.FrontChain
	}
	key := addr + " " + sni
	h.chainMu.Lock()
	defer h.chainMu.Unlock()
	if c, ok := h.chains[key]; ok && time.Since(c.at) < time.Duration(chainEvery)*h.unit() {
		return c.certs
	}
	certs := read(ctx, addr, sni)
	if h.chains == nil {
		h.chains = map[string]servedChain{}
	}
	h.chains[key] = servedChain{certs, time.Now()}
	return certs
}
