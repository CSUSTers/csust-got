package agentv3

import (
	"encoding/xml"
	"testing"
	"time"

	"csust-got/util"

	"github.com/cloudwego/eino/schema"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	tb "gopkg.in/telebot.v3"
)

func TestGetMessageTextWithEntities(t *testing.T) {
	tests := []struct {
		name     string
		msg      *tb.Message
		wantMD   string
		wantHTML string
	}{
		{name: "nil message", msg: nil},
		{name: "empty message", msg: &tb.Message{}},
		{name: "plain text", msg: &tb.Message{Text: "Hello world"}, wantMD: "Hello world", wantHTML: "Hello world"},
		{
			name:     "text link",
			msg:      &tb.Message{Text: "Check out Google", Entities: []tb.MessageEntity{{Type: tb.EntityTextLink, Offset: 10, Length: 6, URL: "https://google.com"}}},
			wantMD:   "Check out [Google](https://google.com)",
			wantHTML: `Check out <a href="https://google.com">Google</a>`,
		},
		{
			name: "multiple links",
			msg: &tb.Message{
				Text: "Visit Google and GitHub today",
				Entities: []tb.MessageEntity{
					{Type: tb.EntityTextLink, Offset: 6, Length: 6, URL: "https://google.com"},
					{Type: tb.EntityTextLink, Offset: 17, Length: 6, URL: "https://github.com"},
				},
			},
			wantMD:   "Visit [Google](https://google.com) and [GitHub](https://github.com) today",
			wantHTML: `Visit <a href="https://google.com">Google</a> and <a href="https://github.com">GitHub</a> today`,
		},
		{
			name:     "caption with link",
			msg:      &tb.Message{Caption: "Photo from Unsplash", CaptionEntities: []tb.MessageEntity{{Type: tb.EntityTextLink, Offset: 11, Length: 8, URL: "https://unsplash.com"}}},
			wantMD:   "Photo from [Unsplash](https://unsplash.com)",
			wantHTML: `Photo from <a href="https://unsplash.com">Unsplash</a>`,
		},
		{
			name:     "unicode and emoji offsets",
			msg:      &tb.Message{Text: "你好 🚀 世界", Entities: []tb.MessageEntity{{Type: tb.EntityTextLink, Offset: 6, Length: 2, URL: "https://example.com"}}},
			wantMD:   "你好 🚀 [世界](https://example.com)",
			wantHTML: `你好 🚀 <a href="https://example.com">世界</a>`,
		},
		{
			name:     "url entity stays plain",
			msg:      &tb.Message{Text: "Go to https://example.com", Entities: []tb.MessageEntity{{Type: tb.EntityURL, Offset: 6, Length: 19}}},
			wantMD:   "Go to https://example.com",
			wantHTML: "Go to https://example.com",
		},
		{
			name:     "formatting entities",
			msg:      &tb.Message{Text: "bold italic code pre", Entities: []tb.MessageEntity{{Type: tb.EntityBold, Offset: 0, Length: 4}, {Type: tb.EntityItalic, Offset: 5, Length: 6}, {Type: tb.EntityCode, Offset: 12, Length: 4}, {Type: tb.EntityCodeBlock, Offset: 17, Length: 3, Language: "go"}}},
			wantMD:   "**bold** *italic* `code` ```go\npre\n```",
			wantHTML: `<b>bold</b> <i>italic</i> <code>code</code> <pre><code class="language-go">pre</code></pre>`,
		},
		{
			name:     "strikethrough underline spoiler",
			msg:      &tb.Message{Text: "del ins hide", Entities: []tb.MessageEntity{{Type: tb.EntityStrikethrough, Offset: 0, Length: 3}, {Type: tb.EntityUnderline, Offset: 4, Length: 3}, {Type: tb.EntitySpoiler, Offset: 8, Length: 4}}},
			wantMD:   "~~del~~ __ins__ ||hide||",
			wantHTML: `<s>del</s> <u>ins</u> <span class="tg-spoiler">hide</span>`,
		},
		{
			name:     "blockquote",
			msg:      &tb.Message{Text: "quoted line", Entities: []tb.MessageEntity{{Type: tb.EntityBlockquote, Offset: 0, Length: 11}}},
			wantMD:   "> quoted line",
			wantHTML: "<blockquote>quoted line</blockquote>",
		},
		{
			name:     "text mention",
			msg:      &tb.Message{Text: "Hello Alice", Entities: []tb.MessageEntity{{Type: tb.EntityTMention, Offset: 6, Length: 5, User: &tb.User{ID: 42}}}},
			wantMD:   "Hello [Alice](tg:user?id=42)",
			wantHTML: `Hello <a href="tg:user?id=42">Alice</a>`,
		},
		{
			name:     "out of bounds entity ignored",
			msg:      &tb.Message{Text: "short", Entities: []tb.MessageEntity{{Type: tb.EntityTextLink, Offset: 100, Length: 5, URL: "https://example.com"}}},
			wantMD:   "short",
			wantHTML: "short",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.wantMD, getMessageTextWithEntities(tt.msg, false))
			assert.Equal(t, tt.wantHTML, getMessageTextWithEntities(tt.msg, true))
		})
	}
}

