package spec

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestParseBytes(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]Bytes{
		"0": 0, "1024": 1024, "1b": 1, "1k": 1 << 10, "512M": 512 << 20, "512m": 512 << 20, "16G": 16 << 30,
		"16Gi": 16 << 30, "16GiB": 16 << 30, "16GB": 16 << 30, "16 G": 16 << 30, "2T": 2 << 40, " 8G ": 8 << 30,
		"8388607T": 8388607 << 40, "1.5g": 3 << 29, "1.5GiB": 3 << 29, "0.5k": 512, "1.0000001b": 1, "2p": 2 << 50, "1.99999999999999999k": 2047, "7.99999999999999999G": 8<<30 - 1,
	} {
		if got, err := ParseBytes(in); err != nil || got != want {
			t.Errorf("%q: %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "G", "-1G", "1.G", ".5G", "1e9", "16X", "16i", "16Gx", "16 GiB B", "8388608T", "8192P", "99999999999999999999"} {
		if got, err := ParseBytes(in); err == nil {
			t.Errorf("%q: %d, want an error", in, got)
		}
	}
}

// A size renders in a unit it parses back from.
func FuzzParseBytes(f *testing.F) {
	for _, s := range []string{"16G", "512m", "1024", "7GiB", "1T", "x"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		b, err := ParseBytes(s)
		if err != nil {
			return
		}
		if b < 0 {
			t.Fatalf("%q: %d", s, b)
		}
		if back, err := ParseBytes(b.String()); err != nil || back != b {
			t.Fatalf("%q: %d renders %q, which reads %d, %v", s, b, b.String(), back, err)
		}
	})
}

