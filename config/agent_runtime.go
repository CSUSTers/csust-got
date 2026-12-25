package config

import (
	"errors"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	agentV3DefaultRuntimeMode                = "remote_http"
	agentV3DefaultRuntimeEndpoint            = "http://agent-runtime:8080"
	agentV3DefaultCommandTimeout             = "120s"
	agentV3DefaultRuntimeMaxMediaBytes       = int64(64 * 1024 * 1024)
	agentV3DefaultRuntimeMaxSendFileBytes    = int64(20 * 1024 * 1024)
	agentV3HardMaxRuntimeSendFileBytes       = int64(50 * 1024 * 1024)
	agentV3DefaultRuntimeMaxSendFilesPerTurn = 3
	agentV3HardMaxRuntimeSendFilesPerTurn    = 10
)

// AgentV3RuntimeQueueAllowance is what a request needs on top of the command timeout: a command can wait 30 seconds for a slot.
const AgentV3RuntimeQueueAllowance = 40 * time.Second

var agentV3EnvironmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var (
	errRuntimeEnvLimit    = errors.New("runtime_env_limit")
	errRuntimeEnvName     = errors.New("runtime_env_name")
	errRuntimeEnvReserved = errors.New("runtime_env_reserved")
	errRuntimeEnvValue    = errors.New("runtime_env_value")
)

// AgentV3RuntimeConfig points agent-v3 tools at the remote runtime service.
type AgentV3RuntimeConfig struct {
	Enable              bool              `mapstructure:"enable"`
	Mode                string            `mapstructure:"mode"`
	Endpoint            string            `mapstructure:"endpoint"`
	AuthTokenEnv        string            `mapstructure:"auth_token_env"`
	RequiredBashSandbox string            `mapstructure:"required_bash_sandbox"`
	Env                 map[string]string `mapstructure:"env"`
	NamespaceScope      string            `mapstructure:"namespace_scope"`
	CommandTimeout      string            `mapstructure:"command_timeout"`
	MaxOutputChars      int               `mapstructure:"max_output_chars"`
	MaxMediaBytes       int64             `mapstructure:"max_media_bytes"`
	MaxSendFileBytes    int64             `mapstructure:"max_send_file_bytes"`
	MaxSendFilesPerTurn int               `mapstructure:"max_send_files_per_turn"`
	RequestTimeout      string            `mapstructure:"request_timeout"`
	FetchEnabled        *bool             `mapstructure:"fetch_enabled"`
}

// ValidateAgentV3RuntimeEnv checks literal runtime environment entries against the runtime's limits.
func ValidateAgentV3RuntimeEnv(env map[string]string) error {
	if len(env) > 64 {
		return errRuntimeEnvLimit
	}

	serializedBytes := 2 // The outer JSON array.
	first := true
	for name, value := range env {
		if len(name) < 1 || len(name) > 128 || !agentV3EnvironmentName.MatchString(name) {
			return errRuntimeEnvName
		}
		upper := strings.ToUpper(name)
		switch upper {
		case "PATH", "HOME", "SHELL", "ENV", "BASH_ENV", "SHELLOPTS", "BASHOPTS", "IFS",
			"CDPATH", "PWD", "OLDPWD", "SHLVL", "PS4", "PROMPT_COMMAND", "GLOBIGNORE",
			"TMPDIR", "TMP", "TEMP", "GLIBC_TUNABLES", "GCONV_PATH", "LOCPATH", "NLSPATH",
			"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY":
			return errRuntimeEnvReserved
		}
		for _, prefix := range [...]string{
			"AGENT_RUNTIME_", "AGENT_FETCH_", "LD_", "DYLD_", "BASH_", "PROOT_", "MALLOC_",
			"GIT_", "PYTHON", "PERL", "RUBY", "NODE_", "JAVA_", "JDK_", "_JAVA_", "SSL_",
			"CURL_", "WGET_",
		} {
			if strings.HasPrefix(upper, prefix) {
				return errRuntimeEnvReserved
			}
		}
		if len(value) > 2048 || !utf8.ValidString(value) || strings.ContainsRune(value, '\x00') {
			return errRuntimeEnvValue
		}
		if !first {
			serializedBytes++ // Comma between pairs.
		}
		first = false
		serializedBytes += 1 + len(name) + 2 + 1 + agentV3RuntimeJSONStringBytes(value) + 1 // ["name","value"]
	}
	if serializedBytes > 8192 {
		return errRuntimeEnvLimit
	}
	return nil
}

