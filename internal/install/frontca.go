package install

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strings"
	"time"
)

// FrontCA is the front's local CA (`--tls internal`) as a SecretsFile carries it: its root's
// certificate and private key, PEM. A machine made again with them issues from the same root, so
// every client that trusts it (a browser, a service publish_ca gives it to) still does.
type FrontCA struct {
	Cert string `yaml:"cert"`
	Key  string `yaml:"key"`
}

// The local CA's directory in the front's data volume (Caddy's), and where a root to place waits
// in the install's directory until the front's volume holds it: one --secrets restored, or one
// the installer made for an install entering the internal mode.
const (
	localCADir     = "/data/caddy/pki/authorities/local"
	localLeavesDir = "/data/caddy/certificates/local"
	FrontCARestore = ".stowage-front-ca"
	FrontCANew     = ".stowage-front-ca-new"
	// localSignSnippet, beside a P-384 or P-521 root, turns on sign_with_root: the Caddyfile's
	// internal issuer imports localSignGlob, which matches nothing beside any other root (Caddy
	// warns and goes on), so that root issues through Caddy's P-256 intermediate. Each start keeps
	// that snippet alone, and only as written (frontUserShell).
	localSignSnippet = "stowage-sign-with-root.caddy"
	localSignGlob    = localCADir + "/stowage-*.caddy"
	frontCAReadShell = `d=` + localCADir + `; [ -e "$d/root.crt" ] || exit 0; cat "$d/root.crt" "$d/root.key"`
)

// frontCAWriteShell writes the root on its standard input into the front's volume, then drops the
// intermediate and the certificates an earlier root issued, which Caddy makes again from the root
// it finds, and writes the sign_with_root snippet when sign (removes it otherwise). keep leaves a
// root already there as it is, snippet included, and prints "kept".
func frontCAWriteShell(sign, keep bool) string {
	s := `set -e; umask 077; d=` + localCADir + `; mkdir -p "$d"; `
	if keep {
		s += `if [ -s "$d/root.crt" ]; then cat >/dev/null; echo kept; exit 0; fi; `
	}
	s += `cat >"$d/.restore"; ` +
		`sed -n '/-----BEGIN CERTIFICATE-----/,/-----END CERTIFICATE-----/p' "$d/.restore" >"$d/.root.crt"; ` +
		`sed -n '/-----BEGIN [A-Z ]*PRIVATE KEY-----/,/-----END [A-Z ]*PRIVATE KEY-----/p' "$d/.restore" >"$d/.root.key"; ` +
		`rm -f "$d/.restore"; [ -s "$d/.root.crt" ] || exit 1; [ -s "$d/.root.key" ] || exit 1; ` +
		`rm -f "$d/intermediate.crt" "$d/intermediate.key"; rm -rf ` + localLeavesDir + `; `
	// The snippet before the root: a run stopped between them leaves a root that is not the one
	// written yet (none, or the one replaced), which the record's next start writes again, so
	// keep never meets the new root without its snippet.
	if sign {
		s += `printf 'sign_with_root\n' >"$d/.sign"; mv "$d/.sign" "$d/` + localSignSnippet + `"; `
	} else {
		s += `rm -f "$d/` + localSignSnippet + `"; `
	}
	// On disk before the renames: a root.crt left empty by a crash would be kept as a root.
	return s + `sync; mv "$d/.root.key" "$d/root.key"; mv "$d/.root.crt" "$d/root.crt"; sync`
}

// signsWithRoot reports whether a root's key is on one of localCACurves: its leaves are signed by it
// directly (sign_with_root), never through Caddy's P-256 intermediate. Any other root keeps that
// intermediate.
func signsWithRoot(cert []byte) bool {
	b, _ := pem.Decode(cert)
	if b == nil {
		return false
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return false
	}
	k, ok := c.PublicKey.(*ecdsa.PublicKey)
	return ok && slices.Contains(localCACurves, k.Curve)
}

// localCACurves are the curves of a local CA root that signs the front's leaves itself; a new root
// is made on the first.
var localCACurves = []elliptic.Curve{elliptic.P384(), elliptic.P521()}

