package transfer

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"rag.local/client/internal/protocol"
	"rag.local/client/internal/remote"
)

type policy struct {
	now  func() time.Time
	wait func(context.Context, time.Duration) error
}

func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (p policy) backoff(ctx context.Context, err error, attempt int) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if attempt >= 3 {
		return err
	}
	delay := (150 * time.Millisecond << attempt) + time.Duration(rand.Int64N(int64(100*time.Millisecond)))
	var api *protocol.APIError
	if errors.As(err, &api) {
		if !api.Retryable || api.Status == 507 || (api.Status == 409 && api.Code != "busy") {
			return err
		}
		// Return control rather than retry earlier than the server requested.
		if value := api.RetryAfter; value != "" {
			if n, e := strconv.ParseUint(value, 10, 32); e == nil {
				delay = max(delay, time.Duration(n)*time.Second)
			} else if date, e := http.ParseTime(value); e == nil {
				delay = max(delay, date.Sub(p.now()))
			} else {
				return err
			}
			if delay > 15*time.Second {
				return err
			}
		}
	} else if !errors.Is(err, remote.ErrUnavailable) {
		return err
	}
	return p.wait(ctx, delay)
}

// retry is only used for reads or when the same bytes and key are replayable.
// A lost finalize reply requires reconciliation before another attempt.
func retry[T any](ctx context.Context, p policy, fn func() (T, error)) (T, error) {
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			var zero T
			return zero, err
		}
		v, err := fn()
		if err == nil {
			return v, nil
		}
		if err = p.backoff(ctx, err, n); err != nil {
			return v, err
		}
	}
}

func repeat(ctx context.Context, p policy, fn func() error) error {
	_, err := retry(ctx, p, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}