func TestContextMessageWithEntities(t *testing.T) {
	mockMsg := &tb.Message{
		ID:       123,
		Unixtime: time.Now().Unix(),
		Text:     "Check out Google for more info",
		Entities: []tb.MessageEntity{{Type: tb.EntityTextLink, Offset: 10, Length: 6, URL: "https://google.com"}},
		Sender:   &tb.User{ID: 1, Username: "testuser", FirstName: "Test", LastName: "User"},
	}

	contextMsg := contextMessageFromTelegram(mockMsg)
	require.NotNil(t, contextMsg)
	assert.Equal(t, "Check out [Google](https://google.com) for more info", contextMsg.Text)
	assert.Equal(t, 123, contextMsg.ID)
	assert.Equal(t, "testuser", contextMsg.User)
	assert.Equal(t, mockMsg.Unixtime, contextMsg.Unixtime)
}

func TestGetReplyChainIncludesMessageTypeAndMediaMetadata(t *testing.T) {
	tests := []struct {
		name     string
		message  *tb.Message
		contains []string
	}{
		{name: "text", message: &tb.Message{ID: 1, Text: "hello", Sender: &tb.User{Username: "alice"}}, contains: []string{`type="text"`, "hello"}},
		{name: "captioned photo", message: &tb.Message{ID: 2, Caption: "diagram", Photo: &tb.Photo{File: tb.File{FileID: "photo-captioned"}}, Sender: &tb.User{Username: "alice"}}, contains: []string{`type="photo"`, `<image file_id="photo-captioned" />`, "diagram"}},
		{name: "captionless photo", message: &tb.Message{ID: 3, Photo: &tb.Photo{File: tb.File{FileID: "photo-captionless"}}, Sender: &tb.User{Username: "alice"}}, contains: []string{`type="photo"`, `<image file_id="photo-captionless" />`}},
		{name: "sticker", message: &tb.Message{ID: 4, Sticker: &tb.Sticker{File: tb.File{FileID: "sticker-file"}, Emoji: "🙂"}, Sender: &tb.User{Username: "alice"}}, contains: []string{`type="sticker"`, "🙂"}},
		{name: "document", message: &tb.Message{ID: 5, Document: &tb.Document{File: tb.File{FileID: "document-file"}, FileName: "notes.pdf"}, Sender: &tb.User{Username: "alice"}}, contains: []string{`type="document"`, "notes.pdf"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			messages, _, err := getReplyChainContextWithFull(t.Context(), nil, tt.message, 3)
			require.NoError(t, err)
			output := FormatContextMessagesWithXml(messages)
			for _, expected := range tt.contains {
				assert.Contains(t, output, expected)
			}
		})
	}
}

