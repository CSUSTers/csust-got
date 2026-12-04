package agentv3

import (
	"bytes"
	"encoding/json"
	"runtime/debug"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/cloudwego/eino/schema"
	jsonschema "github.com/eino-contrib/jsonschema"
	"github.com/stretchr/testify/require"
)

type jsonBackendCustomMarshaler struct {
	Text string
}

func (v jsonBackendCustomMarshaler) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]string{"text": v.Text, "source": "custom"})
}

func TestJSONBackendPaimonReplacementAndBoundaries(t *testing.T) {
	info, ok := debug.ReadBuildInfo()
	require.True(t, ok)
	var replaced string
	for _, dep := range info.Deps {
		if dep.Path == "github.com/bytedance/sonic" && dep.Replace != nil {
			replaced = dep.Replace.Path
		}
	}
	require.Equal(t, "github.com/hugefiver/paimon-go", replaced)

	for _, tc := range []struct {
		raw   string
		valid bool
	}{
		{raw: `{"ok":true}`, valid: true},
		{raw: `-12.5e+3`, valid: true},
		{raw: `null`, valid: true},
		{raw: `{"broken":}`, valid: false},
		{raw: `{} {}`, valid: false},
		{raw: `{}x`, valid: false},
	} {
		require.Equal(t, tc.valid, sonic.Valid([]byte(tc.raw)), tc.raw)
		var out any
		err := sonic.Unmarshal([]byte(tc.raw), &out)
		require.Equal(t, tc.valid, err == nil, tc.raw)
	}

	var params jsonschema.Schema
	require.NoError(t, json.Unmarshal([]byte(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`), &params))
	idx := 0
	payload := struct {
		Message  schema.Message             `json:"message"`
		ToolInfo schema.ToolInfo            `json:"tool_info"`
		Schema   jsonschema.Schema          `json:"schema"`
		Custom   jsonBackendCustomMarshaler `json:"custom"`
	}{
		Message: schema.Message{
			Role:    schema.Assistant,
			Content: "你好 \"quoted\" \\ <tag>&",
			ToolCalls: []schema.ToolCall{{
				Index:    &idx,
				ID:       "call_1",
				Type:     "function",
				Function: schema.FunctionCall{Name: "lookup", Arguments: `{"query":"长沙"}`},
			}},
		},
		ToolInfo: schema.ToolInfo{Name: "lookup", Desc: "desc", ParamsOneOf: schema.NewParamsOneOfByJSONSchema(&params)},
		Schema:   params,
		Custom:   jsonBackendCustomMarshaler{Text: "hello"},
	}

	stdBytes, err := json.Marshal(payload)
	require.NoError(t, err)
	sonicStr, err := sonic.MarshalString(payload)
	require.NoError(t, err)
	var stdVal, sonicVal any
	decStd := json.NewDecoder(bytes.NewReader(stdBytes))
	decStd.UseNumber()
	require.NoError(t, decStd.Decode(&stdVal))
	decSonic := json.NewDecoder(bytes.NewReader([]byte(sonicStr)))
	decSonic.UseNumber()
	require.NoError(t, decSonic.Decode(&sonicVal))
	require.Equal(t, stdVal, sonicVal)

	var decoded map[string]any
	require.NoError(t, sonic.UnmarshalString(sonicStr, &decoded))
	require.Equal(t, "custom", decoded["custom"].(map[string]any)["source"])
}
