package agentv3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"csust-got/config"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
)

const (
	telegramSendDocumentMethod    = "sendDocument"
	sendFileDefaultMaxBytes       = int64(20 * 1024 * 1024)
	sendFileHardMaxBytes          = int64(50 * 1024 * 1024)
	sendFileDefaultMaxPerTurn     = 3
	sendFileMaxDisplayFilenameLen = 120
)

var (
	sendFileMaxBytesOverride   int64
	sendFileMaxPerTurnOverride int

	allowedSendTelegramFileExts = map[string]struct{}{
		".srt":            {},
		".vtt":            {},
		".ass":            {},
		".txt":            {},
		".md":             {},
		".csv":            {},
		".tsv":            {},
		".json":           {},
		".jsonl":          {},
		".yaml":           {},
		".yml":            {},
		".xml":            {},
		".log":            {},
		".pdf":            {},
		".zip":            {},
		".gz":             {},
		".tgz":            {},
		stageMediaPNGExt:  {},
		stageMediaJPGExt:  {},
		".jpeg":           {},
		stageMediaWebPExt: {},
	}

	errSendFileNoChat          = errors.New("current chat_id is unavailable")
	errSendFileInvalidPath     = errors.New("invalid workspace file path: must be a non-hidden ASCII path under /workspace/ with an allowed extension")
	errSendFileExtNotAllowed   = errors.New("file extension is not allowed for Telegram document sending")
	errSendFileInvalidFilename = errors.New("invalid display filename: must not contain path separators, '..', quotes, control characters, or disallowed extension")
	errSendFileCaptionTooLong  = errors.New("caption exceeds Telegram 1024-character limit")
	errSendFileTurnLimit       = errors.New("per-turn file send limit exceeded")
	errSendFileTooLarge        = errors.New("workspace file exceeds maximum allowed Telegram send size")
	errSendFileEmpty           = errors.New("workspace file is empty")
)

type sendTelegramFileTool struct{}

type sendTelegramFileArgs struct {
	Path     string `json:"path"`
	Filename string `json:"filename,omitempty"`
	Caption  string `json:"caption,omitempty"`
}

type sendTelegramFileResult struct {
	MessageID int    `json:"message_id"`
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	Path      string `json:"path"`
}

func (t *sendTelegramFileTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: agentV3ToolSendTelegramFile,
		Desc: "Safely send a file from the current chat's isolated /workspace to the current Telegram chat as a downloadable document (sendDocument). " +
			"Only non-hidden files under /workspace/ with allowed document/subtitle/data/archive/image extensions (.srt, .vtt, .ass, .txt, .md, .csv, .tsv, .json, .jsonl, .yaml, .yml, .xml, .log, .pdf, .zip, .gz, .tgz, .png, .jpg, .jpeg, .webp) are permitted. " +
			"Always use this tool (never workspace:// inside rich-message) when delivering downloadable files such as .srt subtitles or reports, and only tell the user the file was sent after receiving a successful message_id receipt.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			agentV3ToolPathField: {
				Type:     "string",
				Desc:     "Required non-hidden ASCII file path under /workspace/ (e.g. '/workspace/subtitles.srt'). Hidden segments starting with '.' are rejected.",
				Required: true,
			},
			agentV3ToolFilenameField: {
				Type: "string",
				Desc: "Optional display filename shown in Telegram (Unicode/Chinese supported, e.g. '密码学之危_世界周刊.srt'). Path separators and control characters are rejected.",
			},
			telegramFieldCaption: {
				Type: "string",
				Desc: "Optional Telegram document caption (at most 1024 characters).",
			},
		}),
	}, nil
}

