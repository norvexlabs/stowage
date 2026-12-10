package install

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/spec"
)

// curveCert is a certificate named name with a key on curve (nil: Ed25519), issued by parent
// under parentKey (nil: self-signed), a CA's when ca.
func curveCert(t *testing.T, name string, curve elliptic.Curve, ca bool, parent *x509.Certificate, parentKey crypto.Signer) (*x509.Certificate, crypto.Signer) {
	t.Helper()
	var key crypto.Signer
	var err error
	if curve == nil {
		_, key, err = ed25519.GenerateKey(rand.Reader)
	} else {
		key, err = ecdsa.GenerateKey(curve, rand.Reader)
	}
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name}, DNSNames: []string{"app.example.com"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: ca, BasicConstraintsValid: true}
	if ca {
		tmpl.KeyUsage = x509.KeyUsageCertSign
	}
	if parent == nil {
		parent, parentKey = tmpl, key
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, key.Public(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c, key
}

func certsPEM(certs ...*x509.Certificate) []byte {
	var out []byte
	for _, c := range certs {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})...)
	}
	return out
}

func TestOnlyAP256CAKeyIsDistrusted(t *testing.T) {
	t.Parallel()
	p256, _ := curveCert(t, "Old CA", elliptic.P256(), true, nil, nil)
	again, _ := curveCert(t, "Old CA", elliptic.P256(), true, nil, nil)
	p384, _ := curveCert(t, "New CA", elliptic.P384(), true, nil, nil)
	p521, _ := curveCert(t, "Big CA", elliptic.P521(), true, nil, nil)
	ed, _ := curveCert(t, "Ed CA", nil, true, nil, nil)
	if got := distrustedCAs([]*x509.Certificate{p384, p256, p521, ed, again}); len(got) != 1 || got[0] != "Old CA" {
		t.Errorf("distrusted: %q", got)
	}
	if w := chainWarning([]*x509.Certificate{p384, p521, ed}, "fix"); w != "" {
		t.Errorf("a chain without a P-256 CA is warned: %s", w)
	}
	w := chainWarning([]*x509.Certificate{p256}, "the fix")
	for _, want := range []string{`"Old CA"`, distrustRootsOn, distrustChainsOn, "Chrome, Edge and WebView2", "; the fix"} {
		if !strings.Contains(w, want) {
			t.Errorf("the warning lacks %q: %s", want, w)
		}
	}
	if w := clientCAWarning([]*x509.Certificate{p256}); !strings.Contains(w, "client CA") || !strings.Contains(w, distrustRootsOn) || strings.Contains(w, distrustChainsOn) {
		t.Errorf("client CA warning: %s", w)
	}
}

