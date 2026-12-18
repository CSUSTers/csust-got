package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/spf13/viper"
	"go.uber.org/zap"
)

const (
	// OutputFormatMarkdown is the markdown format type
	OutputFormatMarkdown = "markdown"
	// OutputFormatHTML is the HTML format type
	OutputFormatHTML = "html"

	// AgentTriggerHintMaxChars bounds the per-trigger hint length.
	AgentTriggerHintMaxChars = 500

	defaultAgentMaxSteps     = 12
	defaultAgentFinalReserve = 90 * time.Second
	minToolAgentMaxSteps     = 4
)

var (
	errAgentConfigNil              = errors.New("agent config is nil")
	errAgentContextModeUnsupported = errors.New("unsupported context_mode")
	errAgentTriggerHintTooLong     = errors.New("agents[].trigger[].hint exceeds 500 characters")
	errAgentTriggerRegexInvalid    = errors.New("agents[].trigger[].regex is not a valid regular expression")
)

// AgentTrigger is the configuration for an agent trigger.
type AgentTrigger struct {
	Command string `mapstructure:"command"`
	Regex   string `mapstructure:"regex"`
	Reply   bool   `mapstructure:"reply"`
	// Hint is appended to the end of the current user message when this trigger fires.
	Hint string `mapstructure:"hint"`
}

// Validate rejects trigger hints that exceed the length bound and invalid trigger regex patterns.
func (t *AgentTrigger) Validate() error {
	if t == nil {
		return nil
	}
	if utf8.RuneCountInString(t.Hint) > AgentTriggerHintMaxChars {
		return fmt.Errorf("%w: %d characters", errAgentTriggerHintTooLong, utf8.RuneCountInString(t.Hint))
	}
	if t.Regex != "" {
		if _, err := regexp.Compile(t.Regex); err != nil {
			return fmt.Errorf("%w: %w", errAgentTriggerRegexInvalid, err)
		}
	}
	return nil
}

// ValidateTriggers checks every trigger of this agent.
func (ccs *AgentConfig) ValidateTriggers() error {
	if ccs == nil {
		return errAgentConfigNil
	}
	for i, trigger := range ccs.Trigger {
		if err := trigger.Validate(); err != nil {
			return fmt.Errorf("agent %q trigger[%d]: %w", ccs.Name, i, err)
		}
	}
	return nil
}

// AgentOutputConfig is the configuration for tg message format
type AgentOutputConfig struct {
	// format: markdown(default), html
	Format string `mapstructure:"format"`
	// how to show the reason output: none(default), quote, collapse
	Reason string `mapstructure:"reason"`
	// how to show the payload output: plain(default), quote, collapse, block
	Payload string `mapstructure:"payload"`
	// stream_output: enable streaming typewriter effect (false by default)
	StreamOutput bool `mapstructure:"stream_output"`
	// edit_interval: minimum time interval between message edits for rate limiting
	EditInterval string `mapstructure:"edit_interval"`
	// use_native_reasoning: use native OpenAI protocol ReasoningContent field (true by default)
	// When false, falls back to parsing <think>...</think> tags from response text
	UseNativeReasoning *bool `mapstructure:"use_native_reasoning"`
	// ProgressSummary configures progress summarization during agent execution.
	// When enabled, the agent can call update_progress to send status updates
	// to the user via a small/cheap model.
	ProgressSummary *ProgressSummaryConfig `mapstructure:"progress_summary"`
}

// ProgressSummaryConfig configures the progress summarization feature.
// A small model processes the agent's progress updates before displaying to the user.
type ProgressSummaryConfig struct {
	// Enable turns on progress summarization
	Enable bool `mapstructure:"enable"`
	// Model is the small/cheap model used for summarizing progress (optional).
	// If nil, the agent's raw update_progress content is displayed directly.
	Model *Model `mapstructure:"model"`
	// Prompt is the system prompt for the summarizer model.
	Prompt JoinableString `mapstructure:"prompt"`
}

// GetFormat get message format
func (c *AgentOutputConfig) GetFormat() string {
	switch strings.ToLower(c.Format) {
	case "", "md", "mdv2", "markdown", "markdownv2":
		return OutputFormatMarkdown
	case "html":
		return OutputFormatHTML
	default:
		return ""
	}
}

