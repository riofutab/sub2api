package repository

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func videoQueueForTest(t *testing.T) (*gatewayCache, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return &gatewayCache{rdb: client}, server
}

func TestGrokVideoSettlementQueueRecoversExpiredLeases(t *testing.T) {
	cache, server := videoQueueForTest(t)
	ctx := t.Context()
	const key = "11:32:task:abc"
	now := time.Now()
	first := now.Add(time.Minute)
	lease := first.Add(time.Minute)
	require.NoError(t, cache.ScheduleGrokVideoSettlement(ctx, key, []byte("original"), 24*time.Hour, first))
	require.NoError(t, cache.ScheduleGrokVideoSettlement(ctx, key, []byte("duplicate"), 24*time.Hour, now))
	value, err := cache.GetGrokVideoPendingBilling(ctx, key)
	require.NoError(t, err)
	require.Equal(t, "original", string(value))
	take := func(at time.Time) []string {
		got, err := cache.LeaseGrokVideoSettlements(ctx, at, at.Add(time.Minute), 1)
		require.NoError(t, err)
		return got
	}
	require.Empty(t, take(now))
	require.Equal(t, []string{key}, take(first))
	require.Empty(t, take(first))
	require.Equal(t, []string{key}, take(lease))
	require.NoError(t, cache.RetryGrokVideoSettlement(ctx, key, lease, time.Time{}), "an expired lease cannot discard the newer one")
	require.True(t, server.Exists(grokVideoDue))
	retry := lease.Add(3 * time.Minute)
	require.NoError(t, cache.RetryGrokVideoSettlement(ctx, key, lease.Add(time.Minute), retry))
	require.Empty(t, take(lease.Add(2*time.Minute)))
	require.Equal(t, []string{key}, take(retry))
	require.NoError(t, cache.RetryGrokVideoSettlement(ctx, key, retry.Add(time.Minute), time.Time{}))
	require.Empty(t, take(retry.Add(time.Hour)))
}

