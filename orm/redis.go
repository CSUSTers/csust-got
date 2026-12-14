package orm

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"csust-got/config"
	"csust-got/log"
	"csust-got/util"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

var rc *redis.Client

// InitRedis init redis.
func InitRedis() {
	rc = NewClient()
}

// IsRedisReady reports whether the global Redis client has been initialized.
func IsRedisReady() bool {
	return rc != nil
}

// NewClient new redis client.
func NewClient() *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:     config.BotConfig.RedisConfig.RedisAddr,
		Password: config.BotConfig.RedisConfig.RedisPass,
	})
}

func wrapKey(key string) string {
	return config.BotConfig.RedisConfig.KeyPrefix + key
}

func wrapKeyWithChat(key string, chatID int64) string {
	cid := strconv.FormatInt(chatID, 10)
	return wrapKey(key + ":c" + cid)
}

func wrapKeyWithUser(key string, userID int64) string {
	uid := strconv.FormatInt(userID, 10)
	return wrapKey(key + ":u" + uid)
}

func wrapKeyWithChatMember(key string, chatID int64, userID int64) string {
	cid := strconv.FormatInt(chatID, 10)
	uid := strconv.FormatInt(userID, 10)
	return wrapKey(key + ":c" + cid + ":u" + uid)
}

func wrapKeyWithChatMsg(key string, chatID int64, msgID int) string {
	cid := strconv.FormatInt(chatID, 10)
	mid := strconv.Itoa(msgID)
	return wrapKey(key + ":c" + cid + ":u" + mid)
}

func loadSpecialList(key string) []string {
	list, err := rc.SMembers(context.TODO(), wrapKey(key)).Result()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			log.Error("load special list failed", zap.String("key", key), zap.Error(err))
		}
		list = make([]string, 0)
	}
	return list
}

// LoadWhiteList load white list.
func LoadWhiteList() {
	chats := util.StringsToInts(loadSpecialList("white_list"))
	config.BotConfig.WhiteListConfig.Chats = append(config.BotConfig.WhiteListConfig.Chats, chats...)
	log.Info("White List has load.", zap.Int("length", len(config.BotConfig.WhiteListConfig.Chats)))
}

// LoadBlockList load black list.
func LoadBlockList() {
	chats := util.StringsToInts(loadSpecialList("black_list"))
	config.BotConfig.BlockListConfig.Chats = append(config.BotConfig.BlockListConfig.Chats, chats...)
	log.Info("Block List has load.", zap.Int("length", len(config.BotConfig.BlockListConfig.Chats)))
}

// IsNoStickerMode check group in NoSticker mode.
func IsNoStickerMode(chatID int64) bool {
	ok, err := GetBool(wrapKeyWithChat("no_sticker", chatID))
	if err != nil {
		log.Error("get NoStickerMode failed", zap.Int64("chatID", chatID), zap.Error(err))
		return false
	}
	return ok
}

// ToggleNoStickerMode toggle NoSticker mode.
func ToggleNoStickerMode(chatID int64) bool {
	err := ToggleBool(wrapKeyWithChat("no_sticker", chatID))
	if err != nil {
		log.Error("get NoStickerMode failed", zap.Int64("chatID", chatID), zap.Error(err))
	}
	return err == nil
}

// Shutdown bot.
func Shutdown(chatID int64) {
	err := WriteBool(wrapKeyWithChat("shutdown", chatID), true, 0)
	if err != nil {
		log.Error("Shutdown failed", zap.Int64("chatID", chatID), zap.Error(err))
	}
}

// Boot boot bot.
func Boot(chatID int64) {
	err := WriteBool(wrapKeyWithChat("shutdown", chatID), false, 0)
	if err != nil {
		log.Error("boot failed", zap.Int64("chatID", chatID), zap.Error(err))
	}
}

// IsShutdown check bot is shutdown.
func IsShutdown(chatID int64) bool {
	ok, err := GetBool(wrapKeyWithChat("shutdown", chatID))
	if err != nil {
		log.Error("get Shutdown failed", zap.Int64("chatID", chatID), zap.Error(err))
		return false
	}
	return ok
}

