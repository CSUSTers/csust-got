package config

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/viper"
)

const (
	agentV3DefaultSessionDirectory        = "data/agent-sessions"
	agentV3DefaultSessionTTL              = "24h"
	agentV3DefaultSessionOverflowStrategy = "rebuild"
)

var (
	errInvalidAgentV3SessionTTL              = errors.New("invalid agent_v3.session.ttl: must be a positive Go duration")
	errInvalidAgentV3SessionEnable           = errors.New("invalid agent_v3.session.enable: must be a boolean")
	errInvalidAgentV3SessionType             = errors.New("invalid agent_v3.session: must be an object with a string directory")
	errInvalidAgentV3SessionOverflow         = errors.New("invalid agent_v3.session.context_overflow: strategy must be rebuild and max_tokens must be a positive int64")
	errInvalidAgentSessionOverflow           = errors.New("invalid agents[].session.context_overflow: max_tokens must be a positive int64")
	errInvalidAgentV3SessionOverflowPatterns = errors.New("invalid agent_v3.session.context_overflow.patterns: every pattern must be a valid regular expression")
	errInvalidAgentV3SessionCompact          = errors.New("invalid agent_v3.session.compact: enable must be a boolean, threshold_tokens/keep_recent_turns/summary_max_chars must be positive integers, and model must be an object with a non-empty model name")
)

// AgentSessionConfig controls per-agent DAG context saving and loading.
type AgentSessionConfig struct {
	SaveContext     *bool                             `mapstructure:"save_context"`
	LoadContext     bool                              `mapstructure:"load_context"`
	ContextOverflow AgentSessionContextOverflowConfig `mapstructure:"context_overflow"`
	decodeErr       error
}

// AgentSessionContextOverflowConfig optionally overrides the global session input limit.
type AgentSessionContextOverflowConfig struct {
	MaxTokens *int64 `mapstructure:"max_tokens"`
}

// From decodes per-agent session settings without weakening the token limit schema.
func (c AgentSessionConfig) From(src reflect.Value) (any, error) {
	if src.Type() == reflect.TypeFor[AgentSessionConfig]() {
		return src.Interface(), nil
	}
	var out AgentSessionConfig
	if err := decodeAgentSessionConfig(src.Interface(), &out); err != nil {
		out.decodeErr = errInvalidAgentSessionOverflow
	}
	return out, nil
}

// Validate rejects explicit invalid limits even when saving and loading are disabled.
func (c AgentSessionConfig) Validate() error {
	if c.decodeErr != nil || (c.ContextOverflow.MaxTokens != nil && *c.ContextOverflow.MaxTokens <= 0) {
		return errInvalidAgentSessionOverflow
	}
	return nil
}

// EffectiveSessionTokenLimit inherits the global input limit unless the agent overrides it.
func (ccs *AgentConfig) EffectiveSessionTokenLimit(global AgentV3SessionConfig) int64 {
	if ccs != nil && ccs.Session.ContextOverflow.MaxTokens != nil {
		return *ccs.Session.ContextOverflow.MaxTokens
	}
	return global.ContextOverflow.TokenLimit()
}

// SaveEnabled reports whether context saving is enabled, defaulting to true.
func (c AgentSessionConfig) SaveEnabled() bool {
	return c.SaveContext == nil || *c.SaveContext
}

// LoadEnabled reports whether context loading is enabled, defaulting to false.
func (c AgentSessionConfig) LoadEnabled() bool {
	return c.LoadContext
}

// EffectiveSessionSettings returns session switches, forcing both on for reply invocations.
func (ccs *AgentConfig) EffectiveSessionSettings(trigger *AgentTrigger) (save, load bool) {
	if trigger != nil && trigger.Reply {
		return true, true
	}
	if ccs == nil {
		return true, false
	}
	return ccs.Session.SaveEnabled(), ccs.Session.LoadEnabled()
}

