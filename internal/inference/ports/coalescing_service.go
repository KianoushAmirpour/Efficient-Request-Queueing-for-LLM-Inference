package ports

import (
	"context"
	"time"

	"efficient-request-queueing-for-llm-inference/internal/inference/domain"
)

type Coalescer interface {
	TryCoalesce(ctx context.Context, userID string, hash uint64, owner string, ttl time.Duration) (domain.CoalescingDecision, error)
	BindJob(ctx context.Context, userID string, hash uint64, owner, jobID string) error
	Delete(ctx context.Context, userID string, hashRequest uint64, owner string) error
	ReleaseJob(ctx context.Context, jobID string) error
}

type Hasher interface {
	HashRequest(key string) uint64
}
