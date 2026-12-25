package orm

import (
	"context"
	"errors"
	"strconv"

	"github.com/redis/go-redis/v9"
)

// AgentCronPolicyState contains the permission state relevant to a cron run.
type AgentCronPolicyState struct {
	WhiteListed bool
	Blocked     bool
	Shutdown    bool
	Banned      bool
}

// AgentCronPolicy checks the current permission state for a chat member via O(1) lookups.
func AgentCronPolicy(ctx context.Context, chatID, userID int64) (AgentCronPolicyState, error) {
	var state AgentCronPolicyState
	chatMember := strconv.FormatInt(chatID, 10)
	userMember := strconv.FormatInt(userID, 10)
	blockKey := wrapKey("black_list")

	pipe := rc.Pipeline()
	whiteCmd := pipe.SIsMember(ctx, wrapKey("white_list"), chatMember)
	chatBlockCmd := pipe.SIsMember(ctx, blockKey, chatMember)
	userBlockCmd := pipe.SIsMember(ctx, blockKey, userMember)
	shutdownCmd := pipe.Get(ctx, wrapKeyWithChat("shutdown", chatID))
	bannedCmd := pipe.Get(ctx, wrapKeyWithChatMember("banned", chatID, userID))
	_, err := pipe.Exec(ctx)
	if err != nil && !errors.Is(err, redis.Nil) {
		return state, err
	}
	if err := whiteCmd.Err(); err != nil {
		return state, err
	}
	if err := chatBlockCmd.Err(); err != nil {
		return state, err
	}
	if err := userBlockCmd.Err(); err != nil {
		return state, err
	}
	shutdown, err := agentCronPolicyBool(shutdownCmd)
	if err != nil {
		return state, err
	}
	banned, err := agentCronPolicyBool(bannedCmd)
	if err != nil {
		return state, err
	}
	state.WhiteListed = whiteCmd.Val()
	state.Blocked = chatBlockCmd.Val() || userBlockCmd.Val()
	state.Shutdown = shutdown
	state.Banned = banned
	return state, nil
}

func agentCronPolicyBool(command *redis.StringCmd) (bool, error) {
	value, err := command.Result()
	if errors.Is(err, redis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return false, err
	}
	return parsed > 0, nil
}
