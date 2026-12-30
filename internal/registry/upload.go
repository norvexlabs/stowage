package registry

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// A file blob's upload, in Unit: tests shorten the unit.
var (
	// uploadUnit scales every wait below.
	uploadUnit = time.Second
	// chunkMin and chunkMax bound a chunk; a registry that needs larger ones says so
	// (OCI-Chunk-Min-Length). Small enough that a chunk is acknowledged within uploadStall down
	// to about 4 KB/s.
	chunkMin int64 = 1 << 20
	chunkMax int64 = 64 << 20
)

const (
	// chunkTime is about how long a chunk takes, at the rate the last one went.
	chunkTime = 60
	// uploadStall is how long an upload goes on with no byte acknowledged, and a request with no
	// byte sent, before it fails.
	uploadStall = 5 * 60
	// retryWait is the first wait before a retry, doubled on each failure in a row up to retryMax.
	retryWait = 2
	retryMax  = 60
	// abortWait bounds the deletion of an upload given up.
	abortWait = 10
	// progressEvery is how often a push logs its progress.
	progressEvery = 30
)

// commitRate is the slowest a registry is waited for to verify or move a blob it was sent whole,
// in bytes per uploadUnit: a commit's response is awaited for commitWait. A variable for tests.
var commitRate int64 = 20 << 20

// commitWait bounds a commit of n bytes: the client's response bound, and the time the registry
// takes over the blob at commitRate.
func commitWait(n int64) time.Duration {
	return responseWait + time.Duration(n/commitRate)*uploadUnit
}

// maxSessions bounds the upload sessions of one blob.
const maxSessions = 4

// errSessions is a registry that keeps losing an upload.
var errSessions = errors.New("the registry lost the upload")

// errChunkRefused is a registry refusing chunks: the first of an upload, or the smallest one before
// it acknowledged a whole chunk that large. It takes the blob in one stream only.
var errChunkRefused = errors.New("the registry refuses chunked uploads")

// pushFile pushes a file blob in chunks (the OCI distribution spec's chunked upload): after a
// failure the upload resumes from the last byte the registry acknowledged, and it fails, naming
// the blob, when no byte is acknowledged for uploadStall. A registry that refuses chunks gets the
// blob in one stream; one that takes small ones alone gets it in one request first, as fast as the
// link, and by chunks once such a request failed (chunkCeiling.whole).
func (c *Client) pushFile(ctx context.Context, repo name.Repository, b Blob) error {
	auth, err := authn.Resolve(ctx, c.keychain, repo)
	if err != nil {
		return err
	}
	scopes := []string{repo.Scope(transport.PushScope)}
	rt, err := transport.NewWithContext(ctx, repo.Registry, auth, c.rt, scopes)
	if err != nil {
		return err
	}
	var content io.ReaderAt = b.section
	if b.section == nil {
		f, err := os.Open(b.path)
		if err != nil {
			return err
		}
		defer f.Close()
		content = f
	}
	// The commit's response comes once the registry verified (or moved) the whole blob: it goes
	// through the client's waiting transport, authenticated when a commit is first sent.
	commitClient := func() (*http.Client, error) {
		crt, err := transport.NewWithContext(ctx, repo.Registry, auth, c.waiting(), scopes)
		if err != nil {
			return nil, err
		}
		return &http.Client{Transport: crt}, nil
	}
	u := &upload{
		hc:           &http.Client{Transport: rt},
		commitClient: commitClient,
		repo:         repo,
		b:            b,
		content:      content,
		log:          c.log,
		progress:     c.progress,
		label:        cmpLabel(b),
		chunk:        chunkMin,
		least:        chunkMin,
		ceiling:      c.ceiling(repo),
	}
	err = u.run(ctx)
	if u.progress != nil {
		u.progress.ProgressDone(progressLabel(b))
	}
	if err != nil {
		u.abort(ctx)
	}
	if errors.Is(err, errChunkRefused) || errors.Is(err, errSessions) {
		u.logf("push %s: %v; pushing it in one stream", u.label, err)
		// Its commit, as a chunked one's, comes once the registry verified the whole blob.
		return remote.WriteLayer(repo, b.layer(), remote.WithContext(withHeaderWait(ctx, commitWait(b.size))), remote.WithAuthFromKeychain(c.keychain), remote.WithTransport(c.waiting()))
	}
	return err
}

