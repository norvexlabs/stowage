package sigverify

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"strings"
)

// KeyCurve is a curve a project's release key may be on: its name, the digest cosign signs with on
// it (which a hand check names when it is not cosign's default, sha256), and whether lint warns of
// a key on it.
type KeyCurve struct {
	Name   string
	Digest string
	Warned bool
	curve  elliptic.Curve
}

// KeyCurves are the curves a release key may be on, the one a new key is made on first (CNSA 1.0's
// P-384). The one list every reader of a release key's curve goes by: lint's check, `ship`'s
// printed verify command.
var KeyCurves = []KeyCurve{
	{Name: "P-384", Digest: "sha384", curve: elliptic.P384()},
	{Name: "P-521", Digest: "sha512", curve: elliptic.P521()},
	{Name: "P-256", Digest: "sha256", Warned: true, curve: elliptic.P256()},
}

// CurveOf is the entry of KeyCurves pub is on; false for a key on none (not ECDSA, or another
// curve).
func CurveOf(pub crypto.PublicKey) (KeyCurve, bool) {
	if k, ok := pub.(*ecdsa.PublicKey); ok {
		for _, c := range KeyCurves {
			if k.Curve == c.curve {
				return c, true
			}
		}
	}
	return KeyCurve{}, false
}

// KeyCurveNames are KeyCurves' names, in their order: "P-384, P-521 or P-256".
func KeyCurveNames() string {
	n := make([]string, len(KeyCurves))
	for i, c := range KeyCurves {
		n[i] = c.Name
	}
	return strings.Join(n[:len(n)-1], ", ") + " or " + n[len(n)-1]
}
