package sbom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/go-containerregistry/pkg/name"

	"github.com/norvexlabs/stowage/internal/version"
)

// GatePredicateType is the in-toto predicate type of a release's gate record: the audit gate it
// passed (GateRecord), attested by the release keys on the installer's index. A change of its
// shape is a new type, which an older reader does not find: it counts more, never fewer.
const GatePredicateType = "https://github.com/norvexlabs/stowage/attestation/audit-gate/v1"

// GateCosignType is `cosign attest --type` for a gate record: its predicate type, a URI.
const GateCosignType = GatePredicateType

// FailOnGate is the --fail-on value that takes the level and fixable_only from the release's gate
// record: the audit fails where the gate, run now, would refuse.
const FailOnGate = "gate"

// GateRecord is the audit gate a release passed, as its publisher declared it: the level it fails
// on ("none", or a severity), whether only fixable findings count, every allowance in force when
// it was judged (in its file's order), and the reason it was published past it (--audit-override),
// when it was.
type GateRecord struct {
	FailOn      string      `json:"fail_on"`
	FixableOnly bool        `json:"fixable_only"`
	Allow       []Allowance `json:"allow"`
	Override    string      `json:"override,omitempty"`
}

// MakeGate is the record of p judged at now, published past it for override (none: it passed).
// It holds no time of its own: the same gate gives the same bytes.
func MakeGate(p Policy, override string, now time.Time) ([]byte, error) {
	rec := GateRecord{FailOn: "none", FixableOnly: p.FixableOnly, Allow: []Allowance{}, Override: override}
	if p.On {
		rec.FailOn = p.FailOn.String()
	}
	for _, a := range p.Allow {
		if a.Holds(now) {
			rec.Allow = append(rec.Allow, a)
		}
	}
	return json.Marshal(rec)
}

// ReadGate decodes a gate record strictly: an unknown key, a level that is not one, or an entry
// that is not a valid allowance is an error.
func ReadGate(doc []byte) (GateRecord, error) {
	var raw struct {
		FailOn      *string         `json:"fail_on"`
		FixableOnly bool            `json:"fixable_only"`
		Allow       json.RawMessage `json:"allow"`
		Override    string          `json:"override"`
	}
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return GateRecord{}, err
	}
	if dec.More() {
		return GateRecord{}, errors.New("more than one document")
	}
	if raw.FailOn == nil {
		return GateRecord{}, errors.New("fail_on is required")
	}
	if *raw.FailOn != "none" {
		if _, _, err := FailOn(*raw.FailOn); err != nil {
			return GateRecord{}, fmt.Errorf("fail_on: %w", err)
		}
	}
	rec := GateRecord{FailOn: *raw.FailOn, FixableOnly: raw.FixableOnly, Override: raw.Override, Allow: []Allowance{}}
	if len(raw.Allow) > 0 {
		allow, err := parseAllowances(raw.Allow, time.Time{}, false)
		if err != nil {
			return GateRecord{}, fmt.Errorf("allow: %w", err)
		}
		if allow != nil {
			rec.Allow = allow
		}
	}
	return rec, nil
}

// SameGate: a and b are the same record (each decodes, and to the same values).
func SameGate(a, b []byte) bool {
	ra, err := ReadGate(a)
	if err != nil {
		return false
	}
	rb, err := ReadGate(b)
	return err == nil && reflect.DeepEqual(ra, rb)
}

// AttestedGate reads the newest gate record a trusted key attested of a release's installer: nil,
// and no error, when it carries none.
type AttestedGate func(ctx context.Context, d name.Digest) ([]byte, error)

// ReleaseGate is the release's gate as an audit read it (Report.Gate): its level, whether only
// fixable findings count, the reason it was published past it, and the allowances it held that
// have expired since and match a finding, which counts again.
type ReleaseGate struct {
	FailOn      string      `json:"fail_on"`
	FixableOnly bool        `json:"fixable_only"`
	Override    string      `json:"override,omitempty"`
	Expired     []Allowance `json:"expired,omitempty"`
}

// Accepted is the allowance of the release's gate a finding is accepted by: why, and until when.
type Accepted struct {
	Reason  string `json:"reason"`
	Expires string `json:"expires"`
}

