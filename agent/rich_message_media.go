package agentv3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"csust-got/config"

	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
)

const (
	telegramSendPhotoMethod      = "sendPhoto"
	telegramSendMediaGroupMethod = "sendMediaGroup"
	telegramAttachPrefix         = "attach://"
	telegramFieldChatID          = "chat_id"
	telegramFieldRichMessage     = "rich_message"
	telegramFieldMessageThreadID = "message_thread_id"
	telegramFieldReplyParameters = "reply_parameters"
	telegramFieldHasSpoiler      = "has_spoiler"
	telegramFieldCaption         = "caption"
	telegramFieldMedia           = "media"
	telegramMultipartTimeout     = 60 * time.Second
	telegramMultipartMaxRespSize = int64(4 * 1024 * 1024)
	telegramPhotoCaptionMaxRunes = 1024
)

var (
	richWorkspaceImagePattern = regexp.MustCompile(`!\[([^\]\r\n]*)\]\((workspace://[^)\s]+)\)`)

	errTelegramMultipartUnsupported = errors.New("agentv3: telegram multipart sender unavailable")
	errTelegramMultipartAPI         = errors.New("telegram")
	errTelegramMultipartStatus      = errors.New("telebot: unexpected HTTP status")
)

type telegramMultipartFile struct {
	FieldName string
	FileName  string
	Data      []byte
}

type telegramMultipartCaller interface {
	RawMultipart(ctx context.Context, method string, fields map[string]string, files []telegramMultipartFile) ([]byte, error)
}

type richWorkspaceAttachment struct {
	ID       string
	FileName string
	Caption  string
	Data     []byte
}

type resolvedRichWorkspaceMedia struct {
	HasWorkspaceRefs bool
	RichMessage      inputRichMessage
	StrippedMarkdown string
	Attachments      []richWorkspaceAttachment
}

type telegramSpoilerInputMediaPhoto struct {
	Type       string `json:"type"`
	Media      string `json:"media"`
	Caption    string `json:"caption,omitempty"`
	HasSpoiler bool   `json:"has_spoiler"`
}

func deliverTelegramRichMessage(
	ctx context.Context,
	tc *TurnContext,
	raw telegramRawCaller,
	chatID int64,
	replyToMessageID int,
	rich inputRichMessage,
	opts telegramRichSendOptions,
) (*tb.Message, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !richWorkspaceImagePattern.MatchString(rich.Markdown) {
		return sendTelegramRichMessageWithOptions(raw, chatID, replyToMessageID, rich, opts)
	}

	resolved := resolveTelegramRichWorkspaceMedia(ctx, tc, rich.Markdown)
	if len(resolved.Attachments) == 0 {
		stripped := strings.TrimSpace(resolved.StrippedMarkdown)
		if stripped == "" {
			return nil, errTelegramRichMissingContent
		}
		return sendTelegramRichMessageWithOptions(raw, chatID, replyToMessageID, inputRichMessage{Markdown: stripped}, opts)
	}

	sent, err := sendTelegramRichMessageMultipartWithOptions(ctx, raw, chatID, replyToMessageID, resolved.RichMessage, resolved.Attachments, opts)
	if err == nil {
		return sent, nil
	}

	zap.L().Warn("agentv3: multipart sendRichMessage with workspace media failed, falling back to text rich message + spoiler media",
		zap.Int("attachments", len(resolved.Attachments)),
		zap.Error(err),
	)

	stripped := strings.TrimSpace(resolved.StrippedMarkdown)
	if stripped == "" {
		return nil, err
	}
	fallbackSent, fallbackErr := sendTelegramRichMessageWithOptions(raw, chatID, replyToMessageID, inputRichMessage{Markdown: stripped}, opts)
	if fallbackErr != nil {
		return nil, fmt.Errorf("%w; stripped rich fallback: %w", err, fallbackErr)
	}

	mediaReplyTo := replyToMessageID
	if fallbackSent != nil && fallbackSent.ID > 0 {
		mediaReplyTo = fallbackSent.ID
	}
	if mediaErr := sendTelegramSpoilerFallbackMedia(ctx, raw, chatID, mediaReplyTo, opts.ThreadID, resolved.Attachments); mediaErr != nil {
		zap.L().Warn("agentv3: spoiler media fallback failed after stripped rich message succeeded",
			zap.Int("attachments", len(resolved.Attachments)),
			zap.Error(mediaErr),
		)
	}
	return fallbackSent, nil
}

