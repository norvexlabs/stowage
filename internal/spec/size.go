package spec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Bytes is a size in bytes, written as a number of bytes or with a binary unit: 512M, 1.5G, 16Gi
// and 16GiB are all powers of 1024, a fraction of a byte dropped.
type Bytes int64

var bytesRe = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*(?:([kKmMgGtTpP])[iI]?[bB]?|[bB])?$`)

// ParseBytes reads a size as Bytes reads it.
func ParseBytes(s string) (Bytes, error) {
	m := bytesRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, fmt.Errorf("%q: a size, e.g. 512M or 16G", s)
	}
	shift := map[string]uint{"": 0, "k": 10, "m": 20, "g": 30, "t": 40, "p": 50}[strings.ToLower(m[2])]
	whole, frac, _ := strings.Cut(m[1], ".")
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || n > math.MaxInt64>>shift {
		return 0, fmt.Errorf("%q: too large", s)
	}
	b := n << shift
	if frac != "" {
		// Exact: a float would round 0.99999999999999999 up to a whole unit.
		r, _ := new(big.Rat).SetString("0." + frac)
		r.Mul(r, new(big.Rat).SetInt64(int64(1)<<shift))
		part := new(big.Int).Quo(r.Num(), r.Denom()).Int64()
		if b > math.MaxInt64-part {
			return 0, fmt.Errorf("%q: too large", s)
		}
		b += part
	}
	return Bytes(b), nil
}

func (b *Bytes) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: a size, e.g. 512M or 16G", n.Line)
	}
	v, err := ParseBytes(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	*b = v
	return nil
}

// MiB is the size in whole MiB, rounded down.
func (b Bytes) MiB() int64 { return int64(b) >> 20 }

// String renders the size in the largest binary unit it is a whole number of.
func (b Bytes) String() string {
	for _, u := range []struct {
		shift uint
		name  string
	}{{50, "P"}, {40, "T"}, {30, "G"}, {20, "M"}, {10, "K"}} {
		if b != 0 && b%(1<<u.shift) == 0 {
			return strconv.FormatInt(int64(b)>>u.shift, 10) + u.name
		}
	}
	return strconv.FormatInt(int64(b), 10)
}

// Share is a service's part of the host's RAM: Percent of it, capped at Max when Max is set, and
// never under Min when Min is set (Min wins over Max: lint refuses a Min over the Max). Written as
// the percent alone, or as { percent: N, min: 256M, max: 16G }.
type Share struct {
	Percent int
	Max     Bytes
	Min     Bytes
}

// Limit is one container's memory limit from the share on a host whose kernel shows ram bytes, the
// service run as n containers: its part of the percent, capped at its part of Max, in whole MiB;
// never under its part of Min (rounded up to the byte, so the parts together are never under
// Min), MinMemLimit, or floor (what the compose file gives the container itself). The install and
// lint both compute it here.
func (s Share) Limit(ram uint64, n int, floor Bytes) Bytes {
	n = max(n, 1)
	pct := uint64(max(s.Percent, 0))
	// Multiplied first, as hosts are: divided first only where the product would overflow.
	var whole uint64
	if ram > math.MaxUint64/100 {
		whole = ram / 100 * pct
	} else {
		whole = ram * pct / 100
	}
	part := Bytes(min(whole/uint64(n), math.MaxInt64))
	if s.Max > 0 {
		part = min(part, s.Max/Bytes(n))
	}
	const mib = Bytes(1 << 20)
	// The min's part rounded up to the byte, never to the MiB: the parts together are never
	// under Min, and a Min equal to Max gives Max's part, within a byte.
	least := s.Min / Bytes(n)
	if s.Min%Bytes(n) != 0 {
		least++
	}
	return max(part&^(mib-1), least, MinMemLimit, floor)
}

func (s *Share) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*s = Share{}
		return n.Decode(&s.Percent)
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a percent, or { percent: N, min: 256M, max: 16G }", n.Line)
	}
	if err := knownKeys(n, "a memory share", "percent", "min", "max"); err != nil {
		return err
	}
	var v struct {
		Percent int   `yaml:"percent"`
		Min     Bytes `yaml:"min"`
		Max     Bytes `yaml:"max"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	for _, b := range []struct {
		name string
		v    Bytes
	}{{"min", v.Min}, {"max", v.Max}} {
		if k := key(n, b.name); k != nil && b.v == 0 {
			return fmt.Errorf("line %d: %s: %s: a size of at least %s; leave %s out for none", k.Line, b.name, shown(k), MinMemLimit, b.name)
		}
	}
	*s = Share{Percent: v.Percent, Max: v.Max, Min: v.Min}
	return nil
}