// newFrontCA makes a local CA root for name's front: a key on localCACurves[0] (SEC 1, as Caddy
// writes its own), its self-signed certificate with the hash Go pairs with that curve (SHA-384 for
// P-384), valid 3652 days, path length 1 (a leaf under
// it, or Caddy's intermediate). Its name, `<name> Local CA <year> <rootID>` (the year in UTC),
// is its own: two roots share one only when their 32-bit IDs collide. It is 63 characters at
// most, for a 40-character name: X.509 bounds a common name to 64.
func newFrontCA(name string, now time.Time) (*FrontCA, error) {
	k, err := ecdsa.GenerateKey(localCACurves[0], rand.Reader)
	if err != nil {
		return nil, err
	}
	id, err := rootID(&k.PublicKey)
	if err != nil {
		return nil, err
	}
	sn, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, err
	}
	t := &x509.Certificate{SerialNumber: sn, Subject: pkix.Name{CommonName: fmt.Sprintf("%s Local CA %d %s", name, now.UTC().Year(), id)},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(3652 * 24 * time.Hour), KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true, IsCA: true, MaxPathLen: 1}
	der, err := x509.CreateCertificate(rand.Reader, t, t, &k.PublicKey, k)
	if err != nil {
		return nil, err
	}
	kd, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		return nil, err
	}
	return &FrontCA{Cert: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), Key: string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kd}))}, nil
}

// rootID is the first 4 bytes of the SHA-256 of pub's DER SubjectPublicKeyInfo, in upper hex:
// derived from the root's key, so stable for its life; 6 bytes would take a 40-character name's
// common name past 64.
func rootID(pub *ecdsa.PublicKey) (string, error) {
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(der)
	return strings.ToUpper(hex.EncodeToString(sum[:4])), nil
}

// parseFrontCA reads a root's PEM certificate and key: a CA certificate, and the key that goes
// with it.
func parseFrontCA(cert, key []byte) (*FrontCA, error) {
	b, _ := pem.Decode(cert)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("the certificate is not PEM")
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("the certificate: %w", err)
	}
	if !c.IsCA {
		return nil, errors.New("the certificate is not a CA's")
	}
	if _, err := tls.X509KeyPair(cert, key); err != nil {
		return nil, fmt.Errorf("the key does not go with the certificate: %w", err)
	}
	return &FrontCA{Cert: string(cert), Key: string(key)}, nil
}

// splitPEM is the certificate and the private key of out, which holds a root's two PEM blocks.
func splitPEM(out []byte) (cert, key []byte, err error) {
	for rest := out; ; {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil {
			break
		}
		switch {
		case b.Type == "CERTIFICATE" && cert == nil:
			cert = pem.EncodeToMemory(b)
		case strings.HasSuffix(b.Type, "PRIVATE KEY") && key == nil:
			key = pem.EncodeToMemory(b)
		default:
			return nil, nil, fmt.Errorf("an unexpected PEM block %s", b.Type)
		}
	}
	if cert == nil || key == nil {
		return nil, nil, errors.New("no certificate and key")
	}
	return cert, key, nil
}

// frontCA reads the front's local CA from its data volume, in a container of the front's image
// (the stack running or not): nil when the install is not in the internal mode, or when its front
// never made one.
func (in *Installer) frontCA(ctx context.Context, env *EnvFile) (*FrontCA, error) {
	if mode, _ := env.Get("STOWAGE_TLS_MODE"); mode != "internal" || !in.R.Spec.Front.Declared() {
		return nil, nil
	}
	// As root reading alone, whoever holds the volume's files yet (a start not yet past
	// prepareFront): a file it cannot read is never taken for no CA.
	out, err := in.O.Docker.Run(ctx, Cmd{Args: append(in.composeBase(), "run", "--rm", "--no-deps", "-T", "--user", "0", "--cap-add", "DAC_READ_SEARCH", "--label", ReaderLabel+"="+readerUntil(time.Hour),
		"--entrypoint", "sh", FrontService, "-c", frontCAReadShell),
		Env: env.Environ(in.O.environ())})
	switch {
	case err == nil:
	case readerKilled(err):
		return nil, fmt.Errorf("the front's local CA: %w", errReaderKilled)
	case lockHeld(in.path(lifecycleLock)):
		// A run that takes the stack down fails a read it cuts before the container runs otherwise.
		return nil, fmt.Errorf("the front's local CA: %w: %w", errReaderCut, err)
	}
	if err != nil {
		return nil, fmt.Errorf("the front's local CA: %w", err)
	}
	if len(bytes.TrimSpace(out)) == 0 {
		in.O.logf("the front has made no local CA yet: the export carries none")
		return nil, nil
	}
	cert, key, err := splitPEM(out)
	if err == nil {
		var ca *FrontCA
		if ca, err = parseFrontCA(cert, key); err == nil {
			return ca, nil
		}
	}
	return nil, fmt.Errorf("the front's local CA (%s): %w", localCADir, err)
}

