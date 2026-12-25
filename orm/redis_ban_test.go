package orm

import (
	"sync"
	"testing"
	"time"

	"csust-got/config"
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

func TestFakeBanConcurrentExtensionClaimsCooldownOnce(t *testing.T) {
	mr := setupAgentV3Redis(t)

	const (
		chatID   int64 = -1003
		bannerID int64 = 12
		bannedID int64 = 22
		callers        = 32
	)
	require.True(t, Ban(chatID, 0, bannedID, time.Minute))

	start := make(chan struct{})
	results := make(chan FakeBanResult, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results <- FakeBan(chatID, bannerID, bannedID, time.Minute, 30*time.Second)
		}()
	}
	close(start)
	wg.Wait()
	close(results)

	extended := 0
	for result := range results {
		if result == FakeBanExtended {
			extended++
		} else {
			require.Equal(t, FakeBanCooldown, result)
		}
	}
	require.Equal(t, 1, extended)
	require.Equal(t, 90*time.Second, mr.TTL(wrapKeyWithChatMember("banned", chatID, bannedID)))
	require.True(t, IsFakeBanInCD(chatID, bannerID))
	require.InDelta(t, util.GetBanCD(30*time.Second).Seconds(), GetBannerDuration(chatID, bannerID).Seconds(), 2)
}

func TestLegacyRedisAtomicityFileCacheAndMiddlewareFlags(t *testing.T) {
	mr := setupAgentV3Redis(t)

	// GetFileCache miss must return nil, nil without creating a TTL on the missing key.
	cached, err := GetFileCache([]string{"sticker", "missing"}, time.Hour)
	require.NoError(t, err)
	require.Nil(t, cached)
	require.False(t, mr.Exists(wrapKey("file_cache:sticker:missing")))

	require.NoError(t, SetFileCache([]string{"sticker", "hit"}, &FileCache{FileId: "fid-1", Filename: "a.png"}, time.Hour))
	cached, err = GetFileCache([]string{"sticker", "hit"}, 2*time.Hour)
	require.NoError(t, err)
	require.NotNil(t, cached)
	require.Equal(t, "fid-1", cached.FileId)

	// Atomic ToggleBool.
	toggleKey := wrapKeyWithChat("no_sticker", -500)
	require.NoError(t, ToggleBool(toggleKey))
	ok, err := GetBool(toggleKey)
	require.NoError(t, err)
	require.True(t, ok)
	require.NoError(t, ToggleBool(toggleKey))
	ok, err = GetBool(toggleKey)
	require.NoError(t, err)
	require.False(t, ok)

	// Atomic McRaiseSoul and PopMcDeadSouls.
	oldMc := config.BotConfig.McConfig
	t.Cleanup(func() { config.BotConfig.McConfig = oldMc })
	config.BotConfig.McConfig.Mc2Dead = 3
	config.BotConfig.McConfig.Timout = 60

	endgame, souls, err := McRaiseSoul(-500, 101)
	require.NoError(t, err)
	require.False(t, endgame)
	require.Nil(t, souls)
	endgame, souls, err = McRaiseSoul(-500, 102)
	require.NoError(t, err)
	require.False(t, endgame)
	require.Nil(t, souls)
	endgame, souls, err = McRaiseSoul(-500, 103)
	require.NoError(t, err)
	require.True(t, endgame)
	require.Equal(t, []string{"101", "102", "103"}, souls)
	require.NoError(t, McDead(-500, souls))
	popped, err := PopMcDeadSouls(-500)
	require.NoError(t, err)
	require.Equal(t, souls, popped)
	poppedAgain, err := PopMcDeadSouls(-500)
	require.NoError(t, err)
	require.Nil(t, poppedAgain)

	// Batched GetChatMiddlewareFlags.
	Shutdown(-600)
	require.True(t, ToggleNoStickerMode(-600))
	require.True(t, Ban(-600, 0, 77, time.Minute))
	require.NoError(t, SetByeWorldDuration(-600, 77, 15*time.Second))
	require.NoError(t, McDead(-600, []int64{77}))
	flags, err := GetChatMiddlewareFlags(t.Context(), -600, 77)
	require.NoError(t, err)
	require.True(t, flags.Shutdown)
	require.True(t, flags.NoSticker)
	require.True(t, flags.Banned)
	require.True(t, flags.ByeWorld)
	require.Equal(t, 15*time.Second, flags.ByeWorldDuration)
	require.True(t, flags.McDead)
}
