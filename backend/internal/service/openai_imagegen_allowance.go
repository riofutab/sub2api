package service

// ChatGPT 生图额度与 Codex 文字用量是两份独立的额度。
//
// chatgpt.com/backend-api/codex/images/* 消耗的是每日生图额度：响应头带
// x-codex-active-limit: imagegen_premium，主窗口 1440 分钟；额度用完时返回
// 429「The usage limit has been reached」，正文里没有图片模型名。原先这些都被
// 当成 Codex 5h/7d 用量处理，生图额度用完会让整个账号被限流或被自动暂停，
// 连仍然可用的文字模型也一起停掉。

import (
	"context"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
)

const codexActiveLimitHeader = "x-codex-active-limit"

// codexImagegenSnapshotThrottle 按账号限制生图额度的写库频率；与 Codex 用量的
// 节流分开，生图流量不会推迟文字用量快照的写入。
var codexImagegenSnapshotThrottle = newAccountWriteThrottle(openAICodexSnapshotPersistMinInterval)

// isCodexImagegenLimitHeaders 判断这组 x-codex-* 响应头描述的是生图额度，而不是 Codex 用量。
func isCodexImagegenLimitHeaders(headers http.Header) bool {
	if headers == nil {
		return false
	}
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(headers.Get(codexActiveLimitHeader))), "imagegen")
}

// buildCodexImagegenExtraUpdates 把生图额度写进单独的 codex_imagegen_* 字段；
// 响应头与生图额度无关时返回 nil。
func buildCodexImagegenExtraUpdates(headers http.Header, now time.Time) map[string]any {
	if !isCodexImagegenLimitHeaders(headers) {
		return nil
	}
	used, err := strconv.ParseFloat(strings.TrimSpace(headers.Get("x-codex-primary-used-percent")), 64)
	if err != nil {
		return nil
	}
	updates := map[string]any{
		"codex_imagegen_limit":        strings.TrimSpace(headers.Get(codexActiveLimitHeader)),
		"codex_imagegen_used_percent": used,
		"codex_imagegen_updated_at":   now.Format(time.RFC3339),
	}
	if minutes, err := strconv.Atoi(strings.TrimSpace(headers.Get("x-codex-primary-window-minutes"))); err == nil && minutes > 0 {
		updates["codex_imagegen_window_minutes"] = minutes
	}
	if resetAt, err := strconv.ParseInt(strings.TrimSpace(headers.Get("x-codex-primary-reset-at")), 10, 64); err == nil && resetAt > 0 {
		updates["codex_imagegen_reset_at"] = time.Unix(resetAt, 0).In(now.Location()).Format(time.RFC3339)
	} else if after, err := strconv.ParseInt(strings.TrimSpace(headers.Get("x-codex-primary-reset-after-seconds")), 10, 64); err == nil && after >= 0 {
		updates["codex_imagegen_reset_at"] = now.Add(time.Duration(after) * time.Second).Format(time.RFC3339)
	}
	return updates
}

// updateCodexImagegenSnapshot 保存响应里带回的生图额度。
func (s *OpenAIGatewayService) updateCodexImagegenSnapshot(accountID int64, headers http.Header) {
	if s == nil || s.accountRepo == nil {
		return
	}
	now := time.Now()
	updates := buildCodexImagegenExtraUpdates(headers, now)
	if len(updates) == 0 {
		return
	}
	if !codexImagegenSnapshotThrottle.Allow(accountID, now) {
		return
	}
	go func() {
		updateCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.accountRepo.UpdateExtra(updateCtx, accountID, updates); err != nil {
			slog.Warn("openai_codex_imagegen_snapshot_persist_failed", "account_id", accountID, "error", err)
		}
	}()
}

// openAIImagesCodexDirectRequestContextKey 标记直连 chatgpt.com/backend-api/codex/images/*
// 的请求：这类请求只消耗生图额度，不经过文字模型。
type openAIImagesCodexDirectRequestContextKey struct{}

func withOpenAIImagesCodexDirectRequest(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, openAIImagesCodexDirectRequestContextKey{}, true)
}

