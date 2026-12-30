package testenv

import (
	"time"

	"efficient-request-queueing-for-llm-inference/internal/admission/domain"
)

// NoopAdmissionMetrics satisfies the admission metrics port in tests that do not measure metrics.
type NoopAdmissionMetrics struct{}

func (NoopAdmissionMetrics) RequestRejected(domain.RejectionReason) {}
func (NoopAdmissionMetrics) RequestFinished(time.Duration)          {}

// NoopRecoveryMetrics satisfies the recovery metrics port in tests that do not measure metrics.
type NoopRecoveryMetrics struct{}

func (NoopRecoveryMetrics) JobRequeued()  {}
func (NoopRecoveryMetrics) JobRetried()   {}
func (NoopRecoveryMetrics) JobCompleted() {}
func (NoopRecoveryMetrics) JobFailed()    {}
