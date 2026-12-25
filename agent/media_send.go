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
	"csust-got/util"

	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

const (
	telegramSendDocumentMethod    = "sendDocument"
	telegramSendAudioMethod       = "sendAudio"
	telegramSendVideoMethod       = "sendVideo"
	sendFileMaxDisplayFilenameLen = 120
)

var (
	telegramSendMethods = map[string]string{
		contextMessageTypeDocument: telegramSendDocumentMethod,
		contextMessageTypeAudio:    telegramSendAudioMethod,
		contextMessageTypeVideo:    telegramSendVideoMethod,
	}

	// sendFileKinds has the types that can be sent. Audio and video can go as a document, too.
	sendFileKinds = map[string]string{
		stageMediaMP3Ext:  contextMessageTypeAudio,
		stageMediaM4AExt:  contextMessageTypeAudio,
		stageMediaOGGExt:  contextMessageTypeAudio,
		".opus":           contextMessageTypeAudio,
		".wav":            contextMessageTypeAudio,
		".flac":           contextMessageTypeAudio,
		".aac":            contextMessageTypeAudio,
		stageMediaMP4Ext:  contextMessageTypeVideo,
		".mov":            contextMessageTypeVideo,
		stageMediaWebMExt: contextMessageTypeVideo,
		".mkv":            contextMessageTypeVideo,
		".srt":            contextMessageTypeDocument,
		".vtt":            contextMessageTypeDocument,
		".ass":            contextMessageTypeDocument,
		".txt":            contextMessageTypeDocument,
		".md":             contextMessageTypeDocument,
		".csv":            contextMessageTypeDocument,
		".tsv":            contextMessageTypeDocument,
		".json":           contextMessageTypeDocument,
		".jsonl":          contextMessageTypeDocument,
		".yaml":           contextMessageTypeDocument,
		".yml":            contextMessageTypeDocument,
		".xml":            contextMessageTypeDocument,
		".log":            contextMessageTypeDocument,
		".pdf":            contextMessageTypeDocument,
		".zip":            contextMessageTypeDocument,
		".gz":             contextMessageTypeDocument,
		".tgz":            contextMessageTypeDocument,
		stageMediaPNGExt:  contextMessageTypeDocument,
		stageMediaJPGExt:  contextMessageTypeDocument,
		".jpeg":           contextMessageTypeDocument,
		stageMediaWebPExt: contextMessageTypeDocument,
	}
)

const (
	errSendFileInvalidPath     safeDomainError = "invalid workspace file path: must be under /workspace/ and have only ASCII letters, digits, . _ - and no hidden parts"
	errSendFileExtNotAllowed   safeDomainError = "files of this type cannot be sent, pack it into a .zip"
	errSendFileInvalidFilename safeDomainError = "invalid display filename: must not contain path separators, '..', quotes, control characters, or disallowed extension"
	errSendFileInvalidSendAs   safeDomainError = "--as must be document, audio, or video"
	errSendFileSendAsMismatch  safeDomainError = "--as does not match the file extension"
	errSendFileCaptionTooLong  safeDomainError = "caption exceeds Telegram 1024-character limit"
	errSendFileTooLarge        safeDomainError = "workspace file exceeds maximum allowed Telegram send size"
	errSendFileEmpty           safeDomainError = "workspace file is empty"
)

// submittedFile is a file of /workspace that goes to the chat with the answer.
type submittedFile struct {
	path, name, caption, sendAs string
}

// check completes the file and opens it once, so that nothing is sent if one of the files is wrong.
func (f *submittedFile) check(ctx context.Context, tc *TurnContext) error {
	ext, err := sendTelegramFileExt(f.path)
	if err != nil {
		return err
	}
	if f.name, err = sanitizeSendTelegramDisplayFilename(f.name, path.Base(f.path), ext); err != nil {
		return err
	}
	if f.sendAs, err = resolveSendAs(f.sendAs, ext); err != nil {
		return err
	}
	if utf8.RuneCountInString(f.caption) > telegramPhotoCaptionMaxRunes {
		return errSendFileCaptionTooLong
	}
	stream, err := f.open(ctx, tc)
	if err != nil {
		return err
	}
	_ = stream.Body.Close()
	return nil
}

func (f *submittedFile) open(ctx context.Context, tc *TurnContext) (workspaceFileStream, error) {
	maxBytes := config.BotConfig.AgentV3.RuntimeMaxSendFileBytes()
	stream, err := openWorkspaceFileStreamFromRuntime(ctx, tc, f.path, maxBytes)
	switch {
	case errors.Is(err, errWorkspaceImageInvalidPath):
		err = errSendFileInvalidPath
	case errors.Is(err, errWorkspaceImageEmpty):
		err = errSendFileEmpty
	case errors.Is(err, errWorkspaceImageTooLarge):
		err = safeDetailError{cause: errSendFileTooLarge, msg: fmt.Sprintf("larger than %d MiB", maxBytes>>20)}
	}
	return stream, err
}

