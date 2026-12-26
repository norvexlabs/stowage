package publish

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

func signingDigest(t *testing.T, n int) name.Digest {
	t.Helper()
	d, err := name.NewDigest(fmt.Sprintf("registry.test/notes@sha256:%064x", n))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// Digests are signed at once, up to signers of them: each waits until that many are being signed.
func TestDigestsAreSignedAtOnce(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	now, most := 0, 0
	full := make(chan struct{})
	var all []signing
	for i := range signers * 2 {
		all = append(all, signing{signingDigest(t, i), func(context.Context) error {
			mu.Lock()
			now++
			most = max(most, now)
			if now == signers {
				select {
				case <-full:
				default:
					close(full)
				}
			}
			mu.Unlock()
			select {
			case <-full:
			case <-time.After(5 * time.Second):
				return errors.New("the others wait for this one")
			}
			mu.Lock()
			now--
			mu.Unlock()
			return nil
		}})
	}
	if err := signEach(context.Background(), all); err != nil {
		t.Fatal(err)
	}
	eq(t, "signed at once", most, signers)
}

// What is signed on one digest is signed one after another, in order: its index on a registry
// without the referrers API is read and written back by each.
func TestOneDigestIsSignedOneAfterAnother(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	busy := false
	var order []string
	var all []signing
	for i := range 6 {
		all = append(all, signing{signingDigest(t, 1), func(context.Context) error {
			mu.Lock()
			if busy {
				t.Error("two signatures of one digest at once")
			}
			busy = true
			order = append(order, fmt.Sprint(i))
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			busy = false
			mu.Unlock()
			return nil
		}})
	}
	if err := signEach(context.Background(), all); err != nil {
		t.Fatal(err)
	}
	eq(t, "order", strings.Join(order, ""), "012345")
}

// The first failure stops what is being signed and starts nothing else, and is the one returned,
// not the stop it caused.
func TestAFailedSignatureStopsTheOthers(t *testing.T) {
	t.Parallel()
	var started atomic.Int32
	running := make(chan struct{})
	all := []signing{
		{signingDigest(t, 0), func(ctx context.Context) error {
			started.Add(1)
			close(running)
			select {
			case <-ctx.Done():
				return fmt.Errorf("stopped: %w", ctx.Err())
			case <-time.After(5 * time.Second):
				return errors.New("not stopped")
			}
		}},
		{signingDigest(t, 1), func(context.Context) error {
			started.Add(1)
			<-running
			return errors.New("the key store does not answer")
		}},
		{signingDigest(t, 1), func(context.Context) error { started.Add(1); return nil }},
	}
	for i := range signers * 2 { // those there is room for wait to be stopped too, so the last ones never start
		all = append(all, signing{signingDigest(t, 2+i), func(ctx context.Context) error {
			started.Add(1)
			<-ctx.Done()
			return ctx.Err()
		}})
	}
	err := signEach(context.Background(), all)
	if err == nil || err.Error() != "the key store does not answer" {
		t.Errorf("got %v", err)
	}
	if n := started.Load(); n > signers {
		t.Errorf("%d started: some after the failure", n)
	}
}
