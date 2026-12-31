package adapters

import (
	"context"

	inferencePublic "efficient-request-queueing-for-llm-inference/internal/inference/public"
	"efficient-request-queueing-for-llm-inference/internal/worker/domain"
)

type CoalescingAdapter struct {
	service inferencePublic.CoalescingLifecycleService
}

var _ domain.CoalescingReleaser = CoalescingAdapter{}

func NewCoalescingAdapter(service inferencePublic.CoalescingLifecycleService) CoalescingAdapter {
	return CoalescingAdapter{service: service}
}

func (a CoalescingAdapter) ReleaseJob(ctx context.Context, jobID string) error {
	return a.service.ReleaseJob(ctx, jobID)
}