func (f *submittedFile) send(ctx context.Context, tc *TurnContext) (*tb.Message, error) {
	upload := func() (*tb.Message, error) { return f.upload(ctx, tc) }
	message, err := telegramDeliverer{ctx: ctx}.withFloodRetry(true, upload)
	if _, flooded := util.FloodRetryAfter(err); flooded || f.sendAs == contextMessageTypeDocument || !errors.Is(err, errTelegramMultipartAPI) {
		return message, err
	}
	zap.L().Warn("agentv3: media send failed, falling back to sendDocument", zap.String("send_as", f.sendAs), zap.String("path", f.path), zap.Error(err))
	f.sendAs = contextMessageTypeDocument
	return telegramDeliverer{ctx: ctx}.withFloodRetry(true, upload)
}

func (f *submittedFile) upload(ctx context.Context, tc *TurnContext) (*tb.Message, error) {
	stream, err := f.open(ctx, tc)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Body.Close() }()

	fields := map[string]string{
		telegramFieldChatID: strconv.FormatInt(tc.ChatID, 10),
	}
	if topic := telegramTopicID(tc.Message); topic != 0 {
		fields[telegramFieldMessageThreadID] = strconv.Itoa(topic)
	}
	if tc.Message.ID > 0 {
		replyJSON, marshalErr := json.Marshal(telegramReplyParameters{
			MessageID:                tc.Message.ID,
			AllowSendingWithoutReply: true,
		})
		if marshalErr != nil {
			return nil, marshalErr
		}
		fields[telegramFieldReplyParameters] = string(replyJSON)
	}
	if f.caption != "" {
		fields[telegramFieldCaption] = f.caption
	}
	if f.sendAs == contextMessageTypeVideo {
		fields[telegramFieldSupportsStreaming] = telegramBoolTrue
	}

	body, err := sendTelegramMultipartStreamHTTP(ctx, tc.Bot, telegramSendMethods[f.sendAs], fields, telegramMultipartStreamFile{
		FieldName: f.sendAs,
		FileName:  f.name,
		Reader:    stream.Body,
		MaxBytes:  config.BotConfig.AgentV3.RuntimeMaxSendFileBytes(),
	})
	if err != nil {
		return nil, err
	}
	return unwrapTelegramResult(body)
}

// telegramTopicID returns the forum topic of the message or 0. Replies in ordinary groups carry a thread ID, too,
// but Telegram accepts it only for topics.
func telegramTopicID(message *tb.Message) int {
	if message == nil || !message.TopicMessage {
		return 0
	}
	return message.ThreadID
}

// resolveSendAs returns how a file is sent: as document, audio or video.
func resolveSendAs(sendAs, ext string) (string, error) {
	kind := sendFileKinds[ext]
	switch sendAs = strings.ToLower(sendAs); sendAs {
	case kind, contextMessageTypeDocument:
		return sendAs, nil
	case "":
		if ext == stageMediaMP4Ext || ext == stageMediaMP3Ext || ext == stageMediaM4AExt {
			return kind, nil
		}
		return contextMessageTypeDocument, nil
	case contextMessageTypeAudio, contextMessageTypeVideo:
		return "", errSendFileSendAsMismatch
	}
	return "", errSendFileInvalidSendAs
}

// sendTelegramFileExt checks the path of a file and returns its extension.
func sendTelegramFileExt(file string) (string, error) {
	if _, err := normalizeWorkspacePath(file, false); err != nil {
		return "", errSendFileInvalidPath
	}
	ext := strings.ToLower(path.Ext(file))
	if sendFileKinds[ext] == "" {
		return "", errSendFileExtNotAllowed
	}
	return ext, nil
}

func sanitizeSendTelegramDisplayFilename(name, fallbackName, sourceExt string) (string, error) {
	if name == "" {
		return fallbackName, nil
	}
	for _, r := range name {
		if unicode.IsControl(r) || r == '/' || r == '\\' || r == '"' {
			return "", errSendFileInvalidFilename
		}
	}
	if strings.Contains(name, "..") || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") {
		return "", errSendFileInvalidFilename
	}
	ext := strings.ToLower(path.Ext(name))
	if ext == "" {
		name += sourceExt
	} else if sendFileKinds[ext] == "" {
		return "", errSendFileInvalidFilename
	}
	if utf8.RuneCountInString(name) > sendFileMaxDisplayFilenameLen {
		return "", errSendFileInvalidFilename
	}
	return name, nil
}
