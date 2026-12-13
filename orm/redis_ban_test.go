package orm

import (
	"testing"
	"time"

	"csust-got/util"

	"github.com/stretchr/testify/require"
)

func TestAddBanDurationOnlySetsCDWhenTargetAlreadyBanned(t *testing.T) {
	setupAgentV3Redis(t)

	const (
		chatID   int64 = -1001
		bannerID int64 = 10
		bannedID int64 = 20
	)

	require.False(t, AddBanDuration(chatID, bannerID, bannedID, 30*time.Second))
	require.False(t, IsFakeBanInCD(chatID, bannerID))
	require.False(t, IsBanned(chatID, bannedID))

	require.True(t, Ban(chatID, 0, bannedID, 60*time.Second))
	require.True(t, IsBanned(chatID, bannedID))
	require.False(t, IsFakeBanInCD(chatID, bannerID))

	require.True(t, AddBanDuration(chatID, bannerID, bannedID, 30*time.Second))
	require.True(t, IsFakeBanInCD(chatID, bannerID))
	require.Greater(t, GetBannedDuration(chatID, bannedID), 60*time.Second)
	require.InDelta(t, util.GetBanCD(30*time.Second).Seconds(), GetBannerDuration(chatID, bannerID).Seconds(), 2)
}

func TestBanSetsCDOnSuccess(t *testing.T) {
	setupAgentV3Redis(t)

	const (
		chatID   int64 = -1002
		bannerID int64 = 11
		bannedID int64 = 21
	)

	require.True(t, Ban(chatID, bannerID, bannedID, 60*time.Second))
	require.True(t, IsBanned(chatID, bannedID))
	require.True(t, IsFakeBanInCD(chatID, bannerID))
	require.InDelta(t, util.GetBanCD(60*time.Second).Seconds(), GetBannerDuration(chatID, bannerID).Seconds(), 2)
}
