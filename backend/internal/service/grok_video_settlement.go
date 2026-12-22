package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

// GrokVideoSettlement pins the billing and routing identities at acceptance.
// The pending key already names the user, API key and task. Never persist
// credentials, prompts, client headers or signed video URLs in the queue.
type GrokVideoSettlement struct {
	AccountID        int64                `json:"account_id"`
	GroupID          int64                `json:"group_id,omitempty"`
	SubscriptionID   int64                `json:"subscription_id,omitempty"`
	QuotaPlatform    string               `json:"quota_platform,omitempty"`
	InboundEndpoint  string               `json:"inbound_endpoint,omitempty"`
	UpstreamEndpoint string               `json:"upstream_endpoint,omitempty"`
	Completion       *grokVideoCompletion `json:"completion,omitempty"`
}

// Persist billing inputs, never the status response or its short-lived signed URL.
// A failed write must remain retryable even after the upstream video expires.
type grokVideoCompletion struct {
	Price           *grokVideoSettlementPrice `json:"price,omitempty"`
	Model           string                    `json:"model"`
	BillingModel    string                    `json:"billing_model"`
	DurationSeconds int                       `json:"duration_seconds"`
	Usage           OpenAIUsage               `json:"usage"`
	ObservedAt      time.Time                 `json:"observed_at"`
}

// Keep retries on the same unit price and multipliers, including when the
// debit committed but the usage row or Redis acknowledgement was lost.
type grokVideoSettlementPrice struct {
	Cost        CostBreakdown `json:"cost"`
	VideoRate   float64       `json:"video_rate"`
	AccountRate float64       `json:"account_rate"`
}

// MatchesBillingOwner keeps client polls on the same account and payment source
// as the background consumer, even after a key changes group or is renewed.
func (j *GrokVideoSettlement) MatchesBillingOwner(key *APIKey, account *Account, sub *UserSubscription) bool {
	if key == nil || account == nil || account.ID != j.AccountID || derefGroupID(key.GroupID) != j.GroupID {
		return false
	}
	if j.SubscriptionID == 0 {
		return sub == nil
	}
	return sub != nil && sub.ID == j.SubscriptionID && sub.UserID == key.UserID && sub.GroupID == j.GroupID &&
		key.Group != nil && key.Group.IsSubscriptionType()
}

// GrokVideoSettlementQueue extends the gateway cache with leased due work.
// Keep compatibility with existing pending snapshots and Seedance receipts.
type GrokVideoSettlementQueue interface {
	ScheduleGrokVideoSettlement(ctx context.Context, key string, payload []byte, ttl time.Duration, at time.Time) error
	LeaseGrokVideoSettlements(ctx context.Context, now, until time.Time, limit int) ([]string, error)
	// A zero next time removes a terminal or expired job.
	RetryGrokVideoSettlement(ctx context.Context, key string, lease, next time.Time) error
	ClaimGrokVideoSettlement(ctx context.Context, key, token string, ttl time.Duration, snapshot, completed []byte) (bool, error)
	SaveGrokVideoSettlementPrice(ctx context.Context, key, token string, snapshot []byte) error
	// A zero billedTTL releases the claim for retry after a failed write.
	FinishGrokVideoSettlement(ctx context.Context, key, token string, billedTTL time.Duration) error
}

// PrepareGrokVideoCompletion is shared by status, content and background checks.
// It returns nil if another observer is already recording this completion.
func (s *OpenAIGatewayService) PrepareGrokVideoCompletion(
	ctx context.Context, taskRequestID string, userID, apiKeyID int64, statusResult *OpenAIForwardResult, pending *GrokVideoPendingBilling,
) (*OpenAIForwardResult, error) {
	key := grokVideoPendingBillingKey(taskRequestID, userID, apiKeyID)
	if key == "" || statusResult == nil || statusResult.VideoCount <= 0 {
		return nil, nil
	}
	// Re-merge with pending: resolution is request-only; model/duration fill gaps.
	merged := *statusResult
	observedAt := time.Now().UTC()
	if pending != nil {
		if strings.TrimSpace(merged.Model) == "" {
			merged.Model = firstNonEmpty(pending.BillingModel, pending.Model, pending.OriginalModel)
		}
		if strings.TrimSpace(merged.BillingModel) == "" {
			merged.BillingModel = firstNonEmpty(pending.BillingModel, pending.Model, merged.Model)
		}
		if strings.TrimSpace(merged.UpstreamModel) == "" {
			merged.UpstreamModel = pending.UpstreamModel
		}
		// Official status omits resolution — always prefer create request.
		if strings.TrimSpace(pending.VideoResolution) != "" {
			merged.VideoResolution = pending.VideoResolution
		}
		if merged.VideoDurationSeconds <= 0 {
			merged.VideoDurationSeconds = pending.VideoDurationSeconds
		}
	}
	if strings.TrimSpace(merged.Model) == "" {
		merged.Model = "grok-imagine-video"
	}
	if strings.TrimSpace(merged.BillingModel) == "" {
		merged.BillingModel = merged.Model
	}
	// A status response can name the output asset or even a per-poll ID.
	// Use the accepted task ID for every path, including content downloads.
	merged.ResponseID = taskRequestID
	merged.RequestID = StableGrokVideoBillingRequestID(taskRequestID)
	merged.VideoCount = 1
	// Pure video: do not keep legacy ImageCount (avoids image-path heuristics).
	merged.ImageCount = 0
	// Official default resolution is 480p when the create request omitted it.
	merged.VideoResolution = NormalizeVideoBillingResolutionOrDefault(merged.VideoResolution)
	// Official default duration is 8s when neither status nor create provided it.
	merged.VideoDurationSeconds = NormalizeVideoBillingDurationSecondsOrDefault(merged.VideoDurationSeconds)
	// E2E latency for async video: create accept → this discovery of done+url.
	// Bill on discovery, including background checks. Duration
	// must not be only the single discovery hop (~hundreds of ms).
	if pending != nil {
		if job := pending.Settlement; job != nil && job.Completion != nil {
			done := job.Completion
			merged.Model, merged.BillingModel = done.Model, done.BillingModel
			merged.VideoDurationSeconds, merged.Usage = done.DurationSeconds, done.Usage
			observedAt = done.ObservedAt
		}
		if e2e := GrokVideoE2EDuration(pending.CreatedAt, observedAt); e2e > 0 {
			merged.Duration = e2e
		}
	}
	if queue, ok := s.cache.(GrokVideoSettlementQueue); ok && pending != nil && pending.Settlement != nil {
		var completed []byte
		updated, job := *pending, *pending.Settlement
		updated.Settlement = &job
		if job.Completion == nil {
			job.Completion = &grokVideoCompletion{
				Model: merged.Model, BillingModel: merged.BillingModel,
				DurationSeconds: merged.VideoDurationSeconds, Usage: merged.Usage, ObservedAt: observedAt,
			}
			var err error
			completed, err = json.Marshal(updated)
			if err != nil {
				return nil, err
			}
		}
		merged.grokVideoPending = &updated
		merged.grokVideoClaim = uuid.NewString()
		claimed, err := queue.ClaimGrokVideoSettlement(ctx, key, merged.grokVideoClaim, 3*time.Minute, pending.snapshot, completed)
		if err != nil || !claimed {
			return nil, err
		}
	} else {
		claimed, err := s.ClaimGrokVideoBilling(ctx, taskRequestID, userID, apiKeyID)
		if err != nil || !claimed {
			return nil, err
		}
	}
	return &merged, nil
}

