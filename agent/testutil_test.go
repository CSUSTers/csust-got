package agentv3

import (
	"testing"

	"csust-got/config"

	"github.com/cloudwego/eino/schema"
	tb "gopkg.in/telebot.v3"
)

func withBotConfig(t testing.TB, cfg *config.Config) *config.Config {
	t.Helper()
	old := config.BotConfig
	if cfg == nil {
		cfg = config.NewBotConfig()
	}
	config.BotConfig = cfg
	t.Cleanup(func() { config.BotConfig = old })
	return cfg
}

func withAgentV3Config(t testing.TB, v3 *config.AgentV3Config) *config.Config {
	t.Helper()
	cfg := config.NewBotConfig()
	cfg.AgentV3 = v3
	return withBotConfig(t, cfg)
}

func stubPhotoEncoder(t testing.TB, fn func(*TurnContext, *tb.Photo) (string, error)) {
	t.Helper()
	old := encodeTelegramPhotoDataURL
	encodeTelegramPhotoDataURL = fn
	t.Cleanup(func() { encodeTelegramPhotoDataURL = old })
}

func isolateAgentV3ClosePhotoResources(t *testing.T) {
	t.Helper()
	registry := &telegramPhotoDownloaders
	registry.mu.Lock()
	quiescent := len(registry.retired) == 0
	for _, entry := range registry.entries {
		quiescent = quiescent && entry.inUse == 0
	}
	if !quiescent {
		registry.mu.Unlock()
		t.Fatal("Close fixture requires no pre-existing in-flight photo operations")
	}
	oldEntries, oldRetired := registry.entries, registry.retired
	registry.entries, registry.retired = nil, nil
	registry.mu.Unlock()
	oldManager, oldCron := mcpManager, cronService.Load()
	mcpManager = nil
	cronService.Store(nil)
	t.Cleanup(func() {
		closeTelegramPhotoDownloaders()
		registry.mu.Lock()
		registry.entries, registry.retired = oldEntries, oldRetired
		registry.mu.Unlock()
		mcpManager = oldManager
		cronService.Store(oldCron)
	})
}

func sessionCaptureToolDefinition() *schema.ToolInfo {
	params := map[string]*schema.ParameterInfo{
		"query": {Type: schema.Object, Required: true, Desc: "query object", SubParams: map[string]*schema.ParameterInfo{
			"tags": {Type: schema.Array, Required: true, ElemInfo: &schema.ParameterInfo{Type: schema.String, Enum: []string{"campus", "course"}}},
		}},
	}
	return &schema.ToolInfo{
		Name:        "search",
		Desc:        "tool definition",
		ParamsOneOf: schema.NewParamsOneOfByParams(params),
		Extra:       map[string]any{"provider": "test"},
	}
}

func sessionCaptureMultimodalInput(info *schema.ToolInfo) *schema.Message {
	imageURL, audioData, videoURL, fileData := "https://example.invalid/image", "AQID", "https://example.invalid/video", "AQID"
	return &schema.Message{Role: schema.User, Content: "multimodal input", UserInputMultiContent: []schema.MessageInputPart{
		{Type: schema.ChatMessagePartTypeImageURL, Image: &schema.MessageInputImage{MessagePartCommon: schema.MessagePartCommon{URL: &imageURL, MIMEType: "image/png"}, Detail: schema.ImageURLDetailHigh}},
		{Type: schema.ChatMessagePartTypeAudioURL, Audio: &schema.MessageInputAudio{MessagePartCommon: schema.MessagePartCommon{Base64Data: &audioData, MIMEType: "audio/wav"}}},
		{Type: schema.ChatMessagePartTypeVideoURL, Video: &schema.MessageInputVideo{MessagePartCommon: schema.MessagePartCommon{URL: &videoURL, MIMEType: "video/mp4"}}},
		{Type: schema.ChatMessagePartTypeFileURL, File: &schema.MessageInputFile{MessagePartCommon: schema.MessagePartCommon{Base64Data: &fileData, MIMEType: "application/pdf"}, Name: "doc.pdf"}},
		{Type: schema.ChatMessagePartTypeToolSearchResult, ToolSearchResult: &schema.ToolSearchResult{Tools: []*schema.ToolInfo{info}}},
	}}
}
