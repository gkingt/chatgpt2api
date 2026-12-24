package upstream

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"
)

// File transfers are bounded by count, including when one slow read outlasts
// the time window used for conversation preparation and polling.
type retryPolicy struct {
	maxRetries int
	window     time.Duration
	baseDelay  time.Duration
	stage      string
	log        func(string)
}

func retryTransient(ctx context.Context, budget time.Duration, fn func() error) error {
	return retryPolicy{window: budget, baseDelay: upstreamRetryBaseDelay}.run(ctx, fn)
}

func (p retryPolicy) run(ctx context.Context, fn func() error) error {
	deadline := time.Now().Add(p.window)
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := fn()
		if !isTransientUpstreamError(err) {
			return err
		}
		delay := min(p.baseDelay*time.Duration(attempt+1), 10*time.Second)
		if p.window > 0 {
			if time.Until(deadline) <= delay {
				return err
			}
		} else if attempt >= p.maxRetries {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p.window > 0 && !time.Now().Before(deadline) {
			return err
		}
		if p.log != nil {
			count := fmt.Sprint(attempt + 1)
			if p.maxRetries > 0 {
				count = fmt.Sprintf("%d/%d", attempt+1, p.maxRetries)
			}
			p.log(fmt.Sprintf("%s失败（%s），第 %s 次重试", p.stage, retryReason(err), count))
		}
	}
}

// Avoid recording signed URLs or upstream response bodies in progress events.
func retryReason(err error) string {
	var status *UpstreamHTTPError
	if errors.As(err, &status) {
		return fmt.Sprintf("HTTP %d", status.StatusCode)
	}
	var transport *url.Error
	if errors.As(err, &transport) {
		err = transport.Err
	}
	return err.Error()
}

func retryImageTransfer[T any](ctx context.Context, policy retryPolicy, fn func() (T, error)) (T, error) {
	var value T
	err := policy.run(ctx, func() error {
		result, err := fn()
		if err == nil {
			value = result
		}
		return err
	})
	return value, err
}
