package agentv3

import (
	"context"
	"csust-got/config"
	"csust-got/orm"
	"csust-got/util"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const toolParamTypeArray = "array"

var (
	errUnknownTool             = errors.New("unknown built-in tool")
	errNoTurnContext           = errors.New("no turn context available")
	errInvalidMsgID            = errors.New("invalid message_id")
	errNoImageSource           = errors.New("either file_id or url must be provided")
	errBadHTTPStatus           = errors.New("unexpected HTTP status")
	errNegativeRecentSeconds   = errors.New("recent_seconds must be non-negative")
	errNegativeAfterMessageID  = errors.New("after_message_id must be non-negative")
	errNegativeBeforeMessageID = errors.New("before_message_id must be non-negative")
	errInvalidLimitFrom        = errors.New("limit_from must be \"latest\" or \"earliest\"")
	errTelegramBotUnavailable  = telegramBotUnavailableError{}

	progressResult = "ok. If your task is done, output a concise final answer now — do not make additional tool calls."
)

const (
	progressStatusSkipped = "skipped"
	progressModeReplace   = "replace"
)

func parseProgressStyle(s string) wholeTextType {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case string(wholeTextTypePlain):
		return wholeTextTypePlain
	case string(wholeTextTypeQuote):
		return wholeTextTypeQuote
	case "", string(wholeTextTypeCollapse):
		return wholeTextTypeCollapse
	default:
		return wholeTextTypeCollapse
	}
}

func updateProgressMessage(ctx context.Context, args updateProgressArgs, content string, style wholeTextType) string {
	tc := GetTurnContext(ctx)
	if tc == nil || tc.Config == nil || tc.Background || isSubAgent(ctx) || (content == "" && !args.hasStructuredProgress()) {
		return progressStatusSkipped
	}
	if tc.finalized.Load() {
		return "skipped (finalized)"
	}
	ps := tc.Config.Format.ProgressSummary
	if ps == nil || !ps.Enable {
		return "skipped (progress disabled)"
	}

	tc.editMu.Lock()
	defer tc.editMu.Unlock()

	content = tc.applyProgressUpdateLocked(args, content)
	if content == "" {
		return progressStatusSkipped
	}

	floor := getEditInterval(&tc.Config.Format)
	if !tc.ShouldAllowEdit(floor) {
		return "rate_limited"
	}

	outputFormat := tc.Config.Format.GetFormat()
	if outputFormat == "" {
		outputFormat = defaultOutputFormat
	}
	var formatted string
	if args.hasStructuredProgress() && len(tc.progressSteps) > 0 {
		displaySteps := make([]progressStep, len(tc.progressSteps))
		for i, step := range tc.progressSteps {
			displaySteps[i] = progressStep{
				Title:     maskDisplayURLs(step.Title),
				Completed: step.Completed,
				Details:   make([]string, len(step.Details)),
			}
			for j, detail := range step.Details {
				displaySteps[i].Details[j] = maskDisplayURLs(detail)
			}
		}
		formatted = formatProgressSteps(displaySteps, outputFormat, style)
	} else {
		var buf strings.Builder
		formatText(&buf, maskDisplayURLs(content), outputFormat, style)
		formatted = buf.String()
	}
	if formatted == "" {
		return progressStatusSkipped
	}

	parseMode := GetParseMode(&tc.Config.Format)
	opts := &tb.SendOptions{ParseMode: parseMode, DisableWebPagePreview: true}

	if tc.progressMsg == nil {
		msg, err := util.SendMessageWithError(&tb.Chat{ID: tc.ChatID}, util.RawTgText(formatted), opts)
		if err != nil {
			zap.L().Debug("agentv3: failed to send progress message", zap.Error(err))
			return "send_failed"
		}
		RecordProcessMessage(tc.Bot, msg, tc.Message)
		tc.progressMsg = msg
		tc.MarkEdited()
		tc.MarkPlaceholderOverwritten()
		return "ok"
	}

	_, err := util.EditMessageWithError(tc.progressMsg, util.RawTgText(formatted), opts)
	if err != nil {
		zap.L().Debug("agentv3: failed to edit progress message", zap.Error(err))
	} else {
		tc.MarkEdited()
		tc.MarkPlaceholderOverwritten()
	}
	return "ok"
}

