package restrict

import (
	"strconv"
	"sync"
	"time"

	"csust-got/config"
	"csust-got/entities"
	"csust-got/util"

	"golang.org/x/time/rate"
	. "gopkg.in/telebot.v3"
)

const (
	rateEntryIdleTTL  = 10 * time.Minute
	rateEvictInterval = 5 * time.Minute
)

type rateEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

var (
	limitMu   sync.Mutex
	limitMap  = make(map[string]*rateEntry, 16)
	lastEvict time.Time
)

func evictStaleLimitersLocked(now time.Time, idleTTL time.Duration) {
	if !lastEvict.IsZero() && now.Sub(lastEvict) < rateEvictInterval {
		return
	}
	for k, entry := range limitMap {
		if now.Sub(entry.lastSeen) > idleTTL {
			delete(limitMap, k)
		}
	}
	lastEvict = now
}

// CheckLimit 限制消息发送的频率，以防止刷屏.
func CheckLimit(m *Message) bool {
	rateConfig := config.BotConfig.RateLimitConfig
	now := time.Now()
	idleTTL := max(rateEntryIdleTTL, rateConfig.ExpireTime)
	if rateConfig.Limit > 0 && rateConfig.MaxToken > 0 {
		refill := time.Duration(float64(rateConfig.MaxToken)/rateConfig.Limit*float64(time.Second)) + time.Second
		idleTTL = max(idleTTL, refill)
	}

	key := strconv.FormatInt(m.Chat.ID, 10) + ":" + strconv.FormatInt(m.Sender.ID, 10)
	limitMu.Lock()
	evictStaleLimitersLocked(now, idleTTL)
	entry, ok := limitMap[key]
	if !ok {
		entry = &rateEntry{
			limiter: rate.NewLimiter(rate.Limit(rateConfig.Limit), rateConfig.MaxToken),
		}
		limitMap[key] = entry
	}
	entry.lastSeen = now
	limiter := entry.limiter
	limitMu.Unlock()

	if checkRate(m, limiter) {
		return true
	}
	util.DeleteMessage(m)
	return false
}

// return false if message should be limited.
func checkRate(m *Message, limiter *rate.Limiter) bool {
	rateConfig := config.BotConfig.RateLimitConfig

	msgTime := m.Time()
	checkTime := time.Now()
	if checkTime.Sub(msgTime) > rateConfig.ExpireTime {
		checkTime = time.Unix(msgTime.Unix(), int64(checkTime.Nanosecond()))
	}

	if m.Sticker != nil {
		return limiter.AllowN(checkTime, rateConfig.StickerCost)
	}
	if cmd := entities.FromMessage(m); cmd != nil {
		return limiter.AllowN(checkTime, rateConfig.CommandCost)
	}
	return limiter.AllowN(checkTime, rateConfig.Cost)
}
