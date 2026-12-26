package sigverify

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/sigstore/sigstore-go/pkg/fulcio/certificate"
	"github.com/sigstore/sigstore-go/pkg/verify"

	"github.com/norvexlabs/stowage/internal/identity"
)

// policies are the certificates taken: tag's alone when set, any of the form otherwise.
func policies(i identity.Identity, tag string) ([]verify.PolicyOption, error) {
	pattern := i.SANPattern()
	if tag != "" {
		pattern = "^" + regexp.QuoteMeta(i.SAN(tag)) + "$"
	}
	san, err := verify.NewSANMatcher("", pattern)
	if err != nil {
		return nil, err
	}
	iss, err := verify.NewIssuerMatcher(i.Issuer, "")
	if err != nil {
		return nil, err
	}
	var out []verify.PolicyOption
	for _, t := range identity.Triggers {
		id, err := verify.NewCertificateIdentity(san, iss, certificate.Extensions{
			BuildTrigger:                    t,
			RunnerEnvironment:               identity.RunnerEnvironment,
			SourceRepositoryIdentifier:      strconv.FormatUint(i.RepositoryID, 10),
			SourceRepositoryOwnerIdentifier: strconv.FormatUint(i.OwnerID, 10),
		})
		if err != nil {
			return nil, err
		}
		out = append(out, verify.WithCertificateIdentity(id))
	}
	return out, nil
}

// onItsTag refuses a certificate whose run was not on the tag its workflow's file is read at. The
// certificate's name says where the workflow's file is; a reusable workflow called from a branch
// carries the tag's name and builds the branch's code.
func onItsTag(res *verify.VerificationResult) error {
	if res.Signature == nil || res.Signature.Certificate == nil {
		return errors.New("no certificate")
	}
	c := res.Signature.Certificate
	if !strings.HasPrefix(c.SourceRepositoryRef, "refs/tags/") || !strings.HasSuffix(c.SubjectAlternativeName, "@"+c.SourceRepositoryRef) {
		return fmt.Errorf("the run was on %q, not on the tag of its workflow %s", c.SourceRepositoryRef, c.SubjectAlternativeName)
	}
	return nil
}
