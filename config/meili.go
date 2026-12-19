package config

import "github.com/spf13/viper"

type meiliConfig struct {
	HostAddr string
	ApiKey   string
}

func (c *meiliConfig) readConfig() {
	c.HostAddr = viper.GetString("meili.address")
	c.ApiKey = viper.GetString("meili.api_key")
}

func (c *meiliConfig) checkConfig() {
}
