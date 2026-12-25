package agentv3

import (
	"cmp"
	"csust-got/entities"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/cloudwego/eino/schema"
	tb "gopkg.in/telebot.v3"
)

var beijingFallbackLocation = time.FixedZone("CST", 8*60*60)

// buildPromptData creates the template rendering data from the current turn context.
func buildPromptData(tc *TurnContext, contextMsgs []*ContextMessage) PromptData {
	now := agentV3FrameTime(tc)
	pd := PromptData{
		DateTime:        now.Format("2006-01-02 15:04:05"),
		CurrentDateCN:   now.Format("2006年01月02日"),
		Input:           extractInput(tc.Message),
		ContextMessages: contextMsgs,
		ContextText:     FormatContextMessages(contextMsgs),
		ContextXml:      FormatContextMessagesWithXml(contextMsgs),
		BotUsername:     "",
	}

	if tc.BotUser != nil {
		pd.BotUsername = tc.BotUser.Username
	}
	if sender, ok := agentV3MessageSender(tc.Message); ok {
		pd.SenderUsername, pd.SenderShowName = sender.Username, sender.ShowName
	}

	// Format the replied-to message as XML
	if tc.Message.ReplyTo != nil {
		pd.ReplyToXml = FormatSingleTbMessage(tc.Message.ReplyTo, "reply_to_message")
	}

	return pd
}

func agentV3FrameTime(tc *TurnContext) time.Time {
	if tc != nil && tc.V3 != nil && !tc.V3.frameTime.IsZero() {
		return tc.V3.frameTime
	}
	return beijingNow()
}

func agentV3DateTimeBlock(tc *TurnContext) string {
	now := agentV3FrameTime(tc).In(beijingFallbackLocation)
	return fmt.Sprintf(`<datetime timezone="Asia/Shanghai" rfc3339="%s">%s</datetime>`,
		now.Format(time.RFC3339), now.Format("2006-01-02 15:04:05"))
}

func beijingNow() time.Time {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = beijingFallbackLocation
	}
	return time.Now().In(loc)
}

// extractInput gets the user's text input from the Telegram message without the command at its beginning.
// The Payload of telebot is not used because it ends at the first line break.
func extractInput(msg *tb.Message) string {
	text := strings.TrimSpace(cmp.Or(msg.Text, msg.Caption))
	if _, rest, err := entities.CommandFromText(text, 0); err == nil {
		return rest
	}
	return text
}

// contextToSchemaMessages converts ContextMessage slice to eino schema.Message slice.
func contextToSchemaMessages(msgs []*ContextMessage, tc *TurnContext) []*schema.Message {
	var result []*schema.Message
	botUsername := ""
	if tc.BotUser != nil {
		botUsername = tc.BotUser.Username
	}

	for _, msg := range msgs {
		// Determine role based on whether message is from the bot
		isBot := msg.User == botUsername && botUsername != ""
		if isBot {
			result = append(result, &schema.Message{
				Role:    schema.Assistant,
				Content: neutralizeAgentV3SenderTags(msg.Text),
			})
		} else {
			senderInfo := msg.UserNames.ShowName()
			if senderInfo == "" {
				senderInfo = msg.User
			}
			result = append(result, &schema.Message{
				Role:    schema.User,
				Content: neutralizeAgentV3SenderTags(fmt.Sprintf("[%s]: %s", senderInfo, msg.Text)),
			})
		}
	}
	return result
}

type subAgentImageInput struct {
	Label   string
	DataURI string
}

// BuildMessagesForSubAgent creates a minimal message set for a subagent invocation.
// Used when the subagent needs to process specific content (e.g., image analysis).
func BuildMessagesForSubAgent(systemPrompt, userInput string, imageData string, base64Raw bool) []*schema.Message {
	if imageData == "" {
		return BuildMessagesForSubAgentWithImages(systemPrompt, userInput, nil, base64Raw)
	}
	return BuildMessagesForSubAgentWithImages(systemPrompt, userInput, []subAgentImageInput{{DataURI: imageData}}, base64Raw)
}

// BuildMessagesForSubAgentWithImages builds a single-turn user message carrying zero or more images.
func BuildMessagesForSubAgentWithImages(systemPrompt, userInput string, images []subAgentImageInput, base64Raw bool) []*schema.Message {
	var messages []*schema.Message

	if systemPrompt != "" {
		messages = append(messages, schema.SystemMessage(systemPrompt))
	}

	parts := make([]schema.MessageInputPart, 0, 1+len(images)*2)
	for i, img := range images {
		if img.DataURI == "" {
			continue
		}
		if len(parts) == 0 {
			parts = append(parts, schema.MessageInputPart{
				Type: schema.ChatMessagePartTypeText,
				Text: userInput,
			})
		}
		if label := strings.TrimSpace(img.Label); label != "" {
			parts = append(parts, schema.MessageInputPart{
				Type: schema.ChatMessagePartTypeText,
				Text: "[Image " + strconv.Itoa(i+1) + ": " + label + "]",
			})
		}
		urlStr := img.DataURI
		if base64Raw {
			urlStr = stripDataURIPrefix(urlStr)
		}
		parts = append(parts, schema.MessageInputPart{
			Type: schema.ChatMessagePartTypeImageURL,
			Image: &schema.MessageInputImage{
				MessagePartCommon: schema.MessagePartCommon{
					URL: &urlStr,
				},
			},
		})
	}

	if len(parts) > 0 {
		messages = append(messages, &schema.Message{
			Role:                  schema.User,
			UserInputMultiContent: parts,
		})
	} else {
		messages = append(messages, schema.UserMessage(userInput))
	}

	return messages
}
