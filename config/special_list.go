package config

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/viper"
	"go.uber.org/zap"
)

type specialListConfig struct {
	Name    string
	Enabled bool
	Chats   []int64
}

func (c *specialListConfig) readConfig() {
	c.Enabled = viper.GetBool(c.Name + ".enabled")
	c.Chats = parseInt64Slice(c.Name+".chats", viper.Get(c.Name+".chats"))
}

func parseInt64Slice(key string, raw any) []int64 {
	res := make([]int64, 0)
	if raw == nil {
		return res
	}
	switch v := raw.(type) {
	case []int64:
		return append(res, v...)
	case []int:
		for _, item := range v {
			res = append(res, int64(item))
		}
	case []string:
		for _, item := range v {
			if n, ok := parseInt64Entry(key, item); ok {
				res = append(res, n)
			}
		}
	case string:
		for _, item := range strings.FieldsFunc(v, func(r rune) bool {
			return r == ',' || r == ' ' || r == '\t' || r == '\n'
		}) {
			if n, ok := parseInt64Entry(key, item); ok {
				res = append(res, n)
			}
		}
	case []any:
		for _, item := range v {
			switch x := item.(type) {
			case int64:
				res = append(res, x)
			case int:
				res = append(res, int64(x))
			case int32:
				res = append(res, int64(x))
			case uint64:
				if x <= math.MaxInt64 {
					res = append(res, int64(x))
				} else {
					zap.L().Warn("int64 overflow in config list", zap.String("key", key), zap.Uint64("value", x))
				}
			case uint:
				if uint64(x) <= math.MaxInt64 {
					res = append(res, int64(x))
				} else {
					zap.L().Warn("int64 overflow in config list", zap.String("key", key), zap.Uint("value", x))
				}
			case string:
				if n, ok := parseInt64Entry(key, x); ok {
					res = append(res, n)
				}
			default:
				zap.L().Warn("invalid int64 entry in config list", zap.String("key", key), zap.Any("value", item))
			}
		}
	default:
		zap.L().Warn("invalid int64 slice config", zap.String("key", key), zap.Any("value", raw))
	}
	return res
}

func parseInt64Entry(key, raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		zap.L().Warn("invalid int64 entry in config list", zap.String("key", key), zap.String("value", raw), zap.Error(err))
		return 0, false
	}
	return n, true
}

func (c *specialListConfig) checkConfig() {

}

func (c *specialListConfig) SetName(name string) {
	c.Name = name
}

func (c *specialListConfig) Check(chatID int64) bool {
	return slices.Contains(c.Chats, chatID)
}