// Persist the first quote before entering the database transaction. A worker
// that has lost its claim may neither change this quote nor start a new debit.
func (s *OpenAIGatewayService) grokVideoSettlementPrice(ctx context.Context, input *OpenAIRecordUsageInput, cost *CostBreakdown, videoRate, accountRate float64) (*grokVideoSettlementPrice, error) {
	result := input.Result
	pending := result.grokVideoPending
	queue, ok := s.cache.(GrokVideoSettlementQueue)
	if !ok || pending == nil || pending.Settlement == nil || pending.Settlement.Completion == nil {
		return nil, errors.New("grok video settlement missing receipt")
	}
	updated, job, done := *pending, *pending.Settlement, *pending.Settlement.Completion
	if done.Price == nil {
		if cost == nil {
			return nil, errors.New("grok video settlement missing price")
		}
		done.Price = &grokVideoSettlementPrice{Cost: *cost, VideoRate: videoRate, AccountRate: accountRate}
	}
	updated.Settlement, job.Completion = &job, &done
	data, err := json.Marshal(updated)
	if err != nil {
		return nil, err
	}
	key := grokVideoPendingBillingKey(result.ResponseID, input.User.ID, input.APIKey.ID)
	if err := queue.SaveGrokVideoSettlementPrice(ctx, key, result.grokVideoClaim, data); err != nil {
		return nil, err
	}
	result.grokVideoPending = &updated
	return done.Price, nil
}

// RecordGrokMediaUsage uses the accepting request's identity on every path.
// Keep this identical for user polls, downloads and retries after a lost ack.
func (s *OpenAIGatewayService) RecordGrokMediaUsage(ctx context.Context, in *OpenAIRecordUsageInput) error {
	if in != nil && in.Result != nil && in.Result.grokVideoPending != nil {
		pending := in.Result.grokVideoPending
		job := pending.Settlement
		in.RequestPayloadHash = HashUsageRequestPayload([]byte(in.Result.ResponseID))
		in.InboundEndpoint = job.InboundEndpoint
		in.UpstreamEndpoint = job.UpstreamEndpoint
		in.QuotaPlatform = job.QuotaPlatform
		in.ChannelUsageFields = ChannelUsageFields{OriginalModel: pending.OriginalModel, ChannelMappedModel: pending.Model}
	}
	return s.RecordUsage(ctx, in)
}

func (s *OpenAIGatewayService) writeGrokVideoSettlementLog(ctx context.Context, log *UsageLog) error {
	if s.usageLogRepo == nil {
		return errors.New("grok video settlement log storage unavailable")
	}
	usageCtx, cancel := detachedBillingContext(ctx)
	defer cancel()
	_, err := s.usageLogRepo.Create(usageCtx, log)
	return err
}

// FinishGrokVideoBilling runs after the usage write, even when a client or
// worker has been cancelled. A crash before this point leaves a short lease.
func (s *OpenAIGatewayService) FinishGrokVideoBilling(ctx context.Context, result *OpenAIForwardResult, taskID string, userID, apiKeyID int64, billed bool) error {
	if result.grokVideoClaim == "" && billed {
		return nil
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if queue, ok := s.cache.(GrokVideoSettlementQueue); ok && result.grokVideoClaim != "" {
		var ttl time.Duration
		if billed {
			ttl = grokVideoBilledClaimTTL(s.cfg)
		}
		return queue.FinishGrokVideoSettlement(finishCtx, grokVideoPendingBillingKey(taskID, userID, apiKeyID), result.grokVideoClaim, ttl)
	}
	return s.ReleaseGrokVideoBilling(finishCtx, taskID, userID, apiKeyID)
}
