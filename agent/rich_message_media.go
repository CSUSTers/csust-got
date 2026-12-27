package agentv3

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	tb "gopkg.in/telebot.v4"
)

const (
	telegramSendRichMessageMethod  = "sendRichMessage"
	telegramAttachPrefix           = "attach://"
	telegramFieldChatID            = "chat_id"
	telegramFieldRichMessage       = "rich_message"
	telegramFieldMessageThreadID   = "message_thread_id"
	telegramFieldReplyParameters   = "reply_parameters"
	telegramFieldSupportsStreaming = "supports_streaming"
	telegramFieldCaption           = "caption"
	telegramBoolTrue               = "true"
	telegramMultipartTimeout       = 60 * time.Second
	telegramMultipartStreamTimeout = 300 * time.Second
	telegramMultipartCopyBufSize   = 64 * 1024
	telegramMultipartMaxRespSize   = int64(4 * 1024 * 1024)
	telegramPhotoCaptionMaxRunes   = 1024
)

var (
	richWorkspaceImagePattern = regexp.MustCompile(`!\[[^\]\r\n]*\]\((workspace://[^)\s]+)(?:\s+"[^"\r\n]*")?\)`)

	errTelegramRichMissingResult    = errors.New("agentv3: telegram api result missing")
	errTelegramMultipartUnsupported = errors.New("agentv3: telegram multipart sender unavailable")
	errTelegramMultipartAPI         = errors.New("telegram")
	errTelegramMultipartStatus      = errors.New("telebot: unexpected HTTP status")
)

type richMultipartMessage struct {
	Markdown string               `json:"markdown,omitempty"`
	Media    []richMultipartMedia `json:"media,omitempty"`
}

type richMultipartMedia struct {
	ID    string                `json:"id"`
	Media richMultipartPhotoRef `json:"media"`
}

type richMultipartPhotoRef struct {
	Type  string `json:"type"`
	Media string `json:"media"`
}

type telegramMultipartFile struct {
	FieldName string
	FileName  string
	Data      []byte
}

type telegramMultipartCaller interface {
	RawMultipart(ctx context.Context, method string, fields map[string]string, files []telegramMultipartFile) ([]byte, error)
}

// sendTelegramRichAnswer sends Markdown as a rich message in reply to the question, with its images of /workspace.
func sendTelegramRichAnswer(ctx context.Context, tc *TurnContext, sender tb.API, markdown string) (*tb.Message, error) {
	rich, files, err := resolveTelegramRichWorkspaceMedia(ctx, tc, markdown)
	if err != nil {
		return nil, err
	}
	topicID := telegramTopicID(tc.Message)
	replyToID := 0
	if tc.Message != nil {
		replyToID = tc.Message.ID
	}
	if len(files) == 0 {
		if bot, ok := sender.(*tb.Bot); sender == nil || (ok && bot == nil) {
			return nil, errTelegramBotUnavailable
		}
		opts := &tb.SendOptions{ThreadID: topicID}
		if replyToID != 0 {
			opts.ReplyParams = &tb.ReplyParams{MessageID: replyToID, AllowWithoutReply: true}
		}
		msg, err := sender.Send(tb.ChatID(tc.ChatID), &tb.InputRichMessage{Markdown: rich.Markdown}, opts)
		if err != nil {
			return nil, err
		}
		if msg == nil {
			return nil, errTelegramRichMissingResult
		}
		return msg, nil
	}
	return sendTelegramRichMessageMultipart(ctx, sender, tc.ChatID, replyToID, topicID, rich, files)
}

