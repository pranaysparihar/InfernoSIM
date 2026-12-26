package networklab

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

func latency(ctx context.Context, t *trial, safe bool) error {
	if safe {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 150*time.Millisecond)
		defer cancel()
	}
	_, err := t.post(ctx, "/slow", "")
	if errors.Is(err, context.DeadlineExceeded) {
		t.timeouts++
		return nil
	}
	return err
}

func partialOutage(ctx context.Context, t *trial, safe bool) error {
	status, err := t.post(ctx, "/primary", "")
	if err != nil || status != http.StatusServiceUnavailable {
		return err
	}
	retry := "/primary"
	if safe {
		retry = "/replica"
	}
	_, err = t.post(ctx, retry, "")
	return err
}

func retryStorm(ctx context.Context, t *trial, safe bool) error {
	var remaining atomic.Int32
	remaining.Store(retryBudget)
	done := make(chan error, callers)
	for range callers {
		go func() {
			var err error
			for attempt := 0; attempt <= retryBudget; attempt++ {
				if safe && attempt > 0 && remaining.Add(-1) < 0 {
					break
				}
				var status int
				status, err = t.post(ctx, "/storm", "")
				if err != nil || status != http.StatusServiceUnavailable {
					break
				}
			}
			done <- err
		}()
	}
	var result error
	for range callers {
		if err := <-done; err != nil {
			result = err
		}
	}
	return result
}

func circuitBreaker(ctx context.Context, t *trial, safe bool) error {
	// Logical call slots make the cooldown and recovery probe reproducible.
	// The service recovers before slot six for both clients.
	failures, cooldown := 0, 0
	for slot := 1; slot <= 7; slot++ {
		if slot == 6 {
			t.destination.restored.Store(true)
		}
		if cooldown > 0 {
			cooldown--
			t.skipped++
			continue
		}
		status, err := t.post(ctx, "/primary", "")
		if err != nil {
			return err
		}
		if status == http.StatusServiceUnavailable {
			failures++
			if safe && failures >= 2 {
				cooldown = 3
			}
		} else {
			failures = 0
		}
	}
	return nil
}

func responseLoss(ctx context.Context, t *trial, safe bool) error {
	key := "refund-1"
	_, err := t.post(ctx, "/refund", key)
	if !errors.Is(err, io.EOF) {
		return err // a successful first response also fails the evidence check
	}
	if !safe {
		key = "refund-2"
	}
	_, err = t.post(ctx, "/refund", key)
	return err
}

func boundedRetries(ctx context.Context, t *trial, safe bool) error {
	// A job and its HTTP client each allow three attempts. Without an
	// end-to-end budget this multiplies to nine calls during an outage.
	remaining := 3
	for range 3 {
		for range 3 {
			if safe && remaining == 0 {
				return nil
			}
			remaining--
			status, err := t.post(ctx, "/primary", "")
			if err != nil || status != http.StatusServiceUnavailable {
				return err
			}
		}
	}
	return nil
}
