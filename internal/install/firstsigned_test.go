package install

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/norvexlabs/stowage/internal/sigverify"
)

// orders are the permutations of 0..n-1.
func orders(n int) [][]int {
	if n == 0 {
		return [][]int{{}}
	}
	var out [][]int
	for _, o := range orders(n - 1) {
		for at := range n {
			out = append(out, slices.Insert(slices.Clone(o), at, n-1))
		}
	}
	return out
}

// Whatever the order the checks end in, the answer is the one of checking them one at a time in
// order of preference: s signed, u unsigned, x unreadable. The first is checked alone, before any
// other; the others are held until every one of them runs, then end one by one in each order.
func TestFirstSignedInEveryOrderOfArrival(t *testing.T) {
	t.Parallel()
	const n = 4
	var kinds []string
	for i := range 81 {
		k := ""
		for range n {
			k += string("sux"[i%3])
			i /= 3
		}
		kinds = append(kinds, k)
	}
	for _, kind := range kinds {
		// The answer of checking one at a time.
		want, passed := "none", ""
		for i, k := range kind {
			if k == 's' {
				want = fmt.Sprint("signed ", i)
				break
			}
			if k == 'x' {
				want = fmt.Sprint("unreadable ", i)
				break
			}
			passed += fmt.Sprintf("unsigned %d;", i)
		}
		for _, order := range orders(n - 1) {
			var started atomic.Int64
			all := make(chan struct{})
			// ended[i] is closed once check i may end: after the one before it in order did.
			gate, ended := make([]chan struct{}, n), make([]chan struct{}, n)
			for i := range n {
				gate[i], ended[i] = make(chan struct{}), make(chan struct{})
			}
			go func() {
				<-all
				for _, i := range order {
					close(gate[i+1])
					<-ended[i+1]
				}
			}()
			var got string
			x, ok, err := firstSigned(context.Background(), []int{0, 1, 2, 3}, func(_ context.Context, i int) error {
				if i > 0 {
					if started.Add(1) == n-1 {
						close(all)
					}
					<-gate[i]
					defer close(ended[i])
				} else if started.Load() != 0 {
					t.Error("another check runs before the first ended")
				}
				switch kind[i] {
				case 'u':
					return fmt.Errorf("unsigned %d: %w", i, sigverify.ErrUnsigned)
				case 'x':
					return fmt.Errorf("unreadable %d", i)
				}
				return nil
			}, func(err error) { got += strings.TrimSuffix(err.Error(), ": "+sigverify.ErrUnsigned.Error()) + ";" })
			answer := "none"
			switch {
			case err != nil:
				answer = err.Error()
			case ok:
				answer = fmt.Sprint("signed ", x)
			}
			if answer != want || got != passed {
				t.Fatalf("%s ending in the order %v: %s, passed over %q; want %s, %q", kind, order, answer, got, want, passed)
			}
			if kind[0] != 'u' && started.Load() != 0 {
				t.Fatalf("%s: %d more checks after the first decided", kind, started.Load())
			}
		}
	}
}

// At most readers checks run at once, all of them when there are as many; the answer cancels
// those still running and leaves none behind.
func TestFirstSignedIsBounded(t *testing.T) {
	t.Parallel()
	xs := make([]int, 3*readers)
	for i := range xs {
		xs[i] = i
	}
	var running, most, cancelled atomic.Int64
	full := make(chan struct{})
	closed := sync.OnceFunc(func() { close(full) })
	x, ok, err := firstSigned(context.Background(), xs, func(ctx context.Context, i int) error {
		if i == 0 {
			return sigverify.ErrUnsigned
		}
		now := running.Add(1)
		defer running.Add(-1)
		for m := most.Load(); now > m && !most.CompareAndSwap(m, now); m = most.Load() {
		}
		if now == readers {
			closed()
		}
		if i == 1 { // the answer, once every reader is at work
			<-full
			return nil
		}
		<-ctx.Done()
		cancelled.Add(1)
		return ctx.Err()
	}, func(error) {})
	if err != nil || !ok || x != 1 {
		t.Fatalf("%d %v %v", x, ok, err)
	}
	if most.Load() != readers || cancelled.Load() < readers-1 || running.Load() != 0 {
		t.Errorf("%d at once, %d cancelled, %d left running", most.Load(), cancelled.Load(), running.Load())
	}
}

// A caller that gives up gets its cancellation, never "none signed", whatever the checks say.
func TestFirstSignedCancelled(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	_, ok, err := firstSigned(ctx, []int{0, 1, 2}, func(ctx context.Context, i int) error {
		if i > 0 {
			cancel()
			<-ctx.Done()
			return ctx.Err()
		}
		return sigverify.ErrUnsigned
	}, func(error) {})
	if ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("%v %v", ok, err)
	}
}