// resolveTelegramRichWorkspaceMedia reads the images of /workspace and lets the Markdown refer to their uploads.
func resolveTelegramRichWorkspaceMedia(ctx context.Context, tc *TurnContext, markdown string) (richMultipartMessage, []telegramMultipartFile, error) {
	var paths []string
	for _, image := range richWorkspaceImagePattern.FindAllStringSubmatch(markdown, -1) {
		path, _, err := parseWorkspaceImageURI(image[1])
		if err != nil {
			return richMultipartMessage{}, nil, workspaceFileError(image[1], err)
		}
		if !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	rich := richMultipartMessage{Markdown: markdown}
	if len(paths) == 0 {
		return rich, nil, nil
	}
	images, err := readWorkspaceImagesFromRuntime(ctx, tc, paths, richMessageMaxWorkspaceImages, richMessageMaxSingleImageBytes, richMessageMaxTotalImageBytes)
	if err != nil {
		return richMultipartMessage{}, nil, err
	}
	files := make([]telegramMultipartFile, 0, len(images))
	for i, image := range images {
		id := "kf_" + strconv.Itoa(i+1)
		files = append(files, telegramMultipartFile{FieldName: id, FileName: image.Name, Data: image.Data})
		rich.Media = append(rich.Media, richMultipartMedia{ID: id, Media: richMultipartPhotoRef{Type: contextMessageTypePhoto, Media: telegramAttachPrefix + id}})
	}
	rich.Markdown = richWorkspaceImagePattern.ReplaceAllStringFunc(markdown, func(image string) string {
		uri := richWorkspaceImagePattern.FindStringSubmatch(image)[1]
		path := workspaceImagePrefix + strings.TrimPrefix(uri, workspaceImageURIScheme)
		return strings.Replace(image, uri, "tg://photo?id="+files[slices.Index(paths, path)].FieldName, 1)
	})
	return rich, files, nil
}

func sendTelegramRichMessageMultipart(
	ctx context.Context,
	sender tb.API,
	chatID int64,
	replyToMessageID int,
	threadID int,
	rich richMultipartMessage,
	files []telegramMultipartFile,
) (*tb.Message, error) {
	richJSON, err := json.Marshal(rich)
	if err != nil {
		return nil, err
	}
	fields := map[string]string{
		telegramFieldChatID:      strconv.FormatInt(chatID, 10),
		telegramFieldRichMessage: string(richJSON),
	}
	if threadID != 0 {
		fields[telegramFieldMessageThreadID] = strconv.Itoa(threadID)
	}
	if replyToMessageID != 0 {
		replyJSON, err := json.Marshal(tb.ReplyParams{
			MessageID:         replyToMessageID,
			AllowWithoutReply: true,
		})
		if err != nil {
			return nil, err
		}
		fields[telegramFieldReplyParameters] = string(replyJSON)
	}

	body, err := callTelegramMultipart(ctx, sender, telegramSendRichMessageMethod, fields, files)
	if err != nil {
		return nil, err
	}
	return unwrapTelegramResult(body)
}

func callTelegramMultipart(
	ctx context.Context,
	sender tb.API,
	method string,
	fields map[string]string,
	files []telegramMultipartFile,
) ([]byte, error) {
	if caller, ok := sender.(telegramMultipartCaller); ok {
		return caller.RawMultipart(ctx, method, fields, files)
	}
	if bot, ok := sender.(*tb.Bot); ok {
		return sendTelegramMultipartHTTP(ctx, bot, method, fields, files)
	}
	return nil, errTelegramMultipartUnsupported
}

func unwrapTelegramResult(body []byte) (*tb.Message, error) {
	var response struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(response.Result))
	if trimmed == "" || strings.EqualFold(trimmed, "null") {
		return nil, errTelegramRichMissingResult
	}

	var message tb.Message
	if err := json.Unmarshal(response.Result, &message); err != nil {
		return nil, err
	}
	return &message, nil
}

type telegramMultipartStreamFile struct {
	FieldName string
	FileName  string
	Reader    io.Reader
	MaxBytes  int64
}

func sendTelegramMultipartStreamHTTP(
	ctx context.Context,
	bot *tb.Bot,
	method string,
	fields map[string]string,
	file telegramMultipartStreamFile,
) ([]byte, error) {
	if bot == nil || strings.TrimSpace(bot.URL) == "" || strings.TrimSpace(bot.Token) == "" {
		return nil, errTelegramBotUnavailable
	}
	if file.Reader == nil {
		return nil, errSendFileEmpty
	}
	if ctx == nil {
		ctx = context.Background()
	}

	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	contentType := writer.FormDataContentType()

	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	endpoint := strings.TrimRight(bot.URL, "/") + "/bot" + bot.Token + "/" + method
	req, err := http.NewRequestWithContext(streamCtx, http.MethodPost, endpoint, pr)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, safeTelegramMediaError(err, bot)
	}
	req.Header.Set("Content-Type", contentType)

	client, err := newTelegramMultipartHTTPClient(bot, telegramMultipartStreamTimeout)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}

	abortWriter := func(cause error) {
		cancelStream()
		_ = pr.CloseWithError(cause)
		if closer, ok := file.Reader.(io.Closer); ok {
			_ = closer.Close()
		}
	}

	done := make(chan error, 1)
	go func() {
		var writeErr error
		defer func() {
			_ = pw.CloseWithError(writeErr)
			done <- writeErr
		}()

		for _, k := range keys {
			if writeErr = writer.WriteField(k, fields[k]); writeErr != nil {
				return
			}
		}
		part, err := writer.CreateFormFile(file.FieldName, file.FileName)
		if err != nil {
			writeErr = err
			return
		}
		var src io.Reader = photoContextReader{ctx: streamCtx, reader: file.Reader}
		if file.MaxBytes > 0 {
			src = io.LimitReader(src, file.MaxBytes+1)
		}
		written, err := io.CopyBuffer(part, src, make([]byte, telegramMultipartCopyBufSize))
		switch {
		case err != nil:
			writeErr = err
		case written == 0:
			writeErr = errSendFileEmpty
		case file.MaxBytes > 0 && written > file.MaxBytes:
			writeErr = fmt.Errorf("%w (max=%d)", errSendFileTooLarge, file.MaxBytes)
		default:
			writeErr = writer.Close()
		}
	}()

	resp, doErr := client.Do(req)
	if doErr != nil {
		abortWriter(doErr)
		if writeErr := <-done; errors.Is(writeErr, errSendFileTooLarge) || errors.Is(writeErr, errSendFileEmpty) {
			return nil, writeErr
		}
		return nil, safeTelegramMediaError(doErr, bot)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, telegramMultipartMaxRespSize))
	abortWriter(io.ErrClosedPipe)
	writeErr := <-done
	if errors.Is(writeErr, errSendFileTooLarge) || errors.Is(writeErr, errSendFileEmpty) {
		return nil, writeErr
	}
	if readErr != nil {
		return nil, safeTelegramMediaError(readErr, bot)
	}

	body, parseErr := parseTelegramMultipartResponse(bot, resp, respBody)
	if parseErr != nil {
		return nil, parseErr
	}
	if writeErr != nil {
		return nil, safeTelegramMediaError(writeErr, bot)
	}
	return body, nil
}