// ApplyGate reads doc, the release's gate record, into r: r.Gate, and each finding an allowance
// in force at now accepts marked Accepted (the subject's own name, a disk's being its bundle's,
// os). A finding the artifact's VEX says is not affected is never marked: it never counts. An
// allowance expired at now accepts nothing.
func ApplyGate(r *Report, doc []byte, now time.Time) error {
	rec, err := ReadGate(doc)
	if err != nil {
		return err
	}
	g := &ReleaseGate{FailOn: rec.FailOn, FixableOnly: rec.FixableOnly, Override: rec.Override}
	expired := make([]bool, len(rec.Allow))
	for i := range r.Subjects {
		s := &r.Subjects[i]
		for j := range s.Findings {
			f := &s.Findings[j]
			f.Accepted = nil
			if f.NotAffected() {
				continue
			}
			// No two entries of a record accept one finding (ParseAllowances): the first is the one.
			for k, a := range rec.Allow {
				if !a.matches(s.allowName(), *f) {
					continue
				}
				if a.Holds(now) {
					f.Accepted = &Accepted{Reason: a.Reason, Expires: a.Expires}
				} else {
					expired[k] = true
				}
				break
			}
		}
	}
	for k, a := range rec.Allow {
		if expired[k] {
			g.Expired = append(g.Expired, a)
		}
	}
	r.Gate = g
	return nil
}

// InstallerDigest is the digest of the installer's index among targets (its gate record's
// subject), and whether targets name one.
func InstallerDigest(targets []Target) (name.Digest, bool) {
	for _, t := range targets {
		if t.Name == "installer" && t.Platform == "" && t.Err == "" {
			return t.Digest, true
		}
	}
	return name.Digest{}, false
}

// NoGateError refuses --fail-on gate on a release that records no audit gate: Release names it
// (its name, version and revision), Cause why it records none (NoGateCause).
type NoGateError struct{ Release, Cause string }

func (e *NoGateError) Error() string {
	return fmt.Sprintf("--fail-on gate: %s records no audit gate: %s", e.Release, e.Cause)
}

// Fix is what to run instead.
func (e *NoGateError) Fix() string { return "give a severity instead: --fail-on high" }

// GateRecordSince is the first Stowage release whose ship records the gate a release passed.
const GateRecordSince = "0.67.0"

// NoGateCause is why a release published by Stowage publishedBy (its manifest's stowage_version)
// records no gate: published before releases recorded theirs, or — by a Stowage that records it
// whenever the project declares one — its project declared none. A version that does not read
// (as Stowage's own scheme, SemVer) names both causes.
func NoGateCause(publishedBy string) string {
	c, err := version.SemVer{}.Compare(publishedBy, GateRecordSince)
	switch {
	case err != nil:
		return "its project declares no audit gate (audit), or a Stowage before " + GateRecordSince + " published it"
	case c < 0:
		return "published by Stowage " + publishedBy + ", before releases recorded their gate"
	}
	return "its project declared no audit gate (audit) when Stowage " + publishedBy + " published it"
}

// GateOf is the gate record the installer among targets carries, read with read and checked
// (ReadGate) before any scan: nil when it carries none or the record cannot be read, which is
// logged (its findings are then judged without it) and said in note (Report.GateNote), unless
// need (--fail-on gate), where either is an error: a NoGateError naming release when there is none,
// with why (NoGateCause of publishedBy, the Stowage that published it).
func GateOf(ctx context.Context, read AttestedGate, targets []Target, need bool, release, publishedBy string, logf func(string, ...any)) (doc []byte, note string, err error) {
	d, ok := InstallerDigest(targets)
	if ok {
		doc, err = read(ctx, d)
	}
	if err == nil && doc != nil {
		_, err = ReadGate(doc)
	}
	switch {
	case err != nil && need:
		return nil, "", fmt.Errorf("--fail-on gate: the audit gate's record of %s: %w", release, err)
	case err != nil:
		logf("the audit gate's record of %s: %v: its findings are judged without it", release, err)
		return nil, fmt.Sprintf("its record does not read (%v)", err), nil
	case doc == nil && need:
		return nil, "", &NoGateError{Release: release, Cause: NoGateCause(publishedBy)}
	case doc == nil && !ok:
		return nil, "the release's installer, which carries it, is not read", nil
	case doc == nil:
		return nil, NoGateCause(publishedBy), nil
	}
	return doc, "", nil
}
