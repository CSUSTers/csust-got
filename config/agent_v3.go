package config

import (
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
	"go.uber.org/zap"
)

const (
	agentV3MemoryWritePolicyExplicitQuota = "explicit_quota"
	agentV3DefaultMemoryMaxEntriesPerUser = 20
	defaultAgentV3BusyMessage             = "当前任务太多，稍后再试。"
	agentV3DefaultScope                   = "group"
	agentV3DefaultMemoryWritePolicy       = "explicit_or_admin"
	agentV3DefaultSkillsMode              = "system_prompt"
	agentV3DefaultObservabilityJSONL      = "logs/agentv3-traces.jsonl"
	agentV3DefaultTraceMaxSizeMB          = 50
	agentV3DefaultTraceMaxBackups         = 5
	agentV3DefaultTraceQueue              = 256
	agentV3DefaultShutdownGrace           = 60 * time.Second
	agentV3DefaultCaptureContent          = "preview"
	agentV3DefaultContextCacheRedisTTL    = "30d"
	agentV3DefaultTokenUsageRetentionDays = 90
)

var agentV3FixedTools = []string{"read", "grep", "write", "edit", "bash"}

// AgentV3Config defines global agent-v3 defaults and runtime settings.
type AgentV3Config struct {
	Enable        bool                       `mapstructure:"enable"`
	Model         *Model                     `mapstructure:"model"`
	SoulPath      string                     `mapstructure:"soul_path"`
	Cron          AgentV3CronConfig          `mapstructure:"cron"`
	ContextCache  AgentV3ContextCacheConfig  `mapstructure:"context_cache"`
	Session       AgentV3SessionConfig       `mapstructure:"session"`
	Memory        AgentV3MemoryConfig        `mapstructure:"memory"`
	Runtime       AgentV3RuntimeConfig       `mapstructure:"runtime"`
	Tools         AgentV3ToolsConfig         `mapstructure:"tools"`
	Skills        AgentV3SkillsConfig        `mapstructure:"skills"`
	Observability AgentV3ObservabilityConfig `mapstructure:"observability"`
	ShutdownGrace string                     `mapstructure:"shutdown_grace"`
	Concurrency   AgentV3ConcurrencyConfig   `mapstructure:"concurrency"`

	TokenUsageRetentionDays int `mapstructure:"token_usage_retention_days"`
}

// AgentV3ConcurrencyConfig bounds concurrent agent runs and model calls process-wide; 0 means unlimited.
type AgentV3ConcurrencyConfig struct {
	MaxRuns       int    `mapstructure:"max_runs"`
	MaxModelCalls int    `mapstructure:"max_model_calls"`
	BusyMessage   string `mapstructure:"busy_message"`
}

// GetBusyMessage returns the reply sent when the run limit is reached.
func (c AgentV3ConcurrencyConfig) GetBusyMessage() string {
	if msg := strings.TrimSpace(c.BusyMessage); msg != "" {
		return msg
	}
	return defaultAgentV3BusyMessage
}

// AgentV3ContextCacheConfig controls agent-v3 prompt cache and history windows.
type AgentV3ContextCacheConfig struct {
	Enable               bool   `mapstructure:"enable"`
	RawTurns             int    `mapstructure:"raw_turns"`
	SummaryTurns         int    `mapstructure:"summary_turns"`
	MaxSummaryTokens     int    `mapstructure:"max_summary_tokens"`
	MaxRawTokens         int    `mapstructure:"max_raw_tokens"`
	PromptCacheRetention string `mapstructure:"prompt_cache_retention"`
	RedisTTL             string `mapstructure:"redis_ttl"`
}

// AgentV3MemoryConfig controls chat-scoped agent-v3 memory.
type AgentV3MemoryConfig struct {
	Enable            bool   `mapstructure:"enable"`
	Scope             string `mapstructure:"scope"`
	AllowGlobal       bool   `mapstructure:"allow_global"`
	SnapshotMaxTokens int    `mapstructure:"snapshot_max_tokens"`
	WritePolicy       string `mapstructure:"write_policy"`
	MaxEntriesPerUser int    `mapstructure:"max_entries_per_user"`
}

