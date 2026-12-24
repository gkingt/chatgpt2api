package upstream

import (
	"context"
	"time"
)

// retryTransient re-runs fn until it succeeds, giving up when the failure is not
// transient or the wall clock budget is exhausted. The upstream link drops in
// bursts that can outlast a fixed attempt count, so callers budget by time.
func retryTransient(ctx context.Context, budget time.Duration, fn func() error) error {
	return retryWithBudget(ctx, budget, 1, fn)
}

func retryWithBudget(ctx context.Context, budget time.Duration, minAttempts int, fn func() error) error {
	deadline := time.Now().Add(budget)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if err == nil {
			return nil
		}
		if !isTransientUpstreamError(err) || (attempt+1 >= minAttempts && !time.Now().Before(deadline)) {
			return err
		}
		delay := min(upstreamRetryBaseDelay*time.Duration(attempt+1), time.Duration(upstreamRetryMaxDelaySeconds*float64(time.Second)))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
}

// Keep the normal retry window for short proxy outages. A single image transfer
// can outlast it before returning unexpected EOF, so allow two more attempts.
func retryImageTransfer[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	const budget = time.Duration(upstreamRetryBudgetSeconds * float64(time.Second))
	var value T
	err := retryWithBudget(ctx, budget, 3, func() error {
		result, err := fn()
		if err == nil {
			value = result
		}
		return err
	})
	return value, err
}
