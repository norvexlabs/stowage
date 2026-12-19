package spec

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Each form of host_api is read, and kept in JSON as written: an older reader of a release reads
// a list as it always did.
func TestHostAPIForms(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		in, json string
		services []string
		status   bool // web is given status
		backup   bool // api is given backup
	}{
		{"[web, api]", `["web","api"]`, []string{"api", "web"}, true, true},
		{"{ web: [status], api: [backup, sets] }", `{"api":["backup","sets"],"web":["status"]}`, []string{"api", "web"}, true, true},
		{"{ api: [status] }", `{"api":["status"]}`, []string{"api"}, false, false},
		{"", "null", nil, false, false},
	} {
		var k struct {
			HostAPI HostAPI `yaml:"host_api"`
		}
		if err := yaml.Unmarshal([]byte("host_api: "+c.in), &k); err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		raw, err := json.Marshal(k)
		if err != nil || string(raw) != `{"HostAPI":`+c.json+`}` {
			t.Errorf("%s: %s %v", c.in, raw, err)
		}
		var again struct{ HostAPI HostAPI }
		if err := json.Unmarshal(raw, &again); err != nil || !reflect.DeepEqual(again.HostAPI, k.HostAPI) {
			t.Errorf("%s: read again as %+v, %v", c.in, again, err)
		}
		a := again.HostAPI
		if got := a.Services(); !reflect.DeepEqual(got, c.services) {
			t.Errorf("%s: services %q", c.in, got)
		}
		if a.Allows("web", HostStatus) != c.status || a.Allows("api", HostBackup) != c.backup || a.Allows("other", HostStatus) {
			t.Errorf("%s: %+v", c.in, a)
		}
	}
	var a HostAPI
	for _, in := range []string{"api", "{ api: status }", "{ api: [status], api: [sets] }", "[[api]]"} {
		if err := yaml.Unmarshal([]byte(in), &a); err == nil {
			t.Errorf("%s: taken as %+v", in, a)
		} else if !strings.Contains(err.Error(), "line ") {
			t.Errorf("%s: %v", in, err)
		}
	}
	if got := HostTokenVar("edge-proxy.v2"); got != "STOWAGE_HOST_TOKEN_EDGE_PROXY_V2" {
		t.Error(got)
	}
}
