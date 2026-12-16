package main

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestProbeLimiterBoundsConcurrency(t *testing.T) {
	const limit = 4
	const probes = 200

	limiter := newProbeLimiter(limit)

	var inFlight, peak atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < probes; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := limiter.do(context.Background(), func() error {
				now := inFlight.Add(1)
				for {
					old := peak.Load()
					if now <= old || peak.CompareAndSwap(old, now) {
						break
					}
				}
				inFlight.Add(-1)
				return nil
			})
			require.NoError(t, err)
		}()
	}
	wg.Wait()

	require.LessOrEqual(t, peak.Load(), int64(limit))
	require.Zero(t, inFlight.Load())
}

func TestProbeLimiterNilRunsUnlimited(t *testing.T) {
	var limiter *probeLimiter
	ran := false
	require.NoError(t, limiter.do(context.Background(), func() error {
		ran = true
		return nil
	}))
	require.True(t, ran)
}

func TestProbeLimiterCancelledContextSkipsWork(t *testing.T) {
	limiter := newProbeLimiter(1)

	// Hold the only slot so the next probe has to wait for it.
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = limiter.do(context.Background(), func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ran := false
	err := limiter.do(ctx, func() error {
		ran = true
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, ran)
	close(release)
}