func resolveTelegramRichWorkspaceMedia(ctx context.Context, tc *TurnContext, markdown string) resolvedRichWorkspaceMedia {
	matches := richWorkspaceImagePattern.FindAllStringSubmatchIndex(markdown, -1)
	if len(matches) == 0 {
		return resolvedRichWorkspaceMedia{
			RichMessage:      inputRichMessage{Markdown: markdown},
			StrippedMarkdown: markdown,
		}
	}

	var rewritten strings.Builder
	var stripped strings.Builder
	rewritten.Grow(len(markdown))
	stripped.Grow(len(markdown))

	attachments := make([]richWorkspaceAttachment, 0, min(len(matches), richMessageMaxWorkspaceImages))
	mediaRefs := make([]inputRichMessageMedia, 0, min(len(matches), richMessageMaxWorkspaceImages))
	byPath := make(map[string]int, len(matches))
	var totalBytes int64
	lastIdx := 0

	for _, loc := range matches {
		fullStart, fullEnd := loc[0], loc[1]
		alt := strings.TrimSpace(markdown[loc[2]:loc[3]])
		rawURI := markdown[loc[4]:loc[5]]

		rewritten.WriteString(markdown[lastIdx:fullStart])
		stripped.WriteString(markdown[lastIdx:fullStart])
		lastIdx = fullEnd

		stripped.WriteString(alt)

		normPath, _, pathErr := parseWorkspaceImageURI(rawURI)
		if pathErr != nil {
			zap.L().Warn("agentv3: rejected unsafe workspace image URI in rich message", zap.Error(pathErr))
			rewritten.WriteString(alt)
			continue
		}

		if idx, exists := byPath[normPath]; exists {
			att := &attachments[idx]
			if att.Caption == "" && alt != "" {
				att.Caption = truncateRunes(alt, telegramPhotoCaptionMaxRunes)
			}
			rewritten.WriteString(formatTelegramRichPhotoMarkdown(alt, att.ID))
			continue
		}

		if len(attachments) >= richMessageMaxWorkspaceImages {
			zap.L().Warn("agentv3: rich message workspace image count exceeded limit",
				zap.Int("limit", richMessageMaxWorkspaceImages),
			)
			rewritten.WriteString(alt)
			continue
		}

		remaining := richMessageMaxTotalImageBytes - totalBytes
		if remaining <= 0 {
			zap.L().Warn("agentv3: rich message workspace image total size exceeded limit",
				zap.Int64("limit", richMessageMaxTotalImageBytes),
			)
			rewritten.WriteString(alt)
			continue
		}

		img, readErr := readWorkspaceImageFromRuntime(ctx, tc, normPath, min(richMessageMaxSingleImageBytes, remaining))
		if readErr != nil {
			zap.L().Warn("agentv3: failed to load workspace image for rich message",
				zap.String("path", normPath),
				zap.Error(readErr),
			)
			rewritten.WriteString(alt)
			continue
		}

		totalBytes += int64(len(img.Data))
		id := "kf_" + strconv.Itoa(len(attachments)+1)
		byPath[normPath] = len(attachments)
		attachments = append(attachments, richWorkspaceAttachment{
			ID:       id,
			FileName: img.Name,
			Caption:  truncateRunes(alt, telegramPhotoCaptionMaxRunes),
			Data:     img.Data,
		})
		mediaRefs = append(mediaRefs, inputRichMessageMedia{
			ID: id,
			Media: inputRichMessagePhotoRef{
				Type:  contextMessageTypePhoto,
				Media: telegramAttachPrefix + id,
			},
		})
		rewritten.WriteString(formatTelegramRichPhotoMarkdown(alt, id))
	}

	rewritten.WriteString(markdown[lastIdx:])
	stripped.WriteString(markdown[lastIdx:])

	return resolvedRichWorkspaceMedia{
		HasWorkspaceRefs: true,
		RichMessage: inputRichMessage{
			Markdown: rewritten.String(),
			Media:    mediaRefs,
		},
		StrippedMarkdown: stripped.String(),
		Attachments:      attachments,
	}
}

func formatTelegramRichPhotoMarkdown(alt, mediaID string) string {
	return "![" + alt + "](tg://photo?id=" + mediaID + ")"
}

func sendTelegramRichMessageMultipartWithOptions(
	ctx context.Context,
	raw telegramRawCaller,
	chatID int64,
	replyToMessageID int,
	rich inputRichMessage,
	attachments []richWorkspaceAttachment,
	opts telegramRichSendOptions,
) (*tb.Message, error) {
	richJSON, err := json.Marshal(rich)
	if err != nil {
		return nil, err
	}
	fields := map[string]string{
		telegramFieldChatID:      strconv.FormatInt(chatID, 10),
		telegramFieldRichMessage: string(richJSON),
	}
	if opts.ThreadID != 0 {
		fields[telegramFieldMessageThreadID] = strconv.FormatInt(opts.ThreadID, 10)
	}
	if replyToMessageID != 0 {
		replyJSON, err := json.Marshal(telegramReplyParameters{
			MessageID:                replyToMessageID,
			AllowSendingWithoutReply: opts.AllowWithoutReply,
		})
		if err != nil {
			return nil, err
		}
		fields[telegramFieldReplyParameters] = string(replyJSON)
	}

	files := make([]telegramMultipartFile, 0, len(attachments))
	for _, att := range attachments {
		files = append(files, telegramMultipartFile{
			FieldName: att.ID,
			FileName:  att.FileName,
			Data:      att.Data,
		})
	}

	body, err := callTelegramMultipart(ctx, raw, telegramSendRichMessageMethod, fields, files)
	if err != nil {
		return nil, err
	}
	return unwrapTelegramResult(body)
}

