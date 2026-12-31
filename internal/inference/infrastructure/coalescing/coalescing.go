package coalescing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"

	"efficient-request-queueing-for-llm-inference/internal/inference/domain"
	"efficient-request-queueing-for-llm-inference/internal/inference/infrastructure/hash"
	jobPublic "efficient-request-queueing-for-llm-inference/internal/job/public"
	sharederr "efficient-request-queueing-for-llm-inference/internal/shared/errors"
)

type CoalescingService struct {
	redisClient *redis.Client
	jobs        jobPublic.JobReader
}

func NewCoalescingService(client *redis.Client, jobs jobPublic.JobReader) *CoalescingService {
	return &CoalescingService{redisClient: client, jobs: jobs}
}

func buildCoalescingKey(userID string, hashRequest uint64) string {
	return fmt.Sprintf("coalescing:%s:inference:%d", userID, hashRequest)
}

func reverseKey(jobID string) string { return "coalescing:job:" + jobID }

var claimScript = redis.NewScript(`
-- KEYS[1]: user-scoped coalescing key
-- KEYS[2]: previous job's reverse lookup key (optional, when reclaiming)
-- ARGV[1]: new reservation value (reservation:<owner UUID>)
-- ARGV[2]: reservation TTL in seconds
-- ARGV[3]: previously observed claim value to replace, or empty for a new claim

local current = redis.call('GET', KEYS[1])
if current == ARGV[1] then return '' end
if not current or (ARGV[3] ~= '' and current == ARGV[3]) then
  redis.call('SET', KEYS[1], ARGV[1], 'EX', ARGV[2])
  if #KEYS == 2 then redis.call('DEL', KEYS[2]) end
  return ''
end
return current
`)

var bindScript = redis.NewScript(`
-- KEYS[1]: user-scoped coalescing key
-- KEYS[2]: job's reverse lookup key
-- ARGV[1]: expected reservation value (reservation:<owner UUID>)
-- ARGV[2]: bound claim value (job:<job ID>)

local current = redis.call('GET', KEYS[1])
if current ~= ARGV[1] and current ~= ARGV[2] then return 0 end
redis.call('SET', KEYS[1], ARGV[2])
redis.call('SET', KEYS[2], KEYS[1])
return 1
`)

var deleteScript = redis.NewScript(`
-- KEYS[1]: user-scoped coalescing key
-- ARGV[1]: expected reservation value (reservation:<owner UUID>)

if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`)

var releaseJobScript = redis.NewScript(`
-- KEYS[1]: job's reverse lookup key (value is the user-scoped coalescing key)
-- ARGV[1]: expected bound claim value (job:<job ID>)

local key = redis.call('GET', KEYS[1])
if not key then return 0 end
if redis.call('GET', key) == ARGV[1] then redis.call('DEL', key) end
redis.call('DEL', KEYS[1])
return 1
`)

var restoreScript = redis.NewScript(`
-- KEYS[1]: user-scoped coalescing key
-- KEYS[2]: recovered job's reverse lookup key
-- KEYS[3]: previous job's reverse lookup key (optional, when reclaiming)
-- ARGV[1]: recovered job's bound claim value (job:<job ID>)
-- ARGV[2]: previously observed claim value to replace, or empty for a new association

local current = redis.call('GET', KEYS[1])
if not current or current == ARGV[1] or (ARGV[2] ~= '' and current == ARGV[2]) then
  redis.call('SET', KEYS[1], ARGV[1])
  redis.call('SET', KEYS[2], KEYS[1])
  if #KEYS == 3 then redis.call('DEL', KEYS[3]) end
  return ''
end
return current
`)