func TestGrokVideoSettlementClaimIsSharedAndRecoverable(t *testing.T) {
	cache, server := videoQueueForTest(t)
	ctx := t.Context()
	const key = "11:32:task"
	now := time.Now()
	require.NoError(t, cache.ScheduleGrokVideoSettlement(ctx, key, []byte("job"), 24*time.Hour, now))
	acquired, err := cache.ClaimGrokVideoSettlement(ctx, key, "abandoned", time.Minute, []byte("job"), nil)
	require.NoError(t, err)
	require.True(t, acquired)
	server.FastForward(2 * time.Minute)
	var winners []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, token := range []string{"poll", "content", "background"} {
		wg.Go(func() {
			ok, err := cache.ClaimGrokVideoSettlement(ctx, key, token, time.Minute, []byte("job"), nil)
			if err != nil {
				t.Errorf("claim failed: %v", err)
			}
			if ok {
				mu.Lock()
				winners = append(winners, token)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	require.Len(t, winners, 1)
	require.NoError(t, cache.FinishGrokVideoSettlement(ctx, key, "abandoned", 0))
	legacyClaim, err := cache.ClaimGrokVideoBilled(ctx, key, time.Hour)
	require.NoError(t, err)
	require.False(t, legacyClaim)
	require.NoError(t, cache.FinishGrokVideoSettlement(ctx, key, winners[0], 0))
	require.True(t, server.Exists(grokVideoDue))
	acquired, err = cache.ClaimGrokVideoSettlement(ctx, key, "retry", time.Minute, []byte("job"), nil)
	require.NoError(t, err)
	require.True(t, acquired)
	require.NoError(t, cache.FinishGrokVideoSettlement(ctx, key, "retry", 48*time.Hour))
	require.NoError(t, cache.RetryGrokVideoSettlement(ctx, key, now, now.Add(time.Minute)))
	require.False(t, server.Exists(grokVideoDue))
	require.Equal(t, 48*time.Hour, server.TTL(grokVideoBilledPrefix+key))
	acquired, err = cache.ClaimGrokVideoSettlement(context.Background(), key, "late", time.Minute, []byte("job"), nil)
	require.NoError(t, err)
	require.False(t, acquired)
}

func TestGrokVideoSettlementReceiptSurvivesCrashWithoutExtendingExpiry(t *testing.T) {
	cache, server := videoQueueForTest(t)
	ctx := t.Context()
	const key = "11:32:task:ab"
	now := time.Now()
	require.NoError(t, cache.ScheduleGrokVideoSettlement(ctx, key, []byte("job"), time.Hour, now))
	server.FastForward(10 * time.Minute)
	lease := now.Add(12 * time.Minute)
	due, err := cache.LeaseGrokVideoSettlements(ctx, now, lease, 1)
	require.NoError(t, err)
	require.Equal(t, []string{key}, due)
	ok, err := cache.ClaimGrokVideoSettlement(ctx, key, "worker", time.Minute, []byte("job"), []byte("completed"))
	require.NoError(t, err)
	require.True(t, ok)
	require.Error(t, cache.SaveGrokVideoSettlementPrice(ctx, key, "wrong-owner", []byte("other-price")))
	require.NoError(t, cache.SaveGrokVideoSettlementPrice(ctx, key, "worker", []byte("priced")))
	require.NoError(t, cache.RetryGrokVideoSettlement(ctx, key, lease, time.Time{}))
	require.True(t, server.Exists(grokVideoDue), "stale terminal status cannot drop observed completion")
	require.Equal(t, 50*time.Minute, server.TTL(grokVideoPendingBillingPrefix+key))

	server.FastForward(2 * time.Minute)
	// The worker died before the acknowledgement. A stale poll must not
	// overwrite the first completion with a different duration.
	ok, err = cache.ClaimGrokVideoSettlement(ctx, key, "stale", time.Minute, []byte("job"), []byte("changed"))
	require.NoError(t, err)
	require.False(t, ok)
	receipt, err := cache.GetGrokVideoPendingBilling(ctx, key)
	require.NoError(t, err)
	require.Equal(t, "priced", string(receipt))
	ok, err = cache.ClaimGrokVideoSettlement(ctx, key, "replacement", time.Minute, receipt, nil)
	require.NoError(t, err)
	require.True(t, ok)
	require.Error(t, cache.SaveGrokVideoSettlementPrice(ctx, key, "worker", []byte("other-price")))
	require.Error(t, cache.FinishGrokVideoSettlement(ctx, key, "worker", time.Hour))
	require.True(t, server.Exists(grokVideoDue))
	require.NoError(t, cache.FinishGrokVideoSettlement(ctx, key, "replacement", 0))

	server.FastForward(time.Hour)
	ok, err = cache.ClaimGrokVideoSettlement(ctx, key, "expired", time.Minute, receipt, nil)
	require.NoError(t, err)
	require.False(t, ok)
	require.False(t, server.Exists(grokVideoBilledPrefix+key))
}

func TestGrokVideoSettlementScheduleRedisFailureIsRetryable(t *testing.T) {
	cache, server := videoQueueForTest(t)
	ctx := t.Context()
	const key = "11:32:task"
	now := time.Now()
	require.NoError(t, server.Set(grokVideoDue, "wrong type"))
	require.Error(t, cache.ScheduleGrokVideoSettlement(ctx, key, []byte("job"), time.Hour, now))
	require.False(t, server.Exists(grokVideoPendingBillingPrefix+key))
	server.Del(grokVideoDue)
	require.NoError(t, cache.ScheduleGrokVideoSettlement(ctx, key, []byte("job"), time.Hour, now))
	due, err := cache.LeaseGrokVideoSettlements(ctx, now, now.Add(time.Minute), 4)
	require.NoError(t, err)
	require.Equal(t, []string{key}, due)
}
