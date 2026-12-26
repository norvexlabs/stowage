package install

import (
	"bytes"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/norvexlabs/stowage/internal/release"
	"github.com/norvexlabs/stowage/internal/testutil"
)

// heldTagOfAnother is a mark a prune leaves on a manifest whose release tag it retired.
const heldTagOfAnother = "held-0123456789ab"

// The VM's own installer, whose manifest names no disk, answers from the registry whether a VM of its
// release can be made again: the disk set, or a refusal naming the platform.
func TestTheVMAnswersWhetherItCanBeMadeAgain(t *testing.T) {
	t.Parallel()
	v := newVMCreate(t, "qcow2")
	v.putRelease(v.r.Manifest.Tag, v.r.Manifest)
	bundled := *v.r
	m := *v.r.Manifest
	m.Channel, m.Tag, m.Artifacts.Disks, m.Artifacts.OS = "", "", nil, ""
	bundled.Manifest = &m
	view := v.r.Spec.BundleView() // the spec an OS carries, without the VM's size
	bundled.Spec = &view
	dir := t.TempDir()
	env := func(s string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, envName), []byte(recordKey+"='notes'\n"+s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		c := vmCommand(&bundled, "", &out, io.Discard, func(bool) Prompter { return nil }, clientTimes{unit: time.Millisecond})
		c.SetArgs(append([]string{"vm", "seed", "--dir", dir}, args...))
		c.SetErr(io.Discard)
		err := c.Execute()
		return out.String(), err
	}
	ask := []string{"--json", "--disk-only", "--platform"}
	if _, err := run(append(ask, "truenas")...); err == nil || !strings.Contains(err.Error(), "is not installed yet") {
		t.Errorf("no install: %v", err)
	}
	env("STOWAGE_REGISTRY='" + v.prefix + "'\n" + ChannelVar + "='" + v.r.Manifest.Channel + "'\n")
	out, err := run(append(ask, "truenas")...)
	var d VMDiskSet
	if err != nil || json.Unmarshal([]byte(out), &d) != nil || d.Platform != "truenas" || !strings.HasSuffix(d.Disk["truenas"].Image, "@"+v.r.Manifest.Artifacts.Disks["qcow2"]) {
		t.Errorf("%v %s", err, out)
	}
	if strings.Contains(out, "app_gib") || strings.Contains(out, "disk_gib") || !strings.Contains(out, "image_gib") {
		t.Errorf("sizes the OS does not know are told, or the image's is not: %s", out)
	}
	answers := func(what string) {
		t.Helper()
		if out, err := run(append(ask, "truenas")...); err != nil || !strings.Contains(out, v.r.Manifest.Artifacts.Disks["qcow2"]) {
			t.Errorf("%s: %v %s", what, err, out)
		}
	}
	env("STOWAGE_REGISTRY='" + v.prefix + "'\n" + ChannelVar + "='beta'\n")
	answers("an install following another channel")
	env("STOWAGE_REGISTRY='" + v.prefix + "'\n")
	answers("an install following none")
	yanked := *v.r.Manifest
	yanked.Yanked = &release.Yank{Reason: "bad", Date: time.Now()}
	v.putRelease(yanked.Tag, &yanked)
	answers("a yanked release")
	v.putRelease(v.r.Manifest.Tag, v.r.Manifest)
	v.putNeedy("9.0.0-1")
	answers("a later release this Stowage cannot read")
	env("STOWAGE_REGISTRY='" + v.prefix + "'\n" + ChannelVar + "='" + v.r.Manifest.Channel + "'\n")
	out, err = run(append(ask, "vsphere")...)
	if r := oneStatusRefused(t, out); !isRefused(err) || !strings.Contains(r.Refused.Reason, "vsphere") {
		t.Errorf("a platform with no disk: %v %+v", err, r)
	}
	if _, err := run(append(ask, "truenas", "--registry", v.prefix+"/none")...); err == nil {
		t.Error("another registry given is not read")
	}
	if _, err := run("--json", "--platform", "truenas"); err == nil || !strings.Contains(err.Error(), "disk-only") {
		t.Errorf("a whole seed asked of the VM: %v", err)
	}
	// A pointer or a held mark of a channel whose release tag is gone is no release there.
	beta := *v.r.Manifest
	beta.Channel, beta.Tag = "beta", "beta-1.0.0-1"
	v.putRelease(heldTagOfAnother, &beta)
	env("STOWAGE_REGISTRY='" + v.prefix + "'\n" + ChannelVar + "='beta'\n")
	answers("a held mark on the channel followed")
	modes := view.Front.TLSModes
	view.Front.TLSModes = []string{"none", "byo"}
	answers("a front with no mode a VM is created with by default")
	view.Front.TLSModes = modes
	v.putNeedy(v.r.Manifest.Tag) // yanked by a later Stowage
	if out, err := run(append(ask, "truenas")...); err == nil || isRefused(err) || out != "" || !strings.Contains(err.Error(), "needs a-later-feature") {
		t.Errorf("its own release unreadable: %v %s", err, out)
	}
	// Another channel's copy whose disks are gone settles nothing while its own is unread.
	env("STOWAGE_REGISTRY='" + v.prefix + "'\n" + ChannelVar + "='" + v.r.Manifest.Channel + "'\n")
	beta.Artifacts.Disks = nil
	v.putRelease(beta.Tag, &beta)
	if out, err := run(append(ask, "truenas")...); err == nil || isRefused(err) || out != "" || !strings.Contains(err.Error(), "has no disk in") || !strings.Contains(err.Error(), "needs a-later-feature") {
		t.Errorf("a copy without disks, its own unread: %v %s", err, out)
	}
	bare := *v.r.Manifest
	bare.Artifacts.Disks = nil
	v.putRelease(bare.Tag, &bare)
	v.putNeedy(bare.Channel) // the channel's release, unread, may boot it
	if out, err := run(append(ask, "truenas")...); err == nil || isRefused(err) || out != "" || !strings.Contains(err.Error(), "release could not be read") {
		t.Errorf("the channel's release unread: %v %s", err, out)
	}
	v.putRelease(bare.Channel, &bare)
	out, err = run(append(ask, "truenas")...)
	if r := oneStatusRefused(t, out); !isRefused(err) || !strings.Contains(r.Refused.Reason, "has no disk in") {
		t.Errorf("a registry with no disk: %v %+v", err, r)
	}
	v.putRelease(bare.Tag, v.r.Manifest)
	v.putRelease("9.0.0-1", v.r.Manifest) // every manifest reads again
	m.Revision = 7
	out, err = run(append(ask, "truenas")...)
	if r := oneStatusRefused(t, out); !isRefused(err) || !strings.Contains(r.Refused.Reason, "(revision 7), the release this OS carries, is not in") {
		t.Errorf("a release the registry lacks: %v %+v", err, r)
	}
	m.Revision = 1
	// A release no key the OS trusts signs is no answer.
	rec := "STOWAGE_REGISTRY='" + v.prefix + "'\n" + ChannelVar + "='" + v.r.Manifest.Channel + "'\n"
	env(rec)
	bundled.Keys = map[string][]byte{"a.pub": testutil.NewKeySigner(t).PEM}
	out, err = run(append(ask, "truenas")...)
	if r := oneStatusRefused(t, out); !isRefused(err) || !strings.Contains(r.Refused.Reason, "is not signed by a key") {
		t.Errorf("an unsigned release: %v %+v", err, r)
	}
	bundled.Keys = nil
	// A mirror behind a CA of its own, which the install recorded.
	host, path, _ := strings.Cut(v.prefix, "/")
	srv := httptest.NewTLSServer(httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: host}))
	defer srv.Close()
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	mirror := strings.TrimPrefix(srv.URL, "https://") + "/" + path
	env(strings.ReplaceAll(rec, v.prefix, mirror))
	if _, err := run(append(ask, "truenas")...); err == nil {
		t.Error("a certificate nothing trusts is taken")
	}
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(filepath.Join(dir, RegistryCAFile), ca, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := run(append(ask, "truenas")...); err != nil || !strings.Contains(out, mirror) {
		t.Errorf("the recorded CA: %v %s", err, out)
	}
}
