package agentv3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/cloudwego/eino/schema"
)

var (
	errSessionCaptureReused           = errors.New("session capture must be used for only one invocation")
	errSessionCaptureCyclicValue      = errors.New("session capture: cyclic")
	errSessionCaptureUnexportedField  = errors.New("session capture: unexported field in")
	errSessionCaptureUnsupportedValue = errors.New("session capture: unsupported")
)

type sessionCaptureContextKey struct{}

// SessionCapture records one invocation, independently of a shared agent.
type SessionCapture struct {
	mu          sync.Mutex
	result      SessionCaptureResult
	loopToInput map[*schema.Message]*schema.Message
	started     bool
	countOnly   bool
	responses   atomic.Int64
	done        chan struct{}
}

// SessionCaptureResult holds invocation snapshots and newly generated messages.
// Input is the invocation snapshot; ModelInput is the sanitized/directive baseline.
// Messages contains new model, tool, and framework guidance messages in model order;
// Guidance marks which Messages entries are guidance.
type SessionCaptureResult struct {
	Input      []*schema.Message
	ModelInput []*schema.Message
	Messages   []*schema.Message
	Guidance   []SessionCaptureGuidance
	Complete   bool
	Err        error
}

// SessionCaptureGuidance identifies a framework guidance entry by its index in Messages.
type SessionCaptureGuidance struct {
	Index   int
	Message *schema.Message
}

// NewSessionCapture creates a recorder for one invocation.
func NewSessionCapture() *SessionCapture {
	return &SessionCapture{done: make(chan struct{})}
}

// newSessionResponseCounter creates a lightweight count-only recorder for LoadOnly turns.
func newSessionResponseCounter() *SessionCapture {
	return &SessionCapture{countOnly: true, done: make(chan struct{})}
}

// WithSessionCapture sets the recorder; nil disables inherited capture, including in subagents.
func WithSessionCapture(ctx context.Context, capture *SessionCapture) context.Context {
	return context.WithValue(ctx, sessionCaptureContextKey{}, capture)
}

func sessionCaptureFromContext(ctx context.Context) *SessionCapture {
	capture, _ := ctx.Value(sessionCaptureContextKey{}).(*SessionCapture)
	return capture
}

// Done closes before the output stream closes, including on incomplete exits.
func (c *SessionCapture) Done() <-chan struct{} {
	return c.done
}

// Snapshot returns detached messages. Complete does not attest Telegram delivery;
// integration must also require a successful delivery receipt before committing.
func (c *SessionCapture) Snapshot() SessionCaptureResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	input, err := cloneSessionCaptureMessages(c.result.Input)
	if err != nil {
		return SessionCaptureResult{Err: err}
	}
	modelInput, err := cloneSessionCaptureMessages(c.result.ModelInput)
	if err != nil {
		return SessionCaptureResult{Err: err}
	}
	messages, err := cloneSessionCaptureMessages(c.result.Messages)
	if err != nil {
		return SessionCaptureResult{Err: err}
	}
	var guidance []SessionCaptureGuidance
	if c.result.Guidance != nil {
		guidance = make([]SessionCaptureGuidance, len(c.result.Guidance))
		for i, g := range c.result.Guidance {
			msg, err := cloneSessionCaptureMessage(g.Message)
			if err != nil {
				return SessionCaptureResult{Err: err}
			}
			guidance[i] = SessionCaptureGuidance{Index: g.Index, Message: msg}
		}
	}
	return SessionCaptureResult{
		Input:      input,
		ModelInput: modelInput,
		Messages:   messages,
		Guidance:   guidance,
		Complete:   c.result.Complete,
		Err:        c.result.Err,
	}
}

// resultView returns a read-only shallow view of the recorded slices after capture completes.
// Callers must not mutate the referenced messages.
func (c *SessionCapture) resultView() SessionCaptureResult {
	c.mu.Lock()
	defer c.mu.Unlock()
	return SessionCaptureResult{
		Input:      slices.Clone(c.result.Input),
		ModelInput: slices.Clone(c.result.ModelInput),
		Messages:   slices.Clone(c.result.Messages),
		Guidance:   slices.Clone(c.result.Guidance),
		Complete:   c.result.Complete,
		Err:        c.result.Err,
	}
}

