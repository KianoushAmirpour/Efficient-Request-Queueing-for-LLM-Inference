package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"efficient-request-queueing-for-llm-inference/internal/inference/domain"
	inferenceConfig "efficient-request-queueing-for-llm-inference/internal/inference/infrastructure/config"
	"efficient-request-queueing-for-llm-inference/internal/inference/ports"
	inferencePublic "efficient-request-queueing-for-llm-inference/internal/inference/public"
	sharederr "efficient-request-queueing-for-llm-inference/internal/shared/errors"
)

const ErrTypeInference = "INFERENCE_FAILED"

type SubmitInferenceUseCase struct {
	admissionService   ports.RequestAdmitter
	idempotencyService ports.IdempotencyStore
	hashService        ports.Hasher
	coalescingService  ports.Coalescer
	jobService         ports.JobService
	queueService       ports.Enqueuer
	config             inferenceConfig.InferenceConfig
	logger             *slog.Logger
	metrics            domain.MetricsRecorder
}

func NewInferenceUseCase(
	admissionSrv ports.RequestAdmitter,
	idempotencySrv ports.IdempotencyStore,
	hashSrv ports.Hasher,
	coalescingSrv ports.Coalescer,
	jobSrv ports.JobService,
	queueSrv ports.Enqueuer,
	cfg inferenceConfig.InferenceConfig,
	logger *slog.Logger,
	metrics domain.MetricsRecorder,
) *SubmitInferenceUseCase {
	return &SubmitInferenceUseCase{
		admissionService:   admissionSrv,
		idempotencyService: idempotencySrv,
		hashService:        hashSrv,
		coalescingService:  coalescingSrv,
		jobService:         jobSrv,
		queueService:       queueSrv,
		config:             cfg,
		logger:             logger,
		metrics:            metrics,
	}
}

