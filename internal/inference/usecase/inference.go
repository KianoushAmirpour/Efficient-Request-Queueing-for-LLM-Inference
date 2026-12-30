package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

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
	coalescingDecision, coalescingErr := i.coalescingService.TryCoalesce(ctx, userID, hashRequest, i.config.CoalescingTTL)
	if coalescingErr != nil {
		i.releaseIdempotencyClaim(ctx, userID, idempotencyHeader)
		return "", sharederr.EnsureAppError(coalescingErr, inferencePublic.ErrCodeTryCoalescingFailed, ErrTypeInference)
	}

	if coalescingDecision.Action == domain.REJECTED || coalescingDecision.Action == domain.UNKNOWN {
		i.releaseIdempotencyClaim(ctx, userID, idempotencyHeader)
		return "", sharederr.EnsureAppError(coalescingDecision.Error, inferencePublic.ErrCodeCoalescingRejected, ErrTypeInference)
	}

	admittedReq, admitErr := i.admissionService.Admit(ctx, validatedTask)
	if admitErr != nil {
		compensationCtx, compensationCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer compensationCancel()
		err := i.cleanupClaims(compensationCtx, userID, idempotencyHeader, hashRequest)
		if err != nil {
			return "", err
		}
		return "", sharederr.EnsureAppError(admitErr, inferencePublic.ErrCodeAdmissionFailed, ErrTypeInference)
	}

	job, err := i.jobService.Create(ctx, admittedReq)
	if err != nil {
		compensationCtx, compensationCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer compensationCancel()
		if cleanupErr := i.cleanupClaims(compensationCtx, userID, idempotencyHeader, hashRequest); cleanupErr != nil {
			return "", cleanupErr
		}
		return "", sharederr.EnsureAppError(err, inferencePublic.ErrCodeJobCreationFailed, ErrTypeInference)
	}

	err = i.idempotencyService.SetJobID(ctx, userID, idempotencyHeader, job.JobID)
	if err != nil {
		compensationCtx, compensationCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer compensationCancel()
		if markErr := i.jobService.MarkFailed(compensationCtx, job.JobID, job.CurrentAttempt); markErr != nil {
			i.logger.WarnContext(compensationCtx, "failed to compensate job after idempotency binding failure", "job.id", job.JobID, "error", markErr)
		}
		if cleanupErr := i.cleanupClaims(compensationCtx, userID, idempotencyHeader, hashRequest); cleanupErr != nil {
			return "", cleanupErr
		}
		return "", sharederr.EnsureAppError(err, inferencePublic.ErrCodeCheckIdempotencyFailed, ErrTypeInference)
	}

	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < 8*time.Second {
		compensationCtx, compensationCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer compensationCancel()
		if markErr := i.jobService.MarkFailed(compensationCtx, job.JobID, job.CurrentAttempt); markErr != nil {
			i.logger.WarnContext(compensationCtx, "failed to mark queue-full job failed", "job.id", job.JobID, "error", markErr)
		}
		if transitionErr := i.idempotencyService.TransitionStatus(compensationCtx, job.JobID, "failed"); transitionErr != nil {
			i.logger.WarnContext(compensationCtx, "failed to mark idempotency as failed", "job.id", job.JobID, "error", transitionErr)
		}
		remCoalErr := i.coalescingService.Delete(compensationCtx, userID, hashRequest)
		if remCoalErr != nil {
			i.logger.WarnContext(ctx, "failed to delete coalescing key after queue-full rejection", "error", remCoalErr)
		}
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
			compensationCtx, compensationCancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer compensationCancel()
			if markErr := i.jobService.MarkFailed(compensationCtx, job.JobID, job.CurrentAttempt); markErr != nil {
				i.logger.WarnContext(ctx, "failed to mark queue-full job failed", "job.id", job.JobID, "error", markErr)
			}
			if transitionErr := i.idempotencyService.TransitionStatus(compensationCtx, job.JobID, "failed"); transitionErr != nil {
				i.logger.WarnContext(compensationCtx, "failed to mark idempotency as failed", "job.id", job.JobID, "error", transitionErr)
			}
			remCoalErr := i.coalescingService.Delete(compensationCtx, userID, hashRequest)
			if remCoalErr != nil {
				i.logger.WarnContext(ctx, "failed to delete coalescing key after queue-full rejection", "error", remCoalErr)
			}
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

func (i *SubmitInferenceUseCase) cleanupClaims(ctx context.Context, userID, idempotencyHeader string, hashRequest uint64) error {
	var err []error
	remCoalErr := i.coalescingService.Delete(ctx, userID, hashRequest)
	if remCoalErr != nil {
		i.logger.WarnContext(ctx, "failed to delete the coalescing key", "error", remCoalErr)
		err = append(err, sharederr.EnsureAppError(remCoalErr, inferencePublic.ErrCodeReleaseCoalescing, ErrTypeInference))
	}
	remIdempErr := i.idempotencyService.Delete(ctx, userID, idempotencyHeader)
	if remIdempErr != nil {
		i.logger.WarnContext(ctx, "failed to delete the idempotency key", "error", remIdempErr)
		err = append(err, sharederr.EnsureAppError(remIdempErr, inferencePublic.ErrCodeReleaseIdempotencyKey, ErrTypeInference))
	}
	return errors.Join(err...)
}