// modelConfigurable is implemented by tools that support a model override.
// If a tool implements this interface and a matching entry exists in ToolModels,
// BuildBuiltinTools will inject the model config at creation time.
type modelConfigurable interface {
	SetModelConfig(m *config.Model)
}

// ---- Tool Registry ----

// builtinToolFactories maps tool names to factory functions.
// Each factory creates a tool.InvokableTool instance.
var builtinToolFactories = map[string]func() tool.InvokableTool{
	agentV3ToolDelegate:           func() tool.InvokableTool { return &cronTool{} },
	agentV3ToolCronTasks:          func() tool.InvokableTool { return &cronTool{manage: true} },
	contextToolName:               func() tool.InvokableTool { return &getContextTool{} },
	"get_image":                   func() tool.InvokableTool { return &getImageTool{} },
	"get_message":                 func() tool.InvokableTool { return &getMessageTool{} },
	"analyze_image":               func() tool.InvokableTool { return &analyzeImageTool{} },
	agentV3ToolUpdateProgress:     func() tool.InvokableTool { return &updateProgressTool{} },
	agentV3ToolStageTelegramMedia: func() tool.InvokableTool { return &stageTelegramMediaTool{} },
	agentV3ToolSendTelegramFile:   func() tool.InvokableTool { return &sendTelegramFileTool{} },
}

// BuildBuiltinTools creates tool instances from a list of tool names.
// toolModels provides optional per-tool model overrides (may be nil).
func BuildBuiltinTools(names []string, toolModels map[string]*config.Model) ([]tool.BaseTool, error) {
	var tools []tool.BaseTool
	for _, name := range names {
		factory, ok := builtinToolFactories[name]
		if !ok {
			return nil, fmt.Errorf("%w: %s", errUnknownTool, name)
		}
		t := factory()
		// Inject model config if tool supports it and config exists
		if mc, ok := t.(modelConfigurable); ok && toolModels != nil {
			if m, exists := toolModels[name]; exists {
				mc.SetModelConfig(m)
			}
		}
		tools = append(tools, t)
	}
	return tools, nil
}

// ---- get_context Tool ----

type getContextTool struct{}

type getContextArgs struct {
	Limit           int     `json:"limit,omitempty"`
	RecentSeconds   *int64  `json:"recent_seconds,omitempty"`
	AfterMessageID  *int    `json:"after_message_id,omitempty"`
	BeforeMessageID *int    `json:"before_message_id,omitempty"`
	LimitFrom       *string `json:"limit_from,omitempty"`
}

func (args getContextArgs) hasAdvancedFilters() bool {
	return args.RecentSeconds != nil || args.AfterMessageID != nil || args.BeforeMessageID != nil || args.LimitFrom != nil
}

func (args getContextArgs) validateAdvancedFilters() (string, error) {
	if args.RecentSeconds != nil && *args.RecentSeconds < 0 {
		return "", errNegativeRecentSeconds
	}
	if args.AfterMessageID != nil && *args.AfterMessageID < 0 {
		return "", errNegativeAfterMessageID
	}
	if args.BeforeMessageID != nil && *args.BeforeMessageID < 0 {
		return "", errNegativeBeforeMessageID
	}
	if args.LimitFrom == nil {
		return contextLimitLatest, nil
	}
	if *args.LimitFrom != contextLimitLatest && *args.LimitFrom != contextLimitEarliest {
		return "", errInvalidLimitFrom
	}
	return *args.LimitFrom, nil
}

func (t *getContextTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: contextToolName,
		Desc: "Retrieve conversation history from the current chat. " +
			"PROACTIVELY call this tool when you need more context to understand a user's question, " +
			"especially for follow-up questions, references to earlier messages, or when the user says " +
			"\"above\", \"earlier\", \"just now\", etc. " +
			"Returns XML history with RFC3339 +08:00 timestamps and coverage/continuation metadata, within 12000 UTF-8 bytes. " +
			"Cache scans cover at most 1000 stream snapshots, not complete chat history; continuity is not guaranteed. " +
			"Without advanced filters, reply-chain-first selection is preserved. For adjacent older history use before_message_id=min returned ID with latest; " +
			"for newer history use after_message_id=max returned ID with earliest, retaining the other bound and time filter. recent_seconds is a moving window.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"limit": {
				Type: "integer",
				Desc: "Maximum number of messages to retrieve. Default: 10, Max: 50",
			},
			"recent_seconds": {
				Type: "integer",
				Desc: "Non-negative age window in seconds. Values greater than zero keep messages whose timestamp is at least now minus this value.",
			},
			"after_message_id": {
				Type: "integer",
				Desc: "Exclusive lower message ID bound.",
			},
			"before_message_id": {
				Type: "integer",
				Desc: "Exclusive upper message ID bound.",
			},
			"limit_from": {
				Type: "string",
				Desc: "Which end to apply limit and byte budget from: latest (default) or earliest. Filters are intersected first; output remains chronological. earliest selects the oldest end of the readable window, NOT the page immediately before a before_message_id cursor.",
			},
		}),
	}, nil
}