// IsFakeBanInCD check fake ban is in cd.
func IsFakeBanInCD(chatID int64, userID int64) bool {
	ok, err := GetBool(wrapKeyWithChatMember("banner", chatID, userID))
	if err != nil {
		log.Error("get IsFakeBanInCD failed", zap.Int64("chatID", chatID), zap.Int64("userID", userID), zap.Error(err))
		return true
	}
	return ok
}

// IsBanned check someone is banned.
func IsBanned(chatID int64, userID int64) bool {
	ok, err := GetBool(wrapKeyWithChatMember("banned", chatID, userID))
	if err != nil {
		log.Error("get IsBanned failed", zap.Int64("chatID", chatID), zap.Int64("userID", userID), zap.Error(err))
		return false
	}
	return ok
}

// GetBannedDuration get someone banned duration.
func GetBannedDuration(chatID int64, userID int64) time.Duration {
	sec, err := GetTTL(wrapKeyWithChatMember("banned", chatID, userID))
	if err != nil {
		log.Error("GetBannedDuration failed", zap.Int64("chatID", chatID), zap.Int64("userID", userID), zap.Error(err))
	}
	return sec
}

// GetBannerDuration get fake ban cd.
func GetBannerDuration(chatID int64, userID int64) time.Duration {
	sec, err := GetTTL(wrapKeyWithChatMember("banner", chatID, userID))
	if err != nil {
		log.Error("GetBannerDuration failed", zap.Int64("chatID", chatID), zap.Int64("userID", userID), zap.Error(err))
	}
	return sec
}

// ResetBannedDuration reset banned duration.
func ResetBannedDuration(chatID int64, bannedID int64, d time.Duration) bool {
	// TODO: replace ctx with real ctx
	ok, err := rc.Expire(context.TODO(), wrapKeyWithChatMember("banned", chatID, bannedID), d).Result()
	if err != nil {
		log.Error("ResetBannedDuration failed", zap.Int64("chatID", chatID), zap.Int64("userID", bannedID), zap.Error(err))
		return false
	}
	return ok
}

// AddBanDuration add ban duration.
func AddBanDuration(chatID int64, bannerID, bannedID int64, ad time.Duration) bool {
	d := GetBannedDuration(chatID, bannedID)
	if d <= 0 || !ResetBannedDuration(chatID, bannedID, ad+d) {
		return false
	}
	// SYSTEM has SUPER SUPER POWER, so no need to CD
	if bannerID != 0 {
		MakeBannerCD(chatID, bannerID, util.GetBanCD(ad))
	}
	return true
}

// Ban ban someone.
func Ban(chatID int64, bannerID, bannedID int64, d time.Duration) bool {
	err := WriteBool(wrapKeyWithChatMember("banned", chatID, bannedID), true, d)
	if err != nil {
		log.Error("Ban failed", zap.Int64("chatID", chatID), zap.Int64("userID", bannedID), zap.Error(err))
		return false
	}
	// SYSTEM has SUPER SUPER POWER, so no need to CD
	if bannerID != 0 {
		MakeBannerCD(chatID, bannerID, util.GetBanCD(d))
	}
	return true
}

// MakeBannerCD make banner in cd.
func MakeBannerCD(chatID int64, bannerID int64, d time.Duration) bool {
	// SYSTEM has SUPER SUPER POWER, so no need to CD
	if bannerID == 0 {
		return true
	}
	err := WriteBool(wrapKeyWithChatMember("banner", chatID, bannerID), true, d)
	if err != nil {
		log.Error("Ban set CD failed", zap.Int64("chatID", chatID), zap.Int64("userID", bannerID), zap.Error(err))
		return false
	}
	return true
}

// StoreHitokoto store hitokoto.
func StoreHitokoto(hitokoto string) {
	err := rc.SAdd(context.TODO(), wrapKey("hitokoto"), hitokoto).Err()
	if err != nil {
		log.Error("save hitokoto to redis failed", zap.Error(err))
	}
}

// GetHitokoto get hitokoto.
func GetHitokoto(from bool) string {
	res, err := rc.SRandMember(context.TODO(), wrapKey("hitokoto")).Result()
	if err != nil {
		log.Error("get hitokoto from redis failed", zap.Error(err))
		return config.BotConfig.MessageConfig.HitokotoNotFound
	}
	if !from {
		res = res[:strings.LastIndex(res, " by ")+1]
	}
	return res
}