// QuotaWrites reports whether non-admin users may write memory within a per-user quota.
func (c AgentV3MemoryConfig) QuotaWrites() bool {
	return c.WritePolicy == agentV3MemoryWritePolicyExplicitQuota
}

// EffectiveMaxEntriesPerUser returns the per-user quota, defaulting to 20.
func (c AgentV3MemoryConfig) EffectiveMaxEntriesPerUser() int {
	if c.MaxEntriesPerUser <= 0 {
		return agentV3DefaultMemoryMaxEntriesPerUser
	}
	return c.MaxEntriesPerUser
}

// AgentV3ToolsConfig constrains agent-v3 visible tools.
type AgentV3ToolsConfig struct {
	ExposeOnly []string `mapstructure:"expose_only"`
}

// AgentV3SkillsConfig configures agent-v3 system-prompt skill injection.
type AgentV3SkillsConfig struct {
	Mode          string               `mapstructure:"mode"`
	Root          string               `mapstructure:"root"`
	InjectBuiltin *bool                `mapstructure:"inject_builtin"`
	RuntimeGlobal bool                 `mapstructure:"runtime_global"`
	SearXNG       AgentV3SearXNGConfig `mapstructure:"searxng"`
}

// BuiltinInjectionEnabled reports whether built-in agent-v3 skills should be injected.
func (c *AgentV3SkillsConfig) BuiltinInjectionEnabled() bool {
	return c == nil || c.InjectBuiltin == nil || *c.InjectBuiltin
}

// AgentV3ObservabilityConfig controls agent-v3 trace capture.
type AgentV3ObservabilityConfig struct {
	Enable          bool   `mapstructure:"enable"`
	JSONLPath       string `mapstructure:"jsonl_path"`
	CaptureContent  string `mapstructure:"capture_content"`
	PreviewChars    int    `mapstructure:"preview_chars"`
	TraceMaxSizeMB  int    `mapstructure:"trace_max_size_mb"`
	TraceMaxBackups int    `mapstructure:"trace_max_backups"`
	TraceQueue      int    `mapstructure:"trace_queue"`
}

func (c *AgentV3Config) readConfig() {
	if errRuntimeEnvConfigState != nil {
		return
	}
	invalidShape := invalidAgentV3SessionShape()
	err := viper.UnmarshalKey("agent_v3", c, viper.DecodeHook(DispatchFor()))
	if err != nil {
		zap.L().Warn("cannot parse agent_v3 config")
	}
	raw := agentSessionEnvironment(viper.Get("agent_v3.session"), reflect.TypeFor[AgentV3SessionConfig](), "agent_v3.session")
	decoded, _ := c.Session.From(reflect.ValueOf(raw))
	c.Session = decoded.(AgentV3SessionConfig)
	c.Session.invalidType = invalidShape
	c.Runtime.Env = make(map[string]string, len(runtimeEnvConfig))
	for name, value := range runtimeEnvConfig {
		c.Runtime.Env[name] = value
	}
}

