package orm

import (
	"errors"

	"csust-got/config"
)

var errSessionConfigRequired = errors.New("bot configuration is not initialized")

// NewProductionAgentV3SessionRepository borrows orm's initialized client and configured prefix.
func NewProductionAgentV3SessionRepository() (*AgentV3SessionRepository, error) {
	if config.BotConfig == nil {
		return nil, errSessionConfigRequired
	}
	return NewAgentV3SessionRepository(rc, config.BotConfig.RedisConfig.KeyPrefix)
}