func isOpenAIImagesCodexDirectRequest(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	direct, _ := ctx.Value(openAIImagesCodexDirectRequestContextKey{}).(bool)
	return direct
}

// HandleOpenAIImageQuota429 把 codex/images 端点返回的 429 只记在生图范围上，
// 到上游给出的重置时间为止，并保存生图额度；账号的文字模型照常可调度。
func (s *RateLimitService) HandleOpenAIImageQuota429(ctx context.Context, account *Account, statusCode int, headers http.Header, responseBody []byte) bool {
	if s == nil || account == nil || s.accountRepo == nil {
		return false
	}
	if account.Platform != PlatformOpenAI || statusCode != http.StatusTooManyRequests {
		return false
	}
	if !account.ShouldHandleErrorCode(statusCode) {
		slog.Info("openai_image_rate_limit_skipped_by_error_code_policy", "account_id", account.ID, "status_code", statusCode)
		return false
	}
	resetAt := openAIImageRateLimitResetAt(headers, responseBody)
	if err := s.accountRepo.SetModelRateLimit(ctx, account.ID, openAIImageGenerationRateLimitKey, resetAt, openAIImageRateLimitReason); err != nil {
		slog.Warn("openai_image_rate_limit_set_model_rate_limit_failed", "account_id", account.ID, "scope", openAIImageGenerationRateLimitKey, "error", err)
	} else {
		slog.Info("openai_image_rate_limited", "account_id", account.ID, "scope", openAIImageGenerationRateLimitKey, "reset_at", resetAt, "reset_in", time.Until(resetAt).Truncate(time.Second))
	}
	if updates := buildCodexImagegenExtraUpdates(headers, time.Now()); len(updates) > 0 {
		if err := s.accountRepo.UpdateExtra(ctx, account.ID, updates); err != nil {
			slog.Warn("openai_codex_imagegen_snapshot_persist_failed", "account_id", account.ID, "error", err)
		}
	}
	return true
}

// RecoverAccountAfterSuccessfulModelTest 仅恢复测试验证过的额度。Compact 始终走文字链路。
func (s *RateLimitService) RecoverAccountAfterSuccessfulModelTest(ctx context.Context, accountID int64, testedModel, mode string) (*SuccessfulTestRecoveryResult, error) {
	if normalizeAccountTestMode(mode) == AccountTestModeCompact {
		return s.recoverAfterTest(ctx, accountID, AccountRecoveryOptions{codexTextReset: true})
	}
	return s.recoverAfterTest(ctx, accountID, AccountRecoveryOptions{testedModel: &testedModel})
}

// nil 沿用原来的全量恢复；空切片表示没有可清理的范围。不要先清空再写回，
// 否则会短暂放行另一份额度，且可能覆盖并发写入的新限流。
func (o AccountRecoveryOptions) recoveryModelScopes(account *Account) []string {
	if !isOpenAIOAuthAccount(account) || (o.testedModel == nil && !o.codexTextReset) {
		return nil
	}
	limits, _ := account.Extra[modelRateLimitsKey].(map[string]any)
	scopes := make([]string, 0, 3)
	quota := openAICodexTextRateLimitKey
	if o.testedModel != nil {
		model := *o.testedModel
		if model == "" {
			model = openai.DefaultTestModel
		}
		mapped := strings.TrimSpace(account.GetMappedModel(model))
		if isOpenAIImageModel(mapped) {
			quota = openAIImageGenerationRateLimitKey
		}
		for _, key := range []string{mapped, canonicalOpenAIAccountSchedulingModel(account, model)} {
			if key == "" || key == openAIImageGenerationRateLimitKey || key == openAICodexTextRateLimitKey || (len(scopes) > 0 && scopes[0] == key) {
				continue
			}
			if _, ok := limits[key]; ok {
				scopes = append(scopes, key)
			}
		}
	}
	if _, ok := limits[quota]; ok {
		scopes = append(scopes, quota)
	}
	return scopes
}

func (s *RateLimitService) clearModelScopes(ctx context.Context, accountID int64, scopes []string) error {
	for _, scope := range scopes {
		if err := s.accountRepo.ClearModelRateLimit(ctx, accountID, scope); err != nil {
			return err
		}
	}
	return nil
}