func (c *AgentV3Config) checkConfig() {
	if c == nil {
		return
	}
	if err := c.Session.Validate(); err != nil {
		zap.L().Panic("invalid agent_v3 session config", zap.Error(err))
	}
	if c.ShutdownGraceDuration() < 0 {
		zap.L().Panic("invalid agent_v3 shutdown_grace", zap.String("shutdown_grace", c.ShutdownGrace))
	}
	if c.Session.Directory == "" {
		c.Session.Directory = agentV3DefaultSessionDirectory
	}
	if c.Session.TTL == "" {
		c.Session.TTL = agentV3DefaultSessionTTL
	}
	c.Session.ContextOverflow.Strategy = c.Session.ContextOverflow.StrategyName()
	c.Session.ContextOverflow.MaxTokens = c.Session.ContextOverflow.TokenLimit()
	if c.ContextCache.RawTurns <= 0 {
		c.ContextCache.RawTurns = 12
	}
	c.Cron = c.Cron.WithDefaults()
	if c.ContextCache.SummaryTurns <= 0 {
		c.ContextCache.SummaryTurns = 80
	}
	if c.ContextCache.MaxSummaryTokens <= 0 {
		c.ContextCache.MaxSummaryTokens = 2000
	}
	if c.ContextCache.MaxRawTokens <= 0 {
		c.ContextCache.MaxRawTokens = 6000
	}
	if c.ContextCache.RedisTTL == "" {
		c.ContextCache.RedisTTL = agentV3DefaultContextCacheRedisTTL
	}
	if c.Memory.Scope == "" {
		c.Memory.Scope = agentV3DefaultScope
	}
	if c.Memory.Scope != agentV3DefaultScope {
		zap.L().Warn("unsupported agent_v3 memory scope, reset to group", zap.String("scope", c.Memory.Scope))
		c.Memory.Scope = agentV3DefaultScope
	}
	if c.Memory.AllowGlobal {
		zap.L().Warn("agent_v3 memory allow_global is not supported in v3 first release, reset to false")
		c.Memory.AllowGlobal = false
	}
	if c.Memory.SnapshotMaxTokens <= 0 {
		c.Memory.SnapshotMaxTokens = 2000
	}
	if c.Memory.WritePolicy == "" {
		c.Memory.WritePolicy = agentV3DefaultMemoryWritePolicy
	}
	if c.Memory.WritePolicy != agentV3DefaultMemoryWritePolicy && c.Memory.WritePolicy != agentV3MemoryWritePolicyExplicitQuota {
		zap.L().Warn("unsupported agent_v3 memory write_policy, reset to explicit_or_admin", zap.String("write_policy", c.Memory.WritePolicy))
		c.Memory.WritePolicy = agentV3DefaultMemoryWritePolicy
	}
	if c.Memory.MaxEntriesPerUser <= 0 {
		c.Memory.MaxEntriesPerUser = agentV3DefaultMemoryMaxEntriesPerUser
	}
	if c.Runtime.Mode == "" {
		c.Runtime.Mode = agentV3DefaultRuntimeMode
	}
	if c.Runtime.Mode != agentV3DefaultRuntimeMode {
		zap.L().Warn("unsupported agent_v3 runtime mode, reset to remote_http", zap.String("mode", c.Runtime.Mode))
		c.Runtime.Mode = agentV3DefaultRuntimeMode
	}
	if c.Runtime.Endpoint == "" {
		c.Runtime.Endpoint = agentV3DefaultRuntimeEndpoint
	}
	switch c.Runtime.RequiredBashSandbox {
	case "", "namespace", "proot":
	default:
		zap.L().Panic("agent_v3.runtime.required_bash_sandbox must be empty, namespace or proot")
	}
	if c.Runtime.NamespaceScope == "" {
		c.Runtime.NamespaceScope = agentV3DefaultScope
	}
	if c.Runtime.NamespaceScope != agentV3DefaultScope {
		zap.L().Warn("unsupported agent_v3 runtime namespace_scope, reset to group", zap.String("namespace_scope", c.Runtime.NamespaceScope))
		c.Runtime.NamespaceScope = agentV3DefaultScope
	}
	if c.Runtime.CommandTimeout == "" {
		c.Runtime.CommandTimeout = agentV3DefaultCommandTimeout
	}
	if c.Runtime.RequestTimeout == "" {
		c.Runtime.RequestTimeout = c.Runtime.CommandTimeout
	}
	if c.Runtime.MaxOutputChars <= 0 {
		c.Runtime.MaxOutputChars = 12000
	}
	if c.Runtime.MaxMediaBytes < 0 {
		zap.L().Warn("invalid agent_v3 runtime max_media_bytes, reset to default", zap.Int64("max_media_bytes", c.Runtime.MaxMediaBytes))
		c.Runtime.MaxMediaBytes = agentV3DefaultRuntimeMaxMediaBytes
	}
	if c.Runtime.MaxMediaBytes == 0 {
		c.Runtime.MaxMediaBytes = agentV3DefaultRuntimeMaxMediaBytes
	}
	if c.Runtime.MaxSendFileBytes < 0 {
		zap.L().Warn("invalid agent_v3 runtime max_send_file_bytes, reset to default", zap.Int64("max_send_file_bytes", c.Runtime.MaxSendFileBytes))
		c.Runtime.MaxSendFileBytes = agentV3DefaultRuntimeMaxSendFileBytes
	}
	if c.Runtime.MaxSendFileBytes == 0 {
		c.Runtime.MaxSendFileBytes = agentV3DefaultRuntimeMaxSendFileBytes
	}
	if c.Runtime.MaxSendFileBytes > agentV3HardMaxRuntimeSendFileBytes {
		zap.L().Warn("agent_v3 runtime max_send_file_bytes exceeds hard limit, clamped",
			zap.Int64("max_send_file_bytes", c.Runtime.MaxSendFileBytes),
			zap.Int64("hard_limit", agentV3HardMaxRuntimeSendFileBytes),
		)
		c.Runtime.MaxSendFileBytes = agentV3HardMaxRuntimeSendFileBytes
	}
	if c.Runtime.MaxSendFilesPerTurn < 0 {
		zap.L().Warn("invalid agent_v3 runtime max_send_files_per_turn, reset to default", zap.Int("max_send_files_per_turn", c.Runtime.MaxSendFilesPerTurn))
		c.Runtime.MaxSendFilesPerTurn = agentV3DefaultRuntimeMaxSendFilesPerTurn
	}
	if c.Runtime.MaxSendFilesPerTurn == 0 {
		c.Runtime.MaxSendFilesPerTurn = agentV3DefaultRuntimeMaxSendFilesPerTurn
	}
	if c.Runtime.MaxSendFilesPerTurn > agentV3HardMaxRuntimeSendFilesPerTurn {
		zap.L().Warn("agent_v3 runtime max_send_files_per_turn exceeds hard limit, clamped",
			zap.Int("max_send_files_per_turn", c.Runtime.MaxSendFilesPerTurn),
			zap.Int("hard_limit", agentV3HardMaxRuntimeSendFilesPerTurn),
		)
		c.Runtime.MaxSendFilesPerTurn = agentV3HardMaxRuntimeSendFilesPerTurn
	}
	if !sameStringSet(c.Tools.ExposeOnly, agentV3FixedTools) {
		if len(c.Tools.ExposeOnly) > 0 {
			zap.L().Warn("agent_v3 tools.expose_only must stay fixed to runtime tools, reset to default",
				zap.Strings("configured", c.Tools.ExposeOnly),
				zap.Strings("expected", agentV3FixedTools),
			)
		}
		c.Tools.ExposeOnly = append([]string(nil), agentV3FixedTools...)
	}
	if c.Skills.Mode == "" {
		c.Skills.Mode = agentV3DefaultSkillsMode
	}
	if c.Skills.Mode != agentV3DefaultSkillsMode {
		zap.L().Warn("unsupported agent_v3 skills mode, reset to system_prompt", zap.String("mode", c.Skills.Mode))
		c.Skills.Mode = agentV3DefaultSkillsMode
	}
	if c.Skills.InjectBuiltin == nil {
		injectBuiltin := true
		c.Skills.InjectBuiltin = &injectBuiltin
	}
	if c.Skills.SearXNG.Timeout == "" {
		c.Skills.SearXNG.Timeout = agentV3DefaultSearXNGTimeout
	}
	if c.Skills.SearXNG.MaxResponseBytes == 0 {
		c.Skills.SearXNG.MaxResponseBytes = agentV3DefaultSearXNGMaxBody
	}
	if c.Skills.SearXNG.MaxResults == 0 {
		c.Skills.SearXNG.MaxResults = agentV3DefaultSearXNGMaxResults
	}
	if c.Skills.SearXNG.MaxResultChars == 0 {
		c.Skills.SearXNG.MaxResultChars = agentV3DefaultSearXNGMaxResultChars
	}
	if c.Skills.SearXNG.DefaultLanguage == "" {
		c.Skills.SearXNG.DefaultLanguage = agentV3DefaultSearXNGLanguage
	}
	if c.Skills.SearXNG.DefaultResponseFormat == "" {
		c.Skills.SearXNG.DefaultResponseFormat = agentV3DefaultSearXNGFormat
	}
	if c.Skills.SearXNG.UserAgent == "" {
		c.Skills.SearXNG.UserAgent = agentV3DefaultSearXNGUserAgent
	}
	if c.Observability.JSONLPath == "" {
		c.Observability.JSONLPath = agentV3DefaultObservabilityJSONL
	}
	if c.Observability.CaptureContent == "" {
		c.Observability.CaptureContent = agentV3DefaultCaptureContent
	}
	if c.Observability.PreviewChars <= 0 {
		c.Observability.PreviewChars = 512
	}
	if c.Observability.TraceMaxSizeMB <= 0 {
		c.Observability.TraceMaxSizeMB = agentV3DefaultTraceMaxSizeMB
	}
	if c.Observability.TraceMaxBackups <= 0 {
		c.Observability.TraceMaxBackups = agentV3DefaultTraceMaxBackups
	}
	if c.Observability.TraceQueue <= 0 {
		c.Observability.TraceQueue = agentV3DefaultTraceQueue
	}
}