func TestTheCAWarningsReadWhatTheInstallHolds(t *testing.T) {
	t.Parallel()
	oldRoot, oldKey := curveCert(t, "Old Root", elliptic.P256(), true, nil, nil)
	newRoot, newKey := curveCert(t, "New Root", elliptic.P384(), true, nil, nil)
	oldInter, oldInterKey := curveCert(t, "Old Inter", elliptic.P256(), true, newRoot, newKey)
	newInter, newInterKey := curveCert(t, "New Inter", elliptic.P384(), true, newRoot, newKey)
	// The leaf's own curve is not concerned.
	leaf, _ := curveCert(t, "app", elliptic.P256(), false, newRoot, newKey)
	oldLeaf, _ := curveCert(t, "app", elliptic.P256(), false, oldRoot, oldKey)
	underNew, _ := curveCert(t, "app", elliptic.P256(), false, newInter, newInterKey)
	underOld, _ := curveCert(t, "app", elliptic.P256(), false, oldInter, oldInterKey)
	get := func(string) string { return "" }
	for _, c := range []struct {
		name  string
		mode  string
		files map[string][]byte
		want  []string // what each warning holds, in order
	}{
		{"a P-384 chain", "byo", map[string][]byte{"tls/cert.pem": certsPEM(underNew, newInter)}, nil},
		{"a P-256 leaf alone", "byo", map[string][]byte{"tls/cert.pem": certsPEM(leaf)}, nil},
		{"a P-256 intermediate", "byo", map[string][]byte{"tls/cert.pem": certsPEM(underOld, oldInter)}, []string{`"Old Inter"` + "|" + byoCAFix}},
		// Not on the chain a client builds: the file's extra CA is not named.
		{"a P-256 CA beside the chain", "byo", map[string][]byte{"tls/cert.pem": certsPEM(underNew, newInter, oldInter)}, nil},
		// An empty --ca file is none: the chain verifies to the host's CAs.
		{"an empty ca.pem", "byo", map[string][]byte{"tls/cert.pem": certsPEM(underNew, newInter, oldInter), "tls/ca.pem": {}}, nil},
		// A chain that verifies to nothing is said by what the files hold.
		{"an unverified chain", "byo", map[string][]byte{"tls/cert.pem": certsPEM(oldLeaf, oldInter)}, []string{`"Old Inter"`}},
		{"a P-256 --ca", "byo", map[string][]byte{"tls/cert.pem": certsPEM(oldLeaf), "tls/ca.pem": certsPEM(oldRoot)}, []string{`"Old Root"` + "|" + byoCAFix}},
		// The chain a client builds: an unrelated CA beside the root --ca gives is not on it.
		{"a P-256 CA beside --ca's root", "byo", map[string][]byte{"tls/cert.pem": certsPEM(leaf), "tls/ca.pem": certsPEM(oldRoot, newRoot)}, nil},
		// Clients trust a self-signed certificate as a root.
		{"a self-signed P-256 certificate", "byo", map[string][]byte{"tls/cert.pem": certsPEM(oldRoot)}, []string{`"Old Root"`}},
		{"a byo chain outside the byo mode", "acme", map[string][]byte{"tls/cert.pem": certsPEM(leaf, oldInter)}, nil},
		// Only the front's ACME client trusts the ACME directory's root.
		{"a P-256 ACME root", "acme", map[string][]byte{ACMERootFile: certsPEM(oldRoot)}, nil},
		{"a P-256 client CA", "loopback", map[string][]byte{ClientCAFile: certsPEM(newRoot, oldRoot)}, []string{`the client CA holds "Old Root"`}},
		{"a P-384 client CA", "internal", map[string][]byte{ClientCAFile: certsPEM(newRoot)}, nil},
		{"both", "byo", map[string][]byte{"tls/cert.pem": certsPEM(underOld, oldInter), ClientCAFile: certsPEM(oldRoot)}, []string{"Old Inter", "client CA"}},
	} {
		dir := t.TempDir()
		for name, raw := range c.files {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		// The host trusts the P-384 root alone.
		in := &Installer{O: Options{Dir: dir, Roots: func() (*x509.CertPool, error) { p := x509.NewCertPool(); p.AddCert(newRoot); return p, nil }}}
		got := in.caWarnings(context.Background(), nil, c.mode, false, get)
		if len(got) != len(c.want) {
			t.Errorf("%s: %q", c.name, got)
			continue
		}
		for i, want := range c.want {
			for _, w := range strings.Split(want, "|") {
				if !strings.Contains(got[i], w) {
					t.Errorf("%s: warning %d lacks %q: %s", c.name, i, w, got[i])
				}
			}
		}
	}
}

// serveChain serves chain (leaf first, its key key) over TLS on the loopback until the test ends,
// and returns its port.
func serveChain(t *testing.T, key crypto.Signer, chain ...*x509.Certificate) string {
	t.Helper()
	tc := tls.Certificate{PrivateKey: key}
	for _, c := range chain {
		tc.Certificate = append(tc.Certificate, c.Raw)
	}
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{tc}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			_ = conn.(*tls.Conn).Handshake()
			_ = conn.Close()
		}
	}()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func TestTheServedChainIsReadOnTheLoopback(t *testing.T) {
	t.Parallel()
	newRoot, newKey := curveCert(t, "New Root", elliptic.P384(), true, nil, nil)
	oldRoot, oldRootKey := curveCert(t, "Caddy Local Authority - 2024 ECC Root", elliptic.P256(), true, nil, nil)
	oldInter, oldInterKey := curveCert(t, "Caddy Local Authority - ECC Intermediate", elliptic.P256(), true, oldRoot, oldRootKey)
	oldLeaf, oldLeafKey := curveCert(t, "app", elliptic.P256(), false, oldInter, oldInterKey)
	newLeaf, newLeafKey := curveCert(t, "app", elliptic.P256(), false, newRoot, newKey)
	oldPort := serveChain(t, oldLeafKey, oldLeaf, oldInter)
	newPort := serveChain(t, newLeafKey, newLeaf, newRoot)
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := strconv.Itoa(closed.Addr().(*net.TCPAddr).Port)
	_ = closed.Close()
	routes := []spec.Route{{Name: "app"}}
	authed := []spec.Route{{Name: "app", ClientAuth: true}}
	at := func(port string) func(string) string {
		return func(k string) string {
			return map[string]string{HTTPSPortVar: port, spec.URLVar("app"): "https://app.example.com/"}[k]
		}
	}
	in := &Installer{O: Options{Dir: t.TempDir()}}
	for _, c := range []struct {
		name, mode string
		routes     []spec.Route
		port       string
		waits      bool
		want       string
	}{
		{"a root made before 0.56", "internal", routes, oldPort, false, "Caddy Local Authority - ECC Intermediate\", a CA with a P-256 key"},
		{"its fix", "internal", routes, oldPort, false, internalCAFix},
		{"an ACME intermediate", "acme", routes, oldPort, false, acmeCAFix},
		{"a P-384 root signing its leaves", "internal", routes, newPort, false, ""},
		{"a route with client_auth alone", "internal", authed, oldPort, false, ""},
		{"a front not answering", "internal", routes, closedPort, false, ""},
		{"no TLS mode", "loopback", routes, oldPort, false, ""},
		{"a front waiting for a restore", "acme", routes, oldPort, true, ""},
		{"byo reads its files, not the front", "byo", routes, oldPort, false, ""},
	} {
		got := in.caWarnings(context.Background(), c.routes, c.mode, c.waits, at(c.port))
		switch {
		case c.want == "" && len(got) != 0:
			t.Errorf("%s: %q", c.name, got)
		case c.want != "" && (len(got) != 1 || !strings.Contains(got[0], c.want)):
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}

func TestTheInstallWarnsOfAP256CAItIsGiven(t *testing.T) {
	t.Parallel()
	// writeCAChain's CA is P-256; the chain file ends at it.
	ca, cert, key := writeCAChain(t, "notes.example.com", "api.example.com")
	leafPEM, _ := os.ReadFile(cert)
	caPEM, _ := os.ReadFile(ca)
	chain := filepath.Join(t.TempDir(), "chain.pem")
	if err := os.WriteFile(chain, append(leafPEM, caPEM...), 0o600); err != nil {
		t.Fatal(err)
	}
	e := newEnv(t)
	e.r.Spec.Front.Routes[1].ClientAuth = true
	if err := e.install(func(o *Options) { tlsDomains(o); o.TLS, o.Cert, o.Key, o.ClientCA = "byo", chain, key, ca }); err != nil {
		t.Fatal(err)
	}
	log := e.log.String()
	for _, want := range []string{`warning: the TLS chain holds "test CA", a CA with a P-256 key`, `warning: --client-ca: the client CA holds "test CA"`} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
}

// writeClientCA puts a client CA of curve's key into the install in dir.
func writeClientCA(t *testing.T, dir string, curve elliptic.Curve) {
	t.Helper()
	ca, _ := curveCert(t, "Clients CA", curve, true, nil, nil)
	if err := os.MkdirAll(filepath.Join(dir, ClientCADir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ClientCAFile), certsPEM(ca), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestEachStatusSaysTheCAWarnings(t *testing.T) {
	t.Parallel()
	want := `the client CA holds "Clients CA", a CA with a P-256 key`
	e := newEnv(t)
	if err := e.install(nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := statusOf(t, e, nil); len(st.CAWarnings) != 0 {
		t.Errorf("warned of nothing: %q", st.CAWarnings)
	}
	writeClientCA(t, e.dir, elliptic.P256())
	if st, out := statusOf(t, e, nil); len(st.CAWarnings) != 1 || !strings.Contains(st.CAWarnings[0], want) {
		t.Errorf("status --json: %s", out)
	}
	e.out.Reset()
	if err := e.installer(nil).Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.out.String(), "\nwarning: "+want) {
		t.Errorf("status:\n%s", e.out)
	}

	// The chain the front serves, read through FrontChain.
	root, rootKey := curveCert(t, "Old Root", elliptic.P256(), true, nil, nil)
	leaf, _ := curveCert(t, "app", elliptic.P256(), false, root, rootKey)
	in := newEnv(t)
	if err := in.install(func(o *Options) { tlsDomains(o); o.TLS = "internal" }); err != nil {
		t.Fatal(err)
	}
	var asked []string
	frontServes := func(o *Options) {
		o.FrontChain = func(_ context.Context, addr, sni string) []*x509.Certificate {
			asked = append(asked, addr+" "+sni)
			return []*x509.Certificate{leaf, root}
		}
	}
	if st, out := statusOf(t, in, frontServes); len(st.CAWarnings) != 1 || !strings.Contains(st.CAWarnings[0], `"Old Root"`) || !strings.Contains(st.CAWarnings[0], internalCAFix) ||
		len(asked) == 0 || !strings.HasPrefix(asked[0], "127.0.0.1:443 ") {
		t.Errorf("status --json in the internal mode: %q\n%s", asked, out)
	}

	v := vmEnv(t, "1.0.0")
	if err := v.install(vm); err != nil {
		t.Fatal(err)
	}
	writeClientCA(t, v.dir, elliptic.P256())
	d := daemon(v, &fakeHost{})
	var st Status
	if code := call(t, d.Handler(), "GET", "/v1/status", nil, &st); code != 200 || len(st.CAWarnings) != 1 || !strings.Contains(st.CAWarnings[0], want) {
		t.Errorf("the VM's status: %d %q", code, st.CAWarnings)
	}
	if out, err := ctl(v, served(t, d), "status"); err != nil || !strings.Contains(out, "\nca         warning: "+want) {
		t.Errorf("the VM's status: %v\n%s", err, out)
	}
}

func TestAByoCAGivenWithCAIsWarnedOf(t *testing.T) {
	t.Parallel()
	root, rootKey := curveCert(t, "Private Root", elliptic.P256(), true, nil, nil)
	leaf, _ := curveCert(t, "app", elliptic.P384(), false, root, rootKey)
	var log strings.Builder
	in := &Installer{O: Options{Dir: "/srv/notes", Log: &log, Roots: func() (*x509.CertPool, error) { return x509.NewCertPool(), nil }}}
	in.warnByoChain(&byoCert{cert: certsPEM(leaf)})
	if log.Len() != 0 {
		t.Errorf("a leaf alone: %s", log.String())
	}
	in.warnByoChain(&byoCert{cert: certsPEM(leaf), ca: certsPEM(root)})
	if !strings.Contains(log.String(), `warning: the TLS chain holds "Private Root", a CA with a P-256 key`) || !strings.Contains(log.String(), byoCAFix) {
		t.Errorf("--ca: %s", log.String())
	}
	// An expired certificate keeps the chain it was served with: --ca's other CA is not named.
	p384Key, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	rootTmpl := &x509.Certificate{SerialNumber: big.NewInt(8), Subject: pkix.Name{CommonName: "P-384 Root"}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-72 * time.Hour), NotAfter: time.Now().Add(time.Hour)}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, &p384Key.PublicKey, p384Key)
	if err != nil {
		t.Fatal(err)
	}
	p384, _ := x509.ParseCertificate(rootDER)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "app"}, NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: time.Now().Add(-24 * time.Hour)}
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	der, err := x509.CreateCertificate(rand.Reader, tmpl, p384, &k.PublicKey, p384Key)
	if err != nil {
		t.Fatal(err)
	}
	expired, _ := x509.ParseCertificate(der)
	log.Reset()
	in.warnByoChain(&byoCert{cert: certsPEM(expired), ca: certsPEM(root, p384)})
	if log.Len() != 0 {
		t.Errorf("an expired leaf: %s", log.String())
	}
	// Without --ca, the host's trusted CA the chain verifies to.
	log.Reset()
	in.O.Roots = func() (*x509.CertPool, error) { p := x509.NewCertPool(); p.AddCert(root); return p, nil }
	in.warnByoChain(&byoCert{cert: certsPEM(leaf)})
	if !strings.Contains(log.String(), `warning: the TLS chain holds "Private Root"`) {
		t.Errorf("the host's root: %s", log.String())
	}
}

