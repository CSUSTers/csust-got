package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

const (
	defaultSubAgentMaxSteps        = 5
	defaultRuntimeSubAgentMaxSteps = 8
	defaultSubAgentMaxResultChars  = 4000
)

var (
	agentV3SkillName            = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	errInvalidSubAgentSkillName = errors.New("invalid agents[].agent.subagents[].skills entry")
	errSubAgentConfigNull       = errors.New("invalid agents[].agent.subagents entry")
)

// SubAgentConfig defines a subagent that can be invoked by the main agent as a tool
type SubAgentConfig struct {
	Name         string            `mapstructure:"name"`
	Description  string            `mapstructure:"description"`
	Model        *Model            `mapstructure:"model"`
	SystemPrompt JoinableString    `mapstructure:"system_prompt"`
	Tools        []string          `mapstructure:"tools"`
	MaxSteps     int               `mapstructure:"max_steps"`
	ToolModels   map[string]*Model `mapstructure:"tool_models"`
	SkillBundles []*SkillConfig    `mapstructure:"skill_bundles"`
	// Runtime grants the subagent the same remote Runtime tools (read/grep/write/edit/bash) as the main agent.
	Runtime bool `mapstructure:"runtime"`
	// Skills lists the agent-v3 skill names the subagent may load through load_skill.
	Skills []string `mapstructure:"skills"`
	// MaxResultChars caps the text returned to the main agent; head and tail are kept.
	MaxResultChars int `mapstructure:"max_result_chars"`
}

// SkillConfig defines a reusable skill bundle that can be referenced by agents.
// A skill bundles together tools, system prompt additions, and tool model overrides.
type SkillConfig struct {
	Name              string            `mapstructure:"name"`
	Tools             []string          `mapstructure:"tools"`
	SystemPromptAddon JoinableString    `mapstructure:"system_prompt_addon"`
	ToolModels        map[string]*Model `mapstructure:"tool_models"`
}

// GetMaxSteps returns the max tool call steps for the subagent
func (c *SubAgentConfig) GetMaxSteps() int {
	if c == nil {
		return defaultSubAgentMaxSteps
	}

	maxSteps := c.MaxSteps
	if maxSteps <= 0 {
		maxSteps = defaultSubAgentMaxSteps
		if c.Runtime {
			maxSteps = defaultRuntimeSubAgentMaxSteps
		}
	}
	if c.usesTools() && maxSteps < minToolAgentMaxSteps {
		return minToolAgentMaxSteps
	}
	return maxSteps
}

// GetMaxResultChars returns the result cap for the subagent, defaulting to 4000.
func (c *SubAgentConfig) GetMaxResultChars() int {
	if c == nil || c.MaxResultChars <= 0 {
		return defaultSubAgentMaxResultChars
	}
	return c.MaxResultChars
}

// ValidateSkills rejects skill names that are not canonical agent-v3 skill names.
func (c *SubAgentConfig) ValidateSkills() error {
	if c == nil {
		return nil
	}
	for _, name := range c.Skills {
		if !agentV3SkillName.MatchString(strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "_", "-")) {
			return fmt.Errorf("%w: subagent %q skill %q", errInvalidSubAgentSkillName, c.Name, name)
		}
	}
	return nil
}

func (c *SubAgentConfig) usesTools() bool {
	if c == nil {
		return false
	}
	if len(c.Tools) > 0 || c.Runtime || len(c.Skills) > 0 {
		return true
	}
	for _, bundle := range c.SkillBundles {
		if bundle != nil && len(bundle.Tools) > 0 {
			return true
		}
	}
	return false
}

// ValidateSubAgents checks the subagent definitions of this agent.
func (ccs *AgentConfig) ValidateSubAgents() error {
	if ccs == nil {
		return errAgentConfigNil
	}
	if ccs.Agent == nil {
		return nil
	}
	for j, sub := range ccs.Agent.SubAgents {
		if sub == nil {
			return fmt.Errorf("agent %q: %w: agents[].agent.subagents[%d] is null", ccs.Name, errSubAgentConfigNull, j)
		}
		if err := sub.ValidateSkills(); err != nil {
			return fmt.Errorf("agent %q: %w", ccs.Name, err)
		}
	}
	return nil
}
