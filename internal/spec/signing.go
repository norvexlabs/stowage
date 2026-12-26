package spec

import (
	"bytes"
	"encoding/json"
	"fmt"

	"go.yaml.in/yaml/v3"
)

// Signing is `signing`: the providers that sign a release, each signing every artifact; an install
// trusts a signature by any of them. Empty: the project does not sign.
type Signing []Provider

// CosignKeyless is the provider signing with a workflow's identity, no key kept anywhere.
const CosignKeyless = "cosign-keyless"

// UnmarshalYAML decodes the list, and refuses a provider written without one, naming the edit.
func (s *Signing) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		return fmt.Errorf("line %d: signing is a list of providers: put `- ` before `provider:` and indent its other keys under it (signing: [{ provider: … }] on one line)", n.Line)
	}
	var l []Provider
	if err := n.Decode(&l); err != nil {
		return err
	}
	*s = l
	return nil
}

// MarshalJSON writes what a release's payload records: one provider as an object, which every
// Stowage reads (an installer reads the payload of the one it replaces, and goes back to), several
// as an array.
func (s Signing) MarshalJSON() ([]byte, error) {
	switch len(s) {
	case 0:
		return []byte("null"), nil
	case 1:
		return json.Marshal(s[0])
	}
	return json.Marshal([]Provider(s))
}

// UnmarshalJSON reads either form MarshalJSON writes, a provider's unknown field refused.
func (s *Signing) UnmarshalJSON(raw []byte) error {
	strict := func(out any) error {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		return dec.Decode(out)
	}
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		var p Provider
		if err := strict(&p); err != nil {
			return err
		}
		*s = Signing{p}
		return nil
	}
	var l []Provider
	if err := strict(&l); err != nil {
		return err
	}
	*s = l
	return nil
}