// AgentV3SessionConfig controls shared archives, idle TTL and restored-input acceptance.
type AgentV3SessionConfig struct {
	Enable          *bool                               `mapstructure:"enable"`
	Directory       string                              `mapstructure:"directory"`
	TTL             string                              `mapstructure:"ttl"`
	ContextOverflow AgentV3SessionContextOverflowConfig `mapstructure:"context_overflow"`
	Compact         AgentV3SessionCompactConfig         `mapstructure:"compact"`

	decodeErr   error
	invalidType bool
}

// AgentV3SessionCompactConfig controls background summarization of long DAGs into a new root.
type AgentV3SessionCompactConfig struct {
	Enable          bool   `mapstructure:"enable"`
	ThresholdTokens int64  `mapstructure:"threshold_tokens"`
	KeepRecentTurns int64  `mapstructure:"keep_recent_turns"`
	SummaryMaxChars int64  `mapstructure:"summary_max_chars"`
	Model           *Model `mapstructure:"model"`
}

// Threshold returns the configured trigger, defaulting to 60% of the effective input limit.
func (c AgentV3SessionCompactConfig) Threshold(limit int64) int64 {
	if c.ThresholdTokens > 0 {
		return c.ThresholdTokens
	}
	return max(limit*6/10, 1)
}

// RecentTurns returns how many latest turns replay verbatim after the summary, defaulting to 2.
func (c AgentV3SessionCompactConfig) RecentTurns() int {
	if c.KeepRecentTurns > 0 {
		return int(c.KeepRecentTurns)
	}
	return 2
}

// MaxSummaryChars bounds the summary text in runes, defaulting to 6000.
func (c AgentV3SessionCompactConfig) MaxSummaryChars() int {
	if c.SummaryMaxChars > 0 {
		return int(c.SummaryMaxChars)
	}
	return 6000
}

// Validate rejects a configured summarizer model without a model name; omitted values use defaults.
func (c AgentV3SessionCompactConfig) Validate() error {
	if c.ThresholdTokens < 0 || c.KeepRecentTurns < 0 || c.SummaryMaxChars < 0 || c.Model != nil && c.Model.Model == "" {
		return errInvalidAgentV3SessionCompact
	}
	return nil
}

// AgentV3SessionContextOverflowConfig controls acceptance of restored model input.
type AgentV3SessionContextOverflowConfig struct {
	Strategy  string   `mapstructure:"strategy"`
	MaxTokens int64    `mapstructure:"max_tokens"`
	Patterns  []string `mapstructure:"patterns"`
}

// ValidatePatterns rejects provider context-limit patterns that do not compile.
func (c AgentV3SessionContextOverflowConfig) ValidatePatterns() error {
	for _, pattern := range c.Patterns {
		if _, err := regexp.Compile("(?is)(?:" + pattern + ")"); err != nil {
			return fmt.Errorf("%w: %q", errInvalidAgentV3SessionOverflowPatterns, pattern)
		}
	}
	return nil
}

// Enabled defaults to true and overrides per-agent reply settings when false.
func (c AgentV3SessionConfig) Enabled() bool { return c.Enable == nil || *c.Enable }

// StrategyName returns the configured acceptance strategy, defaulting to rebuild.
func (c AgentV3SessionContextOverflowConfig) StrategyName() string {
	if c.Strategy == "" {
		return agentV3DefaultSessionOverflowStrategy
	}
	return c.Strategy
}

// TokenLimit defaults to 200000 only when the field was omitted.
func (c AgentV3SessionContextOverflowConfig) TokenLimit() int64 {
	if c.MaxTokens == 0 {
		return 200000
	}
	return c.MaxTokens
}

