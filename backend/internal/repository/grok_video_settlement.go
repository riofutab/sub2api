package repository

import (
	"context"
	"errors"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/redis/go-redis/v9"
)

var _ service.GrokVideoSettlementQueue = (*gatewayCache)(nil)

const grokVideoDue = "grok_video_settlement:due"

// The member is the existing user:key:task identifier. Pricing and routing
// data have the same lifetime as the pending snapshot. Never scan the keyspace.
var scheduleGrokVideo = redis.NewScript(`
-- Lua runtime errors do not roll back writes. Check the due set before
-- creating a receipt, so a wrong-type key cannot strand a new task.
redis.call('ZSCORE', KEYS[2], ARGV[4])
if redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2], 'NX') then
  redis.call('ZADD', KEYS[2], ARGV[3], ARGV[4])
end
return 1
`)

func (c *gatewayCache) ScheduleGrokVideoSettlement(ctx context.Context, key string, payload []byte, ttl time.Duration, at time.Time) error {
	if key == "" || len(payload) == 0 || ttl < time.Millisecond || at.IsZero() {
		return errors.New("invalid grok video settlement")
	}
	return scheduleGrokVideo.Run(ctx, c.rdb, []string{grokVideoPendingBillingPrefix + key, grokVideoDue}, payload, ttl.Milliseconds(), at.UnixMilli(), key).Err()
}

// Move rather than pop. Another node can recover the work after a crash.
var leaseGrokVideos = redis.NewScript(`
local due = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, ARGV[3])
for _, k in ipairs(due) do
  redis.call('ZADD', KEYS[1], ARGV[2], k)
end
return due
`)

func (c *gatewayCache) LeaseGrokVideoSettlements(ctx context.Context, now, until time.Time, limit int) ([]string, error) {
	if limit <= 0 || until.UnixMilli() <= now.UnixMilli() {
		return nil, errors.New("invalid grok video lease")
	}
	return leaseGrokVideos.Run(ctx, c.rdb, []string{grokVideoDue}, now.UnixMilli(), until.UnixMilli(), limit).StringSlice()
}

// A stale worker cannot revive an acknowledged job or change a newer lease.
var retryGrokVideo = redis.NewScript(`
if tonumber(redis.call('ZSCORE', KEYS[1], ARGV[1])) ~= tonumber(ARGV[2]) then return 0 end
if ARGV[3] == '0' then return redis.call('ZREM', KEYS[1], ARGV[1]) end
return redis.call('ZADD', KEYS[1], ARGV[3], ARGV[1])
`)

func (c *gatewayCache) RetryGrokVideoSettlement(ctx context.Context, key string, lease, next time.Time) error {
	var at int64
	if !next.IsZero() {
		at = next.UnixMilli()
	}
	return retryGrokVideo.Run(ctx, c.rdb, []string{grokVideoDue}, key, lease.UnixMilli(), at).Err()
}

// Use the existing poll/content claim key. A short owner token protects an
// in-flight write. Only a committed usage write gets the full dedup lifetime.
// The conditional update prevents an expired/replaced task from being
// claimed and preserves the first observation for retries after a crash.
var claimGrokVideo = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if redis.call('EXISTS', KEYS[2]) == 1 then return 0 end
-- Supersede any earlier polling lease. Its stale "expired" response must
-- not discard a receipt while the usage writer is still running.
redis.call('ZADD', KEYS[3], ARGV[5], ARGV[6])
if ARGV[2] ~= '' then
  redis.call('SET', KEYS[1], ARGV[2], 'KEEPTTL')
end
redis.call('SET', KEYS[2], ARGV[3], 'PX', ARGV[4])
return 1
`)

func (c *gatewayCache) ClaimGrokVideoSettlement(ctx context.Context, key, token string, ttl time.Duration, snapshot, completed []byte) (bool, error) {
	if key == "" || token == "" || len(snapshot) == 0 || ttl < time.Millisecond {
		return false, errors.New("invalid grok video settlement claim")
	}
	n, err := claimGrokVideo.Run(ctx, c.rdb, []string{grokVideoPendingBillingPrefix + key, grokVideoBilledPrefix + key, grokVideoDue},
		snapshot, completed, token, ttl.Milliseconds(), time.Now().Add(ttl).UnixMilli(), key).Int()
	return n == 1, err
}

var saveGrokVideoPrice = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
if not redis.call('SET', KEYS[2], ARGV[2], 'XX', 'KEEPTTL') then return 0 end
return 1
`)

func (c *gatewayCache) SaveGrokVideoSettlementPrice(ctx context.Context, key, token string, snapshot []byte) error {
	n, err := saveGrokVideoPrice.Run(ctx, c.rdb, []string{grokVideoBilledPrefix + key, grokVideoPendingBillingPrefix + key}, token, snapshot).Int()
	if err == nil && n == 0 {
		return errors.New("grok video settlement receipt or claim expired")
	}
	return err
}

var finishGrokVideo = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[2] then return 0 end
if ARGV[3] == '0' then
  redis.call('ZADD', KEYS[2], ARGV[4], ARGV[1])
  return redis.call('DEL', KEYS[1])
end
redis.call('ZREM', KEYS[2], ARGV[1])
redis.call('SET', KEYS[1], '1', 'PX', ARGV[3])
return 1
`)

func (c *gatewayCache) FinishGrokVideoSettlement(ctx context.Context, key, token string, billedTTL time.Duration) error {
	n, err := finishGrokVideo.Run(ctx, c.rdb, []string{grokVideoBilledPrefix + key, grokVideoDue}, key, token, billedTTL.Milliseconds(), time.Now().Add(time.Minute).UnixMilli()).Int()
	if err == nil && n == 0 && billedTTL > 0 {
		return errors.New("grok video settlement claim expired")
	}
	return err
}
