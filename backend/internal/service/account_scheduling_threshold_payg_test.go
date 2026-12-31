//go:build unit

package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSchedulingThresholdIgnoresPlanSnapshotAfterMoveToPayG(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(time.Hour).Format(time.RFC3339)
	pauses := func(platform, mode string) bool {
		return EvaluateAccountSchedulingThreshold(&Account{
			Platform: platform, Type: AccountTypeAPIKey,
			Extra:       map[string]any{platform + "_weekly_used_percent": 95.0, platform + "_weekly_reset_at": reset},
			Credentials: map[string]any{"account_mode": mode, "account_scheduling_threshold": 80},
		}, nil, now).ShouldPause
	}
	for _, platform := range []string{PlatformKimi, PlatformZhipu, PlatformMiniMax} {
		require.True(t, pauses(platform, AccountModeCoding), platform)
		require.False(t, pauses(platform, AccountModePayG), platform)
	}
	require.True(t, pauses(PlatformOpenCodeGo, AccountModeGo))
	require.False(t, pauses(PlatformOpenCodeGo, AccountModeZen))
}