// From preserves invalid explicit values for Validate rather than weak-decoding them.
func (c AgentV3SessionConfig) From(src reflect.Value) (any, error) {
	if src.Type() == reflect.TypeFor[AgentV3SessionConfig]() {
		return src.Interface(), nil
	}
	out := AgentV3SessionConfig{ContextOverflow: AgentV3SessionContextOverflowConfig{Strategy: agentV3DefaultSessionOverflowStrategy, MaxTokens: 200000}}
	err := decodeAgentSessionConfig(src.Interface(), &out)
	if err != nil {
		out.decodeErr = errInvalidAgentV3SessionType
		var fieldErr *mapstructure.DecodeError
		if errors.As(err, &fieldErr) {
			switch {
			case fieldErr.Name() == "ttl":
				out.decodeErr = errInvalidAgentV3SessionTTL
			case fieldErr.Name() == "enable":
				out.decodeErr = errInvalidAgentV3SessionEnable
			case strings.HasPrefix(fieldErr.Name(), "context_overflow"):
				out.decodeErr = errInvalidAgentV3SessionOverflow
			case strings.HasPrefix(fieldErr.Name(), "compact"):
				out.decodeErr = errInvalidAgentV3SessionCompact
			}
		}
	}
	if out.ContextOverflow.Strategy == "" {
		out.decodeErr = errInvalidAgentV3SessionOverflow
	}
	return out, nil
}

func decodeAgentSessionConfig(raw, out any) error {
	decoder, err := mapstructure.NewDecoder(&mapstructure.DecoderConfig{
		Result: out, DecodeNil: true,
		DecodeHook: mapstructure.DecodeHookFuncValue(strictAgentSessionValue),
	})
	if err != nil {
		return err
	}
	return decoder.Decode(raw)
}

func strictAgentSessionValue(from, to reflect.Value) (any, error) {
	if !from.IsValid() || (from.Kind() == reflect.Pointer && from.IsNil()) {
		return nil, ErrUnsupportedType
	}
	target := to.Type()
	if target.Kind() == reflect.Pointer {
		target = target.Elem()
	}
	switch target.Kind() {
	case reflect.Struct:
		if target == reflect.TypeFor[Model]() {
			return decodeAgentSessionModel(from)
		}
		fields, ok := agentV3SessionConfigMap(from.Interface())
		if !ok {
			return nil, ErrUnsupportedType
		}
		return fields, nil
	case reflect.String:
		if from.Kind() != reflect.String {
			return nil, ErrUnsupportedType
		}
	case reflect.Bool:
		if from.Kind() == reflect.String {
			return strconv.ParseBool(from.String())
		}
		if from.Kind() != reflect.Bool {
			return nil, ErrUnsupportedType
		}
	case reflect.Int64:
		switch {
		case from.Kind() == reflect.String:
			value, err := strconv.ParseInt(from.String(), 10, 64)
			if err == nil && value > 0 {
				return value, nil
			}
		case from.CanInt() && from.Int() > 0:
			return from.Int(), nil
		case from.CanUint() && from.Uint() > 0 && from.Uint() <= math.MaxInt64:
			return int64(from.Uint()), nil
		}
		return nil, ErrUnsupportedType
	case reflect.Slice:
		if target.Elem().Kind() != reflect.String {
			return nil, ErrUnsupportedType
		}
		return agentSessionStringList(from)
	default:
		return nil, ErrUnsupportedType
	}
	return from.Interface(), nil
}

// decodeAgentSessionModel decodes a nested model object strictly, keeping the Model schema intact.
func decodeAgentSessionModel(from reflect.Value) (any, error) {
	if from.Kind() == reflect.Interface {
		from = from.Elem()
	}
	if from.IsValid() && from.Type() == reflect.TypeFor[Model]() {
		return from.Interface(), nil
	}
	fields, ok := agentV3SessionConfigMap(from.Interface())
	if !ok {
		return nil, ErrUnsupportedType
	}
	var out Model
	if err := mapstructure.Decode(fields, &out); err != nil {
		return nil, ErrUnsupportedType
	}
	return out, nil
}