// ceiling is the largest chunk repo's registry takes, shared by every upload of this client to it:
// a registry caps a request's body whatever the repository.
func (c *Client) ceiling(repo name.Repository) *chunkCeiling {
	v, _ := c.ceilings.LoadOrStore(repo.RegistryStr(), new(chunkCeiling))
	return v.(*chunkCeiling)
}

// probeAfter is how many chunks a registry takes whole at its ceiling before a larger
// one is tried.
const probeAfter = 4

// chunkCeiling is the largest chunk a registry takes: none until it refused one for its size.
// A chunk refused for its size lowers it to half that chunk, or to the largest chunk taken whole
// under it when that is larger; probeAfter chunks taken whole at the ceiling since the last
// refusal or rise raise it
// halfway to the smallest chunk refused, never to it. A ceiling a transient refusal lowered
// climbs back towards the chunk refused; one under the registry's cap settles under it, within a
// gap of the least chunk (each probe refused halves the gap).
type chunkCeiling struct {
	mu      sync.Mutex
	limit   int64 // the largest chunk sent; 0 none
	refused int64 // the smallest chunk refused for its size
	took    int64 // the largest chunk taken whole under refused
	streak  int   // chunks taken whole at limit since the last refusal or rise
	// whole is whether a blob goes up in one request, with no range: the registry refused a chunk for
	// its size alone, naming the bytes it holds (ghcr.io over 4 MiB, a round trip each), and no
	// such request failed (failed: never again).
	whole, failed bool
}

func (c *chunkCeiling) oneRequest() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.whole
}

// tryWhole has the next blobs go up in one request, unless one failed; it reports whether they do.
func (c *chunkCeiling) tryWhole() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.whole = !c.failed
	return c.whole
}

func (c *chunkCeiling) wholeFailed() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.whole, c.failed = false, true
}

func (c *chunkCeiling) get() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.limit
}

// refuse records a chunk of n bytes (over least) refused for its size; a lower ceiling (another
// upload's) stays.
func (c *chunkCeiling) refuse(n, least int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.streak = 0
	if c.refused == 0 || n < c.refused {
		c.refused = n
	}
	if c.took >= c.refused {
		c.took = 0
	}
	l := max(n/2, least, c.took)
	if c.limit == 0 || l < c.limit {
		c.limit = l
	}
}

// take records a chunk of n bytes taken whole, and returns the ceiling when this raises it (0
// otherwise): the probeAfter-th at the ceiling, the smallest chunk refused more than least above
// it.
func (c *chunkCeiling) take(n, least int64) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.limit == 0 || n >= c.refused { // none, or sent before the refusal
		return 0
	}
	c.took = max(c.took, n)
	if n < c.limit {
		return 0
	}
	if c.streak++; c.streak < probeAfter || c.refused-c.limit <= least {
		return 0
	}
	c.streak = 0
	c.limit += (c.refused - c.limit) / 2
	return c.limit
}

// cmpLabel names a blob in messages: its title, with its digest.
func cmpLabel(b Blob) string {
	if t := b.Annotations[TitleAnnotation]; t != "" {
		return t + " (" + b.digest.String() + ")"
	}
	return b.digest.String()
}

// progressLabel names a blob on a progress bar (blobLabel).
func progressLabel(b Blob) string { return blobLabel(b.Annotations, b.digest) }

type upload struct {
	hc       *http.Client
	commitHC *http.Client // hc, with the commit's bound on its response; made by commitClient
	// commitClient makes commitHC, when a commit is first sent.
	commitClient func() (*http.Client, error)
	// committing is set when every byte is acknowledged and a commit is first sent: the stall is
	// counted from then, not from each attempt, and bounded by commitWait at least. A byte
	// acknowledged again (a new session) clears it.
	committing bool
	repo       name.Repository
	b          Blob
	content    io.ReaderAt
	verified   bool // an archive's content was checked against the digest
	log        io.Writer
	progress   Progress // shown the bytes acknowledged, in place of the progress lines while it shows them
	label      string
	loc        *url.URL  // the upload session
	off        int64     // the bytes the registry acknowledged
	sessions   int       // the sessions begun
	checked    bool      // the registry was asked whether it holds the blob
	ever       bool      // the registry acknowledged a chunk once
	took       int64     // the largest chunk the registry acknowledged whole
	again      int       // the retries of a chunk that cannot shrink at this offset (sized)
	patched    bool      // a chunk was sent in this session
	whole      bool      // this session's request holds the whole blob
	from       time.Time // the session began: the rate is measured from then
	lostAt     int64     // the bytes the last session lost held
	chunk      int64
	last       int64         // the last chunk's length
	reach      int64         // the furthest byte sent in this session: a registry holds no more
	least      int64         // the smallest chunk but the last
	ceiling    *chunkCeiling // the largest chunk the registry takes
	acked      time.Time     // when the registry last acknowledged a byte (or the upload began)
	logged     time.Time     // when a progress line was last logged
	read       atomic.Int64  // the bytes of the last request's body read
	sent       atomic.Int64  // when a request's body was last read, in Unix nanoseconds
}