// ShutdownGraceDuration returns how long shutdown waits for in-flight agent turns.
func (c *AgentV3Config) ShutdownGraceDuration() time.Duration {
	if c == nil {
		return agentV3DefaultShutdownGrace
	}
	return parseFlexibleDuration(c.ShutdownGrace, agentV3DefaultShutdownGrace)
}

// ContextCacheTTL returns the parsed agent-v3 context cache TTL.
func (c *AgentV3Config) ContextCacheTTL() time.Duration {
	if c == nil {
		return 30 * 24 * time.Hour
	}
	return parseFlexibleDuration(c.ContextCache.RedisTTL, 30*24*time.Hour)
}

// EffectiveTokenUsageRetentionDays returns how many days the daily token counters are kept, defaulting to 90.
func (c *AgentV3Config) EffectiveTokenUsageRetentionDays() int {
	if c == nil || c.TokenUsageRetentionDays <= 0 {
		return agentV3DefaultTokenUsageRetentionDays
	}
	return c.TokenUsageRetentionDays
}

// EffectiveModel returns the agent-v3 model override or the chat fallback.
func (c *AgentV3Config) EffectiveModel(fallback *Model) *Model {
	if c != nil && c.Model != nil {
		return c.Model
	}
	return fallback
}

func parseFlexibleDuration(raw string, fallback time.Duration) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fallback
	}
	if d, err := time.ParseDuration(raw); err == nil {
		return d
	}
	if strings.HasSuffix(raw, "d") {
		n, err := strconv.Atoi(strings.TrimSuffix(raw, "d"))
		if err == nil && n > 0 {
			return time.Duration(n) * 24 * time.Hour
		}
	}
	return fallback
}

func sameStringSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, item := range a {
		seen[item]++
	}
	for _, item := range b {
		seen[item]--
		if seen[item] < 0 {
			return false
		}
	}
	for _, count := range seen {
		if count != 0 {
			return false
		}
	}
	return true
}