// GetReasonFormat get reason output format
//
// nolint: goconst
func (c *AgentOutputConfig) GetReasonFormat() string {
	switch strings.ToLower(c.Reason) {
	case "", "none", "false":
		return "none"
	case "quote", "q":
		return "quote"
	case "collapse", "c":
		return "collapse"
	default:
		return ""
	}
}

// GetPayloadFormat get payload output format
//
// nolint: goconst
func (c *AgentOutputConfig) GetPayloadFormat() string {
	switch strings.ToLower(c.Payload) {
	case "", "plain", "p":
		return "plain"
	case "quote", "q":
		return "quote"
	case "collapse", "c":
		return "collapse"
	case "block", "b":
		return "block"
	case "md", "md-block", "markdown", "markdown-block":
		return "markdown-block"
	default:
		return ""
	}
}

// GetEditInterval returns the edit interval as a time.Duration
func (c *AgentOutputConfig) GetEditInterval() time.Duration {
	if c.EditInterval == "" {
		return time.Second
	}
	d, err := time.ParseDuration(c.EditInterval)
	if err != nil {
		return time.Second
	}
	return d
}

// GetUseNativeReasoning returns whether to use native OpenAI protocol reasoning (default: true)
func (c *AgentOutputConfig) GetUseNativeReasoning() bool {
	if c.UseNativeReasoning == nil {
		return true // default to using native reasoning
	}
	return *c.UseNativeReasoning
}

// AgentFilterConfig represents the configuration for a filter
type AgentFilterConfig struct {
	// Type is the type of filter (e.g., "whitelist")
	Type string `mapstructure:"type"`

	// Whitelist filter configuration
	Whitelist []int64 `mapstructure:"whitelist,omitempty"`
}

// AgentFilterSettings represents the filter settings for an agent configuration.
type AgentFilterSettings struct {
	// Filters is a list of filters to apply in order
	Filters []AgentFilterConfig `mapstructure:"filters"`
}

// AgentOptions defines the execution options for an agent.
type AgentOptions struct {
	Enable     bool              `mapstructure:"enable"`
	Rich       bool              `mapstructure:"rich"`
	Tools      []string          `mapstructure:"tools"`
	MaxSteps   int               `mapstructure:"max_steps"`
	SubAgents  []*SubAgentConfig `mapstructure:"subagents"`
	ToolModels map[string]*Model `mapstructure:"tool_models"`
	Skills     []*SkillConfig    `mapstructure:"skills"`
	// FinalReserve is the time kept before the turn deadline for one tool-free final model call.
	FinalReserve string `mapstructure:"final_reserve"`
}

// GetMaxSteps returns the max tool call steps for the main agent
func (c *AgentOptions) GetMaxSteps() int {
	if c == nil {
		return defaultAgentMaxSteps
	}

	maxSteps := c.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultAgentMaxSteps
	}
	if c.usesTools() && maxSteps < minToolAgentMaxSteps {
		return minToolAgentMaxSteps
	}
	return maxSteps
}

// GetFinalReserve returns the deadline reserve kept for the tool-free final model call.
func (c *AgentOptions) GetFinalReserve() time.Duration {
	if c == nil {
		return defaultAgentFinalReserve
	}
	d := parseFlexibleDuration(c.FinalReserve, defaultAgentFinalReserve)
	if d < 0 {
		return defaultAgentFinalReserve
	}
	return d
}

func (c *AgentOptions) usesTools() bool {
	if c == nil {
		return false
	}
	if len(c.Tools) > 0 || len(c.SubAgents) > 0 {
		return true
	}
	for _, skill := range c.Skills {
		if skill != nil && len(skill.Tools) > 0 {
			return true
		}
	}
	return false
}

// AgentV3Configs is the configured set of agents.
type AgentV3Configs []*AgentConfig