// SetByeWorldDuration save bye world duration to redis.
func SetByeWorldDuration(chatID int64, userID int64, duration time.Duration) error {
	err := rc.Set(context.TODO(), wrapKeyWithChatMember("bye_world", chatID, userID), duration.String(), 7*24*time.Hour).Err()
	if err != nil {
		log.Error("set bye world duration to redis failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return err
	}
	return nil
}

// DeleteByeWorldDuration delete bye world duration from redis.
func DeleteByeWorldDuration(chatID int64, userID int64) error {
	err := rc.Del(context.TODO(), wrapKeyWithChatMember("bye_world", chatID, userID)).Err()
	if err != nil {
		log.Error("delete bye world duration from redis failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return err
	}
	return nil
}

// IsByeWorld check user is in bye world mode.
func IsByeWorld(chatID int64, userID int64) (time.Duration, bool, error) {
	d, err := rc.Get(context.TODO(), wrapKeyWithChatMember("bye_world", chatID, userID)).Result()
	if err != nil {
		if !errors.Is(err, redis.Nil) {
			log.Error("get bye world duration from redis failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
			return 0, false, err
		}
		return 0, false, nil
	}
	duration, err := time.ParseDuration(d)
	if err != nil {
		log.Error("parse bye world duration failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return 0, false, err
	}
	return duration, true, nil
}

// KeepByeWorldDuration keep bye world duration.
func KeepByeWorldDuration(chatID int64, userID int64) {
	_, err := rc.Expire(context.TODO(), wrapKeyWithChatMember("bye_world", chatID, userID), 7*24*time.Hour).Result()
	if err != nil {
		log.Error("keep bye world duration failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return
	}
}

// McRaiseSoul raise a soul to chips area.
// return true if endgame, and get all souls in the area.
func McRaiseSoul(chatID int64, userID int64) (endgame bool, souls []string, err error) {
	expireTime := time.Duration(config.BotConfig.McConfig.Timout) * time.Second
	maxCount := config.BotConfig.McConfig.Mc2Dead

	rKey := wrapKeyWithChat("mc_souls", chatID)

	count, err := rc.RPush(context.TODO(), rKey, userID).Result()
	if err != nil {
		log.Error("raise soul failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return false, nil, err
	}

	if count >= int64(maxCount) {
		defer func() {
			_, _ = rc.Del(context.TODO(), rKey).Result()
		}()
		souls, err = rc.LRange(context.TODO(), rKey, 0, -1).Result()
		if err != nil {
			log.Error("get souls failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
			return false, nil, err
		}
		return true, souls, nil
	}
	err = rc.Expire(context.TODO(), rKey, expireTime).Err()
	return false, nil, err
}

// McDead add dead user to dead list.
func McDead[E interface{ ~string | ~int | ~int64 }](chatID int64, users []E) error {
	rKey := wrapKeyWithChat("mc_dead", chatID)

	err := rc.RPush(context.TODO(), rKey, util.AnySlice(users)...).Err()
	if err != nil {
		log.Error("mc_dead failed", zap.Int64("chat", chatID), zap.Any("users", users), zap.Error(err))
		return err
	}
	return nil
}

// IsMcDead check if bot is dead.
func IsMcDead(chatID int64) (bool, error) {
	rKey := wrapKeyWithChat("mc_dead", chatID)

	ret, err := rc.Exists(context.TODO(), rKey).Result()
	if err != nil {
		log.Error("check mc_dead failed", zap.Int64("chat", chatID), zap.Error(err))
		return false, err
	}
	return ret > 0, nil
}

// GetMcDead get dead users.
func GetMcDead(chatID int64) ([]string, error) {
	rKey := wrapKeyWithChat("mc_dead", chatID)

	ret, err := rc.LRange(context.TODO(), rKey, 0, -1).Result()
	if err != nil {
		log.Error("get mc_dead failed", zap.Int64("chat", chatID), zap.Error(err))
		return nil, err
	}
	return ret, nil
}

// ClearMcDead clear dead list.
func ClearMcDead(chatID int64) error {
	rKey := wrapKeyWithChat("mc_dead", chatID)

	err := rc.Del(context.TODO(), rKey).Err()
	if err != nil {
		log.Error("clear mc_dead failed", zap.Int64("chat", chatID), zap.Error(err))
		return err
	}
	return nil
}

// IsPrayerInPost check if user is prayed in post.
func IsPrayerInPost(chatID int64, userID int64) (bool, error) {
	prayerKey := wrapKeyWithChatMember("mc_prayer", chatID, userID)

	ret, err := rc.Exists(context.TODO(), prayerKey).Result()
	if err != nil {
		log.Error("check mc_prayer failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return false, err
	}
	return ret > 0, nil
}

// SetPrayer set user to be prayed in post.
func SetPrayer(chatID int64, userID int64) error {
	prayerKey := wrapKeyWithChatMember("mc_prayer", chatID, userID)

	err := rc.Set(context.TODO(), prayerKey, config.BotConfig.McConfig.Odds, 0).Err()
	if err != nil {
		log.Error("set mc_prayer failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return err
	}
	return nil
}

// ClearPrayer clear user to be prayed in post.
func ClearPrayer(chatID int64, userID int64) error {
	prayerKey := wrapKeyWithChatMember("mc_prayer", chatID, userID)

	err := rc.Del(context.TODO(), prayerKey).Err()
	if err != nil {
		log.Error("clear mc_prayer failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return err
	}
	return nil
}

// SetIWantConfig set iwant config.
func SetIWantConfig(userID int64, m map[string]string) error {
	key := wrapKeyWithUser("iwant_config", userID)

	err := rc.HSet(context.TODO(), key, m).Err()
	if err != nil {
		log.Error("set iwant config to redis failed", zap.Int64("user", userID), zap.Error(err))
		return err
	}
	return nil
}

// GetIWantConfig get iwant config.
func GetIWantConfig(userID int64, fields ...string) (map[string]string, error) {
	key := wrapKeyWithUser("iwant_config", userID)

	if len(fields) == 0 {
		return rc.HGetAll(context.TODO(), key).Result()
	}

	ret := make(map[string]string)
	for _, k := range fields {
		ret[k] = rc.HGet(context.TODO(), key, k).Val()
	}
	return ret, nil
}

// ClearIWantConfig clear iwant config.
func ClearIWantConfig(userID int64) error {
	key := wrapKeyWithUser("iwant_config", userID)

	err := rc.Del(context.TODO(), key).Err()
	if err != nil {
		log.Error("clear iwant config to redis failed", zap.Int64("user", userID), zap.Error(err))
		return err
	}
	return nil
}

// FileCache file cache in redis.
type FileCache struct {
	FileId   string `redis:"file_id"`
	Filename string `redis:"filename"`
}

// SetFileCache set file cache to redis.
func SetFileCache(keys []string, file *FileCache, expire time.Duration) error {
	keys = append([]string{"file_cache"}, keys...)
	key := wrapKey(strings.Join(keys, ":"))

	err := rc.HSet(context.TODO(), key, file).Err()
	if err != nil {
		log.Error("set file cache to redis failed", zap.String("key", key), zap.Any("file", file), zap.Error(err))
		return err
	}
	err = rc.Expire(context.TODO(), key, expire).Err()
	if err != nil {
		log.Error("set file cache expire to redis failed", zap.String("key", key), zap.Error(err))
	}
	return nil
}

// GetFileCache get file cache from redis.
func GetFileCache(keys []string, expire ...time.Duration) (*FileCache, error) {
	keys = append([]string{"file_cache"}, keys...)
	key := wrapKey(strings.Join(keys, ":"))

	file := new(FileCache)
	ret := rc.HGetAll(context.TODO(), key)
	if err := ret.Err(); err != nil && errors.Is(err, redis.Nil) {
		log.Debug("file cache not found in redis", zap.String("key", key), zap.Error(err))
		return nil, nil
	}
	err := ret.Scan(file)
	if err != nil {
		log.Error("get file cache from redis failed", zap.String("key", key), zap.Error(err))
		return nil, err
	}

	if len(expire) > 0 {
		err = rc.Expire(context.TODO(), key, expire[0]).Err()
		if err != nil {
			log.Error("set file cache expire to redis failed", zap.String("key", key), zap.Error(err))
		}
	}
	return file, nil
}
