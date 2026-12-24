//go:build integration

package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

type grokVideoLogFailOnce struct {
	service.UsageLogRepository
	fail bool
}

func (r *grokVideoLogFailOnce) Create(ctx context.Context, log *service.UsageLog) (bool, error) {
	if r.fail {
		r.fail = false
		return false, errors.New("simulated usage log outage")
	}
	return r.UsageLogRepository.Create(ctx, log)
}

func TestGrokVideoSettlementRetryCommitsOneDebitAndOneUsageRow(t *testing.T) {
	ctx := t.Context()
	client := testEntClient(t)
	cache, redis := videoQueueForTest(t)
	cfg := &config.Config{}
	cfg.Default.RateMultiplier = 1
	logs := &grokVideoLogFailOnce{UsageLogRepository: NewUsageLogRepository(client, integrationDB), fail: true}
	gateway := service.NewOpenAIGatewayService(
		nil, logs, NewUsageBillingRepository(client, integrationDB), nil, nil, nil,
		cache, cfg, nil, nil, service.NewBillingService(cfg, nil), nil, nil, nil,
		nil, &service.DeferredService{}, nil, nil, nil, nil, nil, nil, nil,
	)
	user := mustCreateUser(t, client, &service.User{Email: uuid.NewString() + "@example.com", Balance: 100})
	apiKey := mustCreateApiKey(t, client, &service.APIKey{UserID: user.ID, Key: "sk-" + uuid.NewString(), Name: "video"})
	account := mustCreateAccount(t, client, &service.Account{
		Name: uuid.NewString(), Platform: service.PlatformGrok, Type: service.AccountTypeAPIKey,
	})
	taskID := "task:" + uuid.NewString()
	requestID := service.StableGrokVideoBillingRequestID(taskID)
	// Settlement commits outside a test transaction. Remove this fixture so
	// later dashboard tests do not count its request or active user.
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := integrationDB.ExecContext(cleanupCtx, "DELETE FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", requestID, apiKey.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(cleanupCtx, "DELETE FROM usage_billing_dedup WHERE request_id=$1 AND api_key_id=$2", requestID, apiKey.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(cleanupCtx, "DELETE FROM api_keys WHERE id=$1", apiKey.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(cleanupCtx, "DELETE FROM accounts WHERE id=$1", account.ID)
		require.NoError(t, err)
		_, err = integrationDB.ExecContext(cleanupCtx, "DELETE FROM users WHERE id=$1", user.ID)
		require.NoError(t, err)
	})
	require.NoError(t, gateway.StoreGrokVideoPendingBilling(ctx, taskID, user.ID, apiKey.ID, service.GrokVideoPendingBilling{
		Model: "grok-imagine-video-1.5", VideoDurationSeconds: 8, VideoResolution: "720p",
		Settlement: &service.GrokVideoSettlement{AccountID: account.ID, QuotaPlatform: service.PlatformGrok},
	}))

	// Commit the debit, fail the usage insert, then lose the next Redis ack.
	// The third replay must be a no-op for both PostgreSQL tables.
	for attempt := range 3 {
		pending, err := gateway.LoadGrokVideoPendingBilling(ctx, taskID, user.ID, apiKey.ID)
		require.NoError(t, err)
		require.NotNil(t, pending)
		status := &service.OpenAIForwardResult{
			ResponseID: uuid.NewString(), VideoCount: 1, VideoDurationSeconds: 6 + attempt,
		}
		result, err := gateway.PrepareGrokVideoCompletion(ctx, taskID, user.ID, apiKey.ID, status, pending)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 6, result.VideoDurationSeconds)
		err = gateway.RecordGrokMediaUsage(ctx, &service.OpenAIRecordUsageInput{
			Result: result, APIKey: apiKey, User: user, Account: account,
		})
		if attempt == 0 {
			require.ErrorContains(t, err, "simulated usage log outage")
			require.NoError(t, gateway.FinishGrokVideoBilling(ctx, result, taskID, user.ID, apiKey.ID, false))
			cfg.Default.RateMultiplier = 3
			continue
		}
		require.NoError(t, err)
		if attempt == 1 {
			redis.FastForward(4 * time.Minute)
			continue
		}
		require.NoError(t, gateway.FinishGrokVideoBilling(ctx, result, taskID, user.ID, apiKey.ID, true))
	}
	require.False(t, redis.Exists(grokVideoDue))

	var balance, actual float64
	var claims, rows int
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT balance FROM users WHERE id=$1", user.ID).Scan(&balance))
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM usage_billing_dedup WHERE request_id=$1 AND api_key_id=$2", requestID, apiKey.ID).Scan(&claims))
	require.NoError(t, integrationDB.QueryRowContext(ctx, "SELECT COUNT(*), COALESCE(SUM(actual_cost),0) FROM usage_logs WHERE request_id=$1 AND api_key_id=$2", requestID, apiKey.ID).Scan(&rows, &actual))
	require.Equal(t, 1, claims)
	require.Equal(t, 1, rows)
	require.InDelta(t, 100-0.14*6, balance, 1e-8)
	require.InDelta(t, 0.14*6, actual, 1e-8)
}