func (t *sendTelegramFileTool) InvokableRun(ctx context.Context, argsJSON string, _ ...tool.Option) (string, error) {
	tc, err := requireAgentV3Runtime(ctx, agentV3ToolSendTelegramFile)
	if err != nil {
		return "", err
	}
	if tc.Bot == nil || strings.TrimSpace(tc.Bot.URL) == "" || strings.TrimSpace(tc.Bot.Token) == "" {
		return "", fmt.Errorf("%s: %w", agentV3ToolSendTelegramFile, errTelegramBotUnavailable)
	}
	if tc.ChatID == 0 {
		return "", fmt.Errorf("%s: %w", agentV3ToolSendTelegramFile, errSendFileNoChat)
	}

	var args sendTelegramFileArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", fmt.Errorf("%s: invalid arguments: %w", agentV3ToolSendTelegramFile, err)
	}

	cleanPath, sourceExt, err := validateSendTelegramFilePath(args.Path)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolSendTelegramFile, err)
	}

	displayFilename, err := sanitizeSendTelegramDisplayFilename(args.Filename, path.Base(cleanPath), sourceExt)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolSendTelegramFile, err)
	}

	caption := strings.TrimSpace(args.Caption)
	if caption != "" && utf8.RuneCountInString(caption) > telegramPhotoCaptionMaxRunes {
		return "", fmt.Errorf("%s: %w (max=%d)", agentV3ToolSendTelegramFile, errSendFileCaptionTooLong, telegramPhotoCaptionMaxRunes)
	}

	maxPerTurn := sendFileMaxPerTurn()
	if !tc.tryAcquireSendFileSlot(maxPerTurn) {
		return "", fmt.Errorf("%s: %w (max=%d)", agentV3ToolSendTelegramFile, errSendFileTurnLimit, maxPerTurn)
	}
	sentOK := false
	defer func() {
		if !sentOK {
			tc.releaseSendFileSlot()
		}
	}()

	maxBytes := sendFileMaxBytes()
	file, err := readWorkspaceFileFromRuntime(ctx, tc, cleanPath, maxBytes)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolSendTelegramFile, mapSendFileReadError(err, maxBytes))
	}

	fields := map[string]string{
		telegramFieldChatID: strconv.FormatInt(tc.ChatID, 10),
	}
	if tc.Message != nil && tc.Message.ThreadID != 0 {
		fields[telegramFieldMessageThreadID] = strconv.Itoa(tc.Message.ThreadID)
	}
	if tc.Message != nil && tc.Message.ID > 0 {
		replyJSON, marshalErr := json.Marshal(telegramReplyParameters{
			MessageID:                tc.Message.ID,
			AllowSendingWithoutReply: true,
		})
		if marshalErr != nil {
			return "", fmt.Errorf("%s: marshal reply_parameters: %w", agentV3ToolSendTelegramFile, marshalErr)
		}
		fields[telegramFieldReplyParameters] = string(replyJSON)
	}
	if caption != "" {
		fields[telegramFieldCaption] = caption
	}

	body, err := sendTelegramMultipartHTTP(ctx, tc.Bot, telegramSendDocumentMethod, fields, []telegramMultipartFile{{
		FieldName: contextMessageTypeDocument,
		FileName:  displayFilename,
		Data:      file.Data,
	}})
	if err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolSendTelegramFile, safeTelegramMediaError(err, tc.Bot))
	}

	msg, err := unwrapTelegramResult(body)
	if err != nil || msg == nil || msg.ID <= 0 {
		if err == nil {
			err = errTelegramRichMissingResult
		}
		return "", fmt.Errorf("%s: %w", agentV3ToolSendTelegramFile, err)
	}
	sentOK = true

	out := sendTelegramFileResult{
		MessageID: msg.ID,
		Filename:  displayFilename,
		SizeBytes: int64(len(file.Data)),
		SHA256:    file.SHA256,
		Path:      cleanPath,
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("%s: marshal result: %w", agentV3ToolSendTelegramFile, err)
	}
	return string(encoded), nil
}

func validateSendTelegramFilePath(raw string) (string, string, error) {
	clean, err := normalizeWorkspacePath(raw, false)
	if err != nil {
		return "", "", errSendFileInvalidPath
	}
	ext := strings.ToLower(path.Ext(clean))
	if _, ok := allowedSendTelegramFileExts[ext]; !ok {
		return "", "", errSendFileExtNotAllowed
	}
	return clean, ext, nil
}

func sanitizeSendTelegramDisplayFilename(raw, fallbackName, sourceExt string) (string, error) {
	if raw == "" {
		return fallbackName, nil
	}
	if !utf8.ValidString(raw) {
		return "", errSendFileInvalidFilename
	}
	for _, r := range raw {
		if unicode.IsControl(r) || r == '/' || r == '\\' || r == '"' {
			return "", errSendFileInvalidFilename
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return fallbackName, nil
	}
	if strings.Contains(trimmed, "..") || strings.HasPrefix(trimmed, ".") || strings.HasSuffix(trimmed, ".") {
		return "", errSendFileInvalidFilename
	}
	ext := strings.ToLower(path.Ext(trimmed))
	if ext == "" {
		trimmed += sourceExt
	} else if _, ok := allowedSendTelegramFileExts[ext]; !ok {
		return "", errSendFileInvalidFilename
	}
	if utf8.RuneCountInString(trimmed) > sendFileMaxDisplayFilenameLen {
		return "", errSendFileInvalidFilename
	}
	return trimmed, nil
}

func mapSendFileReadError(err error, maxBytes int64) error {
	switch {
	case errors.Is(err, errWorkspaceImageInvalidPath):
		return errSendFileInvalidPath
	case errors.Is(err, errWorkspaceImageEmpty):
		return errSendFileEmpty
	case errors.Is(err, errWorkspaceImageTooLarge):
		return fmt.Errorf("%w (max=%d)", errSendFileTooLarge, maxBytes)
	default:
		return err
	}
}

func sendFileMaxBytes() int64 {
	if sendFileMaxBytesOverride > 0 {
		return min(sendFileMaxBytesOverride, sendFileHardMaxBytes)
	}
	if config.BotConfig != nil && config.BotConfig.AgentV3 != nil {
		return config.BotConfig.AgentV3.RuntimeMaxSendFileBytes()
	}
	return sendFileDefaultMaxBytes
}

func sendFileMaxPerTurn() int {
	if sendFileMaxPerTurnOverride > 0 {
		return sendFileMaxPerTurnOverride
	}
	if config.BotConfig != nil && config.BotConfig.AgentV3 != nil {
		return config.BotConfig.AgentV3.RuntimeMaxSendFilesPerTurn()
	}
	return sendFileDefaultMaxPerTurn
}
