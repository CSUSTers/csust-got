package orm

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"csust-got/config"
	"csust-got/log"
	"csust-got/util"

	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

const (
	redisDialTimeout  = 5 * time.Second
	redisReadTimeout  = 5 * time.Second
	redisWriteTimeout = 5 * time.Second
	redisPoolTimeout  = 6 * time.Second
)

var (
	rc      *redis.Client
	closeMu sync.Mutex

	addBanDurationScript = redis.NewScript(`
local pttl = redis.call('PTTL', KEYS[1])
if pttl <= 0 then
	return 0
end
local newTTL = pttl + tonumber(ARGV[1])
if newTTL <= 0 then
	return 0
end
return redis.call('PEXPIRE', KEYS[1], newTTL)
`)

	fakeBanScript = redis.NewScript(`
if redis.call('EXISTS', KEYS[1]) == 1 then
	return 0
end
local pttl = redis.call('PTTL', KEYS[2])
if pttl > 0 then
	redis.call('PEXPIRE', KEYS[2], pttl + tonumber(ARGV[2]))
	redis.call('SET', KEYS[1], '1', 'PX', ARGV[4])
	return 2
end
redis.call('SET', KEYS[2], '1', 'PX', ARGV[1])
redis.call('SET', KEYS[1], '1', 'PX', ARGV[3])
return 1
`)

	mcRaiseSoulScript = redis.NewScript(`
local count = redis.call('RPUSH', KEYS[1], ARGV[1])
local maxCount = tonumber(ARGV[2])
if count >= maxCount then
	local souls = redis.call('LRANGE', KEYS[1], 0, -1)
	redis.call('DEL', KEYS[1])
	return {1, souls}
end
local ttl = tonumber(ARGV[3])
if ttl > 0 then
	redis.call('EXPIRE', KEYS[1], ttl)
end
return {0, {}}
`)

	popMcDeadSoulsScript = redis.NewScript(`
local res = redis.call('LRANGE', KEYS[1], 0, -1)
if #res > 0 then
	redis.call('DEL', KEYS[1])
end
return res
`)
)

// InitRedis initializes the global Redis client.
func InitRedis() {
	closeMu.Lock()
	defer closeMu.Unlock()
	rc = NewClient()
}

// Close closes the global Redis client and any shared auxiliary Redis clients.
func Close() error {
	closeMu.Lock()
	client := rc
	rc = nil
	closeMu.Unlock()

	var errs []error
	if err := closeSharedMessageReaderClient(); err != nil {
		errs = append(errs, err)
	}
	if client != nil {
		if err := client.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// IsRedisReady reports whether the global Redis client has been initialized.
func IsRedisReady() bool {
	return rc != nil
}

// NewClient creates a Redis client with configured connection and timeouts.
func NewClient() *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr:         config.BotConfig.RedisConfig.RedisAddr,
		Password:     config.BotConfig.RedisConfig.RedisPass,
		DialTimeout:  redisDialTimeout,
		ReadTimeout:  redisReadTimeout,
		WriteTimeout: redisWriteTimeout,
		PoolTimeout:  redisPoolTimeout,
	})
}

// ChatMiddlewareFlags holds chat/member middleware flags fetched in a single pipeline.
type ChatMiddlewareFlags struct {
	Banned           bool
	Shutdown         bool
	NoSticker        bool
	ByeWorld         bool
	ByeWorldDuration time.Duration
	McDead           bool
}

