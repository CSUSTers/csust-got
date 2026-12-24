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
	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

const (
	telegramSendDocumentMethod    = "sendDocument"
	telegramSendAudioMethod       = "sendAudio"
	telegramSendVideoMethod       = "sendVideo"
	sendFileModeAuto              = "auto"
	sendFileFieldSendAs           = "send_as"
	sendFileDefaultMaxBytes       = int64(20 * 1024 * 1024)
	sendFileHardMaxBytes          = int64(50 * 1024 * 1024)
	sendFileDefaultMaxPerTurn     = 3
	sendFileMaxDisplayFilenameLen = 120
)

var (
	sendFileMaxBytesOverride   int64
	sendFileMaxPerTurnOverride int

	sendTelegramAudioExts = map[string]struct{}{
		stageMediaMP3Ext: {},
		stageMediaM4AExt: {},
		stageMediaOGGExt: {},
		".opus":          {},
		".wav":           {},
		".flac":          {},
		".aac":           {},
	}

	sendTelegramVideoExts = map[string]struct{}{
		stageMediaMP4Ext:  {},
		".mov":            {},
		stageMediaWebMExt: {},
		".mkv":            {},
	}

	sendTelegramDocExts = map[string]struct{}{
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
)

const (
	errSendFileNoChat          safeDomainError = "current chat_id is unavailable"
	errSendFileInvalidPath     safeDomainError = "invalid workspace file path: must be a non-hidden ASCII path under /workspace/ with an allowed extension"
	errSendFileExtNotAllowed   safeDomainError = "file extension is not allowed for Telegram file sending"
	errSendFileInvalidFilename safeDomainError = "invalid display filename: must not contain path separators, '..', quotes, control characters, or disallowed extension"
	errSendFileInvalidSendAs   safeDomainError = "invalid send_as: must be one of auto, document, audio, or video"
	errSendFileSendAsMismatch  safeDomainError = "send_as mode does not match the file extension"
	errSendFileCaptionTooLong  safeDomainError = "caption exceeds Telegram 1024-character limit"
	errSendFileTurnLimit       safeDomainError = "per-turn file send limit exceeded"
	errSendFileTooLarge        safeDomainError = "workspace file exceeds maximum allowed Telegram send size"
	errSendFileEmpty           safeDomainError = "workspace file is empty"
)

type sendTelegramFileTool struct{}

type sendTelegramFileArgs struct {
	Path     string `json:"path"`
	Filename string `json:"filename,omitempty"`
	Caption  string `json:"caption,omitempty"`
	SendAs   string `json:"send_as,omitempty"`
}

type sendTelegramFileResult struct {
	MessageID int    `json:"message_id"`
	Method    string `json:"method"`
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	SHA256    string `json:"sha256"`
	Path      string `json:"path"`
}

func (t *sendTelegramFileTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: agentV3ToolSendTelegramFile,
		Desc: "Safely stream and send a file from the current chat's isolated /workspace to the current Telegram chat (sendDocument, sendAudio, or sendVideo). " +
			"Only non-hidden files under /workspace/ with allowed subtitle/document/data/archive/image/audio/video extensions " +
			"(.srt, .vtt, .ass, .txt, .md, .csv, .tsv, .json, .jsonl, .yaml, .yml, .xml, .log, .pdf, .zip, .gz, .tgz, .png, .jpg, .jpeg, .webp, .mp3, .m4a, .ogg, .opus, .wav, .flac, .aac, .mp4, .mov, .webm, .mkv) are permitted. " +
			"Always use this tool (never workspace:// inside rich-message) when delivering downloadable files, audio, or video, and only tell the user the file was sent after receiving a successful message_id receipt.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			agentV3ToolPathField: {
				Type:     "string",
				Desc:     "Required non-hidden ASCII file path under /workspace/ (e.g. '/workspace/subtitles.srt' or '/workspace/media_downloads/clip.mp4'). Hidden segments starting with '.' are rejected.",
				Required: true,
			},
			agentV3ToolFilenameField: {
				Type: "string",
				Desc: "Optional display filename shown in Telegram (Unicode/Chinese supported, e.g. '密码学之危_世界周刊.srt'). Path separators and control characters are rejected.",
			},
			telegramFieldCaption: {
				Type: "string",
				Desc: "Optional Telegram caption (at most 1024 characters).",
			},
			sendFileFieldSendAs: {
				Type: "string",
				Desc: "Optional Telegram delivery mode: 'auto' (default: .mp4 -> sendVideo with supports_streaming, .mp3/.m4a -> sendAudio, others -> sendDocument, with automatic fallback to sendDocument), 'document' (always sendDocument without compression), 'audio' (sendAudio for audio files), or 'video' (sendVideo for video files).",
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

	method, fieldName, canFallbackToDoc, err := resolveSendTelegramMethod(args.SendAs, sourceExt)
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
	usedMethod := method
	msg, streamRes, sendErr := sendTelegramWorkspaceFileAttempt(ctx, tc, cleanPath, displayFilename, caption, method, fieldName, maxBytes)
	if sendErr != nil && canFallbackToDoc && shouldFallbackSendFileToDocument(sendErr) {
		zap.L().Warn("agentv3: media send failed, reopening stream and falling back to sendDocument",
			zap.String("method", method),
			zap.String("path", cleanPath),
			zap.Error(sendErr),
		)
		usedMethod = telegramSendDocumentMethod
		msg, streamRes, sendErr = sendTelegramWorkspaceFileAttempt(ctx, tc, cleanPath, displayFilename, caption, telegramSendDocumentMethod, contextMessageTypeDocument, maxBytes)
	}
	if sendErr != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolSendTelegramFile, sendErr)
	}
	sentOK = true

	out := sendTelegramFileResult{
		MessageID: msg.ID,
		Method:    usedMethod,
		Filename:  displayFilename,
		SizeBytes: streamRes.SizeBytes,
		SHA256:    streamRes.SHA256,
		Path:      cleanPath,
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("%s: marshal result: %w", agentV3ToolSendTelegramFile, err)
	}
	return string(encoded), nil
}