func (u *upload) logf(format string, a ...any) {
	if u.log != nil {
		fmt.Fprintf(u.log, format+"\n", a...)
	}
}

func (u *upload) url(path string) *url.URL {
	return &url.URL{Scheme: "https", Host: u.repo.RegistryStr(), Path: "/v2/" + u.repo.RepositoryStr() + path}
}

// stalled is the error once no byte was acknowledged for uploadStall. Bytes sent are no
// progress: a link that drops everything still takes a socket buffer's worth on each attempt.
func (u *upload) stalled(err error) error {
	bound := uploadStall * uploadUnit
	if u.committing {
		bound = max(bound, commitWait(u.b.size))
	}
	if time.Since(u.acked) < bound {
		return nil
	}
	if u.committing {
		return fmt.Errorf("push %s: not committed in %s since every byte was acknowledged: %w", u.label, bound, err)
	}
	return fmt.Errorf("push %s: no byte acknowledged for %s, at %d of %d bytes: %w", u.label, bound, u.off, u.b.size, err)
}

// show shows done bytes of the blob gone up: on the progress bar, else on a line now and then.
func (u *upload) show(done int64) {
	shown := u.progress != nil && u.progress.Progress(progressLabel(u.b), done, u.b.size)
	if !shown && time.Since(u.logged) >= progressEvery*uploadUnit && done < u.b.size {
		u.logged = time.Now()
		rate := float64(done) / time.Since(u.from).Seconds()
		u.logf("push %s: %s of %s (%d %%), %s/s", u.label, size(done), size(u.b.size), done*100/u.b.size, size(int64(rate)))
	}
}

// showing shows, every unit until the function it returns is called, the bytes the blob's one
// request sent: the registry acknowledges none before its end.
func (u *upload) showing() (stop func()) {
	done, ended := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		t := time.NewTicker(uploadUnit)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				u.show(u.read.Load())
			}
		}
	}()
	return func() { close(done); <-ended }
}

func (u *upload) run(ctx context.Context) error {
	u.acked, u.from = time.Now(), time.Now()
	start := time.Now()
	u.logged = start
	wait := retryWait * uploadUnit
	for {
		var err error
		switch {
		case !u.checked:
			var ok bool
			if ok, err = u.exists(ctx); err == nil {
				if ok {
					return nil
				}
				if err := u.verify(ctx); err != nil {
					return fmt.Errorf("push %s: %w", u.label, err)
				}
				u.checked = true
			}
		case u.loc == nil:
			err = u.begin(ctx)
			u.whole = u.ceiling.oneRequest()
		case u.off < u.b.size:
			err = u.patch(ctx)
		default:
			if err = u.commit(ctx); err == nil {
				if d := time.Since(start); d >= progressEvery*uploadUnit {
					u.logf("push %s: %s in %s", u.label, size(u.b.size), d.Round(time.Second))
				}
				return nil
			}
		}
		if err == nil {
			wait = retryWait * uploadUnit
			u.show(u.off)
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errChunkRefused) || errors.Is(err, errSessions) {
			return err
		}
		if u.whole && u.patched && u.off == 0 && !denied(err) {
			u.logf("push %s: %v; again by chunks, from the first byte", u.label, err)
			u.ceiling.wholeFailed()
			u.restart(ctx)
			u.acked = time.Now()
			continue
		}
		if final(err) {
			return fmt.Errorf("push %s: %w", u.label, err)
		}
		if s := u.stalled(err); s != nil {
			return s
		}
		u.logf("push %s: %v; again in %s, from the last byte acknowledged", u.label, err, wait.Round(time.Second))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, retryMax*uploadUnit)
		if u.last > 0 && u.off < u.b.size {
			u.chunk = min(u.chunk, u.last) // a last chunk shorter than the chunk
		}
		u.chunk = u.bounded(u.chunk / 2)
		if u.loc != nil {
			u.resync(ctx)
		}
	}
}