// GetChatMiddlewareFlags fetches chat and optional member middleware flags in one Redis pipeline.
func GetChatMiddlewareFlags(ctx context.Context, chatID, userID int64) (ChatMiddlewareFlags, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var flags ChatMiddlewareFlags
	if rc == nil {
		return flags, nil
	}

	pipe := rc.Pipeline()
	shutdownCmd := pipe.Get(ctx, wrapKeyWithChat("shutdown", chatID))
	noStickerCmd := pipe.Get(ctx, wrapKeyWithChat("no_sticker", chatID))
	mcDeadCmd := pipe.Exists(ctx, wrapKeyWithChat("mc_dead", chatID))
	var bannedCmd, byeWorldCmd *redis.StringCmd
	if userID != 0 {
		bannedCmd = pipe.Get(ctx, wrapKeyWithChatMember("banned", chatID, userID))
		byeWorldCmd = pipe.Get(ctx, wrapKeyWithChatMember("bye_world", chatID, userID))
	}
	_, _ = pipe.Exec(ctx)

	var errs []error
	parseBoolCmd := func(cmd *redis.StringCmd) bool {
		val, err := cmd.Int()
		if err != nil {
			if !errors.Is(err, redis.Nil) {
				errs = append(errs, err)
			}
			return false
		}
		return val > 0
	}

	flags.Shutdown = parseBoolCmd(shutdownCmd)
	flags.NoSticker = parseBoolCmd(noStickerCmd)
	if exists, err := mcDeadCmd.Result(); err != nil {
		errs = append(errs, err)
	} else {
		flags.McDead = exists > 0
	}
	if bannedCmd != nil {
		flags.Banned = parseBoolCmd(bannedCmd)
	}
	if byeWorldCmd != nil {
		raw, err := byeWorldCmd.Result()
		if err != nil {
			if !errors.Is(err, redis.Nil) {
				errs = append(errs, err)
			}
		} else {
			dur, parseErr := time.ParseDuration(raw)
			if parseErr != nil {
				errs = append(errs, parseErr)
			} else {
				flags.ByeWorld = true
				flags.ByeWorldDuration = dur
			}
		}
	}

	return flags, errors.Join(errs...)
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

// AddBanDuration atomically extends an existing ban's TTL.
func AddBanDuration(chatID int64, bannerID, bannedID int64, ad time.Duration) bool {
	if ad <= 0 {
		return false
	}
	key := wrapKeyWithChatMember("banned", chatID, bannedID)
	extended, err := addBanDurationScript.Run(context.Background(), rc, []string{key}, ad.Milliseconds()).Int64()
	if err != nil {
		log.Error("AddBanDuration failed", zap.Int64("chatID", chatID), zap.Int64("userID", bannedID), zap.Error(err))
		return false
	}
	if extended == 0 {
		return false
	}
	if bannerID != 0 {
		MakeBannerCD(chatID, bannerID, util.GetBanCD(ad))
	}
	return true
}

// FakeBanResult is the outcome of an atomic fake-ban attempt.
type FakeBanResult int

const (
	// FakeBanCooldown reports that the banner is still in cooldown.
	FakeBanCooldown FakeBanResult = iota
	// FakeBanCreated reports that a new ban was created.
	FakeBanCreated
	// FakeBanExtended reports that an existing ban was extended.
	FakeBanExtended
	// FakeBanFailed reports that Redis rejected the operation.
	FakeBanFailed
)

// FakeBan atomically claims the banner's cooldown and creates or extends a ban.
func FakeBan(chatID int64, bannerID, bannedID int64, d, ad time.Duration) FakeBanResult {
	bannerKey := wrapKeyWithChatMember("banner", chatID, bannerID)
	bannedKey := wrapKeyWithChatMember("banned", chatID, bannedID)
	result, err := fakeBanScript.Run(context.Background(), rc, []string{bannerKey, bannedKey},
		d.Milliseconds(), ad.Milliseconds(), util.GetBanCD(d).Milliseconds(), util.GetBanCD(ad).Milliseconds()).Int64()
	if err != nil {
		log.Error("FakeBan failed", zap.Int64("chatID", chatID), zap.Int64("userID", bannedID), zap.Error(err))
		return FakeBanFailed
	}
	return FakeBanResult(result)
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

// McRaiseSoul atomically raises a soul to chips area.
// Returns true if endgame along with all collected souls.
func McRaiseSoul(chatID int64, userID int64) (endgame bool, souls []string, err error) {
	expireSec := int64(config.BotConfig.McConfig.Timout)
	maxCount := config.BotConfig.McConfig.Mc2Dead
	rKey := wrapKeyWithChat("mc_souls", chatID)

	res, err := mcRaiseSoulScript.Run(context.Background(), rc, []string{rKey}, userID, maxCount, expireSec).Result()
	if err != nil {
		log.Error("raise soul failed", zap.Int64("chat", chatID), zap.Int64("user", userID), zap.Error(err))
		return false, nil, err
	}
	arr, ok := res.([]any)
	if !ok || len(arr) != 2 {
		return false, nil, ErrWrongType
	}
	flag, ok := arr[0].(int64)
	if !ok {
		return false, nil, ErrWrongType
	}
	if flag == 0 {
		return false, nil, nil
	}
	rawSouls, ok := arr[1].([]any)
	if !ok {
		return false, nil, ErrWrongType
	}
	souls = make([]string, 0, len(rawSouls))
	for _, s := range rawSouls {
		if str, ok := s.(string); ok {
			souls = append(souls, str)
		}
	}
	return true, souls, nil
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

	err := rc.Del(context.Background(), rKey).Err()
	if err != nil {
		log.Error("clear mc_dead failed", zap.Int64("chat", chatID), zap.Error(err))
		return err
	}
	return nil
}

// PopMcDeadSouls atomically reads and clears all dead souls for a chat.
func PopMcDeadSouls(chatID int64) ([]string, error) {
	rKey := wrapKeyWithChat("mc_dead", chatID)

	souls, err := popMcDeadSoulsScript.Run(context.Background(), rc, []string{rKey}).StringSlice()
	if err != nil {
		log.Error("pop mc_dead failed", zap.Int64("chat", chatID), zap.Error(err))
		return nil, err
	}
	if len(souls) == 0 {
		return nil, nil
	}
	return souls, nil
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
		return rc.HGetAll(context.Background(), key).Result()
	}

	vals, err := rc.HMGet(context.Background(), key, fields...).Result()
	if err != nil {
		return nil, err
	}
	ret := make(map[string]string, len(fields))
	for i, k := range fields {
		if s, ok := vals[i].(string); ok {
			ret[k] = s
		} else {
			ret[k] = ""
		}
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

	ret := rc.HGetAll(context.Background(), key)
	if err := ret.Err(); err != nil {
		if errors.Is(err, redis.Nil) {
			log.Debug("file cache not found in redis", zap.String("key", key))
			return nil, nil
		}
		log.Error("get file cache from redis failed", zap.String("key", key), zap.Error(err))
		return nil, err
	}
	if len(ret.Val()) == 0 {
		log.Debug("file cache not found in redis", zap.String("key", key))
		return nil, nil
	}
	file := new(FileCache)
	if err := ret.Scan(file); err != nil {
		log.Error("scan file cache from redis failed", zap.String("key", key), zap.Error(err))
		return nil, err
	}

	if len(expire) > 0 && expire[0] > 0 {
		if err := rc.Expire(context.Background(), key, expire[0]).Err(); err != nil {
			log.Error("set file cache expire to redis failed", zap.String("key", key), zap.Error(err))
		}
	}
	return file, nil
}
