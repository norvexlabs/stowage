package spec

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// signing is a list: the form without one is refused, naming the edit.
func TestSigningIsAList(t *testing.T) {
	t.Parallel()
	for name, in := range map[string]string{
		"block": "signing:\n  provider: cosign-key\n  keys: [k]\n",
		"flow":  "signing: { provider: none }\n",
	} {
		if _, err := Parse([]byte(base + in)); err == nil || !strings.Contains(err.Error(), "signing is a list of providers: put `- ` before `provider:`") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for in, want := range map[string]bool{
		"": false, "signing:\n": false, "signing: []\n": false, "signing: [{ provider: none }]\n": false,
		"signing: [{ provider: cosign-key, keys: [k] }]\n":    true,
		"signing:\n  - provider: cosign-key\n    keys: [k]\n": true,
	} {
		s, err := Parse([]byte(base + in))
		if err != nil {
			t.Errorf("%q: %v", in, err)
		} else if s.Signs() != want {
			t.Errorf("%q: signs %v, want %v", in, s.Signs(), want)
		}
	}
}

// A payload records one provider as an object and none as null, as every Stowage before the list
// wrote them (its inputs digests and an older installer's read are unchanged), several as an array;
// each reads back as written, a field no provider has refused.
func TestSigningInAPayload(t *testing.T) {
	t.Parallel()
	key := Provider{Name: "cosign-key", Config: map[string]any{"public_keys": []any{"a.pub"}}}
	for _, c := range []struct {
		s    Signing
		want string
	}{
		{nil, `{"S":null}`},
		{Signing{key}, `{"S":{"Name":"cosign-key","Config":{"public_keys":["a.pub"]}}}`},
		{Signing{key, {Name: "x"}}, `{"S":[{"Name":"cosign-key","Config":{"public_keys":["a.pub"]}},{"Name":"x","Config":null}]}`},
	} {
		raw, err := json.Marshal(struct{ S Signing }{c.s})
		if err != nil || string(raw) != c.want {
			t.Errorf("wrote %s, %v; want %s", raw, err, c.want)
		}
		var back struct{ S Signing }
		if err := json.Unmarshal(raw, &back); err != nil || !reflect.DeepEqual(back.S, c.s) {
			t.Errorf("%s read back as %+v, %v", raw, back.S, err)
		}
	}
	for _, raw := range []string{`{"Name":"x","New":1}`, `[{"Name":"x","New":1}]`, `"x"`} {
		var s Signing
		if err := json.Unmarshal([]byte(raw), &s); err == nil {
			t.Errorf("%s read as %+v", raw, s)
		}
	}
}