func (t *getContextTool) InvokableRun(ctx context.Context, argsJSON string, _ ...tool.Option) (string, error) {
	tc := GetTurnContext(ctx)
	if tc == nil {
		return "", fmt.Errorf("get_context: %w", errNoTurnContext)
	}

	var args getContextArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", fmt.Errorf("get_context: invalid arguments: %w", err)
	}

	limit := args.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}

	query := contextQuery{
		RecentSeconds: args.RecentSeconds, AfterMessageID: args.AfterMessageID,
		BeforeMessageID: args.BeforeMessageID, Limit: limit, LimitFrom: contextLimitLatest,
	}
	result := contextQueryResult{Selection: "reply_chain_first", CandidateScope: "default_selection_only"}
	var err error
	if args.hasAdvancedFilters() {
		limitFrom, validationErr := args.validateAdvancedFilters()
		if validationErr != nil {
			return "", fmt.Errorf("get_context: %w", validationErr)
		}
		query.LimitFrom = limitFrom
		result, err = getFilteredMessageContext(ctx, tc.Bot, tc.Message, query)
	} else {
		result.Messages, err = getMessageContext(ctx, tc.Bot, tc.Message, limit)
	}
	if err != nil {
		return "", fmt.Errorf("get_context: failed to get message context: %w", err)
	}

	return formatContextToolOutput(result, query), nil
}

// ---- get_image Tool ----

type getImageTool struct{}

type getImageArgs struct {
	FileID string `json:"file_id"`       // Telegram file ID
	URL    string `json:"url,omitempty"` // Alternative: direct URL
}

func (t *getImageTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: "get_image",
		Desc: "Download and retrieve an image from Telegram by file_id. " +
			"Returns the image as base64-encoded data that can be analyzed by vision models. " +
			"Use this when a message references an image that needs to be examined.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			agentV3FieldFileID: {
				Type:     "string",
				Desc:     "Telegram file ID of the image to retrieve",
				Required: true,
			},
			"url": {
				Type: "string",
				Desc: "Alternative: direct URL to download the image from",
			},
		}),
	}, nil
}

func (t *getImageTool) InvokableRun(ctx context.Context, argsJSON string, _ ...tool.Option) (string, error) {
	tc := GetTurnContext(ctx)
	if tc == nil {
		return "", fmt.Errorf("get_image: %w", errNoTurnContext)
	}
	var args getImageArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", fmt.Errorf("get_image: invalid arguments: %w", err)
	}

	return downloadImage(ctx, tc, args.FileID, args.URL)
}

// ---- analyze_image Tool ----

type analyzeImageTool struct {
	modelCfg *config.Model // optional: override model for vision calls
}

type analyzeImageArgs struct {
	FileID         string   `json:"file_id,omitempty"`         // Telegram file ID
	URL            string   `json:"url,omitempty"`             // Alternative: direct URL
	WorkspacePaths []string `json:"workspace_paths,omitempty"` // Alternative: 1-8 local /workspace/... image paths
	Labels         []string `json:"labels,omitempty"`          // Optional per-image labels (e.g. timestamps) matching workspace_paths
	Query          string   `json:"query,omitempty"`           // What to analyze about the image(s)
}

