package transfer

import (
	"context"
	"testing"
	"time"

	"rag.local/client/internal/protocol"
)

func TestRetryBudget(t *testing.T) {
	var waited []time.Duration
	p := policy{now: time.Now, wait: func(ctx context.Context, d time.Duration) error { waited = append(waited, d); return ctx.Err() }}
	calls := 0
	n, err := retry(context.Background(), p, func() (int, error) {
		calls++
		if calls == 1 {
			return 0, &protocol.APIError{Status: 503, Code: "maintenance", Retryable: true, RetryAfter: "2"}
		}
		return 7, nil
	})
	if err != nil || n != 7 || calls != 2 || len(waited) != 1 || waited[0] < 2*time.Second {
		t.Fatalf("retry after: got %d, %v, %v", n, err, waited)
	}
	for _, e := range []*protocol.APIError{{Status: 507, Code: "quota_exceeded"}, {Status: 409, Code: "head_conflict"}, {Status: 503, Retryable: true, RetryAfter: "3600"}} {
		calls = 0
		_, err = retry(context.Background(), p, func() (int, error) { calls++; return 0, e })
		if err != e || calls != 1 {
			t.Fatalf("refusal %d did not stop", e.Status)
		}
	}
}
