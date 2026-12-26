package registry

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// Overlay is content a client reads as if its registry held it: a build's result another job reads
// before anything is pushed. A digest it does not hold is read from the registry.
type Overlay struct {
	mu    sync.RWMutex
	files map[string]overlaid
}

type overlaid struct {
	path      string
	mediaType string
}

func overlayKey(repo, digest string) string { return repo + "@" + digest }

// Add gives the overlay the file at path as the manifest or the blob digest of repo; a manifest has
// its media type, a blob none.
func (o *Overlay) Add(repo name.Repository, digest v1.Hash, path, mediaType string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.files == nil {
		o.files = map[string]overlaid{}
	}
	kind := "blobs/"
	if mediaType != "" {
		kind = "manifests/"
	}
	o.files[overlayKey(repo.RegistryStr()+"/v2/"+repo.RepositoryStr()+"/"+kind, digest.String())] = overlaid{path, mediaType}
}

// WithOverlay has the client read o's content before the registry's, and refuse every write: its
// reads are not of what the registry holds.
func WithOverlay(o *Overlay) Option { return func(c *Client) { c.overlay = o } }

// Overlay is what the client reads before its registry (WithOverlay), nil for one that reads that alone.
func (c *Client) Overlay() *Overlay { return c.overlay }

func (o *Overlay) get(key string) (overlaid, bool) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	f, ok := o.files[key]
	return f, ok
}

// overlay is the transport of a client with an Overlay.
type overlay struct {
	content *Overlay
	next    http.RoundTripper
}

func (o overlay) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(r.URL.Path, "/v2/") {
		return o.next.RoundTrip(r) // a token
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return nil, fmt.Errorf("%s %s: a job that builds writes nothing to the registry", r.Method, r.URL.Path)
	}
	i := strings.LastIndex(r.URL.Path, "/")
	f, ok := o.content.get(overlayKey(r.URL.Host+r.URL.Path[:i+1], r.URL.Path[i+1:]))
	if !ok {
		return o.next.RoundTrip(r)
	}
	file, err := os.Open(f.path)
	if err != nil {
		return nil, err
	}
	st, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, err
	}
	from, n, status := int64(0), st.Size(), http.StatusOK
	h := http.Header{"Docker-Content-Digest": {r.URL.Path[i+1:]}, "Content-Type": {"application/octet-stream"}}
	if f.mediaType != "" {
		h.Set("Content-Type", f.mediaType)
	}
	if a, b, ok := byteRange(r.Header.Get("Range"), st.Size()); ok {
		from, n, status = a, b-a+1, http.StatusPartialContent
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, st.Size()))
	}
	h.Set("Content-Length", strconv.FormatInt(n, 10))
	res := &http.Response{Status: http.StatusText(status), StatusCode: status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1, Header: h, ContentLength: n, Request: r}
	if r.Method == http.MethodHead {
		file.Close()
		res.Body = io.NopCloser(bytes.NewReader(nil))
		return res, nil
	}
	res.Body = struct {
		io.Reader
		io.Closer
	}{io.NewSectionReader(file, from, n), file}
	return res, nil
}

// byteRange is the one range `bytes=a-b` or `bytes=a-` asks of size bytes; ok is false for any other
// header, which is answered whole.
func byteRange(h string, size int64) (a, b int64, ok bool) {
	s, found := strings.CutPrefix(h, "bytes=")
	from, to, dash := strings.Cut(s, "-")
	if !found || !dash {
		return 0, 0, false
	}
	a, err := strconv.ParseInt(from, 10, 64)
	if err != nil || a < 0 || a >= size {
		return 0, 0, false
	}
	if to == "" {
		return a, size - 1, true
	}
	b, err = strconv.ParseInt(to, 10, 64)
	if err != nil || b < a {
		return 0, 0, false
	}
	return a, min(b, size-1), true
}
