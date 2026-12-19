// nolint: goconst
package base

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/cespare/xxhash/v2"
	ffmpeg_go "github.com/u2takey/ffmpeg-go"

	_ "golang.org/x/image/webp"

	"go.uber.org/zap"
	tb "gopkg.in/telebot.v3"
	"gopkg.in/yaml.v3"

	"csust-got/entities"
	"csust-got/log"
	"csust-got/orm"
	"csust-got/util"
	"csust-got/util/ffconv"
)

const (
	defaultStickerStem = "sticker"
	singleVideoTimeout = 30 * time.Second
	packVideoTimeout   = 120 * time.Second
)

var (
	illegalFilenameCharsPatt = regexp.MustCompile(`[\\/:*?"'<>|\t\n\r\x00\x{fffd}]+`)

	allowedAllFormats     = []string{"", "webp", "jpg", "jpeg", "png", "apng", "mp4", "gif", "webm"}
	allowedVideoFormats   = []string{"", "mp4", "gif", "webm", "webp", "png", "apng"}
	allowedStickerFormats = []string{"", "webp", "jpg", "jpeg", "png", "gif"}
	allowedPackFormats    = []string{"", "zip"}

	errUnknownStickerFormat   = errors.New("unknown target image format")
	errUnsupportedVideoFormat = errors.New("unsupported target video format")
	errInvalidStickerPath     = errors.New("invalid sticker output path")
)

func replaceIllegalFilenameChars(s string, replacer func(in string) string) string {
	if illegalFilenameCharsPatt.FindStringIndex(s) == nil {
		log.Debug("no illegal filename chars found in string", zap.String("s", s))
		return s
	}
	r := illegalFilenameCharsPatt.ReplaceAllStringFunc(s, replacer)
	log.Debug("replace illegal filename chars", zap.String("s", s), zap.String("ret", r))
	return r
}

func replaceIllegalFilenameCharsWithString(s string, r string) string {
	return replaceIllegalFilenameChars(s, func(string) string {
		return r
	})
}

func sanitizeFilenameStem(name, fallback string) string {
	stem := strings.TrimSpace(replaceIllegalFilenameCharsWithString(name, "_"))
	stem = strings.Trim(stem, ". ")
	if stem == "" {
		return fallback
	}
	return stem
}