func (c *SessionCapture) begin(input []*schema.Message) ([]*schema.Message, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.started {
		c.result.Err = errSessionCaptureReused
		c.result.Complete = false
		return input, false
	}
	c.started = true
	if c.countOnly {
		return input, true
	}
	c.result.Input, c.result.Err = cloneSessionCaptureMessages(input)
	if c.result.Err != nil {
		return input, true
	}
	loopInput, err := cloneSessionCaptureMessages(c.result.Input)
	c.result.Err = err
	if err != nil {
		return input, true
	}
	loopToInput := make(map[*schema.Message]*schema.Message, len(loopInput))
	for i, msg := range loopInput {
		if msg != nil {
			loopToInput[msg] = c.result.Input[i]
		}
	}
	c.loopToInput = loopToInput
	return loopInput, true
}

func (c *SessionCapture) recordModelInput(input []*schema.Message) {
	if c == nil || c.countOnly {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.result.Err != nil {
		return
	}
	if input == nil {
		c.result.ModelInput = nil
		c.loopToInput = nil
		return
	}
	out := make([]*schema.Message, len(input))
	for i, msg := range input {
		if orig, ok := c.loopToInput[msg]; ok {
			out[i] = orig
			continue
		}
		cloned, err := cloneSessionCaptureMessage(msg)
		if err != nil {
			c.result.Err = err
			c.loopToInput = nil
			return
		}
		out[i] = cloned
	}
	c.result.ModelInput = out
	c.loopToInput = nil
}

func (c *SessionCapture) record(message *schema.Message, guidance bool) {
	if c == nil {
		return
	}
	if c.countOnly {
		if message != nil && message.Role == schema.Assistant {
			c.responses.Add(1)
		}
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.result.Err != nil {
		return
	}
	cloned, err := cloneSessionCaptureMessage(message)
	if err != nil {
		c.result.Err = err
		return
	}
	c.result.Messages = append(c.result.Messages, cloned)
	if cloned != nil && cloned.Role == schema.Assistant {
		c.responses.Add(1)
	}
	if guidance {
		c.result.Guidance = append(c.result.Guidance, SessionCaptureGuidance{Index: len(c.result.Messages) - 1, Message: cloned})
	}
}

// AppendNote records a framework note after the invocation's final message, as guidance.
func (c *SessionCapture) AppendNote(message *schema.Message) {
	c.record(message, true)
}

// ModelResponses counts model calls that completed within this invocation.
func (c *SessionCapture) ModelResponses() int {
	if c == nil {
		return 0
	}
	return int(c.responses.Load())
}

func (c *SessionCapture) complete(ctx context.Context) {
	if c.countOnly {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.result.Complete = c.result.Err == nil && ctx.Err() == nil
}

func cloneSessionCaptureMessages(messages []*schema.Message) ([]*schema.Message, error) {
	if messages == nil {
		return nil, nil
	}
	out := make([]*schema.Message, len(messages))
	for i, msg := range messages {
		cloned, err := cloneSessionCaptureMessage(msg)
		if err != nil {
			return nil, err
		}
		out[i] = cloned
	}
	return out, nil
}

func cloneSessionCaptureMessage(msg *schema.Message) (*schema.Message, error) {
	if msg == nil {
		return nil, nil
	}
	if msg.MultiContent == nil && msg.UserInputMultiContent == nil && msg.AssistantGenMultiContent == nil &&
		msg.ResponseMeta == nil && msg.Extra == nil {
		cp := *msg
		if msg.ToolCalls != nil {
			cp.ToolCalls = make([]schema.ToolCall, len(msg.ToolCalls))
			for i, tc := range msg.ToolCalls {
				if tc.Index != nil {
					idx := *tc.Index
					tc.Index = &idx
				}
				if tc.Extra != nil {
					v, err := cloneSessionCaptureValue(reflect.ValueOf(tc.Extra), make(map[sessionCaptureVisit]bool))
					if err != nil {
						return nil, err
					}
					tc.Extra = v.Interface().(map[string]any)
				}
				cp.ToolCalls[i] = tc
			}
		}
		return &cp, nil
	}
	value, err := cloneSessionCaptureValue(reflect.ValueOf(msg), make(map[sessionCaptureVisit]bool))
	if err != nil {
		return nil, err
	}
	return value.Interface().(*schema.Message), nil
}

type sessionCaptureVisit struct {
	typ reflect.Type
	ptr uintptr
}

// Preserve Go types and non-JSON schema fields as well as all nested metadata.
// Unsupported or cyclic values invalidate capture rather than being discarded.
func cloneSessionCaptureValue(value reflect.Value, active map[sessionCaptureVisit]bool) (reflect.Value, error) {
	if value.Kind() == reflect.Pointer || value.Kind() == reflect.Map || value.Kind() == reflect.Slice {
		if value.IsNil() {
			return reflect.Zero(value.Type()), nil
		}
		visit := sessionCaptureVisit{typ: value.Type(), ptr: uintptr(value.UnsafePointer())}
		if active[visit] {
			return reflect.Value{}, fmt.Errorf("%w %s", errSessionCaptureCyclicValue, value.Type())
		}
		active[visit] = true
		defer delete(active, visit)
	}
	if value.Type() == reflect.TypeFor[*schema.ParamsOneOf]() {
		// ToolInfo's SDK codec preserves both private parameter representations.
		// Keep Extra outside this JSON path so its Go runtime values stay intact.
		encoded, err := json.Marshal(&schema.ToolInfo{ParamsOneOf: value.Interface().(*schema.ParamsOneOf)})
		if err != nil {
			return reflect.Value{}, err
		}
		var info schema.ToolInfo
		if err = json.Unmarshal(encoded, &info); err != nil {
			return reflect.Value{}, err
		}
		restored, err := json.Marshal(&info)
		if err != nil {
			return reflect.Value{}, err
		}
		if !bytes.Equal(encoded, restored) {
			return reflect.Value{}, fmt.Errorf("%w parameter schema JSON round trip", errSessionCaptureUnsupportedValue)
		}
		return reflect.ValueOf(info.ParamsOneOf), nil
	}
	clone := reflect.New(value.Type()).Elem()
	switch value.Kind() {
	case reflect.Interface:
		if value.IsNil() {
			return clone, nil
		}
		element, err := cloneSessionCaptureValue(value.Elem(), active)
		if err != nil {
			return reflect.Value{}, err
		}
		clone.Set(element)
	case reflect.Pointer:
		element, err := cloneSessionCaptureValue(value.Elem(), active)
		if err != nil {
			return reflect.Value{}, err
		}
		clone.Set(reflect.New(value.Type().Elem()))
		clone.Elem().Set(element)
	case reflect.Map:
		clone.Set(reflect.MakeMapWithSize(value.Type(), value.Len()))
		iter := value.MapRange()
		for iter.Next() {
			key, err := cloneSessionCaptureValue(iter.Key(), active)
			if err != nil {
				return reflect.Value{}, err
			}
			element, err := cloneSessionCaptureValue(iter.Value(), active)
			if err != nil {
				return reflect.Value{}, err
			}
			clone.SetMapIndex(key, element)
		}
	case reflect.Slice, reflect.Array:
		if value.Kind() == reflect.Slice {
			clone.Set(reflect.MakeSlice(value.Type(), value.Len(), value.Len()))
		}
		for i := range value.Len() {
			element, err := cloneSessionCaptureValue(value.Index(i), active)
			if err != nil {
				return reflect.Value{}, err
			}
			clone.Index(i).Set(element)
		}
	case reflect.Struct:
		for i := range value.NumField() {
			if value.Type().Field(i).PkgPath != "" {
				return reflect.Value{}, fmt.Errorf("%w %s", errSessionCaptureUnexportedField, value.Type())
			}
			field, err := cloneSessionCaptureValue(value.Field(i), active)
			if err != nil {
				return reflect.Value{}, err
			}
			clone.Field(i).Set(field)
		}
	case reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return reflect.Value{}, fmt.Errorf("%w %s", errSessionCaptureUnsupportedValue, value.Type())
	default:
		clone.Set(value)
	}
	return clone, nil
}
