package coalescing

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"efficient-request-queueing-for-llm-inference/internal/inference/domain"
	"efficient-request-queueing-for-llm-inference/internal/inference/infrastructure/hash"
	jobPublic "efficient-request-queueing-for-llm-inference/internal/job/public"
	sharederr "efficient-request-queueing-for-llm-inference/internal/shared/errors"
)

type jobReader struct {
	jobPublic.JobReader
	job jobPublic.JobSnapshot
	err error
}

func TestReclaimableDistinguishesMissingAndUnavailable(t *testing.T) {
	reader := &jobReader{}
	service := NewCoalescingService(nil, reader)
	reader.err = errors.New("temporary database failure")
	if canReclaim, err := service.reclaimable(context.Background(), "job", "user"); err == nil || canReclaim {
		t.Fatalf("temporary error: reclaim=%v, error=%v", canReclaim, err)
	}
	reader.err = sharederr.NewAppError(jobPublic.ErrCodeJobNotFound, "JOB", errors.New("missing"))
	if canReclaim, err := service.reclaimable(context.Background(), "job", "user"); err != nil || !canReclaim {
		t.Fatalf("confirmed missing: reclaim=%v, error=%v", canReclaim, err)
	}
}

func (r *jobReader) GetByID(context.Context, string) (jobPublic.JobSnapshot, error) {
	return r.job, r.err
}

func TestBoundClaimSurvivesReservationAndReleasesOnTerminal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: "localhost:6379", DB: 15})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Skipf("Redis unavailable: %v", err)
	}
	user, job := uuid.NewString(), uuid.NewString()
	key := buildCoalescingKey(user, 1)
	defer client.Del(context.Background(), key, reverseKey(job))
	reader := &jobReader{job: jobPublic.JobSnapshot{JobID: job, UserID: user, Status: "pending"}}
	service := NewCoalescingService(client, reader)
	claim := func(owner string, want domain.CoalescingAction) {
		t.Helper()
		decision, err := service.TryCoalesce(ctx, user, 1, owner, time.Second)
		if err != nil || decision.Action != want {
			t.Fatalf("claim %q: %+v, %v; want %s", owner, decision, err, want)
		}
	}
	claim("first", domain.PROCEED)
	if err := service.BindJob(ctx, user, 1, "first", job); err != nil {
		t.Fatal(err)
	}
	if ttl, err := client.TTL(ctx, key).Result(); err != nil || ttl != time.Duration(-1) {
		t.Fatalf("bound key TTL = %v, %v; want persistent", ttl, err)
	}
	claim("second", domain.REJECTED)
	time.Sleep(1100 * time.Millisecond)
	claim("second", domain.REJECTED)
	reader.job.Status = "created"
	if err := service.Delete(ctx, user, 1, "second"); err != nil {
		t.Fatal(err)
	}
	claim("second", domain.REJECTED)
	if err := service.ReleaseJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	claim("second", domain.REJECTED)
	reader.job.Status = "completed"
	// Simulate missed terminal cleanup; the next retry can still acquire the key.
	claim("second", domain.PROCEED)
	if err := service.ReleaseJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	claim("third", domain.REJECTED)
	if err := service.Delete(ctx, user, 1, "second"); err != nil {
		t.Fatal(err)
	}
	claim("third", domain.PROCEED)
	if err := service.BindJob(ctx, user, 1, "third", job); err != nil {
		t.Fatal(err)
	}
	if err := service.ReleaseJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	claim("fourth", domain.PROCEED)
}

func TestMissingJobReclamationAndRecoveryConflict(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client := redis.NewClient(&redis.Options{Addr: "localhost:6379", DB: 15})
	defer client.Close()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Skipf("Redis unavailable: %v", err)
	}
	user, first, second := uuid.NewString(), uuid.NewString(), uuid.NewString()
	request := domain.InferenceRequest{UserID: user, Prompt: "test", Model: "model"}
	hashValue := hash.NewHasher().HashRequest(request.GenerateKey())
	key := buildCoalescingKey(user, hashValue)
	defer client.Del(context.Background(), key, reverseKey(first), reverseKey(second))
	reader := &jobReader{job: jobPublic.JobSnapshot{JobID: first, UserID: user, Status: "created"}}
	service := NewCoalescingService(client, reader)
	decision, err := service.TryCoalesce(ctx, user, hashValue, "owner", time.Minute)
	if err != nil || decision.Action != domain.PROCEED {
		t.Fatalf("claim: %+v, %v", decision, err)
	}
	if err := service.BindJob(ctx, user, hashValue, "owner", first); err != nil {
		t.Fatal(err)
	}
	reader.err = errors.New("temporary database failure")
	if _, err := service.TryCoalesce(ctx, user, hashValue, "new-owner", time.Minute); err == nil {
		t.Fatal("expected lookup failure")
	}
	if got, err := client.Get(ctx, key).Result(); err != nil || got != "job:"+first {
		t.Fatalf("temporary error changed owner: %q, %v", got, err)
	}
	reader.err = sharederr.NewAppError(jobPublic.ErrCodeJobNotFound, "JOB", errors.New("missing"))
	decision, err = service.TryCoalesce(ctx, user, hashValue, "new-owner", time.Minute)
	if err != nil || decision.Action != domain.PROCEED {
		t.Fatalf("missing job reclaim: %+v, %v", decision, err)
	}
	reader.err = nil
	reader.job = jobPublic.JobSnapshot{JobID: second, UserID: user, Status: "created"}
	if ready, err := service.RestoreJob(ctx, second, user, "test", "model"); err != nil || ready {
		t.Fatalf("live reservation should defer recovery: %v, %v", ready, err)
	}
	if err := service.Delete(ctx, user, hashValue, "new-owner"); err != nil {
		t.Fatal(err)
	}
	if ready, err := service.RestoreJob(ctx, second, user, " test ", "model"); err != nil || !ready {
		t.Fatalf("restore orphan: %v, %v", ready, err)
	}
	if got, err := client.Get(ctx, key).Result(); err != nil || got != "job:"+second {
		t.Fatalf("restored owner: %q, %v", got, err)
	}
	if ready, err := service.RestoreJob(ctx, first, user, "test", "model"); err != nil || ready {
		t.Fatalf("active job should defer duplicate: %v, %v", ready, err)
	}
	reader.job.Status = "failed"
	if err := service.ReleaseJob(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := service.ReleaseJob(ctx, second); err != nil {
		t.Fatal(err)
	}
}