func agentSessionStringList(from reflect.Value) (any, error) {
	if from.Kind() == reflect.Interface {
		from = from.Elem()
	}
	if from.Kind() == reflect.String {
		return []string{from.String()}, nil
	}
	if from.Kind() != reflect.Slice && from.Kind() != reflect.Array {
		return nil, ErrUnsupportedType
	}
	out := make([]string, 0, from.Len())
	for i := range from.Len() {
		item := from.Index(i)
		for item.Kind() == reflect.Interface && !item.IsNil() {
			item = item.Elem()
		}
		if item.Kind() != reflect.String {
			return nil, ErrUnsupportedType
		}
		out = append(out, item.String())
	}
	return out, nil
}

func agentV3SessionConfigMap(raw any) (map[string]any, bool) {
	v := reflect.ValueOf(raw)
	if !v.IsValid() || v.Kind() != reflect.Map || v.IsNil() {
		return nil, false
	}
	fields := make(map[string]any, v.Len())
	for _, key := range v.MapKeys() {
		name, ok := key.Interface().(string)
		if !ok {
			return nil, false
		}
		value := v.MapIndex(key).Interface()
		if value == nil {
			value = struct{}{}
		}
		fields[strings.ToLower(name)] = value
	}
	return fields, true
}

// AutomaticEnv does not enumerate absent YAML keys; derive them from the same typed schema.
func agentSessionEnvironment(raw any, schema reflect.Type, path string) any {
	fields, ok := agentV3SessionConfigMap(raw)
	if !ok {
		if raw != nil {
			return raw
		}
		fields = make(map[string]any)
	}
	for i := range schema.NumField() {
		field := schema.Field(i)
		name := field.Tag.Get("mapstructure")
		if name == "" {
			continue
		}
		key := path + "." + name
		if field.Type.Kind() == reflect.Struct {
			value, exists := fields[name]
			if exists {
				if _, object := agentV3SessionConfigMap(value); !object {
					continue
				}
			}
			child := agentSessionEnvironment(value, field.Type, key).(map[string]any)
			if exists || len(child) > 0 {
				fields[name] = child
			}
		} else if viper.IsSet(key) {
			fields[name] = viper.Get(key)
		}
	}
	return fields
}

func invalidAgentV3SessionShape() bool {
	raw := viper.Get("agent_v3")
	parent, object := agentV3SessionConfigMap(raw)
	if !object {
		return raw != nil || slices.Contains(viper.AllKeys(), "agent_v3")
	}
	if rawSession, present := parent["session"]; present {
		_, object = agentV3SessionConfigMap(rawSession)
		return !object
	}
	return false
}

// DirectoryPath returns the archive directory, defaulting to data/agent-sessions.
func (c AgentV3SessionConfig) DirectoryPath() string {
	if c.Directory == "" {
		return agentV3DefaultSessionDirectory
	}
	return c.Directory
}

// IdleTTL assumes the configuration has passed Validate.
func (c AgentV3SessionConfig) IdleTTL() time.Duration {
	if c.TTL == "" {
		return 24 * time.Hour
	}
	ttl, _ := time.ParseDuration(c.TTL)
	return ttl
}

// Validate checks explicit session settings even when session storage is disabled.
func (c AgentV3SessionConfig) Validate() error {
	if c.invalidType {
		return errInvalidAgentV3SessionType
	}
	if c.decodeErr != nil {
		return c.decodeErr
	}
	if c.ContextOverflow.StrategyName() != agentV3DefaultSessionOverflowStrategy || c.ContextOverflow.TokenLimit() <= 0 {
		return errInvalidAgentV3SessionOverflow
	}
	if err := c.ContextOverflow.ValidatePatterns(); err != nil {
		return err
	}
	if err := c.Compact.Validate(); err != nil {
		return err
	}
	if c.TTL == "" {
		return nil
	}
	ttl, err := time.ParseDuration(c.TTL)
	if err != nil || ttl <= 0 {
		return errInvalidAgentV3SessionTTL
	}
	return nil
}
