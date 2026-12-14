package agentv3

import (
	"fmt"
	"strconv"
	"strings"

	tb "gopkg.in/telebot.v3"
)

const (
	contextMessageTypeVoice     = "voice"
	contextMessageTypeAudio     = "audio"
	contextMessageTypeVideo     = "video"
	contextMessageTypeVideoNote = "video_note"
)

// ContextMedia captures non-photo Telegram media metadata exposed to the model.
type ContextMedia struct {
	Type      string
	FileID    string
	MIME      string
	Duration  int
	FileName  string
	FileSize  int64
	Title     string
	Performer string
}

func extractMessageMedias(msg *tb.Message) []ContextMedia {
	if msg == nil {
		return nil
	}
	var medias []ContextMedia
	if msg.Voice != nil {
		medias = append(medias, ContextMedia{
			Type:     contextMessageTypeVoice,
			FileID:   msg.Voice.FileID,
			MIME:     msg.Voice.MIME,
			Duration: msg.Voice.Duration,
			FileSize: msg.Voice.FileSize,
		})
	}
	if msg.Audio != nil {
		medias = append(medias, ContextMedia{
			Type:      contextMessageTypeAudio,
			FileID:    msg.Audio.FileID,
			MIME:      msg.Audio.MIME,
			Duration:  msg.Audio.Duration,
			FileName:  msg.Audio.FileName,
			FileSize:  msg.Audio.FileSize,
			Title:     msg.Audio.Title,
			Performer: msg.Audio.Performer,
		})
	}
	if msg.Video != nil {
		medias = append(medias, ContextMedia{
			Type:     contextMessageTypeVideo,
			FileID:   msg.Video.FileID,
			MIME:     msg.Video.MIME,
			Duration: msg.Video.Duration,
			FileName: msg.Video.FileName,
			FileSize: msg.Video.FileSize,
		})
	}
	if msg.VideoNote != nil {
		medias = append(medias, ContextMedia{
			Type:     contextMessageTypeVideoNote,
			FileID:   msg.VideoNote.FileID,
			Duration: msg.VideoNote.Duration,
			FileSize: msg.VideoNote.FileSize,
		})
	}
	if msg.Document != nil {
		medias = append(medias, ContextMedia{
			Type:     contextMessageTypeDocument,
			FileID:   msg.Document.FileID,
			MIME:     msg.Document.MIME,
			FileName: msg.Document.FileName,
			FileSize: msg.Document.FileSize,
		})
	}
	return medias
}

func primaryMessageMedia(msg *tb.Message) *ContextMedia {
	medias := extractMessageMedias(msg)
	if len(medias) == 0 {
		return nil
	}
	media := medias[0]
	return &media
}

func mediaFallbackText(media *ContextMedia) string {
	if media == nil {
		return ""
	}
	if media.FileName != "" {
		return media.FileName
	}
	if media.Performer != "" && media.Title != "" {
		return media.Performer + " - " + media.Title
	}
	return media.Title
}

func writeContextMediaXML(buf *strings.Builder, media *ContextMedia) {
	if media == nil {
		return
	}
	buf.WriteString("<media")
	writeXMLAttr(buf, "type", media.Type)
	writeXMLAttr(buf, agentV3FieldFileID, media.FileID)
	writeXMLAttr(buf, "mime", media.MIME)
	if media.Duration > 0 {
		writeXMLAttr(buf, "duration", strconv.Itoa(media.Duration))
	}
	writeXMLAttr(buf, "file_name", media.FileName)
	if media.FileSize > 0 {
		writeXMLAttr(buf, "file_size", strconv.FormatInt(media.FileSize, 10))
	}
	writeXMLAttr(buf, "title", media.Title)
	writeXMLAttr(buf, "performer", media.Performer)
	buf.WriteString(" />")
}

func writeXMLAttr(buf *strings.Builder, name, value string) {
	if value == "" {
		return
	}
	buf.WriteByte(' ')
	buf.WriteString(name)
	buf.WriteString(`="`)
	buf.WriteString(escapeContextXML(value))
	buf.WriteByte('"')
}

func formatContextMediaSummary(media *ContextMedia) string {
	if media == nil {
		return ""
	}
	attrs := formatMediaDetailFields(media)
	if media.FileName != "" {
		return fmt.Sprintf("[%s: %s (%s)]", media.Type, media.FileName, strings.Join(attrs, ", "))
	}
	return fmt.Sprintf("[%s (%s)]", media.Type, strings.Join(attrs, ", "))
}

func formatMediaDetailFields(media *ContextMedia) []string {
	fields := make([]string, 0, 6)
	fields = append(fields, "file_id: "+media.FileID)
	if media.MIME != "" {
		fields = append(fields, "mime: "+media.MIME)
	}
	if media.Duration > 0 {
		fields = append(fields, "duration: "+strconv.Itoa(media.Duration)+"s")
	}
	if media.FileSize > 0 {
		fields = append(fields, "file_size: "+strconv.FormatInt(media.FileSize, 10))
	}
	if media.Title != "" {
		fields = append(fields, "title: "+media.Title)
	}
	if media.Performer != "" {
		fields = append(fields, "performer: "+media.Performer)
	}
	return fields
}

func collectMediaHints(tc *TurnContext) []string {
	if tc == nil || tc.Message == nil {
		return nil
	}
	var hints []string
	hints = appendMessageMediaHints(hints, "This message", tc.Message)
	if tc.Message.ReplyTo != nil {
		hints = appendMessageMediaHints(hints, "Referenced message", tc.Message.ReplyTo)
	}
	return hints
}

func appendMessageMediaHints(hints []string, subject string, msg *tb.Message) []string {
	medias := extractMessageMedias(msg)
	for i := range medias {
		hints = append(hints, formatMediaHint(subject, &medias[i]))
	}
	return hints
}

func formatMediaHint(subject string, media *ContextMedia) string {
	if media.Type == contextMessageTypeDocument {
		fields := []string{"file_id: " + media.FileID, "mime: " + media.MIME}
		if media.FileSize > 0 {
			fields = append(fields, "file_size: "+strconv.FormatInt(media.FileSize, 10))
		}
		return fmt.Sprintf("[%s has an attached file: %s (%s).]", subject, media.FileName, strings.Join(fields, ", "))
	}
	fields := formatMediaDetailFields(media)
	if media.FileName != "" {
		return fmt.Sprintf("[%s has an attached %s: %s (%s).]", subject, media.Type, media.FileName, strings.Join(fields, ", "))
	}
	return fmt.Sprintf("[%s has an attached %s (%s).]", subject, media.Type, strings.Join(fields, ", "))
}
