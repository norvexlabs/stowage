package kairos

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/norvexlabs/stowage/internal/testutil"
)

// testRoom is the /config.yaml of the ISOs these tests make.
const testRoom = 64 << 10

// testISO is an installer ISO as auroraboot makes it, its /config.yaml config, a kernel under
// /boot and another file beside it, abcdef.yaml (a name as long as config.yaml). go-diskfs
// writes an empty Joliet root for an ISO of one file, where xorriso does not.
func testISO(t *testing.T, config []byte) []byte {
	t.Helper()
	return testutil.ISO(t, map[string][]byte{"/config.yaml": config, "/abcdef.yaml": []byte("#cloud-config\n"), "/boot/kernel": bytes.Repeat([]byte("k"), 5000)})
}

// descriptor is the volume descriptor of type typ in iso (1: primary, 2: Joliet, 255: the
// terminator), as a slice of it.
func descriptor(t *testing.T, iso []byte, typ byte) []byte {
	t.Helper()
	for i := 16; i < 32; i++ {
		if d := iso[i*2048 : (i+1)*2048]; d[0] == typ {
			return d
		}
	}
	t.Fatalf("no volume descriptor of type %d", typ)
	return nil
}

// record is the directory record of iso's root directory of descriptor typ (1 or 2) whose name
// (its identifier, or its Rock Ridge name) holds name, as a slice of iso.
func record(t *testing.T, iso []byte, typ byte, name []byte) []byte {
	t.Helper()
	root := int(binary.LittleEndian.Uint32(descriptor(t, iso, typ)[156+2:]))
	dir := iso[root*2048 : root*2048+2048]
	for i := 0; i < len(dir) && dir[i] != 0; i += int(dir[i]) {
		if r := dir[i : i+int(dir[i])]; bytes.Contains(r, name) {
			return r
		}
	}
	t.Fatalf("no record holding %q", name)
	return nil
}

var jolietConfig = []byte{0, 'c', 0, 'o', 0, 'n', 0, 'f', 0, 'i', 0, 'g', 0, '.', 0, 'y', 0, 'a', 0, 'm', 0, 'l'}

// The extent is found by the Rock Ridge name (go-diskfs's identifier is CONFIG.YAM;1), and is the
// one the Joliet name gives.
func TestISOConfigExtent(t *testing.T) {
	t.Parallel()
	config := PadSeed([]byte("#cloud-config\n"), testRoom)
	iso := testISO(t, config)
	off, err := ISOConfigExtent(bytes.NewReader(iso), int64(len(iso)), testRoom)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(iso[off:off+testRoom], config) {
		t.Errorf("the extent at %d is not /config.yaml's", off)
	}
}

// Each refusal of the reader, on an ISO made wrong one way.
func TestISOConfigExtentRefuses(t *testing.T) {
	t.Parallel()
	good := testISO(t, PadSeed([]byte("#cloud-config\n"), testRoom))
	edit := func(f func(b []byte)) []byte {
		b := bytes.Clone(good)
		f(b)
		return b
	}
	put := func(rec []byte, off int, v uint32) { // a both-endian field
		binary.LittleEndian.PutUint32(rec[off:], v)
		binary.BigEndian.PutUint32(rec[off+4:], v)
	}
	for _, c := range []struct {
		name string
		iso  []byte
		room int
		want string
	}{
		{"room", good, testRoom + 1, "its /config.yaml is 65536 bytes, its disk records 65537"},
		{"short", good[:16*2048+100], testRoom, "volume descriptor 0"},
		{"not ISO", make([]byte, 40*2048), testRoom, "not an ISO 9660 image"},
		{"no primary", edit(func(b []byte) { descriptor(t, b, 1)[0] = 3 }), testRoom, "no primary volume descriptor"},
		{"no terminator", edit(func(b []byte) { descriptor(t, b, 255)[0] = 3 }), testRoom, "not an ISO 9660 image"},
		{"config missing", testutil.ISO(t, map[string][]byte{"/other.yaml": []byte("#cloud-config\n")}), testRoom, "no /config.yaml: not as Stowage publishes it"},
		{"twice", edit(func(b []byte) {
			r := record(t, b, 1, []byte("abcdef.yaml"))
			copy(r[bytes.Index(r, []byte("abcdef.yaml")):], "config.yaml")
		}), testRoom, "names /config.yaml twice"},
		{"several extents", edit(func(b []byte) { record(t, b, 1, []byte("config.yaml"))[25] |= 0x80 }), testRoom, "of several extents"},
		{"past the image", edit(func(b []byte) { put(record(t, b, 1, []byte("config.yaml")), 2, 1<<20) }), testRoom, "is past the image's"},
		{"root past the image", edit(func(b []byte) { put(descriptor(t, b, 1)[156:], 2, 1<<20) }), testRoom, "its root directory (block 1048576"},
		{"two files", edit(func(b []byte) {
			r := record(t, b, 2, jolietConfig)
			put(r, 2, binary.LittleEndian.Uint32(r[2:])+1)
		}), testRoom, "two files, by its ISO 9660 and its Joliet names"},
		{"no Joliet config", edit(func(b []byte) {
			r := record(t, b, 2, jolietConfig)
			r[bytes.Index(r, jolietConfig)+1] = 'C'
		}), testRoom, "its Joliet names: no /config.yaml"},
	} {
		if _, err := ISOConfigExtent(bytes.NewReader(c.iso), int64(len(c.iso)), c.room); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// CheckISO takes the ISO whose /config.yaml is ISOConfig of its state partition alone.
func TestCheckISO(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, c := range []struct {
		name   string
		config []byte
		want   string
	}{
		{"built", ISOConfig(10500), ""},
		{"another state", ISOConfig(10501), "is not the config it was built with"},
		{"unpadded", []byte(isoConfig), "its /config.yaml is "},
	} {
		path := filepath.Join(dir, c.name+".iso")
		if err := os.WriteFile(path, testISO(t, c.config), 0o600); err != nil {
			t.Fatal(err)
		}
		err := CheckISO(path, 10500)
		if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.want)
		}
	}
}

// PadSeed: the cloud-config, a newline, then '#' lines alone to n bytes, ending in a newline; nil
// past n. Both sides of the boundary.
func TestPadSeed(t *testing.T) {
	t.Parallel()
	if got := PadSeed([]byte("a: 1"), 5); string(got) != "a: 1\n" {
		t.Errorf("exact fit %q", got)
	}
	if got := PadSeed([]byte("a: 1"), 4); got != nil {
		t.Errorf("past n %q", got)
	}
	got := PadSeed([]byte("a: 1\n"), 300)
	if len(got) != 300 || !strings.HasPrefix(string(got), "a: 1\n#") || got[299] != '\n' || strings.Trim(string(got[5:]), "#\n") != "" || strings.Contains(string(got), "[[[") {
		t.Errorf("padded %q", got)
	}
	for l := range strings.SplitSeq(strings.TrimSuffix(string(got[5:]), "\n"), "\n") {
		if l != "" && !strings.HasPrefix(l, "#") || len(l) > 79 {
			t.Errorf("padding line %q", l)
		}
	}
}

// The ISO's directory reader takes any bytes without a panic.
func FuzzISOConfigExtent(f *testing.F) {
	f.Add(make([]byte, 20*2048))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = ISOConfigExtent(bytes.NewReader(b), int64(len(b)), 4096)
	})
}