func TestARenewalIsWarnedOfAP256CA(t *testing.T) {
	t.Parallel()
	later := time.Now().Add(90 * 24 * time.Hour)
	cert, key := writeCert(t, later, "*.example.com")
	e := newEnv(t)
	if err := e.install(func(o *Options) { tlsDomains(o); o.TLS, o.Cert, o.Key = "byo", cert, key }); err != nil {
		t.Fatal(err)
	}
	// writeCert's certificate is self-signed, on P-256: its clients trust it as a root.
	if !strings.Contains(e.log.String(), `warning: the TLS chain holds "*.example.com", a CA with a P-256 key`) {
		t.Fatalf("a self-signed P-256 certificate is not warned of:\n%s", e.log)
	}
	e.log = &syncBuffer{}
	ca, leaf, leafKey := writeCAChain(t, "*.example.com")
	leafPEM, _ := os.ReadFile(leaf)
	caPEM, _ := os.ReadFile(ca)
	chain := filepath.Join(t.TempDir(), "chain.pem")
	if err := os.WriteFile(chain, append(leafPEM, caPEM...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.install(func(o *Options) { o.Cert, o.Key = chain, leafKey }); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(e.log.String(), `warning: the TLS chain holds "test CA", a CA with a P-256 key`) {
		t.Errorf("the renewal is not warned of:\n%s", e.log)
	}
}

func TestAChainThatAlsoReachesAP384RootIsNotWarnedOf(t *testing.T) {
	t.Parallel()
	oldRoot, oldKey := curveCert(t, "Old Root", elliptic.P256(), true, nil, nil)
	newRoot, newKey := curveCert(t, "New Root", elliptic.P384(), true, nil, nil)
	interKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cross := func(parent *x509.Certificate, key crypto.Signer) *x509.Certificate {
		tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "Inter"}, IsCA: true, BasicConstraintsValid: true,
			KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, &interKey.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		c, _ := x509.ParseCertificate(der)
		return c
	}
	byOld, byNew := cross(oldRoot, oldKey), cross(newRoot, newKey)
	leaf, _ := curveCert(t, "app", elliptic.P256(), false, byOld, interKey)
	var log strings.Builder
	in := &Installer{O: Options{Dir: "/srv/notes", Log: &log, Roots: func() (*x509.CertPool, error) {
		p := x509.NewCertPool()
		p.AddCert(oldRoot)
		p.AddCert(newRoot)
		return p, nil
	}}}
	for _, order := range [][]*x509.Certificate{{leaf, byOld, byNew}, {leaf, byNew, byOld}} {
		log.Reset()
		in.warnByoChain(&byoCert{cert: certsPEM(order...)})
		if log.Len() != 0 {
			t.Errorf("%s: %s", order[1].Issuer.CommonName, log.String())
		}
	}
	// The P-256 root alone trusted: its chain is the one clients build.
	in.O.Roots = func() (*x509.CertPool, error) { p := x509.NewCertPool(); p.AddCert(oldRoot); return p, nil }
	in.warnByoChain(&byoCert{cert: certsPEM(leaf, byOld, byNew)})
	if !strings.Contains(log.String(), `"Old Root"`) {
		t.Errorf("the P-256 root alone: %s", log.String())
	}
}

func TestAByoReRunIsWarnedOfItsCA(t *testing.T) {
	t.Parallel()
	ca, cert, key := writeCAChain(t, "notes.example.com", "api.example.com")
	e := newEnv(t)
	e.r.Spec.Front.PublishCA = &spec.PublishCA{Volume: "ca"}
	warned := func(step string) {
		t.Helper()
		if !strings.Contains(e.log.String(), `warning: the TLS chain holds "test CA", a CA with a P-256 key`) {
			t.Errorf("%s: not warned of:\n%s", step, e.log)
		}
		e.log = &syncBuffer{}
	}
	if err := e.install(func(o *Options) { tlsDomains(o); o.TLS, o.Cert, o.Key, o.CA = "byo", cert, key, ca }); err != nil {
		t.Fatal(err)
	}
	warned("the first install")
	if err := e.install(func(o *Options) { o.CA = ca }); err != nil {
		t.Fatal(err)
	}
	warned("--ca alone")
	if err := e.install(func(o *Options) { o.Cert, o.Key = cert, key }); err != nil {
		t.Fatal(err)
	}
	warned("a renewal under the kept CA")
}

func TestTheDaemonReadsTheFrontsChainAtMostEveryTenMinutes(t *testing.T) {
	t.Parallel()
	reads := 0
	h := &Hostd{O: Options{FrontChain: func(context.Context, string, string) []*x509.Certificate { reads++; return nil }}}
	ctx := context.Background()
	h.frontChain(ctx, "127.0.0.1:443", "app.example.com")
	h.frontChain(ctx, "127.0.0.1:443", "app.example.com")
	if reads != 1 {
		t.Fatalf("read %d times", reads)
	}
	h.frontChain(ctx, "127.0.0.1:443", "api.example.com")
	if reads != 2 {
		t.Fatalf("another domain: read %d times", reads)
	}
	key := "127.0.0.1:443 app.example.com"
	h.chains[key] = servedChain{at: time.Now().Add(-chainEvery*time.Second + time.Minute)}
	h.frontChain(ctx, "127.0.0.1:443", "app.example.com")
	if reads != 2 {
		t.Fatalf("within ten minutes: read %d times", reads)
	}
	h.chains[key] = servedChain{at: time.Now().Add(-chainEvery * time.Second)}
	h.frontChain(ctx, "127.0.0.1:443", "app.example.com")
	if reads != 3 {
		t.Fatalf("after ten minutes: read %d times", reads)
	}
}

func TestTheVMStatusReadsTheFrontsChainThroughItsCache(t *testing.T) {
	t.Parallel()
	v := vmEnv(t, "1.0.0")
	if err := v.install(func(o *Options) { vm(o); tlsDomains(o); o.TLS = "internal" }); err != nil {
		t.Fatal(err)
	}
	reads := 0
	d := daemon(v, &fakeHost{})
	d.O.FrontChain = func(context.Context, string, string) []*x509.Certificate { reads++; return nil }
	d.Unit = time.Hour
	for range 2 {
		var st Status
		if code := call(t, d.Handler(), "GET", "/v1/status", nil, &st); code != 200 {
			t.Fatal(code)
		}
	}
	if domains := len(v.r.Spec.Front.Routes); reads == 0 || reads > domains {
		t.Errorf("%d reads for two polls of %d route(s)", reads, domains)
	}
}