func sendTelegramSpoilerFallbackMedia(
	ctx context.Context,
	raw telegramRawCaller,
	chatID int64,
	replyToMessageID int,
	threadID int64,
	attachments []richWorkspaceAttachment,
) error {
	if len(attachments) == 0 {
		return nil
	}

	fields := map[string]string{
		telegramFieldChatID: strconv.FormatInt(chatID, 10),
	}
	if threadID != 0 {
		fields[telegramFieldMessageThreadID] = strconv.FormatInt(threadID, 10)
	}
	if replyToMessageID != 0 {
		replyJSON, err := json.Marshal(telegramReplyParameters{
			MessageID:                replyToMessageID,
			AllowSendingWithoutReply: true,
		})
		if err != nil {
			return err
		}
		fields[telegramFieldReplyParameters] = string(replyJSON)
	}

	if len(attachments) == 1 {
		att := attachments[0]
		fields[telegramFieldHasSpoiler] = "true"
		if att.Caption != "" {
			fields[telegramFieldCaption] = att.Caption
		}
		_, err := callTelegramMultipart(ctx, raw, telegramSendPhotoMethod, fields, []telegramMultipartFile{{
			FieldName: contextMessageTypePhoto,
			FileName:  att.FileName,
			Data:      att.Data,
		}})
		return err
	}

	media := make([]telegramSpoilerInputMediaPhoto, 0, len(attachments))
	files := make([]telegramMultipartFile, 0, len(attachments))
	for _, att := range attachments {
		media = append(media, telegramSpoilerInputMediaPhoto{
			Type:       contextMessageTypePhoto,
			Media:      telegramAttachPrefix + att.ID,
			Caption:    att.Caption,
			HasSpoiler: true,
		})
		files = append(files, telegramMultipartFile{
			FieldName: att.ID,
			FileName:  att.FileName,
			Data:      att.Data,
		})
	}
	mediaJSON, err := json.Marshal(media)
	if err != nil {
		return err
	}
	fields[telegramFieldMedia] = string(mediaJSON)

	_, err = callTelegramMultipart(ctx, raw, telegramSendMediaGroupMethod, fields, files)
	return err
}

func callTelegramMultipart(
	ctx context.Context,
	raw telegramRawCaller,
	method string,
	fields map[string]string,
	files []telegramMultipartFile,
) ([]byte, error) {
	if caller, ok := raw.(telegramMultipartCaller); ok {
		return caller.RawMultipart(ctx, method, fields, files)
	}
	if bot, ok := raw.(*tb.Bot); ok {
		return sendTelegramMultipartHTTP(ctx, bot, method, fields, files)
	}
	return nil, errTelegramMultipartUnsupported
}

func sendTelegramMultipartHTTP(
	ctx context.Context,
	bot *tb.Bot,
	method string,
	fields map[string]string,
	files []telegramMultipartFile,
) ([]byte, error) {
	if bot == nil || strings.TrimSpace(bot.URL) == "" || strings.TrimSpace(bot.Token) == "" {
		return nil, errTelegramBotUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var bodyBuf bytes.Buffer
	writer := multipart.NewWriter(&bodyBuf)
	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if err := writer.WriteField(k, fields[k]); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		part, err := writer.CreateFormFile(f.FieldName, f.FileName)
		if err != nil {
			return nil, err
		}
		if _, err := part.Write(f.Data); err != nil {
			return nil, err
		}
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(bot.URL, "/") + "/bot" + bot.Token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &bodyBuf)
	if err != nil {
		return nil, safeTelegramMediaError(err, bot)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())

	client := &http.Client{Timeout: telegramMultipartTimeout}
	if config.BotConfig != nil && config.BotConfig.Proxy != "" {
		proxyURL, proxyErr := url.Parse(config.BotConfig.Proxy)
		if proxyErr != nil {
			return nil, safeTelegramMediaError(proxyErr, bot)
		}
		transport := &http.Transport{Proxy: http.ProxyURL(proxyURL)}
		defer transport.CloseIdleConnections()
		client.Transport = transport
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, safeTelegramMediaError(err, bot)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, telegramMultipartMaxRespSize))
	if err != nil {
		return nil, safeTelegramMediaError(err, bot)
	}

	var apiResp struct {
		OK          bool   `json:"ok"`
		ErrorCode   int    `json:"error_code"`
		Description string `json:"description"`
	}
	if jsonErr := json.Unmarshal(respBody, &apiResp); jsonErr == nil {
		if !apiResp.OK {
			desc := redactMediaSecrets(strings.TrimSpace(apiResp.Description), bot, nil)
			desc = strings.ReplaceAll(strings.ReplaceAll(desc, "\r", " "), "\n", " ")
			desc = truncateRunes(desc, 256)
			if desc == "" {
				desc = http.StatusText(resp.StatusCode)
			}
			code := apiResp.ErrorCode
			if code == 0 {
				code = resp.StatusCode
			}
			return nil, fmt.Errorf("%w: %s (%d)", errTelegramMultipartAPI, desc, code)
		}
		if resp.StatusCode == http.StatusOK {
			return respBody, nil
		}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %d %s", errTelegramMultipartStatus, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return respBody, nil
}

func truncateRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes])
}