// verify reads an archive's blob whole, once, before any of it is sent: content that is not its
// digest's is refused here, whatever the registry would say of it. The time it takes is no stall.
func (u *upload) verify(ctx context.Context) error {
	if u.b.section == nil || u.verified {
		return nil
	}
	r, err := u.b.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	if _, err := io.Copy(io.Discard, readerFunc(func(p []byte) (int, error) {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		return r.Read(p)
	})); err != nil {
		return err
	}
	u.verified, u.acked = true, time.Now()
	return nil
}

// do sends req with a watchdog: the request is cancelled once nothing was acknowledged for
// uploadStall and its body was not read for as long.
func (u *upload) do(ctx context.Context, req *http.Request) (*http.Response, error) {
	return u.doOn(ctx, u.hc, req, uploadStall*uploadUnit)
}

// doOn is do through hc, with stall the watchdog's bound.
func (u *upload) doOn(ctx context.Context, hc *http.Client, req *http.Request, stall time.Duration) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	u.sent.Store(time.Now().UnixNano())
	acked := u.acked
	done := make(chan struct{})
	defer close(done)
	go func() {
		t := time.NewTicker(stall / 8)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				if time.Since(time.Unix(0, u.sent.Load())) >= stall && time.Since(acked) >= stall {
					cancel()
					return
				}
			}
		}
	}()
	resp, err := hc.Do(req.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	// The body is read here, under the watchdog.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	if err != nil {
		return nil, err
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	return resp, nil
}

// final reports whether err is a refusal no retry changes: the credentials, the repository, a
// registry that takes no push, the blob's digest or size, or any other request refused (400) but
// an upload session lost. A session lost (404, 416, 400 BLOB_UPLOAD_*), a request timed out (408),
// a chunk too large (413, or a 416 the session survives: see sized), a rate limit (429) and a
// server error are retried.
func final(err error) bool {
	var te *transport.Error
	if !errors.As(err, &te) {
		return false
	}
	if refusal(te) {
		return true
	}
	switch te.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusMethodNotAllowed:
		return true
	case http.StatusBadRequest:
		return !sessionLost(te)
	}
	return false
}

// denied reports whether err refuses the push itself, whatever way the blob is sent.
func denied(err error) bool {
	var te *transport.Error
	return errors.As(err, &te) && (refusal(te) || te.StatusCode == http.StatusUnauthorized || te.StatusCode == http.StatusForbidden)
}

// refusal reports whether the registry names a refusal of the push itself, whatever the request.
func refusal(te *transport.Error) bool {
	for _, d := range te.Errors {
		switch d.Code {
		case transport.DigestInvalidErrorCode, transport.SizeInvalidErrorCode, transport.NameUnknownErrorCode,
			transport.NameInvalidErrorCode, transport.DeniedErrorCode, transport.UnsupportedErrorCode:
			return true
		}
	}
	return false
}

// sessionLost reports whether a refusal is the registry no longer holding the upload where the
// client left it.
func sessionLost(te *transport.Error) bool {
	switch te.StatusCode {
	case http.StatusNotFound, http.StatusRequestedRangeNotSatisfiable:
		return true
	}
	for _, d := range te.Errors {
		if d.Code == transport.BlobUploadInvalidErrorCode || d.Code == transport.BlobUploadUnknownErrorCode {
			return true
		}
	}
	return false
}

// lost drops the session, deleted (it may still hold what was sent): the blob is looked for
// again (a commit whose answer was lost may have landed), then a new session starts from the
// first byte.
func (u *upload) lost(ctx context.Context) {
	u.abort(ctx)
	u.loc, u.checked, u.lostAt = nil, false, u.off
}

// restart drops the session to send the blob another way, which is no session the registry lost.
func (u *upload) restart(ctx context.Context) {
	u.lost(ctx)
	u.sessions, u.whole = 0, false
}