func newTelegramMultipartHTTPClient(bot *tb.Bot, timeout time.Duration) (*http.Client, error) {
	transport, err := sharedBotHTTPTransport()
	if err != nil {
		return nil, safeTelegramMediaError(err, bot)
	}
	return &http.Client{Timeout: timeout, Transport: transport}, nil
}

// telegramUploadFloodError is the flood error of an upload, which does not go through telebot.
type telegramUploadFloodError struct {
	safeDetailError
	retryAfter int
}

// As lets util.FloodRetryAfter find the time to wait.
func (e telegramUploadFloodError) As(target any) bool {
	flood, ok := target.(*tb.FloodError)
	if ok {
		flood.RetryAfter = e.retryAfter
	}
	return ok
}

func parseTelegramMultipartResponse(bot *tb.Bot, resp *http.Response, respBody []byte) ([]byte, error) {
	var apiResp struct {
		OK          bool   `json:"ok"`
		ErrorCode   int    `json:"error_code"`
		Description string `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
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
			refused := safeDetailError{cause: errTelegramMultipartAPI, msg: fmt.Sprintf("%s: %s (%d)", errTelegramMultipartAPI, desc, code)}
			if apiResp.Parameters.RetryAfter > 0 {
				return nil, telegramUploadFloodError{refused, apiResp.Parameters.RetryAfter}
			}
			return nil, refused
		}
		if resp.StatusCode == http.StatusOK {
			return respBody, nil
		}
	}

	if resp.StatusCode != http.StatusOK {
		return nil, safeDetailError{cause: errTelegramMultipartStatus, msg: fmt.Sprintf("telegram: HTTP %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))}
	}
	return respBody, nil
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

	keys := make([]string, 0, len(fields))
	for k := range fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	pr, pw := io.Pipe()
	writer := multipart.NewWriter(pw)
	contentType := writer.FormDataContentType()

	endpoint := strings.TrimRight(bot.URL, "/") + "/bot" + bot.Token + "/" + method
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, pr)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, safeTelegramMediaError(err, bot)
	}
	req.Header.Set("Content-Type", contentType)

	client, err := newTelegramMultipartHTTPClient(bot, telegramMultipartTimeout)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return nil, err
	}

	done := make(chan struct{ err error }, 1)
	go func() {
		var writeErr error
		defer func() {
			_ = pw.CloseWithError(writeErr)
			done <- struct{ err error }{err: writeErr}
		}()
		for _, k := range keys {
			if err := writer.WriteField(k, fields[k]); err != nil {
				writeErr = err
				return
			}
		}
		for _, f := range files {
			part, err := writer.CreateFormFile(f.FieldName, f.FileName)
			if err != nil {
				writeErr = err
				return
			}
			if _, err := part.Write(f.Data); err != nil {
				writeErr = err
				return
			}
		}
		writeErr = writer.Close()
	}()

	resp, err := client.Do(req)
	if err != nil {
		_ = pr.CloseWithError(err)
		<-done
		return nil, safeTelegramMediaError(err, bot)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, telegramMultipartMaxRespSize))
	_ = pr.Close()
	writeRes := <-done
	if readErr != nil {
		return nil, safeTelegramMediaError(readErr, bot)
	}
	body, parseErr := parseTelegramMultipartResponse(bot, resp, respBody)
	if parseErr != nil {
		return nil, parseErr
	}
	if writeRes.err != nil {
		return nil, safeTelegramMediaError(writeRes.err, bot)
	}
	return body, nil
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