// MarshalJSON writes a share with neither a minimum nor a maximum as its percent alone, and one
// without a minimum without the Min field: a share's digest depends on the keys it states alone.
func (s Share) MarshalJSON() ([]byte, error) {
	if s.Max == 0 && s.Min == 0 {
		return json.Marshal(s.Percent)
	}
	// Min omitted when unset: a share stating a maximum alone is written as one.
	return json.Marshal(struct {
		Percent, Max int64
		Min          int64 `json:",omitempty"`
	}{int64(s.Percent), int64(s.Max), int64(s.Min)})
}

func (s *Share) UnmarshalJSON(raw []byte) error {
	if err := json.Unmarshal(raw, &s.Percent); err == nil {
		s.Max, s.Min = 0, 0
		return nil
	}
	var v struct{ Percent, Max, Min int64 }
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("a memory share: %w", err)
	}
	*s = Share{Percent: int(v.Percent), Max: Bytes(v.Max), Min: Bytes(v.Min)}
	return nil
}

// Cores is a service's whole cores (services.<name>.cpus): a fixed Count, written as a number, or
// a share of the host's, written { percent: N, min: N, max: N }: Percent of the host's cores beside
// CPU 0's, rounded down, capped at Max when Max is set (a share without one has no cap), never under Min (1 when unset; Min wins
// over Max, and a Min over the Max is refused by Problem, which lint and the install's allocation
// both apply). The zero value asks none.
type Cores struct {
	Count   int
	Percent int
	Min     int
	Max     int
}

// MaxCores is the most whole cores a count, a share's min or its max states.
const MaxCores = 64

// Asked says whether it asks any core.
func (c Cores) Asked() bool { return c != Cores{} }

// Share says whether it is a share of the host's cores rather than a fixed count.
func (c Cores) Share() bool { return c.Count == 0 && c.Asked() }

// Resolve is its count of whole cores on a host of free cores beside CPU 0's: the install, its
// upgrade check, tune and lint all compute it here.
func (c Cores) Resolve(free int) int {
	if !c.Share() {
		return c.Count
	}
	n := max(free, 0) * c.Percent / 100
	if c.Max > 0 {
		n = min(n, c.Max)
	}
	return max(n, c.Min, 1)
}

// Problem is what is wrong with the cores as stated, with the key under cpus it is about ("" for
// the count); "" when they ask none, or whole cores the install can give. Lint and the install's
// allocation both judge them here.
func (c Cores) Problem() (key, msg string) {
	switch {
	case !c.Share():
		if c.Count != 0 && (c.Count < 1 || c.Count > MaxCores) {
			return "", fmt.Sprintf("%d: whole cores, 1 to %d", c.Count, MaxCores)
		}
	case c.Percent < 1 || c.Percent > 100:
		return ".percent", fmt.Sprintf("%d: a whole percent of the host's cores beside the one of CPU 0, 1 to 100", c.Percent)
	case c.Min < 0 || c.Min > MaxCores:
		return ".min", fmt.Sprintf("%d: whole cores, 1 to %d", c.Min, MaxCores)
	case c.Max < 0 || c.Max > MaxCores:
		return ".max", fmt.Sprintf("%d: whole cores, 1 to %d", c.Max, MaxCores)
	case c.Max > 0 && c.Min > c.Max:
		return ".min", fmt.Sprintf("%d: over the share's max %d, which it would always win over", c.Min, c.Max)
	}
	return "", ""
}

// SharesProblem is what is wrong with the services' cores together, by service, each one's own
// Problem aside: shares whose percents total over 100 ask more than the whole host (refused, as the
// memory shares' total is), and one share alone at 100 with no max beside a fixed count leaves
// that count no core on any host (several shares rounded down may leave some). "" when none.
func SharesProblem(cores map[string]Cores) string {
	total, uncapped := 0, 0
	var names, fixed []string
	for _, name := range slices.Sorted(maps.Keys(cores)) {
		c := cores[name]
		if _, bad := c.Problem(); bad != "" || !c.Asked() {
			continue
		}
		if !c.Share() {
			fixed = append(fixed, name)
			continue
		}
		total += c.Percent
		if c.Max == 0 {
			uncapped++
		}
		names = append(names, fmt.Sprintf("%s %d %%", name, c.Percent))
	}
	switch {
	case total > 100:
		return fmt.Sprintf("the shares of the host's cores (%s) total %d %%, over 100: lower them", strings.Join(names, ", "), total)
	case total == 100 && len(fixed) > 0 && len(names) == 1 && uncapped == 1:
		return fmt.Sprintf("the shares of the host's cores (%s) total 100 %%, which leaves none for the cores %s ask (cpus: N): lower them", strings.Join(names, ", "), strings.Join(fixed, ", "))
	}
	return ""
}

