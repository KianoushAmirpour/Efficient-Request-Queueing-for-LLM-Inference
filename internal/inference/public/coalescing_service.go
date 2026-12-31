package public

import "context"

type CoalescingLifecycleService interface {
	ReleaseJob(ctx context.Context, jobID string) error
}

type CoalescingRecoveryService interface {
	CoalescingLifecycleService
	RestoreJob(ctx context.Context, jobID, userID, prompt, model string) (bool, error)
	ReconcileTerminal(ctx context.Context) error
}