func (i *SubmitInferenceUseCase) Submit(ctx context.Context, inferenceInput *domain.InferenceInput, userID, idempotencyHeader string) (jobID string, err error) {

	validatedTask, valErr := domain.ValidateInferenceInput(inferenceInput)
	if valErr != nil {
		return "", sharederr.EnsureAppError(valErr, inferencePublic.ErrCodeRequestValidation, ErrTypeInference)
	}
	validatedTask.UserID = userID

	idempotentResult, idempotencyErr := i.idempotencyService.ClaimOrGet(ctx, userID, idempotencyHeader, validatedTask.Fingerprint(), i.config.IdempotencyTTL)
	if idempotencyErr != nil {
		return "", sharederr.EnsureAppError(idempotencyErr, inferencePublic.ErrCodeCheckIdempotencyFailed, ErrTypeInference)
	}
	switch idempotentResult.Action {
	case domain.ActionNew:
	case domain.ActionDuplicateInFlight:
		if idempotentResult.JobID != "" {
			return idempotentResult.JobID, nil
		}
		return "", sharederr.EnsureAppError(idempotentResult.Err, inferencePublic.ErrCodeIdempotencyConflict, ErrTypeInference)
	case domain.ActionFingerprintMismatch:
		return "", sharederr.EnsureAppError(idempotentResult.Err, inferencePublic.ErrCodeIdempotencyPayloadMismatch, ErrTypeInference)
	case domain.ActionReplay:
		return idempotentResult.JobID, nil
	case domain.ActionUnknown:
		return "", sharederr.EnsureAppError(idempotentResult.Err, inferencePublic.ErrCodeIdempotencyUnknown, ErrTypeInference)
	case domain.ActionFailed:
		return "", sharederr.EnsureAppError(idempotentResult.Err, inferencePublic.ErrCodeIdempotencyJobFailed, ErrTypeInference)
	default:
		return "", sharederr.EnsureAppError(fmt.Errorf("unrecognized idempotency action: %s", idempotentResult.Action), inferencePublic.ErrCodeCheckIdempotencyFailed, ErrTypeInference)
	}

	hashRequest := i.hashService.HashRequest(validatedTask.GenerateKey())
	owner := uuid.NewString()
	coalescingDecision, coalescingErr := i.coalescingService.TryCoalesce(ctx, userID, hashRequest, owner, i.config.CoalescingTTL)
	if coalescingErr != nil {
		i.releaseIdempotencyClaim(ctx, userID, idempotencyHeader)
		i.releaseCoalescingReservation(ctx, userID, hashRequest, owner)
		return "", sharederr.EnsureAppError(coalescingErr, inferencePublic.ErrCodeTryCoalescingFailed, ErrTypeInference)
	}

	if coalescingDecision.Action == domain.UNKNOWN {
		i.releaseIdempotencyClaim(ctx, userID, idempotencyHeader)
		i.releaseCoalescingReservation(ctx, userID, hashRequest, owner)
		return "", sharederr.EnsureAppError(coalescingDecision.Error, inferencePublic.ErrCodeCoalescingRejected, ErrTypeInference)
	}
	if coalescingDecision.Action == domain.REJECTED {
		i.releaseIdempotencyClaim(ctx, userID, idempotencyHeader)
		return "", sharederr.EnsureAppError(coalescingDecision.Error, inferencePublic.ErrCodeCoalescingRejected, ErrTypeInference)
	}

	admittedReq, admitErr := i.admissionService.Admit(ctx, validatedTask)
	if admitErr != nil {
		i.releaseIdempotencyClaim(ctx, userID, idempotencyHeader)
		i.releaseCoalescingReservation(ctx, userID, hashRequest, owner)
		return "", sharederr.EnsureAppError(admitErr, inferencePublic.ErrCodeAdmissionFailed, ErrTypeInference)
	}

	job, err := i.jobService.Create(ctx, admittedReq)
	if err != nil {
		i.releaseIdempotencyClaim(ctx, userID, idempotencyHeader)
		i.releaseCoalescingReservation(ctx, userID, hashRequest, owner)
		return "", sharederr.EnsureAppError(err, inferencePublic.ErrCodeJobCreationFailed, ErrTypeInference)
	}

	err = i.idempotencyService.SetJobID(ctx, userID, idempotencyHeader, job.JobID)
	if err != nil {
		if i.compensateJob(ctx, job, false) {
			i.releaseIdempotencyClaim(ctx, userID, idempotencyHeader)
			i.releaseCoalescingReservation(ctx, userID, hashRequest, owner)
		}
		return "", sharederr.EnsureAppError(err, inferencePublic.ErrCodeCheckIdempotencyFailed, ErrTypeInference)
	}
	if err = i.coalescingService.BindJob(ctx, userID, hashRequest, owner, job.JobID); err != nil {
		if i.compensateJob(ctx, job, true) {
			i.releaseCoalescingReservation(ctx, userID, hashRequest, owner)
		}
		return "", sharederr.EnsureAppError(err, inferencePublic.ErrCodeTryCoalescingFailed, ErrTypeInference)
	}

	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < 8*time.Second {
		i.compensateJob(ctx, job, true)
		return "", sharederr.EnsureAppError(
			errors.New("request deadline too short to enqueue job"),
			inferencePublic.ErrCodeCheckIdempotencyFailed, ErrTypeInference)
	}

	_, err = i.queueService.TryEnqueue(
		ctx,
		domain.InferenceJob{
			JobID:          job.JobID,
			UserID:         job.UserID,
			CurrentAttempt: job.CurrentAttempt,
		})
	if err != nil {
		if errors.Is(err, domain.ErrQueueFull) {
			i.compensateJob(ctx, job, true)
		}

		return "", sharederr.EnsureAppError(err, inferencePublic.ErrCodeEnqueueFailed, ErrTypeInference)
	}
	if i.metrics != nil {
		i.metrics.JobAccepted()
	}
	return job.JobID, nil
}

func (i *SubmitInferenceUseCase) releaseIdempotencyClaim(ctx context.Context, userID, idempotencyHeader string) {
	compensationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := i.idempotencyService.Delete(compensationCtx, userID, idempotencyHeader); err != nil {
		i.logger.WarnContext(compensationCtx, "failed to delete idempotency key after coalescing failure", "error", err)
	}
}

func (i *SubmitInferenceUseCase) releaseCoalescingReservation(ctx context.Context, userID string, hashRequest uint64, owner string) {
	compensationCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := i.coalescingService.Delete(compensationCtx, userID, hashRequest, owner); err != nil {
		i.logger.WarnContext(compensationCtx, "failed to release coalescing reservation", "error", err)
	}
}

func (i *SubmitInferenceUseCase) compensateJob(ctx context.Context, job *domain.InferenceJob, transitionIdempotency bool) bool {
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	markErr := i.jobService.MarkFailed(markCtx, job.JobID, job.CurrentAttempt)
	cancel()
	if markErr != nil {
		i.logger.WarnContext(ctx, "failed to mark compensated job failed", "job.id", job.JobID, "error", markErr)
		return false
	}
	if transitionIdempotency {
		idemCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		if err := i.idempotencyService.TransitionStatus(idemCtx, job.JobID, "failed"); err != nil {
			i.logger.WarnContext(idemCtx, "failed to mark compensated idempotency failed", "job.id", job.JobID, "error", err)
		}
		cancel()
	}
	coalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := i.coalescingService.ReleaseJob(coalCtx, job.JobID); err != nil {
		i.logger.WarnContext(coalCtx, "failed to release compensated coalescing claim", "job.id", job.JobID, "error", err)
	}
	return true
}