func TestFormatContextMessagesWithXml(t *testing.T) {
	tests := []struct {
		name     string
		messages []*ContextMessage
		expected string
	}{
		{name: "empty", messages: []*ContextMessage{}, expected: ""},
		{
			name: "nested reply chain",
			messages: []*ContextMessage{
				{ID: 1, Text: "Original", User: "user1", UserNames: userNames{First: "John", Last: "Doe"}},
				{ID: 2, Text: "Reply", User: "user2", UserNames: userNames{First: "Jane"}, ReplyTo: new(1)},
				{ID: 3, Text: "Nested", User: "user3", UserNames: userNames{First: "Bob"}, ReplyTo: new(2)},
			},
			expected: "<messages>\n  <message id=\"1\" username=\"user1\" showname=\"John Doe\" type=\"text\">\n    Original\n    <message id=\"2\" username=\"user2\" showname=\"Jane\" type=\"text\" replyTo=\"1\">\n      Reply\n      <message id=\"3\" username=\"user3\" showname=\"Bob\" type=\"text\" replyTo=\"2\">\n        Nested\n      </message>\n    </message>\n  </message>\n</messages>\n",
		},
		{
			name: "html escaping",
			messages: []*ContextMessage{
				{ID: 1, Text: "Message with <script>alert('xss')</script> & HTML", User: "user1", UserNames: userNames{First: "John", Last: "Doe"}},
				{ID: 2, Text: "Reply & <tags>", User: "user2", ReplyTo: new(1)},
			},
			expected: "<messages>\n  <message id=\"1\" username=\"user1\" showname=\"John Doe\" type=\"text\">\n    Message with &lt;script&gt;alert(&#39;xss&#39;)&lt;/script&gt; &amp; HTML\n    <message id=\"2\" username=\"user2\" showname=\"\" type=\"text\" replyTo=\"1\">\n      Reply &amp; &lt;tags&gt;\n    </message>\n  </message>\n</messages>\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.expected, FormatContextMessagesWithXml(tt.messages))
		})
	}
}

func TestFormatContextMessageTimeAndOrphanReply(t *testing.T) {
	now := time.Date(2026, time.September, 1, 10, 30, 0, 0, util.TimeZoneCST)
	assert.Equal(t, "2026-09-01T08:15:42+08:00", formatContextMessageTime(time.Date(2026, time.September, 1, 8, 15, 42, 0, util.TimeZoneCST).Unix(), now))
	assert.Empty(t, formatContextMessageTime(0, now))

	messageTime := time.Now().Unix()
	expectedTime := time.Unix(messageTime, 0).In(util.TimeZoneCST).Format(time.RFC3339)
	messages := []*ContextMessage{{ID: 1, Unixtime: messageTime, Text: "hello"}}
	assert.Contains(t, FormatContextMessages(messages), expectedTime)
	assert.Contains(t, FormatContextMessagesWithXml(messages), `time="`+expectedTime+`"`)
	assert.NotContains(t, FormatContextMessagesWithXml([]*ContextMessage{{ID: 2, Text: "no time"}}), "time=")

	output := FormatContextMessagesWithXml([]*ContextMessage{{ID: 2, ReplyTo: new(1), Text: "orphaned reply"}})
	assert.Contains(t, output, `replyTo="1"`)
	assert.Contains(t, output, "orphaned reply")
}

func TestContextDateTimeIdentifiesAbsoluteInstant(t *testing.T) {
	instant := time.Date(2026, time.October, 16, 20, 36, 53, 0, time.UTC)
	tc := &TurnContext{
		Message: &tb.Message{Text: "hello"},
		V3:      &AgentV3TurnState{frameTime: instant.In(beijingFallbackLocation)},
	}
	cc := &CompiledAgent{}
	builders := map[string]func() (*schema.Message, error){
		"reply session": func() (*schema.Message, error) { return buildReplySessionPromptAddition(cc, tc) },
		"chat":          func() (*schema.Message, error) { return buildAgentV3UserMessage(cc, tc, nil, nil) },
	}
	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			msg, err := build()
			require.NoError(t, err)
			var rendered struct {
				DateTime struct {
					Instant string `xml:"rfc3339,attr"`
					Zone    string `xml:"timezone,attr"`
					Text    string `xml:",chardata"`
				} `xml:"datetime"`
			}
			require.NoError(t, xml.Unmarshal([]byte(msg.Content), &rendered))
			parsed, err := time.Parse(time.RFC3339, rendered.DateTime.Instant)
			require.NoError(t, err)
			require.True(t, instant.Equal(parsed))
			require.Equal(t, "Asia/Shanghai", rendered.DateTime.Zone)
			local, err := time.ParseInLocation("2006-01-02 15:04:05", rendered.DateTime.Text, beijingFallbackLocation)
			require.NoError(t, err)
			require.True(t, instant.Equal(local))
		})
	}
}