func (u *upload) exists(ctx context.Context) (bool, error) {
	req, err := http.NewRequest(http.MethodHead, u.url("/blobs/"+u.b.digest.String()).String(), nil)
	if err != nil {
		return false, err
	}
	resp, err := u.do(ctx, req)
	if err != nil {
		return false, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, transport.CheckError(resp, http.StatusOK)
}

// begin opens an upload session, from the first byte. A registry that loses the upload more
// than maxSessions times fails it: every byte is sent again, so acknowledged bytes are no bound.
func (u *upload) begin(ctx context.Context) error {
	if u.sessions == maxSessions {
		return fmt.Errorf("%w %d times", errSessions, maxSessions)
	}
	req, err := http.NewRequest(http.MethodPost, u.url("/blobs/uploads/").String(), nil)
	if err != nil {
		return err
	}
	resp, err := u.do(ctx, req)
	if err != nil {
		return err
	}
	if err := transport.CheckError(resp, http.StatusAccepted); err != nil {
		return err
	}
	loc, err := location(req.URL, resp)
	if err != nil {
		return err
	}
	u.loc, u.off, u.patched, u.reach, u.last, u.again = loc, 0, false, 0, 0, 0
	u.from = time.Now()
	u.sessions++
	if u.sessions > 1 {
		u.logf("push %s: the registry lost the upload at %s; a new one, from the first byte", u.label, size(u.lostAt))
	}
	if n, err := strconv.ParseInt(resp.Header.Get("OCI-Chunk-Min-Length"), 10, 64); err == nil && n > u.least {
		u.least = n
		u.chunk = max(u.chunk, n)
	}
	return nil
}

// location is the upload session a response names, resolved against the request's URL.
func location(base *url.URL, resp *http.Response) (*url.URL, error) {
	l := resp.Header.Get("Location")
	if l == "" {
		return nil, errors.New("the registry names no upload location")
	}
	return base.Parse(l)
}

// acknowledged is the bytes a response's Range header (0-<last byte>) says the registry holds, or
// -1 when it has none. "0-0" is one byte, or nothing when before (the bytes held or sent so far)
// is 0, as registries answer it for an empty upload.
func acknowledged(resp *http.Response, before int64) int64 {
	r := strings.TrimPrefix(resp.Header.Get("Range"), "bytes=")
	first, last, ok := strings.Cut(r, "-")
	if !ok || first != "0" {
		return -1
	}
	n, err := strconv.ParseInt(last, 10, 64)
	if err != nil || n < 0 || n == math.MaxInt64 {
		return -1
	}
	if n == 0 && before == 0 {
		return 0
	}
	return n + 1
}

// patch sends the next chunk. The first chunk of a session, before any was acknowledged, refused
// as a request the registry does not take (400, 405, 416, 501) is the registry refusing chunks:
// it cannot be a session lost, nothing was sent to it yet.
func (u *upload) patch(ctx context.Context) error {
	fresh := !u.ever && !u.patched
	u.patched = true
	n := min(u.bounded(u.chunk), u.b.size-u.off)
	whole := u.whole && u.off == 0
	if whole {
		n = u.b.size
	}
	off := u.off
	u.last, u.reach = n, max(u.reach, off+n)
	body := func() io.Reader {
		u.read.Store(0)
		return &touch{io.NewSectionReader(u.content, off, n), &u.sent, &u.read}
	}
	req, err := http.NewRequest(http.MethodPatch, u.loc.String(), body())
	if err != nil {
		return err
	}
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(body()), nil }
	req.ContentLength = n
	req.Header.Set("Content-Type", "application/octet-stream")
	if !whole {
		req.Header.Set("Content-Range", fmt.Sprintf("%d-%d", off, off+n-1))
	}
	t0 := time.Now()
	hc, stall := u.hc, uploadStall*uploadUnit
	if whole {
		ctx = withHeaderWait(ctx, commitWait(n))
		if hc, err = u.waiting(); err != nil {
			return err
		}
	}
	stop := func() {}
	if whole {
		stall = max(stall, commitWait(n))
		stop = u.showing()
	}
	resp, err := u.doOn(ctx, hc, req, stall)
	stop()
	if err != nil {
		return err
	}
	if err := transport.CheckError(resp, http.StatusAccepted, http.StatusNoContent); err != nil {
		te := (*transport.Error)(nil)
		named := errors.As(err, &te) && refusal(te)
		switch resp.StatusCode {
		case http.StatusBadRequest, http.StatusMethodNotAllowed, http.StatusRequestedRangeNotSatisfiable, http.StatusNotImplemented:
			if fresh && !whole && !named {
				return fmt.Errorf("%w: %w", errChunkRefused, err)
			}
		}
		if whole {
			return err // run goes on by chunks
		}
		if !named && (resp.StatusCode == http.StatusRequestEntityTooLarge || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable) {
			return u.sized(ctx, resp, n, err)
		}
		if !named && te != nil && sessionLost(te) {
			u.lost(ctx)
		}
		return err
	}
	if loc, err := location(u.loc, resp); err == nil {
		u.loc = loc
	}
	got := acknowledged(resp, off+n)
	if got < 0 {
		got = off + n
	}
	if got <= off || got > off+n {
		u.lost(ctx)
		return fmt.Errorf("the registry acknowledged %d bytes after a chunk of %d-%d", got, off, off+n-1)
	}
	u.advance(got)
	u.ever = true
	if got == off+n && !whole {
		u.took = max(u.took, n)
		if c := u.ceiling.take(n, u.least); c > 0 {
			u.logf("push %s: the registry took %d chunks of %s; chunks of up to %s from now", u.label, probeAfter, size(n), size(c))
		}
	}
	if d := time.Since(t0).Seconds(); d > 0 {
		rate := float64(got-off) / d
		u.chunk = u.bounded(int64(rate * chunkTime * uploadUnit.Seconds()))
	}
	return nil
}