func sendTelegramWorkspaceFileAttempt(
	ctx context.Context,
	tc *TurnContext,
	cleanPath string,
	displayFilename string,
	caption string,
	method string,
	fieldName string,
	maxBytes int64,
) (*tb.Message, telegramMultipartStreamResult, error) {
	stream, err := openWorkspaceFileStreamFromRuntime(ctx, tc, cleanPath, maxBytes)
	if err != nil {
		return nil, telegramMultipartStreamResult{}, mapSendFileReadError(err, maxBytes)
	}
	defer func() { _ = stream.Body.Close() }()

	fields := map[string]string{
		telegramFieldChatID: strconv.FormatInt(tc.ChatID, 10),
	}
	if topic := telegramTopicID(tc.Message); topic != 0 {
		fields[telegramFieldMessageThreadID] = strconv.Itoa(topic)
	}
	if tc.Message != nil && tc.Message.ID > 0 {
		replyJSON, marshalErr := json.Marshal(telegramReplyParameters{
			MessageID:                tc.Message.ID,
			AllowSendingWithoutReply: true,
		})
		if marshalErr != nil {
			return nil, telegramMultipartStreamResult{}, marshalErr
		}
		fields[telegramFieldReplyParameters] = string(replyJSON)
	}
	if caption != "" {
		fields[telegramFieldCaption] = caption
	}
	if method == telegramSendVideoMethod {
		fields[telegramFieldSupportsStreaming] = telegramBoolTrue
	}

	res, err := sendTelegramMultipartStreamHTTP(ctx, tc.Bot, method, fields, telegramMultipartStreamFile{
		FieldName: fieldName,
		FileName:  displayFilename,
		Reader:    stream.Body,
		MaxBytes:  maxBytes,
	})
	if err != nil {
		if errors.Is(err, errSendFileTooLarge) || errors.Is(err, errSendFileEmpty) {
			return nil, telegramMultipartStreamResult{}, err
		}
		return nil, telegramMultipartStreamResult{}, safeTelegramMediaError(err, tc.Bot)
	}

	msg, err := unwrapTelegramResult(res.Body)
	if err != nil || msg == nil || msg.ID <= 0 {
		if err == nil {
			err = errTelegramRichMissingResult
		}
		return nil, telegramMultipartStreamResult{}, err
	}
	return msg, res, nil
}

// telegramTopicID returns the forum topic of the message or 0. Replies in ordinary groups carry a thread ID, too,
// but Telegram accepts it only for topics.
func telegramTopicID(message *tb.Message) int {
	if message == nil || !message.TopicMessage {
		return 0
	}
	return message.ThreadID
}

func resolveSendTelegramMethod(sendAs, ext string) (string, string, bool, error) {
	mode := strings.ToLower(strings.TrimSpace(sendAs))
	if mode == "" {
		mode = sendFileModeAuto
	}
	switch mode {
	case contextMessageTypeDocument:
		return telegramSendDocumentMethod, contextMessageTypeDocument, false, nil
	case contextMessageTypeVideo:
		if _, ok := sendTelegramVideoExts[ext]; !ok {
			return "", "", false, errSendFileSendAsMismatch
		}
		return telegramSendVideoMethod, contextMessageTypeVideo, true, nil
	case contextMessageTypeAudio:
		if _, ok := sendTelegramAudioExts[ext]; !ok {
			return "", "", false, errSendFileSendAsMismatch
		}
		return telegramSendAudioMethod, contextMessageTypeAudio, true, nil
	case sendFileModeAuto:
		switch ext {
		case stageMediaMP4Ext:
			return telegramSendVideoMethod, contextMessageTypeVideo, true, nil
		case stageMediaMP3Ext, stageMediaM4AExt:
			return telegramSendAudioMethod, contextMessageTypeAudio, true, nil
		default:
			return telegramSendDocumentMethod, contextMessageTypeDocument, false, nil
		}
	default:
		return "", "", false, errSendFileInvalidSendAs
	}
}

func shouldFallbackSendFileToDocument(err error) bool {
	if err == nil {
		return false
	}
	for _, nonFallback := range []error{
		context.Canceled,
		context.DeadlineExceeded,
		errSendFileTooLarge,
		errSendFileEmpty,
		errSendFileInvalidPath,
		errRuntimeClientUnspecified,
		errRuntimeReadBytesInvalidStatus,
		errRuntimeReadBytesUpgradeRequired,
		errStageMediaRuntimeFailed,
		errWorkspaceImageReadFailed,
		errWorkspaceImageIntegrity,
		errWorkspaceImageTruncated,
	} {
		if errors.Is(err, nonFallback) {
			return false
		}
	}
	return true
}

func isAllowedSendTelegramFileExt(ext string) bool {
	if _, ok := sendTelegramDocExts[ext]; ok {
		return true
	}
	if _, ok := sendTelegramAudioExts[ext]; ok {
		return true
	}
	_, ok := sendTelegramVideoExts[ext]
	return ok
}

func validateSendTelegramFilePath(raw string) (string, string, error) {
	clean, err := normalizeWorkspacePath(raw, false)
	if err != nil {
		return "", "", errSendFileInvalidPath
	}
	ext := strings.ToLower(path.Ext(clean))
	if !isAllowedSendTelegramFileExt(ext) {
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
	} else if !isAllowedSendTelegramFileExt(ext) {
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
