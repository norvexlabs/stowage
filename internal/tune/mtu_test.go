package tune

import (
	"os"
	"path/filepath"
	"testing"
)

// The networks' MTU is Link's whichever interface holds the default route, or when none does; the
// default route's when Link is not there.
func TestTheMTUIsTheLinks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write := func(rel, v string) {
		t.Helper()
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("sys/class/net/lan/mtu", "1500\n")
	write("sys/class/net/wan/mtu", "1430\n")
	for _, c := range []struct {
		link, route string
		want        int
	}{{"lan", "wan", 1500}, {"lan", "", 1500}, {"", "wan", 1430}, {"gone", "wan", 1430}, {"gone", "", 0}} {
		table := "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\n"
		if c.route != "" {
			table += c.route + "\t00000000\t0100A8C0\t0003\t0\t0\t100\t00000000\n"
		}
		write("proc/net/route", table)
		if got := (System{Root: root, Link: c.link}).MTU(); got != c.want {
			t.Errorf("link %q, default route on %q: %d, want %d", c.link, c.route, got, c.want)
		}
	}
}