// bounded is a chunk of about n bytes: at most chunkMax and the registry's ceiling, at least the
// smallest chunk it takes.
func (u *upload) bounded(n int64) int64 {
	n = min(n, chunkMax)
	if c := u.ceiling.get(); c > 0 {
		n = min(n, c)
	}
	return max(n, u.least)
}

// sized answers a 413 or a 416 to a chunk of n bytes that names no refusal of the push, from the
// bytes the refusal's own Range says the session holds, else from the session's status. A session the registry no longer knows is lost; one further on goes on from
// there at once, one behind is retried from there. Otherwise — the session at the acknowledged
// offset, a 413 the status does not explain, a 416 whose status cannot be read — it is a refusal
// of the chunk's size (a registry that caps a request's body answers it, ghcr.io a 416 over
// 4 MiB): the registry's ceiling drops (chunkCeiling.refuse) for every later chunk of this
// client to it, and the chunk is sent again, smaller, from the last byte acknowledged — at once,
// or after a retry's wait and a new look at the session when its status could not be read. A
// chunk that cannot shrink (the smallest the upload takes, or a last one under it) is retried,
// sizeRetries times at most, when the registry took a whole chunk as large; past that, or before
// it took one, it is a registry that takes no chunk that small (errChunkRefused). A 416 whose
// own Range tells the size refused has the blob sent in one request, until one failed, when less than
// that chunk is held: a slow link meets the cap late, and keeps what it sent.
func (u *upload) sized(ctx context.Context, resp *http.Response, n int64, err error) error {
	got, lost := acknowledged(resp, u.off), false
	told := got >= 0 && got <= u.reach
	if !told {
		got, lost = u.held(ctx)
	}
	switch {
	case lost:
		u.lost(ctx)
		return err
	case got > u.off:
		u.advance(got)
		return nil
	case got >= 0 && got < u.off:
		u.advance(got)
		return err
	}
	if n <= u.least {
		if u.took >= n && u.again < sizeRetries {
			u.again++
			return err
		}
		if u.took >= n {
			return fmt.Errorf("%w: a chunk of %s refused %d times in a row: %w", errChunkRefused, size(n), u.again+1, err)
		}
		return fmt.Errorf("%w: a chunk of %s refused: %w", errChunkRefused, size(n), err)
	}
	u.ceiling.refuse(n, u.least)
	u.logf("push %s: the registry refuses a chunk of %s; chunks of at most %s from now", u.label, size(n), size(max(u.ceiling.get(), u.least)))
	if told && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && n > u.off && u.ceiling.tryWhole() {
		u.logf("push %s: in one request", u.label)
		u.restart(ctx)
		return nil
	}
	if got < 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		return err // run cuts the chunk, as after any failure
	}
	u.chunk = u.bounded(u.chunk)
	return nil
}

