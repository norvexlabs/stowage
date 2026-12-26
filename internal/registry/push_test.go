package registry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
)

// The check leaves no upload behind; a refusal is an answer, and an outage none.
func TestMayPush(t *testing.T) {
	t.Parallel()
	open, status := 0, http.StatusAccepted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			if status == http.StatusAccepted {
				open++
				w.Header().Set("Location", "/v2/acme/app/blobs/uploads/1")
			}
			w.WriteHeader(status)
		case http.MethodDelete:
			open--
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	repo, err := name.NewRepository(strings.TrimPrefix(srv.URL, "http://") + "/acme/app")
	if err != nil {
		t.Fatal(err)
	}
	c := New(authn.NewMultiKeychain())
	for _, x := range []struct {
		status  int
		ok, err bool
	}{{http.StatusAccepted, true, false}, {http.StatusForbidden, false, false}, {http.StatusUnauthorized, false, false}, {http.StatusServiceUnavailable, false, true}} {
		status = x.status
		if ok, err := c.MayPush(context.Background(), repo); ok != x.ok || (err != nil) != x.err || open != 0 {
			t.Errorf("%d: %v %v, %d uploads left", x.status, ok, err, open)
		}
	}
}