func safeJoinTempDir(tempDir, name string) (string, error) {
	if name == "" || strings.ContainsAny(name, `/\`) {
		return "", errInvalidStickerPath
	}
	base := filepath.Base(name)
	if base != name || base == "." || base == ".." {
		return "", errInvalidStickerPath
	}
	joined := filepath.Join(tempDir, base)
	rel, err := filepath.Rel(tempDir, joined)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", errInvalidStickerPath
	}
	return joined, nil
}

func isAllowedVideoFormat(format string) bool {
	return slices.Contains(allowedVideoFormats, strings.ToLower(format))
}

func isAllowedStickerFormat(format string) bool {
	return slices.Contains(allowedStickerFormats, strings.ToLower(format))
}

type stickerOpts struct {
	Format string `json:"format"`
	Pack   bool   `json:"pack"`
	Vf     string `json:"videoformat"`
	Sf     string `json:"stickerformat"`

	pf      string
	nocache bool
}

func defaultOpts() stickerOpts {
	return stickerOpts{
		Format: "",
		Pack:   false,
	}
}

func defaultOptsWithConfig(m map[string]string) stickerOpts {
	o := defaultOpts()
	return o.merge(m, false)
}

// nolint: gocritic
func (o stickerOpts) merge(m map[string]string, final bool) stickerOpts {
	normalized := make(map[string]string, len(m))
	for k, v := range m {
		if ok, nk, nv := normalizeParams(k, v); ok {
			normalized[nk] = nv
		}
	}

	if final {
		if _, ok := normalized["format"]; ok {
			if _, ok = normalized["videoformat"]; !ok {
				o.Vf = ""
			}
			if _, ok = normalized["stickerformat"]; !ok {
				o.Sf = ""
			}
		}
	}

	for k, v := range normalized {
		switch k {
		case "format":
			o.Format = v
		case "pack":
			o.Pack = v != "false"
		case "videoformat":
			o.Vf = v
		case "stickerformat":
			o.Sf = v
		case "packformat":
			o.pf = v
		case "nocache":
			if v == "false" {
				o.nocache = false
			} else if final {
				o.nocache = true
			}
		}
	}

	return o
}

// VideoFormat will return video format
func (o stickerOpts) VideoFormat() string {
	if o.Vf != "" {
		return strings.ToLower(o.Vf)
	}
	return strings.ToLower(o.Format)
}

// StickerFormat will return sticker format
func (o stickerOpts) StickerFormat() string {
	if o.Sf != "" {
		return strings.ToLower(o.Sf)
	}
	return strings.ToLower(o.Format)
}

// FileExt will return file extension for a validated target format
func (o stickerOpts) FileExt(video bool) (string, error) {
	if video {
		f := o.VideoFormat()
		if !isAllowedVideoFormat(f) {
			return "", fmt.Errorf("%w: %s", errUnsupportedVideoFormat, f)
		}
		if f == "" {
			f = "webm"
		}
		return "." + f, nil
	}
	f := o.StickerFormat()
	if !isAllowedStickerFormat(f) {
		return "", fmt.Errorf("%w: %s", errUnknownStickerFormat, f)
	}
	switch f {
	case "":
		f = "webp"
	case "jpg", "jpeg":
		f = "jpg"
	}
	return "." + f, nil
}

// NotConvert will return true if the sticker is not convert
func (o stickerOpts) NotConvert(s *tb.Sticker) bool {
	if s.Video {
		switch o.VideoFormat() {
		case "", "webm":
			return true
		}
		return false
	}
	switch o.StickerFormat() {
	case "", "webp":
		return true
	}
	return false
}

func encodeStaticSticker(w io.Writer, img image.Image, format string) error {
	switch strings.ToLower(format) {
	case "jpg", "jpeg":
		return jpeg.Encode(w, img, &jpeg.Options{Quality: 100})
	case "png":
		return png.Encode(w, img)
	case "gif":
		return gif.Encode(w, img, &gif.Options{NumColors: 255})
	default:
		return fmt.Errorf("%w: %s", errUnknownStickerFormat, format)
	}
}

func videoStickerConvSpec(format string) (ffconv.StreamApply, []ffmpeg_go.KwArgs, error) {
	input := ffconv.NewPipeInputStream("webm")
	switch strings.ToLower(format) {
	case "gif":
		return input.Combine(ffconv.GifPaletteVfStream), []ffmpeg_go.KwArgs{{
			"loop": "0",
			"c:v":  "gif",
			"f":    "gif",
		}}, nil
	case "mp4":
		return input, nil, nil
	case "png", "apng":
		return input, []ffmpeg_go.KwArgs{{
			"plays": "0",
			"f":     "apng",
			"c:v":   "apng",
		}}, nil
	case "webp":
		return input, []ffmpeg_go.KwArgs{{
			"loop": "0",
			"f":    "webp",
			"c:v":  "libwebp",
		}}, nil
	default:
		return nil, nil, fmt.Errorf("%w: %s", errUnsupportedVideoFormat, format)
	}
}

// GetSticker will download sticker file, and convert to expected format, and send to chat
func GetSticker(ctx tb.Context) error {
	var msg = ctx.Message()
	var sticker *tb.Sticker

	if ctx.Chat().Type == tb.ChatPrivate && msg.Sticker != nil {
		sticker = msg.Sticker
	} else if replyTo := msg.ReplyTo; replyTo != nil && replyTo.Sticker != nil {
		sticker = replyTo.Sticker
	} else {
		log.Debug("sticker not found", zap.Any("msg", msg))
		return ctx.Reply("please use this command when reply a sticker message, or send a sticker in PM")
	}

	if sticker.Animated {
		return ctx.Reply("animated sticker is not supported")
	}
	if sticker.PremiumAnimation != nil {
		return ctx.Reply("premium animation sticker is not supported")
	}

	userID := msg.Sender.ID
	opt := defaultOpts()
	if userConfig, err := orm.GetIWantConfig(userID); err == nil {
		opt = defaultOptsWithConfig(userConfig)
	}

	if msg.Text != "" {
		o, err := parseOpts(msg.Text)
		if err != nil {
			log.Error("parse command error", zap.String("text", msg.Text), zap.Error(err))
			_ = ctx.Reply("failed to parse command args")
			return err
		}
		opt = opt.merge(o, true)
	}

	if !opt.Pack {
		filename := sanitizeFilenameStem(sticker.SetName, defaultStickerStem)
		emoji := sticker.Emoji
		if sticker.CustomEmoji != "" {
			emoji += " " + sticker.CustomEmoji
		}

		if sticker.Video {
			return sendVideoSticker(ctx, sticker, filename, emoji, &opt)
		}
		return sendImageSticker(ctx, sticker, filename, emoji, &opt)
	}
	return sendStickerPack(ctx, sticker, &opt)
}

func sendImageSticker(ctx tb.Context, sticker *tb.Sticker, filename string, emoji string, opt *stickerOpts) error {
	f := opt.StickerFormat()
	ext, err := opt.FileExt(false)
	if err != nil {
		return ctx.Reply("unknown image format")
	}

	reader, err := ctx.Bot().File(&sticker.File)
	if err != nil {
		err1 := ctx.Reply("failed to get sticker file")
		return errors.Join(err, err1)
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil {
			log.Error("failed to close reader", zap.Error(closeErr))
		}
	}()

	if opt.NotConvert(sticker) {
		return ctx.Reply(&tb.Document{
			File:                 tb.FromReader(reader),
			FileName:             filename + ext,
			Thumbnail:            sticker.Thumbnail,
			Caption:              emoji,
			DisableTypeDetection: true,
		})
	}

	img, _, err := image.Decode(reader)
	if err != nil {
		err1 := ctx.Reply("failed to convert image format")
		return errors.Join(err, err1)
	}

	bs := bytes.NewBuffer(nil)
	if err := encodeStaticSticker(bs, img, f); err != nil {
		if errors.Is(err, errUnknownStickerFormat) {
			return ctx.Reply("unknown image format")
		}
		err1 := ctx.Reply("failed to convert image format")
		return errors.Join(err, err1)
	}

	return ctx.Reply(&tb.Document{
		File:                 tb.FromReader(bs),
		FileName:             filename + ext,
		Caption:              emoji,
		DisableTypeDetection: true,
	})
}

func sendVideoSticker(ctx tb.Context, sticker *tb.Sticker, filename string, emoji string, opt *stickerOpts) error {
	f := opt.VideoFormat()
	ext, err := opt.FileExt(true)
	if err != nil {
		return ctx.Reply(fmt.Sprintf("not implement `%s` format for video sticker yet", f))
	}

	reader, err := ctx.Bot().File(&sticker.File)
	if err != nil {
		err1 := ctx.Reply("failed to get sticker file")
		return errors.Join(err, err1)
	}
	defer func() {
		if closeErr := reader.Close(); closeErr != nil {
			log.Error("failed to close reader", zap.Error(closeErr))
		}
	}()

	if opt.NotConvert(sticker) {
		return ctx.Reply(&tb.Document{
			File:                 tb.FromReader(reader),
			FileName:             filename + ext,
			Caption:              emoji,
			DisableTypeDetection: true,
		})
	}

	ff := ffconv.FFConv{LogCmd: true}
	if f == "gif" {
		return sendVideoStickerAsGif(ctx, &ff, reader, filename+ext, emoji)
	}

	input, outputArgs, err := videoStickerConvSpec(f)
	if err != nil {
		return ctx.Reply(fmt.Sprintf("not implement `%s` format for video sticker yet", f))
	}

	convCtx, cancel := context.WithTimeout(context.Background(), singleVideoTimeout)
	defer cancel()
	stopReader := context.AfterFunc(convCtx, func() { _ = reader.Close() })
	defer stopReader()
	r, errCh := ff.ConvertPipe2File(convCtx, reader, input, filename+ext, outputArgs...)
	if r != nil {
		defer func() {
			_ = r.Close()
		}()
	}

	if err := <-errCh; err != nil {
		if errors.Is(convCtx.Err(), context.DeadlineExceeded) {
			log.Error("wait ffmpeg exec result timeout", zap.String("filename", filename), zap.String("convert_format", f))
			return ctx.Reply(fmt.Sprintf("convert to %s failed", f))
		}
		log.Error("failed to convert", zap.Error(err))
		err1 := ctx.Reply(fmt.Sprintf("convert to %s failed", f))
		return errors.Join(err, err1)
	}

	return ctx.Reply(&tb.Document{
		File:                 tb.FromReader(r),
		FileName:             filename + ext,
		Caption:              emoji,
		DisableTypeDetection: true,
	})
}

func sendVideoStickerAsGif(ctx tb.Context, ff *ffconv.FFConv, reader io.ReadCloser, outName, emoji string) error {
	convCtx, cancel := context.WithTimeout(context.Background(), singleVideoTimeout)
	defer cancel()
	stopReader := context.AfterFunc(convCtx, func() { _ = reader.Close() })
	defer stopReader()

	r, errCh := ff.Convert2GifFromReader(convCtx, reader, "webm")
	var drained bool
	abort := func() {
		cancel()
		_ = r.Close()
		if !drained {
			if runErr := <-errCh; runErr != nil {
				log.Debug("ffmpeg aborted after error", zap.Error(runErr))
			}
			drained = true
		}
	}
	defer func() {
		_ = r.Close()
	}()

	tempFile, err := os.CreateTemp("", "*.gif")
	if err != nil {
		abort()
		log.Error("failed to create temp file", zap.Error(err))
		err1 := ctx.Reply("convert to gif failed")
		return errors.Join(err, err1)
	}
	tempPath := tempFile.Name()
	defer func() {
		_ = tempFile.Close()
		_ = os.Remove(tempPath)
	}()

	if _, err := io.Copy(tempFile, r); err != nil {
		abort()
		log.Error("failed to copy", zap.Error(err))
		err1 := ctx.Reply("convert to gif failed")
		return errors.Join(err, err1)
	}

	err = <-errCh
	drained = true
	if err != nil {
		log.Error("failed to convert", zap.Error(err))
		err1 := ctx.Reply("convert to gif failed")
		return errors.Join(err, err1)
	}

	if err := tempFile.Close(); err != nil {
		log.Error("failed to close temp file", zap.Error(err))
		err1 := ctx.Reply("convert to gif failed")
		return errors.Join(err, err1)
	}

	return ctx.Reply(&tb.Document{
		File:                 tb.FromDisk(tempPath),
		FileName:             outName,
		Caption:              emoji,
		DisableTypeDetection: true,
	})
}

func convertPackSticker(ctx context.Context, bot *tb.Bot, s *tb.Sticker, outPath string, opt *stickerOpts, setReplyMsg func(string)) error {
	if opt.NotConvert(s) {
		fileR, err := bot.File(&s.File)
		if err != nil {
			return err
		}
		defer func() { _ = fileR.Close() }()

		of, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		defer func() { _ = of.Close() }()

		_, err = io.Copy(of, fileR)
		return err
	}

	if s.Video {
		f := opt.VideoFormat()
		input, outputArgs, err := videoStickerConvSpec(f)
		if err != nil {
			setReplyMsg(fmt.Sprintf("not implement `%s` format for video sticker yet", f))
			return err
		}

		fileR, err := bot.File(&s.File)
		if err != nil {
			return err
		}
		defer func() { _ = fileR.Close() }()

		ff := ffconv.FFConv{LogCmd: true}
		convCtx, cancel := context.WithTimeout(ctx, packVideoTimeout)
		defer cancel()
		stopReader := context.AfterFunc(convCtx, func() { _ = fileR.Close() })
		defer stopReader()
		_, errCh := ff.ConvertPipe2File(convCtx, fileR, input, outPath, outputArgs...)
		if err := <-errCh; err != nil {
			if errors.Is(convCtx.Err(), context.DeadlineExceeded) {
				log.Error("wait ffmpeg exec result timeout", zap.String("filename", filepath.Base(outPath)), zap.String("convert_format", f))
				setReplyMsg("convert video sticker failed")
				return convCtx.Err()
			}
			if convCtx.Err() != nil {
				return convCtx.Err()
			}
			log.Error("failed to convert", zap.Error(err))
			return err
		}
		return nil
	}

	f := opt.StickerFormat()
	if !isAllowedStickerFormat(f) {
		setReplyMsg("unknown target image format: " + f)
		return fmt.Errorf("%w: %s", errUnknownStickerFormat, f)
	}

	fileR, err := bot.File(&s.File)
	if err != nil {
		return err
	}
	defer func() { _ = fileR.Close() }()

	img, _, err := image.Decode(fileR)
	if err != nil {
		setReplyMsg("failed to decode image")
		return err
	}

	of, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = of.Close() }()

	if err := encodeStaticSticker(of, img, f); err != nil {
		if errors.Is(err, errUnknownStickerFormat) {
			setReplyMsg("unknown target image format: " + f)
		} else {
			setReplyMsg("failed to convert image format")
		}
		return err
	}
	return nil
}

func sendStickerPack(ctx tb.Context, sticker *tb.Sticker, opt *stickerOpts) error {
	if sticker.SetName == "" {
		return ctx.Reply("failed to get sticker set")
	}
	stickerSet, err := ctx.Bot().StickerSet(sticker.SetName)
	if err != nil {
		err2 := ctx.Reply("failed to get sticker set")
		return errors.Join(err, err2)
	}

	if !opt.nocache {
		keys, err := getFileCacheKeys(stickerSet, opt)
		if err != nil {
			log.Error("failed to get file cache keys", zap.Error(err))
			goto process
		}

		fileCache, err := orm.GetFileCache(keys, time.Hour*24*7)
		if err == nil && fileCache != nil && fileCache.FileId != "" {
			file := tb.File{FileID: fileCache.FileId}
			err = ctx.Reply(&tb.Document{
				FileName: fileCache.Filename,
				File:     file,
			})
			if err != nil {
				log.Error("failed to send cloud file", zap.Error(err))
				goto process
			}
			return nil
		}
		log.Info("failed to get file cache, continue process", zap.Error(err))
	}

process:
	if len(stickerSet.Stickers) == 0 {
		return ctx.Reply("sticker set is empty")
	}

	tempDir, err := os.MkdirTemp("", "telebot")
	if err != nil {
		err2 := ctx.Reply("process failed")
		return errors.Join(err, err2)
	}
	defer func() {
		_ = os.RemoveAll(tempDir)
	}()

	setName := sanitizeFilenameStem(stickerSet.Name, defaultStickerStem)
	outputFiles := make([]string, 0, len(stickerSet.Stickers))

	lastNotify := time.Now()
	_ = ctx.Notify(tb.ChoosingSticker)

	taskGroup, cc := errgroup.WithContext(context.Background())
	taskGroup.SetLimit(runtime.NumCPU() + 2)

	replyMsg := ""
	replyMsgLock := sync.Mutex{}
	setReplyMsg := func(msg string) {
		replyMsgLock.Lock()
		if replyMsg == "" {
			replyMsg = msg
		}
		replyMsgLock.Unlock()
	}

loop:
	for i := range stickerSet.Stickers {
		s := &stickerSet.Stickers[i]

		select {
		case <-cc.Done():
			break loop
		default:
		}

		now := time.Now()
		if now.Sub(lastNotify) > time.Second*3 {
			_ = ctx.Notify(tb.ChoosingSticker)
			lastNotify = now
		}

		ext, err := opt.FileExt(s.Video)
		if err != nil {
			if s.Video {
				setReplyMsg(fmt.Sprintf("not implement `%s` format for video sticker yet", opt.VideoFormat()))
			} else {
				setReplyMsg("unknown target image format: " + opt.StickerFormat())
			}
			taskGroup.Go(func() error { return err })
			break loop
		}

		emoji := sanitizeFilenameStem(s.Emoji, "")
		if emoji != "" {
			emoji = "_" + emoji
		}
		filename := fmt.Sprintf("%s_%03d%s%s", setName, i+1, emoji, ext)
		outPath, err := safeJoinTempDir(tempDir, filename)
		if err != nil {
			taskGroup.Go(func() error { return err })
			break loop
		}
		outputFiles = append(outputFiles, filename)

		taskGroup.Go(func() error {
			return convertPackSticker(cc, ctx.Bot(), s, outPath, opt, setReplyMsg)
		})
	}

	if err := taskGroup.Wait(); err != nil {
		log.Error("failed to convert sticker", zap.Error(err))
		if replyMsg == "" {
			replyMsg = "process failed"
		}
		return ctx.Reply(replyMsg)
	}

	if len(outputFiles) == 0 {
		return ctx.Reply("no files found, maybe something error")
	}

	_ = ctx.Notify(tb.UploadingDocument)

	packFile, err := os.CreateTemp("", "*.zip")
	if err != nil {
		err2 := ctx.Reply("process failed")
		return errors.Join(err, err2)
	}
	packPath := packFile.Name()
	defer func() {
		_ = os.Remove(packPath)
	}()
	zipErr := func() error {
		defer func() {
			_ = packFile.Close()
		}()
		compress := zip.NewWriter(packFile)
		for _, f := range outputFiles {
			srcPath, err1 := safeJoinTempDir(tempDir, f)
			if err1 != nil {
				_ = compress.Close()
				return err1
			}
			w, err1 := compress.Create(f)
			if err1 != nil {
				_ = compress.Close()
				return err1
			}

			file, err1 := os.Open(srcPath)
			if err1 != nil {
				_ = compress.Close()
				return err1
			}

			_, err1 = io.Copy(w, file)
			_ = file.Close()
			if err1 != nil {
				_ = compress.Close()
				return err1
			}
		}
		return compress.Close()
	}()
	if zipErr != nil {
		err2 := ctx.Reply("process failed")
		return errors.Join(zipErr, err2)
	}
	fileInfo, _ := os.Stat(packPath)

	cpFile := tb.FromDisk(packPath)
	setTitle := sanitizeFilenameStem(stickerSet.Title, defaultStickerStem)
	respMsg, err := ctx.Bot().Send(ctx.Recipient(), &tb.Document{
		FileName: fmt.Sprintf("%s-%s.zip", setName, setTitle),
		File:     cpFile,
	}, &tb.SendOptions{ReplyTo: ctx.Message(), AllowWithoutReply: true})
	if errors.Is(err, tb.ErrTooLarge) {
		if fileInfo != nil {
			return ctx.Reply(fmt.Sprintf("太...太大了...有%.2fMB辣么大", float64(fileInfo.Size())/1024/1024))
		}
		return ctx.Reply("太大了，反正就是大")
	}
	if err != nil {
		return err
	}
	if respMsg != nil && respMsg.Document != nil {
		doc := respMsg.Document
		fileCache := &orm.FileCache{
			FileId:   doc.FileID,
			Filename: doc.FileName,
		}

		keys, err := getFileCacheKeys(stickerSet, opt)
		if err != nil {
			log.Error("failed to get file cache keys", zap.Error(err))
			return err
		}

		err = orm.SetFileCache(keys, fileCache, time.Hour*24*7)
		if err != nil {
			log.Error("failed to set file cache", zap.Error(err))
			return err
		}
	} else {
		log.Info("cannot get file of sent document", zap.Any("respMsg", respMsg))
	}
	return err
}

func getFileCacheKeys(set *tb.StickerSet, opt *stickerOpts) ([]string, error) {
	setName := set.Name

	o := *opt
	if set.Video {
		o.Format = o.VideoFormat()
	} else {
		o.Format = o.StickerFormat()
	}
	o.Sf = ""
	o.Vf = ""

	keys := make([]string, 0, 2)
	keys = append(keys, setName)

	hash := xxhash.New()
	optStr, err := json.MarshalIndent(o, "", "")
	if err != nil {
		log.Error("failed to marshal opt", zap.Error(err))
		return nil, err
	}
	log.Debug("opt json", zap.ByteString("opt", optStr))
	_, err = hash.Write(optStr)
	if err != nil {
		log.Error("failed to write to hasher", zap.Error(err))
		return nil, err
	}
	keys = append(keys, strconv.FormatUint(hash.Sum64(), 16))
	return keys, nil
}

func parseOpts(text string) (map[string]string, error) {
	cmd, _, err := entities.CommandFromText(text, -1)
	if err != nil {
		return nil, err
	}

	ret := make(map[string]string, 4)
	for _, arg := range cmd.Args() {
		k, v := util.ParseKeyValueMapStr(arg)
		ok, nk, nv := normalizeParams(k, v)
		if !ok {
			continue
		}
		ret[nk] = nv
	}
	return ret, nil
}

func normalizeParams(k, v string) (bool, string, string) {
	k = strings.ToLower(k)
	switch k {
	case "format", "f":
		v = strings.ToLower(v)
		if !slices.Contains(allowedAllFormats, v) {
			return false, "format", v
		}
		return true, "format", v
	case "!pack", "!p", "nopack", "pack!", "p!":
		return true, "pack", "false"
	case "pack", "p":
		if strings.EqualFold(v, "false") {
			return true, "pack", "false"
		}
		return true, "pack", "true"
	case "vf", "videoformat":
		v = strings.ToLower(v)
		if !slices.Contains(allowedVideoFormats, v) {
			return false, "videoformat", v
		}
		return true, "videoformat", v
	case "sf", "stickerformat":
		v = strings.ToLower(v)
		if !slices.Contains(allowedStickerFormats, v) {
			return false, "stickerformat", v
		}
		return true, "stickerformat", v
	case "pf", "packformat":
		v = strings.ToLower(v)
		if !slices.Contains(allowedPackFormats, v) {
			return false, "packformat", v
		}
		return true, "packformat", v
	case "nocache":
		if strings.EqualFold(v, "false") {
			return true, "nocache", "false"
		}
		return true, "nocache", "true"
	default:
		return false, k, v
	}
}

// SetStickerConfig is command for set sticker config
func SetStickerConfig(ctx tb.Context) error {
	cmd, _, err := entities.CommandFromText(ctx.Message().Text, -1)
	if err != nil {
		_ = ctx.Reply("failed to parse params")
		return err
	}

	userID := ctx.Sender().ID
	m := make(map[string]string)
	clearConf := false
	for _, arg := range cmd.Args() {
		k, v := util.ParseKeyValueMapStr(arg)
		switch k {
		case "~clear":
			clearConf = true
			clear(m)
		case "~show":
			c, err := orm.GetIWantConfig(userID)
			if err != nil {
				_ = ctx.Reply("failed to get iwant config")
				return err
			}

			cs, err := yaml.Marshal(c)
			if err != nil {
				_ = ctx.Reply("failed to marshal iwant config")
				return err
			}
			_, err = util.ReplyWithError(
				ctx,
				util.RawTgText(fmt.Sprintf("iwant config: ```\n%s```",
					escapeMdCodeBlockChars(string(cs)))),
				&tb.SendOptions{ParseMode: tb.ModeMarkdownV2},
			)
			return err
		}

		if ok, nk, nv := normalizeParams(k, v); ok {
			m[nk] = nv
		}
	}

	msg := ""
	if clearConf {
		err = orm.ClearIWantConfig(userID)
		if err != nil {
			_ = ctx.Reply("failed to clear iwant config")
			return err
		}
		msg = "config cleared, "
	}

	if len(m) == 0 {
		return ctx.Reply(msg + "no params applied")
	}

	err = orm.SetIWantConfig(userID, m)
	if err != nil {
		_ = ctx.Reply(msg + "failed to set iwant config")
		return err
	}

	ss := make([]string, 0, len(m))
	for k, v := range m {
		ss = append(ss, fmt.Sprintf("%s=%s", k, v))
	}
	return ctx.Reply(msg + "iwant config set: " + strings.Join(ss, " "))
}
