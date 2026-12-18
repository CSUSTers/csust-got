package config

import (
	"errors"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	agentV3DefaultSearXNGTimeout        = "10s"
	agentV3DefaultSearXNGMaxBody        = int64(1024 * 1024)
	agentV3DefaultSearXNGMaxResults     = 10
	agentV3DefaultSearXNGMaxResultChars = 2000
	agentV3DefaultSearXNGLanguage       = "zh-CN"
	agentV3DefaultSearXNGFormat         = "text"
	agentV3DefaultSearXNGUserAgent      = "csust-got-agent-v3"
)

var (
	errInvalidAgentV3SearXNGBaseURL                = errors.New("invalid agent_v3.skills.searxng.base_url")
	errInvalidAgentV3SearXNGCredentialsEnvironment = errors.New("invalid agent_v3.skills.searxng credentials environment")
	errInvalidAgentV3SearXNGTimeout                = errors.New("invalid agent_v3.skills.searxng.timeout")
	errInvalidAgentV3SearXNGMaxResponseBytes       = errors.New("invalid agent_v3.skills.searxng.max_response_bytes")
	errInvalidAgentV3SearXNGMaxResults             = errors.New("invalid agent_v3.skills.searxng.max_results")
	errInvalidAgentV3SearXNGMaxResultChars         = errors.New("invalid agent_v3.skills.searxng.max_result_chars")
	errInvalidAgentV3SearXNGDefaultLanguage        = errors.New("invalid agent_v3.skills.searxng.default_language")
	errInvalidAgentV3SearXNGDefaultSafeSearch      = errors.New("invalid agent_v3.skills.searxng.default_safesearch")
	errInvalidAgentV3SearXNGDefaultResponseFormat  = errors.New("invalid agent_v3.skills.searxng.default_response_format")
	errInvalidAgentV3SearXNGUserAgent              = errors.New("invalid agent_v3.skills.searxng.user_agent")
)

// AgentV3SearXNGConfig configures the built-in agent-v3 SearXNG skill.
type AgentV3SearXNGConfig struct {
	Enable                bool   `mapstructure:"enable"`
	BaseURL               string `mapstructure:"base_url"`
	UsernameEnv           string `mapstructure:"username_env"`
	PasswordEnv           string `mapstructure:"password_env"`
	Timeout               string `mapstructure:"timeout"`
	MaxResponseBytes      int64  `mapstructure:"max_response_bytes"`
	MaxResults            int    `mapstructure:"max_results"`
	MaxResultChars        int    `mapstructure:"max_result_chars"`
	DefaultLanguage       string `mapstructure:"default_language"`
	DefaultSafeSearch     int    `mapstructure:"default_safesearch"`
	DefaultResponseFormat string `mapstructure:"default_response_format"`
	UserAgent             string `mapstructure:"user_agent"`
}

// ValidateSearXNG validates the enabled SearXNG skill configuration.
func (c *AgentV3Config) ValidateSearXNG() error {
	if c == nil || !c.Skills.SearXNG.Enable {
		return nil
	}

	searxng := c.Skills.SearXNG
	parsedBaseURL, err := url.Parse(searxng.BaseURL)
	if err != nil || !parsedBaseURL.IsAbs() || parsedBaseURL.Opaque != "" || parsedBaseURL.Host == "" {
		return errInvalidAgentV3SearXNGBaseURL
	}
	if scheme := strings.ToLower(parsedBaseURL.Scheme); scheme != "http" && scheme != "https" {
		return errInvalidAgentV3SearXNGBaseURL
	}
	if parsedBaseURL.User != nil || parsedBaseURL.RawQuery != "" || parsedBaseURL.ForceQuery || parsedBaseURL.Fragment != "" {
		return errInvalidAgentV3SearXNGBaseURL
	}

	hasUsername := searxng.UsernameEnv != ""
	hasPassword := searxng.PasswordEnv != ""
	if hasUsername != hasPassword || (hasUsername && (!agentV3EnvironmentName.MatchString(searxng.UsernameEnv) || !agentV3EnvironmentName.MatchString(searxng.PasswordEnv))) {
		return errInvalidAgentV3SearXNGCredentialsEnvironment
	}

	timeout, err := time.ParseDuration(searxng.Timeout)
	if err != nil || timeout < time.Millisecond || timeout > 30*time.Second {
		return errInvalidAgentV3SearXNGTimeout
	}
	if searxng.MaxResponseBytes < 1 || searxng.MaxResponseBytes > 5*1024*1024 {
		return errInvalidAgentV3SearXNGMaxResponseBytes
	}
	if searxng.MaxResults < 1 || searxng.MaxResults > 20 {
		return errInvalidAgentV3SearXNGMaxResults
	}
	if searxng.MaxResultChars < 1 || searxng.MaxResultChars > 16384 || int64(searxng.MaxResultChars) > searxng.MaxResponseBytes {
		return errInvalidAgentV3SearXNGMaxResultChars
	}
	if utf8.RuneCountInString(searxng.DefaultLanguage) < 1 || utf8.RuneCountInString(searxng.DefaultLanguage) > 64 || containsControlCharacter(searxng.DefaultLanguage) {
		return errInvalidAgentV3SearXNGDefaultLanguage
	}
	if searxng.DefaultSafeSearch < 0 || searxng.DefaultSafeSearch > 2 {
		return errInvalidAgentV3SearXNGDefaultSafeSearch
	}
	if searxng.DefaultResponseFormat != "text" && searxng.DefaultResponseFormat != "json" {
		return errInvalidAgentV3SearXNGDefaultResponseFormat
	}
	if len(searxng.UserAgent) < 1 || len(searxng.UserAgent) > 512 || containsControlCharacter(searxng.UserAgent) {
		return errInvalidAgentV3SearXNGUserAgent
	}

	return nil
}

// SearXNGTimeout returns the parsed SearXNG request timeout.
func (c *AgentV3Config) SearXNGTimeout() time.Duration {
	if c == nil {
		return 10 * time.Second
	}
	return parseFlexibleDuration(c.Skills.SearXNG.Timeout, 10*time.Second)
}

func containsControlCharacter(value string) bool {
	for _, r := range value {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}