func (t *analyzeImageTool) SetModelConfig(m *config.Model) {
	t.modelCfg = m
}
func (t *analyzeImageTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: "analyze_image",
		Desc: "Analyze one or more images using vision capabilities and return a structured text description or answer. " +
			"Supports three input sources: (1) Telegram file_id, (2) public http/https url, or " +
			"(3) workspace_paths (up to 8 local .jpg/.jpeg/.png/.webp files under /workspace/, e.g. extracted video keyframes). " +
			"Provide a specific query (and optional labels such as timestamps for workspace_paths) to focus the analysis.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			agentV3FieldFileID: {
				Type: "string",
				Desc: "Telegram file ID of a single image to analyze",
			},
			"url": {
				Type: "string",
				Desc: "Alternative: direct public http/https URL of a single image to analyze",
			},
			"workspace_paths": {
				Type: toolParamTypeArray,
				ElemInfo: &schema.ParameterInfo{
					Type: "string",
				},
				Desc: "Alternative: 1 to 8 image file paths under /workspace/ (only .jpg/.jpeg/.png/.webp, <= 2 MiB each, <= 10 MiB total)",
			},
			"labels": {
				Type: toolParamTypeArray,
				ElemInfo: &schema.ParameterInfo{
					Type: "string",
				},
				Desc: "Optional labels matching workspace_paths (e.g. timestamps like '00:15 架构图'); defaults to each filename",
			},
			"query": {
				Type: "string",
				Desc: "Specific question about the image(s), e.g. '按时间点总结这些视频关键帧中的文字、图表和核心画面' Default: describe the image(s)",
			},
		}),
	}, nil
}

func (t *analyzeImageTool) InvokableRun(ctx context.Context, argsJSON string, _ ...tool.Option) (string, error) {
	tc := GetTurnContext(ctx)
	if tc == nil {
		return "", fmt.Errorf("analyze_image: %w", errNoTurnContext)
	}

	var args analyzeImageArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "当前图片分析参数无效。请提供 Telegram 图片的 file_id、可直接访问的图片 url，或 /workspace/ 下的本地图片路径数组 workspace_paths。", nil
	}

	images, err := resolveAnalyzeImageInputs(ctx, tc, args)
	if err != nil {
		if msg, ok := recoverableImageToolMessage(err); ok {
			return msg, nil
		}
		return "", fmt.Errorf("analyze_image: %w", err)
	}

	// Use tool-specific model if configured, otherwise fallback to chat's model
	modelCfg := t.modelCfg
	if modelCfg == nil && tc.Config != nil {
		modelCfg = tc.Config.Model
	}
	if modelCfg == nil {
		return "", fmt.Errorf("analyze_image: %w", errModelConfigNil)
	}
	visionModel, err := buildModel(ctx, modelCfg)
	if err != nil {
		return "", fmt.Errorf("analyze_image: failed to build vision model: %w", err)
	}

	// Prepare query
	query := strings.TrimSpace(args.Query)
	if query == "" {
		if len(images) > 1 {
			query = "请按顺序逐张描述这些图片中的关键文字、图表和画面内容。"
		} else {
			query = "请描述这张图片的内容。"
		}
	}

	// Build multimodal messages and call vision model
	base64Raw := modelCfg.Features.ImageBase64Raw
	messages := BuildMessagesForSubAgentWithImages("", query, images, base64Raw)
	result, err := visionModel.Generate(ctx, messages)
	if err != nil {
		return "", fmt.Errorf("analyze_image: vision model call failed: %w", err)
	}

	return result.Content, nil
}

func resolveAnalyzeImageInputs(ctx context.Context, tc *TurnContext, args analyzeImageArgs) ([]subAgentImageInput, error) {
	if len(args.WorkspacePaths) > 0 {
		files, err := readWorkspaceImagesFromRuntime(
			ctx,
			tc,
			args.WorkspacePaths,
			analyzeImageMaxWorkspaceFiles,
			analyzeImageMaxSingleBytes,
			analyzeImageMaxTotalBytes,
		)
		if err != nil {
			return nil, err
		}
		images := make([]subAgentImageInput, 0, len(files))
		for i, f := range files {
			label := f.Name
			if i < len(args.Labels) && strings.TrimSpace(args.Labels[i]) != "" {
				label = strings.TrimSpace(args.Labels[i])
			}
			images = append(images, subAgentImageInput{
				Label:   label,
				DataURI: f.DataURI(),
			})
		}
		return images, nil
	}

	imageData, err := downloadImage(ctx, tc, args.FileID, args.URL)
	if err != nil {
		return nil, err
	}
	return []subAgentImageInput{{DataURI: imageData}}, nil
}

// ---- Image Download Helper ----