// String is the cores as written: the count, or the share's keys it states.
func (c Cores) String() string {
	if !c.Share() {
		return strconv.Itoa(c.Count)
	}
	parts := []string{"percent: " + strconv.Itoa(c.Percent)}
	if c.Min > 0 {
		parts = append(parts, "min: "+strconv.Itoa(c.Min))
	}
	if c.Max > 0 {
		parts = append(parts, "max: "+strconv.Itoa(c.Max))
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

func (c *Cores) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*c = Cores{}
		return n.Decode(&c.Count)
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a number of whole cores, or a share of the host's: { percent: N, min: N, max: N }", n.Line)
	}
	if err := knownKeys(n, "a share of the host's cores", "percent", "min", "max"); err != nil {
		return err
	}
	if key(n, "percent") == nil {
		return fmt.Errorf("line %d: a share of the host's cores states its percent: { percent: N, min: N, max: N }", n.Line)
	}
	var v struct {
		Percent int `yaml:"percent"`
		Min     int `yaml:"min"`
		Max     int `yaml:"max"`
	}
	if err := n.Decode(&v); err != nil {
		return err
	}
	for _, b := range []struct {
		name string
		v    int
	}{{"min", v.Min}, {"max", v.Max}} {
		if k := key(n, b.name); k != nil && b.v < 1 {
			return fmt.Errorf("line %d: %s: %s: at least 1 whole core; leave %s out for none", k.Line, b.name, shown(k), b.name)
		}
	}
	// A percent under 1 would read as no cores at all: refused here, as lint cannot tell it from none.
	if v.Percent < 1 {
		k := key(n, "percent")
		return fmt.Errorf("line %d: percent: %s: a whole percent of the host's cores beside the one of CPU 0, 1 to 100", k.Line, shown(k))
	}
	*c = Cores{Percent: v.Percent, Min: v.Min, Max: v.Max}
	return nil
}

// MarshalJSON writes a fixed count as its number, and a share with the keys it states alone: a
// release's digest depends on what its spec states, and a count's is what it was as a number.
func (c Cores) MarshalJSON() ([]byte, error) {
	if !c.Share() {
		return json.Marshal(c.Count)
	}
	return json.Marshal(struct {
		Percent int
		Min     int `json:",omitempty"`
		Max     int `json:",omitempty"`
	}{c.Percent, c.Min, c.Max})
}

func (c *Cores) UnmarshalJSON(raw []byte) error {
	*c = Cores{}
	if err := json.Unmarshal(raw, &c.Count); err == nil {
		return nil
	}
	var v struct{ Percent, Min, Max int }
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return fmt.Errorf("a service's cores: %w", err)
	}
	*c = Cores{Percent: v.Percent, Min: v.Min, Max: v.Max}
	return nil
}

// The least size `vm create` makes a VM with: the memory Kairos and the stack's engine need, and the
// app's own space on its disk (Kairos's is added to it).
const (
	MinVMMemory Bytes = 1 << 30
	MinVMDisk   Bytes = 4 << 30
)

// VMSize is the size a VM of the Kairos shape needs (Min) and runs well at (Recommended).
type VMSize struct {
	Min         *Machine `yaml:"min"`
	Recommended *Machine `yaml:"recommended"`
}

// Machine is a VM's size; a field left out is not stated, and one given is never 0.
type Machine struct {
	CPUs   int   `yaml:"cpus"`
	Memory Bytes `yaml:"memory"`
	Disk   Bytes `yaml:"disk"`
}

func (m *Machine) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a size: { cpus, memory, disk }", n.Line)
	}
	if err := knownKeys(n, "a VM size", "cpus", "memory", "disk"); err != nil {
		return err
	}
	type plain Machine
	var v plain
	if err := n.Decode(&v); err != nil {
		return err
	}
	if k := key(n, "cpus"); k != nil && v.CPUs < 1 {
		return fmt.Errorf("line %d: cpus: %s: at least 1; leave it out to state none", k.Line, shown(k))
	}
	for _, f := range []struct {
		key string
		b   Bytes
	}{{"memory", v.Memory}, {"disk", v.Disk}} {
		if k := key(n, f.key); k != nil && f.b == 0 {
			return fmt.Errorf("line %d: %s: %s: a size; leave it out to state none", k.Line, f.key, shown(k))
		}
	}
	*m = Machine(v)
	return nil
}

// knownKeys refuses a key of mapping n not in keys, as the strict decoder does elsewhere: a node a
// type decodes itself escapes it.
func knownKeys(n *yaml.Node, what string, keys ...string) error {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if k := n.Content[i].Value; !slices.Contains(keys, k) {
			return fmt.Errorf("line %d: field %s not found in %s (%s)", n.Content[i].Line, k, what, strings.Join(keys, ", "))
		}
	}
	return nil
}

// key is the value of mapping n's key k, nil when n has none.
func key(n *yaml.Node, k string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == k {
			return n.Content[i+1]
		}
	}
	return nil
}

// shown is a scalar as written, "empty" for a null.
func shown(n *yaml.Node) string {
	if n.Tag == "!!null" {
		return "empty"
	}
	return n.Value
}
