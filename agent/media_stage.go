package agentv3

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"csust-got/config"
	"csust-got/orm"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/schema"
	"github.com/redis/go-redis/v9"
	tb "gopkg.in/telebot.v3"
)

const (
	stageMediaDir                 = "/workspace/.tg_media"
	stageMediaDefaultMaxBytes     = int64(64 * 1024 * 1024)
	stageMediaMaxFileIDLen        = 512
	stageMediaMaxFilenameLen      = 120
	stageMediaMaxStemLen          = 40
	stageMediaBashTimeout         = "30s"
	stageMediaCleanupTimeout      = 5 * time.Second
	stageMediaSIGXFSZExitCode     = 153
	stageMediaDefaultBinaryExt    = ".bin"
	stageMediaJPGExt              = ".jpg"
	stageMediaPNGExt              = ".png"
	stageMediaWebPExt             = ".webp"
	stageMediaOGGExt              = ".ogg"
	stageMediaMP3Ext              = ".mp3"
	stageMediaM4AExt              = ".m4a"
	stageMediaMP4Ext              = ".mp4"
	stageMediaWebMExt             = ".webm"
	stageMediaPhotoMIME           = "image/jpeg"
	stageMediaPNGMIME             = "image/png"
	stageMediaWebPMIME            = "image/webp"
	stageMediaStreamScanLimit     = int64(replySessionAncestorLimit)
	stageMediaDefaultChunkBytes   = 768 * 1024
	stageMediaRedactedPlaceholder = "[redacted]"
)

