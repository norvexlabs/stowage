package registry

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// An overlay's content is read as the registry's, whole or by a range, in its own repository alone;
// the registry answers for the rest, and nothing is written to either.
func TestOverlayIsReadFirstAndNeverWritten(t *testing.T) {
	t.Parallel()
	writes := 0
	reg := ggcrregistry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writes++
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")
	path := filepath.Join(t.TempDir(), "blob")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	h, _, err := v1.SHA256(strings.NewReader("0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	repo, _ := name.NewRepository(host + "/acme/app")
	o := &Overlay{}
	o.Add(repo, h, path, "")
	o.Add(repo, h, path, string(types.OCIManifestSchema1))
	c := New(authn.NewMultiKeychain(), WithOverlay(o))
	hc := &http.Client{Transport: c.rt}
	for _, x := range []struct{ method, path, ranged, want, contentRange string }{
		{"GET", "/v2/acme/app/blobs/", "", "0123456789", ""},
		{"GET", "/v2/acme/app/blobs/", "bytes=2-4", "234", "bytes 2-4/10"},
		{"GET", "/v2/acme/app/blobs/", "bytes=7-", "789", "bytes 7-9/10"},
		{"GET", "/v2/acme/app/blobs/", "bytes=8-99", "89", "bytes 8-9/10"},
		{"GET", "/v2/acme/app/blobs/", "bytes=10-", "0123456789", ""},
		{"GET", "/v2/acme/app/blobs/", "bytes=-3", "0123456789", ""},
		{"HEAD", "/v2/acme/app/blobs/", "", "", ""},
		{"GET", "/v2/acme/app/manifests/", "", "0123456789", ""},
	} {
		req, _ := http.NewRequest(x.method, srv.URL+x.path+h.String(), nil)
		if x.ranged != "" {
			req.Header.Set("Range", x.ranged)
		}
		res, err := hc.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if string(b) != x.want || res.Header.Get("Content-Range") != x.contentRange || res.StatusCode/100 != 2 {
			t.Errorf("%s %s %q: %d %q %q", x.method, x.path, x.ranged, res.StatusCode, b, res.Header.Get("Content-Range"))
		}
	}
	// Another repository's is the registry's to answer: it has none.
	other, _ := name.NewDigest(host + "/acme/other@" + h.String())
	if d, err := c.Head(context.Background(), other); err != nil || d != nil {
		t.Errorf("another repository: %v %v", d, err)
	}
	img, err := random.Image(16, 1)
	if err != nil {
		t.Fatal(err)
	}
	tag, _ := name.NewTag(host + "/acme/app:x")
	if err := c.WriteImage(context.Background(), tag, img); err == nil || !strings.Contains(err.Error(), "writes nothing to the registry") || writes != 0 {
		t.Errorf("a write: %v, %d reached the registry", err, writes)
	}
}
