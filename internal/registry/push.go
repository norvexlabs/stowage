package registry

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// MayPush reports whether the client's account may write repo: an upload is opened there, then
// deleted. A registry that answers neither yes nor a refusal is an error.
func (c *Client) MayPush(ctx context.Context, repo name.Repository) (bool, error) {
	err := c.openUpload(ctx, repo)
	var te *transport.Error
	if errors.As(err, &te) && (te.StatusCode == http.StatusUnauthorized || te.StatusCode == http.StatusForbidden) {
		return false, nil
	}
	return err == nil, err
}

func (c *Client) openUpload(ctx context.Context, repo name.Repository) error {
	auth, err := authn.Resolve(ctx, c.keychain, repo)
	if err != nil {
		return err
	}
	rt, err := transport.NewWithContext(ctx, repo.Registry, auth, c.rt, []string{repo.Scope(transport.PushScope)})
	if err != nil {
		return err
	}
	// A blob of one byte, never sent: the session is an upload's not done, which abort deletes.
	u := &upload{hc: &http.Client{Transport: rt}, repo: repo, b: Blob{size: 1}, acked: time.Now()}
	defer u.abort(ctx)
	return u.begin(ctx)
}