var (
	stageMediaChunkBytes         = stageMediaDefaultChunkBytes
	stageMediaMaxBytesOverride   int64
	loadStageMediaStoredMessage  = defaultLoadStageMediaStoredMessage
	loadStageMediaStreamMessages = defaultLoadStageMediaStreamMessages
	stageMediaFilenamePattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$`)
	stageMediaWorkspacePathRegex = regexp.MustCompile(`^/workspace/\.tg_media/[A-Za-z0-9._-]+$`)
	stageMediaSafeExtPattern     = regexp.MustCompile(`^\.[a-z0-9]{1,10}$`)
)

const (
	errStageMediaInvalidFileID    safeDomainError = "invalid file_id"
	errStageMediaInvalidMsgID     safeDomainError = "message_id must be non-negative"
	errStageMediaInvalidFilename  safeDomainError = "invalid filename: must be an ASCII basename matching [A-Za-z0-9][A-Za-z0-9._-]* without path separators or '..'"
	errStageMediaNotInChat        safeDomainError = "file_id is not associated with any known media message in the current chat"
	errStageMediaTooLarge         safeDomainError = "media file exceeds maximum allowed size"
	errStageMediaInvalidFilePath  safeDomainError = "invalid Telegram file_path"
	errStageMediaRuntimeFailed    safeDomainError = "runtime staging failed"
	errStageMediaNonceFailed      safeDomainError = "failed to generate staging nonce"
	errStageMediaUnsafeTargetPath safeDomainError = "unsafe staging target path"
)

type stageTelegramMediaTool struct{}

type stageTelegramMediaArgs struct {
	FileID    string `json:"file_id"`
	MessageID int    `json:"message_id,omitempty"`
	Filename  string `json:"filename,omitempty"`
}

type stageTelegramMediaResult struct {
	Path      string `json:"path"`
	Bytes     int64  `json:"bytes"`
	SHA256    string `json:"sha256"`
	MediaType string `json:"media_type"`
	MIME      string `json:"mime,omitempty"`
	Duration  int    `json:"duration,omitempty"`
	MessageID int    `json:"message_id,omitempty"`
}

type stagedMediaDescriptor struct {
	MessageID int
	Media     ContextMedia
}

func (t *stageTelegramMediaTool) Info(_ context.Context) (*schema.ToolInfo, error) {
	return &schema.ToolInfo{
		Name: agentV3ToolStageTelegramMedia,
		Desc: "Safely download a Telegram media file (voice, audio, video, video_note, document, or photo) " +
			"from the current chat by file_id and stage it into the isolated Runtime workspace under /workspace/.tg_media/<filename>. " +
			"Only media belonging to the current chat is allowed; Telegram Bot credentials are never exposed. " +
			"Returns JSON with staged path, byte size, sha256, media_type, mime, duration, and message_id.",
		ParamsOneOf: schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
			agentV3FieldFileID: {
				Type:     "string",
				Desc:     "Telegram file_id of the media message in the current chat",
				Required: true,
			},
			"message_id": {
				Type: "integer",
				Desc: "Optional Telegram message ID in the current chat containing the media",
			},
			agentV3ToolFilenameField: {
				Type: "string",
				Desc: "Optional ASCII target basename (no '/', '\\', '..', or spaces). If omitted, a safe filename is derived automatically.",
			},
		}),
	}, nil
}

func (t *stageTelegramMediaTool) InvokableRun(ctx context.Context, argsJSON string, _ ...tool.Option) (string, error) {
	tc, err := requireAgentV3Runtime(ctx, agentV3ToolStageTelegramMedia)
	if err != nil {
		return "", err
	}
	if tc.Bot == nil || strings.TrimSpace(tc.Bot.URL) == "" || strings.TrimSpace(tc.Bot.Token) == "" {
		return "", fmt.Errorf("%s: %w", agentV3ToolStageTelegramMedia, errTelegramBotUnavailable)
	}

	var args stageTelegramMediaArgs
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", fmt.Errorf("%s: invalid arguments: %w", agentV3ToolStageTelegramMedia, err)
	}
	if err := validateStageTelegramMediaArgs(args); err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolStageTelegramMedia, err)
	}

	desc, err := authorizeChatMediaFileID(ctx, tc, args.FileID, args.MessageID)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolStageTelegramMedia, err)
	}

	maxBytes := stageMediaMaxBytes()
	if desc.Media.FileSize > maxBytes {
		return "", fmt.Errorf("%s: %w (file_size=%d, max=%d)", agentV3ToolStageTelegramMedia, errStageMediaTooLarge, desc.Media.FileSize, maxBytes)
	}

	downloader, err := telegramPhotoDownloaders.acquire(tc.Bot)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolStageTelegramMedia, safeTelegramMediaError(err, tc.Bot))
	}
	defer telegramPhotoDownloaders.release(downloader)

	fileInfo, err := downloader.lookup(ctx, args.FileID)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolStageTelegramMedia, safeTelegramMediaError(err, tc.Bot))
	}
	if err := validateTelegramFilePath(fileInfo.FilePath); err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolStageTelegramMedia, err)
	}
	if fileInfo.FileSize > maxBytes {
		return "", fmt.Errorf("%s: %w (file_size=%d, max=%d)", agentV3ToolStageTelegramMedia, errStageMediaTooLarge, fileInfo.FileSize, maxBytes)
	}

	safeName := args.Filename
	if safeName == "" {
		safeName = deriveStageMediaFilename(desc, fileInfo.FilePath)
	}
	finalPath := stageMediaDir + "/" + safeName
	if !stageMediaWorkspacePathRegex.MatchString(finalPath) {
		return "", fmt.Errorf("%s: %w", agentV3ToolStageTelegramMedia, errStageMediaUnsafeTargetPath)
	}

	written, digest, err := stageMediaStreamToRuntime(ctx, tc, downloader, fileInfo.FilePath, finalPath, maxBytes)
	if err != nil {
		return "", fmt.Errorf("%s: %w", agentV3ToolStageTelegramMedia, err)
	}

	out := stageTelegramMediaResult{
		Path:      finalPath,
		Bytes:     written,
		SHA256:    digest,
		MediaType: desc.Media.Type,
		MIME:      desc.Media.MIME,
		Duration:  desc.Media.Duration,
		MessageID: desc.MessageID,
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return "", fmt.Errorf("%s: marshal result: %w", agentV3ToolStageTelegramMedia, err)
	}
	return string(encoded), nil
}

func validateStageTelegramMediaArgs(args stageTelegramMediaArgs) error {
	if args.FileID == "" || len(args.FileID) > stageMediaMaxFileIDLen {
		return errStageMediaInvalidFileID
	}
	for _, r := range args.FileID {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return errStageMediaInvalidFileID
		}
	}
	if args.MessageID < 0 {
		return errStageMediaInvalidMsgID
	}
	if args.Filename != "" {
		return validateExplicitStageFilename(args.Filename)
	}
	return nil
}

func validateExplicitStageFilename(name string) error {
	if len(name) == 0 || len(name) > stageMediaMaxFilenameLen {
		return errStageMediaInvalidFilename
	}
	if strings.Contains(name, "..") || strings.ContainsAny(name, `/\`) {
		return errStageMediaInvalidFilename
	}
	if !stageMediaFilenamePattern.MatchString(name) {
		return errStageMediaInvalidFilename
	}
	return nil
}

func validateTelegramFilePath(filePath string) error {
	if filePath == "" || strings.Contains(filePath, "://") || strings.Contains(filePath, "..") {
		return errStageMediaInvalidFilePath
	}
	for _, r := range filePath {
		if unicode.IsControl(r) {
			return errStageMediaInvalidFilePath
		}
	}
	return nil
}

func stageMediaMaxBytes() int64 {
	if stageMediaMaxBytesOverride > 0 {
		return stageMediaMaxBytesOverride
	}
	if config.BotConfig != nil && config.BotConfig.AgentV3 != nil {
		return config.BotConfig.AgentV3.RuntimeMaxMediaBytes()
	}
	return stageMediaDefaultMaxBytes
}

func authorizeChatMediaFileID(ctx context.Context, tc *TurnContext, fileID string, messageID int) (stagedMediaDescriptor, error) {
	if desc, ok := matchMediaInMessageChain(tc.Message, tc.ChatID, fileID); ok {
		return desc, nil
	}
	if tc.ChatID != 0 && messageID > 0 {
		stored, err := loadStageMediaStoredMessage(ctx, tc.ChatID, messageID)
		if err == nil && stored != nil && stored.Chat != nil && stored.Chat.ID == tc.ChatID {
			if desc, ok := matchMediaInMessageChain(stored, tc.ChatID, fileID); ok {
				return desc, nil
			}
		}
	}
	if tc.ChatID != 0 {
		if desc, ok := matchMediaInChatStream(ctx, tc.ChatID, fileID); ok {
			return desc, nil
		}
	}
	return stagedMediaDescriptor{}, errStageMediaNotInChat
}

func matchMediaInChatStream(ctx context.Context, chatID int64, fileID string) (stagedMediaDescriptor, bool) {
	msgs, err := loadStageMediaStreamMessages(ctx, chatID)
	if err != nil {
		return stagedMediaDescriptor{}, false
	}
	for _, msg := range msgs {
		if msg == nil || msg.Chat == nil || msg.Chat.ID != chatID {
			continue
		}
		if desc, ok := matchMediaInMessage(msg, chatID, fileID); ok {
			return desc, true
		}
	}
	return stagedMediaDescriptor{}, false
}

func matchMediaInMessageChain(root *tb.Message, chatID int64, fileID string) (stagedMediaDescriptor, bool) {
	visited := make(map[int]struct{})
	current := root
	for steps := 0; current != nil && steps < replySessionAncestorLimit; steps++ {
		if current.ID != 0 {
			if _, seen := visited[current.ID]; seen {
				break
			}
			visited[current.ID] = struct{}{}
		}
		if desc, ok := matchMediaInMessage(current, chatID, fileID); ok {
			return desc, true
		}
		current = current.ReplyTo
	}
	return stagedMediaDescriptor{}, false
}

func matchMediaInMessage(msg *tb.Message, chatID int64, fileID string) (stagedMediaDescriptor, bool) {
	if msg == nil {
		return stagedMediaDescriptor{}, false
	}
	if chatID != 0 && msg.Chat != nil && msg.Chat.ID != chatID {
		return stagedMediaDescriptor{}, false
	}
	for _, media := range extractMessageMedias(msg) {
		if media.FileID == fileID {
			return stagedMediaDescriptor{MessageID: msg.ID, Media: media}, true
		}
	}
	if msg.Photo != nil && msg.Photo.FileID == fileID {
		return stagedMediaDescriptor{
			MessageID: msg.ID,
			Media: ContextMedia{
				Type:     contextMessageTypePhoto,
				FileID:   msg.Photo.FileID,
				MIME:     stageMediaPhotoMIME,
				FileSize: msg.Photo.FileSize,
			},
		}, true
	}
	return stagedMediaDescriptor{}, false
}

func defaultLoadStageMediaStoredMessage(ctx context.Context, chatID int64, messageID int) (*tb.Message, error) {
	if !orm.IsRedisReady() {
		return nil, redis.Nil
	}
	return orm.GetMessageContext(ctx, chatID, messageID)
}

func defaultLoadStageMediaStreamMessages(ctx context.Context, chatID int64) ([]*tb.Message, error) {
	if !orm.IsRedisReady() {
		return nil, redis.Nil
	}
	reader := orm.NewMessageReader(ctx)
	defer reader.Close()
	msgs, _, err := reader.GetMessagesFromStreamBestEffort(chatID, orm.MessageStreamQuery{
		Count:   stageMediaStreamScanLimit,
		Reverse: true,
	})
	return msgs, err
}

func deriveStageMediaFilename(desc stagedMediaDescriptor, telegramFilePath string) string {
	ext := deriveStageMediaExtension(desc.Media.FileName, telegramFilePath, desc.Media.MIME, desc.Media.Type)
	sum := sha256.Sum256([]byte(desc.Media.FileID))
	shortHash := hex.EncodeToString(sum[:4])

	mediaType := sanitizeASCIIIdentifier(desc.Media.Type, 16)
	if mediaType == "" {
		mediaType = "media"
	}

	var prefix strings.Builder
	prefix.WriteString("tg_")
	prefix.WriteString(mediaType)
	if desc.MessageID > 0 {
		prefix.WriteByte('_')
		prefix.WriteString(strconv.Itoa(desc.MessageID))
	}
	prefix.WriteByte('_')
	prefix.WriteString(shortHash)

	if stem := sanitizeStageMediaStem(desc.Media.FileName); stem != "" {
		maxStem := stageMediaMaxFilenameLen - prefix.Len() - 1 - len(ext)
		if maxStem > 0 {
			if len(stem) > maxStem {
				stem = stem[:maxStem]
			}
			prefix.WriteByte('_')
			prefix.WriteString(stem)
		}
	}
	prefix.WriteString(ext)
	return prefix.String()
}

func deriveStageMediaExtension(fileName, telegramFilePath, mimeType, mediaType string) string {
	for _, candidate := range []string{fileName, telegramFilePath} {
		ext := strings.ToLower(path.Ext(strings.TrimSpace(candidate)))
		if stageMediaSafeExtPattern.MatchString(ext) {
			return ext
		}
	}
	if ext := stageMediaExtensionFromMIME(mimeType); ext != "" {
		return ext
	}
	switch mediaType {
	case contextMessageTypeVoice:
		return stageMediaOGGExt
	case contextMessageTypeAudio:
		return stageMediaMP3Ext
	case contextMessageTypeVideo, contextMessageTypeVideoNote:
		return stageMediaMP4Ext
	case contextMessageTypePhoto:
		return stageMediaJPGExt
	default:
		return stageMediaDefaultBinaryExt
	}
}

func stageMediaExtensionFromMIME(mimeType string) string {
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(mimeType)), ";")
	switch strings.TrimSpace(base) {
	case "audio/ogg", "application/ogg":
		return stageMediaOGGExt
	case "audio/mpeg", "audio/mp3":
		return stageMediaMP3Ext
	case "audio/mp4", "audio/x-m4a", "audio/m4a":
		return stageMediaM4AExt
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	case "audio/flac", "audio/x-flac":
		return ".flac"
	case "audio/aac":
		return ".aac"
	case "audio/opus":
		return ".opus"
	case "audio/webm":
		return stageMediaWebMExt
	case "video/mp4":
		return stageMediaMP4Ext
	case "video/webm":
		return stageMediaWebMExt
	case "video/quicktime":
		return ".mov"
	case "video/x-matroska":
		return ".mkv"
	case "video/x-msvideo":
		return ".avi"
	case stageMediaPhotoMIME:
		return stageMediaJPGExt
	case stageMediaPNGMIME:
		return stageMediaPNGExt
	case stageMediaWebPMIME:
		return stageMediaWebPExt
	case "application/pdf":
		return ".pdf"
	default:
		return ""
	}
}

func sanitizeStageMediaStem(fileName string) string {
	base := path.Base(strings.ReplaceAll(strings.TrimSpace(fileName), `\`, "/"))
	if base == "." || base == "/" || base == "" {
		return ""
	}
	if ext := path.Ext(base); ext != "" && ext != base {
		base = strings.TrimSuffix(base, ext)
	}
	return sanitizeASCIIIdentifier(base, stageMediaMaxStemLen)
}

func sanitizeASCIIIdentifier(raw string, maxLen int) string {
	if maxLen <= 0 {
		return ""
	}
	var buf strings.Builder
	buf.Grow(min(len(raw), maxLen))
	prevSep := false
	for i := range len(raw) {
		c := raw[i]
		switch {
		case (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			buf.WriteByte(c)
			prevSep = false
		case c == '-' || c == '_':
			if buf.Len() > 0 && !prevSep {
				buf.WriteByte(c)
				prevSep = true
			}
		default:
			if buf.Len() > 0 && !prevSep {
				buf.WriteByte('_')
				prevSep = true
			}
		}
		if buf.Len() >= maxLen {
			break
		}
	}
	return strings.TrimRight(buf.String(), "_-")
}

func newStageMediaNonce() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("%w: %w", errStageMediaNonceFailed, err)
	}
	return hex.EncodeToString(raw[:]), nil
}

type stageMediaSourceReader struct {
	mu       sync.Mutex
	ctx      context.Context
	reader   io.Reader
	maxBytes int64
	written  int64
	hasher   hash.Hash
	tooLarge bool
	readErr  error
}

func (r *stageMediaSourceReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		r.mu.Lock()
		if r.readErr == nil {
			r.readErr = err
		}
		r.mu.Unlock()
		return 0, err
	}
	r.mu.Lock()
	remaining := int64(len(p))
	if r.maxBytes > 0 {
		remaining = r.maxBytes - r.written + 1
	}
	r.mu.Unlock()
	if remaining <= 0 {
		r.mu.Lock()
		r.tooLarge = true
		r.mu.Unlock()
		return 0, errStageMediaTooLarge
	}
	if int64(len(p)) > remaining {
		p = p[:remaining]
	}
	n, err := r.reader.Read(p)
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > 0 {
		if r.maxBytes > 0 && r.written+int64(n) > r.maxBytes {
			r.tooLarge = true
			return 0, errStageMediaTooLarge
		}
		_, _ = r.hasher.Write(p[:n])
		r.written += int64(n)
	}
	if err != nil && !errors.Is(err, io.EOF) && r.readErr == nil {
		r.readErr = err
	}
	return n, err
}

func (r *stageMediaSourceReader) snapshot() (written int64, sha string, tooLarge bool, readErr error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.written, hex.EncodeToString(r.hasher.Sum(nil)), r.tooLarge, r.readErr
}

func stageMediaStreamToRuntime(
	ctx context.Context,
	tc *TurnContext,
	downloader *telegramPhotoDownloader,
	filePath string,
	finalPath string,
	maxBytes int64,
) (int64, string, error) {
	reader, err := downloader.downloadPath(ctx, filePath)
	if err != nil {
		return 0, "", safeTelegramMediaError(err, tc.Bot)
	}
	uploadCtx, cancelUpload := context.WithCancel(ctx)
	src := &stageMediaSourceReader{
		ctx:      uploadCtx,
		reader:   reader,
		maxBytes: maxBytes,
		hasher:   sha256.New(),
	}
	resp, writeErr := tc.RuntimeClient.WriteFileStream(uploadCtx, runtimeWriteBytesRequest{
		runtimeCommonRequest: runtimeCommon(tc, agentV3WorkspaceRootDefault),
		Path:                 finalPath,
		MaxBytes:             maxBytes,
	}, src)
	written, expectedSHA, tooLarge, readErr := src.snapshot()
	cancelUpload()
	_ = reader.Close()

	if writeErr == nil {
		if resp.BytesWritten != written || resp.SHA256 != expectedSHA {
			return 0, "", safeRuntimeMediaMessageError("staged file integrity mismatch", tc.RuntimeClient)
		}
		return resp.BytesWritten, resp.SHA256, nil
	}
	if tooLarge || errors.Is(writeErr, errRuntimeWriteBytesTooLarge) {
		return 0, "", fmt.Errorf("%w (max=%d)", errStageMediaTooLarge, maxBytes)
	}
	if errors.Is(writeErr, errRuntimeWriteBytesNotSupported) {
		fallbackReader, dlErr := downloader.downloadPath(ctx, filePath)
		if dlErr != nil {
			return 0, "", safeTelegramMediaError(dlErr, tc.Bot)
		}
		defer func() { _ = fallbackReader.Close() }()
		return streamMediaToRuntime(ctx, tc, fallbackReader, finalPath, maxBytes)
	}
	if readErr != nil {
		return 0, "", safeTelegramMediaError(readErr, tc.Bot)
	}
	return 0, "", writeErr
}

func streamMediaToRuntime(ctx context.Context, tc *TurnContext, reader io.Reader, finalPath string, maxBytes int64) (int64, string, error) {
	nonce, err := newStageMediaNonce()
	if err != nil {
		return 0, "", err
	}
	chunkPath := stageMediaDir + "/.stage_" + nonce + ".b64"
	partPath := stageMediaDir + "/.stage_" + nonce + ".part"
	if !stageMediaWorkspacePathRegex.MatchString(chunkPath) ||
		!stageMediaWorkspacePathRegex.MatchString(partPath) ||
		!stageMediaWorkspacePathRegex.MatchString(finalPath) {
		return 0, "", errStageMediaUnsafeTargetPath
	}

	chunkSize := stageMediaChunkBytes
	if chunkSize <= 0 {
		chunkSize = stageMediaDefaultChunkBytes
	}

	limited := io.LimitReader(photoContextReader{ctx: ctx, reader: reader}, maxBytes+1)
	buf := make([]byte, chunkSize+1)
	hasher := sha256.New()
	var totalBytes int64
	carry := 0
	chunkIndex := 0
	dirty := false

	defer func() {
		if dirty {
			cleanupStagedMediaTempFiles(ctx, tc, chunkPath, partPath)
		}
	}()

	for {
		nRead, readErr := io.ReadFull(limited, buf[carry:])
		n := carry + nRead
		eof := errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF)
		if readErr != nil && !eof {
			return 0, "", safeTelegramMediaError(readErr, tc.Bot)
		}

		var chunk []byte
		var nextCarryByte byte
		hasNextCarry := false
		if !eof {
			chunk = buf[:chunkSize]
			nextCarryByte = buf[chunkSize]
			hasNextCarry = true
		} else {
			chunk = buf[:n]
		}

		if totalBytes+int64(len(chunk)) > maxBytes || (hasNextCarry && totalBytes+int64(len(chunk)) >= maxBytes) {
			return 0, "", fmt.Errorf("%w (max=%d)", errStageMediaTooLarge, maxBytes)
		}

		if chunkIndex == 0 && eof && len(chunk) == 0 {
			resp, writeErr := tc.RuntimeClient.Write(ctx, runtimeWriteRequest{
				runtimeCommonRequest: runtimeCommon(tc, agentV3WorkspaceRootDefault),
				Path:                 finalPath,
				Content:              "",
			})
			if writeErr != nil {
				return 0, "", safeRuntimeMediaError(writeErr, tc.RuntimeClient)
			}
			if resp.Error != "" {
				return 0, "", safeRuntimeMediaMessageError(resp.Error, tc.RuntimeClient)
			}
			return 0, hex.EncodeToString(hasher.Sum(nil)), nil
		}

		_, _ = hasher.Write(chunk)
		totalBytes += int64(len(chunk))
		dirty = true

		if err := stageMediaChunkToRuntime(ctx, tc, chunk, chunkPath, partPath, finalPath, chunkIndex == 0, eof); err != nil {
			return 0, "", err
		}

		if eof {
			dirty = false
			break
		}
		chunkIndex++
		if hasNextCarry {
			buf[0] = nextCarryByte
			carry = 1
		} else {
			carry = 0
		}
	}

	return totalBytes, hex.EncodeToString(hasher.Sum(nil)), nil
}

func stageMediaChunkToRuntime(ctx context.Context, tc *TurnContext, chunk []byte, chunkPath, partPath, finalPath string, isFirst, isLast bool) error {
	encoded := base64.StdEncoding.EncodeToString(chunk)
	writeResp, writeErr := tc.RuntimeClient.Write(ctx, runtimeWriteRequest{
		runtimeCommonRequest: runtimeCommon(tc, agentV3WorkspaceRootDefault),
		Path:                 chunkPath,
		Content:              encoded,
	})
	if writeErr != nil {
		return safeRuntimeMediaError(writeErr, tc.RuntimeClient)
	}
	if writeResp.Error != "" {
		return safeRuntimeMediaMessageError(writeResp.Error, tc.RuntimeClient)
	}

	cmd := buildStageMediaDecodeCommand(chunkPath, partPath, finalPath, isFirst, isLast)
	bashResp, bashErr := tc.RuntimeClient.Bash(ctx, runtimeBashRequest{
		runtimeCommonRequest: runtimeCommon(tc, agentV3WorkspaceRootDefault),
		Command:              cmd,
		Timeout:              stageMediaBashTimeout,
	})
	if bashErr != nil {
		return safeRuntimeMediaError(bashErr, tc.RuntimeClient)
	}
	if bashResp.Error != "" {
		return safeRuntimeMediaMessageError(bashResp.Error, tc.RuntimeClient)
	}
	if bashResp.ExitCode == 0 {
		return nil
	}
	if bashResp.ExitCode == stageMediaSIGXFSZExitCode || strings.Contains(strings.ToLower(bashResp.Stderr), "file size limit exceeded") {
		return fmt.Errorf("%w: runtime file size limit exceeded", errStageMediaTooLarge)
	}
	detail := strings.TrimSpace(bashResp.Stderr)
	if detail == "" {
		detail = "exit_code=" + strconv.Itoa(bashResp.ExitCode)
	}
	return safeRuntimeMediaMessageError(detail, tc.RuntimeClient)
}

func buildStageMediaDecodeCommand(chunkPath, partPath, finalPath string, isFirst, isLast bool) string {
	redir := ">>"
	if isFirst {
		redir = ">"
	}
	if isLast {
		return fmt.Sprintf("set -e; base64 -d '%s' %s '%s' && rm -f '%s' && mv -f '%s' '%s'",
			chunkPath, redir, partPath, chunkPath, partPath, finalPath)
	}
	return fmt.Sprintf("set -e; base64 -d '%s' %s '%s' && rm -f '%s'",
		chunkPath, redir, partPath, chunkPath)
}

func cleanupStagedMediaTempFiles(ctx context.Context, tc *TurnContext, chunkPath, partPath string) {
	if tc == nil || tc.RuntimeClient == nil {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stageMediaCleanupTimeout)
	defer cancel()
	cmd := "rm -f '" + chunkPath + "' '" + partPath + "'"
	_, _ = tc.RuntimeClient.Bash(cleanupCtx, runtimeBashRequest{
		runtimeCommonRequest: runtimeCommon(tc, agentV3WorkspaceRootDefault),
		Command:              cmd,
		Timeout:              "5s",
	})
}

func safeTelegramMediaError(err error, bot *tb.Bot) error {
	if err == nil {
		return nil
	}
	safe := safeTelegramPhotoError(err, bot)
	if safe == nil {
		return nil
	}
	msg := strings.Replace(safe.Error(), "Telegram photo operation failed", "Telegram media operation failed", 1)
	msg = redactMediaSecrets(msg, bot, nil)
	return &telegramPhotoError{message: msg, cause: safe}
}

func safeRuntimeErrorWithCause(err error, cause safeDomainError) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	if _, ok := errors.AsType[safeToolError](err); ok {
		return err
	}
	if _, ok := errors.AsType[net.Error](err); ok {
		return safeDetailError{cause: cause, msg: cause.Error() + ": network request failed"}
	}
	if _, ok := errors.AsType[*url.Error](err); ok {
		return safeDetailError{cause: cause, msg: cause.Error() + ": network request failed"}
	}
	return cause
}

func safeRuntimeMessageErrorWithCause(raw string, cause safeDomainError, runtime *RemoteRuntimeClient) error {
	msg := truncateRunes(redactMediaSecrets(strings.TrimSpace(raw), nil, runtime), 256)
	if msg == "" {
		return cause
	}
	return safeDetailError{cause: cause, msg: cause.Error() + ": " + msg}
}

func safeRuntimeMediaError(err error, _ *RemoteRuntimeClient) error {
	return safeRuntimeErrorWithCause(err, errStageMediaRuntimeFailed)
}

func safeRuntimeMediaMessageError(raw string, runtime *RemoteRuntimeClient) error {
	return safeRuntimeMessageErrorWithCause(raw, errStageMediaRuntimeFailed, runtime)
}

func redactMediaSecrets(message string, bot *tb.Bot, runtime *RemoteRuntimeClient) string {
	message = telegramPhotoErrorURL.ReplaceAllString(message, "[redacted URL]")
	var secrets []string
	if bot != nil {
		secrets = append(secrets, bot.Token, url.PathEscape(bot.Token), url.QueryEscape(bot.Token), bot.URL)
	}
	if runtime != nil {
		secrets = append(secrets, runtime.AuthToken, url.PathEscape(runtime.AuthToken), url.QueryEscape(runtime.AuthToken), runtime.Endpoint)
	}
	for _, secret := range secrets {
		if secret != "" {
			message = strings.ReplaceAll(message, secret, stageMediaRedactedPlaceholder)
		}
	}
	return message
}