// downloadImage downloads an image from Telegram file ID or URL, returns base64 data URI.
func downloadImage(ctx context.Context, tc *TurnContext, fileID, imageURL string) (string, error) {
	var data []byte
	var mimeType string
	switch {
	case fileID != "":
		filePath, err := telegramFilePath(ctx, tc, fileID)
		if err != nil {
			return "", fmt.Errorf("failed to get file info: %w", err)
		}
		requestURL := strings.TrimRight(tc.Bot.URL, "/") + "/file/bot" + tc.Bot.Token + "/" + strings.TrimLeft(filePath, "/")
		resp, err := doAgentHTTPRequest(ctx, http.MethodGet, requestURL, nil)
		if err != nil {
			return "", fmt.Errorf("failed to download file: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("%w: %d", errBadHTTPStatus, resp.StatusCode)
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024)) // 10MB limit
		if err != nil {
			return "", fmt.Errorf("failed to read file data: %w", err)
		}
		mimeType = stageMediaPhotoMIME // Telegram typically serves JPEG
	case imageURL != "":
		resp, err := fetchPublicImageURL(ctx, imageURL)
		if err != nil {
			return "", fmt.Errorf("failed to fetch URL: %w", err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return "", fmt.Errorf("%w: %d", errBadHTTPStatus, resp.StatusCode)
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
		if err != nil {
			return "", fmt.Errorf("failed to read URL data: %w", err)
		}
		mimeType = resp.Header.Get("Content-Type")
		if mimeType == "" {
			mimeType = stageMediaPhotoMIME
		}
	default:
		return "", errNoImageSource
	}
	encoded := base64.StdEncoding.EncodeToString(data)
	return fmt.Sprintf("data:%s;base64,%s", mimeType, encoded), nil
}

func telegramFilePath(ctx context.Context, tc *TurnContext, fileID string) (string, error) {
	if tc == nil || tc.Bot == nil || tc.Bot.URL == "" || tc.Bot.Token == "" {
		return "", errTelegramBotUnavailable
	}
	payload, err := json.Marshal(map[string]string{agentV3FieldFileID: fileID})
	if err != nil {
		return "", err
	}
	requestURL := strings.TrimRight(tc.Bot.URL, "/") + "/bot" + tc.Bot.Token + "/getFile"
	resp, err := doAgentHTTPRequest(ctx, http.MethodPost, requestURL, strings.NewReader(string(payload)))
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", telegramUnexpectedStatusError{statusCode: resp.StatusCode}
	}
	var result struct {
		OK          bool   `json:"ok"`
		Description string `json:"description"`
		Result      struct {
			FilePath string `json:"file_path"`
		} `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1024*1024)).Decode(&result); err != nil {
		return "", err
	}
	if !result.OK || result.Result.FilePath == "" {
		return "", telegramBadRequestError{description: result.Description}
	}
	return result.Result.FilePath, nil
}

type telegramUnexpectedStatusError struct {
	statusCode int
}

func (e telegramUnexpectedStatusError) Error() string {
	return fmt.Sprintf("telegram: unexpected status %d", e.statusCode)
}

type telegramBotUnavailableError struct{}

func (telegramBotUnavailableError) Error() string {
	return "Telegram bot is unavailable"
}

type telegramBadRequestError struct {
	description string
}

func (e telegramBadRequestError) Error() string {
	return "telegram: bad request: " + e.description
}

func doAgentHTTPRequest(ctx context.Context, method, requestURL string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, requestURL, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := http.DefaultClient
	if config.BotConfig != nil && config.BotConfig.Proxy != "" {
		proxyURL, err := url.Parse(config.BotConfig.Proxy)
		if err != nil {
			return nil, err
		}
		transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		defer transport.CloseIdleConnections()
		client = &http.Client{Transport: transport}
	}
	return client.Do(req)
}

func recoverableImageToolMessage(err error) (string, bool) {
	switch {
	case err == nil:
		return "", false
	case errors.Is(err, errNoImageSource):
		return "当前消息里没有可分析的图片。请直接发送图片、回复一张图片，或提供一个可直接访问的图片 URL。", true
	case errors.Is(err, errBadHTTPStatus):
		return "图片 URL 当前不可访问，或者返回的不是可下载的图片内容。请换一个可直接访问的图片链接再试。", true
	case isImageURLPolicyError(err):
		return "图片 URL 不被允许：只支持指向公网地址的 http/https 图片链接（80/443 端口），不能是内网、本机或保留地址。", true
	case isTelegramImageUnavailableError(err):
		return "当前引用的 Telegram 图片不可用：可能没有真实图片附件，或者 file_id 已失效。请让用户直接发送/回复图片后再试。", true
	case errors.Is(err, errWorkspaceImageInvalidPath):
		return "工作区图片路径不合法：仅允许 /workspace/ 下的 ASCII 安全路径，且扩展名必须为 .jpg/.jpeg/.png/.webp（禁止 .. 与符号链接逃逸）。", true
	case errors.Is(err, errWorkspaceImageTooMany):
		return "单次分析的工作区图片数量过多：最多支持 " + strconv.Itoa(analyzeImageMaxWorkspaceFiles) + " 张，请减少张数或改用缩略接触表后重试。", true
	case errors.Is(err, errWorkspaceImageEmpty):
		return "工作区图片文件为空，无法分析。", true
	case errors.Is(err, errWorkspaceImageTooLarge):
		return "工作区单张图片超过大小上限（最大 2 MiB），请压缩尺寸后重试。", true
	case errors.Is(err, errWorkspaceImageTotalTooLarge):
		return "工作区多张图片总大小超过上限（最大 10 MiB），请减少张数或压缩后重试。", true
	case errors.Is(err, errWorkspaceImageInvalidFormat):
		return "工作区文件不是有效的 JPEG/PNG/WebP 图片，请确认文件路径正确。", true
	case errors.Is(err, errWorkspaceImageReadFailed), errors.Is(err, errWorkspaceImageTruncated), errors.Is(err, errWorkspaceImageIntegrity):
		return "无法从当前聊天工作区读取该图片文件（可能文件不存在或读取被中断）。请先确认文件已落盘到 /workspace/ 后再试。", true
	default:
		return "", false
	}
}

func isImageURLPolicyError(err error) bool {
	for _, target := range []error{errImageURLScheme, errImageURLHost, errImageURLPort, errImageURLResolve, errImageURLNotPublic, errImageURLRedirects, errImageURLDialTarget} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func isTelegramImageUnavailableError(err error) bool {
	if err == nil {
		return false
	}

	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "wrong file_id") ||
		strings.Contains(msg, "file is temporarily unavailable") ||
		(strings.Contains(msg, "telegram: bad request") && strings.Contains(msg, "file_id"))
}

// ---- update_progress Tool ----

type updateProgressTool struct{}

type updateProgressArgs struct {
	Content string   `json:"content,omitempty"`
	Step    string   `json:"step,omitempty"`
	Detail  string   `json:"detail,omitempty"`
	Details []string `json:"details,omitempty"`
	Mode    string   `json:"mode,omitempty"`
	Style   string   `json:"style,omitempty"`
}

func (a updateProgressArgs) hasStructuredProgress() bool {
	mode := strings.ToLower(strings.TrimSpace(a.Mode))
	return strings.TrimSpace(a.Step) != "" || strings.TrimSpace(a.Detail) != "" ||
		len(a.Details) > 0 || mode == progressModeReplace
}

func (tc *TurnContext) applyProgressUpdateLocked(args updateProgressArgs, content string) string {
	if !args.hasStructuredProgress() {
		tc.progressSteps = nil
		return content
	}

	mode := strings.ToLower(strings.TrimSpace(args.Mode))
	stepTitle := cleanProgressLine(args.Step)
	details := normalizeProgressDetails(args.Detail, args.Details)
	if mode == progressModeReplace && stepTitle == "" {
		tc.progressSteps = nil
		return content
	}
	if stepTitle == "" {
		if len(tc.progressSteps) == 0 || len(details) == 0 {
			return content
		}
		current := &tc.progressSteps[len(tc.progressSteps)-1]
		current.Details = details
		return renderProgressSteps(tc.progressSteps)
	}

	switch {
	case mode == progressModeReplace || len(tc.progressSteps) == 0:
		tc.progressSteps = []progressStep{{Title: stepTitle, Details: details}}
	default:
		current := &tc.progressSteps[len(tc.progressSteps)-1]
		if current.Title == stepTitle {
			if len(details) > 0 {
				current.Details = details
			}
			current.Completed = false
		} else {
			current.Completed = true
			tc.progressSteps = append(tc.progressSteps, progressStep{Title: stepTitle, Details: details})
		}
	}

	return renderProgressSteps(tc.progressSteps)
}

func normalizeProgressDetails(detail string, details []string) []string {
	out := make([]string, 0, len(details)+1)
	if line := cleanProgressLine(detail); line != "" {
		out = append(out, line)
	}
	for _, d := range details {
		if line := cleanProgressLine(d); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func cleanProgressLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func renderProgressSteps(steps []progressStep) string {
	var buf strings.Builder
	for _, step := range steps {
		if step.Title == "" {
			continue
		}
		if buf.Len() > 0 {
			buf.WriteByte('\n')
		}
		if step.Completed {
			buf.WriteString("• ")
			buf.WriteString(step.Title)
			continue
		}
		buf.WriteString("○ ")
		buf.WriteString(step.Title)
		for _, detail := range step.Details {
			buf.WriteString("\n  ")
			buf.WriteString(detail)
		}
	}
	return buf.String()
}

func formatProgressSteps(steps []progressStep, format string, style wholeTextType) string {
	switch format {
	case outputFormatHTML:
		return formatHTMLProgressSteps(steps, style)
	default:
		return formatMarkdownProgressSteps(steps, style)
	}
}

func formatMarkdownProgressSteps(steps []progressStep, style wholeTextType) string {
	lines := make([]string, 0, len(steps)*2)
	for _, step := range steps {
		if step.Title == "" {
			continue
		}
		if step.Completed {
			lines = append(lines, "• "+util.EscapeTgMDv2ReservedChars(step.Title))
			continue
		}
		lines = append(lines, "○ *"+util.EscapeTgMDv2ReservedChars(step.Title)+"*")
		for _, detail := range step.Details {
			lines = append(lines, "  `"+escapeMarkdownCode(detail)+"`")
		}
	}
	return wrapFormattedProgressLines(lines, style, "markdown")
}

func formatHTMLProgressSteps(steps []progressStep, style wholeTextType) string {
	lines := make([]string, 0, len(steps)*2)
	for _, step := range steps {
		if step.Title == "" {
			continue
		}
		if step.Completed {
			lines = append(lines, "• "+util.EscapeTgHTMLReservedChars(step.Title))
			continue
		}
		lines = append(lines, "○ <b>"+util.EscapeTgHTMLReservedChars(step.Title)+"</b>")
		for _, detail := range step.Details {
			lines = append(lines, "  <code>"+util.EscapeTgHTMLReservedChars(detail)+"</code>")
		}
	}
	return wrapFormattedProgressLines(lines, style, "html")
}

func wrapFormattedProgressLines(lines []string, style wholeTextType, format string) string {
	if len(lines) == 0 {
		return ""
	}
	body := strings.Join(lines, "\n")
	switch format {
	case outputFormatHTML:
		switch style {
		case wholeTextTypeCollapse:
			return "<blockquote expandable>" + body + "</blockquote>"
		case wholeTextTypeQuote:
			return "<blockquote>" + body + "</blockquote>"
		default:
			return body
		}
	default:
		switch style {
		case wholeTextTypeCollapse:
			return "**>" + strings.Join(lines, "\n>") + "\n>||\n"
		case wholeTextTypeQuote:
			return ">" + strings.Join(lines, "\n>") + "\n"
		default:
			return body
		}
	}
}

func escapeMarkdownCode(s string) string {
	return strings.NewReplacer("\\", "\\\\", "`", "\\`").Replace(s)
}

func (t *updateProgressTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: agentV3ToolUpdateProgress,
		Desc: "Send or update an INTERMEDIATE progress/status note to the user during multi-step tasks " +
			"using a step -> details structure. Keep the big step stable and update only detail lines while working; " +
			"start a new step by changing the step title when moving to the next phase. " +
			"Only use mode='replace' when you must overwrite all displayed progress. " +
			"The note appears in a dedicated collapsed quote message, separate from your final answer. " +
			"Do NOT use this to deliver final results — just output your final answer as plain text when done. " +
			"Legacy content-only calls still replace the current progress note.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"content": {
				Type: "string",
				Desc: "Legacy full progress text. If used without step/detail fields, it replaces the whole progress note.",
			},
			"step": {
				Type: "string",
				Desc: "Current big step title, e.g. '搜索信息第二轮'. Same step updates details; a different step appends a new step and marks the previous one completed.",
			},
			"detail": {
				Type: "string",
				Desc: "Current detail under the step, e.g. '调用 xxx 工具查看 xxx 网站'. Replaces the current step detail by default.",
			},
			"details": {
				Type:     toolParamTypeArray,
				ElemInfo: &schema.ParameterInfo{Type: "string"},
				Desc:     "Multiple detail lines under the current step. Replaces current details by default.",
			},
			"mode": {
				Type: "string",
				Desc: "Optional. Only 'replace' is supported for model use and resets all steps; omit otherwise. The framework decides same-step updates vs new-step appends from the step title.",
			},
			"style": {
				Type: "string",
				Desc: "Display style. One of: 'collapse' (expandable quote, default), 'quote' (plain quote), 'plain' (no wrapping).",
			},
		}),
	}, nil
}

func (t *updateProgressTool) InvokableRun(ctx context.Context, argsJSON string, _ ...tool.Option) (string, error) {
	tc := GetTurnContext(ctx)
	if tc == nil {
		return "", fmt.Errorf("update_progress: %w", errNoTurnContext)
	}
	if tc.Background {
		return "skipped (background results are delivered by the cron outbox)", nil
	}
	if isSubAgent(ctx) {
		return progressStatusSkipped, nil
	}

	if tc.finalized.Load() {
		return "skipped (finalized)", nil
	}

	var args updateProgressArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", fmt.Errorf("update_progress: invalid arguments: %w", err)
	}
	if args.Content == "" && !args.hasStructuredProgress() {
		return "skipped (empty)", nil
	}

	displayText := args.Content
	if displayText != "" && !args.hasStructuredProgress() {
		if psCfg := tc.Config.Format.ProgressSummary; psCfg != nil && psCfg.Model != nil {
			summaryModel, err := tc.GetOrBuildProgressModel(ctx)
			if err != nil {
				zap.L().Warn("update_progress: failed to build progress model, using raw content", zap.Error(err))
			} else if summaryModel != nil {
				sysPrompt := string(psCfg.Prompt)
				if sysPrompt == "" {
					sysPrompt = "你是一个进度总结助手。根据以下内容，生成简洁的进度摘要。"
				}
				messages := []*schema.Message{
					{Role: schema.System, Content: sysPrompt},
					{Role: schema.User, Content: args.Content},
				}
				result, err := summaryModel.Generate(ctx, messages)
				if err != nil {
					zap.L().Warn("update_progress: summary model call failed, using raw content", zap.Error(err))
				} else {
					displayText = result.Content
				}
			}
		}
	}

	style := parseProgressStyle(args.Style)
	status := updateProgressMessage(ctx, args, displayText, style)
	switch status {
	case "rate_limited":
		return "rate_limited: progress message not shown this time. Continue your work; do not call update_progress again until you have substantive new progress.", nil
	case "ok":
		return progressResult, nil
	default:
		return status, nil
	}
}

// ---- get_message Tool ----

type getMessageTool struct{}

type getMessageArgs struct {
	MessageID int `json:"message_id"` // Telegram message ID
}

func (t *getMessageTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: "get_message",
		Desc: "Retrieve the full content of a specific message by its ID in the current chat. " +
			"Useful for getting details about a referenced or replied-to message.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			"message_id": {
				Type:     "integer",
				Desc:     "The Telegram message ID to retrieve",
				Required: true,
			},
		}),
	}, nil
}

func (t *getMessageTool) InvokableRun(ctx context.Context, argsJSON string, _ ...tool.Option) (string, error) {
	tc := GetTurnContext(ctx)
	if tc == nil {
		return "", fmt.Errorf("get_message: %w", errNoTurnContext)
	}

	var args getMessageArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", fmt.Errorf("get_message: invalid arguments: %w", err)
	}

	if args.MessageID <= 0 {
		return "", fmt.Errorf("get_message: %w", errInvalidMsgID)
	}

	// Try direct Redis lookup first
	msg, err := orm.GetMessage(tc.ChatID, args.MessageID)
	if err == nil && msg != nil {
		return FormatSingleTbMessage(msg, "message"), nil
	}

	// Fallback: search recent context for the message
	contextMsgs, err := GetMessageContext(tc.Bot, tc.Message, 50)
	if err != nil {
		zap.L().Warn("get_message: failed to get context", zap.Error(err))
		return fmt.Sprintf("Could not retrieve message %d.", args.MessageID), nil
	}

	for _, m := range contextMsgs {
		if m.ID == args.MessageID {
			return FormatContextMessagesWithXml([]*ContextMessage{m}), nil
		}
	}
	return fmt.Sprintf("Message %d not found in recent context.", args.MessageID), nil
}
