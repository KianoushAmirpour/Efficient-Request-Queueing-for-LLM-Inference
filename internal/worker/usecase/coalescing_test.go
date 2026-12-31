package usecase

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"efficient-request-queueing-for-llm-inference/internal/worker/domain"
)

type terminalIdempotency struct {
	calls int
	err   error
}

func (s *terminalIdempotency) TransitionStatus(context.Context, string, string, string) error {
	s.calls++
	return s.err
}

type terminalCoalescing struct {
	calls      int
	err        error
	contextErr error
}

func (s *terminalCoalescing) ReleaseJob(ctx context.Context, jobID string) error {
	s.calls++
	s.contextErr = ctx.Err()
	return errors.Join(ctx.Err(), s.err)
}

func TestTerminalClaimsAttemptBothOperations(t *testing.T) {
	for _, status := range []string{"completed", "failed"} {
		t.Run(status, func(t *testing.T) {
			idem := &terminalIdempotency{err: errors.New("idempotency unavailable")}
			coal := &terminalCoalescing{}
			pool := &workerPool{idempotencyUpdater: idem, coalescingReleaser: coal, logger: slog.Default()}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			pool.updateTerminalClaims(ctx, &domain.JobClaimResult{JobID: "job", UserID: "user"}, status)
			if idem.calls != 1 || coal.calls != 1 || coal.contextErr != nil {
				t.Fatalf("idempotency calls=%d, coalescing calls=%d, context error=%v", idem.calls, coal.calls, coal.contextErr)
			}
		})
	}
}
