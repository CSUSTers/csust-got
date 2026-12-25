package agentv3

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/cloudwego/eino/schema"
)

type agentV3VisibleSkillsKey struct{}

type agentV3VisibleSkills struct {
	responses map[string]string
	ordered   []string
}

func (visible *agentV3VisibleSkills) add(name, response string) {
	if _, seen := visible.responses[name]; !seen {
		visible.ordered = append(visible.ordered, name)
	}
	visible.responses[name] = response
}

// Visibility belongs to one model input, not the TurnContext shared with subagents.
func withAgentV3VisibleSkills(ctx context.Context, input []*schema.Message) context.Context {
	visible := agentV3VisibleSkills{responses: make(map[string]string)}
	tc := GetTurnContext(ctx)
	if tc != nil && tc.V3 != nil {
		var calls map[string]schema.ToolCall
		for _, message := range input {
			if message == nil {
				calls = nil
				continue
			}
			switch message.Role {
			case schema.Assistant:
				calls = make(map[string]schema.ToolCall, len(message.ToolCalls))
				for _, call := range message.ToolCalls {
					if call.ID != "" {
						calls[call.ID] = call
					}
				}
			case schema.Tool:
				call, ok := calls[message.ToolCallID]
				delete(calls, message.ToolCallID)
				if ok && call.Function.Name == agentV3ToolBash && message.ToolName == agentV3ToolBash {
					// A refused submission returns the usage of submit behind a notice.
					submit := tc.V3.SkillCatalog.ByName[agentV3SubmitSkillName]
					if full := agentV3LoadedSkillResponse(submit); submit.run != nil && strings.Contains(message.Content, richSyntaxNotice+"\n\n"+full) {
						visible.add(submit.Name, full)
					}
					continue
				}
				if !ok || call.Function.Name != agentV3ToolLoadSkill || message.ToolName != agentV3ToolLoadSkill {
					continue
				}
				var args loadSkillArgs
				if json.Unmarshal([]byte(call.Function.Arguments), &args) != nil {
					continue
				}
				name, err := parseAgentV3CanonicalSkillName(args.Name)
				if err != nil {
					continue
				}
				skill, ok := tc.V3.SkillCatalog.ByName[name]
				// A call with args returns the skill behind a notice.
				if full := agentV3LoadedSkillResponse(skill); ok && strings.HasSuffix(message.Content, full) {
					visible.add(name, full)
				}
			default:
				calls = nil
			}
		}
	}
	return context.WithValue(ctx, agentV3VisibleSkillsKey{}, visible)
}

func restoreAgentV3VisibleSkills(ctx context.Context, admission *agentV3SkillAdmission) {
	visible, _ := ctx.Value(agentV3VisibleSkillsKey{}).(agentV3VisibleSkills)
	state := agentV3SkillsForContext(ctx)
	if state == nil {
		return
	}
	for _, name := range visible.ordered {
		skill, ok := admission.skill(GetTurnContext(ctx), name)
		if ok && visible.responses[name] == agentV3LoadedSkillResponse(skill) {
			state.activate(skill)
		}
	}
}
