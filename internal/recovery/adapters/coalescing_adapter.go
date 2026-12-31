package adapters

import (
	"context"

	inferencePublic "efficient-request-queueing-for-llm-inference/internal/inference/public"
	jobPublic "efficient-request-queueing-for-llm-inference/internal/job/public"
	"efficient-request-queueing-for-llm-inference/internal/recovery/domain"
)

type CoalescingAdapter struct {
	service inferencePublic.CoalescingRecoveryService
	jobs    jobPublic.JobService
}

var _ domain.CoalescingLifecycle = CoalescingAdapter{}

func NewCoalescingAdapter(service inferencePublic.CoalescingRecoveryService, jobs jobPublic.JobService) CoalescingAdapter {
	return CoalescingAdapter{service: service, jobs: jobs}
}

func (a CoalescingAdapter) ReleaseJob(ctx context.Context, jobID string) error {
	return a.service.ReleaseJob(ctx, jobID)
}

func (a CoalescingAdapter) RestoreJob(ctx context.Context, jobID, userID string) (bool, error) {
	payload, err := a.jobs.PayloadByID(ctx, jobPublic.JobPayloadRequest{JobID: jobID, UserID: userID})
	if err != nil {
		return false, err
	}
	return a.service.RestoreJob(ctx, jobID, userID, payload.Prompt, payload.Model)
}

func (a CoalescingAdapter) ReconcileTerminal(ctx context.Context) error {
	return a.service.ReconcileTerminal(ctx)
}
