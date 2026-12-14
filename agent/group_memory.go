package agentv3

import (
	"context"
	"slices"
	"strings"
	"time"

	"csust-got/config"
	"csust-got/orm"

	tb "gopkg.in/telebot.v3"
)

const (
	groupMemoryActionAdd     = "add"
	groupMemoryActionReplace = "replace"
	groupMemoryActionForget  = "forget"
)

const (
	errGroupMemoryDisabled         groupMemoryDenialError = "群记忆已关闭。"
	errGroupMemoryUnknownSender    groupMemoryDenialError = "无法确认当前聊天或发送者。"
	errGroupMemoryInvalidDirectory groupMemoryDenialError = "请指定合法的分类和目录（不含 > / [ ] 或换行），目录说明须为单行。"
	errGroupMemoryEmptyContent     groupMemoryDenialError = "条目内容不能为空。"
	errGroupMemoryInvalidAdd       groupMemoryDenialError = "新增群记忆时不需要指定 ID，ID 将自动生成。"
	errGroupMemoryMissingID        groupMemoryDenialError = "请指定条目完整 ID。"
	errGroupMemoryUnknownAction    groupMemoryDenialError = "未知的群记忆操作。"
)

type groupMemoryDenialError string

func (denial groupMemoryDenialError) Error() string { return string(denial) }

func manageGroupMemory(ctx context.Context, scope orm.AgentV3Scope, chat *tb.Chat, sender *tb.User, action, category, directory, description, id, content string) (string, error) {
	if !groupMemoryEnabled() {
		return "", errGroupMemoryDisabled
	}
	if chat == nil || chat.ID != scope.ChatID || sender == nil || sender.ID == 0 {
		return "", errGroupMemoryUnknownSender
	}
	admin := agentV3IsChatAdmin(chat, sender)
	if denial := agentV3MemoryPolicyDenial(admin); denial != "" {
		return "", groupMemoryDenialError(denial)
	}
	category = strings.TrimSpace(category)
	directory = strings.TrimSpace(directory)
	description = strings.TrimSpace(description)
	id = strings.TrimSpace(id)
	content = strings.TrimSpace(content)

	if strings.ContainsAny(category+directory, ">/[]\r\n") || strings.ContainsAny(description, "\r\n") {
		return "", errGroupMemoryInvalidDirectory
	}
	if (action == groupMemoryActionAdd || action == groupMemoryActionReplace) && content == "" {
		return "", errGroupMemoryEmptyContent
	}

	var denial string
	var err error
	switch action {
	case groupMemoryActionAdd:
		if id != "" {
			return "", errGroupMemoryInvalidAdd
		}
		if category == "" || directory == "" {
			return "", errGroupMemoryInvalidDirectory
		}
		id = newAgentV3MemoryID()
		item := orm.AgentV3MemoryItem{
			ID:          id,
			Category:    category,
			Directory:   directory,
			Description: description,
			Content:     content,
			CreatedBy:   sender.ID,
			CreatedAt:   time.Now(),
		}
		denial, err = orm.AddGroupMemory(ctx, scope, item, func(items []orm.AgentV3MemoryItem) string {
			return agentV3MemoryWriteDenial(items, admin, sender.ID, content)
		})
	case groupMemoryActionForget, groupMemoryActionReplace:
		if id == "" {
			return "", errGroupMemoryMissingID
		}
		var replacement *string
		if action == groupMemoryActionReplace {
			replacement = &content
		}
		denial, err = orm.ChangeGroupMemory(ctx, scope, category, directory, id, replacement, func(items []orm.AgentV3MemoryItem) string {
			for i, item := range items {
				if item.ID != id {
					continue
				}
				if !admin && sender.ID != item.CreatedBy {
					return "只能修改或删除自己添加的群记忆。"
				}
				if replacement != nil {
					others := slices.Concat(items[:i], items[i+1:])
					return agentV3MemoryWriteDenial(others, true, sender.ID, content)
				}
				return ""
			}
			return "未找到此条目 ID。"
		})
	default:
		return "", errGroupMemoryUnknownAction
	}
	if err != nil {
		return "", err
	}
	if denial != "" {
		return "", groupMemoryDenialError(denial)
	}
	return id, nil
}

func groupMemoryEnabled() bool {
	return config.BotConfig != nil && config.BotConfig.AgentV3 != nil && config.BotConfig.AgentV3.Memory.Enable
}

func directGroupMemoryMessage(msg *tb.Message) bool {
	return msg != nil && msg.Chat != nil && msg.Sender != nil && !msg.Sender.IsBot && msg.SenderChat == nil && msg.Via == nil && !msg.IsForwarded() && msg.Origin == nil && !msg.AutomaticForward
}