// ValidateAgentV3RuntimeEnvLayers checks visible layers before overrides, as the Runtime does.
func ValidateAgentV3RuntimeEnvLayers(layers ...map[string]string) error {
	count, serializedBytes := 0, 2
	for _, layer := range layers {
		if err := ValidateAgentV3RuntimeEnv(layer); err != nil {
			return err
		}
		for name, value := range layer {
			if count != 0 {
				serializedBytes++
			}
			count++
			if count > 64 {
				return errRuntimeEnvLimit
			}
			serializedBytes += 1 + len(name) + 2 + 1 + agentV3RuntimeJSONStringBytes(value) + 1
			if serializedBytes > 8192 {
				return errRuntimeEnvLimit
			}
		}
	}
	return nil
}

func agentV3RuntimeJSONStringBytes(value string) int {
	size := 2 // Surrounding quotes.
	for _, r := range value {
		switch r {
		case '"', '\\', '\b', '\f', '\n', '\r', '\t':
			size += 2
		default:
			if r < 0x20 {
				size += 6 // \u00XX
			} else {
				size += utf8.RuneLen(r)
			}
		}
	}
	return size
}

// RuntimeCommandTimeout returns the agent-v3 runtime command timeout.
func (c *AgentV3Config) RuntimeCommandTimeout() time.Duration {
	if c == nil {
		return 120 * time.Second
	}
	return parseFlexibleDuration(c.Runtime.CommandTimeout, 120*time.Second)
}

// RuntimeRequestTimeout returns the agent-v3 runtime HTTP request timeout.
func (c *AgentV3Config) RuntimeRequestTimeout() time.Duration {
	fallback := c.RuntimeCommandTimeout() + AgentV3RuntimeQueueAllowance
	if c == nil {
		return fallback
	}
	return parseFlexibleDuration(c.Runtime.RequestTimeout, fallback)
}

// RuntimeFetchEnabled reports whether controlled external fetch guidance is enabled.
func (c *AgentV3Config) RuntimeFetchEnabled() bool {
	return c != nil && c.Runtime.FetchEnabled != nil && *c.Runtime.FetchEnabled
}

// RuntimeMaxMediaBytes returns the single-file byte limit for staging Telegram media into Runtime.
func (c *AgentV3Config) RuntimeMaxMediaBytes() int64 {
	if c == nil || c.Runtime.MaxMediaBytes <= 0 {
		return agentV3DefaultRuntimeMaxMediaBytes
	}
	return c.Runtime.MaxMediaBytes
}

// RuntimeMaxSendFileBytes returns the single-file byte limit for sending workspace files to Telegram.
func (c *AgentV3Config) RuntimeMaxSendFileBytes() int64 {
	if c == nil || c.Runtime.MaxSendFileBytes <= 0 {
		return agentV3DefaultRuntimeMaxSendFileBytes
	}
	if c.Runtime.MaxSendFileBytes > agentV3HardMaxRuntimeSendFileBytes {
		return agentV3HardMaxRuntimeSendFileBytes
	}
	return c.Runtime.MaxSendFileBytes
}

// RuntimeMaxSendFilesPerTurn returns how many workspace files can go with one answer.
func (c *AgentV3Config) RuntimeMaxSendFilesPerTurn() int {
	if c == nil || c.Runtime.MaxSendFilesPerTurn <= 0 {
		return agentV3DefaultRuntimeMaxSendFilesPerTurn
	}
	if c.Runtime.MaxSendFilesPerTurn > agentV3HardMaxRuntimeSendFilesPerTurn {
		return agentV3HardMaxRuntimeSendFilesPerTurn
	}
	return c.Runtime.MaxSendFilesPerTurn
}