// writeRestoredFrontCA records the front's local CA --secrets gives, for an install in the
// internal mode: the stack's next start puts it in the front's volume (loadFrontCA). In another
// mode it is left out, and said.
func (in *Installer) writeRestoredFrontCA(mode string) error {
	if in.restored == nil || in.restored.FrontCA == nil {
		return nil
	}
	switch {
	case !in.R.Spec.Front.Declared():
		in.O.logf("--secrets: the front's local CA is left out: %s %s has no front", in.R.Spec.Name, in.R.Manifest.ProjectVersion)
		return nil
	case mode != "internal":
		in.O.logf("--secrets: the front's local CA is left out: this install's TLS mode is %s, not internal", mode)
		return nil
	}
	// Each block on lines of its own: the write splits them by their lines.
	ca := in.restored.FrontCA
	return writePrivate(in.path(FrontCARestore), []byte(strings.TrimSpace(ca.Cert)+"\n"+strings.TrimSpace(ca.Key)+"\n"))
}

// writeNewFrontCA records a P-384 root the installer makes for an install entering the internal
// mode (was is the mode it leaves, "" for a new install) with a front, unless --secrets gave one:
// the stack's next start puts it in the front's volume unless that holds a root already
// (loadFrontCA), so a root clients trust is never replaced.
func (in *Installer) writeNewFrontCA(was, mode string) error {
	if mode != "internal" || was == "internal" || !in.R.Spec.Front.Declared() || fileExists(in.path(FrontCARestore)) {
		return nil
	}
	ca, err := newFrontCA(in.R.Spec.Name, time.Now())
	if err != nil {
		return fmt.Errorf("the front's local CA: %w", err)
	}
	return writePrivate(in.path(FrontCANew), []byte(ca.Cert+ca.Key))
}

// loadFrontCA puts the local CA writeRestoredFrontCA recorded in the front's data volume, before
// the front starts with it: a front container already there is removed (it holds another root),
// the root written, and what an earlier root issued dropped. Then the root writeNewFrontCA made,
// only into a volume without one (its front container left as it is: one there runs another mode,
// or its own root already). Each record goes once the volume holds it, or, for a new root, once the
// install is outside the internal mode or its release has no front; until then each start tries
// again. A P-384 root signs its leaves
// itself (frontCAWriteShell).
func (in *Installer) loadFrontCA(ctx context.Context, env *EnvFile) error {
	raw, err := os.ReadFile(in.path(FrontCARestore))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	default:
		if _, err := in.Compose(ctx, env, in.O.Log, "rm", "--stop", "--force", FrontService); err != nil {
			return fmt.Errorf("the front's local CA: %w", err)
		}
		// As the front's user, in its volume once the start's prepareFront gave it to that user: no
		// link there leads the write elsewhere.
		if _, err := in.onNetworks(ctx, Cmd{Args: append(in.composeBase(), "run", "--rm", "--no-deps", "-T", "--entrypoint", "sh", FrontService, "-c", frontCAWriteShell(signsWithRoot(raw), false)),
			Env: env.Environ(in.O.environ()), Stdin: bytes.NewReader(raw)}); err != nil {
			return fmt.Errorf("the front's local CA, into its volume: %w", err)
		}
		in.O.logf("the front's local CA is the one --secrets gave")
		if err := os.Remove(in.path(FrontCARestore)); err != nil {
			return err
		}
	}
	raw, err = os.ReadFile(in.path(FrontCANew))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if mode, _ := env.Get("STOWAGE_TLS_MODE"); mode == "internal" && in.R.Spec.Front.Declared() {
		out, err := in.onNetworks(ctx, Cmd{Args: append(in.composeBase(), "run", "--rm", "--no-deps", "-T", "--entrypoint", "sh", FrontService, "-c", frontCAWriteShell(true, true)),
			Env: env.Environ(in.O.environ()), Stdin: bytes.NewReader(raw)})
		if err != nil {
			return fmt.Errorf("the front's local CA, into its volume: %w", err)
		}
		if strings.TrimSpace(string(out)) == "kept" {
			in.O.logf("the front's local CA is the one its volume holds")
		} else {
			in.O.logf("the front's local CA is a new P-384 root")
		}
	}
	return os.Remove(in.path(FrontCANew))
}
