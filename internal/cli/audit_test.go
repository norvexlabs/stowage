package cli

import (
	"strings"
	"testing"
)

// audit's formats are one each: --sarif with --json or --all is refused, naming the flags, before
// anything is read.
func TestAuditSARIFRefusesAnotherFormat(t *testing.T) {
	t.Parallel()
	for _, other := range []string{"--json", "--all"} {
		out, err := execute(t, "-C", t.TempDir(), "audit", "--sarif", other)
		if err == nil || !strings.Contains(err.Error(), "[all json sarif]") {
			t.Errorf("--sarif %s: %v\n%s", other, err, out)
		}
	}
}