// AgentConfig is the configuration for a single configured agent.
type AgentConfig struct {
	Name            string             `mapstructure:"name"`
	Model           *Model             `mapstructure:"model"`
	MessageContext  int                `mapstructure:"message_context"`
	ContextMode     string             `mapstructure:"context_mode"`
	Temperature     *float32           `mapstructure:"temperature"`
	PlaceHolder     string             `mapstructure:"place_holder"`
	ErrorMessage    string             `mapstructure:"error_message"`
	UseSoul         *bool              `mapstructure:"use_soul"`
	SystemPrompt    JoinableString     `mapstructure:"system_prompt"`
	PromptTemplate  JoinableString     `mapstructure:"prompt_template"`
	Trigger         []*AgentTrigger    `mapstructure:"trigger"`
	Timeout         int                `mapstructure:"timeout"` // seconds
	Format          AgentOutputConfig  `mapstructure:"format"`
	ReasoningEffort string             `mapstructure:"reasoning_effort"`
	Session         AgentSessionConfig `mapstructure:"session"`

	Agent    *AgentOptions       `mapstructure:"agent"`
	Features FeatureSetting      `mapstructure:"features"`
	Filters  AgentFilterSettings `mapstructure:"filters"`
}

// ShouldUseSoul reports whether global agent_v3.soul_path should be prepended to this agent's system prompt.
// When omitted, interactive agents inherit soul_path while background runs (such as cron) skip it.
func (ccs *AgentConfig) ShouldUseSoul(background bool) bool {
	if ccs != nil && ccs.UseSoul != nil {
		return *ccs.UseSoul
	}
	return !background
}

// IsAgentV3Enabled reports whether an agent can use agent-v3 execution.
func (ccs *AgentConfig) IsAgentV3Enabled() bool {
	if ccs == nil || ccs.Agent == nil || !ccs.Agent.Enable {
		return false
	}
	return BotConfig != nil && BotConfig.AgentV3 != nil && BotConfig.AgentV3.Enable
}

// UsesReplyChain reports whether this agent builds context from its reply chain.
func (ccs *AgentConfig) UsesReplyChain() bool {
	return ccs != nil && ccs.ContextMode == "reply_chain"
}

// ValidateContextMode rejects an unsupported context source without rewriting it.
func (ccs *AgentConfig) ValidateContextMode() error {
	if ccs == nil {
		return errAgentConfigNil
	}
	switch ccs.ContextMode {
	case "", "chat", "reply_chain":
		return nil
	default:
		return fmt.Errorf("agent %q: %w %q; use chat or reply_chain", ccs.Name, errAgentContextModeUnsupported, ccs.ContextMode)
	}
}

// IsAgentV3RichEnabled reports whether rich Telegram delivery is enabled for agent-v3.
func (ccs *AgentConfig) IsAgentV3RichEnabled() bool {
	return ccs != nil && ccs.IsAgentV3Enabled() && ccs.Agent != nil && ccs.Agent.Rich
}

// TriggerOnReply checks if the agent will trigger on reply.
func (ccs *AgentConfig) TriggerOnReply() (*AgentTrigger, bool) {
	if ccs == nil {
		return nil, false
	}
	for _, t := range ccs.Trigger {
		if t != nil && t.Reply {
			return t, true
		}
	}
	return nil, false
}

// GetTimeout returns the timeout for the agent model.
func (ccs *AgentConfig) GetTimeout() time.Duration {
	if ccs.Timeout > 0 {
		return time.Duration(ccs.Timeout) * time.Second
	}
	return 30 * time.Second
}

// GetTemperature returns the temperature for the agent model.
func (ccs *AgentConfig) GetTemperature() float32 {
	if ccs.Temperature != nil {
		return *ccs.Temperature
	}
	return 1.0
}

// GetErrorMessage returns the error message for the chat model
func (ccs *AgentConfig) GetErrorMessage() string {
	if ccs.ErrorMessage != "" {
		return ccs.ErrorMessage
	}
	return "😔很抱歉，我无法处理您的请求"
}

func (c *AgentV3Configs) readConfig() {
	v := viper.GetViper()
	err := v.UnmarshalKey("agents", c, viper.DecodeHook(DispatchFor()))
	for _, cfg := range *c {
		if cfg != nil {
			if sessionErr := cfg.Session.Validate(); sessionErr != nil {
				zap.L().Panic("invalid agent session config", zap.Error(sessionErr))
			}
		}
	}
	if err != nil {
		zap.L().Warn("cannot parse agents config", zap.Error(err))
		return
	}
	// An omitted agent section uses the default enabled agent options.
	for _, cfg := range *c {
		if cfg == nil {
			continue
		}
		if cfg.Agent == nil {
			cfg.Agent = &AgentOptions{Enable: true}
		}
	}
}
