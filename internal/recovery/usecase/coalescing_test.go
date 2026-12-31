package usecase

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"efficient-request-queueing-for-llm-inference/internal/recovery/domain"
)

type coalescingQueue struct {
	domain.Queue
	enqueued []string
	marker   bool
}

func (q *coalescingQueue) EnqueueIfAbsent(_ context.Context, jobID, _ string, _ int) (bool, error) {
	q.enqueued = append(q.enqueued, jobID)
	return false, nil
}

func (q *coalescingQueue) CompletedJobIDs(context.Context) ([]string, error) {
	if q.marker {
		return []string{"job"}, nil
	}
	return nil, nil
}

func (q *coalescingQueue) RemoveCompletedJob(context.Context, string) error {
	q.marker = false
	return nil
}

type coalescingJobs struct{ domain.Jobs }

func (coalescingJobs) PendingOrphans(context.Context, time.Time, int) ([]domain.OrphanJob, error) {
	return []domain.OrphanJob{{Job: domain.Job{JobID: "blocked", UserID: "user"}}, {Job: domain.Job{JobID: "ready", UserID: "user"}}}, nil
}

func (coalescingJobs) ByID(context.Context, string) (domain.Job, error) {
	return domain.Job{JobID: "job", Status: "completed"}, nil
}

type coalescingLifecycle struct {
	domain.CoalescingLifecycle
	releaseCalls int
	releaseErr   error
}

func (c *coalescingLifecycle) RestoreJob(_ context.Context, jobID, _ string) (bool, error) {
	return jobID == "ready", nil
}

func (c *coalescingLifecycle) ReleaseJob(context.Context, string) error {
	c.releaseCalls++
	return c.releaseErr
}

type recoveryIdempotency struct{ err error }

func (i *recoveryIdempotency) TransitionStatus(context.Context, string, string) (bool, error) {
	return false, i.err
}

type recoveryEvents struct{ domain.Events }

func (recoveryEvents) Close(context.Context, string) error { return nil }

func TestOrphanRecoveryDefersConflictingClaims(t *testing.T) {
	queue := &coalescingQueue{}
	s := &RecoveryService{queue: queue, jobs: coalescingJobs{}, coalescing: &coalescingLifecycle{}, orphanGrace: time.Second, queueCapacity: 10, logger: slog.Default()}
	if err := s.SweepOrphans(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queue.enqueued) != 1 || queue.enqueued[0] != "ready" {
		t.Fatalf("enqueued jobs = %v", queue.enqueued)
	}
}

func TestCompletionReconciliationRetriesCoalescingCleanup(t *testing.T) {
	queue := &coalescingQueue{marker: true}
	coal := &coalescingLifecycle{releaseErr: errors.New("coalescing unavailable")}
	idem := &recoveryIdempotency{err: errors.New("idempotency unavailable")}
	s := &RecoveryService{queue: queue, jobs: coalescingJobs{}, coalescing: coal, idempotency: idem, events: recoveryEvents{}, logger: slog.Default()}
	if err := s.ReconcileCompleted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if coal.releaseCalls != 1 || !queue.marker {
		t.Fatal("coalescing release was skipped or marker removed after failure")
	}
	coal.releaseErr = nil
	idem.err = nil
	if err := s.ReconcileCompleted(context.Background()); err != nil {
		t.Fatal(err)
	}
	if coal.releaseCalls != 2 || queue.marker {
		t.Fatal("terminal cleanup was not retried")
	}
}
