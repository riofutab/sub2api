package service

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/adminaccess"
)

// ObservedRateLimit identifies the cooldown on the account loaded before an
// upstream request. The UI uses the same identity to reject late responses.
type ObservedRateLimit struct {
	AccountID   int64     `json:"account_id"`
	Platform    string    `json:"platform"`
	AccountType string    `json:"account_type"`
	LimitedAt   time.Time `json:"rate_limited_at"`
	ResetAt     time.Time `json:"rate_limit_reset_at"`
}

type rateLimitRecoveryRepository interface {
	ClearRateLimitIfObserved(context.Context, ObservedRateLimit) (bool, error)
}

func hasRemainingQuota(usedPercent float64) bool {
	return usedPercent >= 0 && usedPercent < 100
}

// Callers must establish recovery from a fresh, provider-specific signal.
// Never fall back to the broad admin reset: overload, model limits and
// temporary scheduling blocks are independent of the account quota.
func clearObservedRateLimit(ctx context.Context, repo AccountRepository, account *Account) *ObservedRateLimit {
	if account == nil || account.ID <= 0 || account.IsShadow() || account.RateLimitedAt == nil || account.RateLimitResetAt == nil ||
		(account.Status != "" && !account.IsActive()) ||
		ctx.Err() != nil || adminaccess.RestrictedFromContext(ctx) != nil {
		return nil
	}
	recovery, ok := repo.(rateLimitRecoveryRepository)
	if !ok {
		return nil
	}
	observed := ObservedRateLimit{
		AccountID: account.ID, Platform: account.Platform, AccountType: account.Type,
		LimitedAt: *account.RateLimitedAt, ResetAt: *account.RateLimitResetAt,
	}
	cleared, err := recovery.ClearRateLimitIfObserved(ctx, observed)
	if err != nil {
		slog.Warn("account_rate_limit_recovery_failed", "account_id", account.ID, "platform", account.Platform, "error", err)
		return nil
	}
	if !cleared {
		return nil
	}
	return &observed
}

// The Claude usage endpoint reports quota, not request throughput. Only
// reconcile a cooldown attributable to a known 5h or weekly quota window.
func anthropicQuotaCooldown(account *Account, now time.Time) bool {
	if account == nil || !account.IsAnthropicOAuthOrSetupToken() ||
		account.RateLimitResetAt == nil || !account.RateLimitResetAt.After(now) {
		return false
	}
	until := account.RateLimitResetAt.Unix()
	fiveHour := account.SessionWindowEnd != nil && account.SessionWindowEnd.Unix() == until &&
		(account.SessionWindowStatus == "rejected" || parseExtraFloat64(account.Extra["session_window_utilization"]) >= 1)
	weeklyReset := parseSchedulingResetAt(account.Extra["passive_usage_7d_reset"])
	weekly := weeklyReset != nil && weeklyReset.Unix() == until &&
		parseExtraFloat64(account.Extra["passive_usage_7d_utilization"]) >= 1
	return fiveHour || weekly
}

func anthropicQuotaRecovered(account *Account, resp *ClaudeUsageResponse, now time.Time) bool {
	if !anthropicQuotaCooldown(account, now) || account.Type != AccountTypeOAuth || resp == nil {
		return false
	}
	for _, window := range []ClaudeUsageWindow{resp.FiveHour, resp.SevenDay} {
		reset, err := parseTime(window.ResetsAt)
		if err != nil || !reset.After(now) || !window.utilizationPresent || !hasRemainingQuota(window.Utilization) {
			return false
		}
	}
	return true
}

// A successful 5h request alone says nothing about a weekly cooldown.
// The model-only 7d_oi window is handled independently by Fable recovery.
func anthropicHeadersShowRecovery(account *Account, headers http.Header, now time.Time) bool {
	if !anthropicQuotaCooldown(account, now) {
		return false
	}
	for _, window := range []string{"5h", "7d"} {
		prefix := "anthropic-ratelimit-unified-" + window + "-"
		status := headers.Get(prefix + "status")
		usage := headers.Get(prefix + "utilization")
		allowed := status == "allowed" || status == "allowed_warning" || (status == "" && usage != "")
		if isAnthropicWindowExceeded(headers, window) || !allowed {
			return false
		}
		if usage != "" {
			util, err := strconv.ParseFloat(usage, 64)
			if err != nil || !hasRemainingQuota(util*100) {
				return false
			}
		}
		if headers.Get(prefix+"reset") != "" {
			if _, ok := parseAnthropicWindowReset(headers, window, now); !ok {
				return false
			}
		}
	}
	return true
}

// Antigravity returns per-group windows. Require an exhausted window observed
// during this cooldown with the same reset time, and a complete, healthy
// replacement for all previously observed groups.
func antigravityQuotaRecovered(account *Account, old *antigravityUsageCache, fresh *UsageInfo, now time.Time) bool {
	if account == nil || account.Platform != PlatformAntigravity || account.Type != AccountTypeOAuth ||
		account.RateLimitedAt == nil || account.RateLimitResetAt == nil || !account.RateLimitResetAt.After(now) ||
		old == nil || old.timestamp.Before(*account.RateLimitedAt) || old.usageInfo == nil || fresh == nil ||
		fresh.IsForbidden || fresh.IsBanned || fresh.NeedsVerify || fresh.NeedsReauth || fresh.Error != "" || fresh.ErrorCode != "" {
		return false
	}
	healthy := make(map[string]bool)
	for _, group := range fresh.AntigravityQuotaGroups {
		if group == nil || group.Key == "" {
			return false
		}
		var short, weekly bool
		for _, window := range group.Windows {
			if window == nil || window.ResetsAt == nil || !window.ResetsAt.After(now) ||
				!hasRemainingQuota(window.Utilization) {
				return false
			}
			short = short || window.Window == "5h"
			weekly = weekly || window.Window == "weekly"
		}
		if !short || !weekly {
			return false
		}
		healthy[group.Key] = true
	}
	for _, model := range fresh.AntigravityQuota {
		if model == nil || !hasRemainingQuota(model.Utilization) {
			return false
		}
	}
	for key, model := range old.usageInfo.AntigravityQuota {
		if model != nil && model.Utilization >= 100 && fresh.AntigravityQuota[key] == nil {
			return false
		}
	}
	matched := false
	for _, group := range old.usageInfo.AntigravityQuotaGroups {
		if group == nil || !healthy[group.Key] {
			return false
		}
		for _, window := range group.Windows {
			if window != nil && (window.Window == "5h" || window.Window == "weekly") &&
				window.Utilization >= 100 && window.ResetsAt != nil && window.ResetsAt.Unix() == account.RateLimitResetAt.Unix() {
				matched = true
			}
		}
	}
	return matched
}
