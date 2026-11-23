package engine

import (
	"context"
	"errors"
	"sync"
	"time"

	"seedmirage/internal/announce"
	"seedmirage/internal/clock"
)

// maxParallelStops bounds the number of "stopped" events sent simultaneously.
const maxParallelStops = 8

// ErrStopTimeout is the global shutdown deadline (10 s, injected clock) has elapsed.
var ErrStopTimeout = errors.New("engine: stop timeout exceeded")

type stopper interface {
	Stop(ctx context.Context) error
}

var _ stopper = (*announce.Announcer)(nil)

// stopAll stops the items in parallel, at most limit at a time, and returns
// when all are done or ctx is finished (Stop with a finished context
// closes the announcer without waiting). errs is aligned with items.
func stopAll(ctx context.Context, items []stopper, limit int) []error {
	errs := make([]error, len(items))
	sem := make(chan struct{}, max(limit, 1))
	var wg sync.WaitGroup
	for i, it := range items {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			errs[i] = it.Stop(ctx)
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			errs[i] = it.Stop(ctx)
		}()
	}
	wg.Wait()
	return errs
}

// timeoutContext derives from parent a context canceled (cause ErrStopTimeout)
// after d on the injected clock. release frees the auxiliary goroutine and
// waits for it; always call it.
func timeoutContext(parent context.Context, clk clock.Clock, d time.Duration) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	tm := clk.NewTimer(d)
	stop := make(chan struct{})
	fin := make(chan struct{})
	go func() {
		defer close(fin)
		select {
		case <-tm.C():
			cancel(ErrStopTimeout)
		case <-ctx.Done():
		case <-stop:
		}
	}()
	return ctx, func() {
		close(stop)
		<-fin
		tm.Stop()
		cancel(nil)
	}
}
