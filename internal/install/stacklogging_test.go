package install

import (
	"encoding/json"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/norvexlabs/stowage/internal/tune"
)

// The front takes the logging every service of the stack sets alike, driver and options; none when
// one differs or sets none.
func TestTheFrontLogsWhereTheStacksServicesDo(t *testing.T) {
	t.Parallel()
	journald := `{"driver": "journald", "options": {"tag": "{{.Name}}"}}`
	for _, tc := range []struct {
		name     string
		services string
		want     *serviceLogging
	}{
		{"all alike", `"api": {"logging": ` + journald + `}, "worker": {"logging": ` + journald + `}`,
			&serviceLogging{Driver: "journald", Options: map[string]string{"tag": "{{.Name}}"}}},
		{"one sets none", `"api": {"logging": ` + journald + `}, "worker": {}`, nil},
		{"another driver", `"api": {"logging": ` + journald + `}, "worker": {"logging": {"driver": "json-file"}}`, nil},
		{"other options", `"api": {"logging": ` + journald + `}, "worker": {"logging": {"driver": "journald", "options": {"tag": "w"}}}`, nil},
		{"no options", `"api": {"logging": {"driver": "local"}}, "worker": {"logging": {"driver": "local"}}`, &serviceLogging{Driver: "local"}},
		{"none set", `"api": {}, "worker": {}`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var model composeModel
			// The front's own logging (none) is not the stack's: it is left out of the agreement.
			if err := json.Unmarshal([]byte(`{"services": {`+tc.services+`, "`+FrontService+`": {}}}`), &model); err != nil {
				t.Fatal(err)
			}
			raw, err := contentCompose(&model, nil, []byte("key"), tune.Container{}, hostPlan{}, hostNet{})
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == nil && string(raw) != contentPlaceholder {
				t.Fatalf("given:\n%s", raw)
			}
			var doc struct {
				Services map[string]struct {
					Logging *serviceLogging `yaml:"logging"`
				} `yaml:"services"`
			}
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				t.Fatal(err)
			}
			got := doc.Services[FrontService].Logging
			switch {
			case tc.want == nil && got != nil:
				t.Fatalf("the front logs with %+v", got)
			case tc.want != nil && (got == nil || got.Driver != tc.want.Driver || len(got.Options) != len(tc.want.Options) || got.Options["tag"] != tc.want.Options["tag"]):
				t.Fatalf("the front logs with %+v, want %+v", got, tc.want)
			}
			for _, name := range []string{"api", "worker"} {
				if _, ok := doc.Services[name]; ok {
					t.Errorf("%s given %+v", name, doc.Services[name])
				}
			}
		})
	}
}
