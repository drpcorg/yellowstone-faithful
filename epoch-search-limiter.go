package main

import (
	"context"
	"time"

	"github.com/rpcpool/yellowstone-faithful/metrics"
	"golang.org/x/sync/semaphore"
)

// probeLimiter bounds how many epoch probes run at once across all in-flight
// requests. The per-request limit (--epoch-search-concurrency) only bounds one
// request, so the number of blocking index reads - and with it the number of OS
// threads the Go runtime spawns - still grows with the request rate. A nil
// limiter imposes no limit.
type probeLimiter struct {
	sem *semaphore.Weighted
}

func newProbeLimiter(maxConcurrent int) *probeLimiter {
	if maxConcurrent <= 0 {
		return nil
	}
	return &probeLimiter{sem: semaphore.NewWeighted(int64(maxConcurrent))}
}

// do runs fn while holding one slot, waiting for a free slot first. It returns
// the context error if ctx ends before a slot is obtained, in which case fn is
// not run.
func (l *probeLimiter) do(ctx context.Context, fn func() error) error {
	if l == nil {
		return fn()
	}
	startedWaitingAt := time.Now()
	if err := l.sem.Acquire(ctx, 1); err != nil {
		metrics.EpochSearchProbesDropped.Inc()
		return err
	}
	metrics.EpochSearchProbeWaitHistogram.Observe(time.Since(startedWaitingAt).Seconds())
	metrics.EpochSearchProbesInFlight.Inc()
	defer func() {
		metrics.EpochSearchProbesInFlight.Dec()
		l.sem.Release(1)
	}()
	return fn()
}
