package install

import (
	"crypto/elliptic"
	"crypto/tls"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/registry"
	"github.com/norvexlabs/stowage/internal/sigverify"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// TestTheCryptographyInventoryNamesEveryAlgorithm proves DESIGN's cryptography inventory names
// each curve, key type, key prefix and TLS version the code's lists hold, in the row whose "Set
// in" cell names that list, and that the code names none outside those lists.
func TestTheCryptographyInventoryNamesEveryAlgorithm(t *testing.T) {
	t.Parallel()
	root := testutil.RepoRoot(t)
	rows := inventoryRows(t, filepath.Join(root, "docs", "DESIGN.md"))
	cell := func(s string) string { return "`" + s + "`" }
	curves := func(cs ...elliptic.Curve) []string {
		n := make([]string, len(cs))
		for i, c := range cs {
			n[i] = c.Params().Name
		}
		return n
	}
	cells := func(ss []string) []string {
		n := make([]string, len(ss))
		for i, s := range ss {
			n[i] = cell(s)
		}
		return n
	}
	var keyCurves []string
	for _, c := range sigverify.KeyCurves {
		keyCurves = append(keyCurves, c.Name+" with "+c.Digest)
	}
	lists := map[string][]string{
		"frontCurves":         cells(strings.Fields(frontCurves)),
		"localCACurves":       curves(localCACurves...),
		"distrustedCACurves":  curves(distrustedCACurves...),
		"hostKeyTypes":        cells(hostKeyTypes),
		"pinnedHostKeyType":   {cell(pinnedHostKeyType)},
		"seedHostKeyCurve":    curves(seedHostKeyCurve),
		"sshKeyTypes":         cells(sshKeyTypes),
		"sigverify.KeyCurves": keyCurves,
		"sealMAC":             {cell(sealMAC)},
		"pqRecipientPrefix":   {cell(pqRecipientPrefix + "…")},
		"registry.MinTLS":     {tls.VersionName(registry.MinTLS)},
		"defaultKeyFiles":     {"`id_ecdsa.pub`"},
	}
	for list, names := range lists {
		var row []string
		for _, r := range rows {
			if strings.Contains(r[2], cell(list)) {
				if row != nil {
					t.Errorf("two rows of the cryptography inventory name %s", list)
				}
				row = r
			}
		}
		if row == nil {
			t.Errorf("no row of the cryptography inventory names %s", list)
			continue
		}
		for _, n := range names {
			if !strings.Contains(row[1], n) {
				t.Errorf("the cryptography inventory's row for %s does not name %s", list, n)
			}
		}
	}

	// A curve, an SSH key type, a TLS version or a key made is named only where a list above is
	// declared, or made from one.
	algo := regexp.MustCompile(`elliptic\.P[0-9]+\(\)|ssh\.KeyAlgo|tls\.VersionTLS1[0-9]|GenerateKey\(`)
	declared := regexp.MustCompile(`^(var|const) (localCACurves|distrustedCACurves|seedHostKeyCurve|hostKeyTypes|pinnedHostKeyType|MinTLS) |` +
		`^\{Name: "P-[0-9]+", Digest: |GenerateKey\((localCACurves\[0\]|seedHostKeyCurve),`)
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() && d.Name() == "testutil" {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(raw), "\n") {
				if algo.MatchString(line) && !declared.MatchString(strings.TrimLeft(line, "\t")) {
					rel, _ := filepath.Rel(root, p)
					t.Errorf("%s:%d names an algorithm outside the inventory's lists: %s", rel, i+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// inventoryRows are the cells of the table under DESIGN's "### 5.3 Cryptography inventory",
// its header and separator left out.
func inventoryRows(t *testing.T, design string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(design)
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	start := strings.Index(doc, "\n### 5.3 Cryptography inventory\n")
	if start < 0 {
		t.Fatal("DESIGN.md has no Cryptography inventory section")
	}
	sec := doc[start+1:]
	if end := strings.Index(sec[1:], "\n#"); end >= 0 {
		sec = sec[:end+1]
	}
	var rows [][]string
	for _, line := range strings.Split(sec, "\n") {
		if !strings.HasPrefix(line, "| ") || strings.HasPrefix(line, "| Surface |") {
			continue
		}
		c := strings.Split(strings.Trim(line, "|"), " | ")
		if len(c) != 4 {
			t.Fatalf("an inventory row has %d cells, not 4: %s", len(c), line)
		}
		rows = append(rows, c)
	}
	if len(rows) == 0 {
		t.Fatal("the Cryptography inventory has no row")
	}
	return rows
}