func (s *CoalescingService) reclaimable(ctx context.Context, jobID, userID string) (bool, error) {
	job, err := s.jobs.GetByID(ctx, jobID)
	if sharederr.IsCode(err, jobPublic.ErrCodeJobNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return job.UserID == userID && (job.Status == "completed" || job.Status == "failed"), nil
}

func (s *CoalescingService) TryCoalesce(ctx context.Context, userID string, hashRequest uint64, owner string, ttl time.Duration) (domain.CoalescingDecision, error) {
	key := buildCoalescingKey(userID, hashRequest)
	reservation := "reservation:" + owner
	current, err := claimScript.Run(ctx, s.redisClient, []string{key}, reservation, int(ttl.Seconds()), "").Text()
	if err != nil {
		return domain.CoalescingDecision{}, fmt.Errorf("claim coalescing key: %w", err)
	}
	if current == "" {
		return domain.CoalescingDecision{Action: domain.PROCEED}, nil
	}
	if jobID, ok := strings.CutPrefix(current, "job:"); ok {
		canReclaim, err := s.reclaimable(ctx, jobID, userID)
		if err != nil {
			return domain.CoalescingDecision{}, fmt.Errorf("check coalesced job: %w", err)
		}
		if canReclaim {
			// Reclaim only the exact terminal job observed before the database lookup.
			current, err = claimScript.Run(ctx, s.redisClient, []string{key, reverseKey(jobID)}, reservation, int(ttl.Seconds()), current).Text()
			if err != nil {
				return domain.CoalescingDecision{}, fmt.Errorf("reclaim coalescing key: %w", err)
			}
			if current == "" {
				return domain.CoalescingDecision{Action: domain.PROCEED}, nil
			}
		}
	}
	return domain.CoalescingDecision{Action: domain.REJECTED, Error: fmt.Errorf("coalescing rejected: request already active")}, nil
}

func (s *CoalescingService) BindJob(ctx context.Context, userID string, hashRequest uint64, owner, jobID string) error {
	result, err := bindScript.Run(ctx, s.redisClient, []string{buildCoalescingKey(userID, hashRequest), reverseKey(jobID)}, "reservation:"+owner, "job:"+jobID).Int()
	if err != nil {
		return fmt.Errorf("bind coalescing job: %w", err)
	}
	if result != 1 {
		return fmt.Errorf("coalescing reservation lost before binding")
	}
	return nil
}

func (s *CoalescingService) Delete(ctx context.Context, userID string, hashRequest uint64, owner string) error {
	return deleteScript.Run(ctx, s.redisClient, []string{buildCoalescingKey(userID, hashRequest)}, "reservation:"+owner).Err()
}

// ReleaseJob verifies durable terminal state even if the caller's status update failed.
func (s *CoalescingService) ReleaseJob(ctx context.Context, jobID string) error {
	job, err := s.jobs.GetByID(ctx, jobID)
	if err != nil && !sharederr.IsCode(err, jobPublic.ErrCodeJobNotFound) {
		return fmt.Errorf("check terminal coalescing job: %w", err)
	}
	if err == nil && job.Status != "completed" && job.Status != "failed" {
		return nil
	}
	return releaseJobScript.Run(ctx, s.redisClient, []string{reverseKey(jobID)}, "job:"+jobID).Err()
}

// RestoreJob derives the same identity from the durable job request. A live
// reservation or another active job blocks recovery until its claim is released.
func (s *CoalescingService) RestoreJob(ctx context.Context, jobID, userID, prompt, model string) (bool, error) {
	job, err := s.jobs.GetByID(ctx, jobID)
	if err != nil {
		return false, err
	}
	if job.UserID != userID || job.Status != "created" {
		return false, nil
	}
	request, err := domain.ValidateInferenceInput(&domain.InferenceInput{Prompt: prompt, Model: model})
	if err != nil {
		return false, err
	}
	request.UserID = userID
	key := buildCoalescingKey(userID, hash.NewHasher().HashRequest(request.GenerateKey()))
	value := "job:" + jobID
	keys := []string{key, reverseKey(jobID)}
	current, err := restoreScript.Run(ctx, s.redisClient, keys, value, "").Text()
	if err != nil || current == "" {
		return current == "" && err == nil, err
	}
	otherID, ok := strings.CutPrefix(current, "job:")
	if !ok {
		return false, nil
	}
	canReclaim, err := s.reclaimable(ctx, otherID, userID)
	if err != nil || !canReclaim {
		return false, err
	}
	current, err = restoreScript.Run(ctx, s.redisClient, append(keys, reverseKey(otherID)), value, current).Text()
	return current == "" && err == nil, err
}

// ReconcileTerminal retries terminal cleanup even when queue markers are gone.
func (s *CoalescingService) ReconcileTerminal(ctx context.Context) error {
	iter := s.redisClient.Scan(ctx, 0, "coalescing:job:*", 100).Iterator()
	var cleanupErr error
	for iter.Next(ctx) {
		jobID := strings.TrimPrefix(iter.Val(), "coalescing:job:")
		if err := s.ReleaseJob(ctx, jobID); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("release job %s: %w", jobID, err))
		}
	}
	return errors.Join(cleanupErr, iter.Err())
}