// sizeRetries bounds the retries of a chunk that cannot shrink, refused for its size, at one offset.
const sizeRetries = 3

func (u *upload) advance(to int64) {
	if to > u.off {
		u.acked, u.committing, u.again = time.Now(), false, 0
	}
	u.off = to
}

// resync reads the session's progress after a failure. A registry that cannot tell keeps the
// offset last acknowledged; one that lost the session gets a new one.
func (u *upload) resync(ctx context.Context) {
	got, lost := u.held(ctx)
	switch {
	case lost:
		u.lost(ctx)
	case got >= 0:
		u.advance(got)
	}
}

// held asks the registry for the bytes the session holds: -1 when it cannot tell, and lost when it
// no longer knows the session (404, 416, or 400 BLOB_UPLOAD_*, as one that cancels an upload
// resumed at another offset answers) or claims bytes never sent to it. A refusal by a page the
// registry redirects to tells nothing: ghcr.io serves no status, and sends the request to its web
// site, which answers 404.
func (u *upload) held(ctx context.Context) (got int64, lost bool) {
	req, err := http.NewRequest(http.MethodGet, u.loc.String(), nil)
	if err != nil {
		return -1, false
	}
	resp, err := u.do(ctx, req)
	if err != nil {
		return -1, false
	}
	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusOK, http.StatusAccepted:
		got := acknowledged(resp, u.off)
		if got > u.reach {
			return -1, true
		}
		if got >= 0 {
			if loc, err := location(u.loc, resp); err == nil {
				u.loc = loc
			}
			return got, false
		}
		return -1, false
	}
	if resp.Request != nil && resp.Request.URL.String() != req.URL.String() {
		return -1, false
	}
	te := (*transport.Error)(nil)
	return -1, errors.As(transport.CheckError(resp), &te) && sessionLost(te)
}

// waiting is the client that awaits the answer to a request holding, or closing, the whole blob.
func (u *upload) waiting() (*http.Client, error) {
	if u.commitHC == nil {
		hc, err := u.commitClient()
		if err != nil {
			return nil, err
		}
		u.commitHC = hc
	}
	return u.commitHC, nil
}

// commit closes the session with the blob's digest, its response awaited for commitWait, and
// the upload's stall counted from the first commit sent. A commit whose answer was lost may have
// landed: the blob is looked for before the next attempt.
func (u *upload) commit(ctx context.Context) error {
	wait := commitWait(u.b.size)
	if !u.committing {
		u.acked, u.committing = time.Now(), true
	}
	hc, err := u.waiting()
	if err != nil {
		return err
	}
	q := u.loc.Query()
	q.Set("digest", u.b.digest.String())
	l := *u.loc
	l.RawQuery = q.Encode()
	req, err := http.NewRequest(http.MethodPut, l.String(), nil)
	if err != nil {
		return err
	}
	req.ContentLength = 0
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := u.doOn(withHeaderWait(ctx, wait), hc, req, max(wait, uploadStall*uploadUnit))
	if err == nil {
		if err = transport.CheckError(resp, http.StatusCreated, http.StatusNoContent); err == nil {
			return nil
		}
		if te := (*transport.Error)(nil); errors.As(err, &te) && sessionLost(te) {
			u.lost(ctx) // run looks for the blob before a new session
			return err
		}
	}
	if ok, herr := u.exists(ctx); herr == nil && ok {
		return nil
	}
	return err
}

// abort deletes the upload session, when one is open: a push that failed, or goes on in one
// stream, leaves none behind. A session that holds every byte is left: its commit may be under
// way. It is not cancelled with ctx, but bounded to abortWait.
func (u *upload) abort(ctx context.Context) {
	if u.loc == nil || u.off >= u.b.size {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortWait*uploadUnit)
	defer cancel()
	if req, err := http.NewRequest(http.MethodDelete, u.loc.String(), nil); err == nil {
		_, _ = u.do(ctx, req)
	}
}

// touch records when its reader is read.
type touch struct {
	r    io.Reader
	when *atomic.Int64
	read *atomic.Int64
}

func (t *touch) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.when.Store(time.Now().UnixNano())
		t.read.Add(int64(n))
	}
	return n, err
}

// size renders a byte count.
func size(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	d, e := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		d *= unit
		e++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(d), "KMGTPE"[e])
}