func TestMemoryShareForms(t *testing.T) {
	t.Parallel()
	s, err := Parse([]byte(base + "services:\n  db: { memory: { percent: 25, max: 16G } }\n  api: { memory: 10 }\n  web: { memory: { percent: 5, min: 256M } }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := s.MemoryShares(); got["db"] != (Share{Percent: 25, Max: 16 << 30}) || got["api"] != (Share{Percent: 10}) || got["web"] != (Share{Percent: 5, Min: 256 << 20}) {
		t.Errorf("shares: %+v", got)
	}
	for in, want := range map[string]string{
		"{ percent: 25, maximum: 16G }": "field maximum not found",
		"{ percent: 25, max: lots }":    `"lots": a size`,
		"[25]":                          "a percent, or",
		"ten":                           "cannot unmarshal",
		"{ percent: 25, max: 0 }":       "max: 0: a size of at least 64M",
		"{ percent: 25, min: 0 }":       "min: 0: a size of at least 64M; leave min out for none",
		"{ percent: 25, min: }":         "min: empty: a size",
		"{ percent: 25, min: lots }":    `"lots": a size`,
		"{ percent: 25, max: }":         "max: empty: a size",
	} {
		if _, err := Parse([]byte(base + "services:\n  db: { memory: " + in + " }\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
}

// The payload's spec is JSON: a share without a maximum renders as its percent alone, its digest
// the percent's, both forms read back, and an unknown field is refused.
func TestMemoryShareJSON(t *testing.T) {
	t.Parallel()
	in := map[string]Share{"api": {Percent: 10}, "db": {Percent: 25, Max: 16 << 30}, "web": {Percent: 5, Min: 256 << 20}}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"api":10,"db":{"Percent":25,"Max":17179869184},"web":{"Percent":5,"Max":0,"Min":268435456}}`; string(raw) != want {
		t.Errorf("%s, want %s", raw, want)
	}
	var back map[string]Share
	if err := json.Unmarshal(raw, &back); err != nil || back["api"] != in["api"] || back["db"] != in["db"] || back["web"] != in["web"] {
		t.Errorf("%+v, %v", back, err)
	}
	if err := json.Unmarshal([]byte(`{"db":{"Percent":25,"Maximum":1}}`), &back); err == nil || !strings.Contains(err.Error(), "Maximum") {
		t.Errorf("an unknown field: %v", err)
	}
}

// Limit's arithmetic at its edges: a RAM whose product with the percent overflows, and sizes of
// petabytes, never wrap.
func TestShareLimitNeverWraps(t *testing.T) {
	t.Parallel()
	huge := uint64(math.MaxUint64 / 50)
	if got := (Share{Percent: 90}).Limit(huge, 1, 0); got <= 0 {
		t.Errorf("90 %% of a RAM over MaxUint64/100: %d", got)
	}
	if got := (Share{Percent: 1, Min: 5000 << 50}).Limit(0, 2, 0); got < 2500<<50 {
		t.Errorf("a min of 5000p over 2: %d", got)
	}
	for _, n := range []int{1, 2, 3} {
		if got := (Share{Percent: 1, Min: math.MaxInt64}).Limit(1<<30, n, 0); got < math.MaxInt64/Bytes(n)-(1<<20) {
			t.Errorf("the largest min over %d: %d, the min dropped", n, got)
		}
	}
}

func TestVMSizeDecodes(t *testing.T) {
	t.Parallel()
	s, err := Parse([]byte(base + "shapes:\n  kairos:\n    size: { min: { cpus: 2, memory: 2G, disk: 20G }, recommended: { memory: 8G } }\n"))
	if err != nil {
		t.Fatal(err)
	}
	z := s.Shapes.Kairos.Size
	if *z.Min != (Machine{2, 2 << 30, 20 << 30}) || *z.Recommended != (Machine{Memory: 8 << 30}) {
		t.Errorf("%+v %+v", z.Min, z.Recommended)
	}
	if v := s.BundleView(); v.Shapes.Kairos.Size != nil || s.Shapes.Kairos.Size == nil {
		t.Errorf("the bundle's view carries the size, or the spec lost it")
	}
	for in, want := range map[string]string{
		"{ min: { ram: 2G } }":         "field ram not found",
		"{ min: { cpus: 0 } }":         "cpus: 0: at least 1",
		"{ min: { cpus: -1 } }":        "cpus: -1: at least 1",
		"{ min: { memory: 0 } }":       "memory: 0: a size",
		"{ min: { cpus: } }":           "cpus: empty: at least 1",
		"{ recommended: { disk: 0 } }": "disk: 0: a size",
		"{ min: 2 }":                   "a size: { cpus, memory, disk }",
		"{ max: { cpus: 2 } }":         "field max not found",
	} {
		if _, err := Parse([]byte(base + "shapes:\n  kairos:\n    size: " + in + "\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
	if s, err := Parse([]byte(base + "shapes:\n  kairos:\n    size: { min: { cpus: 1 } }\n")); err != nil || s.Shapes.Kairos.Size.Min.CPUs != 1 {
		t.Errorf("1 CPU: %v", err)
	}
}

// A service's cores read as a count or as a share of the host's; a share's keys are checked as the
// memory share's, and a stated key of none (0, empty) is refused rather than read as none.
func TestCoresForms(t *testing.T) {
	t.Parallel()
	s, err := Parse([]byte(base + "services:\n  db: { cpus: 2 }\n  api: { cpus: { percent: 50, min: 1, max: 8 } }\n  web: { cpus: { percent: 25 } }\n"))
	if err != nil {
		t.Fatal(err)
	}
	if db, api, web := s.Services["db"].CPUs, s.Services["api"].CPUs, s.Services["web"].CPUs; db != (Cores{Count: 2}) || api != (Cores{Percent: 50, Min: 1, Max: 8}) || web != (Cores{Percent: 25}) || db.Share() || !api.Share() {
		t.Errorf("cores: %+v %+v %+v", db, api, web)
	}
	if got := s.Services["api"].CPUs.String(); got != "{ percent: 50, min: 1, max: 8 }" {
		t.Errorf("as written: %s", got)
	}
	for in, want := range map[string]string{
		"{ percent: 50, maximum: 8 }": "field maximum not found in a share of the host's cores",
		"{ min: 2 }":                  "a share of the host's cores states its percent",
		"{ percent: 0 }":              "percent: 0: a whole percent of the host's cores beside the one of CPU 0, 1 to 100",
		"{ percent: }":                "percent: empty: a whole percent",
		"{ percent: 50, min: 0 }":     "min: 0: at least 1 whole core; leave min out for none",
		"{ percent: 50, max: }":       "max: empty: at least 1 whole core; leave max out for none",
		"[2]":                         "a number of whole cores, or a share of the host's",
		"two":                         "cannot unmarshal",
	} {
		if _, err := Parse([]byte(base + "services:\n  db: { cpus: " + in + " }\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
	}
}

// The payload's spec is JSON: a count stays its number (a release's digest unchanged by the share's
// form), a share writes the keys it states, both read back, and an unknown field is refused.
func TestCoresJSON(t *testing.T) {
	t.Parallel()
	in := map[string]Cores{"api": {Percent: 50, Min: 1, Max: 8}, "db": {Count: 2}, "web": {Percent: 25}}
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"api":{"Percent":50,"Min":1,"Max":8},"db":2,"web":{"Percent":25}}`; string(raw) != want {
		t.Errorf("%s, want %s", raw, want)
	}
	var back map[string]Cores
	if err := json.Unmarshal(raw, &back); err != nil || back["api"] != in["api"] || back["db"] != in["db"] || back["web"] != in["web"] {
		t.Errorf("%+v, %v", back, err)
	}
	if err := json.Unmarshal([]byte(`{"db":{"Percent":25,"Maximum":1}}`), &back); err == nil || !strings.Contains(err.Error(), "Maximum") {
		t.Errorf("an unknown field: %v", err)
	}
}

// Resolve on each side of its bounds: the percent rounded down, the max a cap, the min (1 unset) a
// floor that wins over the max, a count whatever the host.
func TestCoresResolve(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		c          Cores
		free, want int
	}{
		{Cores{Count: 3}, 1, 3},
		{Cores{Count: 3}, 63, 3},
		{Cores{Percent: 50}, 3, 1},
		{Cores{Percent: 50}, 4, 2},
		{Cores{Percent: 50}, 1, 1},
		{Cores{Percent: 50}, 0, 1},
		{Cores{Percent: 100, Max: 2}, 2, 2},
		{Cores{Percent: 100, Max: 2}, 3, 2},
		{Cores{Percent: 50, Min: 2}, 3, 2},
		{Cores{Percent: 50, Min: 2}, 6, 3},
		{Cores{Percent: 50, Min: 4, Max: 4}, 2, 4},
		{Cores{Percent: 50, Min: 1, Max: 8}, 63, 8},
		{Cores{Percent: 100}, 127, 127},
	} {
		if got := c.c.Resolve(c.free); got != c.want {
			t.Errorf("%+v on %d: %d, want %d", c.c, c.free, got, c.want)
		}
	}
}

// The shares' sum rules on each side: over 100 refused, 100 alone fits; one share alone at 100 with
// no max beside a count fits no host (refused), but capped, or split among shares that round down,
// it may (not refused).
func TestSharesProblem(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		cores map[string]Cores
		want  string
	}{
		{map[string]Cores{"a": {Percent: 50}, "b": {Percent: 51}}, "the shares of the host's cores (a 50 %, b 51 %) total 101 %, over 100: lower them"},
		{map[string]Cores{"a": {Percent: 50}, "b": {Percent: 50}}, ""},
		{map[string]Cores{"a": {Percent: 100}, "e": {Count: 1}}, "the shares of the host's cores (a 100 %) total 100 %, which leaves none for the cores e ask (cpus: N): lower them"},
		{map[string]Cores{"a": {Percent: 100, Max: 2}, "e": {Count: 1}}, ""},
		{map[string]Cores{"a": {Percent: 50}, "b": {Percent: 50}, "e": {Count: 1}}, ""},
		{map[string]Cores{"a": {Percent: 99}, "e": {Count: 1}}, ""},
		{map[string]Cores{"a": {Percent: 100}}, ""},
		{map[string]Cores{"a": {Percent: 150}, "e": {Count: 1}}, ""},
	} {
		if got := SharesProblem(c.cores); got != c.want {
			t.Errorf("%+v: %q, want %q", c.cores, got, c.want)
		}
	}
}
